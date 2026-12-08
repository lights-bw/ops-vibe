// 契约: k8s 客户端输入类别覆盖——正常响应、token 每请求重读（轮转）、403/404 不重试、
// 5xx 重试至 attempts 上限、429 服从 Retry-After、超时、CA 校验失败、响应体上限、
// 退避期 ctx 取消；每类断言各自行为（重试次数/错误类型）。
package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// selfSigned generates a self-signed server cert for 127.0.0.1.
func selfSigned(t *testing.T) (certPEM []byte, tlsCert tls.Certificate) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "api-server-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// startAPI starts a TLS httptest server and writes CA + token files.
func startAPI(t *testing.T, handler http.HandlerFunc) (url, caFile, tokenFile string) {
	t.Helper()
	certPEM, tlsCert := selfSigned(t)
	ts := httptest.NewUnstartedServer(handler)
	ts.TLS = &tls.Config{Certificates: []tls.Certificate{tlsCert}}
	ts.StartTLS()
	t.Cleanup(ts.Close)

	dir := t.TempDir()
	caFile = filepath.Join(dir, "ca.crt")
	tokenFile = filepath.Join(dir, "token")
	if err := os.WriteFile(caFile, certPEM, 0o600); err != nil {
		t.Fatalf("write ca: %v", err)
	}
	if err := os.WriteFile(tokenFile, []byte("tok-1"), 0o600); err != nil {
		t.Fatalf("write token: %v", err)
	}
	return ts.URL, caFile, tokenFile
}

// fastClient builds a k8sClient with tiny backoffs for quick retry tests.
func fastClient(url, caFile, tokenFile string, timeout time.Duration) *k8sClient {
	c := newK8sClient(url, tokenFile, caFile, timeout)
	c.backoffs = []time.Duration{5 * time.Millisecond, 10 * time.Millisecond}
	return c
}

