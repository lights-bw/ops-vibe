# 当前任务卡（换任务时整份替换，不要改动 CLAUDE.md）

状态：完成 | 开始时间：2026-11-27 | 完成判据：见下

## 任务

实现 `top.sh`：读 nginx access.log，输出 top3 IP 与 5xx 占比。

## 契约（AI 必须照此实现，不许自创）

- 入参：`$1` = 日志路径；无参数 → 打印 usage 并 exit 4
- 输出：
  - 前三行 `IP 次数`（按次数降序）
  - 第四行 `5xx_ratio=XX.XX%`
  - 空文件 → 只输出 `no data`
- 退出码：0 正常 / 0 空文件 / 4 文件不存在或无参数
- 5xx 分母 = 合法请求行（`NF>=9`），**不是总行数**
- 脏行（`NF<9`）跳过并向 stderr 打 `skip:malformed line N`，不许中断

## 允许

- 只用 bash + awk，零依赖
- 前 3 行必须 `set -euo pipefail`

## 验收

```bash
bash top.sh fixtures/access.log       # 10.0.0.7 24 / 10.0.0.9 15 / 10.0.0.5 12 / 5xx_ratio=10.00%
bash top.sh /nope; echo $?            # 4
bash top.sh; echo $?                  # usage, 4
: > /tmp/e.log && bash top.sh /tmp/e.log   # no data, 0
bash -n top.sh && echo 语法OK          # 本机无 shellcheck，先用 bash -n
```

## 进度

- [x] 方案要点确认
- [x] 代码写完
- [x] 四态验收通过
