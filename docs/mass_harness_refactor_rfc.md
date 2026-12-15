# MASS Harness Core 与业务宿主分层重构方案

## 1. 重构目标与锁定约束

本次重构将当前与 MASS SaaS 深度耦合的 `internal/runtime` 彻底拆分为**「纯净执行内核（`pkg/harness`）」**与**「平等业务宿主（`internal/hosts/*`）」**两层，使 MASS 服务端、Android 嵌入端以及 Harbor / Terminal-Bench 4.1 评测 CLI 共享同一套零业务包袱的 Agent 执行内核。

**锁定约束**：

- **零历史兼容包袱（严分内核与宿主反序列化边界）**：`pkg/harness` 彻底移除 `LegacyRenderer`、`LegacyRendererV3`、`LegacyCounter`、`run_code` / `run_code_js` / `run_code_go`、`legacyTools`，且 `harness.ModelConfig` 不含 `CredentialID`；宿主侧 `internal/domain/run.ModelConfig` 仅保留 `CredentialID` JSON 反序列化兼容字段，确保启用了 `DisallowUnknownFields()` 的 `journal.Decode` 读取 schema 9 之前的历史不可变快照时不报 `storage.ErrSchema`。
- **零数据库 Schema 与对象路径变更**：现有 MariaDB 表结构（schema 17）与 TOS 路径布局（`session.jsonl` 含 `subagent_run`、工作区快照、大输出 `<prefix>/<space_id>/sessions/<session_id>/tool-outputs/<file>`、图片对象 `<prefix>/<space_id>/sessions/<session_id>/images/<id><ext>`）完全不变。
- **零多租户与重型云 SDK 穿透**：
  - `pkg/harness` 内部不出现 `SpaceID`、`ActorID`、`identity`、`mariadb`、`tos`、`storage.Ref`、`http` 路由等业务概念；
  - `pkg/harness` 核心根包与编排子包（`loop` / `budget` / `context` / `model` / `tool` / `stdtools` / `subagent` / `memstore`）**零依赖第三方云厂商 SDK**（禁引 `cloudwego/eino` 与 `volcengine-go-sdk`）；具体厂商协议隔离在可选叶子包 `pkg/harness/provider/openai`（纯标准库 `net/http` SSE）与 `pkg/harness/provider/ark`（封装 `eino-ext/ark`）中。
- **强制架构与工程门禁闭环**：
  - 通过 `pkg/harness/arch_test.go` 在 CI 中检查 `go list -deps`，禁止 `pkg/harness/...` 直接或间接引入 `internal/*`、数据库驱动、TOS SDK 或 Web 框架，并禁止非 `provider/ark` 子包引入云厂商 SDK；
  - 同步将 `./pkg/...` 纳入 `Makefile`（`GO_PACKAGES`）与 `scripts/check-boundaries.mjs`，并同步迁移 `scripts/acceptance-evidence.json` 中指向旧路径的验收锚点，确保 `make verify` 全链路绿灯。
- **多端统一覆盖**：`cmd/mass` 与 `cmd/mass-android`（`full` 模式复用 `bootstrap.Serve`）共享 `internal/hosts/mass`；`cmd/mass-bench` 通过 `internal/hosts/cli` 接入 Harbor / Terminal-Bench 4.1。

## 2. 目标目录结构与依赖方向

依赖严格单向：所有业务宿主单向依赖 `pkg/harness`，`pkg/harness` 零依赖 `internal/*`。

