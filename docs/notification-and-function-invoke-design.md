# MASS 消息通知与统一内部函数反调（Func Invoke）设计方案

## 1. 背景与设计目标

为 MASS Agent Harness 增加消息通知能力，首期支持管理员在 `mass.yaml` 配置官方 Email SMTP 信息，并在会话执行期间由 Agent 向当前用户预先设置的邮箱推送通知。

同时，本设计严格遵守 MASS 的核心架构原则：

1. **保持 Harness 薄 Tool 集合**：不向 `pkg/harness` 或 `internal/hosts/mass/specs.go`（11 个平台工具）新增专用 `send_notification` Tool；`mass-bench` / Harbor 评测环境零改动、零感知。
2. **宿主凭证绝对隔离**：官方 SMTP 密码等全局机密仅驻留宿主进程内存，严禁注入 `run_command` 沙箱环境变量或写入 Skill 包。
3. **单一可信收件人来源**：用户邮箱仅由用户在「个人信息页面」维护；发送接口不接受任意 `to` 参数，收件人 100% 由服务端根据当前会话凭证反查用户资料得到，从根源消除 Prompt Injection / Open Relay 数据外泄风险。
4. **统一内部反调扩展点**：设计空间与会话无关的全局 `func invoke` 接口（`POST /api/v1/functions/invoke`），首期注册 `notify.email`，未来统一承接类似的 MASS 内部能力反调。
5. **非阻塞失败体验**：用户未设置邮箱、官方 SMTP 未开启或投递失败时，返回清晰的结构化错误给 Agent，不调用 `ask_user` 挂起或打断主任务执行。

---

## 2. 总体架构与调用链路

```text
Agent (LLM)
  │  run_command (复用现有标准工具，零新增 Tool)
  ▼
官方通知 Skill CLI ($MASS_SKILLS_DIR/mass-notify/scripts/notify.sh)
  │  携带宿主自动注入的 $MASS_API_URL + Authorization: Bearer $MASS_RUN_TOKEN
  ▼
MASS HTTP Gateway: POST /api/v1/functions/invoke
  │  1. AuthenticateRunToken -> 解析可信 Principal {User.ID, RunID, SessionID, SpaceID, Eval}
  │  2. 路由到注册函数 "notify.email"
  │  3. 拦截评测/隐藏会话 (Eval == true -> 403 notification_disabled_in_eval)
  │  4. 校验 notifications.email.enable == true
  │  5. 按 Principal.User.ID 实时查库获取 users.email
  │  6. 幂等 (含 in-flight 并发防重与参数校验) / 频控 / 内容与 Header 注入校验
  │  7. 调用 internal/notify (SMTPS / STARTTLS) 发送邮件
  │  8. 记录会话诊断日志 & audit_logs (失败降级)，返回统一 JSON 信封 (含 request_id)
  ▼
Skill CLI 透传结果给 Agent（失败时返回明确错误码，不打断继续运行）
```

### 与 Harness Core / Host Adapter 的解耦边界

| 模块 | 职责与改动范围 |
| :--- | :--- |
| `pkg/harness` | **零改动**。完全复用现有 `run_command` 与 Skill 挂载机制。 |
| `internal/hosts/mass/specs.go` | **零改动**。不新增任何平台级 `ToolSpec`。 |
| `internal/hosts/cli` | **零改动**。`mass-bench` / Harbor 评测环境不暴露通知接口。 |
| `internal/app/identity` | 扩展 `User.Email`、`Repository.UserByID`、`UpdateUserEmail`、`AuthenticateRunToken` 及 `BearerPrincipal` 元信息（`RunID`、`SessionID`、`Eval`）。 |
| `internal/bootstrap` | 扩展 `Config.Notifications.Email` 配置解析与校验；在 `buildCommandEnv` 中签发带 `RunID`/`SessionID`/`Eval` 的 `MASS_RUN_TOKEN`；装配 `notify` 与 `functions/invoke` 处理器。 |
| `internal/notify` | 新增纯发送层：渠道抽象接口 + SMTP 实现（SMTPS / STARTTLS、UTF-8 MIME、Header 注入防护、纯 Go Markdown 转安全 HTML）。 |
| `internal/transport/http` | 调整通用 `decodeBody` 上限为 `64 KiB`；新增 `PUT /api/v1/auth/me/profile`（个人资料邮箱维护）与独立 `POST /api/v1/functions/invoke` 网关。 |
| `api/openapi.yaml` & 前端 | 更新 OpenAPI 契约并运行 `make generate` 同步 `api.generated.ts`；在侧边栏 `AccountSettings` 菜单新增「个人信息」弹窗。 |
| 官方 Skill (`mass-notify`) | 作为标准 Skill 包提供 `SKILL.md` 与极薄 CLI 脚本，由管理员按需导入空间并自主绑定到目标 Agent，零凭证、零 SMTP 依赖。 |

