// 验收口径 N/A 声明：本任务是常驻 HTTP 服务，无文件/标准输入——
// 「正常输入/空输入/路径错/脏行」四类场景不适用；测试按服务类任务的实际
// 输入类别覆盖：正常抓取、kubelet 不可达、401 token 自愈、配置非法（退出码 4）。
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// sampleSummary 基于 kubelet stats/v1alpha1 官方字段集构造，含两类样本：
// c1 字段齐全、c2 缺 usageCoreNanoSeconds/usageBytes（验证 nil 跳过）。
// 硬约束 15：待真实 kubelet /stats/summary 捕获样本替换为权威 fixture。
const sampleSummary = `{
  "node": {
    "nodeName": "node-1",
    "cpu": {"time": "2026-11-30T02:00:00Z", "usageNanoCores": 123456789, "usageCoreNanoSeconds": 1234567890123},
    "memory": {"time": "2026-11-30T02:00:00Z", "usageBytes": 987654321, "workingSetBytes": 876543210},
    "network": {"time": "2026-11-30T02:00:00Z", "rxBytes": 111, "txBytes": 222}
  },
  "pods": [
    {
      "podRef": {"name": "pod-a", "namespace": "ns-1", "uid": "uid-a"},
      "cpu": {"usageNanoCores": 5000, "usageCoreNanoSeconds": 5000000000},
      "memory": {"usageBytes": 6000, "workingSetBytes": 5000},
      "network": {"rxBytes": 100, "txBytes": 200},
      "containers": [
        {"name": "c1",
         "cpu": {"usageNanoCores": 1000, "usageCoreNanoSeconds": 1000000000},
         "memory": {"usageBytes": 2500, "workingSetBytes": 2000}},
        {"name": "c2",
         "cpu": {"usageNanoCores": 3000},
         "memory": {"workingSetBytes": 4000}}
      ]
    }
  ]
}`

func u64(v uint64) *uint64 { return &v }

func newTestFetcher(ts *httptest.Server) *Fetcher {
	return &Fetcher{client: ts.Client(), url: ts.URL + "/stats/summary", backoff: time.Millisecond}
}

func TestFetcherSuccess(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, sampleSummary)
	}))
	defer ts.Close()

	sum, err := newTestFetcher(ts).Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if sum.Node.NodeName != "node-1" {
		t.Errorf("NodeName = %q, want node-1", sum.Node.NodeName)
	}
	if v := sum.Node.CPU.UsageNanoCores; v == nil || *v != 123456789 {
		t.Errorf("usageNanoCores = %v, want 123456789", v)
	}
	if v := sum.Node.CPU.UsageCoreNanoSeconds; v == nil || *v != 1234567890123 {
		t.Errorf("usageCoreNanoSeconds = %v, want 1234567890123", v)
	}
	if len(sum.Pods) != 1 || len(sum.Pods[0].Containers) != 2 {
		t.Fatalf("unexpected pods/containers: %+v", sum.Pods)
	}
	if got := sum.Pods[0].Containers[1].Memory.WorkingSetBytes; got == nil || *got != 4000 {
		t.Errorf("container c2 workingSet = %v, want 4000", got)
	}
	// 缺失字段必须解码为 nil（缺失 ≠ 0）：c2 无 usageCoreNanoSeconds / usageBytes
	if v := sum.Pods[0].Containers[1].CPU.UsageCoreNanoSeconds; v != nil {
		t.Errorf("c2 usageCoreNanoSeconds = %d, want nil (field absent)", *v)
	}
	if v := sum.Pods[0].Containers[1].Memory.UsageBytes; v != nil {
		t.Errorf("c2 usageBytes = %d, want nil (field absent)", *v)
	}
	if sum.Pods[0].PodRef.UID != "uid-a" {
		t.Errorf("PodRef.UID = %q, want uid-a", sum.Pods[0].PodRef.UID)
	}
}

