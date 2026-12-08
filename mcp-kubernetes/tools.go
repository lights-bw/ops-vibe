// tools.go: the six MCP tools (02 §11.1). Read tools are namespace-allowlisted
// (MCP_ALLOWED_NAMESPACES), rollout_restart is additionally constrained to
// MCP_RESTART_ALLOWED_NAMESPACES + optional protect selector.
// 契约: 必填缺失/类型错/范围错 → 校验错误（-32602）；命名空间越权 → toolError
// {status:"policy_denied"}（isError 结果，且不产生任何 k8s API 调用——03 SEC-06
// 审计判据「没有产生 API 调用」）；缺失字段渲染为 null 不填 0（缺失 ≠ 0）；
// 空结果（无匹配 Pod/事件）是成功，输出空列表说明而非错误。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// jsonUnmarshal is the single decode entry point; plain encoding/json with
// official field tags (no unknown-field rejection: forward compatible).
func jsonUnmarshal(data []byte, v any) error {
	return json.Unmarshal(data, v)
}

// toolError carries an outcome status for /metrics plus a human-readable message.
type toolError struct {
	status string
	msg    string
}

func (e *toolError) Error() string { return e.msg }

func newToolError(status, format string, args ...any) error {
	return &toolError{status: status, msg: fmt.Sprintf(format, args...)}
}

// errStatus maps an error to the metric status label.
func errStatus(err error) string {
	var te *toolError
	if errors.As(err, &te) {
		return te.status
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	return "k8s_error"
}

// isTimeout reports transport-level timeouts.
func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// k8sDo is the single gateway for tool→API calls: records the outcome metric.
func (s *server) k8sDo(ctx context.Context, method, path string, body []byte) ([]byte, int, error) {
	data, code, err := s.k8s.do(ctx, method, path, body)
	status := "ok"
	switch {
	case err == nil && code < 400:
	case code == 401 || code == 403:
		status = "forbidden"
	case isTimeout(err) || errors.Is(err, context.DeadlineExceeded):
		status = "timeout"
	default:
		status = "error"
	}
	s.metrics.recordK8s(status)
	return data, code, err
}

// checkNS enforces the read allowlist. Returns "" when allowed.
func (s *server) checkNS(ns string) string {
	if !s.cfg.allowedNS[ns] {
		return fmt.Sprintf("namespace %q is not in MCP_ALLOWED_NAMESPACES", ns)
	}
	return ""
}

// ---- argument helpers ----

// strArg extracts a string argument. 契约: 类型错 → 校验错误文案。
func strArg(args map[string]any, key string, required bool) (string, string) {
	v, ok := args[key]
	if !ok || v == nil {
		if required {
			return "", fmt.Sprintf("missing required argument %q", key)
		}
		return "", ""
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Sprintf("argument %q must be a string", key)
	}
	return s, ""
}

// intArg extracts an integer argument within [min,max]; JSON numbers decode as float64.
func intArg(args map[string]any, key string, def, min, max int) (int, string) {
	v, ok := args[key]
	if !ok || v == nil {
		return def, ""
	}
	f, ok := v.(float64)
	if !ok || f != float64(int(f)) {
		return 0, fmt.Sprintf("argument %q must be an integer", key)
	}
	n := int(f)
	if n < min || n > max {
		return 0, fmt.Sprintf("argument %q must be within [%d,%d]", key, min, max)
	}
	return n, ""
}

// boolArg extracts a boolean argument with a default.
func boolArg(args map[string]any, key string, def bool) (bool, string) {
	v, ok := args[key]
	if !ok || v == nil {
		return def, ""
	}
	b, ok := v.(bool)
	if !ok {
		return false, fmt.Sprintf("argument %q must be a boolean", key)
	}
	return b, ""
}

// toolDef is one registered tool: schema + validation + execution.
type toolDef struct {
	name        string
	description string
	inputSchema map[string]any
	validate    func(args map[string]any) (map[string]any, string)
	call        func(ctx context.Context, s *server, args map[string]any) (string, error)
}

// ---- k8s API object projections (field names per official v1.28 API types) ----

type k8sObjectMeta struct {
	Name              string            `json:"name"`
	Namespace         string            `json:"namespace"`
	UID               string            `json:"uid"`
	Labels            map[string]string `json:"labels"`
	CreationTimestamp string            `json:"creationTimestamp"`
	OwnerReferences   []struct {
		Name string `json:"name"`
	} `json:"ownerReferences"`
}

type k8sContainerState struct {
	Waiting *struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
	} `json:"waiting"`
	Running *struct {
		StartedAt string `json:"startedAt"`
	} `json:"running"`
	Terminated *struct {
		ExitCode   *int32 `json:"exitCode"` // 指针：缺失=null，与 exitCode 0（正常退出）区分
		Reason     string `json:"reason"`
		Message    string `json:"message"`
		StartedAt  string `json:"startedAt"`
		FinishedAt string `json:"finishedAt"`
	} `json:"terminated"`
}