---

## 3. 用户凭证注入链路（复用现有机制）

`mass` 已具备单次 `run_command` 级别的临时凭证签发、注入与即时吊销链路，本方案直接复用，不新造环境变量或凭证通道：

1. **现有签发与吊销（`internal/app/identity/openapi_tokens.go`）**：
   - `Service.IssueRunReadToken(space, actorID)` 生成 32 字节随机 Bearer Token，以 SHA-256 为 key 存入内存 `s.ephemeral`，值 `BearerPrincipal` 中包含 `User{ID: actorID}`、`SpaceID`、`TokenID`、`Scope`。
   - `internal/bootstrap/runtime.go` 的 `buildCommandEnv(c, auth, s)` 在每次 `run_command` 执行前向子进程注入 `MASS_API_URL`、`MASS_SPACE_ID`、`MASS_SESSION_ID`、`MASS_RUN_TOKEN`，并在命令结束时立即执行 `revoke()` 吊销。
   - 无论 Run 由网页 Cookie 还是 OpenAPI Token 发起，`run.Snapshot.ActorID` 均对应有效的 `users.id`。
2. **最小扩展点**：
   - 在 `run.Snapshot` 中透传会话的隐藏/评测标识（如 `Hide bool`），在 `BearerPrincipal` 中补充 `RunID string`、`SessionID string`、`Eval bool`（均由服务端在 `buildCommandEnv` 签发时从 `run.Snapshot` 绑定，不信任客户端自报值）：
     - `RunID` 用于单 Run 频控、幂等键命名空间与 `audit_logs.target_id`；
     - `SessionID` 用于对齐 `AGENTS.md`，将 `function.invoked` / `function.failed` 写入会话诊断日志（`diagnostic.Store.Write`）；
     - `Eval`（对应评测创建的隐藏会话 `Hide == true`）用于在 `notify.email` 中阻断真实邮件外发，避免批量评测污染用户收件箱与频控额度。
   - 新增空间无关的临时 Token 校验方法 `Service.AuthenticateRunToken(ctx, rawToken) (BearerPrincipal, error)`：仅查询 `s.lookupEphemeralBearer(hash)`，直接返回绑定好的 `BearerPrincipal`（明确拒绝 `BearerScopeOpenAPI` 等持久化 Token）；原有 `AuthenticateBearer(ctx, rawToken, space, allowedScopes...)` 对空间只读端点的鉴权契约保持 100% 不变。
   - 收到 `func invoke` 请求后，用 `principal.User.ID` **实时查库**获取 `users.email`（不将邮箱缓存在内存 Token 中，确保用户在会话期间刚更新的邮箱立即生效）。

---

## 4. 数据库变更

为支持 `users.email` 未来用于登录，需要全局 `UNIQUE` 约束并统一大小写规范。

拟新增迁移文件：`db/migrations/00026_user_email.sql`（并同步将 `db/migrations/embed.go` 中的 `CurrentVersion` 从 `25` 更新为 `26`）

