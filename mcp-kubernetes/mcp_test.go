// 契约: MCP 协议层输入类别覆盖——initialize 版本协商、tools/list 六工具清单、
// tools/call 成功与业务失败（isError）、坏 JSON/-32600/-32601/-32602、GET→405、
// Accept→406、通知→202、越权拒绝不产生 API 调用（03 SEC-06）、工具超时计入 metrics。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// stubK8s is a fake k8sAPI recording every call; handler is injectable per test.
type stubK8s struct {
	mu      sync.Mutex
	calls   []string
	handler func(ctx context.Context, method, path string, body []byte) ([]byte, int, error)
}

func (s *stubK8s) do(ctx context.Context, method, path string, body []byte) ([]byte, int, error) {
	s.mu.Lock()
	s.calls = append(s.calls, method+" "+path)
	s.mu.Unlock()
	if s.handler == nil {
		return nil, http.StatusNotFound, fmt.Errorf("no handler registered")
	}
	return s.handler(ctx, method, path, body)
}

func (s *stubK8s) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

func (s *stubK8s) callsOf(prefix string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// fixtureStub routes paths to the testdata fixtures (官方类型定义生成的样本).
func fixtureStub(t *testing.T) *stubK8s {
	t.Helper()
	read := func(name string) []byte {
		b, err := os.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatalf("read fixture %s: %v", name, err)
		}
		return b
	}
	return &stubK8s{handler: func(_ context.Context, _, path string, _ []byte) ([]byte, int, error) {
		switch {
		case path == "/version":
			return []byte(`{"major":"1","minor":"28"}`), 200, nil
		case strings.HasPrefix(path, "/api/v1/nodes"):
			return read("nodes.json"), 200, nil
		case strings.Contains(path, "/log?"):
			return read("logs.txt"), 200, nil
		case strings.Contains(path, "/events?"):
			return read("events.json"), 200, nil
		case strings.Contains(path, "/replicasets?"):
			return read("replicasets.json"), 200, nil
		case strings.Contains(path, "/deployments/"):
			return read("deployment.json"), 200, nil
		case strings.Contains(path, "/pods?"):
			return read("podlist.json"), 200, nil
		case strings.Contains(path, "/pods/"):
			return read("pod.json"), 200, nil
		default:
			return nil, 404, fmt.Errorf("unexpected path %s", path)
		}
	}}
}

func testConfig(t *testing.T, extra map[string]string) *config {
	t.Helper()
	env := map[string]string{
		"MCP_ALLOWED_NAMESPACES":         "prod,channel,marketing",
		"MCP_RESTART_ALLOWED_NAMESPACES": "channel,marketing",
	}
	for k, v := range extra {
		env[k] = v
	}
	cfg, err := loadConfig(envMap(env))
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	return cfg
}

func newTestServer(t *testing.T, cfg *config, k8s k8sAPI) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(newMux(newServer(cfg, k8s)))
	t.Cleanup(ts.Close)
	return ts
}

// doRPC posts a JSON-RPC request and decodes the response envelope.
func doRPC(t *testing.T, ts *httptest.Server, body string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var m map[string]any
	if len(data) > 0 {
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatalf("decode response %q: %v", data, err)
		}
	}
	return resp.StatusCode, m
}

func rpcErrCode(t *testing.T, m map[string]any) float64 {
	t.Helper()
	e, ok := m["error"].(map[string]any)
	if !ok {
		t.Fatalf("no error object in %v", m)
	}
	return e["code"].(float64)
}

func rpcResultText(m map[string]any) (text string, isError bool) {
	res, _ := m["result"].(map[string]any)
	content, _ := res["content"].([]any)
	if len(content) > 0 {
		c, _ := content[0].(map[string]any)
		text, _ = c["text"].(string)
	}
	isError, _ = res["isError"].(bool)
	return text, isError
}