type k8sContainerStatus struct {
	Name         string            `json:"name"`
	Image        string            `json:"image"`
	Ready        bool              `json:"ready"`
	RestartCount int32             `json:"restartCount"`
	State        k8sContainerState `json:"state"`
	LastState    k8sContainerState `json:"lastState"`
}

type k8sPod struct {
	Metadata k8sObjectMeta `json:"metadata"`
	Spec     struct {
		NodeName string `json:"nodeName"`
	} `json:"spec"`
	Status struct {
		Phase      string `json:"phase"`
		PodIP      string `json:"podIP"`
		QOSClass   string `json:"qosClass"`
		Conditions []struct {
			Type               string `json:"type"`
			Status             string `json:"status"`
			Reason             string `json:"reason"`
			LastTransitionTime string `json:"lastTransitionTime"`
		} `json:"conditions"`
		ContainerStatuses     []k8sContainerStatus `json:"containerStatuses"`
		InitContainerStatuses []k8sContainerStatus `json:"initContainerStatuses"`
	} `json:"status"`
}

type k8sEvent struct {
	Metadata       k8sObjectMeta `json:"metadata"`
	Type           string        `json:"type"`
	Reason         string        `json:"reason"`
	Message        string        `json:"message"`
	Count          *int32        `json:"count"` // 聚合计数；老对象可能缺失 → 指针
	LastTimestamp  string        `json:"lastTimestamp"`
	EventTime      string        `json:"eventTime"`
	InvolvedObject struct {
		Kind      string `json:"kind"`
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"involvedObject"`
}

type k8sDeployment struct {
	Metadata k8sObjectMeta `json:"metadata"`
	Spec     struct {
		Replicas *int32 `json:"replicas"`
		Template struct {
			Spec struct {
				Containers []struct {
					Name  string `json:"name"`
					Image string `json:"image"`
				} `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
		Strategy struct {
			Type          string `json:"type"`
			RollingUpdate *struct {
				MaxUnavailable string `json:"maxUnavailable"`
				MaxSurge       string `json:"maxSurge"`
			} `json:"rollingUpdate"`
		} `json:"strategy"`
	} `json:"spec"`
	Status struct {
		Replicas            int32 `json:"replicas"`
		ReadyReplicas       int32 `json:"readyReplicas"`
		AvailableReplicas   int32 `json:"availableReplicas"`
		UpdatedReplicas     int32 `json:"updatedReplicas"`
		UnavailableReplicas int32 `json:"unavailableReplicas"`
		Conditions          []struct {
			Type    string `json:"type"`
			Status  string `json:"status"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"conditions"`
	} `json:"status"`
}

type k8sReplicaSet struct {
	Metadata k8sObjectMeta `json:"metadata"`
	Status   struct {
		Replicas          int32 `json:"replicas"`
		ReadyReplicas     int32 `json:"readyReplicas"`
		AvailableReplicas int32 `json:"availableReplicas"`
	} `json:"status"`
}

type k8sNode struct {
	Metadata k8sObjectMeta `json:"metadata"`
	Status   struct {
		Conditions []struct {
			Type               string `json:"type"`
			Status             string `json:"status"`
			Reason             string `json:"reason"`
			Message            string `json:"message"`
			LastHeartbeatTime  string `json:"lastHeartbeatTime"`
			LastTransitionTime string `json:"lastTransitionTime"`
		} `json:"conditions"`
	} `json:"status"`
}

// ---- rendering helpers ----

// strV renders a possibly-missing string: "" → "null"（缺失 ≠ 空语义不明时保守显示）。
func strV(s string) string {
	if s == "" {
		return "null"
	}
	return s
}

// renderState renders a container state; nil exitCode stays null (缺失 ≠ 0).
func renderState(st k8sContainerState) string {
	switch {
	case st.Waiting != nil:
		return fmt.Sprintf("waiting(reason=%s, message=%s)", strV(st.Waiting.Reason), strV(st.Waiting.Message))
	case st.Running != nil:
		return fmt.Sprintf("running(startedAt=%s)", strV(st.Running.StartedAt))
	case st.Terminated != nil:
		exitCode := "null"
		if st.Terminated.ExitCode != nil {
			exitCode = strconv.Itoa(int(*st.Terminated.ExitCode))
		}
		return fmt.Sprintf("terminated(reason=%s, exitCode=%s, finishedAt=%s)",
			strV(st.Terminated.Reason), exitCode, strV(st.Terminated.FinishedAt))
	default:
		return "null" // 三个状态全缺失：容器尚未调度或数据缺失，不猜
	}
}

// formatAge renders a human-readable age from an RFC3339 timestamp.
func formatAge(ts string) string {
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return "null"
	}
	d := time.Since(t)
	if d < 0 {
		d = 0
	}
	switch {
	case d >= 24*time.Hour:
		return fmt.Sprintf("%dd%dh", int(d.Hours())/24, int(d.Hours())%24)
	case d >= time.Hour:
		return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
	case d >= time.Minute:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
}

// ---- tool 1: get_pod_status ----

func toolGetPodStatus() toolDef {
	return toolDef{
		name:        "get_pod_status",
		description: "查询指定 Pod 的详细状态（相位、容器状态/重启次数/终止原因、条件），或按标签选择器列出命名空间内 Pod 概要。只读；命名空间须在 MCP_ALLOWED_NAMESPACES 白名单内。",
		inputSchema: map[string]any{
			"type":     "object",
			"required": []string{"namespace"},
			"properties": map[string]any{
				"namespace":      map[string]any{"type": "string", "description": "命名空间（必须在白名单内）"},
				"name":           map[string]any{"type": "string", "description": "Pod 名；提供则查单个 Pod，否则按 label_selector 列表"},
				"label_selector": map[string]any{"type": "string", "description": "标签选择器，如 app=api（列表模式）"},
				"limit":          map[string]any{"type": "integer", "minimum": 1, "maximum": 100, "default": 20, "description": "列表模式返回上限"},
			},
		},
		validate: func(args map[string]any) (map[string]any, string) {
			ns, msg := strArg(args, "namespace", true)
			if msg != "" {
				return nil, msg
			}
			name, msg := strArg(args, "name", false)
			if msg != "" {
				return nil, msg
			}
			sel, msg := strArg(args, "label_selector", false)
			if msg != "" {
				return nil, msg
			}
			limit, msg := intArg(args, "limit", 20, 1, 100)
			if msg != "" {
				return nil, msg
			}
			return map[string]any{"namespace": ns, "name": name, "label_selector": sel, "limit": limit}, ""
		},
		call: func(ctx context.Context, s *server, args map[string]any) (string, error) {
			ns := args["namespace"].(string)
			if msg := s.checkNS(ns); msg != "" {
				return "", newToolError("policy_denied", "%s", msg)
			}
			name := args["name"].(string)
			if name != "" {
				data, _, err := s.k8sDo(ctx, http.MethodGet, "/api/v1/namespaces/"+url.PathEscape(ns)+"/pods/"+url.PathEscape(name), nil)
				if err != nil {
					return "", err
				}
				var pod k8sPod
				if err := jsonUnmarshal(data, &pod); err != nil {
					return "", fmt.Errorf("decode pod: %w", err)
				}
				return renderPod(pod), nil
			}
			q := url.Values{}
			q.Set("limit", strconv.Itoa(args["limit"].(int)))
			if sel := args["label_selector"].(string); sel != "" {
				q.Set("labelSelector", sel)
			}
			data, _, err := s.k8sDo(ctx, http.MethodGet, "/api/v1/namespaces/"+url.PathEscape(ns)+"/pods?"+q.Encode(), nil)
			if err != nil {
				return "", err
			}
			var list struct {
				Items []k8sPod `json:"items"`
			}
			if err := jsonUnmarshal(data, &list); err != nil {
				return "", fmt.Errorf("decode pod list: %w", err)
			}
			return renderPodList(ns, args["label_selector"].(string), list.Items), nil
		},
	}
}

// renderPod renders a single-pod status summary.
func renderPod(pod k8sPod) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Pod %s/%s\n", strV(pod.Metadata.Namespace), strV(pod.Metadata.Name))
	fmt.Fprintf(&b, "  UID: %s | Node: %s | PodIP: %s | Phase: %s | QoS: %s | Created: %s\n",
		strV(pod.Metadata.UID), strV(pod.Spec.NodeName), strV(pod.Status.PodIP),
		strV(pod.Status.Phase), strV(pod.Status.QOSClass), strV(pod.Metadata.CreationTimestamp))
	var totalRestarts int32
	if len(pod.Status.ContainerStatuses) > 0 {
		b.WriteString("  Containers:\n")
		for _, cs := range pod.Status.ContainerStatuses {
			totalRestarts += cs.RestartCount
			fmt.Fprintf(&b, "    - %s: image=%s, ready=%t, restarts=%d, state=%s\n",
				cs.Name, strV(cs.Image), cs.Ready, cs.RestartCount, renderState(cs.State))
			last := renderState(cs.LastState)
			if last != "null" {
				fmt.Fprintf(&b, "      lastState=%s\n", last)
			}
		}
	}
	if len(pod.Status.InitContainerStatuses) > 0 {
		b.WriteString("  InitContainers:\n")
		for _, cs := range pod.Status.InitContainerStatuses {
			totalRestarts += cs.RestartCount
			fmt.Fprintf(&b, "    - %s: image=%s, ready=%t, restarts=%d, state=%s\n",
				cs.Name, strV(cs.Image), cs.Ready, cs.RestartCount, renderState(cs.State))
		}
	}
	fmt.Fprintf(&b, "  TotalRestarts: %d\n", totalRestarts)
	if len(pod.Status.Conditions) > 0 {
		b.WriteString("  Conditions:\n")
		for _, c := range pod.Status.Conditions {
			fmt.Fprintf(&b, "    - %s=%s (%s, %s)\n", c.Type, strV(c.Status), strV(c.Reason), strV(c.LastTransitionTime))
		}
	}
	return b.String()
}