```text
pkg/harness/                          # 纯净执行内核（零依赖 internal/* 与云厂商 SDK）
├── engine.go                         # 唯一入口：Engine.Run(ctx, RunRequest) (Outcome, error)
├── types.go                          # 领域类型：Message/ToolCall/ToolSpec/Usage/BlobRef/Record/SubagentTurn
├── errors.go                         # 语义错误：ErrBudget/ErrOverflow/ErrProtocol/ErrUnknownEffect/WaitingInputError
├── ports.go                          # 5 大宿主 Port 接口定义
├── arch_test.go                      # CI 架构依赖门禁测试
├── loop/                             # ReAct 执行循环（基于 ToolCapabilities 通用编排并发与挂起）
├── budget/                           # 步数/时间/Token 预算树（支持显式 MaxTotalTokens 与子 Agent 递归记账）
├── context/                          # 上下文投影、Token 动态校准、compact_context、紧急溢出裁剪
├── model/                            # 模型调用编排（重试/协议校验/错误分类/预算结算/64MB 图片 LRU 缓存）
├── provider/                         # 可选标准模型客户端叶子包（仅通过 CredentialFunc 解耦鉴权）
│   ├── openai/                       # 纯标准库 net/http SSE 客户端（默认开启 include_usage，零外部依赖）
│   └── ark/                          # 火山方舟客户端（隔离封装 eino-ext/ark 依赖树）
├── tool/                             # JSON Schema 校验、能力标志路由、并发分发、可插拔 ToolRegistry
├── stdtools/                         # 基于 Environment Port 的标准工具（read/write/edit/glob/grep/run_command）
├── subagent/                         # 隔离上下文子 Agent 编排（单轮 memstore 隔离 + RunStore 跨轮 resume_id 持久化）
└── memstore/                         # 内存 RunStore + Blob 存储（支持子 Agent 历史表，供单测与 CLI 复用）

internal/hosts/                       # 各业务宿主适配层（地位平等，单向依赖 pkg/harness）
├── mass/                             # MASS SaaS 宿主（同时服务 cmd/mass 与 cmd/mass-android）
│   ├── store.go                      # 实现 harness.RunStore（桥接 storearchive.Runtime/session.jsonl + ContentStore）
│   ├── env.go                        # 实现 harness.Environment（FileService + ToolOutputStore + command.Runner + 短期 MASS_RUN_TOKEN）
│   ├── credentials.go                # 提供 CredentialFunc（调用 identity.Service.ResolveRunSecret 解密密钥）
│   ├── observer.go                   # 实现 harness.Observer（实时驱动内存 journal/agui.Live/Recorder/run_progress/diagnostic）
│   ├── tools.go                      # 注册 MASS 业务专属工具（ask_user / update_plan / web）
│   └── orchestrator/                 # 原 runtime/scheduler + runtime/supervisor（回归平台控制面）
└── cli/                              # 无头 CLI / Harbor 评测宿主（服务 cmd/mass-bench）
    ├── env.go                        # 独立容器直连 Environment（保留容器环境与后台进程、支持绝对路径/symlink 与本地 Spill）
    ├── credentials.go                # 读取后即刻抹除进程环境中的 MASS_API_KEY / MASS_BASE_URL，防止向被测脚本泄露
    └── observer.go                   # 每步增量原子刷盘 /logs/agent/trajectory.json（兼容 Harbor ATIF）与 Token 统计

cmd/
├── mass/                             # 现有 MASS 服务端 CLI
├── mass-android/                     # 现有 Android JNI 桥接（随 bootstrap.Serve 自动切换内核）
├── mass-guest-agent/                 # 现有 Android QEMU Guest 执行代理
└── mass-bench/                       # 新增：零 CGO 静态编译无头评测 CLI（对接 Harbor BaseInstalledAgent）
```

## 3. 核心领域模型与 5 大 Port 接口

### 3.1 核心精简模型（`pkg/harness/types.go`）

彻底剔除 `SpaceID`、`ActorID`、`AgentSourceSpaceID`、`BaseSnapshotID`、`DefinitionRef`：

- **`RunRequest`**：
  - 会话与指令：`SessionID`、`RunID`、`SystemPrompt`、`Skills`（挂载元数据：`Name`、`Version`、`Description`、`Resources`）、`Subagents`（预配置子 Agent 定义列表）、`Tools`（启用的工具名列表）。
  - 模型参数：`Model`（`Provider`、`ModelID`、`ContextWindow`、`MaxOutputTokens`、`Temperature`、`MaxAttempts`）。
  - 预算策略：`Budget`（`MaxSteps`、`Timeout`、`MaxInputTokens`、`MaxTotalTokens`（可选显式总上限；为 `0` 时按 `MaxSteps * (MaxInputTokens + MaxOutputTokens)` 推导）、`Compression`、`EmergencyTargetPercent`）。
  - 输入与恢复：`InitialInput`（可选：新轮次用户文本 + `[]ImagePart`；恢复续跑时置空）、`StepsCompleted`（供 `waiting_input` 恢复续跑）。
