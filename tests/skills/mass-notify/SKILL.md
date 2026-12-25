---
name: mass-notify
description: Send email notifications to the current user's configured personal email address via MASS internal function invocation (notify.email). ONLY use for important or urgent alerts, or when the user explicitly requests email notification; never send unsolicited routine updates.
---

# MASS 邮件通知 Skill (`mass-notify`)

向当前登录用户在 MASS「账号设置 → 个人信息」中预先配置的个人邮箱发送任务通知。收件人完全由 MASS 服务端按当前会话凭证解析，**无需也不要向用户索要邮箱地址**。

## 发送约束（必须严格遵守）

邮件通知会直接触达用户个人邮箱，**仅允许在以下三种情况下发送通知**：

1. **用户主动诉求**：用户在指令中明确要求发送邮件通知（例如“完成后发邮件告诉我”“把结果发送到我邮箱”）。
2. **重要事项**：存在需要用户知晓的关键里程碑、重大结论、核心产物完成或重要风险发现（例如长耗时后台任务最终完成并产出关键报告）。
3. **紧急情况**：出现需要用户立即关注或人工介入的紧急告警、严重故障、安全异常或阻塞性失败。

**严禁在以下情况发送通知**：
- 常规问答、日常中间进度同步、琐碎修改或用户正在当前会话中等待的普通回复；
- 未经用户明确要求且不属于“重要”或“紧急”范畴的顺手推送；
- 无法确认是否达到重要/紧急标准时，**默认不发送邮件**，直接在当前会话中回复即可。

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