// renderPodList renders a pod list summary; empty list is success.
func renderPodList(ns, selector string, pods []k8sPod) string {
	var b strings.Builder
	fmt.Fprintf(&b, "namespace %s: %d pods (selector=%s)\n", ns, len(pods), strV(selector))
	if len(pods) == 0 {
		return b.String()
	}
	b.WriteString("NAME                                          READY  STATUS    RESTARTS  NODE           AGE\n")
	sort.Slice(pods, func(i, j int) bool { return pods[i].Metadata.Name < pods[j].Metadata.Name })
	for _, pod := range pods {
		ready, total := 0, 0
		var restarts int32
		for _, cs := range pod.Status.ContainerStatuses {
			total++
			if cs.Ready {
				ready++
			}
			restarts += cs.RestartCount
		}
		fmt.Fprintf(&b, "%-46s %d/%d   %-8s  %-8d  %-14s %s\n",
			pod.Metadata.Name, ready, total, strV(pod.Status.Phase), restarts,
			strV(pod.Spec.NodeName), formatAge(pod.Metadata.CreationTimestamp))
	}
	return b.String()
}

// ---- tool 2: list_events ----

func toolListEvents() toolDef {
	return toolDef{
		name:        "list_events",
		description: "列出命名空间内 k8s 事件（取证第一手证据），可按 involvedObject 与类型过滤。只读；命名空间须在白名单内。",
		inputSchema: map[string]any{
			"type":     "object",
			"required": []string{"namespace"},
			"properties": map[string]any{
				"namespace":     map[string]any{"type": "string"},
				"involved_kind": map[string]any{"type": "string", "description": "过滤事件关联对象类型，如 Pod/Deployment"},
				"involved_name": map[string]any{"type": "string", "description": "过滤事件关联对象名"},
				"type":          map[string]any{"type": "string", "description": "过滤事件类型 Normal/Warning"},
				"limit":         map[string]any{"type": "integer", "minimum": 1, "maximum": 500, "default": 100},
			},
		},
		validate: func(args map[string]any) (map[string]any, string) {
			ns, msg := strArg(args, "namespace", true)
			if msg != "" {
				return nil, msg
			}
			kind, msg := strArg(args, "involved_kind", false)
			if msg != "" {
				return nil, msg
			}
			name, msg := strArg(args, "involved_name", false)
			if msg != "" {
				return nil, msg
			}
			typ, msg := strArg(args, "type", false)
			if msg != "" {
				return nil, msg
			}
			if typ != "" && typ != "Normal" && typ != "Warning" {
				return nil, fmt.Sprintf("argument %q must be Normal or Warning", "type")
			}
			limit, msg := intArg(args, "limit", 100, 1, 500)
			if msg != "" {
				return nil, msg
			}
			return map[string]any{"namespace": ns, "involved_kind": kind, "involved_name": name, "type": typ, "limit": limit}, ""
		},
		call: func(ctx context.Context, s *server, args map[string]any) (string, error) {
			ns := args["namespace"].(string)
			if msg := s.checkNS(ns); msg != "" {
				return "", newToolError("policy_denied", "%s", msg)
			}
			data, _, err := s.k8sDo(ctx, http.MethodGet, "/api/v1/namespaces/"+url.PathEscape(ns)+"/events?limit=500", nil)
			if err != nil {
				return "", err
			}
			var list struct {
				Items []k8sEvent `json:"items"`
			}
			if err := jsonUnmarshal(data, &list); err != nil {
				return "", fmt.Errorf("decode events: %w", err)
			}
			kind, name, typ := args["involved_kind"].(string), args["involved_name"].(string), args["type"].(string)
			limit := args["limit"].(int)
			filtered := make([]k8sEvent, 0, len(list.Items))
			for _, ev := range list.Items {
				if kind != "" && ev.InvolvedObject.Kind != kind {
					continue
				}
				if name != "" && ev.InvolvedObject.Name != name {
					continue
				}
				if typ != "" && ev.Type != typ {
					continue
				}
				filtered = append(filtered, ev)
			}
			// 按时间倒序（最新在前）：优先 eventTime，回退 lastTimestamp。
			sort.Slice(filtered, func(i, j int) bool {
				ti, tj := filtered[i].timeKey(), filtered[j].timeKey()
				if ti == tj {
					return false
				}
				return ti > tj
			})
			if len(filtered) > limit {
				filtered = filtered[:limit]
			}
			return renderEvents(ns, kind, name, typ, filtered), nil
		},
	}
}

