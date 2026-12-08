// mcp.go: MCP protocol layer (JSON-RPC 2.0 over Streamable HTTP).
// 契约: 单端点 POST /mcp；无状态（不发 Mcp-Session-Id、不校验会话头，02 §11.3 自检
// 脚本显式兼容「server 未返回会话 id」分支）；不支持 JSON-RPC batch（MCP 规范明确禁用）。
// 错误码：坏 JSON→-32700、batch→-32600、未知方法→-32601、参数错→-32602；
// 工具业务失败走 result{isError:true}，不抛 JSON-RPC 错误。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// maxMCPBody caps the request body (1MB is far beyond any legitimate call).
const maxMCPBody = 1 << 20

// supportedProtocolVersions: MCP spec revisions this server implements.
var supportedProtocolVersions = map[string]bool{
	"2024-11-05": true,
	"2025-03-26": true,
	"2025-06-18": true,
}

const latestProtocolVersion = "2025-06-18" // UNKNOWN: 之后是否有新修订

// server holds all dependencies injected via newServer (no implicit global state).
type server struct {
	cfg     *config
	k8s     k8sAPI
	metrics *metrics
	tools   []toolDef
	byName  map[string]*toolDef
}

// newServer wires config + k8s seam + tool registry + metrics.
func newServer(cfg *config, k8s k8sAPI) *server {
	s := &server{cfg: cfg, k8s: k8s, metrics: newMetrics()}
	s.tools = toolDefs()
	s.byName = make(map[string]*toolDef, len(s.tools))
	for i := range s.tools {
		s.byName[s.tools[i].name] = &s.tools[i]
	}
	return s
}

// rpcRequest is a single JSON-RPC 2.0 request object (batch is rejected).
type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

// rpcError is the JSON-RPC error object.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// rpcResponse is the JSON-RPC response envelope.
type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeRPC(w http.ResponseWriter, id json.RawMessage, result any, rpcErr *rpcError) {
	var raw json.RawMessage
	if result != nil {
		raw, _ = json.Marshal(result)
	}
	writeJSON(w, http.StatusOK, rpcResponse{JSONRPC: "2.0", ID: id, Result: raw, Error: rpcErr})
}

func isNotification(id json.RawMessage) bool {
	return len(id) == 0 || string(id) == "null"
}

// handleMCP serves one JSON-RPC exchange. 契约: Accept 头若存在且不含
// application/json 或 text/event-stream → 406；GET → 405；Content-Type 非
// application/json → 415；通知（无 id）成功返回 202 空 body。
func (s *server) handleMCP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "only POST is supported on /mcp"})
		return
	}
	if accept := r.Header.Get("Accept"); accept != "" &&
		!strings.Contains(accept, "application/json") &&
		!strings.Contains(accept, "text/event-stream") {
		writeJSON(w, http.StatusNotAcceptable, map[string]string{"error": "Accept must include application/json or text/event-stream"})
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" && !strings.HasPrefix(ct, "application/json") {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "Content-Type must be application/json"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxMCPBody+1))
	if err != nil {
		writeRPC(w, nil, nil, &rpcError{Code: -32700, Message: "failed to read request body"})
		return
	}
	if len(body) > maxMCPBody {
		writeRPC(w, nil, nil, &rpcError{Code: -32700, Message: "request body too large"})
		return
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		writeRPC(w, nil, nil, &rpcError{Code: -32700, Message: "empty request body"})
		return
	}
	// MCP 规范明确禁止 JSON-RPC batch：数组请求直接 -32600。
	if strings.HasPrefix(strings.TrimSpace(string(body)), "[") {
		writeRPC(w, nil, nil, &rpcError{Code: -32600, Message: "JSON-RPC batch is not supported by MCP"})
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeRPC(w, nil, nil, &rpcError{Code: -32700, Message: "parse error"})
		return
	}
	if req.JSONRPC != "2.0" {
		writeRPC(w, nil, nil, &rpcError{Code: -32600, Message: "jsonrpc must be \"2.0\""})
		return
	}
	// 通知（无 id）：仅 notifications/initialized 有定义，成功返回 202 空 body。
	if isNotification(req.ID) {
		switch req.Method {
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		default:
			logJSON("debug", "unknown notification ignored", "method", req.Method)
			w.WriteHeader(http.StatusAccepted)
			return
		}
	}
	switch req.Method {
	case "initialize":
		s.handleInitialize(w, req)
	case "ping":
		writeRPC(w, req.ID, map[string]any{}, nil)
	case "tools/list":
		writeRPC(w, req.ID, map[string]any{"tools": s.listTools()}, nil)
	case "tools/call":
		s.handleToolCall(w, r, req)
	default:
		writeRPC(w, req.ID, nil, &rpcError{Code: -32601, Message: fmt.Sprintf("method %q not found", req.Method)})
	}
}