- **`BlobMeta` 与 `BlobRef`**：
  - `BlobMeta{Kind, Name, MediaType, Ext}`：携带规范化后的媒体类型与文件扩展名（如 `.png` / `.jpg`）。
  - `BlobRef{ID, SHA256, MediaType, Size, Path}`：不透明二进制引用；宿主 `PutBlob` 必须回填会话内相对路径（如 `images/<id><ext>`），屏蔽底层 TOS Key 与本地目录差异的同时保证历史回放路径一致。
- **`ToolSpec` 与正交能力标志（`ToolCapabilities`）**：用声明式元数据彻底取代内核对 `ask_user`、`update_plan` 等业务工具名的硬编码：
  ```go
  type ToolCapabilities struct {
  	ReadOnly        bool // 允许在 read_only 模式的子 Agent 中使用
  	SubagentAllowed bool // 允许暴露给子 Agent（ask_user / update_plan 设为 false）
  	SuspendsRun     bool // 可能挂起当前 Run（如 ask_user）：loop 强制将其排在同一步常规工具之后执行，且单步最多允许 1 次
  	ParallelSafe    bool // 同一步内连续无状态调用是否允许并发批处理（如只读且无 resume_id 的 run_subagent）
  }
  ```
- **`Record`（5 种核心主会话历史记录）**：
  1. `UserTurn`（`EventID`、用户文本、非图片附件摘要、图片 `[]ImagePart`）
  2. `AssistantStep`（`Step`、`AttemptID`、`RetryOf`、`EventID`、`MessageID`、回复文本、`Reasoning`、Native 消息、`ToolCalls`、`Usage`、`Observation`、`Projection` 元数据）
  3. `ToolOutcome`（`CallID`、`NativeCallID`、`ResponseEventID`、`ToolName`、`Status`、`Error`、`SideEffect`、`DurationMS`、`Data`、`SpilledOutputs`、`Images`）
  4. `ContextSummary`（`EventID`、摘要正文、覆盖边界 `Through`、`Scope`、关联 `ProjectionID`、紧急溢出归档 `SpilledOutput`）
  5. `SystemNotice`（`EventID`、`Kind`、`Text`——由宿主按需注入的纯文本环境状态提示，如 `missing_local_files`、工作区快照回滚提示 `workspace_restore`、前序非成功运行提示 `failed_run`；内核原样投影为用户态提示消息块，不感知底层快照或业务状态机）
- **`SubagentTurn` 与 `SubagentHistory`（子 Agent 跨轮历史模型）**：完整记录 `SubagentID`、`ParentCallID`、`ParentSubagentID`、`Depth`、`Role`、`Mode`、`Tools`、`Task`、`Instructions`、`AgentAlias`、`AgentID`、`VersionID`、`ResumedFrom`、起止耗时、`Status`、`Error`、`SideEffect`、`StepsUsed`、`TouchedFiles`、`Usage` 以及该子轮次的步骤（`[]AssistantStep` + `[]ToolOutcome`）与摘要（`[]ContextSummary`）。

### 3.2 五大 Port 接口（`pkg/harness/ports.go`）