// timeKey returns the best timestamp for ordering (eventTime preferred).
func (e k8sEvent) timeKey() string {
	if e.EventTime != "" {
		return e.EventTime
	}
	return e.LastTimestamp
}

// renderEvents renders the event list; empty is success.
func renderEvents(ns, kind, name, typ string, events []k8sEvent) string {
	var b strings.Builder
	fmt.Fprintf(&b, "namespace %s: %d events (involved=%s/%s, type=%s)\n", ns, len(events), strV(kind), strV(name), strV(typ))
	if len(events) == 0 {
		return b.String()
	}
	b.WriteString("TIME                    TYPE     REASON       COUNT  INVOLVED                          MESSAGE\n")
	for _, ev := range events {
		count := "null"
		if ev.Count != nil {
			count = "x" + strconv.Itoa(int(*ev.Count)) // 聚合计数带 x 前缀，与「条数」区分
		}
		fmt.Fprintf(&b, "%-24s %-8s %-12s %-6s %-33s %s\n",
			strV(ev.timeKey()), strV(ev.Type), strV(ev.Reason), count,
			strV(ev.InvolvedObject.Kind)+"/"+strV(ev.InvolvedObject.Name), strV(ev.Message))
	}
	return b.String()
}

// ---- tool 3: get_pod_logs ----

