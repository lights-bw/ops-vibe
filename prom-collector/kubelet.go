package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"strings"
	"time"
)

const maxAttempts = 3

// Summary is the subset of kubelet /stats/summary JSON that we export.
type Summary struct {
	Node NodeSummary  `json:"node"`
	Pods []PodSummary `json:"pods"`
}

type NodeSummary struct {
	NodeName string  `json:"nodeName"`
	CPU      CPUStat `json:"cpu"`
	Memory   MemStat `json:"memory"`
	Network  NetStat `json:"network"`
}

type CPUStat struct {
	UsageNanoCores uint64 `json:"usageNanoCores"`
}

type MemStat struct {
	WorkingSetBytes uint64 `json:"workingSetBytes"`
}

type NetStat struct {
	RxBytes uint64 `json:"rxBytes"`
	TxBytes uint64 `json:"txBytes"`
}

type PodSummary struct {
	PodRef     PodRef             `json:"podRef"`
	Containers []ContainerSummary `json:"containers"`
}

type PodRef struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}

type ContainerSummary struct {
	Name   string  `json:"name"`
	CPU    CPUStat `json:"cpu"`
	Memory MemStat `json:"memory"`
}

// kubeletAuthError marks a 401 from the kubelet: the projected SA token may
// have rotated on disk, so one forced re-read + retry is allowed.
type kubeletAuthError struct{ status string }

func (e *kubeletAuthError) Error() string { return e.status }

// Fetcher pulls /stats/summary from a kubelet. Transient failures (network
// errors, 5xx, decode errors) use at most maxAttempts attempts (2 retries)
// with exponential backoff + full jitter U(0,delay); 400/403 are never
// retried, a first 401 triggers one token re-read + retry.
type Fetcher struct {
	client    *http.Client
	url       string
	tokenFile string
	backoff   time.Duration
}

// readToken re-reads the projected SA token file on every attempt: kubelet
// rotates the file at 80% of token lifetime (default 60m), and a token read
// once at startup goes stale.
func (f *Fetcher) readToken() string {
	if f.tokenFile == "" {
		return ""
	}
	b, err := os.ReadFile(f.tokenFile)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (f *Fetcher) Fetch(ctx context.Context) (Summary, error) {
	delay := f.backoff
	if delay <= 0 {
		delay = 500 * time.Millisecond
	}
	var lastErr error
	authRetried := false
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return Summary{}, ctx.Err()
			case <-time.After(time.Duration(rand.Int64N(int64(delay)))):
			}
			delay *= 2
		}
		sum, retriable, err := f.fetchOnce(ctx)
		if err == nil {
			return sum, nil
		}
		lastErr = err
		if !retriable {
			var ae *kubeletAuthError
			if errors.As(err, &ae) && !authRetried {
				// 首次 401：token 文件可能已被 kubelet 轮转，重读一次并重试一次
				authRetried = true
				continue
			}
			return Summary{}, err
		}
	}
	return Summary{}, fmt.Errorf("kubelet fetch failed after %d attempts: %w", maxAttempts, lastErr)
}

func (f *Fetcher) fetchOnce(ctx context.Context) (Summary, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.url, nil)
	if err != nil {
		return Summary{}, false, err
	}
	if tok := f.readToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return Summary{}, true, err // network error / timeout: retriable
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return Summary{}, false, &kubeletAuthError{status: fmt.Sprintf("kubelet returned %s", resp.Status)}
	case resp.StatusCode == http.StatusBadRequest,
		resp.StatusCode == http.StatusForbidden:
		return Summary{}, false, fmt.Errorf("kubelet returned %s (check URL and RBAC nodes/stats)", resp.Status)
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return Summary{}, true, fmt.Errorf("kubelet returned %s", resp.Status)
	}

	var s Summary
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		return Summary{}, true, fmt.Errorf("decode summary: %w", err)
	}
	return s, false, nil
}