```go
// 1. 底层模型流式传输：provider/openai 与 provider/ark 提供标准实现，宿主也可注入自定义网关或 Fake
type ModelClient interface {
	Stream(ctx context.Context, req ModelRequest, onDelta func(TextDelta) error) (ModelReply, error)
}

// 供标准 provider 注入的极简凭证回调（剥离 identity.Service 与环境变量读取细节）
type CredentialFunc func(ctx context.Context) (apiKey string, baseURL string, err error)

// 2. 状态、子 Agent 历史与大对象存储：统一取代 *journal.Journal 与 *resource.ContentStore
type RunStore interface {
	LoadHistory(ctx context.Context, sessionID string) ([]Record, error)
	Append(ctx context.Context, sessionID string, records ...Record) error

	// 子 Agent 历史存取：同时支撑同轮/跨轮/跨节点 resume_id 续聊与 session.jsonl subagent_run 落盘
	LoadSubagentHistory(ctx context.Context, sessionID, subagentID string) (SubagentHistory, bool, error)
	SaveSubagentTurn(ctx context.Context, sessionID string, turn SubagentTurn) error

	// 多模态图片等大对象存取
	PutBlob(ctx context.Context, meta BlobMeta, data []byte) (BlobRef, error)
	GetBlob(ctx context.Context, ref BlobRef) ([]byte, error)
}

// 3. 执行环境：将「工具语义」与「沙箱/路径/远端 Spill 缓存策略」彻底解耦
type Environment interface {
	// 文件与检索：路径合法性（os.Root 相对路径 vs 容器绝对路径/symlink）与虚拟前缀
	// （$MASS_SKILLS_DIR/<skill>/...、$MASS_SESSION_DIR/tool-outputs/<file>）均由宿主解析。
	// ReadFile 支持按 Range 流式区间读取大文件；当 Range == nil 且头部嗅探为图片时返回原始图片字节供 stdtools 规范化。
	ReadFile(ctx context.Context, req ReadFileReq) (ReadFileResp, error)
	WriteFile(ctx context.Context, req WriteFileReq) (WriteFileResp, error)
	EditFile(ctx context.Context, req EditFileReq) (EditFileResp, error)
	Glob(ctx context.Context, req GlobReq) (GlobResp, error)
	Grep(ctx context.Context, req GrepReq) (GrepResp, error)

	// 命令执行：宿主负责沙箱或直连策略，并注入 MASS_SKILLS_DIR 与 MASS_SESSION_DIR（按需预回水历史 Spill 文件）
	Exec(ctx context.Context, req ExecReq) (ExecResp, error)

	// 结构化大输出 Spill（支持字节流或临时文件落盘）：
	// MASS 宿主写本地缓存并异步上传 TOS；CLI 宿主写本地目录；返回 ErrSpillUnsupported 时内核退化为纯内存截断。
	SaveSpill(ctx context.Context, req SpillReq) (SpilledOutput, error)
}

// 4. 统一可观测性：取代分散的 trace.Recorder / LiveUI.Delta / OnProgress / diagnostic
// 契约：Emit 在调用协程内同步无阻塞更新宿主内存态；任何跨网络 I/O 由宿主异步或后台独立超时处理。
type Observer interface {
	Emit(ctx context.Context, ev Event)
}

// 5. 可插拔工具接口：业务专属工具由宿主注入，内核基于 Spec().Capabilities 通用调度
type ToolHandler interface {
	Spec() ToolSpec
	Execute(ctx context.Context, call ToolCall, args map[string]any) (ToolResult, error)
}
```

## 4. 四大关键边界设计

### 4.1 模型调用三层切分与云 SDK 依赖隔离

1. **内核编排层（`pkg/harness/model`）**：承接原 `modelgateway.Gateway` 的全部治理能力——流式协议校验（`FinishReason`/ToolCalls 一致性、ID 去重、UTF-8 校验）、可控重试（未吐出文本时的 429/502/503/504 与畸形 JSON 工具参数重试）、错误语义分类（`ErrOverflow` / `ErrVisionUnsupported` / `ErrProtocol`）、预算预留/结算、首字延迟打点，以及单 Run 内 64MB 图片 LRU 缓存。每次尝试均向 `Observer` 发出 `ModelAttemptStarted` / `ModelTextDelta` / `ModelAttemptFailed` 或 `ModelAttemptCompleted`。
2. **内核可选 Provider 叶子层（`pkg/harness/provider/*`）**：
   - **`provider/openai`**：基于纯 Go 标准库 `net/http` 实现零外部依赖的 OpenAI Chat Completions SSE 客户端，**请求默认强制携带 `stream_options: {"include_usage": true}`**，完整提取 `input`/`output`/`cache_read`/`reasoning` Token 与 `reasoning_content`（确保动态 Token 校准与评测统计不退化），统一识别溢出与不支持视觉的 HTTP 错误体，直接兼容 OpenAI、DeepSeek、vLLM 及方舟 OpenAI 兼容端点。
   - **`provider/ark`**：独立子包承接原 `internal/adapter/eino` 的 `eino-ext/ark` 实现，将 `volcengine-go-sdk` / `bytedance/sonic` 等重型依赖严格隔离在该叶子包内，不污染 `pkg/harness` 核心。