// handleInitialize answers the MCP handshake. 契约: params 缺 protocolVersion
// → -32602；支持版本回显客户端请求版本，未知版本回最新支持版本（2025-06-18）。
func (s *server) handleInitialize(w http.ResponseWriter, req rpcRequest) {
	var params struct {
		ProtocolVersion string          `json:"protocolVersion"`
		Capabilities    json.RawMessage `json:"capabilities"`
		ClientInfo      json.RawMessage `json:"clientInfo"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil || params.ProtocolVersion == "" {
		writeRPC(w, req.ID, nil, &rpcError{Code: -32602, Message: "initialize requires params.protocolVersion"})
		return
	}
	version := params.ProtocolVersion
	if !supportedProtocolVersions[version] {
		logJSON("warn", "client requested unsupported protocol version, replying with latest", "requested", version, "replied", latestProtocolVersion)
		version = latestProtocolVersion
	}
	result := map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
		"serverInfo":      map[string]any{"name": "mcp-kubernetes", "version": version},
	}
	writeRPC(w, req.ID, result, nil)
}

// handleToolCall executes one tool. 契约: 参数名未知 → -32602；必填缺失/类型错
// → -32602；工具执行受 MCP_TOOL_TIMEOUT 整体 deadline 约束；业务失败（策略拒绝、
// k8s 错误、超时）返回 result{isError:true} + 明确消息，同时计入 /metrics。
func (s *server) handleToolCall(w http.ResponseWriter, r *http.Request, req rpcRequest) {
	var params struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		writeRPC(w, req.ID, nil, &rpcError{Code: -32602, Message: "invalid tools/call params"})
		return
	}
	td, ok := s.byName[params.Name]
	if !ok {
		writeRPC(w, req.ID, nil, &rpcError{Code: -32602, Message: fmt.Sprintf("unknown tool %q", params.Name)})
		return
	}
	args, argErr := td.validate(params.Arguments)
	if argErr != "" {
		s.metrics.recordTool(td.name, "invalid_args", 0)
		writeRPC(w, req.ID, nil, &rpcError{Code: -32602, Message: argErr})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.toolTimeout)
	defer cancel()
	start := time.Now()
	text, err := td.call(ctx, s, args)
	dur := time.Since(start)
	status := "success"
	if err != nil {
		status = errStatus(err)
		logJSON("info", "tool call failed", "tool", td.name, "status", status, "err", err.Error())
		// 契约: 工具返回空文本时，错误原因必须进 content.text——Agent 只读 content，
		// 拒因不可见会导致它把「策略拒绝」误判为「权限临时问题」再换方式重试（02 §11.3 两层防御）。
		if text == "" {
			text = err.Error()
		}
	}
	s.metrics.recordTool(td.name, status, dur)
	result := map[string]any{
		"content": []map[string]string{{"type": "text", "text": text}},
		"isError": err != nil,
	}
	writeRPC(w, req.ID, result, nil)
}

// handleHealthz is the probe endpoint. 契约: 恒 200（进程活着即返回，不因 API
// Server 故障摘流——探针只回答「进程活着」，工具面可用性由自检与 metrics 覆盖，
// 02 §11.2 探针注释）；body 附 k8s API 连通状态供人工排障参考。
func (s *server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	k8sAPI := "ok"
	ctx, cancel := context.WithTimeout(r.Context(), 1*time.Second)
	defer cancel()
	if _, _, err := s.k8s.do(ctx, http.MethodGet, "/version", nil); err != nil {
		k8sAPI = "unreachable"
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "k8s_api": k8sAPI})
}

// handleMetrics renders the Prometheus text exposition.
func (s *server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = w.Write([]byte(s.metrics.render()))
}