func TestFetcherNoRetryOnTransient(t *testing.T) {
	attempts := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts.Close()

	if _, err := newTestFetcher(ts).Fetch(context.Background()); err == nil {
		t.Fatal("Fetch: want error, got nil")
	}
	if attempts != 1 {
		t.Errorf("attempts = %d, want 1 (attempts=1: transient failures are left to the next scrape cycle)", attempts)
	}
}

func TestFetcherNoRetryOnUnauthorized(t *testing.T) {
	attempts := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer ts.Close()

	if _, err := newTestFetcher(ts).Fetch(context.Background()); err == nil {
		t.Fatal("Fetch: want error, got nil")
	}
	if attempts != 2 {
		t.Errorf("attempts = %d, want 2 (first 401 allows one token re-read retry, second gives up)", attempts)
	}
}

func TestFetcherTokenFileRereadOn401(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("old-token"), 0600); err != nil {
		t.Fatal(err)
	}
	var got []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Authorization"))
		if len(got) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			if err := os.WriteFile(tokenPath, []byte("new-token"), 0600); err != nil {
				t.Errorf("rewrite token: %v", err)
			}
			return
		}
		io.WriteString(w, sampleSummary)
	}))
	defer ts.Close()

	f := newTestFetcher(ts)
	f.tokenFile = tokenPath
	if _, err := f.Fetch(context.Background()); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	want := []string{"Bearer old-token", "Bearer new-token"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("Authorization = %v, want %v (token must be re-read after 401)", got, want)
	}
}

func TestFetcherCanceledContext(t *testing.T) {
	attempts := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		io.WriteString(w, sampleSummary)
	}))
	defer ts.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := newTestFetcher(ts).Fetch(ctx); err == nil {
		t.Fatal("Fetch: want error, got nil")
	}
	if attempts != 0 {
		t.Errorf("attempts = %d, want 0 (canceled ctx must not send any request)", attempts)
	}
}