3. **宿主鉴权层（`internal/hosts/*/credentials.go`）**：MASS 宿主提供调用 `identity.Service.ResolveRunSecret`（含共享 Agent `SharedRunCredentials`）并负责清零密钥切片的闭包；CLI 宿主提供内存缓存凭证闭包；单测直接注入 Fake `ModelClient`。

### 4.2 多模态图片、大文件流式读与大输出 Spill 闭环

- **大文件与读图分流**：`stdtools/read_file` 将 `Range` 下推至 `Environment.ReadFile` 流式按行/字节区间读取（避免将超大文件整块读入内存）；当 `Range == nil` 且 `Environment.ReadFile` 嗅探前 16 字节确认为图片时，返回原始字节由 `stdtools` 统一做尺寸校验、解码缩放（`PrepareImage`），再调用 `RunStore.PutBlob(ctx, BlobMeta{Kind: "image", Ext: ext, ...}, bytes)`。MASS 宿主的 `PutBlob` 照旧调 `ContentStore.PutAt` 写入 `<prefix>/<space_id>/sessions/<session_id>/images/<id><ext>` 并回填 `BlobRef.Path = "images/<id><ext>"`，前端回放与对象索引校验零改动。
- **投影与发送**：`pkg/harness/context` 仅基于 `ImagePart` 元数据（`Width`/`Height`/`Detail`）做视觉 Token 估算与滑动窗口裁剪；`pkg/harness/model` 经 64MB LRU 缓存调 `RunStore.GetBlob` 按需加载字节并 base64 编码。
- **跨节点大输出 Spill 与虚拟路径统一**：`run_command`、`glob`、`grep`、`web` 超出内联阈值以及 `pkg/harness/context` 紧急溢出归档（`overflow-<uuid>.txt`）统一调用 `Environment.SaveSpill` 返回相对路径 `tool-outputs/<file>`，投影器统一渲染为 `$MASS_SESSION_DIR/tool-outputs/<file>`。MASS 宿主的 `SaveSpill` 复用 `ToolOutputStore`（本地缓存 + 异步上传 TOS + 后台 `RetryUploads`），并在后续任意节点收到 `ReadFile`、`Grep` 或 `Exec` 时自动通过 `EnsureLocal` / `PrepareSessionDir` 从 TOS 按需回水；CLI 宿主统一映射至 `/tmp/mass-bench/tool-outputs/<file>`。

### 4.3 子 Agent 跨轮续聊（`resume_id`）与工具挂起恢复（`waiting_input`）

- **子 Agent 跨轮续聊**：`pkg/harness/subagent` 每次执行仍创建独立的内存 `memstore` 实例承载当前子运行上下文；当传入 `resume_id` 时，先调用宿主 `RunStore.LoadSubagentHistory(ctx, sessionID, resumeID)` 重建历史轮次的指令、工具白名单、步骤与摘要种子；子 Agent 单轮结束时调用 `RunStore.SaveSubagentTurn` 归档。由此：`memstore` 原生支撑 CLI 宿主与单测的多轮 `resume_id` 续聊，`hosts/mass/store.go` 则直接对接 `storearchive.Runtime` 实现跨 Run、跨节点的 `session.jsonl` 子 Agent 持久化续聊。
- **声明式挂起与恢复续跑**：
  1. `loop` 根据 `ToolCapabilities.SuspendsRun` 将挂起型工具（如 MASS 宿主注册的 `ask_user`）排在同一步所有常规工具落盘之后执行，并在同一步出现多个 `SuspendsRun` 调用时自动注入拒绝标记。
  2. `ToolHandler.Execute` 返回 `*WaitingInputError` 时，`tool.Dispatcher` 发出 `ToolWaitingInput` 事件并**跳过写入 `ToolOutcome`，原样透传该错误**；`loop` 捕获后返回 `Outcome{Status: "waiting_input", PendingInteraction: ..., StepsCompleted: step + 1}`。
  3. 用户提交回答或等待超时后，MASS 宿主先将该回答构造为对应 `CallID` 的 `ToolOutcome` 追加至会话历史（与上一步 `AssistantStep` 的未闭合 `ToolCalls` 精确配对），再以保存的 `StepsCompleted` 调用 `Engine.Run` 无缝续跑。

