// k8s.go: minimal in-cluster Kubernetes API client. Stdlib only.
// 契约: 每请求重读投影卷 token 与 ca.crt（token expirationSeconds=3600 会轮转，
// 缓存会在轮转后恒 401——prom-collector 样例的 P0 教训）；TLS 证书用 ca.crt 校验，
// 不做 InsecureSkipVerify。
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"strings"
	"time"
)

// maxK8sBody caps response bodies to prevent memory blowups (32MB, same as prom-collector).
const maxK8sBody = 32 << 20

// k8sAPI is the seam between tools and the cluster: the real client and test
// stubs both implement it. Returns (body, httpStatus, err); httpStatus is 0 on
// transport-level failures.
type k8sAPI interface {
	do(ctx context.Context, method, path string, body []byte) ([]byte, int, error)
}

// k8sClient implements k8sAPI with explicit timeouts and retries.
// 契约: attempts≤3（≤2 次重试），指数退避 + Full Jitter U(0,delay)（仅乘法抖动等于没抖）；
// 4xx 不重试、429 服从 Retry-After；退避等待期间响应 ctx 取消；
// 总预算 = attempts×timeout + 退避和，由 loadConfig 断言 < MCP_TOOL_TIMEOUT。
type k8sClient struct {
	server    string
	tokenFile string
	caFile    string
	timeout   time.Duration
	attempts  int
	backoffs  []time.Duration
	maxBody   int64
	rng       *rand.Rand
}

func newK8sClient(server, tokenFile, caFile string, timeout time.Duration) *k8sClient {
	return &k8sClient{
		server:    server,
		tokenFile: tokenFile,
		caFile:    caFile,
		timeout:   timeout,
		attempts:  3,
		backoffs:  []time.Duration{250 * time.Millisecond, 500 * time.Millisecond},
		maxBody:   maxK8sBody,
		rng:       rand.New(rand.NewSource(time.Now().UnixNano())),
	}
}

// errK8sForbidden marks 401/403 responses (no retry, distinct metrics status).
type errK8sForbidden struct {
	status int
	body   string
}

func (e *errK8sForbidden) Error() string {
	return fmt.Sprintf("kubernetes API returned %d: %s", e.status, e.body)
}

// buildRequest reads the token file (fresh every attempt) and prepares the request.
func (c *k8sClient) buildRequest(method, path string, body []byte) (*http.Request, error) {
	token, err := os.ReadFile(c.tokenFile)
	if err != nil {
		return nil, fmt.Errorf("read token file: %w", err)
	}
	req, err := http.NewRequest(method, c.server+path, strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/strategic-merge-patch+json")
	}
	return req, nil
}

// tlsConfig reads the CA file (fresh every attempt) and requires server cert verification.
func (c *k8sClient) tlsConfig() (*tls.Config, error) {
	caPEM, err := os.ReadFile(c.caFile)
	if err != nil {
		return nil, fmt.Errorf("read ca file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("ca file contains no valid certificates")
	}
	return &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, nil
}

// do executes one API call with the retry policy above. The response body is
// always fully read (capped at maxK8sBody) before returning.
func (c *k8sClient) do(ctx context.Context, method, path string, body []byte) ([]byte, int, error) {
	var lastErr error
	for attempt := 0; attempt < c.attempts; attempt++ {
		if attempt > 0 {
			// 契约: Full Jitter U(0,delay)，等待期间响应 ctx 取消。
			delay := time.Duration(c.rng.Int63n(int64(c.backoffs[attempt-1])))
			select {
			case <-ctx.Done():
				return nil, 0, ctx.Err()
			case <-time.After(delay):
			}
		}
		lastErr = nil
		req, err := c.buildRequest(method, path, body)
		if err != nil {
			lastErr = err
			continue // token 文件读取失败也可能是瞬时（轮转窗口），按可重试处理
		}
		tlsCfg, err := c.tlsConfig()
		if err != nil {
			return nil, 0, err // CA 损坏不是瞬时可恢复，不重试
		}
		client := &http.Client{
			Timeout: c.timeout,
			Transport: &http.Transport{
				TLSClientConfig: tlsCfg,
				Proxy:           http.ProxyFromEnvironment,
			},
		}
		resp, err := client.Do(req.WithContext(ctx))
		if err != nil {
			lastErr = fmt.Errorf("request: %w", err)
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, c.maxBody+1))
		resp.Body.Close()
		if readErr != nil {
			lastErr = fmt.Errorf("read body: %w", readErr)
			continue
		}
		if int64(len(data)) > c.maxBody {
			return nil, resp.StatusCode, fmt.Errorf("response body exceeds %d bytes", c.maxBody)
		}
		switch {
		case resp.StatusCode == 429:
			// 契约: 429 服从 Retry-After；无该头则按常规退避。
			if ra := resp.Header.Get("Retry-After"); ra != "" {
				if secs, perr := time.ParseDuration(ra + "s"); perr == nil {
					select {
					case <-ctx.Done():
						return nil, resp.StatusCode, ctx.Err()
					case <-time.After(secs):
					}
					continue
				}
			}
			lastErr = fmt.Errorf("kubernetes API returned 429")
			continue
		case resp.StatusCode >= 400 && resp.StatusCode < 500:
			// 契约: 4xx（除 429）不重试。
			if resp.StatusCode == 401 || resp.StatusCode == 403 {
				return nil, resp.StatusCode, &errK8sForbidden{status: resp.StatusCode, body: truncate(string(data), 256)}
			}
			return nil, resp.StatusCode, fmt.Errorf("kubernetes API returned %d: %s", resp.StatusCode, truncate(string(data), 256))
		case resp.StatusCode >= 500:
			lastErr = fmt.Errorf("kubernetes API returned %d: %s", resp.StatusCode, truncate(string(data), 256))
			continue
		default:
			return data, resp.StatusCode, nil
		}
	}
	return nil, 0, fmt.Errorf("request failed after %d attempts: %w", c.attempts, lastErr)
}

// truncate shortens s to n bytes with an ellipsis marker.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
