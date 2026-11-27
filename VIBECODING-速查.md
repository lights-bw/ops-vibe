# vibecoding 速查（ops-vibe 专用）

## 1. 三个入口（任选，效果一样）

| 入口 | 操作 | 适合 |
|---|---|---|
| VS Code 扩展 | `Ctrl+Shift+P` → `Claude Code: Open in New Tab` | 主力，能看 inline diff |
| 终端 | 项目目录下 `claude` | 跑命令、看日志方便 |
| 一次性问答 | `claude -p "你的问题"` | 脚本化、快速验证通道 |

## 2. 四步循环（背下来，别改）

1. **定契约**：先写清输入/输出/退出码/错误处理，别急着让它写代码
2. **写失败用例**：让它先给测试，你确认用例表达的是真实需求
3. **只填一个函数**：一次一个文件、一个函数，附硬约束
4. **跑 → 只改失败点**：把原始报错贴回去，禁止"整体重写"

## 3. 提示词模板（直接抄）

```
任务：实现 top.sh，读 nginx access.log，输出 top3 IP 与 5xx 占比。

契约：
- 入参 $1 = 日志路径；无参数 → usage + 退出码 4
- 输出：三行 "IP 次数"，一行 "5xx_ratio=XX.XX%"
- 退出码：0 正常或空文件（空文件输出 no data）/ 4 文件不存在
- 5xx 分母 = 合法请求行（NF>=9），不是总行数

约束：
- 只用 bash + awk，不引任何依赖
- 前 3 行必须 set -euo pipefail
- 脏行（NF<9）跳过并向 stderr 打 skip:malformed line N，不许中断
- 先给我方案要点（≤5 行），再写文件

禁止：grep 无匹配时靠 pipefail 退出；用 wc -l 当分母。
```

## 4. 验证命令（真值已核对，对不上就是写错了）

```bash
cd ~/ops-vibe
bash top.sh fixtures/access.log; echo "exit=$?"

# 期望：
# 10.0.0.7 24
# 10.0.0.9 15
# 10.0.0.5 12
# 5xx_ratio=10.00%
# exit=0

basename_out=$(bash top.sh fixtures/access.log)
echo "$basename_out" | grep -q "5xx_ratio=10.00%" && echo PASS || echo FAIL

# 边界三连
: > /tmp/empty.log && bash top.sh /tmp/empty.log; echo "空文件 exit=$?"   # 期望 no data, exit=0
bash top.sh /nope; echo "不存在 exit=$?"                                  # 期望 exit=4
bash top.sh; echo "无参数 exit=$?"                                        # 期望 usage, exit=4

shellcheck -S warning top.sh && echo "shellcheck 通过"
```

## 5. 五个反模式（看到就停下来）

| 反模式 | 症状 | 正确做法 |
|---|---|---|
| 一次让它改 5 个文件 | diff 看不懂、越改越乱 | 一次一个函数 |
| 「整体重写一遍」 | 刚通过的测试又挂了 | 只贴报错 + 行号 |
| 信任它的版本号/参数 | 报 `unrecognized` / `no such attribute` | 让它先给文档链接，再用 `--help`/`go doc` 复核 |
| 接受静默失败 | `|| true`、`except: pass` | 失败必须可见（stderr + 非 0 退出码） |
| 只看能跑不看边界 | 空文件除零、文件不存在崩 | 三态必测：空 / 不存在 / 脏数据 |

## 6. 在哪执行：Windows 本机 vs 虚机

**Windows 本机自带 bash**（Git for Windows，本机实测 bash 5.3.15 + gawk 5.4），不需要开虚机就能跑这些命令。Claude Code 在 Windows 上执行命令走的也是 Git Bash。

三个入口，任选：