func TestDoSuccessBearer(t *testing.T) {
	var gotAuth atomic.Value
	url, caFile, tokenFile := startAPI(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"major":"1","minor":"28"}`)
	})
	c := fastClient(url, caFile, tokenFile, time.Second)
	data, code, err := c.do(context.Background(), http.MethodGet, "/version", nil)
	if err != nil || code != 200 {
		t.Fatalf("do: code=%d err=%v", code, err)
	}
	if !strings.Contains(string(data), `"minor":"28"`) {
		t.Errorf("body = %s", data)
	}
	if got := gotAuth.Load().(string); got != "Bearer tok-1" {
		t.Errorf("Authorization = %q, want Bearer tok-1", got)
	}
}

func TestDoTokenRereadPerRequest(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	url, caFile, tokenFile := startAPI(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		mu.Unlock()
		fmt.Fprint(w, `{}`)
	})
	c := fastClient(url, caFile, tokenFile, time.Second)
	if _, _, err := c.do(context.Background(), http.MethodGet, "/version", nil); err != nil {
		t.Fatalf("first do: %v", err)
	}
	// 模拟 kubelet 轮转 token 文件。
	if err := os.WriteFile(tokenFile, []byte("tok-2"), 0o600); err != nil {
		t.Fatalf("rewrite token: %v", err)
	}
	if _, _, err := c.do(context.Background(), http.MethodGet, "/version", nil); err != nil {
		t.Fatalf("second do: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0] != "Bearer tok-1" || seen[1] != "Bearer tok-2" {
		t.Errorf("seen = %v, want [Bearer tok-1 Bearer tok-2]", seen)
	}
}

func TestDo403NoRetry(t *testing.T) {
	var calls atomic.Int32
	url, caFile, tokenFile := startAPI(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, `{"message":"forbidden"}`, http.StatusForbidden)
	})
	c := fastClient(url, caFile, tokenFile, time.Second)
	_, code, err := c.do(context.Background(), http.MethodGet, "/pods", nil)
	var fb *errK8sForbidden
	if !errors.As(err, &fb) {
		t.Fatalf("want errK8sForbidden, got code=%d err=%v", code, err)
	}
	if calls.Load() != 1 {
		t.Errorf("calls = %d, want 1 (403 must not retry)", calls.Load())
	}
}

func TestDo404NoRetry(t *testing.T) {
	var calls atomic.Int32
	url, caFile, tokenFile := startAPI(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, `{}`, http.StatusNotFound)
	})
	c := fastClient(url, caFile, tokenFile, time.Second)
	_, _, err := c.do(context.Background(), http.MethodGet, "/api/v1/namespaces/prod/pods/nope", nil)
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("want 404 error, got %v", err)
	}
	if calls.Load() != 1 {
		t.Errorf("calls = %d, want 1 (404 must not retry)", calls.Load())
	}
}

func TestDo500ExhaustsRetries(t *testing.T) {
	var calls atomic.Int32
	url, caFile, tokenFile := startAPI(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, `{}`, http.StatusInternalServerError)
	})
	c := fastClient(url, caFile, tokenFile, time.Second)
	_, _, err := c.do(context.Background(), http.MethodGet, "/version", nil)
	if err == nil || !strings.Contains(err.Error(), "after 3 attempts") {
		t.Fatalf("want retry-exhaustion error, got %v", err)
	}
	if calls.Load() != 3 {
		t.Errorf("calls = %d, want 3", calls.Load())
	}
}

func TestDo429RetryAfterHonored(t *testing.T) {
	var calls atomic.Int32
	url, caFile, tokenFile := startAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			http.Error(w, `{}`, http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `{"ok":true}`)
	})
	c := fastClient(url, caFile, tokenFile, time.Second)
	data, code, err := c.do(context.Background(), http.MethodGet, "/version", nil)
	if err != nil || code != 200 || !strings.Contains(string(data), "ok") {
		t.Fatalf("want success after 429, got code=%d err=%v body=%s", code, err, data)
	}
	if calls.Load() != 2 {
		t.Errorf("calls = %d, want 2", calls.Load())
	}
}

func TestDoTimeoutExhaustsAttempts(t *testing.T) {
	var calls atomic.Int32
	url, caFile, tokenFile := startAPI(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(300 * time.Millisecond)
		fmt.Fprint(w, `{}`)
	})
	c := fastClient(url, caFile, tokenFile, 50*time.Millisecond)
	_, _, err := c.do(context.Background(), http.MethodGet, "/version", nil)
	if err == nil {
		t.Fatal("want timeout error")
	}
	if !isTimeout(err) && !strings.Contains(err.Error(), "after 3 attempts") {
		t.Errorf("err = %v, want timeout-related", err)
	}
	if calls.Load() != 3 {
		t.Errorf("calls = %d, want 3", calls.Load())
	}
}

func TestDoUntrustedCARejected(t *testing.T) {
	url, _, tokenFile := startAPI(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{}`)
	})
	// 用另一张无关自签证书当 CA：校验必须失败，绝不 InsecureSkipVerify。
	otherPEM, _ := selfSigned(t)
	otherFile := filepath.Join(t.TempDir(), "other-ca.crt")
	if err := os.WriteFile(otherFile, otherPEM, 0o600); err != nil {
		t.Fatalf("write other ca: %v", err)
	}
	c := fastClient(url, otherFile, tokenFile, time.Second)
	_, _, err := c.do(context.Background(), http.MethodGet, "/version", nil)
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("want certificate verification error, got %v", err)
	}
}

func TestDoBodyCapEnforced(t *testing.T) {
	url, caFile, tokenFile := startAPI(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, strings.Repeat("x", 100))
	})
	c := fastClient(url, caFile, tokenFile, time.Second)
	c.maxBody = 10
	_, _, err := c.do(context.Background(), http.MethodGet, "/version", nil)
	if err == nil || !strings.Contains(err.Error(), "exceeds 10 bytes") {
		t.Fatalf("want body-cap error, got %v", err)
	}
}

func TestDoCtxCancelledDuringBackoff(t *testing.T) {
	// 契约: 第一次 5xx 后进入退避等待，期间 ctx 取消 → 立即返回 ctx.Err()，
	// 不再发起第 2 次请求。
	var calls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	url, caFile, tokenFile := startAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			cancel() // 首个响应返回后取消，模拟上游 deadline 到期
		}
		http.Error(w, `{}`, http.StatusInternalServerError)
	})
	c := fastClient(url, caFile, tokenFile, time.Second)
	_, _, err := c.do(ctx, http.MethodGet, "/version", nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if calls.Load() != 1 {
		t.Errorf("calls = %d, want 1 (cancel must stop retries)", calls.Load())
	}
}