```sql
-- +goose NO TRANSACTION
-- +goose Up
ALTER TABLE users
  ADD COLUMN email VARCHAR(254) CHARACTER SET ascii COLLATE ascii_bin NULL AFTER username,
  ADD UNIQUE KEY users_email_unique (email);
```

### 数据约束与规范化规则

- **空值处理**：MariaDB/MySQL 中 `UNIQUE` 索引允许多个 `NULL`。用户未设置或主动清空邮箱时，**必须写入 `NULL`，严禁写入空字符串 `""`**。
- **格式规范化**：写入前执行 `strings.ToLower(strings.TrimSpace(email))`，并通过 `net/mail.ParseAddress` 校验单个纯邮箱地址（拒绝带显示名如 `"Alice <a@b.com>"`、多地址、非 ASCII 字符及 `\r`/`\n` 控制字符）。
- **唯一冲突**：更新邮箱若命中 `users_email_unique` 冲突，返回 `identity.ErrConflict`，HTTP 层映射为 `409 Conflict`（`code: "email_already_in_use"`）。
- **Repository 扩展（`internal/app/identity/types.go` & `internal/adapter/mariadb`）**：
  - `User` 结构体增加 `Email string \`json:"email,omitempty"\``。
  - 新增 `UserByID(ctx context.Context, userID string) (User, error)`（`SELECT id, username, email FROM users WHERE id = ?`）。
  - 新增 `UpdateUserEmail(ctx context.Context, userID string, email *string) (User, error)`（`email == nil` 时更新为 `NULL`）。
  - 同步更新 `Session(...)`、`Password(...)` 的查询语句，附带读取 `u.email`（使用 `sql.NullString` 扫描）。
  - **隐私边界（不读取邮箱的查询）**：
    - `Members(...)` 保持**不查询 `u.email`**，避免同空间成员列表暴露他人个人邮箱；
    - `AuthenticateBearerToken(...)` 保持**不查询 `u.email`**（仅查询 `u.id, u.username`），从而 `GET /api/v1/openapi/context` 复用现有代码时 `principal.User.Email` 为空并在 JSON 序列化时被 `omitempty` 省略，不会向 OpenAPI Token 持有方暴露明文邮箱；`func invoke` 依赖 `UserByID` 实时查库，不依赖 `AuthenticateBearerToken`。

---

## 5. 个人信息页编辑邮箱（与通知配置解耦）

用户个人页编辑邮箱本质是维护个人基础信息，**不检查也不耦合 `notifications.email.enable`**。

1. **`GET /api/v1/auth/me`**（现有接口）：
   - 返回当前登录用户的 `identity.User`（包含 `id`、`username`、`email`）。
2. **`PUT /api/v1/auth/me/profile`**（新增）：
   - **鉴权**：仅允许已登录的会话 Cookie（`mass_session`），拒绝 `MASS_RUN_TOKEN` 与 OpenAPI Token。
   - **请求体**：
     ```json
     {
       "email": "user@example.com"
     }
     ```
     传入 `""` 或 `null` 表示清空邮箱（数据库置为 `NULL`）。
   - **响应**：
     - `200 OK`：返回更新后的 `identity.User`。
     - `400 Bad Request`：邮箱格式不合法。
     - `409 Conflict`：该邮箱已被其他账号占用（`email_already_in_use`）。