### 4.4 运行中取消与实时权限撤权（零破坏内核分层）

- **宿主触发**：MASS 宿主在启动 `engine.Run(runCtx, req)` 前，用取消命令和 `identity.Service.SubscribeAccess` 共同驱动同一个 `context.WithCancelCause`（撤权时原因设为权限错误，用户取消时设为 `ErrCancelled`）；CLI 宿主直接传入 `signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)`。
- **内核响应**：`pkg/harness` 在每步循环、模型流、工具分发、并行子 Agent 批次与命令执行中只检查标准 `ctx.Err()`，取消触发后立即中止模型 HTTP 流并通知 `Environment` 终止在途命令，原样透传 `context.Cause(ctx)`。
- **宿主归类**：`engine.Run` 返回后，由 MASS 宿主根据 `errors.Is` 将原因映射为 `cancelled`、`permission_revoked`、`run_timeout` 或 `interrupted`。

## 5. 模块迁移与瘦身对照表

| 现有模块 | 迁移目标 | 核心改造点 |
| --- | --- | --- |
| `internal/runtime/executor` | `pkg/harness/loop` | 去掉 `run.Snapshot` 与工具名硬编码，改按 `ToolCapabilities` 编排只读子 Agent 并发批处理与 `SuspendsRun` 排尾挂起 |
| `internal/runtime/control` | `pkg/harness/budget` | 去掉 `journal.Digest` 与 `diagnostic` 硬依赖，支持显式 `MaxTotalTokens` 及父子递归 Token 预留结算 |
| `internal/runtime/context/projector` & `planner` | `pkg/harness/context` | 删除全部 Legacy 分支；基于 5 种 `Record` 做投影、动态 Token 校准、`compact_context` 与通过 `Environment.SaveSpill` 落盘的紧急裁剪 |
| `internal/runtime/modelgateway` | `pkg/harness/model` | 保留重试、协议校验、64MB 图片缓存与预算结算，去掉 `Credentials` 接口与 `SpaceID`/`ActorID`，通过 `Observer` 输出完整 attempt 生命周期 |
| `internal/adapter/eino` | `pkg/harness/provider/ark` + `provider/openai` | `ark` 隔离为可选子包；新增纯标准库 `provider/openai`（强制 `include_usage`），统一通过 `CredentialFunc` 获取密钥 |
| `internal/runtime/tool/registry` & `dispatcher` & `builtin` | `pkg/harness/tool` + `pkg/harness/stdtools` | `Registry` 改为可插拔；`stdtools` 不做 `fs.ValidPath` 硬拦截（下放宿主 `Environment`）；`ask_user`/`update_plan`/`web` 移交 MASS 宿主注册 |
| `internal/runtime/subagent` | `pkg/harness/subagent` + `pkg/harness/memstore` | 删掉业务错误硬编码；改按 `ToolCapabilities` 过滤子 Agent 工具集；通过 `RunStore` 读写 `SubagentHistory` 实现跨轮 `resume_id` |
| `internal/runtime/scheduler` & `supervisor` | `internal/hosts/mass/orchestrator` | 归位为 MASS 平台控制面（多节点租约、排队、工作区快照恢复/提交、CleanupPlan） |

## 6. 两大平等宿主设计

### 6.1 MASS SaaS 宿主（`internal/hosts/mass`）

