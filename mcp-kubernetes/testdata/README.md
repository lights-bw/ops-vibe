# testdata 来源说明（硬约束 15：真实数据样本进测试）

本目录 fixture 的生成方式：**依据 Kubernetes v1.28 官方 API 类型定义构造**
（字段名与类型逐一对应 kubernetes.io 官方 API reference 的 `v1.Pod` /
`v1.Event` / `v1.Node` / `apps/v1.Deployment` / `apps/v1.ReplicaSet`），
**非现网捕获样本**，已按仓库规矩标注来源。

- `pod.json`：含 OOMKilled 终止态 + CrashLoopBackOff 等待态 + 双容器，覆盖
  `exitCode` 有值场景（137）
- `pod-missing.json`：极简 Pod（无 containerStatuses/conditions），覆盖
  缺失字段语义（缺失 ≠ 0：state 渲染为 null）
- `podlist.json`：PodList，覆盖列表渲染
- `events.json`：EventList，覆盖 `count` 有值/缺失两种（聚合计数缺失 → null）
- `deployment.json` / `replicasets.json`：describe_deployment 输入
- `nodes.json`：NodeList，覆盖 Ready=True 与 Ready=Unknown（三值语义）
- `logs.txt`：容器日志文本样本（kubelet `/log` 接口返回原文，无结构）

**不作为唯一验证依据**：协议层与 k8s 客户端行为另由假 API Server
（httptest + 自签 TLS）集成测试独立验证；接入现网集群后建议用
`kubectl get --raw` 捕获真实样本替换本目录 fixture。
