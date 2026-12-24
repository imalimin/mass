---
name: mass-notify
description: Send email notifications to the current user's configured personal email address via MASS internal function invocation (notify.email).
---

# MASS 邮件通知 Skill (`mass-notify`)

向当前登录用户在 MASS「账号设置 → 个人信息」中预先配置的个人邮箱发送任务通知。收件人完全由 MASS 服务端按当前会话凭证解析，**无需也不要向用户索要邮箱地址**。

## 调用方式

在 `run_command` 中执行：

```sh
"$MASS_SKILLS_DIR/mass-notify/scripts/notify.sh" \
  --subject "任务完成通知" \
  --format markdown \
  --body "回归测试已全部通过，详情请查看会话输出。"
```

发送较长或多行正文时，可以通过 stdin 传入：

```sh
"$MASS_SKILLS_DIR/mass-notify/scripts/notify.sh" \
  --subject "构建与验收报告" \
  --format markdown <<'EOF'
## 执行摘要
- 构建状态：**成功**
- 单测结果：全部通过
EOF
```

### 参数说明

| 参数 | 必填 | 说明 |
| --- | --- | --- |
| `--subject <text>` | 是 | 邮件主题（1..200 UTF-8 字节，不能包含换行） |
| `--body <text>` | 否 | 邮件正文（1..65536 UTF-8 字节）；未传时从 stdin 读取 |
| `--format text\|markdown` | 否 | 正文格式，默认 `text` |
| `--idempotency-key <key>` | 否 | 单 Run 幂等键（最大 128 字节）；未传时自动基于 `subject + body + format` 生成摘要，如需在同一 Run 内有意重复发送相同内容，可传入不同的 key |

## 非阻塞错误处理守则

邮件通知是辅助能力，**绝不能打断或阻塞主任务**：

1. 收到以下任一错误码时，**不要调用 `ask_user` 中断当前任务，也不要循环重试**：
   - `user_email_not_configured`：用户尚未配置个人邮箱；
   - `notification_unavailable`：服务端未开启官方邮件通知或 SMTP 暂不可用；
   - `notification_disabled_in_eval`：当前为评测/隐藏会话，已自动禁止外发；
   - `rate_limited`：触发单 Run（最多 3 次）或单用户每小时（最多 20 次）频控；
   - `idempotency_in_progress` / `idempotency_conflict`：幂等冲突或同请求仍在投递；
   - `delivery_failed`：SMTP 投递失败（`effect: unknown` 时严禁自动重发）。
2. 遇到失败后继续完成主流程，并在最终回复中简要说明通知未发送及原因（例如提示用户前往侧边栏「账号设置 → 个人信息」配置邮箱）。
