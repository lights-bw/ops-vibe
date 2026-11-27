# 当前任务卡（换任务时整份替换，不要改动 CLAUDE.md）

状态：待验收（冒烟需 Hermes 存活环境）| 开始时间：2026-11-28 | 完成判据：验收全过

## 任务

实现 `relay.py`：Alertmanager webhook → Hermes 的签名转发器。
Alertmanager 发不出自定义头，Hermes 强制校验 `X-Webhook-Signature-V2`，
relay 收原始 POST、算 HMAC 签名、转发 Hermes、把响应原样还给 Alertmanager。

## 契约（AI 必须照此实现，不许自创）

- 单文件 `relay.py`，仅标准库（http.server/urllib/hmac/hashlib/json/os/time）
- 配置全走环境变量：
  - `HERMES_WEBHOOK_URL`（默认 `http://127.0.0.1:8644/webhooks/alertmanager`）
  - `RELAY_PORT`（默认 8645）；监听 0.0.0.0:RELAY_PORT（K8s 里 Alertmanager 跨 Pod 访问）
  - `HERMES_WEBHOOK_SECRET`；缺失 → stderr 报错 + exit 4
- 签名（已给定，照抄）：
  `ts = str(int(time.time()))`；`sig = hex(HMAC-SHA256(secret, "<ts>.<body>"))`
- 转发请求头就这三个，不多不少：
  `Content-Type: application/json`、`X-Webhook-Timestamp: <ts>`、`X-Webhook-Signature-V2: <hex>`
- body 原样透传，不解析不改写；Content-Length 缺失按空 body 处理
- 响应：
  - Hermes 任意状态码 → 原样返回该状态码 + body（响应 Content-Type 固定 application/json）
  - 转发异常（超时/连不上等）→ 502 + `{"error": "<原因>"}`
  - 转发超时固定 30s
- 不重试（Alertmanager 侧自带重试）；relay 无状态，重跑无副作用
- 日志 JSON lines 到 stderr：请求行字段固定 `ts`/`level`/`path`/`hermes_status`/`body_len`（转发失败附加 `error`）；启动/退出行字段 `ts`/`level`/`msg`
- 退出码：SIGTERM/SIGINT 优雅退出 0；缺 SECRET/坏配置 4；端口被占 2

## 允许

- 参考实现已给（`do_POST` 片段），行为照抄
- 测试用 stdlib unittest（本机 Python 3.13 无 pytest，不加依赖），`test_relay.py` 放同目录

## 验收

fixture 真值：固定 `secret=test-secret`、`ts=1700000000`、`body=fixtures/alertmanager-sample.json`，
跑参考实现存出 `fixtures/relay.sig`；日后拿到 Hermes 实际通过的样例则替换。

```bash
python -m unittest test_relay -v
# 必须覆盖：签名对 fixture byte 级相等；缺 SECRET → exit 4；
#           mock upstream 挂掉 → 502；body 原样透传 + 三个头齐全
```

手动冒烟（Hermes 活着时）：

```bash
HERMES_WEBHOOK_SECRET=xxx python relay.py &
curl -s -X POST -d @fixtures/alertmanager-sample.json http://127.0.0.1:8645/alerts
# 期望：响应 = Hermes 的状态码 + body；relay 的 stderr 打出 JSON 日志行
```

## 进度

- [x] 契约确认
- [x] 代码写完
- [x] fixture + 单测过（9 用例全过）
- [ ] 冒烟验收过（需 Hermes 存活环境）