```bash
# ① VS Code 集成终端：Ctrl+Shift+P → Terminal: Select Default Profile → Git Bash
cd ~/ops-vibe && bash top.sh fixtures/access.log

# ② PowerShell / CMD 里直接调 bash（前提 bash --version 有输出）
cd C:\Users\huwan\ops-vibe
bash top.sh fixtures/access.log
# 若提示 bash 不是命令，用全路径：
& "D:\Program Files\Git\bin\bash.exe" top.sh fixtures/access.log

# ③ 开始菜单搜 Git Bash，双击开一个窗口
```

路径对照：`~/ops-vibe`（Git Bash） = `C:\Users\huwan\ops-vibe`（资源管理器/PowerShell）。

**必须进 Rocky 虚机的部分**（本机做不了，别硬试）：

| 事项 | 本机 Git Bash | 虚机 Rocky 10 |
|---|---|---|
| Shell 脚本逻辑、awk 聚合、退出码 | ✅ | ✅ |
| Python pytest / requests / prometheus_client | ✅ | ✅ |
| **shellcheck** | ❌ 本机未装（先用 `bash -n top.sh` 做语法检查） | ✅ `dnf install shellcheck` |
| **systemd / systemctl / journalctl** | ❌ | ✅ |
| **Go 编译出的 linux 二进制运行** | ❌ | ✅ |
| K8s / kubectl / 容器 | ❌ | ✅ |

**分工建议**：本机写代码 + 跑 shell/python 验证（快），要验 systemd、静态二进制、K8s 时同步到虚机。进阶做法是 VS Code 装 Remote-SSH 直连虚机（代码和终端都在虚机里），但**先把本机闭环跑通再上**。

## 8. 换任务时怎么处理 CLAUDE.md 和对话

**一句话：CLAUDE.md 不删、不重写；只换任务卡，然后 `/clear`。**

三层分工（各管各的，互不干扰）：

| 文件 | 放什么 | 什么时候动 |
|---|---|---|
| `~/.claude/CLAUDE.md` | 跨项目的个人偏好（回答语言、先给方案再动手） | 几个月改一次 |
| `./CLAUDE.md` | 项目的长期规矩（硬约束、语言分工、验收口径） | 规矩变了才改 |
| `./TASK.md` | **当前这一个任务**的契约与验收 | **每换一个任务整份替换** |

CLAUDE.md 用 `@TASK.md` 引入任务卡，所以换任务只改 TASK.md，宪法不动。

```text
换任务的四步：
1. git commit -am "wip: 上一个任务存档"
2. 改写 TASK.md（整份替换，别追加）
3. /clear          ← 清对话，不清规矩
4. 说一句"按 TASK.md 开工"
```

| 场景 | 删 CLAUDE.md？ | 改？ | /clear？ |
|---|---|---|---|
| 同项目换任务 | ❌ | 改 TASK.md | ✅ |
| 同一任务继续改 | ❌ | 不动 | ❌ 会丢上下文 |
| 换项目 | ❌ 各项目自己有 | — | ✅ |
| 某条规矩反复被违反 | ❌ | 加一条**可判定**的规矩 | — |
| 技术栈变了 | ❌ | 删掉过时那一条 | — |
| 对话太长变慢 | — | — | 用 `/compact` 压缩，不是 `/clear` |

**硬边界**：CLAUDE.md 只是上下文，不是强制。真要拦住（比如禁止改某目录），用 `settings.json` 的 `permissions.deny` 或 PreToolUse hook。

**体积红线**：CLAUDE.md 超 200 行会告警、超 4 MiB 直接跳过。到 200 行就该拆：用 `.claude/rules/` + `paths:` 只在相关文件被处理时加载。

## 9. 会话管理

- `/clear` 换任务前清上下文，否则旧约束会污染新任务
- `/compact` 长会话手动压缩
- `Esc` 中断跑偏的回答；`Ctrl+C` 退出
- 改坏了：`git diff` 看改动 → `git checkout -- 文件` 回滚（所以**先 commit 再让它改**）
