# mcp-kubernetes —— HermesOps 工具面：k8s 容器取证 MCP Server

HermesOps 平台的 `mcp-kubernetes`（项目文档 L4 工具面）：MCP Server（JSON-RPC 2.0 over
Streamable HTTP），以 Deployment 运行在集群内（`hermesops` 命名空间），持独立 SA `mcp-k8s`
经 API Server 只读取证容器/Pod 信息。**不 exec 进业务容器**（01 §5.2/§10.1），镜像内无
kubectl/kubeconfig（01 §5.2）。Go 1.27，零第三方依赖。

- 端点：`/mcp`（POST）、`/healthz`（探针，恒 200）、`/metrics`（monitoring-self 抓取）
- 无状态会话：不发 `Mcp-Session-Id`（02 §11.3 自检脚本兼容）
- 工具面两层防御：白名单先行拒绝（不产生 API 调用，03 SEC-06）+ RBAC 兜底
- 重试预算 6.75s（3×2s + 退避 750ms）< `MCP_TOOL_TIMEOUT` 10s（04 §F04 口径）

## 目录结构

| 文件 | 内容 |
|---|---|
| `main.go` / `mcp.go` / `k8s.go` / `tools.go` / `metrics.go` | 配置与启动 / MCP 协议层 / k8s 客户端 / 6 工具 / 自身指标 |
| `*_test.go` + `testdata/` | 单测与集成测试；fixture 来源见 `testdata/README.md`（官方类型定义生成，非现网样本） |
| `Dockerfile` | 多阶段构建，distroless nonroot |
| `deploy/deploy.yaml` | SA + RBAC + Deployment + Service + NetworkPolicy |
| `需求.md` / `需求分析.md` / `决策记录.md` | 任务三件套 |

## 本机验收（已验证 ✅）

```bash
go vet ./... && go test ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o mcp-kubernetes-linux-amd64 .
file mcp-kubernetes-linux-amd64   # 期望: ELF 64-bit LSB executable, x86-64, statically linked
```

## 镜像构建（⚠ 未验证：开发机无 docker，以下为目标环境命令）

```bash
# tag 规则（05 §6）：v<语义版本>-<commit SHA 前 7 位>，禁 latest
docker build -t harbor.internal/hermesops/mcp-kubernetes:v0.1.0-$(git rev-parse --short=7 HEAD) .
docker push  harbor.internal/hermesops/mcp-kubernetes:v0.1.0-$(git rev-parse --short=7 HEAD)
# 推送后把 deploy/deploy.yaml 的 image tag 替换为同一 tag
```

## 部署（⚠ 未验证：开发机无 kubectl，以下为目标环境命令）

```bash
# 前置冲突检查
kubectl -n hermesops get svc mcp-kubernetes      # 已存在同名 Service 则先核对再决定
kubectl get clusterrole mcp-k8s-nodes            # 同名 ClusterRole 冲突检查
kubectl -n hermesops get sa mcp-k8s

# 语法/语义校验后应用（先 dry-run）
kubectl apply --dry-run=client -f deploy/deploy.yaml
kubectl apply -f deploy/deploy.yaml

# 等待就绪
kubectl -n hermesops rollout status deploy/mcp-kubernetes --timeout=120s
```

## 目标环境验证命令（部署后逐条执行；顺序固定：healthz → initialize → tools/list → tools/call）