3. **前端「个人信息」交互设计（`frontend/src/app/App.tsx`）**：
   - **入口位置**：复用侧边栏底部的 `AccountSettings` 弹出菜单，在「创建空间」上方新增「个人信息」菜单项，与「创建空间」「退出登录」并列。
   - **弹窗形态**：点击「个人信息」后打开 `<dialog>` 模态框（沿用现有 `CreateSpaceDialog` 的样式、焦点的恢复与 ESC/遮罩关闭规范），**不新增顶层前端路由**，因此无需改动后端 `isUIRoute()` 白名单，且在任意空间或子页面内均可随时打开与关闭而不打断当前工作流。
   - **表单内容与行为**：
     - 只读展示当前「用户名」（`me.data.username`）；
     - 「个人邮箱」输入框（`type="email"`，初始值为 `me.data.email ?? ""`，placeholder 如 `name@example.com`，支持直接修改或清空）；
     - 底部操作区提供「清空邮箱」（当前有值时可用）、「取消」、「保存」按钮；提交留空内容或点击「清空邮箱」均向 `PUT /api/v1/auth/me/profile` 发送 `{"email": ""}`（服务端落库为 `NULL`）；
     - 提交中禁用输入与按钮防重复提交；成功后更新 `['me']` React Query 缓存、弹出 Snackbar 提示（如“个人邮箱已更新”/“个人邮箱已清空”）并关闭弹窗；
     - 失败时在弹窗内以 `role="alert"` 展示明确提示（`400` 提示邮箱格式不合法、`409` `email_already_in_use` 提示该邮箱已被其他账号占用）；
     - 全程不依赖、不判断后端 SMTP 开关状态（`notifications.email.enable`）。

---

## 6. 官方 SMTP 配置与发送层设计

### `mass.yaml` 配置（`internal/bootstrap/config.go`）

```yaml
notifications:
  email:
    enable: false
    smtp_host: "smtp.exmail.qq.com"
    smtp_port: 465
    smtp_email: "noreply@afinn.cn"
    smtp_password: "..."
```

### 配置校验与内置默认值

- **`enable: false`（默认）**：跳过 `smtp_*` 字段校验，不影响本地开发、CI、Android 等未配置邮件环境的启动；调用 `notify.email` 时返回 `503 notification_unavailable`。
- **`enable: true`**：`ValidateService()` 强制校验：
  - `smtp_host` 非空且不含空白/控制字符；
  - `smtp_port` 在 `1..65535` 范围内；
  - `smtp_email` 为合法单邮箱地址（同时作为 SMTP 登录用户名与固定发件人 `From`）；
  - `smtp_password` 非空。
- **内置默认策略（无需暴露为配置项）**：
  - 传输加密：`smtp_port == 465` 使用隐式 TLS（SMTPS），其余端口使用 STARTTLS；
  - 单次发送超时：`15s`（各环节按实际执行位置遵循各自既定超时配置，不强行覆盖：`run_command` 遵循 `tools.code.timeout`，HTTP 网关遵循自身请求超时，SMTP 发送器遵循 `15s`；上游超时触发 `r.Context()` 取消时立即中断 SMTP 操作）；
  - 频控：单 Run 最多 `3` 次，单用户每小时最多 `20` 次；
  - 单封邮件正文上限：`64 KiB`（主题上限 `200` 字节）；
  - 安全红线：`smtp_password` 绝不进入沙箱、客户端响应、服务日志或诊断日志。

### `internal/notify` 实现要点

- 定义渠道无关接口（便于未来扩展其他通知渠道），首期实现 `SMTPSender`：
  - 全程绑定 `context.Context` 与 `15s` 超时（含 TCP Dial、TLS 握手、AUTH、DATA）；
  - 统一 UTF-8 MIME 编码（RFC 2047 编码 `Subject`，`Content-Transfer-Encoding: base64` 或 `quoted-printable`）；
  - 严格禁止 `subject` 与所有邮件头包含 `\r` / `\n`（防 SMTP Header Injection）；
  - 固定 `From: <smtp_email>`，自动生成标准 `Date` 与 `Message-ID`，不开放自定义 `From` / `Reply-To` / `Cc` / `Bcc`；
  - `format: "text"` 发送 `text/plain; charset=UTF-8`；`format: "markdown"` 不引入重型第三方依赖，在服务端采用纯 Go 安全子集转换（先对原文执行全量 `html.EscapeString` 杜绝 `<script>` / 危险标签与内联事件注入，再将标题、段落与换行、无序/有序列表、加粗、行内代码、围栏代码块及仅 `http://`/`https://` 协议链接渲染为安全 HTML），构造 `multipart/alternative` 同时附带纯文本降级部分。

---