- **统一存储路径（消除历史双后端分裂）**：将历史遗留未传 `persisted`（直接写 SQL `journal_events` + `.traces`）的 5 套集成测试统一迁移至与生产 `bootstrap.Serve` 一致的 `storearchive.Runtime`（`session.jsonl` + MariaDB 索引表）装配路径，彻底消除双套运行时存储维护成本。
- **`store.go` & `observer.go` 实时/终态协同**：
  - 启动前：若存在 `MissingLocalFiles`、快照回滚（`workspace.restored` 丢失未保存改动）或前序非成功 Run，生成对应的 `SystemNotice` 注入历史视图。
  - 运行期：`Observer.Emit` 与 `RunStore.Append` 同步更新内存会话事件流、`trace.Recorder` 与 `agui.Live` 文本/子 Agent 状态，并异步触发 `SyncStepProgress` 刷新 MariaDB `run_progress` 表与 `diagnostic.Record`，确保 AG-UI SSE 实时追帧、重试中间态展示及跨节点远端观测零退化。
  - 挂起/终态：由 `orchestrator` 调用 `Finisher` 保存工作区快照，并通过 `storearchive.Runtime` 将主步骤、`context_summary` 与 `subagent_run` 批量提交至 `session.jsonl` 上传 TOS。
- **`env.go`**：封装 `resource.FileService`（`os.Root` 沙箱、禁 symlink、写配额、Skill 挂载）、`ToolOutputStore`（实现 `SaveSpill` 与按需回水）及 `command.Runner`（Linux `bwrap` / macOS Seatbelt / Android QEMU `mass-guest-agent`），**完整保留每次 `Exec` 动态签发并在退出后立即 `revoke()` 短期 `MASS_RUN_TOKEN` / `MASS_API_URL` / `MASS_SPACE_ID` 的平台访问能力**。
- **`credentials.go`**：封装 `identity.Service.ResolveRunSecret`（自动识别 `AgentSourceSpaceID` 切换 `SharedRunCredentials`）注入 `provider`。
- **`tools.go`**：向 `Engine` 注册 `ask_user`（`SuspendsRun: true, SubagentAllowed: false`）、`update_plan`（`SubagentAllowed: false`，维护 Run 内递增 `Revision` 并实时写入 `plan.updated` 事件）、`web`（`ReadOnly: true, SubagentAllowed: true`，复用 `WebService` 与 `SaveSpill`）。

### 6.2 Harbor / 无头 CLI 宿主（`internal/hosts/cli` + `cmd/mass-bench`）

- **`env.go`（独立跨平台容器直连执行器，不复用多租户 `FileService.checkWrite` 与 `command.LinuxSandboxNone`）**：
  - **文件系统**：相对路径基于工作目录（默认 `/app`），放行绝对路径、`..` 与合法 symlink；在 `ReadFile` / `Glob` / `Grep` 中原生解析 `$MASS_SESSION_DIR/tool-outputs/...` 与 `$MASS_SKILLS_DIR/...` 虚拟路径；**不做**全目录 `WalkDir` 配额扫描、大小写折叠冲突拒绝或 `Nlink > 1` 硬链接拒绝（适配 Linux 大小写敏感文件系统与 Docker overlayfs 镜像层）。
  - **命令执行**：基于 `os/exec` 独立实现（同时支持 Linux 容器评测与 macOS 本机无沙箱冒烟）——**完整继承容器既有环境变量（保留真实 `HOME`、`TMPDIR`、`PATH`、`VIRTUAL_ENV`、`CONDA_PREFIX` 等任务上下文）**，仅剥离评测密钥环境变量并注入 `MASS_SESSION_DIR=/tmp/mass-bench`；启用 `Setpgid: true` 与 `WaitDelay` 防管道挂死，**仅在命令超时或 Run 取消时 `SIGKILL` 清理进程组，命令正常退出时保留后台守护进程存活**（确保 Terminal-Bench 服务启动类题目正常通过验收）。
  - **大输出 Spill**：`SaveSpill` 原子写入 `/tmp/mass-bench/tool-outputs`。