```bash
kubectl -n hermesops port-forward svc/mcp-kubernetes 8091:8080 &
BASE=localhost:8091

# 1) 进程活着 + k8s API 连通状态
curl -s $BASE/healthz                       # 期望 {"k8s_api":"ok","status":"ok"}

# 2) 协议握手（本实现无状态：不返回 session id，后续请求不带该头）
curl -s -X POST $BASE/mcp -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -d '{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"manual-check","version":"0.1"}}}'
curl -s -X POST $BASE/mcp -H "Content-Type: application/json" -H "Accept: application/json, text/event-stream" \
  -d '{"jsonrpc":"2.0","method":"notifications/initialized"}' -o /dev/null -w '%{http_code}'   # 期望 202

# 3) 工具清单 = 6 个，无 shell/exec 类（03 SEC-19）
curl -s -X POST $BASE/mcp -H "Content-Type: application/json" -H "Accept: application/json, text/event-stream" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}' | head -c 800

# 4) 只读工具（证明出口 NetworkPolicy 与 RBAC 都通）
curl -s -X POST $BASE/mcp -H "Content-Type: application/json" -H "Accept: application/json, text/event-stream" \
  -d '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_pod_status","arguments":{"namespace":"prod","label_selector":"app=api"}}}'

# 5) 越权调用必须被工具面拒绝，且不产生 k8s API 调用（03 SEC-06）
curl -s -X POST $BASE/mcp -H "Content-Type: application/json" -H "Accept: application/json, text/event-stream" \
  -d '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"rollout_restart","arguments":{"namespace":"core","deployment":"accounting"}}}'
# 期望 result.isError=true，text 含 "not in MCP_RESTART_ALLOWED_NAMESPACES"

# 6) 自身指标（01 §8.1 失败率 SLI）
curl -s $BASE/metrics | grep mcp_tools_call_total

kill %1
```

## 回滚

```bash
# 工作负载回滚（镜像版本回退：改 image tag 后重新 apply）
kubectl -n hermesops rollout undo deploy/mcp-kubernetes
# RBAC/NetPol 变更回退：git 历史中取上一版 deploy.yaml 重新 apply
```

## 部署前确认清单（与 `需求分析.md` §5 双处呈现；每项在下方排障表有对应条目）

| # | 参数 | 结论 / 状态 | 排障表条目 |
|---|---|---|---|
| 1 | 命名空间 | `hermesops`（按文档；apply 前查同名冲突） | T1 |
| 2 | 镜像仓库 | 已确认 `harbor.internal/hermesops/mcp-kubernetes`（2026-12-08）；tag 规则 `v<semver>-<commit7>` | T2 |
| 3 | 只读域 | `prod,channel,marketing`（**用户未确认，默认按文档** 02 §11.2） | T3 |
| 4 | 重启域 | `channel,marketing`（**用户未确认，默认按文档** 02 §11.2） | T4 |
| 5 | core 保护标签选择器 | **未确认**；`MCP_RESTART_PROTECT_SELECTOR` 默认空（仅命名空间白名单），按集群实际标签设置 | T5 |
| 6 | 端口 | 8080（定值，文档端口矩阵）；apply 前查 ns 内冲突 | T6 |
| 7 | monitoring-self / blackbox 的 Pod 标签 | **未确认**；NetPol ingress 按 `app.kubernetes.io/name: <组件名>` 匹配，与现网不符则 /metrics 抓取或 /healthz 探测被拒 | T7 |
| 8 | NetPol egress API Server CIDR | `10.20.0.10/32`（**用户未确认，默认按文档** 05 §5.1）；写错症状=工具全超时 | T8 |
| 9 | k8s 版本 / 节点 OS / CRI | v1.28.x（文档参照基准）；节点 OS/CRI 文档未写（UNKNOWN）；本工具走 API Server，不依赖 CRI | T9 |
| 10 | runAsUser / 资源 | 10002；req 300m/512Mi、lim 500m/1Gi（按文档 02 §11.2） | T10 |
| 11 | 工具超时 | `MCP_TOOL_TIMEOUT=10s`（04 §F04 口径）；内部重试预算 ≤8s，启动期断言 | T11 |

## 排障表（每条确认清单项对应；先看 /healthz 再查表）