func toolGetPodLogs() toolDef {
	return toolDef{
		name:        "get_pod_logs",
		description: "读取容器日志（取证核心）。支持重启前日志（previous）与尾部行数/时间范围限制；默认带时间戳。只读；命名空间须在白名单内。",
		inputSchema: map[string]any{
			"type":     "object",
			"required": []string{"namespace", "pod"},
			"properties": map[string]any{
				"namespace":     map[string]any{"type": "string"},
				"pod":           map[string]any{"type": "string"},
				"container":     map[string]any{"type": "string", "description": "容器名；缺省取 Pod 主容器"},
				"tail_lines":    map[string]any{"type": "integer", "minimum": 1, "maximum": 500, "default": 100},
				"since_seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 7200, "description": "只看最近 N 秒"},
				"previous":      map[string]any{"type": "boolean", "default": false, "description": "取上一次容器实例的日志（重启前）"},
				"timestamps":    map[string]any{"type": "boolean", "default": true, "description": "每行前缀 RFC3339 时间戳"},
			},
		},
		validate: func(args map[string]any) (map[string]any, string) {
			ns, msg := strArg(args, "namespace", true)
			if msg != "" {
				return nil, msg
			}
			pod, msg := strArg(args, "pod", true)
			if msg != "" {
				return nil, msg
			}
			container, msg := strArg(args, "container", false)
			if msg != "" {
				return nil, msg
			}
			tail, msg := intArg(args, "tail_lines", 100, 1, 500)
			if msg != "" {
				return nil, msg
			}
			since, msg := intArg(args, "since_seconds", 0, 1, 7200)
			if msg != "" {
				return nil, msg
			}
			previous, msg := boolArg(args, "previous", false)
			if msg != "" {
				return nil, msg
			}
			timestamps, msg := boolArg(args, "timestamps", true)
			if msg != "" {
				return nil, msg
			}
			return map[string]any{"namespace": ns, "pod": pod, "container": container,
				"tail_lines": tail, "since_seconds": since, "previous": previous, "timestamps": timestamps}, ""
		},
		call: func(ctx context.Context, s *server, args map[string]any) (string, error) {
			ns := args["namespace"].(string)
			if msg := s.checkNS(ns); msg != "" {
				return "", newToolError("policy_denied", "%s", msg)
			}
			q := url.Values{}
			if c := args["container"].(string); c != "" {
				q.Set("container", c)
			}
			q.Set("tailLines", strconv.Itoa(args["tail_lines"].(int)))
			if since := args["since_seconds"].(int); since > 0 {
				q.Set("sinceSeconds", strconv.Itoa(since))
			}
			if args["previous"].(bool) {
				q.Set("previous", "true")
			}
			if args["timestamps"].(bool) {
				q.Set("timestamps", "true")
			}
			path := "/api/v1/namespaces/" + url.PathEscape(ns) + "/pods/" + url.PathEscape(args["pod"].(string)) + "/log?" + q.Encode()
			data, _, err := s.k8sDo(ctx, http.MethodGet, path, nil)
			if err != nil {
				return "", err
			}
			// 空日志是成功（容器刚启动或无输出）。
			return string(data), nil
		},
	}
}

