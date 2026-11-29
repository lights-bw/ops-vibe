# prom-collector

k8s 环境下 Prometheus 采集器（MVP）：DaemonSet 每节点常驻，直连本节点 kubelet `/stats/summary`，暴露 `/metrics` 供 Prometheus 抓取。纯 Go stdlib，无第三方依赖。

## 指标

- `node_cpu_usage_nano_cores` / `node_memory_working_set_bytes` / `node_network_receive_bytes_total` / `node_network_transmit_bytes_total`
- `container_cpu_usage_nano_cores{namespace,pod,container}` / `container_memory_working_set_bytes{namespace,pod,container}`
- `prom_collector_build_info{version}` / `up`

## 环境变量

| 变量 | 默认 | 说明 |
|---|---|---|
| `LISTEN_ADDR` | `:9100` | 监听地址 |
| `KUBELET_HOST` | `127.0.0.1` | kubelet 主机名（TLS 按证书 SAN 校验，DaemonSet 里用 `spec.nodeName`，Pod 网络直连节点 IP，不需 hostNetwork） |
| `KUBELET_PORT` | `10250` | kubelet 端口 |
| `KUBELET_TIMEOUT` | `5s` | 单次请求超时；共 3 次尝试（2 次重试），Full Jitter 退避 `U(0,500ms)`/`U(0,1s)`；单次抓取总预算 8s（< Prometheus 默认 `scrape_timeout` 10s）；400/401/403 不重试 |
| `CA_FILE` | `/var/run/secrets/kubernetes.io/serviceaccount/ca.crt` | 校验 kubelet 证书的 CA |
| `TOKEN_FILE` | `/var/run/secrets/kubernetes.io/serviceaccount/token` | Bearer token；文件不可读时告警并按无认证继续 |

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

## 部署

前置：k8s 集群可达、`kubectl` 可用、镜像对每个节点可见（推私有仓库，或离线导入）。

```bash
# 1) 推镜像（私有仓库先 docker login；无仓库则见下方离线方式）
docker tag prom-collector:0.1.0 <registry>/monitoring/prom-collector:0.1.0
docker push <registry>/monitoring/prom-collector:0.1.0
#    然后把 deploy/daemonset.yaml 里 image 改为你的仓库地址
#    （私有仓库认证另配 imagePullSecrets）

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
| `/metrics` 503，日志 `kubelet returned 403` | RBAC 缺 `nodes/stats` | 重新 apply yaml 里的 ClusterRole/Binding |
| 日志 `x509: certificate signed by unknown authority` | kubelet 证书不是集群 CA 签发（个别发行版） | 挂 `kubelet-serving-ca` ConfigMap 到 `CA_FILE` |
| 日志 `certificate ... SAN` 不匹配 | kubelet 证书无节点名 SAN | `KUBELET_HOST` 改用节点 IP，或重签 kubelet 证书 |
| Prometheus 抓不到 target | 未启用 service 注解发现 | 查 prometheus.yml 的 `kubernetes_sd_configs` 是否含 `role: service` 及 relabel 规则 |