- **`credentials.go`**：启动时将 `MASS_API_KEY` / `MASS_BASE_URL` 读入进程内存后立即调用 `os.Unsetenv` 从进程环境抹除，杜绝被测容器内的子进程或恶意脚本读取评测密钥；按 `--provider`（默认 `openai`，可选 `ark`）装配客户端。
- **`observer.go`**：汇总主 Agent 与所有嵌套子 Agent 的完整交互轨迹和 Token 统计，**在每步完成时及收到终止信号时通过 `write-temp + os.Rename` 增量原子刷盘 `/logs/agent/trajectory.json`（兼容 Harbor ATIF）**，确保容器硬超时或被外部强杀时轨迹与用量数据零丢失。
- **Terminal-Bench 4.1 适配参数**：默认 `--timeout 8h`、`--max-steps 300`、`--cmd-timeout 10m`、`--max-input-tokens 800000`；工具集启用 `stdtools` + `compact_context` + `run_subagent`（不注册 `ask_user`、`update_plan` 和 `web`）。
- **Harbor 集成**：交叉编译 `CGO_ENABLED=0` 的 `linux/amd64` 与 `linux/arm64` 静态二进制，由 Harbor Python `BaseInstalledAgent` 按容器架构分发并执行评测命令。

## 7. 分阶段实施路线与重点回归清单

1. **M1 — 契约与工程门禁**：新建 `pkg/harness/`（`types.go`、`errors.go`、`ports.go`、`engine.go`、`memstore`）+ `arch_test.go` 依赖门禁；同步将 `./pkg/...` 加入 `Makefile`（`GO_PACKAGES`）与 `scripts/check-boundaries.mjs`。
2. **M2 — 迁移纯净内核**：按 `budget` → `provider/openai` & `provider/ark` & `model` → `tool` & `stdtools` → `context` → `loop` → `subagent` 顺序迁入 `pkg/harness`，删掉全部 Legacy 分支，补齐含跨轮 `resume_id`、`SuspendsRun` 挂起续跑、动态校准与紧急 Spill 裁剪在内的纯内存单测。
3. **M3 — 落地无头 CLI 宿主**：实现 `internal/hosts/cli` 与 `cmd/mass-bench`，零 DB/TOS 完成 macOS/Linux 本机真实模型冒烟（验证 `include_usage` 提取、密钥环境变量抹除、后台进程存活与增量原子刷盘 `trajectory.json`）+ Harbor Terminal-Bench 4.1 单题 Docker 验证。
4. **M4 — 切换 MASS 宿主并全量回归**：实现 `internal/hosts/mass` 与 `orchestrator`，统一集成测试存储装配并替换 `internal/bootstrap/runtime.go`，同步更新 `scripts/acceptance-evidence.json` 证据锚点，跑通全套集成测试、`make verify` 及 `cmd/mass-android` 编译检查，重点回归 7 项主干功能：
   - 上下文投影（含 `SystemNotice` 回滚/失败提示）、主动 `compact_context`、紧急溢出裁剪与 Token 动态校准
   - AG-UI SSE 流式推送、重试中间态、跨节点 `run_progress` 快照与 Trace 调试台统计（含子 Agent 用量汇总）
   - `run_subagent` 并发只读、嵌套深度、工具能力过滤与跨 Run / 跨节点 `resume_id` 续聊
   - 大输出 `SaveSpill` TOS 异步上传、缓存过期及跨节点 `$MASS_SESSION_DIR/tool-outputs/` 按需回水
   - 多模态图片流式分流、TOS 持久化（`images/<id><ext>` 路径对齐）、视觉 Token 估算与滑动窗口裁剪
   - `ask_user` 排尾挂起（`waiting_input`）与回答注入恢复续跑
   - 运行中取消、超时、短期 `MASS_RUN_TOKEN` 吊销与成员实时撤权（`context.Cause` 穿透与子进程组终止）
5. **M5 — 清场收口**：删除旧 `internal/runtime/*` 与 `internal/adapter/eino`，确认 `arch_test.go`、`scripts/check-boundaries.mjs`、`scripts/check-acceptance.mjs --full` 与全套 `make verify` 绿灯。
