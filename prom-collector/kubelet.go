package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"strings"
	"time"
)

// 契约: 字段级 *uint64 对应官方 stats/v1alpha1 可选指针语义——键缺失/字段缺失
// 统一解码为 nil，渲染层跳过样本（缺失 ≠ 0）；父级用值结构，父键缺失与全 nil 字段等价。
// Time 为 RFC3339 字符串（官方 metav1.Time 的 JSON 形态），零依赖不引 metav1。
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
	Time                 string  `json:"time"`
	UsageNanoCores       *uint64 `json:"usageNanoCores"`
	UsageCoreNanoSeconds *uint64 `json:"usageCoreNanoSeconds"`
}

type MemStat struct {
	Time            string  `json:"time"`
	UsageBytes      *uint64 `json:"usageBytes"`
	WorkingSetBytes *uint64 `json:"workingSetBytes"`
	RSSBytes        *uint64 `json:"rssBytes"`
}

type NetStat struct {
	Time    string  `json:"time"`
	RxBytes *uint64 `json:"rxBytes"`
	TxBytes *uint64 `json:"txBytes"`
}

type PodSummary struct {
	PodRef     PodRef             `json:"podRef"`
	CPU        CPUStat            `json:"cpu"`
	Memory     MemStat            `json:"memory"`
	Network    NetStat            `json:"network"`
	Containers []ContainerSummary `json:"containers"`
}

type PodRef struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	UID       string `json:"uid"`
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

// Fetcher pulls /stats/summary from a kubelet. attempts=1：瞬时失败（网络
// 错误、5xx、decode 错误）不重试，交给 Prometheus 下个抓取周期；400/403 不
// 重试；唯一例外是首次 401（token 文件可能已被 kubelet 轮转），重读文件后
// 重试一次。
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

// 契约: attempts=1——瞬时失败不重试（交给 Prometheus 下个抓取周期）；唯一例外
// 首次 401 重读 token 文件后重试一次，第二次 401 及 400/403 直接失败。
func (f *Fetcher) Fetch(ctx context.Context) (Summary, error) {
	sum, retriable, err := f.fetchOnce(ctx)
	if err == nil {
		return sum, nil
	}
	if !retriable {
		var ae *kubeletAuthError
		if errors.As(err, &ae) {
			delay := f.backoff
			if delay <= 0 {
				delay = 500 * time.Millisecond
			}
			select {
			case <-ctx.Done():
				return Summary{}, ctx.Err()
			case <-time.After(time.Duration(rand.Int64N(int64(delay)))):
			}
			sum, _, err2 := f.fetchOnce(ctx)
			return sum, err2
		}
	}
	return Summary{}, err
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
	// 契约: 响应体上限 32MB——大节点 summary 超出即按 decode 失败处理，防止内存失控
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&s); err != nil {
		return Summary{}, true, fmt.Errorf("decode summary: %w", err)
	}
	return s, false, nil
}