func TestRenderMetrics(t *testing.T) {
	s := Summary{
		Node: NodeSummary{
			NodeName: "node-1",
			CPU:      CPUStat{Time: "2026-11-30T02:00:00Z", UsageNanoCores: u64(123456789), UsageCoreNanoSeconds: u64(1234567890123)},
			Memory:   MemStat{UsageBytes: u64(987654321), WorkingSetBytes: u64(876543210)},
			Network:  NetStat{RxBytes: u64(111), TxBytes: u64(222)},
		},
		Pods: []PodSummary{
			{
				PodRef:  PodRef{Name: "pod-a", Namespace: "ns-1", UID: "uid-a"},
				CPU:     CPUStat{UsageNanoCores: u64(5000), UsageCoreNanoSeconds: u64(5000000000)},
				Memory:  MemStat{UsageBytes: u64(6000), WorkingSetBytes: u64(5000)},
				Network: NetStat{RxBytes: u64(100), TxBytes: u64(200)},
				Containers: []ContainerSummary{
					{Name: "c1", CPU: CPUStat{UsageNanoCores: u64(1000), UsageCoreNanoSeconds: u64(1000000000)}, Memory: MemStat{UsageBytes: u64(2500), WorkingSetBytes: u64(2000)}},
					{Name: "c2", CPU: CPUStat{UsageNanoCores: u64(3000)}, Memory: MemStat{WorkingSetBytes: u64(4000)}},
				},
			},
		},
	}
	var b strings.Builder
	renderMetrics(&b, s, "node-1")
	out := b.String()
	for _, want := range []string{
		"node_cpu_usage_nano_cores{node=\"node-1\"} 123456789",
		"node_cpu_usage_seconds_total{node=\"node-1\"} 1234.567890123",
		"node_memory_usage_bytes{node=\"node-1\"} 987654321",
		"node_memory_working_set_bytes{node=\"node-1\"} 876543210",
		"node_network_receive_bytes_total{node=\"node-1\"} 111",
		"node_network_transmit_bytes_total{node=\"node-1\"} 222",
		"container_cpu_usage_nano_cores{namespace=\"ns-1\",pod=\"pod-a\",container=\"c1\",pod_uid=\"uid-a\",node=\"node-1\"} 1000",
		"container_cpu_usage_seconds_total{namespace=\"ns-1\",pod=\"pod-a\",container=\"c1\",pod_uid=\"uid-a\",node=\"node-1\"} 1",
		"container_memory_usage_bytes{namespace=\"ns-1\",pod=\"pod-a\",container=\"c1\",pod_uid=\"uid-a\",node=\"node-1\"} 2500",
		"container_memory_working_set_bytes{namespace=\"ns-1\",pod=\"pod-a\",container=\"c2\",pod_uid=\"uid-a\",node=\"node-1\"} 4000",
		"pod_cpu_usage_nano_cores{namespace=\"ns-1\",pod=\"pod-a\",pod_uid=\"uid-a\",node=\"node-1\"} 5000",
		"pod_cpu_usage_seconds_total{namespace=\"ns-1\",pod=\"pod-a\",pod_uid=\"uid-a\",node=\"node-1\"} 5",
		"pod_memory_working_set_bytes{namespace=\"ns-1\",pod=\"pod-a\",pod_uid=\"uid-a\",node=\"node-1\"} 5000",
		"pod_network_receive_bytes_total{namespace=\"ns-1\",pod=\"pod-a\",pod_uid=\"uid-a\",node=\"node-1\"} 100",
		"pod_network_transmit_bytes_total{namespace=\"ns-1\",pod=\"pod-a\",pod_uid=\"uid-a\",node=\"node-1\"} 200",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("render missing %q; output:\n%s", want, out)
		}
	}
	// 每 family 唯一 HELP/TYPE（exposition 规范：重复即被 expfmt 严格解析器拒收）
	for _, fam := range []string{"node_cpu_usage_nano_cores", "container_cpu_usage_seconds_total", "pod_network_receive_bytes_total", "container_memory_usage_bytes"} {
		if n := strings.Count(out, "# TYPE "+fam+" "); n != 1 {
			t.Errorf("family %s has %d TYPE lines, want 1", fam, n)
		}
		if n := strings.Count(out, "# HELP "+fam+" "); n != 1 {
			t.Errorf("family %s has %d HELP lines, want 1", fam, n)
		}
	}
	// 缺失字段跳过样本：c2 无 usageBytes → 不出现 c2 的 usage 样本
	if strings.Contains(out, "container_memory_usage_bytes{namespace=\"ns-1\",pod=\"pod-a\",container=\"c2\"") {
		t.Errorf("c2 has no usageBytes, sample must be skipped; output:\n%s", out)
	}
	// 容器级不出网络指标（Pod 内共享 netns，容器网络在原理上不存在）
	if strings.Contains(out, "container_network") {
		t.Errorf("container-level network must not exist; output:\n%s", out)
	}
	// 不自造 up（Prometheus 抓取循环合成）
	if strings.Contains(out, "\nup ") || strings.HasPrefix(out, "up ") {
		t.Errorf("hand-rolled up must be gone; output:\n%s", out)
	}
}

