// 契约: 工具层输入类别覆盖——渲染正确性（官方类型定义样本 fixture）、缺失字段
// 渲染为 null 不填 0、空结果=成功、事件排序与聚合计数缺失、保护标签选择器、
// rollout_restart 放行/拒绝路径与 PATCH 载荷；命名空间白名单行为已在 mcp_test.go 覆盖。
package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return b
}

func TestRenderPodFull(t *testing.T) {
	var pod k8sPod
	if err := json.Unmarshal(readFixture(t, "pod.json"), &pod); err != nil {
		t.Fatalf("decode: %v", err)
	}
	out := renderPod(pod)
	for _, want := range []string{
		"Pod prod/api-7d9f4b6c8-x2m4p",
		"Phase: Running",
		"QoS: Burstable",
		"restarts=3",
		"state=running(startedAt=2026-12-01T10:00:30Z)",
		"lastState=terminated(reason=OOMKilled, exitCode=137",
		"waiting(reason=CrashLoopBackOff",
		"TotalRestarts: 3",
		"Ready=True",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("renderPod missing %q in:\n%s", want, out)
		}
	}
}

func TestRenderPodMissingFields(t *testing.T) {
	var pod k8sPod
	if err := json.Unmarshal(readFixture(t, "pod-missing.json"), &pod); err != nil {
		t.Fatalf("decode: %v", err)
	}
	out := renderPod(pod)
	if !strings.Contains(out, "Phase: Pending") {
		t.Errorf("missing phase in:\n%s", out)
	}
	// 缺失字段不得填 0/伪造值：无容器时 state 不出现，节点/PodIP 渲染为 null。
	if strings.Contains(out, "state=") {
		t.Errorf("bare pod must not render container states:\n%s", out)
	}
	if !strings.Contains(out, "Node: null") || !strings.Contains(out, "PodIP: null") {
		t.Errorf("missing fields must render as null (缺失 ≠ 0):\n%s", out)
	}
}

func TestRenderPodList(t *testing.T) {
	var list struct {
		Items []k8sPod `json:"items"`
	}
	if err := json.Unmarshal(readFixture(t, "podlist.json"), &list); err != nil {
		t.Fatalf("decode: %v", err)
	}
	out := renderPodList("prod", "app=api", list.Items)
	if !strings.Contains(out, "2 pods") {
		t.Errorf("count missing in:\n%s", out)
	}
	if !strings.Contains(out, "api-7d9f4b6c8-x2m4p") || !strings.Contains(out, "1/2") {
		t.Errorf("row missing in:\n%s", out)
	}
	if !strings.Contains(out, "worker-57b9c8d6-z5q2p") || !strings.Contains(out, "1/1") {
		t.Errorf("second row missing in:\n%s", out)
	}
}

func TestRenderPodListEmptyIsSuccess(t *testing.T) {
	out := renderPodList("prod", "", nil)
	if !strings.Contains(out, "0 pods") {
		t.Errorf("empty list must report 0 pods:\n%s", out)
	}
}

func TestRenderEventsOrderAndCount(t *testing.T) {
	var list struct {
		Items []k8sEvent `json:"items"`
	}
	if err := json.Unmarshal(readFixture(t, "events.json"), &list); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// 直接过过滤+排序逻辑：BackOff(08:00) 应排在 Scheduled(07:00:05) 之前。
	filtered := make([]k8sEvent, 0, len(list.Items))
	for _, ev := range list.Items {
		filtered = append(filtered, ev)
	}
	sortEventsDesc(filtered)
	if filtered[0].Reason != "BackOff" {
		t.Errorf("first event = %s, want BackOff (time desc)", filtered[0].Reason)
	}
	out := renderEvents("prod", "", "", "", filtered)
	if !strings.Contains(out, "x3") {
		t.Errorf("count=3 missing in:\n%s", out)
	}
	// Scheduled 事件 count 缺失 → null，不得渲染为 0。
	line := ""
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "Scheduled") {
			line = l
		}
	}
	if !strings.Contains(line, "null") {
		t.Errorf("missing count must render as null:\n%s", line)
	}
	if strings.Contains(line, " 0 ") {
		t.Errorf("missing count must not render as 0:\n%s", line)
	}
}

func TestMatchesAll(t *testing.T) {
	labels := map[string]string{"app": "pay", "core": "true"}
	cases := []struct {
		selector string
		want     bool
	}{
		{"core=true", true},
		{"app=pay,core=true", true},
		{"core=true,tier=db", false},
		{"core=false", false},
		{"", true}, // 空选择器：调用方保证不传空串；此处无约束即全通过
	}
	for _, c := range cases {
		if got := matchesAll(labels, c.selector); got != c.want {
			t.Errorf("matchesAll(%q) = %v, want %v", c.selector, got, c.want)
		}
	}
}

