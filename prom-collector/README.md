# prom-collector
> ops-vibe 模板仓库的完整交付样例

k8s 环境下 Prometheus 采集器（MVP）：DaemonSet 每节点常驻，直连本节点 kubelet `/stats/summary`，暴露 `/metrics` 供 Prometheus 抓取。纯 Go stdlib，无第三方依赖。

## 指标

- `node_cpu_usage_nano_cores` / `node_memory_working_set_bytes` / `node_network_receive_bytes_total` / `node_network_transmit_bytes_total`
- `container_cpu_usage_nano_cores{namespace,pod,container}` / `container_memory_working_set_bytes{namespace,pod,container}`
- `prom_collector_scrape_success`（抓取成败，恒 200 契约）/ `prom_collector_scrape_duration_seconds` / `prom_collector_build_info{version}`（`up` 由 Prometheus 合成）

## 环境变量

| 变量 | 默认 | 说明 |
|---|---|---|
| `LISTEN_ADDR` | `:9100` | 监听地址 |
| `KUBELET_HOST` | `127.0.0.1` | kubelet 地址（TLS 按证书 SAN 校验；DaemonSet 用 `status.hostIP` 即节点 IP——`spec.nodeName` 是主机名，CoreDNS 不发布 Node 记录，解析不通） |
| `KUBELET_PORT` | `10250` | kubelet 端口 |
| `KUBELET_TIMEOUT` | `5s` | 单次请求超时；共 3 次尝试（2 次重试），Full Jitter 退避 `U(0,500ms)`/`U(0,1s)`；单次抓取总预算 8s（< Prometheus 默认 `scrape_timeout` 10s）；400/403 不重试，首次 401 重读 token 后重试一次 |
| `CA_FILE` | `/var/run/secrets/kubernetes.io/serviceaccount/ca.crt` | 校验 kubelet 证书的 CA |
| `TOKEN_FILE` | `/var/run/secrets/kubernetes.io/serviceaccount/token` | Bearer token；**每次请求前重读文件**（kubelet 在 80% 寿命时轮转），文件不可读时按无认证继续 |
| `KUBELET_INSECURE_TLS` | `false` | 跳过 kubelet 证书校验（kubeadm 默认 kubelet serving 证书为自签、链不到集群 CA，与 metrics-server 同因；先 `openssl s_client -connect <节点IP>:10250` 确认 issuer/SAN 再置 `true`） |

## 本地开发

```bash
go test ./...
go build -o prom-collector.exe .        # Windows 开发机直跑
# 交叉编译 Linux 静态二进制（Rocky 10.x 等任意 Linux 内核可直接运行）
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o prom-collector-linux-amd64 .
```

本地连不上 kubelet 时退出码 3（可重试失败）；配置非法退出码 4。

## 镜像构建（Linux 环境构建，与开发机 OS 无关）

开发机是 Windows 也没关系：构建在 Docker 的 Linux 构建阶段里完成，产物是 Linux 静态镜像。Go 源码无任何平台相关代码。

```bash
# 单架构（默认 linux/amd64），本地用
docker build -t prom-collector:0.1.0 -f Dockerfile .
# 多架构（amd64 + arm64，需 buildx）并直接推私有仓库
docker buildx build --platform linux/amd64,linux/arm64 \
  -t <registry>/monitoring/prom-collector:0.1.0 --push -f Dockerfile .
```

镜像仅 1 层，只含 `/prom-collector` 静态二进制；非 root（uid 65534）、readOnlyRootFilesystem、无 capabilities，CA/Token 靠 ServiceAccount 挂载，不依赖系统证书。

## 部署前确认清单（必读）

以下环境值已与你确认（2026-11-29，见 `决策记录.md`），其余按清单逐项核对后再 apply：

| # | 项 | 结论 / 动作 |
|---|---|---|
| 1 | 命名空间 `monitoring` | 已确认保留；apply 前先 `kubectl get ns monitoring`——若已存在同名且非监控用途的命名空间，改 yaml 里 4 处 namespace 后再 apply |
| 2 | **镜像仓库（必改）** | yaml 里 `image: <registry>/...` 的 `<registry>` 替换为你的私有仓库地址并 `docker push`；未替换直接 apply 必 ImagePullBackOff；私有仓库认证另配 `imagePullSecrets` |
| 3 | tolerations `operator: Exists` | 已确认保留——采集器含控制面节点（kubeadm 默认 NoSchedule taint 下同样落盘） |
| 4 | resources 配额 | 已确认保持默认（req 50m/32Mi、lim 200m/64Mi）；有命名空间级 ResourceQuota 时按配额规范调整 |
| 5 | 端口 9100 | apply 前 `kubectl get svc -A | grep 9100` 查集群内冲突（node_exporter 常见同端口） |
| 6 | 抓取发现 | 已走 Service 注解 `prometheus.io/scrape`；确认你的 Prometheus 启用了 `role: service` 注解发现，否则换 ServiceMonitor |
| 7 | RBAC / SA / 安全上下文 | 技术默认（`nodes/stats` get、非 root 65534、readOnlyRootFilesystem）；集群有 PSA/PodSecurity 策略时按需适配 |