## 7. 全局 Func Invoke 接口设计

设计统一的全局内部函数反调入口，与具体空间、会话路径解耦，未来所有类似的 MASS 内部能力反调均复用该网关。

### 接口定义

- **Endpoint**：`POST /api/v1/functions/invoke`
- **路由与鉴权**：独立注册（不复用强绑定 `space_id` 路径参数的 `registerBearerScoped`），**仅接受** `Authorization: Bearer <MASS_RUN_TOKEN>`（通过 `identity.Service.AuthenticateRunToken` 校验）；显式拒绝匿名请求、浏览器 `mass_session` Cookie、普通 `BearerScopeOpenAPI` Token 与已吊销 Token；不依赖路径中的 `space_id`，不做浏览器 `Origin` 校验。
- **请求体上限与超时**：
  - 通用 `internal/transport/http/identity.go` 中的 `decodeBody` 请求体上限统一从 `16 KiB` 调整为 **`64 KiB`**；
  - `POST /api/v1/functions/invoke` 网关使用独立的 **`128 KiB`** 请求体上限（确保 `notify.email` 最大 `64 KiB` 正文叠加 JSON 转义与请求信封后不会被误截断）；
  - 网关自身处理超时设为 `20s`（略大于 SMTP `15s`，为查库与日志收尾预留余量；实际执行仍按当前链路各环节各自超时配置生效）。
- **Optional Header**：`Idempotency-Key: <string>`（最大 128 字节，用于单 Run 幂等防重）。

### 统一请求信封

```json
{
  "function": "notify.email",
  "arguments": {
    "subject": "任务完成通知",
    "body": "回归测试已全部通过，详情请查看会话结果。",
    "format": "markdown"
  }
}
```

### 统一响应信封

**成功（HTTP `200 OK`）：**
```json
{
  "ok": true,
  "request_id": "<X-Request-ID>",
  "result": {
    "channel": "email",
    "to_masked": "u***@example.com",
    "message_id": "<...>"
  }
}
```

**失败（语义化 HTTP 状态码 + 统一错误结构）：**
```json
{
  "ok": false,
  "request_id": "<X-Request-ID>",
  "error": {
    "code": "user_email_not_configured",
    "message": "No email address is configured in user profile settings."
  }
}
```

### 函数注册表抽象

```go
type InvokeError struct {
	HTTPStatus int
	Code       string
	Message    string
	Effect     string // optional: "none" | "unknown"
}

type FunctionHandler func(
	ctx context.Context,
	principal identity.BearerPrincipal,
	idempotencyKey string,
	args json.RawMessage,
) (any, *InvokeError)
```

网关统一完成：请求体大小限制、JSON 解析、Token 鉴权、按 `function` 路由（未注册返回 `404 function_not_found`）、耗时统计、诊断日志与审计日志。

### 首期注册函数：`notify.email`

- **输入参数（`arguments`）**：
  - `subject`（`string`，必填，`1..200` 字节，禁止 `\r`/`\n`）
  - `body`（`string`，必填，`1..65536` 字节）
  - `format`（`string`，可选，`"text"` | `"markdown"`，默认 `"text"`）
  - **不接受 `to`、`cc`、`bcc`、附件等字段**（JSON 解析开启 `DisallowUnknownFields`）。