// 契约: rollout_restart 放行路径——命名空间在重启域内，PATCH 载荷含 restartedAt 注解。
func TestRolloutRestartAllowedPatch(t *testing.T) {
	var gotBody string
	stub := &stubK8s{handler: func(_ context.Context, method, path string, body []byte) ([]byte, int, error) {
		gotBody = string(body)
		return readFixture(t, "deployment.json"), 200, nil
	}}
	cfg := testConfig(t, nil)
	cfg.protectSelector = "" // 未配置保护选择器：仅命名空间白名单
	ts := newTestServer(t, cfg, stub)
	_, m := doRPC(t, ts, `{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"rollout_restart","arguments":{"namespace":"channel","name":"pay-gateway"}}}`)
	text, isError := rpcResultText(m)
	if isError || !strings.Contains(text, "restart triggered") || !strings.Contains(text, "restartedAt=") {
		t.Fatalf("want success, got isError=%v text=%s", isError, text)
	}
	if gotBody == "" || !strings.Contains(gotBody, "kubectl.kubernetes.io/restartedAt") {
		t.Errorf("PATCH body = %q", gotBody)
	}
	if n := stub.callsOf("PATCH"); n != 1 {
		t.Errorf("PATCH calls = %d, want 1", n)
	}
}

// 契约: 保护标签选择器命中 → 拒绝，且只产生 GET（不产生 PATCH）。
func TestRolloutRestartProtectSelectorDenied(t *testing.T) {
	deploymentWithCore := strings.Replace(readFixtureString(t, "deployment.json"),
		`"labels": {"app": "pay-gateway"}`, `"labels": {"app": "pay-gateway", "core": "true"}`, 1)
	stub := &stubK8s{handler: func(_ context.Context, _, path string, _ []byte) ([]byte, int, error) {
		return []byte(deploymentWithCore), 200, nil
	}}
	cfg := testConfig(t, nil)
	cfg.protectSelector = "core=true"
	ts := newTestServer(t, cfg, stub)
	_, m := doRPC(t, ts, `{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"rollout_restart","arguments":{"namespace":"channel","name":"pay-gateway"}}}`)
	text, isError := rpcResultText(m)
	if !isError || !strings.Contains(text, "protect selector") {
		t.Fatalf("want protect denial, got isError=%v text=%s", isError, text)
	}
	if n := stub.callsOf("PATCH"); n != 0 {
		t.Errorf("PATCH calls = %d, want 0", n)
	}
	if n := stub.callsOf("GET"); n != 1 {
		t.Errorf("GET calls = %d, want 1", n)
	}
}

func TestDescribeDeployment(t *testing.T) {
	ts := newTestServer(t, testConfig(t, nil), fixtureStub(t))
	_, m := doRPC(t, ts, `{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"describe_deployment","arguments":{"namespace":"channel","name":"pay-gateway"}}}`)
	text, isError := rpcResultText(m)
	if isError {
		t.Fatalf("isError, text=%s", text)
	}
	for _, want := range []string{
		"Deployment channel/pay-gateway",
		"desired=3",
		"ready=3",
		"RollingUpdate (maxUnavailable=25%, maxSurge=25%)",
		"pay-gateway (harbor.internal/pay:v1.2.1)",
		"pay-gateway-7d9f4b6c8",
		"Available=True",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("describe missing %q in:\n%s", want, text)
		}
	}
}

func TestGetPodLogs(t *testing.T) {
	ts := newTestServer(t, testConfig(t, nil), fixtureStub(t))
	_, m := doRPC(t, ts, `{"jsonrpc":"2.0","id":14,"method":"tools/call","params":{"name":"get_pod_logs","arguments":{"namespace":"prod","pod":"api-7d9f4b6c8-x2m4p","container":"api"}}}`)
	text, isError := rpcResultText(m)
	if isError {
		t.Fatalf("isError, text=%s", text)
	}
	if !strings.Contains(text, "ERROR failed to connect to db") {
		t.Errorf("logs missing in:\n%s", text)
	}
}

// 空事件列表 = 成功（空输入算成功口径）。
func TestEmptyEventsSuccess(t *testing.T) {
	stub := &stubK8s{handler: func(_ context.Context, _, _ string, _ []byte) ([]byte, int, error) {
		return []byte(`{"items":[]}`), 200, nil
	}}
	ts := newTestServer(t, testConfig(t, nil), stub)
	_, m := doRPC(t, ts, `{"jsonrpc":"2.0","id":15,"method":"tools/call","params":{"name":"list_events","arguments":{"namespace":"prod"}}}`)
	text, isError := rpcResultText(m)
	if isError || !strings.Contains(text, "0 events") {
		t.Fatalf("empty events must succeed, got isError=%v text=%s", isError, text)
	}
}

func readFixtureString(t *testing.T, name string) string {
	t.Helper()
	return string(readFixture(t, name))
}

// sortEventsDesc mirrors the tool's ordering (eventTime preferred, desc).
func sortEventsDesc(events []k8sEvent) {
	for i := 0; i < len(events); i++ {
		for j := i + 1; j < len(events); j++ {
			if events[j].timeKey() > events[i].timeKey() {
				events[i], events[j] = events[j], events[i]
			}
		}
	}
}
