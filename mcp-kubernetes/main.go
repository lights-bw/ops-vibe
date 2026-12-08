// Command mcp-kubernetes is an MCP server (JSON-RPC 2.0 over Streamable HTTP)
// exposing k8s forensics tools to the HermesOps agent. It runs in-cluster as a
// stateless Deployment with a dedicated ServiceAccount, reads pod/event/log
// data via the API Server and never execs into business containers.
// Stdlib only, no third-party dependencies.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

const version = "0.1.0"

// 契约: 进程配置全部来自 env；启动期校验失败 exit 4；常驻监听 /mcp、/healthz、
// /metrics；SIGINT/SIGTERM 优雅退出 exit 0；监听失败（端口占用等）exit 1。
// stdout 不输出任何内容；日志为 JSON lines 到 stderr。

// config holds all runtime settings, resolved from environment variables.
type config struct {
	listenAddr      string
	transport       string // 仅接受 "streamable-http"
	allowedNS       map[string]bool
	restartNS       map[string]bool
	protectSelector string // 空 = 不启用保护标签选择器
	toolTimeout     time.Duration
	k8sTimeout      time.Duration
	k8sServer       string
	k8sTokenFile    string
	k8sCAFile       string
}

// configError marks invalid user input: exit code 4.
type configError struct{ msg string }

func (e *configError) Error() string { return e.msg }

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// parseNSList splits a comma-separated namespace list into a set.
// Empty input yields an empty set (deny-all semantics).
func parseNSList(raw string) map[string]bool {
	set := make(map[string]bool)
	for _, ns := range strings.Split(raw, ",") {
		if ns = strings.TrimSpace(ns); ns != "" {
			set[ns] = true
		}
	}
	return set
}

// loadConfig reads configuration from the environment; getenv is injectable
// for tests. Returns a *configError for invalid input (exit code 4).
// 契约: 重试预算断言 attempts(3)×K8S_TIMEOUT + 退避和(250ms+500ms) < MCP_TOOL_TIMEOUT，
// 否则参数自相矛盾 → exit 4（硬约束 3：总预算必须 < 上游 deadline）。
func loadConfig(getenv func(string) string) (*config, error) {
	toolTimeout, err := time.ParseDuration(orDefault(getenv("MCP_TOOL_TIMEOUT"), "10s"))
	if err != nil || toolTimeout <= 0 {
		return nil, &configError{msg: fmt.Sprintf("invalid MCP_TOOL_TIMEOUT %q: %v", getenv("MCP_TOOL_TIMEOUT"), err)}
	}
	k8sTimeout, err := time.ParseDuration(orDefault(getenv("K8S_TIMEOUT"), "2s"))
	if err != nil || k8sTimeout <= 0 {
		return nil, &configError{msg: fmt.Sprintf("invalid K8S_TIMEOUT %q: %v", getenv("K8S_TIMEOUT"), err)}
	}
	const attempts = 3
	const backoffSum = 250*time.Millisecond + 500*time.Millisecond
	if attempts*k8sTimeout+backoffSum >= toolTimeout {
		return nil, &configError{msg: fmt.Sprintf(
			"retry budget %v (attempts=%d x timeout=%v + backoff=%v) exceeds MCP_TOOL_TIMEOUT %v",
			attempts*k8sTimeout+backoffSum, attempts, k8sTimeout, backoffSum, toolTimeout)}
	}

	transport := orDefault(getenv("MCP_TRANSPORT"), "streamable-http")
	if transport != "streamable-http" {
		return nil, &configError{msg: fmt.Sprintf("unsupported MCP_TRANSPORT %q: only \"streamable-http\" is supported", transport)}
	}

	allowedNS := parseNSList(getenv("MCP_ALLOWED_NAMESPACES"))
	if len(allowedNS) == 0 {
		return nil, &configError{msg: "MCP_ALLOWED_NAMESPACES is empty: at least one namespace is required (deny-all makes the read tools unusable)"}
	}
	restartNS := parseNSList(getenv("MCP_RESTART_ALLOWED_NAMESPACES"))
	// 契约: 重启域必须 ⊆ 只读域——能写一个读都读不了的命名空间是配置错误 → exit 4。
	for ns := range restartNS {
		if !allowedNS[ns] {
			return nil, &configError{msg: fmt.Sprintf("MCP_RESTART_ALLOWED_NAMESPACES contains %q which is not in MCP_ALLOWED_NAMESPACES", ns)}
		}
	}

	return &config{
		listenAddr:      orDefault(getenv("MCP_LISTEN_ADDR"), ":8080"),
		transport:       transport,
		allowedNS:       allowedNS,
		restartNS:       restartNS,
		protectSelector: strings.TrimSpace(getenv("MCP_RESTART_PROTECT_SELECTOR")),
		toolTimeout:     toolTimeout,
		k8sTimeout:      k8sTimeout,
		k8sServer:       orDefault(getenv("K8S_SERVER"), "https://kubernetes.default.svc:443"),
		k8sTokenFile:    orDefault(getenv("K8S_TOKEN_FILE"), "/var/run/secrets/kubernetes.io/serviceaccount/token"),
		k8sCAFile:       orDefault(getenv("K8S_CA_FILE"), "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"),
	}, nil
}

// logJSON emits one JSON line to stderr. 契约: 固定字段 ts/level/msg，
// 附加键值对按序成对出现；stdout 永不写入（硬约束 4）。
func logJSON(level, msg string, kv ...string) {
	rec := map[string]string{
		"ts":    time.Now().UTC().Format(time.RFC3339Nano),
		"level": level,
		"msg":   msg,
	}
	for i := 0; i+1 < len(kv); i += 2 {
		rec[kv[i]] = kv[i+1]
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	fmt.Fprintln(os.Stderr, string(b))
}

// newMux wires the three endpoints. 契约: /mcp 只接受 POST（GET→405）、
// /healthz 恒 200（进程活着即返回，body 附 k8s API 连通状态，探针不因上游故障摘流）、
// /metrics 输出 Prometheus 文本格式。
func newMux(s *server) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", s.handleMCP)
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/metrics", s.handleMetrics)
	return mux
}

func main() {
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		logJSON("error", "config invalid", "err", err.Error())
		os.Exit(4)
	}
	if cfg.protectSelector == "" {
		logJSON("warn", "MCP_RESTART_PROTECT_SELECTOR is empty: rollout_restart is only constrained by the namespace allowlist; set a selector if core deployments must be protected")
	}

	k8s := newK8sClient(cfg.k8sServer, cfg.k8sTokenFile, cfg.k8sCAFile, cfg.k8sTimeout)
	s := newServer(cfg, k8s)

	httpSrv := &http.Server{
		Addr:              cfg.listenAddr,
		Handler:           newMux(s),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logJSON("info", "listening", "addr", cfg.listenAddr, "version", version, "allowed_ns", strings.Join(keysOf(cfg.allowedNS), ","))
		errCh <- httpSrv.ListenAndServe()
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	select {
	case sig := <-sigCh:
		logJSON("info", "signal received, shutting down", "signal", sig.String())
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(ctx); err != nil {
			logJSON("warn", "graceful shutdown failed", "err", err.Error())
			os.Exit(1)
		}
		logJSON("info", "shutdown complete")
		os.Exit(0)
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			logJSON("error", "listen failed", "err", err.Error())
			os.Exit(1)
		}
		os.Exit(0)
	}
}

// keysOf returns the sorted keys of a set; deterministic order for logs/tests.
func keysOf(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	// 简单插入序不保证确定性；小集合直接排序。
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}