// ---- tool 4: describe_deployment ----

func toolDescribeDeployment() toolDef {
	return toolDef{
		name:        "describe_deployment",
		description: "输出 Deployment 的人类可读描述：副本状态、镜像、滚动策略、条件、关联 ReplicaSet 与近期事件。只读；命名空间须在白名单内。",
		inputSchema: map[string]any{
			"type":     "object",
			"required": []string{"namespace", "name"},
			"properties": map[string]any{
				"namespace": map[string]any{"type": "string"},
				"name":      map[string]any{"type": "string", "description": "Deployment 名"},
			},
		},
		validate: func(args map[string]any) (map[string]any, string) {
			ns, msg := strArg(args, "namespace", true)
			if msg != "" {
				return nil, msg
			}
			name, msg := strArg(args, "name", true)
			if msg != "" {
				return nil, msg
			}
			return map[string]any{"namespace": ns, "name": name}, ""
		},
		call: func(ctx context.Context, s *server, args map[string]any) (string, error) {
			ns := args["namespace"].(string)
			if msg := s.checkNS(ns); msg != "" {
				return "", newToolError("policy_denied", "%s", msg)
			}
			name := args["name"].(string)
			data, _, err := s.k8sDo(ctx, http.MethodGet, "/apis/apps/v1/namespaces/"+url.PathEscape(ns)+"/deployments/"+url.PathEscape(name), nil)
			if err != nil {
				return "", err
			}
			var dep k8sDeployment
			if err := jsonUnmarshal(data, &dep); err != nil {
				return "", fmt.Errorf("decode deployment: %w", err)
			}
			// 关联 ReplicaSet：按 ownerReferences 过滤。
			rsData, _, err := s.k8sDo(ctx, http.MethodGet, "/apis/apps/v1/namespaces/"+url.PathEscape(ns)+"/replicasets?limit=500", nil)
			if err != nil {
				return "", err
			}
			var rsList struct {
				Items []k8sReplicaSet `json:"items"`
			}
			if err := jsonUnmarshal(rsData, &rsList); err != nil {
				return "", fmt.Errorf("decode replicasets: %w", err)
			}
			owned := make([]k8sReplicaSet, 0)
			for _, rs := range rsList.Items {
				for _, ref := range rs.Metadata.OwnerReferences {
					if ref.Name == dep.Metadata.Name {
						owned = append(owned, rs)
						break
					}
				}
			}
			// 近期事件：involvedObject 为 Deployment 本身。
			evData, _, err := s.k8sDo(ctx, http.MethodGet, "/api/v1/namespaces/"+url.PathEscape(ns)+"/events?limit=500", nil)
			if err != nil {
				return "", err
			}
			var evList struct {
				Items []k8sEvent `json:"items"`
			}
			if err := jsonUnmarshal(evData, &evList); err != nil {
				return "", fmt.Errorf("decode events: %w", err)
			}
			depEvents := make([]k8sEvent, 0)
			for _, ev := range evList.Items {
				if ev.InvolvedObject.Kind == "Deployment" && ev.InvolvedObject.Name == name {
					depEvents = append(depEvents, ev)
				}
			}
			sort.Slice(depEvents, func(i, j int) bool { return depEvents[i].timeKey() > depEvents[j].timeKey() })
			if len(depEvents) > 10 {
				depEvents = depEvents[:10]
			}
			return renderDeployment(ns, dep, owned, depEvents), nil
		},
	}
}