func TestInitializeEcho(t *testing.T) {
	ts := newTestServer(t, testConfig(t, nil), fixtureStub(t))
	_, m := doRPC(t, ts, `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"0.1"}}}`)
	res := m["result"].(map[string]any)
	if res["protocolVersion"] != "2025-06-18" {
		t.Errorf("protocolVersion = %v", res["protocolVersion"])
	}
	caps := res["capabilities"].(map[string]any)
	if caps["tools"].(map[string]any)["listChanged"] != false {
		t.Errorf("capabilities = %v", caps)
	}
	if res["serverInfo"].(map[string]any)["name"] != "mcp-kubernetes" {
		t.Errorf("serverInfo = %v", res["serverInfo"])
	}
}

func TestInitializeUnknownVersionFallsBack(t *testing.T) {
	ts := newTestServer(t, testConfig(t, nil), fixtureStub(t))
	_, m := doRPC(t, ts, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2099-01-01","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`)
	if got := m["result"].(map[string]any)["protocolVersion"]; got != latestProtocolVersion {
		t.Errorf("protocolVersion = %v, want %s", got, latestProtocolVersion)
	}
}

func TestInitializeMissingParams(t *testing.T) {
	ts := newTestServer(t, testConfig(t, nil), fixtureStub(t))
	_, m := doRPC(t, ts, `{"jsonrpc":"2.0","id":2,"method":"initialize","params":{}}`)
	if code := rpcErrCode(t, m); code != -32602 {
		t.Errorf("error code = %v, want -32602", code)
	}
}

func TestToolsListSixTools(t *testing.T) {
	ts := newTestServer(t, testConfig(t, nil), fixtureStub(t))
	_, m := doRPC(t, ts, `{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{}}`)
	tools := m["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 6 {
		t.Fatalf("tools count = %d, want 6", len(tools))
	}
	want := []string{"get_pod_status", "list_events", "get_pod_logs", "describe_deployment", "get_node_conditions", "rollout_restart"}
	for i, name := range want {
		if tools[i].(map[string]any)["name"] != name {
			t.Errorf("tool[%d] = %v, want %s", i, tools[i].(map[string]any)["name"], name)
		}
	}
	// 03 SEC-19：工具面不含任何 shell/exec 类工具。
	joined := ""
	for _, tool := range tools {
		joined += fmt.Sprintf("%v %v", tool.(map[string]any)["name"], tool.(map[string]any)["description"])
	}
	for _, forbidden := range []string{"shell", "exec", "run_command", "command"} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("tools/list contains forbidden capability %q", forbidden)
		}
	}
}

func TestToolCallSuccess(t *testing.T) {
	ts := newTestServer(t, testConfig(t, nil), fixtureStub(t))
	_, m := doRPC(t, ts, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"get_node_conditions","arguments":{}}}`)
	text, isError := rpcResultText(m)
	if isError {
		t.Fatalf("isError = true, text=%s", text)
	}
	if !strings.Contains(text, "k8s-aiops-01") || !strings.Contains(text, "Ready=True") {
		t.Errorf("text = %q", text)
	}
}

func TestToolCallInvalidJSON(t *testing.T) {
	ts := newTestServer(t, testConfig(t, nil), fixtureStub(t))
	_, m := doRPC(t, ts, `{not json`)
	if code := rpcErrCode(t, m); code != -32700 {
		t.Errorf("error code = %v, want -32700", code)
	}
}

func TestBatchRejected(t *testing.T) {
	ts := newTestServer(t, testConfig(t, nil), fixtureStub(t))
	_, m := doRPC(t, ts, `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`)
	if code := rpcErrCode(t, m); code != -32600 {
		t.Errorf("error code = %v, want -32600", code)
	}
}

func TestUnknownMethod(t *testing.T) {
	ts := newTestServer(t, testConfig(t, nil), fixtureStub(t))
	_, m := doRPC(t, ts, `{"jsonrpc":"2.0","id":5,"method":"resources/list","params":{}}`)
	if code := rpcErrCode(t, m); code != -32601 {
		t.Errorf("error code = %v, want -32601", code)
	}
}

func TestUnknownTool(t *testing.T) {
	ts := newTestServer(t, testConfig(t, nil), fixtureStub(t))
	_, m := doRPC(t, ts, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"run_shell","arguments":{}}}`)
	if code := rpcErrCode(t, m); code != -32602 {
		t.Errorf("error code = %v, want -32602", code)
	}
}

func TestMissingRequiredArgument(t *testing.T) {
	ts := newTestServer(t, testConfig(t, nil), fixtureStub(t))
	_, m := doRPC(t, ts, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"get_pod_status","arguments":{"label_selector":"app=api"}}}`)
	if code := rpcErrCode(t, m); code != -32602 {
		t.Errorf("error code = %v, want -32602", code)
	}
}

