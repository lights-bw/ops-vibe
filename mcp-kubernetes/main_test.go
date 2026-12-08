// 契约: loadConfig 的输入类别覆盖——默认值、非法时长、空白名单、重启域越界、
// 重试预算超上游 deadline、非法传输类型；每类断言各自错误路径（exit 4 语义）。
package main

import (
	"strings"
	"testing"
	"time"
)

func envMap(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

func TestLoadConfigDefaults(t *testing.T) {
	cfg, err := loadConfig(envMap(map[string]string{"MCP_ALLOWED_NAMESPACES": "prod,channel"}))
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.listenAddr != ":8080" {
		t.Errorf("listenAddr = %q, want :8080", cfg.listenAddr)
	}
	if cfg.toolTimeout != 10*time.Second {
		t.Errorf("toolTimeout = %v, want 10s", cfg.toolTimeout)
	}
	if cfg.k8sTimeout != 2*time.Second {
		t.Errorf("k8sTimeout = %v, want 2s", cfg.k8sTimeout)
	}
	if cfg.transport != "streamable-http" {
		t.Errorf("transport = %q", cfg.transport)
	}
	if !cfg.allowedNS["prod"] || !cfg.allowedNS["channel"] {
		t.Errorf("allowedNS = %v, want prod+channel", cfg.allowedNS)
	}
	if len(cfg.restartNS) != 0 {
		t.Errorf("restartNS should default to empty, got %v", cfg.restartNS)
	}
	if cfg.k8sServer != "https://kubernetes.default.svc:443" {
		t.Errorf("k8sServer = %q", cfg.k8sServer)
	}
	if cfg.protectSelector != "" {
		t.Errorf("protectSelector should default to empty, got %q", cfg.protectSelector)
	}
}

func TestLoadConfigInvalidToolTimeout(t *testing.T) {
	_, err := loadConfig(envMap(map[string]string{"MCP_ALLOWED_NAMESPACES": "prod", "MCP_TOOL_TIMEOUT": "abc"}))
	if err == nil || !strings.Contains(err.Error(), "MCP_TOOL_TIMEOUT") {
		t.Fatalf("want MCP_TOOL_TIMEOUT error, got %v", err)
	}
}

func TestLoadConfigInvalidK8sTimeout(t *testing.T) {
	_, err := loadConfig(envMap(map[string]string{"MCP_ALLOWED_NAMESPACES": "prod", "K8S_TIMEOUT": "0s"}))
	if err == nil || !strings.Contains(err.Error(), "K8S_TIMEOUT") {
		t.Fatalf("want K8S_TIMEOUT error, got %v", err)
	}
}

func TestLoadConfigEmptyAllowlist(t *testing.T) {
	_, err := loadConfig(envMap(map[string]string{"MCP_ALLOWED_NAMESPACES": " , "}))
	if err == nil || !strings.Contains(err.Error(), "MCP_ALLOWED_NAMESPACES") {
		t.Fatalf("want allowlist error, got %v", err)
	}
}

func TestLoadConfigRestartNSOutsideAllowlist(t *testing.T) {
	_, err := loadConfig(envMap(map[string]string{
		"MCP_ALLOWED_NAMESPACES":         "prod",
		"MCP_RESTART_ALLOWED_NAMESPACES": "channel",
	}))
	if err == nil || !strings.Contains(err.Error(), "MCP_RESTART_ALLOWED_NAMESPACES") {
		t.Fatalf("want restart-ns subset error, got %v", err)
	}
}

func TestLoadConfigBudgetExceeded(t *testing.T) {
	// 3×4s + 750ms = 12.75s ≥ 10s → 自相矛盾，启动期拒绝。
	_, err := loadConfig(envMap(map[string]string{
		"MCP_ALLOWED_NAMESPACES": "prod",
		"MCP_TOOL_TIMEOUT":       "10s",
		"K8S_TIMEOUT":            "4s",
	}))
	if err == nil || !strings.Contains(err.Error(), "budget") {
		t.Fatalf("want budget error, got %v", err)
	}
}

func TestLoadConfigUnsupportedTransport(t *testing.T) {
	_, err := loadConfig(envMap(map[string]string{"MCP_ALLOWED_NAMESPACES": "prod", "MCP_TRANSPORT": "stdio"}))
	if err == nil || !strings.Contains(err.Error(), "MCP_TRANSPORT") {
		t.Fatalf("want transport error, got %v", err)
	}
}

func TestParseNSList(t *testing.T) {
	empty := parseNSList("")
	if len(empty) != 0 {
		t.Errorf("empty list should yield empty set, got %v", empty)
	}
	set := parseNSList(" prod , channel ,prod ")
	if len(set) != 2 || !set["prod"] || !set["channel"] {
		t.Errorf("parseNSList = %v, want {prod, channel}", set)
	}
}