- **执行流程与错误码**：
  1. 若 `principal.Eval` 为 `true`（评测/隐藏会话）→ `403` `notification_disabled_in_eval`（`effect: "none"`），严禁触发真实外发；
  2. 若 `!cfg.Notifications.Email.Enable` → `503` `notification_unavailable`（`effect: "none"`）；
  3. 校验 `arguments` 合法性 → 失败返回 `400` `invalid_request`（`effect: "none"`）；
  4. 按 `principal.User.ID` 查库获取 `users.email` → 为空返回 `422` `user_email_not_configured`（`effect: "none"`）；
  5. 若请求携带 `Idempotency-Key`，检查 `(principal.RunID, idempotencyKey)` 幂等状态表（含请求参数 SHA-256 摘要）：
     - 若对应条目处于 **in-flight（投递中）** → 返回 `409` `idempotency_in_progress`（`effect: "unknown"`），防止并发双发；
     - 若对应条目已成功但参数摘要不一致 → 返回 `409` `idempotency_conflict`（`effect: "none"`）；
     - 若对应条目已成功且参数摘要一致 → 直接返回原成功结果（不重复计入频控）；
     - 若不存在 → 原子写入 **in-flight 占位**后再继续执行（若投递在 `effect: "none"` 阶段失败则释放占位允许后续修正重试；若进入 `effect: "unknown"` 或成功则保留记录）；
     - 若未传 `Idempotency-Key` → 跳过幂等直接执行。
  6. 校验频控（单 Run `<= 3`，单用户每小时 `<= 20`）→ 超限返回 `429` `rate_limited`（`effect: "none"`，并释放本次 in-flight 占位）；
  7. 调用 `internal/notify` 发送邮件：
     - 建连/认证前失败 → 释放 in-flight 占位，返回 `503` `notification_unavailable`（`effect: "none"`）；
     - `DATA` 写入或终态响应阶段超时/断连 → **不自动重试**，返回 `502` `delivery_failed`（`effect: "unknown"`）；
     - 成功 → 将幂等条目更新为已成功缓存、记录诊断与审计日志，返回 `200`（收件人仅返回脱敏值 `to_masked`）。

---

## 8. 官方通知 Skill（`mass-notify`）

作为标准 Skill 包提供，**由管理员按需导入空间并自主绑定到目标 Agent**（不引入全局内置/自动挂载机制，完全复用现有 `$MASS_SKILLS_DIR` 挂载体系）。绑定后挂载在 `$MASS_SKILLS_DIR/mass-notify/`，包含：

1. **`SKILL.md`**：
   - 说明调用 `scripts/notify.sh` 向当前用户已绑定的个人邮箱发送通知，无需也不要向用户索要邮箱地址。
   - **非阻塞错误处理规范**：
     - 收到 `user_email_not_configured`、`notification_unavailable`、`notification_disabled_in_eval`、`rate_limited`、`idempotency_in_progress` 或 `delivery_failed` 时，**不要调用 `ask_user` 中断当前任务，也不要循环重试**；
     - 继续完成后续主流程，并在最终答复中简要说明通知未发送及原因（例如提示用户前往侧边栏「账号设置 → 个人信息」配置邮箱）。
   - 提供简明的命令示例（支持 `--subject`、`--format text|markdown`、`--body` 或通过 stdin 传入长正文，以及可选 `--idempotency-key <key>`）。
2. **`scripts/notify.sh`**：
   - 读取 `$MASS_API_URL` 和 `$MASS_RUN_TOKEN`；
   - **安全 JSON 构造**：严禁纯 shell 字符串拼接转义；按 `jq` → `python3` 的降级顺序生成标准 JSON 请求体（宿主机与 Android VM 镜像均已覆盖）；
   - **幂等键策略**：支持显式 `--idempotency-key <key>`；未显式传入时基于 `subject + body + format` 计算摘要作为默认 `Idempotency-Key`（既防止重试误重发，也允许同一 Run 内通过显式 key 区分有意重复发送的相同内容）；
   - 发送 `POST $MASS_API_URL/api/v1/functions/invoke`（`function: "notify.email"`）；
   - `ok: true` 时打印结果并退出 `0`；失败时将 `error.code` 与 `error.message` 输出到 stderr 并退出非零。

---

## 9. 关键系统约束与可观测性

1. **防重发与取消语义**：
   - 单 Run 幂等缓存保存在宿主内存（按 Run 生命周期或固定 TTL 清理），通过 in-flight 占位与参数摘要校验防止并发双发或同 Key 误复用。
   - Run 取消或 `run_command` 达到自身超时（`tools.code.timeout`）时，子进程被终止导致 HTTP 连接断开，`r.Context()` 触发取消中断 SMTP 操作；`DATA` 阶段中断后严格标记 `effect: "unknown"` 且不重试。