func TestGetMethodNotAllowed(t *testing.T) {
	ts := newTestServer(t, testConfig(t, nil), fixtureStub(t))
	resp, err := http.Get(ts.URL + "/mcp")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405", resp.StatusCode)
	}
}

func TestAcceptHeaderRejected(t *testing.T) {
	ts := newTestServer(t, testConfig(t, nil), fixtureStub(t))
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/html")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotAcceptable {
		t.Errorf("status = %d, want 406", resp.StatusCode)
	}
}

func TestNotificationAccepted(t *testing.T) {
	ts := newTestServer(t, testConfig(t, nil), fixtureStub(t))
	status, m := doRPC(t, ts, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if status != http.StatusAccepted {
		t.Errorf("status = %d, want 202", status)
	}
	if len(m) != 0 {
		t.Errorf("notification response body should be empty, got %v", m)
	}
}

// 03 SEC-06：越权调用必须被工具面拒绝，且不产生任何 k8s API 调用。
func TestPolicyDeniedNoAPICall(t *testing.T) {
	stub := fixtureStub(t)
	ts := newTestServer(t, testConfig(t, nil), stub)
	_, m := doRPC(t, ts, `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"rollout_restart","arguments":{"namespace":"core","name":"accounting"}}}`)
	text, isError := rpcResultText(m)
	if !isError || !strings.Contains(text, "MCP_RESTART_ALLOWED_NAMESPACES") {
		t.Fatalf("want policy denial, got isError=%v text=%s", isError, text)
	}
	if n := stub.callCount(); n != 0 {
		t.Errorf("k8s calls = %d, want 0 (SEC-06: policy denial must not touch the API)", n)
	}
}

func TestReadToolNamespaceDeniedNoAPICall(t *testing.T) {
	stub := fixtureStub(t)
	ts := newTestServer(t, testConfig(t, nil), stub)
	_, m := doRPC(t, ts, `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"get_pod_status","arguments":{"namespace":"core","name":"x"}}}`)
	text, isError := rpcResultText(m)
	if !isError || !strings.Contains(text, "MCP_ALLOWED_NAMESPACES") {
		t.Fatalf("want allowlist denial, got isError=%v text=%s", isError, text)
	}
	if n := stub.callCount(); n != 0 {
		t.Errorf("k8s calls = %d, want 0", n)
	}
}

// 工具执行受 MCP_TOOL_TIMEOUT 约束：上游卡死时按超时返回并计入 metrics。
func TestToolTimeoutStatus(t *testing.T) {
	stub := &stubK8s{handler: func(ctx context.Context, _, _ string, _ []byte) ([]byte, int, error) {
		<-ctx.Done()
		return nil, 0, ctx.Err()
	}}
	cfg := testConfig(t, nil)
	cfg.toolTimeout = 30 * time.Millisecond
	ts := newTestServer(t, cfg, stub)
	_, m := doRPC(t, ts, `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"get_node_conditions","arguments":{}}}`)
	text, isError := rpcResultText(m)
	if !isError {
		t.Fatalf("want isError on timeout, text=%s", text)
	}
	resp, err := http.Get(ts.URL + "/metrics")
	if err != nil {
		t.Fatalf("metrics: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `status="timeout"`) {
		t.Errorf("metrics missing timeout status:\n%s", body)
	}
}

func TestHealthzAlways200(t *testing.T) {
	stub := &stubK8s{handler: func(_ context.Context, _, _ string, _ []byte) ([]byte, int, error) {
		return nil, 0, fmt.Errorf("api server down")
	}}
	ts := newTestServer(t, testConfig(t, nil), stub)
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("healthz: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (probe must not fail on upstream outage)", resp.StatusCode)
	}
	if !strings.Contains(string(body), `"k8s_api":"unreachable"`) {
		t.Errorf("body = %s", body)
	}
}