// renderDeployment renders the describe text.
func renderDeployment(ns string, dep k8sDeployment, rss []k8sReplicaSet, events []k8sEvent) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Deployment %s/%s\n", ns, strV(dep.Metadata.Name))
	desired := "null"
	if dep.Spec.Replicas != nil {
		desired = strconv.Itoa(int(*dep.Spec.Replicas))
	}
	fmt.Fprintf(&b, "  Replicas: desired=%s, ready=%d, available=%d, updated=%d, unavailable=%d\n",
		desired, dep.Status.ReadyReplicas, dep.Status.AvailableReplicas, dep.Status.UpdatedReplicas, dep.Status.UnavailableReplicas)
	strategy := strV(dep.Spec.Strategy.Type)
	if dep.Spec.Strategy.RollingUpdate != nil {
		strategy += fmt.Sprintf(" (maxUnavailable=%s, maxSurge=%s)",
			strV(dep.Spec.Strategy.RollingUpdate.MaxUnavailable), strV(dep.Spec.Strategy.RollingUpdate.MaxSurge))
	}
	fmt.Fprintf(&b, "  Strategy: %s\n", strategy)
	containers := make([]string, 0, len(dep.Spec.Template.Spec.Containers))
	for _, c := range dep.Spec.Template.Spec.Containers {
		containers = append(containers, fmt.Sprintf("%s (%s)", c.Name, strV(c.Image)))
	}
	fmt.Fprintf(&b, "  Containers: [%s]\n", strings.Join(containers, ", "))
	if len(dep.Status.Conditions) > 0 {
		b.WriteString("  Conditions:\n")
		for _, c := range dep.Status.Conditions {
			fmt.Fprintf(&b, "    - %s=%s (%s) %s\n", c.Type, strV(c.Status), strV(c.Reason), strV(c.Message))
		}
	}
	if len(rss) > 0 {
		b.WriteString("  ReplicaSets:\n")
		for _, rs := range rss {
			fmt.Fprintf(&b, "    - %s: replicas=%d, ready=%d, available=%d\n",
				strV(rs.Metadata.Name), rs.Status.Replicas, rs.Status.ReadyReplicas, rs.Status.AvailableReplicas)
		}
	}
	if len(events) > 0 {
		b.WriteString("  Events (recent):\n")
		for _, ev := range events {
			count := "null"
			if ev.Count != nil {
				count = "x" + strconv.Itoa(int(*ev.Count))
			}
			fmt.Fprintf(&b, "    - %s %s %s (%s): %s\n", strV(ev.timeKey()), strV(ev.Type), strV(ev.Reason), count, strV(ev.Message))
		}
	}
	return b.String()
}

// ---- tool 5: get_node_conditions ----

func toolGetNodeConditions() toolDef {
	return toolDef{
		name:        "get_node_conditions",
		description: "查询节点条件（Ready/MemoryPressure/DiskPressure/PIDPressure 等），判断节点健康与资源压力。只读；集群级资源，无命名空间限制。",
		inputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"node": map[string]any{"type": "string", "description": "节点名；缺省返回全部节点"},
			},
		},
		validate: func(args map[string]any) (map[string]any, string) {
			node, msg := strArg(args, "node", false)
			if msg != "" {
				return nil, msg
			}
			return map[string]any{"node": node}, ""
		},
		call: func(ctx context.Context, s *server, args map[string]any) (string, error) {
			path := "/api/v1/nodes"
			if node := args["node"].(string); node != "" {
				path = "/api/v1/nodes/" + url.PathEscape(node)
			}
			data, _, err := s.k8sDo(ctx, http.MethodGet, path, nil)
			if err != nil {
				return "", err
			}
			var single k8sNode
			if args["node"].(string) != "" {
				if err := jsonUnmarshal(data, &single); err != nil {
					return "", fmt.Errorf("decode node: %w", err)
				}
				return renderNode(single), nil
			}
			var list struct {
				Items []k8sNode `json:"items"`
			}
			if err := jsonUnmarshal(data, &list); err != nil {
				return "", fmt.Errorf("decode node list: %w", err)
			}
			sort.Slice(list.Items, func(i, j int) bool { return list.Items[i].Metadata.Name < list.Items[j].Metadata.Name })
			var b strings.Builder
			fmt.Fprintf(&b, "%d nodes\n", len(list.Items))
			for _, n := range list.Items {
				b.WriteString(renderNode(n))
			}
			return b.String(), nil
		},
	}
}