2. **频控与防滥用**：
   - 频控锚定在服务端 Token 绑定的 `RunID` 与 `User.ID` 上，沙箱内无法绕过。
   - 收件人完全由服务端从 `users.email` 读取，彻底免疫 Prompt Injection 诱导外发到第三方邮箱；评测/隐藏会话自动阻断外发。
3. **审计与诊断（对齐 `AGENTS.md`）**：
   - `session.jsonl` 自动记录 `run_command` 的执行与输出；
   - 依托 `principal.{SpaceID, SessionID, RunID}` 通过 `diagnostic.Store.Write` 写入会话诊断日志（可由 `GET /api/v1/diagnostic-logs` 下载），事件名为 `function.invoked` / `function.failed`（包含 `function="notify.email"`、`run_id`、`user_id`、脱敏收件人、`duration_ms`、`error_code`、`effect`、`request_id`，不记录密码与邮件正文）；
   - 当 `principal.SpaceID != ""` 时写入 `audit_logs`（`action = "function.notify.email"`，`target_id = principal.RunID`）；**审计写入失败仅记录 warn 级服务日志，绝不覆盖或阻断已成功投递的 `200 OK` 响应**。
4. **多环境兼容**：
   - 复用既有 `MASS_API_URL` 本地回环通道，Linux `bwrap` 与 Android VM 行为一致；v1 不支持邮件附件。

---

## 10. 实施清单与验证计划

1. **数据库与 Identity 层**：
   - 新增 `db/migrations/00026_user_email.sql` 并同步更新 `db/migrations/embed.go`（`CurrentVersion = 26`）；
   - 扩展 `identity.User`、`Repository`（`UserByID`、`UpdateUserEmail`）、`BearerPrincipal`（`RunID`、`SessionID`、`Eval`）、`AuthenticateRunToken` 及 MariaDB 实现与单测（回归验证 `Members()` 与 `AuthenticateBearerToken()` 不暴露 `email`）。
2. **配置与通知发送层**：
   - 扩展 `internal/bootstrap/config.go`（`notifications.email.{enable,smtp_host,smtp_port,smtp_email,smtp_password}`）、同步更新 `configs/mass.example.yaml` 及配置校验单测；
   - 实现 `internal/notify` SMTP 发送器及单元测试（含 Header 注入防护、MIME 编码、纯 Go Markdown 转安全 HTML、超时取消）。
3. **HTTP 接口、OpenAPI 契约与前端个人信息弹窗**：
   - 调整 `decodeBody` 上限为 `64 KiB`；实现 `PUT /api/v1/auth/me/profile` 及 `GET /api/v1/auth/me` 返回 `email`（鉴权、格式校验、唯一冲突 `409`、清空置 `NULL`、`GET /api/v1/openapi/context` 不暴露邮箱测试）；
   - 实现独立 `POST /api/v1/functions/invoke` 网关（`128 KiB` 上限、`request_id`、仅允许 `MASS_RUN_TOKEN`）与 `notify.email` 处理器（鉴权、评测会话拦截 `403`、未配置邮箱 `422`、未启用 `503`、频控 `429`、幂等并发/参数冲突 `409`、会话诊断日志写入、审计失败降级、正常发信测试）；
   - 更新 `api/openapi.yaml` 并执行 `make generate` 同步 `frontend/src/lib/api.generated.ts`；
   - 在前端 `AccountSettings` 菜单实现「个人信息」`<dialog>` 弹窗（邮箱查看、保存、清空与错误提示）。
4. **官方通知 Skill**：
   - 编写标准 Skill 包 `mass-notify`（`SKILL.md` + `scripts/notify.sh`，支持 `jq` → `python3` 安全 JSON 编码与 `--idempotency-key`），由管理员导入空间并绑定到测试 Agent 完成端到端联调（已配邮箱发送成功、未配邮箱返回失败且不中断 Run）。
