// 契约: /metrics 自身健康指标——工具调用按 status 计数（success/policy_denied/invalid_args）、
// k8s 请求按结果计数、输出含版本信息；抓取方靠它区分「组件挂了」与「上游挂了」（七维第 5 维）。
package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestMetricsAfterCalls(t *testing.T) {
	stub := &stubK8s{handler: func(_ context.Context, _, path string, _ []byte) ([]byte, int, error) {
		return []byte(`{"items":[]}`), 200, nil
	}}
	ts := newTestServer(t, testConfig(t, nil), stub)

	doRPC(t, ts, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_pod_status","arguments":{"namespace":"prod","name":"a"}}}`)
	doRPC(t, ts, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_pod_status","arguments":{"namespace":"prod","name":"b"}}}`)
	doRPC(t, ts, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"rollout_restart","arguments":{"namespace":"core","name":"x"}}}`)
	doRPC(t, ts, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"list_events"}}`) // 缺参数 → invalid_args

	resp, err := http.Get(ts.URL + "/metrics")
	if err != nil {
		t.Fatalf("metrics: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	out := string(body)

	for _, want := range []string{
		`mcp_tools_call_total{tool="get_pod_status",status="success"} 2`,
		`mcp_tools_call_total{tool="rollout_restart",status="policy_denied"} 1`,
		`mcp_tools_call_total{tool="list_events",status="invalid_args"} 1`,
		`mcp_tools_call_duration_seconds_count{tool="get_pod_status"} 2`,
		`mcp_k8s_requests_total{status="ok"} 2`,
		`mcp_build_info{version="0.1.0"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics missing %q in:\n%s", want, out)
		}
	}
	if !strings.Contains(resp.Header.Get("Content-Type"), "text/plain") {
		t.Errorf("Content-Type = %q", resp.Header.Get("Content-Type"))
	}
}
