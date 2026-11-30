package main

// 契约: 用 expfmt（prometheus/common）严格解析器校验 /metrics 输出——
// 重复 HELP/TYPE、样本不连续、类型不符都会被拒收，这是 exposition 规范的
// 唯一自动化验收手段（test-only 依赖，不进镜像，CLAUDE.md 已批准）。

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

func TestMetricsExpositionCompliant(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, sampleSummary)
	}))
	defer ts.Close()

	e := &exporter{fetcher: newTestFetcher(ts), log: newJSONLogger(io.Discard), nodeName: "node-1"}
	rec := httptest.NewRecorder()
	e.serveMetrics(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(strings.NewReader(rec.Body.String()))
	if err != nil {
		t.Fatalf("expfmt strict parse failed: %v", err)
	}
	want := map[string]string{
		"node_cpu_usage_nano_cores":              "GAUGE",
		"node_cpu_usage_seconds_total":           "COUNTER",
		"node_memory_working_set_bytes":          "GAUGE",
		"node_network_receive_bytes_total":       "COUNTER",
		"container_cpu_usage_seconds_total":      "COUNTER",
		"container_memory_usage_bytes":           "GAUGE",
		"pod_cpu_usage_nano_cores":               "GAUGE",
		"pod_network_transmit_bytes_total":       "COUNTER",
		"prom_collector_scrape_success":          "GAUGE",
		"prom_collector_scrape_errors_total":     "COUNTER",
		"prom_collector_scrape_duration_seconds": "GAUGE",
		"prom_collector_build_info":              "GAUGE",
	}
	for name, typ := range want {
		fam, ok := families[name]
		if !ok {
			t.Errorf("family %s missing", name)
			continue
		}
		if fam.GetType().String() != typ {
			t.Errorf("family %s type = %s, want %s", name, fam.GetType(), typ)
		}
	}
	// 容器级网络在原理上不存在，必须零样本
	if _, ok := families["container_network_receive_bytes_total"]; ok {
		t.Errorf("container-level network family must not exist")
	}
}
