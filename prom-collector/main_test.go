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

const sampleSummary = `{
  "node": {
    "nodeName": "node-1",
    "cpu": {"usageNanoCores": 123456789},
    "memory": {"workingSetBytes": 987654321},
    "network": {"rxBytes": 111, "txBytes": 222}
  },
  "pods": [
    {"podRef": {"name": "pod-a", "namespace": "ns-1"},
     "containers": [
       {"name": "c1", "cpu": {"usageNanoCores": 1000}, "memory": {"workingSetBytes": 2000}},
       {"name": "c2", "cpu": {"usageNanoCores": 3000}, "memory": {"workingSetBytes": 4000}}
     ]}
  ]
}`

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
	if sum.Node.CPU.UsageNanoCores != 123456789 {
		t.Errorf("usageNanoCores = %d, want 123456789", sum.Node.CPU.UsageNanoCores)
	}
	if len(sum.Pods) != 1 || len(sum.Pods[0].Containers) != 2 {
		t.Fatalf("unexpected pods/containers: %+v", sum.Pods)
	}
	if got := sum.Pods[0].Containers[1].Memory.WorkingSetBytes; got != 4000 {
		t.Errorf("container c2 workingSet = %d, want 4000", got)
	}
}

func TestFetcherRetriesThenSucceeds(t *testing.T) {
	attempts := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		io.WriteString(w, sampleSummary)
	}))
	defer ts.Close()

	if _, err := newTestFetcher(ts).Fetch(context.Background()); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if attempts != 3 {
		t.Errorf("attempts = %d, want 3", attempts)
	}
}

func TestFetcherExhaustsRetries(t *testing.T) {
	attempts := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts.Close()

	if _, err := newTestFetcher(ts).Fetch(context.Background()); err == nil {
		t.Fatal("Fetch: want error, got nil")
	}
	if attempts != maxAttempts {
		t.Errorf("attempts = %d, want %d", attempts, maxAttempts)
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
	if attempts != 1 {
		t.Errorf("attempts = %d, want 1 (401 must not be retried)", attempts)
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
			CPU:      CPUStat{UsageNanoCores: 123456789},
			Memory:   MemStat{WorkingSetBytes: 987654321},
			Network:  NetStat{RxBytes: 111, TxBytes: 222},
		},
		Pods: []PodSummary{
			{PodRef: PodRef{Name: "pod-a", Namespace: "ns-1"},
				Containers: []ContainerSummary{
					{Name: "c1", CPU: CPUStat{UsageNanoCores: 1000}, Memory: MemStat{WorkingSetBytes: 2000}},
				}},
		},
	}
	var b strings.Builder
	renderMetrics(&b, s)
	out := b.String()
	for _, want := range []string{
		"node_cpu_usage_nano_cores{node=\"node-1\"} 123456789",
		"node_memory_working_set_bytes{node=\"node-1\"} 987654321",
		"node_network_receive_bytes_total{node=\"node-1\"} 111",
		"node_network_transmit_bytes_total{node=\"node-1\"} 222",
		"container_cpu_usage_nano_cores{namespace=\"ns-1\",pod=\"pod-a\",container=\"c1\"} 1000",
		"container_memory_working_set_bytes{namespace=\"ns-1\",pod=\"pod-a\",container=\"c1\"} 2000",
		"up 1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("render missing %q; output:\n%s", want, out)
		}
	}
}

func TestRenderMetricsEscapesLabels(t *testing.T) {
	s := Summary{
		Node: NodeSummary{NodeName: "node-1"},
		Pods: []PodSummary{
			{PodRef: PodRef{Name: "we\"ird\npod", Namespace: "ns\\x"},
				Containers: []ContainerSummary{{Name: "c1"}}},
		},
	}
	var b strings.Builder
	renderMetrics(&b, s)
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
	s := Summary{Node: NodeSummary{NodeName: "node-1"}}
	var b strings.Builder
	renderMetrics(&b, s)
	if !strings.Contains(b.String(), "up 1") {
		t.Errorf("empty pods must still succeed; output:\n%s", b.String())
	}
}

func TestServeMetricsOK(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, sampleSummary)
	}))
	defer ts.Close()

	e := &exporter{fetcher: newTestFetcher(ts), log: newJSONLogger(io.Discard)}
	rec := httptest.NewRecorder()
	e.serveMetrics(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"node_cpu_usage_nano_cores{node=\"node-1\"} 123456789",
		"prom_collector_build_info{version=\"0.1.0\"} 1",
		"up 1",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q", want)
		}
	}
}

func TestServeMetricsKubeletDown(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, sampleSummary)
	}))
	ts.Close() // connection refused: retriable, exhausts maxAttempts

	e := &exporter{fetcher: newTestFetcher(ts), log: newJSONLogger(io.Discard)}
	rec := httptest.NewRecorder()
	e.serveMetrics(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("code = %d, want 503", rec.Code)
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
}

func TestLoadConfigInvalidInput(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"bad timeout":  {"KUBELET_TIMEOUT": "abc"},
		"zero timeout": {"KUBELET_TIMEOUT": "0s"},
		"bad port":     {"KUBELET_PORT": "0"},
		"port NaN":     {"KUBELET_PORT": "x"},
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
