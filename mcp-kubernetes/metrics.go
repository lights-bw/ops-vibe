// metrics.go: in-process metrics registry + Prometheus text exposition (0.0.4).
// 契约: 无隐式全局状态——registry 由 newServer 注入，工具层经 server.metrics 记录；
// 输出按工具名/状态字典序排序，保证抓取 diff 稳定；stdout 不输出，仅 HTTP 响应。
// 自身健康指标供 monitoring-self 区分「组件挂了」与「上游挂了」（七维第 5 维）：
// mcp_tools_call_total{status} 失败率即 01 §8.1 的 SLI 判据（<2%）。
package main

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// counterMap maps a series key (e.g. "tool/status") to an atomic counter.
type counterMap struct {
	mu sync.Mutex
	m  map[string]*atomic.Uint64
}

func newCounterMap() *counterMap {
	return &counterMap{m: make(map[string]*atomic.Uint64)}
}

func (c *counterMap) add(key string, delta uint64) {
	c.mu.Lock()
	ctr, ok := c.m[key]
	if !ok {
		ctr = &atomic.Uint64{}
		c.m[key] = ctr
	}
	c.mu.Unlock()
	ctr.Add(delta)
}

// snapshot returns sorted key/value pairs (deterministic output order).
func (c *counterMap) snapshot() map[string]uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]uint64, len(c.m))
	for k, v := range c.m {
		out[k] = v.Load()
	}
	return out
}

type metrics struct {
	toolCalls  *counterMap // key "tool\x00status" → count
	toolDurSum *counterMap // key "tool" → nanoseconds
	toolDurCnt *counterMap // key "tool" → call count
	k8sReqs    *counterMap // key "status" → count
	start      time.Time
}

func newMetrics() *metrics {
	return &metrics{
		toolCalls:  newCounterMap(),
		toolDurSum: newCounterMap(),
		toolDurCnt: newCounterMap(),
		k8sReqs:    newCounterMap(),
		start:      time.Now(),
	}
}

// recordTool counts one tool call with its outcome and duration.
func (m *metrics) recordTool(tool, status string, dur time.Duration) {
	m.toolCalls.add(tool+"\x00"+status, 1)
	m.toolDurSum.add(tool, uint64(dur))
	m.toolDurCnt.add(tool, 1)
}

// recordK8s counts one API request by outcome (ok/forbidden/timeout/error).
func (m *metrics) recordK8s(status string) {
	m.k8sReqs.add(status, 1)
}

// sortedKeys returns map keys sorted lexicographically.
func sortedKeys(m map[string]uint64) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// render builds the full Prometheus text exposition.
func (m *metrics) render() string {
	var b strings.Builder

	// mcp_tools_call_total{tool,status}
	b.WriteString("# HELP mcp_tools_call_total Total MCP tool calls by tool and outcome.\n")
	b.WriteString("# TYPE mcp_tools_call_total counter\n")
	toolSnap := m.toolCalls.snapshot()
	for _, k := range sortedKeys(toolSnap) {
		parts := strings.SplitN(k, "\x00", 2)
		b.WriteString(fmt.Sprintf("mcp_tools_call_total{tool=%q,status=%q} %d\n", parts[0], parts[1], toolSnap[k]))
	}

	// mcp_tools_call_duration_seconds_sum / _count per tool
	b.WriteString("# HELP mcp_tools_call_duration_seconds_sum Total time spent in tool calls, per tool.\n")
	b.WriteString("# TYPE mcp_tools_call_duration_seconds_sum counter\n")
	sumSnap := m.toolDurSum.snapshot()
	for _, k := range sortedKeys(sumSnap) {
		b.WriteString(fmt.Sprintf("mcp_tools_call_duration_seconds_sum{tool=%q} %.6f\n", k, float64(sumSnap[k])/1e9))
	}
	b.WriteString("# HELP mcp_tools_call_duration_seconds_count Number of tool calls, per tool.\n")
	b.WriteString("# TYPE mcp_tools_call_duration_seconds_count counter\n")
	cntSnap := m.toolDurCnt.snapshot()
	for _, k := range sortedKeys(cntSnap) {
		b.WriteString(fmt.Sprintf("mcp_tools_call_duration_seconds_count{tool=%q} %d\n", k, cntSnap[k]))
	}

	// mcp_k8s_requests_total{status}
	b.WriteString("# HELP mcp_k8s_requests_total Kubernetes API requests by outcome.\n")
	b.WriteString("# TYPE mcp_k8s_requests_total counter\n")
	reqSnap := m.k8sReqs.snapshot()
	for _, k := range sortedKeys(reqSnap) {
		b.WriteString(fmt.Sprintf("mcp_k8s_requests_total{status=%q} %d\n", k, reqSnap[k]))
	}

	// build info + uptime
	b.WriteString("# HELP mcp_build_info Build metadata.\n")
	b.WriteString("# TYPE mcp_build_info gauge\n")
	b.WriteString(fmt.Sprintf("mcp_build_info{version=%q} 1\n", version))
	b.WriteString("# HELP mcp_uptime_seconds Seconds since process start.\n")
	b.WriteString("# TYPE mcp_uptime_seconds gauge\n")
	b.WriteString(strconv.FormatInt(int64(time.Since(m.start).Seconds()), 10) + "\n")

	return b.String()
}
