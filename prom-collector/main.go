// Command prom-collector is a Prometheus exporter that scrapes the local
// kubelet /stats/summary endpoint and exposes node/container metrics on
// /metrics. Stdlib only, no third-party dependencies.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"
)

const version = "0.1.0"

// scrapeBudget 是单次抓取总预算：attempts=1 × KUBELET_TIMEOUT 必须 ≤ 8s，
// 小于 Prometheus 默认 scrape_timeout 10s（留 2s 余量）；超预算在启动期报 exit 4
const scrapeBudget = 8 * time.Second

// config holds all runtime settings, resolved from environment variables.
type config struct {
	listenAddr  string
	kubeletURL  string
	caFile      string
	tokenFile   string
	insecureTLS bool
	nodeName    string
	timeout     time.Duration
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

// loadConfig reads configuration from the environment; getenv is injectable
// for tests. Returns a *configError for invalid input (exit code 4).
func loadConfig(getenv func(string) string) (*config, error) {
	timeoutRaw := orDefault(getenv("KUBELET_TIMEOUT"), "5s")
	timeout, err := time.ParseDuration(timeoutRaw)
	if err != nil || timeout <= 0 {
		return nil, &configError{msg: fmt.Sprintf("invalid KUBELET_TIMEOUT %q: %v", timeoutRaw, err)}
	}
	// 启动期预算断言：attempts=1 时单次超时即总预算，超预算参数自相矛盾 → exit 4
	if timeout > scrapeBudget {
		return nil, &configError{msg: fmt.Sprintf("KUBELET_TIMEOUT %q exceeds scrape budget %s (attempts=1; Prometheus default scrape_timeout is 10s)", timeoutRaw, scrapeBudget)}
	}
	portRaw := orDefault(getenv("KUBELET_PORT"), "10250")
	port, err := strconv.Atoi(portRaw)
	if err != nil || port < 1 || port > 65535 {
		return nil, &configError{msg: fmt.Sprintf("invalid KUBELET_PORT %q: must be 1-65535", portRaw)}
	}
	insecureRaw := orDefault(getenv("KUBELET_INSECURE_TLS"), "false")
	var insecureTLS bool
	switch insecureRaw {
	case "true":
		insecureTLS = true
	case "false":
		insecureTLS = false
	default:
		return nil, &configError{msg: fmt.Sprintf("invalid KUBELET_INSECURE_TLS %q: must be \"true\" or \"false\"", insecureRaw)}
	}
	host := orDefault(getenv("KUBELET_HOST"), "127.0.0.1")
	return &config{
		listenAddr:  orDefault(getenv("LISTEN_ADDR"), ":9100"),
		kubeletURL:  fmt.Sprintf("https://%s:%d/stats/summary", host, port),
		caFile:      orDefault(getenv("CA_FILE"), "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"),
		tokenFile:   orDefault(getenv("TOKEN_FILE"), "/var/run/secrets/kubernetes.io/serviceaccount/token"),
		insecureTLS: insecureTLS,
		nodeName:    getenv("NODE_NAME"),
		timeout:     timeout,
	}, nil
}

// jsonLogger writes JSON-lines logs with fixed fields to stderr.
type jsonLogger struct{ w io.Writer }

func newJSONLogger(w io.Writer) *jsonLogger { return &jsonLogger{w: w} }

func (l *jsonLogger) log(level, event, msg string, fields map[string]string) {
	m := map[string]string{
		"ts":    time.Now().UTC().Format(time.RFC3339),
		"level": level,
		"event": event,
		"msg":   msg,
	}
	for k, v := range fields {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	fmt.Fprintln(l.w, string(b))
}

// exporter 无隐式全局状态：fetcher/log/nodeName 由 run 注入，errors 计数随实例走
type exporter struct {
	fetcher  *Fetcher
	log      *jsonLogger
	nodeName string
	errors   atomic.Uint64
}

func (e *exporter) serveMetrics(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	// 契约: 单次抓取总预算 scrapeBudget（attempts=1 × 超时 ≤ 8s < Prometheus 默认
	// scrape_timeout 10s；超预算组合已在启动期断言 exit 4）
	ctx, cancel := context.WithTimeout(r.Context(), scrapeBudget)
	defer cancel()
	sum, err := e.fetcher.Fetch(ctx)

	// 契约: 恒 200——非 2xx 时 Prometheus 丢弃 body、只合成 up=0，会丢失全部 series；
	// 抓取成败改由 prom_collector_scrape_success 表达；每个 family 的 HELP/TYPE/样本
	// 连续成组；失败路径不发 503 空 body。
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	durationSec := time.Since(start).Seconds()
	success := 0
	if err != nil {
		e.errors.Add(1)
		e.log.log("error", "scrape", "kubelet fetch failed", map[string]string{
			"error": err.Error(), "duration_ms": strconv.Itoa(int(durationSec * 1000)),
		})
	} else {
		success = 1
		e.log.log("info", "scrape", "scrape ok", map[string]string{
			"pods": strconv.Itoa(len(sum.Pods)), "duration_ms": strconv.Itoa(int(durationSec * 1000)),
		})
	}
	fmt.Fprint(w, "# HELP prom_collector_scrape_success Whether the kubelet scrape succeeded (1) or failed (0).\n")
	fmt.Fprintf(w, "# TYPE prom_collector_scrape_success gauge\nprom_collector_scrape_success %d\n", success)
	fmt.Fprint(w, "# HELP prom_collector_scrape_duration_seconds Time spent scraping the kubelet.\n")
	fmt.Fprintf(w, "# TYPE prom_collector_scrape_duration_seconds gauge\nprom_collector_scrape_duration_seconds %s\n", strconv.FormatFloat(durationSec, 'f', 6, 64))
	fmt.Fprint(w, "# HELP prom_collector_scrape_errors_total Total number of kubelet scrape failures since start.\n")
	fmt.Fprintf(w, "# TYPE prom_collector_scrape_errors_total counter\nprom_collector_scrape_errors_total %d\n", e.errors.Load())
	fmt.Fprint(w, "# HELP prom_collector_build_info Build information of the exporter.\n")
	fmt.Fprintf(w, "# TYPE prom_collector_build_info gauge\nprom_collector_build_info{version=%q} 1\n", version)
	if err == nil {
		renderMetrics(w, sum, e.nodeName)
		if ts, terr := time.Parse(time.RFC3339, sum.Node.CPU.Time); terr == nil {
			// kubelet 自身采样时间——统计时间 ≠ 采集时间（硬约束：保留原始采样时间）
			fmt.Fprint(w, "# HELP prom_collector_scrape_last_stat_timestamp_seconds Timestamp of the kubelet's own sample time.\n")
			fmt.Fprintf(w, "# TYPE prom_collector_scrape_last_stat_timestamp_seconds gauge\nprom_collector_scrape_last_stat_timestamp_seconds %s\n", strconv.FormatFloat(float64(ts.UnixNano())/1e9, 'f', 3, 64))
		}
	}
}

// run boots the exporter. Exit codes: 0 clean shutdown, 3 retriable failure
// (missing CA/token, listen failure), 4 invalid config (handled in main).
func run(cfg *config, stderr io.Writer) int {
	log := newJSONLogger(stderr)

	// 契约: insecure=false 时用 CA_FILE 校验 kubelet 证书；kubeadm 默认 kubelet serving
	// 证书为自签、链不到集群 CA（metrics-server 默认 insecure 同因），经 openssl s_client
	// 确认 issuer/SAN 后可置 KUBELET_INSECURE_TLS=true 跳过校验
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.insecureTLS {
		tlsCfg.InsecureSkipVerify = true
		log.log("warn", "startup", "kubelet TLS verification disabled", nil)
	} else {
		caPEM, err := os.ReadFile(cfg.caFile)
		if err != nil {
			log.log("error", "startup", "read CA failed", map[string]string{"path": cfg.caFile, "error": err.Error()})
			return 3
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			log.log("error", "startup", "parse CA failed", map[string]string{"path": cfg.caFile})
			return 3
		}
		tlsCfg.RootCAs = pool
	}

	// 启动期只做可读性告警；token 每次请求前由 Fetcher 重读（kubelet 在 80% 寿命时轮转文件）
	if cfg.tokenFile != "" {
		if _, err := os.ReadFile(cfg.tokenFile); err != nil {
			log.log("warn", "startup", "token file unreadable, requests will be sent without auth", map[string]string{"path": cfg.tokenFile, "error": err.Error()})
		}
	}

	client := &http.Client{
		Timeout: cfg.timeout,
		Transport: &http.Transport{
			TLSClientConfig: tlsCfg,
		},
	}
	e := &exporter{
		fetcher:  &Fetcher{client: client, url: cfg.kubeletURL, tokenFile: cfg.tokenFile, backoff: 500 * time.Millisecond},
		log:      log,
		nodeName: cfg.nodeName,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", e.serveMetrics)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "prom-collector %s (kubelet: %s)\n", version, cfg.kubeletURL)
	})

	srv := &http.Server{Addr: cfg.listenAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	log.log("info", "startup", "server listening", map[string]string{
		"addr": cfg.listenAddr, "kubelet": cfg.kubeletURL, "version": version,
	})

	select {
	case <-ctx.Done():
		shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shCtx); err != nil {
			log.log("warn", "shutdown", "graceful shutdown failed", map[string]string{"error": err.Error()})
		}
		log.log("info", "shutdown", "server stopped", nil)
		return 0
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return 0
		}
		log.log("error", "startup", "listen failed", map[string]string{"error": err.Error()})
		return 3
	}
}

func main() {
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		var ce *configError
		if errors.As(err, &ce) {
			newJSONLogger(os.Stderr).log("error", "config", ce.msg, nil)
			os.Exit(4)
		}
		newJSONLogger(os.Stderr).log("error", "config", err.Error(), nil)
		os.Exit(3)
	}
	os.Exit(run(cfg, os.Stderr))
}