| # | 故障 | 可观测症状 | 挽回动作 |
|---|---|---|---|
| T1 | 命名空间冲突 | apply 报 already exists | 核对是否既有平台实例；是则确认版本后再决定覆盖 |
| T2 | 镜像引用悬空 | `ImagePullBackOff` | 按 tag 规则构建并推送；确认 Harbor 权限 |
| T3 | 只读域与 Role 不对齐 | 工具面放行、API 返回 forbidden | 逐域核对 `deploy.yaml` 中 Role/Binding 与 `MCP_ALLOWED_NAMESPACES` |
| T4 | 重启域配置错误 | `rollout_restart` 在预期命名空间被拒 | 改 `MCP_RESTART_ALLOWED_NAMESPACES` 并同步改写 Role |
| T5 | 核心 Deployment 可被重启 | `rollout_restart` 对保护对象返回成功（保护选择器为空） | 设 `MCP_RESTART_PROTECT_SELECTOR`（如 `core=true`），重启 Pod 生效 |
| T6 | 端口冲突 | Service 创建失败 | 全平台统一 8080；查 ns 内同名 Service/Endpoints |
| T7 | /metrics 或 /healthz 被 NetPol 拒 | 自监控无数据 / blackbox 探测失败，Pod 本身正常 | 按现网实际标签修正 NetPol ingress 两条 podSelector |
| T8 | 工具全超时（API Server 不通） | `tools/call` 全部 timeout，`/healthz` 仍 200、body 显示 `k8s_api:unreachable` | 核对 API Server VIP 并修正 NetPol egress CIDR |
| T9 | 版本不兼容 | 解码或字段缺失异常 | v1.28.x 基准；若集群版本更老，核对所用字段是否可用 |
| T10 | 资源不足 | Pending / OOMKilled | 按容量模型调整 resources（05 §4.1） |
| T11 | 取证超时 | Agent 侧 `MCP_TOOL_TIMEOUT` 命中，日志 `tool call timeout` | 查 k8s API 延迟；预算断言保证重试不超 10s，无需调参 |

另有两个与配置无关的已知故障模式（02 §11.2.2 / 04 §F04）：
- **token 轮转**：本实现每请求重读 token 文件，无「启动读一次恒 401」问题；若仍见 401，查投影卷 `expirationSeconds` 与 kubelet 轮转日志
- **探针误用 tools/list**：本交付探针一律 `/healthz`；不要改成 tools/list

## 工具清单与权限边界

| 工具 | 权限 | 约束 |
|---|---|---|
| `get_pod_status` | 只读 | 命名空间 ∈ `MCP_ALLOWED_NAMESPACES` |
| `list_events` | 只读 | 同上 |
| `get_pod_logs` | 只读 | 同上；`tail_lines`≤500、`since_seconds`≤7200 |
| `describe_deployment` | 只读 | 同上 |
| `get_node_conditions` | 只读 | 集群级（ClusterRole 只读） |
| `rollout_restart` | 写 | 命名空间 ∈ `MCP_RESTART_ALLOWED_NAMESPACES` + 非保护标签 |

数据语义（单位/口径/缺失值）与缺失字段渲染规则见 `需求分析.md` §4。

## 退出码与 N/A 声明

- 进程退出码：`0` 优雅退出 / `1` 监听失败 / `4` 配置非法（含重试预算超上游 deadline）；`2/3` 不适用（常驻服务内部错误走 JSON-RPC 错误与 isError，不进程退出）
- 输入类别 N/A 声明：本任务为常驻 HTTP 服务，无「文件/标准输入」输入类别，验收口径四类文件输入测试（正常/空/路径错/脏行）**声明 N/A**——协议层等价覆盖：正常请求、空 body（-32700）、非法 JSON（-32700）、参数错（-32602），均有测试
- stdout 无输出；日志 JSON lines 到 stderr（ts/level/msg 固定字段）

## 未验证项清单（开发机无 docker/kubectl，按硬约束 12 显式标注）

| 环节 | 状态 | 原因 | 目标环境验证命令 |
|---|---|---|---|
| `docker build` / `push` | 未验证 | 开发机无 docker | 见上「镜像构建」 |
| `kubectl apply` 与自检 | 未验证 | 开发机无 kubectl/集群 | 见上「部署」与「目标环境验证命令」 |
| 现网 fixture 替换 | 未验证 | 无集群可抓真实样本 | `kubectl get --raw /api/v1/namespaces/prod/pods` 输出落 `testdata/` |

## 与项目文档的差异（提示回填 02-搭建实施手册）

1. 补了 `nodes` 的 ClusterRole（§11.2 缺失，`get_node_conditions` 无法授权）
2. NetPol ingress 补了 monitoring-self 与 blackbox-exporter 两条（§11.2.2 只有 Agent）
3. 01 §5.2 权限表列有 `configmaps` 而 §11.2 与工具面均不用——本交付保持一致（不加），文档建议删改
4. RBAC 按 §11.2 用 `kubectl apply` + Git 留档；工作负载可并入 Helm Chart（01 §4.3）