func TestRenderMetricsEscapesLabels(t *testing.T) {
	s := Summary{
		Node: NodeSummary{NodeName: "node-1"},
		Pods: []PodSummary{
			{PodRef: PodRef{Name: "we\"ird\npod", Namespace: "ns\\x"},
				Containers: []ContainerSummary{{Name: "c1", CPU: CPUStat{UsageNanoCores: u64(1)}}}},
		},
	}
	var b strings.Builder
	renderMetrics(&b, s, "")
	out := b.String()
	for _, want := range []string{
		`pod="we\"ird\npod"`,
		`namespace="ns\\x"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("render missing escaped label %q; output:\n%s", want, out)
		}
	}
}

func TestRenderMetricsEmptyPods(t *testing.T) {
	s := Summary{Node: NodeSummary{NodeName: "node-1", CPU: CPUStat{UsageNanoCores: u64(1)}}}
	var b strings.Builder
	renderMetrics(&b, s, "")
	out := b.String()
	if !strings.Contains(out, "node_cpu_usage_nano_cores{node=\"node-1\"} 1") {
		t.Errorf("node metrics must render with no pods; output:\n%s", out)
	}
	// 无 Pod：Pod/容器 family 整族不输出
	if strings.Contains(out, "container_") || strings.Contains(out, "pod_") {
		t.Errorf("no pod/container families expected; output:\n%s", out)
	}
}

func TestServeMetricsOK(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, sampleSummary)
	}))
	defer ts.Close()

	e := &exporter{fetcher: newTestFetcher(ts), log: newJSONLogger(io.Discard), nodeName: "node-1"}
	rec := httptest.NewRecorder()
	e.serveMetrics(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"node_cpu_usage_nano_cores{node=\"node-1\"} 123456789",
		"prom_collector_build_info{version=\"0.1.0\"} 1",
		"prom_collector_scrape_success 1",
		"prom_collector_scrape_errors_total 0",
		"prom_collector_scrape_duration_seconds ",
		"prom_collector_scrape_last_stat_timestamp_seconds 1796004000.000",
		"container_cpu_usage_seconds_total{namespace=\"ns-1\",pod=\"pod-a\",container=\"c1\",pod_uid=\"uid-a\",node=\"node-1\"} 1",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q; body:\n%s", want, body)
		}
	}
}

func TestServeMetricsKubeletDown(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, sampleSummary)
	}))
	ts.Close() // connection refused: attempts=1，直接失败

	e := &exporter{fetcher: newTestFetcher(ts), log: newJSONLogger(io.Discard)}
	rec := httptest.NewRecorder()
	e.serveMetrics(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (failure must be a metric, not a status code)", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"prom_collector_scrape_success 0",
		"prom_collector_scrape_errors_total 1",
		"prom_collector_scrape_duration_seconds ",
		"prom_collector_build_info{version=\"0.1.0\"} 1",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q; body:\n%s", want, body)
		}
	}
}

func TestLoadConfigDefaults(t *testing.T) {
	cfg, err := loadConfig(func(string) string { return "" })
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.kubeletURL != "https://127.0.0.1:10250/stats/summary" {
		t.Errorf("kubeletURL = %q", cfg.kubeletURL)
	}
	if cfg.listenAddr != ":9100" || cfg.timeout != 5*time.Second {
		t.Errorf("listenAddr/timeout = %q/%v", cfg.listenAddr, cfg.timeout)
	}
	if cfg.insecureTLS {
		t.Errorf("insecureTLS default = true, want false")
	}
	if cfg.nodeName != "" {
		t.Errorf("nodeName default = %q, want empty", cfg.nodeName)
	}
}

func TestLoadConfigInvalidInput(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"bad timeout":         {"KUBELET_TIMEOUT": "abc"},
		"zero timeout":        {"KUBELET_TIMEOUT": "0s"},
		"timeout over budget": {"KUBELET_TIMEOUT": "10s"},
		"bad port":            {"KUBELET_PORT": "0"},
		"port NaN":            {"KUBELET_PORT": "x"},
		"bad insecure":        {"KUBELET_INSECURE_TLS": "yes"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadConfig(func(k string) string { return env[k] })
			var ce *configError
			if !errors.As(err, &ce) {
				t.Fatalf("want configError (exit 4), got %v", err)
			}
		})
	}
}

func TestRunMissingCA(t *testing.T) {
	cfg := &config{caFile: filepath.Join(t.TempDir(), "missing.crt")}
	if code := run(cfg, io.Discard); code != 3 {
		t.Errorf("exit code = %d, want 3", code)
	}
}

func TestRunBadCA(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.crt")
	if err := os.WriteFile(path, []byte("not a pem"), 0600); err != nil {
		t.Fatal(err)
	}
	if code := run(&config{caFile: path}, io.Discard); code != 3 {
		t.Errorf("exit code = %d, want 3", code)
	}
}

func TestRunListenConflict(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	cfg := &config{caFile: writeTestCA(t), listenAddr: ln.Addr().String(), timeout: time.Second}
	if code := run(cfg, io.Discard); code != 3 {
		t.Errorf("exit code = %d, want 3", code)
	}
}

// writeTestCA generates a throwaway self-signed CA and returns its PEM path.
func writeTestCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}