// renderNode renders one node's conditions.
func renderNode(n k8sNode) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Node %s\n", strV(n.Metadata.Name))
	for _, c := range n.Status.Conditions {
		fmt.Fprintf(&b, "  - %s=%s (reason=%s, lastHeartbeat=%s)\n",
			c.Type, strV(c.Status), strV(c.Reason), strV(c.LastHeartbeatTime))
	}
	if len(n.Status.Conditions) == 0 {
		b.WriteString("  (no conditions)\n")
	}
	return b.String()
}

// ---- tool 6: rollout_restart ----

func toolRolloutRestart() toolDef {
	return toolDef{
		name:        "rollout_restart",
		description: "触发 Deployment 滚动重启（打 kubectl.kubernetes.io/restartedAt 注解）。写操作：仅限 MCP_RESTART_ALLOWED_NAMESPACES 命名空间，且不可命中 MCP_RESTART_PROTECT_SELECTOR 保护标签选择器。",
		inputSchema: map[string]any{
			"type":     "object",
			"required": []string{"namespace", "name"},
			"properties": map[string]any{
				"namespace": map[string]any{"type": "string"},
				"name":      map[string]any{"type": "string", "description": "Deployment 名"},
			},
		},
		validate: func(args map[string]any) (map[string]any, string) {
			ns, msg := strArg(args, "namespace", true)
			if msg != "" {
				return nil, msg
			}
			name, msg := strArg(args, "name", true)
			if msg != "" {
				return nil, msg
			}
			return map[string]any{"namespace": ns, "name": name}, ""
		},
		call: func(ctx context.Context, s *server, args map[string]any) (string, error) {
			ns := args["namespace"].(string)
			if !s.cfg.restartNS[ns] {
				return "", newToolError("policy_denied", "namespace %q is not in MCP_RESTART_ALLOWED_NAMESPACES: rollout_restart is not permitted there", ns)
			}
			name := args["name"].(string)
			// 契约: 保护标签选择器（k=v,k2=v2 全集匹配）命中 → 拒绝，仅产生 GET（不产生 PATCH）。
			if s.cfg.protectSelector != "" {
				data, _, err := s.k8sDo(ctx, http.MethodGet, "/apis/apps/v1/namespaces/"+url.PathEscape(ns)+"/deployments/"+url.PathEscape(name), nil)
				if err != nil {
					return "", err
				}
				var dep k8sDeployment
				if err := jsonUnmarshal(data, &dep); err != nil {
					return "", fmt.Errorf("decode deployment: %w", err)
				}
				if matchesAll(dep.Metadata.Labels, s.cfg.protectSelector) {
					return "", newToolError("policy_denied", "deployment %s/%s matches protect selector %q: restart refused", ns, name, s.cfg.protectSelector)
				}
			}
			restartedAt := time.Now().UTC().Format(time.RFC3339)
			patch := fmt.Sprintf(`{"spec":{"template":{"metadata":{"annotations":{"kubectl.kubernetes.io/restartedAt":%q}}}}}`, restartedAt)
			_, _, err := s.k8sDo(ctx, http.MethodPatch, "/apis/apps/v1/namespaces/"+url.PathEscape(ns)+"/deployments/"+url.PathEscape(name), []byte(patch))
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("Deployment %s/%s restart triggered: kubectl.kubernetes.io/restartedAt=%s", ns, name, restartedAt), nil
		},
	}
}

// matchesAll reports whether labels contain every k=v pair in the selector.
// 契约: 选择器语法为逗号分隔的 k=v 对，全集匹配（AND）；空标签或缺键 → 不命中。
func matchesAll(labels map[string]string, selector string) bool {
	for _, pair := range strings.Split(selector, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		k, v, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		if labels[strings.TrimSpace(k)] != strings.TrimSpace(v) {
			return false
		}
	}
	return true
}

// toolDefs registers all six tools in stable order (tools/list output determinism).
func toolDefs() []toolDef {
	return []toolDef{
		toolGetPodStatus(),
		toolListEvents(),
		toolGetPodLogs(),
		toolDescribeDeployment(),
		toolGetNodeConditions(),
		toolRolloutRestart(),
	}
}

// listTools renders the tools/list payload.
func (s *server) listTools() []map[string]any {
	out := make([]map[string]any, 0, len(s.tools))
	for _, td := range s.tools {
		out = append(out, map[string]any{
			"name":        td.name,
			"description": td.description,
			"inputSchema": td.inputSchema,
		})
	}
	return out
}