## 部署

前置：k8s 集群可达、`kubectl` 可用、镜像对每个节点可见（推私有仓库，或离线导入）。

```bash
# 1) 推镜像（私有仓库先 docker login；无仓库则见下方离线方式）
docker tag prom-collector:0.1.0 <registry>/monitoring/prom-collector:0.1.0
docker push <registry>/monitoring/prom-collector:0.1.0
#    然后把 deploy/daemonset.yaml 里 image 的 <registry> 替换为你的仓库地址
#    （见「部署前确认清单」第 2 项；私有仓库认证另配 imagePullSecrets）

# 2) 部署（含 Namespace/SA/ClusterRole/Binding/DaemonSet/Service）
kubectl apply -f deploy/daemonset.yaml

# 3) 验证
kubectl -n monitoring get pods -o wide                 # 每节点 1 个，Running 1/1
kubectl -n monitoring logs -l app=prom-collector       # JSON lines 日志在 stderr
kubectl -n monitoring port-forward svc/prom-collector 9100:9100
curl -s http://127.0.0.1:9100/metrics | head -20       # 应见 node_cpu_usage_nano_cores 等
```

- **离线节点（air-gap）**：`docker save prom-collector:0.1.0 -o pc.tar` → scp 到节点 → `ctr -n k8s.io images import /tmp/pc.tar`（Rocky 上 containerd 同理），`imagePullPolicy: IfNotPresent` 下即可用
- **RBAC**：`nodes/stats` get（kubelet Webhook 授权模式），已随 yaml 部署
- **与 node_exporter 共存**：本采集器不走 hostNetwork/hostPort，不占宿主 9100；两者节点 CPU/内存/网络指标有重叠，长期建议只保留一个，或用 relabel 去重

## Prometheus 抓取

- 默认方式：**Service 注解**（yaml 已带）——`prometheus.io/scrape: "true"`、`prometheus.io/port: "9100"`，抓 Service 端点
- 替代方式：ServiceMonitor/PodMonitor（选择器 `app=prom-collector`、端口名 `metrics`），与注解二选一，避免重复抓取

## Rocky Linux 10.x 兼容性

- **二进制**：`CGO_ENABLED=0` 纯静态，内核 3.2+ 即可运行，Rocky 10（6.x 内核）无兼容问题
- **运行时**：OCI 标准镜像，containerd / cri-o 均可
- **宿主机直跑**（不进 k8s 时，Rocky 节点上）：

  ```bash
  CA_FILE=/etc/kubernetes/pki/ca.crt TOKEN_FILE=/path/to/sa-token \
  KUBELET_HOST=127.0.0.1 ./prom-collector-linux-amd64
  ```

## 排障

| 现象 | 原因 | 处理 |
|---|---|---|
| Pod 退出码 3，日志 `read CA failed` | ServiceAccount 未挂载 / 路径不对 | 查 `serviceAccountName` 与 `automountServiceAccountToken` |
| `scrape_success` 0，日志 `kubelet returned 403` | RBAC 缺 `nodes/stats` | 重新 apply yaml 里的 ClusterRole/Binding |
| `scrape_success` 0，日志 `kubelet returned 401` | token 过期 | 采集器每次请求前重读 token 文件并自动重试一次；仍 401 检查 RBAC 与 token 有效性 |
| 日志 `x509: certificate signed by unknown authority` | kubeadm 默认 kubelet 自签证书，链不到集群 CA（metrics-server 同因） | `openssl s_client -connect <节点IP>:10250` 确认 issuer/SAN 后置 `KUBELET_INSECURE_TLS=true`；若集群启用 serverTLSBootstrap，则挂对应 CA 到 `CA_FILE` |
| 日志 `certificate ... SAN` 不匹配 | kubelet 证书无节点 IP SAN | `KUBELET_HOST` 用节点 IP（DaemonSet 已是 `status.hostIP`），或重签 kubelet 证书 |
| Prometheus 抓不到 target | 未启用 service 注解发现 | 查 prometheus.yml 的 `kubernetes_sd_configs` 是否含 `role: service` 及 relabel 规则 |
