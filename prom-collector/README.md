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
| `KUBELET_HOST` | `127.0.0.1` | kubelet 主机名（TLS 按证书 SAN 校验，DaemonSet 里用 `spec.nodeName`） |
| `KUBELET_PORT` | `10250` | kubelet 端口 |
| `KUBELET_TIMEOUT` | `5s` | 单次请求超时（失败重试 ≤3 次，退避 500ms/1s/2s；401/403 不重试） |
| `CA_FILE` | `/var/run/secrets/kubernetes.io/serviceaccount/ca.crt` | 校验 kubelet 证书的 CA |
| `TOKEN_FILE` | `/var/run/secrets/kubernetes.io/serviceaccount/token` | Bearer token；文件不可读时告警并按无认证继续 |

## 本地开发

```bash
go test ./...
go build -o prom-collector .
CA_FILE=path/to/ca.crt TOKEN_FILE= LISTEN_ADDR=:9100 ./prom-collector
```

本地连不上 kubelet 时退出码 3（可重试失败）；配置非法退出码 4。

## 部署

```bash
kubectl apply -f deploy/daemonset.yaml
```

镜像构建：`CGO_ENABLED=0 go build -o prom-collector .`。RBAC 需要 `nodes/stats` get（kubelet Webhook 授权模式）。Prometheus 按 Pod 注解 `prometheus.io/scrape: "true"` 抓取。
