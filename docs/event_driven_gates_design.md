# mass Harness Core：通用 Event-driven Gates（事件驱动门禁）设计方案

## 1. 背景与目标

在长程自主任务（如 Terminal-Bench 4.1 复杂软件工程评测与 MASS 生产长程任务）中，Agent 容易出现四类典型失效模式：

1. **凭记忆/肉眼排除代码（“猜题”与确认偏误）**：对熟悉框架或常规路径过早下结论，跳过实证验证。
2. **只读探索空转**：连续执行大量 `read_file` / `grep` / 只读命令而不做假设证伪，持续消耗 Token。
3. **假阳性复现与盲改**：未改源码前跑出的复现脚本直接 `exit 0` 却误以为复现到位；或未复现失败就直接修改源码；乃至改完未验证（或验证失败）就提前退出。
4. **隧道视野与成本失控**：陷入单一错误思路反复重试同一报错，或单任务消耗海量输出 Token 仍无法收敛。

本方案在 **mass Harness Core（`pkg/harness`）** 中直接内建通用的 **Event-driven Gates（事件驱动门禁）** 作为一等运行时能力（不保留新旧双轨或 A/B 兼容包袱），将“运行时纠偏（Steering）”与“终态验收（Verification）”统一到同一套内核抽象下：

- 默认启用并完整承载**反“猜题”护栏、假设显性化、对抗性复现与改后验证（`RedBeforeGreenGate`）、独立审计 Sub-agent、预算熔断**五类内置能力；正常短对话/非工程任务天然触发 `ActionNoop`，零干扰。
- 原生兼容 **Task Verifier**（确定性声明式校验 + 隔离上下文裁判 Sub-agent）。
- **彻底统一 `pkg/harness/subagent` 执行引擎**：抽出 `Runner.Run(ctx, RunSpec)` 作为唯一子代理执行内核，`run_subagent` 工具与 Gate 审计/裁判子代理共享同一套隔离存储、父子预算、错误处理与轨迹落盘。
- 坚持**薄内核、严格无环依赖、KV Cache 零破坏、双宿主（`internal/hosts/mass` 与 `internal/hosts/cli`）统一配置与零 DB Schema 侵入**。

---

## 2. 核心设计原则与分层边界

1. **薄内核、插件化、严格单向无环依赖**
   - `pkg/harness/gates` 仅依赖 `pkg/harness/core`，**纯策略决策，不 import `loop` 或 `subagent`**。
   - `pkg/harness/loop` 在生命周期节点驱动 `FactTracker` 与 `GateEngine`，并通过抽象接口 `GateSubAgentSpawner` 执行子代理动作；由 `pkg/harness/engine.go` 将 `subagent.Runner.Run` 注入，彻底规避 `loop -> gates -> subagent -> loop` 编译环。
   - 同步直接演进内部接口（`tool.Dispatcher.DispatchAndRecord` 直接返回 `(core.ToolResult, error)`，`budget.Controller.SpawnChild` 直接接收 `ChildOptions`），不保留冗余旧重载。

```mermaid
flowchart LR
  Engine["pkg/harness (engine.go)"] --> Loop["pkg/harness/loop"]
  Engine --> Gates["pkg/harness/gates"]
  Engine --> Subagent["pkg/harness/subagent"]
  Engine --> Budget["pkg/harness/budget"]
  Engine --> Context["pkg/harness/context"]
  Engine --> Tool["pkg/harness/tool"]
  Loop --> Gates
  Loop --> Core["pkg/harness/core"]
  Gates --> Core
  Subagent --> Loop
  Subagent --> Budget
  Subagent --> Context
  Subagent --> Core
```

2. **KV Cache 零破坏（Strict Append-only）**
   - 严禁修改 `System Prompt` 或任何已发给模型的历史消息，确保长上下文前缀缓存（Prefix KV Cache）命中率与 `pkg/harness/context` 的 `Epoch` 增量校准不被破坏。
   - `EventBeforeModelCall` **仅允许硬熔断终止**，严禁注入消息；所有运行时纠偏提醒统一在**本步全部工具执行完毕后（`EventAfterStep`）**挂载到本步最后一条 `tool` 消息末尾（`ToolSuffix`）；终态拦截（`EventBeforeStop`）紧接在纯文本 `assistant` 后追加单条 `role: "user"` 提醒（严格维持 `assistant -> user`，杜绝 `user -> user` 相邻）。
3. **确定性优先，LLM 按需兜底**
   - `FactTracker` 100% 由确定性 Go 代码实时维护，由 `loop.Executor` 显式喂入强类型模型回复与工具执行事实，零 LLM 成本、零子代理事件污染。
   - 仅在明确陷入僵局或终态验收时，才触发隔离上下文 Sub-agent。
4. **真只读隔离与防递归**
   - 审计/裁判 Sub-agent 运行在 `memstore.NewWithParent` 独立存储中，彻底剥离主 Agent 对话历史与 `reasoning_content`。
   - 所有子循环（普通 `run_subagent` 与 Gate 子代理）**强制 `Gates: nil`**，杜绝递归触发。
   - 审计/裁判子代理默认仅启用只读文件工具（`read_file`/`glob`/`grep`）；开启只读命令执行时，必须经 `ValidateReadOnlyCommand` 包装为独立受限工具，**绝不暴露原版 `stdtools.run_command`（`ReadOnly: false`）**。
5. **观测与双宿主极简配置**
   - Core 仅通过 `core.Observer` 发射 `EventGateAction` 与 `EventSubagentFinished`。
   - [mass.yaml](file:///Volumes/FXS790_HD/go/src/github.com/imalimin/mass/mass.yaml) **仅保留 `runtime.gates.enabled` 一个参数（默认 `true`）**，其余门禁阈值（含整轮累计输出上限 `MaxRunOutputTokens = 200_000`）全部内聚在代码侧（`pkg/harness/gates/config.go`），不膨胀外部配置面。
   - **按工具能力自动分流**：仅当 Agent 启用了至少一个工程写/执行工具（`write_file`、`edit_file`、`run_command`）时，才激活工程向门禁（`ExplorationStallGate`、`RedBeforeGreenGate`、`FreshContextAuditGate`）；纯聊天/纯检索类 Agent 仅受预算门禁保护。
   - 整轮累计输出上限统一命名为 **`MaxRunOutputTokens`**，与单步 API 上限 `ModelConfig.MaxOutputTokens` 严格区分；`cmd/mass-bench` 可通过 `--max-run-output-tokens` 命令行参数按需覆盖。

---

## 3. 核心抽象与 Go 接口设计

在 `pkg/harness/gates` 下组织：**生命周期事件、只读探针、运行快照、动作原语、门禁接口、门禁引擎、事实追踪器、配置**。

### 3.1 生命周期事件（3 个无冲突切面）

在 `pkg/harness/loop/loop.go` 的 3 个确定性切面派发事件（将错误检测合并入 `EventAfterStep` 做单步联合仲裁，既避免多工具/并发竞态，又防止低优先级门禁吞掉高优先级报错审计）：

```go
package gates

import "context"

type EventType string

const (
	// EventBeforeModelCall 在 Planner.Prepare 之前触发。
	// 强约束：仅允许返回 ActionNoop 或 ActionTerminate（硬预算熔断），严禁注入消息。
	EventBeforeModelCall EventType = "before_model_call"

	// EventAfterStep 在本步全部工具调用（含并发批次）执行完毕后、下一步 Prepare 之前统一触发一次。
	// 合并常规纠偏（空转、假阳性复现、盲改、80% 预算软熔断）与连续相同报错检测，做单次最高优先级仲裁。
	// 提醒统一挂载至本步最后一条 tool 消息末尾（ToolSuffix），兼顾近因注意力与 KV Cache 零破坏。
	EventAfterStep EventType = "after_step"

	// EventBeforeStop 在模型返回纯文本 FinishReason=="stop"（无 tool_calls）时触发。
	// 负责改后验证检查、确定性 Verifier 与裁判 Sub-agent；拦截时紧接 assistant 追加独立 user 提醒。
	EventBeforeStop EventType = "before_stop"
)
```

### 3.2 只读沙箱探针（`EnvProbe`）与运行快照（`RunSnapshot`）

```go
type EnvProbe interface {
	ReadFile(ctx context.Context, path string) (string, error)
	// ExecReadOnly 先经 ValidateReadOnlyCommand 校验，拒绝写重定向/变更命令/危险子 shell。
	ExecReadOnly(ctx context.Context, cmd string) (stdout, stderr string, exitCode int, err error)
}

type ToolExecFact struct {
	CallID     string
	ToolName   string
	Args       map[string]any
	Status     string // "completed" | "failed"
	ErrorCode  string
	ExitCode   *int   // nil 表示命令超时/未正常退出或非命令工具
	Stderr     string // 若发生 spill，包含截断预览 + 错误摘要
	TargetPath string // read_file / write_file / edit_file 的目标路径
}

type RunSnapshot struct {
	Step                int
	MaxSteps            int
	MaxContextWindow    int64
	OriginalInstruction string

	// 资源与预算（MainOutputTokens 排除 Gate Sub-agent 自身开销，避免自触发二次审计）
	LastPromptTokens   int64
	TotalInputTokens   int64
	MainOutputTokens   int64
	TotalOutputTokens  int64 // 含全部子代理的全局总输出（用于硬预算熔断）
	MaxRunOutputTokens int64 // 整轮累计输出 Token 硬上限（0 表示不限制累计输出）

	// 本步工具执行摘要（供 EventAfterStep 使用）
	LastCallID        string // 本步最后一条 tool call ID，用于 ToolSuffix 精确挂载
	StepTools         []ToolExecFact
	StepHadError      bool
	StepHadSourceEdit bool
	StepHadTestPass   bool
	StepHadTestFail   bool
	LastStderrHash    string

	// 客观事实状态（由 FactTracker 纯确定性维护，区分目标源码与测试/临时复现文件）
	ReadOnlyStreak     int      // 连续纯只读步数（按 step 计）
	EditedSourceFiles  []string // 已修改的目标源码文件（去重有序，排除 /tmp/*、*repro*、*_test.* 等）
	EditedTestFiles    []string // 已修改的测试/临时复现文件（去重有序）
	HasFailingRepro    bool     // 修改任何目标源码前，是否跑出过非 0 退出码的复现/测试
	LastSourceEditStep int      // 最近一次修改目标源码的 step（0 表示未改过源码）
	LastTestStep       int      // 最近一次执行测试/验证命令的 step（0 表示未运行过测试）
	LastTestExitCode   *int     // 最近一次测试/验证命令的退出码（nil 表示未完成/未运行）
	RecentErrorHashes  []string // 最近 N 次失败的归一化错误哈希（定长滑动窗口）

	// BeforeStop 独立熔断状态
	StopBlockCount       int
	RecentVerifierHashes []string
	LastVerifierEvidence string
}
```

### 3.3 动作原语（`GateAction`）与 Sub-agent 协议

```go
type ActionType string

const (
	ActionNoop           ActionType = "noop"
	ActionInjectReminder ActionType = "inject_reminder" // EventAfterStep：挂载到本步最后一条 tool 消息末尾
	ActionBlockStop      ActionType = "block_stop"      // EventBeforeStop：拦截停止并追加 user 提醒
	ActionSpawnSubAgent  ActionType = "spawn_sub_agent" // 经由 GateSubAgentSpawner 调用 subagent.Runner.Run
	ActionTerminate      ActionType = "terminate"       // 硬熔断或诚实降级终止
)

type SubAgentMode string

const (
	SubAgentAdvisory SubAgentMode = "advisory" // 中途审计（Investigator）：单向回注诊断建议
	SubAgentVerdict  SubAgentMode = "verdict"  // 终态裁判（Verifier）：解析 PASS / FAIL / BLOCKED
)

type SubAgentRequest struct {
	Mode               SubAgentMode
	Role               string // 如 "independent_audit" / "task_verifier"
	SystemPrompt       string
	Prompt             string
	MaxSteps           int   // 默认 8
	MaxOutputTokens    int64 // 默认 15_000
	EnableReadOnlyExec bool  // 默认 false（仅 read_file/glob/grep）；true 时注入受限只读命令包装工具
}

type GateAction struct {
	Type            ActionType
	GateName        string
	Priority        int
	ReminderText    string
	SubAgentSpec    *SubAgentRequest
	FailOnStopLimit bool           // 仅对 ActionBlockStop 有效：true（Verifier 类）超限时升级为 ActionTerminate("verification_failed")；false（启发式如 RedBeforeGreenGate）超限时记录审计后放行，避免误杀非测试类任务
	TerminationCode string         // 如 "budget_exceeded" / "verification_failed"
	Evidence        string         // 诚实降级时附带给宿主的客观证据
	Metadata        map[string]any // 通过 core.Observer 透传给 Host 审计
}
```

### 3.4 门禁接口（`Gate`）与引擎仲裁（`GateEngine`）

```go
type Gate interface {
	Name() string
	SubscribedEvents() []EventType
	Priority() int
	CooldownSteps() int // EventAfterStep 门禁的单门禁冷却步数（BeforeStop / 硬熔断不走冷却）
	Evaluate(ctx context.Context, event EventType, snap *RunSnapshot, probe EnvProbe) (GateAction, error)
}
```

**`GateEngine` 四大仲裁规则**：

1. **`EventBeforeModelCall` 强约束**：仅允许采纳 `ActionTerminate`；任何注入类动作自动降级为 `ActionNoop` 并记录 diagnostic 告警。
2. **`EventAfterStep` 同步单动作联合仲裁**：每步全部工具结束后统一评估一次，按 `Priority` 降序遍历（跳过处于单门禁冷却期的 Gate）；处于全局冷却期时跳过普通纠偏；每步最多采纳 1 个最高优先级的非 `Noop` 动作。
3. **两级冷却**：针对 `EventAfterStep` 维护单门禁冷却（如 `ExplorationStallGate` 8 步）与全局静默期（`GlobalCooldownSteps`，默认 2 步）。
4. **`EventBeforeStop` 独立熔断与诚实降级**：
   - 不走普通冷却期，每次 `stop` 均按 `Priority` 降序依次验收，命中首个拦截即止。
   - 一旦 `StopBlockCount >= MaxStopBlocks`（默认 2）或 `RecentVerifierHashes` 连续两次相同失败哈希：
     - `FailOnStopLimit: true`（`DeclarativeVerifierGate` / `VerifierSubAgentGate`）→ 升级为 **`ActionTerminate("verification_failed")`** 触发诚实降级；
     - `FailOnStopLimit: false`（`RedBeforeGreenGate`）→ 记录审计事件后放行停止，兼顾改后验证纠偏与非测试类任务零误杀。

---

## 4. 统一 `pkg/harness/subagent` 执行引擎与输出预算

### 4.1 抽取唯一执行内核 `Runner.Run(ctx, RunSpec)`

将 [pkg/harness/subagent/runner.go](file:///Volumes/FXS790_HD/go/src/github.com/imalimin/mass/pkg/harness/subagent/runner.go#L200-L448) 中隔离 `memstore.NewWithParent`、`Registry.Clone`、子 `Planner`/`Gateway`/`Dispatcher`/`Executor` 装配、`ParentBudget.SpawnChild`、致命 vs 局部失败分类、`progressTracker`、`ParentStore.SaveSubagentTurn` 及 `EventSubagentFinished` 统一收敛到 `Runner.Run`：

```go
type RunSpec struct {
	SubagentID      string             // 空则自动生成 shortID
	ParentCallID    string             // run_subagent 传入 call.ID；Gate 场景传入合成 ID 如 "gate:<name>:step-<n>"
	Role            string             // 如 "independent_audit" / "task_verifier"
	Mode            string             // "read_only" | "workspace"
	Task            string             // 注入为子 memstore 的首条 UserTurn
	PlatformPrompt  string             // 非空则直接采用，替代通用 subagentPlatformInstructions
	SystemPrompt    string             // 子代理系统提示词
	AllowedTools    []string           // 显式工具白名单
	ExtraTools      []core.ToolHandler // 可选：如 Gate 注入的受限 read_only_command 包装工具
	MaxSteps        int                // >0 时覆盖父级 MaxSteps（Gate 默认 8）
	MaxOutputTokens int64              // >0 时对子代理施加累计输出 Token 硬上限（Gate 默认 15_000）
	AllowNested     bool               // Gate 强制 false
	EnableCompact   bool               // Gate 强制 false
	PriorRecords    []core.Record      // 仅 run_subagent resume_id 时传入；Gate 强制 nil

	AgentAlias  string
	AgentID     string
	VersionID   string
	ResumedFrom string
}

type RunResult struct {
	SubagentID   string
	Status       string // "succeeded" | "failed" | "cancelled"
	FinalText    string
	ErrorCode    string
	ErrorDetail  string
	SideEffect   string
	StepsUsed    int
	DurationMS   int64
	TouchedFiles []string
	Usage        core.Usage
	FatalErr     error // 仅父取消/超时/父全局预算耗尽等致命错误非 nil
}

func (r *Runner) Run(ctx context.Context, spec RunSpec) (RunResult, error)
```

两条调用路径零重复：
- **`run_subagent` Tool（`Runner.Execute`）**：只负责参数解析 + `namedSpec`/`resume_id`/`depth` 组装 `RunSpec` → 调 `r.Run` → 截断封装 `ToolResult`。
- **Gate Sub-agent（`loop` 经由 `GateSubAgentSpawner` 接口调用）**：
  - `pkg/harness/engine.go` 用同一 `*subagent.Runner` 实例实现 `GateSubAgentSpawner` 注入 `loop.Executor`。
  - 默认 `AllowedTools: []string{"read_file", "glob", "grep"}`；若 `req.EnableReadOnlyExec == true`，额外向 `ExtraTools` 挂载受限 `read_only_command` 包装工具（绝不暴露原版 `run_command`）。
  - 子 `loop.Executor` 强制 `Gates: nil`，杜绝递归触发。
  - 自动复用 `SaveSubagentTurn` 与 `EventSubagentFinished`：ATIF `FinalMetrics` 自动汇总成本，`session.jsonl`（[runtime_write.go](file:///Volumes/FXS790_HD/go/src/github.com/imalimin/mass/internal/adapter/archive/runtime_write.go#L658-L660)）自动落盘。

### 4.2 `budget.Controller` 升级累计输出 Token 预算

直接演进 [pkg/harness/budget/control.go](file:///Volumes/FXS790_HD/go/src/github.com/imalimin/mass/pkg/harness/budget/control.go)（不留冗余旧重载）：
- `budget.Config` 新增 `MaxRunOutputTokens int64`（`0` 表示不单独限制整轮累计输出；与单步 `MaxOutput` 严格区分）。
- `SpawnChild(namespace string, opts ChildOptions) *Controller` 直接接收 `ChildOptions{MaxSteps int, MaxRunOutputTokens int64}`。
- 在 `Reserve` / `Settle` 校验累计输出上限；子代理自身达到 `MaxRunOutputTokens` 仅返回局部 `ErrBudget`，不触发父级 `tokenBudgetExceeded`。

### 4.3 真只读命令守卫（`ValidateReadOnlyCommand`）

- `FreshContextAuditGate` 默认 `EnableReadOnlyExec: false`（仅 `read_file`/`glob`/`grep`，100% 零副作用）。
- 开启 `EnableReadOnlyExec` 或调用 `EnvProbe.ExecReadOnly` 时，经 `ValidateReadOnlyCommand(cmd)` 前置拦截写重定向（`>`, `>>`, `<>`）、命令替换（`` ` ``, `$(`）及变更命令（`tee`, `sed -i`, `rm`, `mv`, `cp`, `chmod`, `chown`, `touch`, `mkdir`, `patch`, `git apply/checkout/reset/clean/commit/add`, 包管理器安装等）。

### 4.4 模式分流

- **`SubAgentAdvisory`（`EventAfterStep`）**：仅喂客观事实快照（原始指令、已改文件清单、失败证据），剥离主 Agent 推理链；成功时包裹 `<system-reminder source="independent_audit">...</system-reminder>` 经 `ToolSuffix` 回注；子代理局部失败则记录审计后静默跳过，不拖垮主 Run。
- **`SubAgentVerdict`（`EventBeforeStop`）**：解析结构化 `{ "verdict": "PASS" | "FAIL" | "BLOCKED", "evidence": "..." }`；`PASS` 放行，`FAIL`/`BLOCKED` 交由 `EventBeforeStop` 熔断器仲裁。

---

## 5. 上下文注入机制与双宿主 `RunStore` 契约

### 5.1 `core.SystemNoticeRecord` 与 `Projector` 四条不变量

1. `core.SystemNoticeRecord` 新增 `AttachToCallID string`（`json:"attach_to_call_id,omitempty"`）。
2. `pkg/harness/context/projector.go` 四条硬不变量：
   - 预索引 `seq > meta.SummaryThrough && AttachToCallID != ""` 的 `RecordSystemNotice` 到 `toolSuffixByCall[callID]`。
   - `case core.RecordSystemNotice` **一律跳过 `AttachToCallID != ""`**（杜绝双重注入，且目标 `callID` 被 `SummaryThrough` 淘汰时自动丢弃，不降级为孤立 `user` 消息）。
   - 在 `renderToolOutcome` 完成截断与 spill 后，于 `rendered` 末尾拼接 `\n\n<system-reminder>\n...\n</system-reminder>`，并将这些 notice 的 `EventID` 纳入对应 `ContextBlock.EventIDs`。
   - `AttachToCallID == ""` 仅在 `EventBeforeStop`（紧跟纯文本 `assistant` 之后）使用，保证永不出现连续 `user -> user`。

### 5.2 双宿主 `RunStore` 对 `RecordSystemNotice` 的处理（零 DB Schema 改动）

| 宿主 | `RunStore` 实现 | `Append(RecordSystemNotice)` 行为 | 说明 |
| :--- | :--- | :--- | :--- |
| **CLI 评测宿主**（`cmd/mass-bench`） | `memstore.Store` | 直接追加至内存切片（带自增 `Sequence`） | 单 Run 内完整生效，同步经 `EventGateAction` 写入 ATIF `extra.gate_events` |
| **MASS 生产宿主**（`internal/hosts/mass`） | `mass.Store`（[store.go](file:///Volumes/FXS790_HD/go/src/github.com/imalimin/mass/internal/hosts/mass/store.go#L523)） | 新增 `case harness.RecordSystemNotice`：暂存至 Run 级内存切片 `runNotices`，同 Run 后续 `LoadHistory` 按序合并返回 | 保持 MariaDB Schema 17 与 `journal.Validate` 白名单**零变更**；提醒严格作用于当前 Run 内部，不污染跨 Run 会话历史，审计经 `EventGateAction` 写入诊断日志 |

> 注：在 MASS AG-UI 流式模式下，`EventBeforeStop` 拦截发生于纯文本流式输出之后，后续续跑将输出验证通过的新最终答复，符合流式架构预期。

---

## 6. `FactTracker`：强类型确定性事实追踪器

直接由 `loop.Executor` 强类型驱动（`tool.Dispatcher.DispatchAndRecord` 返回 `(core.ToolResult, error)`，`loop` 收集 `[]ToolExecFact` 后同步调用），天然隔离 `SubagentID != ""` 的事件：

- `FactTracker.OnModelReply(step int, reply core.ModelReply)`：更新 `LastPromptTokens`、`TotalInputTokens`、`MainOutputTokens`（仅主 Agent）、`TotalOutputTokens`（取自 `budget.Controller.Usage()`）。
- `FactTracker.OnStepToolsCompleted(step int, facts []ToolExecFact)`：
  1. **源码 vs 测试/临时文件区分**：路径匹配 `/tmp/*`、`$TMPDIR/*`、`*_test.*`、`test_*`、`*repro*`、`tests/*`、`*.md`、`.gitignore` 归入 `EditedTestFiles`，其余写入归入 `EditedSourceFiles`。写临时复现脚本重置 `ReadOnlyStreak`，但**不污染 `EditedSourceFiles`**，保证 `HasFailingRepro` 可正常置 `true`。
  2. **命令分类器（`run_command`）**：
     - 只读命令（`ls`/`cat`/`head`/`tail`/`rg`/`grep`/`find`/`git status|diff|log`/`ps`/`env` 等且无写重定向/`sed -i`/`tee`）→ 归类为只读工具。
     - 写入命令（重定向/`sed -i`/`patch`/`git apply`/`mv`/`cp` 等）→ 重置 `ReadOnlyStreak`（作用在工作区非临时路径时更新 `LastSourceEditStep`）。
     - 测试/复现命令（`pytest`/`go test`/`npm test`/`cargo test`/`ctest`/`unittest`/`python ...`/`bash ...` 等）→ 更新 `LastTestStep = step`、`LastTestExitCode = fact.ExitCode`；若 `len(EditedSourceFiles) == 0 && exitCode != 0` 置 `HasFailingRepro = true`、`StepHadTestFail = true`；若 `exitCode == 0` 置 `StepHadTestPass = true`。
  3. **步级只读计数**：仅当本步**全部**工具均为只读（`read_file`/`glob`/`grep`/只读 `run_command`）时 `ReadOnlyStreak++`（按 step 计，避免单步 16 次 `read_file` 误触阈值）；`compact_context` / `update_plan` / `ask_user` 视为中性工具（不累加 `ReadOnlyStreak`，也不重置编辑/测试状态）；含任意写入/测试命令则归零。
  4. **挂起隔离**：当 `ask_user` 等可挂起工具返回 `WaitingInputError`（Run 进入 `waiting_input`）时，直接暂停并返回，**不触发 `EventAfterStep` 或 `EventBeforeStop`**。
  5. **错误哈希归一化**：对 `Status == "failed"` 或非 0 退出码命令的 `Stderr`（空则回退 `ErrorCode + error_detail`）剥离时间戳、十六进制指针地址、临时目录后缀与易变行号后计算截断 SHA-256，压入 `RecentErrorHashes` 窗口。

---

## 7. 内置门禁、Verifier 与诚实降级契约

### 7.1 能力矩阵

| 门禁 / 模块 | 承载方式 | 监听事件 | Priority | 触发条件 | 执行动作 |
| :--- | :--- | :--- | :---: | :--- | :--- |
| **反“猜题”护栏** | `cmd/mass-bench` 默认 `--system-prompt` | 全局 | — | 固化 1–2 句实证原则（将工作区全部代码视为潜在故障点，禁止仅凭记忆/肉眼排除，必须以可执行测试验证不变量） | 不硬编码进 `core.FormatPlatformInstructions`，不干扰 MASS 生产非工程 Agent |
| **硬预算熔断**<br>(`BudgetHardStopGate`) | 内置 Gate | `BeforeModelCall` | `100` | `MaxRunOutputTokens > 0 && TotalOutputTokens >= MaxRunOutputTokens` 或步数达硬上限 | `ActionTerminate("budget_exceeded")`（不注入消息） |
| **软预算收敛**<br>(`BudgetWindDownGate`) | 内置 Gate | `AfterStep` | `95` | 达软水位（默认 80% `MaxSteps` 或 80% `MaxRunOutputTokens`），单 Run 最多提醒 1 次 | `ActionInjectReminder`（`ToolSuffix`）：停止发散探索，立即收敛验证并交付 |
| **独立审计 Sub-agent**<br>(`FreshContextAuditGate`) | 内置 Gate<br>（需启用工程工具） | `AfterStep` | `80` | 未达 `MaxTriggers`（默认 2）且满足其一：<br>1. `MainOutputTokens >= OutputTokenThreshold`（40K）且 `!HasFailingRepro` 且 `len(EditedSourceFiles) == 0`<br>2. `Step >= 10` 且 `LastPromptTokens >= deriveContextRotAuditTokens(MaxContextWindow)` 且 `!HasFailingRepro` 且 `len(EditedSourceFiles) == 0`<br>3. `StepHadError` 且 `RecentErrorHashes` 末尾连续 3 次相同哈希 | `ActionSpawnSubAgent`（`Mode: advisory`, `MaxSteps: 8`, `MaxOutputTokens: 15K`, 默认仅 `read_file`/`glob`/`grep`）：调用 `subagent.Runner.Run`，结论包裹 `<system-reminder source="independent_audit">` 经 `ToolSuffix` 回注 |
| **对抗性复现与改后验证**<br>(`RedBeforeGreenGate`) | 内置 Gate<br>（需启用工程工具） | `AfterStep`<br>`BeforeStop` | `60` | 1. **`AfterStep` 假阳性复现**：`len(EditedSourceFiles) == 0` 且 `StepHadTestPass` 且 `!HasFailingRepro`（受冷却约束）<br>2. **`AfterStep` 盲改提醒**：`StepHadSourceEdit` 且 `!HasFailingRepro` 且 `LastTestStep == 0`（单 Run 软提醒最多 1 次）<br>3. **`BeforeStop` 改后未验证/验证失败**：`LastSourceEditStep > 0` 且（`LastTestStep <= LastSourceEditStep` 或 `LastTestExitCode == nil` 或 `*LastTestExitCode != 0`） | 1. 注入对抗性边界输入提示（异步/缓冲、空值、`-1` 索引、截断、交错状态）<br>2. 软提醒补齐可执行测试验证<br>3. `ActionBlockStop`（`FailOnStopLimit: false`：最多拦截 `MaxStopBlocks` 次要求跑通验证，超限记录审计后放行，避免误杀非测试类任务） |
| **假设显性化**<br>(`ExplorationStallGate`) | 内置 Gate<br>（需启用工程工具） | `AfterStep` | `50` | `ReadOnlyStreak >= 12`（连续 12 个纯只读 step） | `ActionInjectReminder`（`ToolSuffix`）：要求列出隐含不变量、仅靠肉眼排除的组件、下一步最小证伪实验 |
| **声明式 Verifier**<br>(`DeclarativeVerifierGate`) | 扩展 Gate | `BeforeStop` | `90` | Host 注入的确定性规则（文件断言、只读校验命令退出码、禁改目录 diff 检查）未通过 | 通过 `EnvProbe` 执行；失败转 `ActionBlockStop`（`FailOnStopLimit: true`），超限转诚实降级 `ActionTerminate("verification_failed")` |
| **裁判 Sub-agent**<br>(`VerifierSubAgentGate`) | 扩展 Gate | `BeforeStop` | `85` | 确定性校验通过后，由独立上下文 Verifier 审查最终 diff 与交付物 | `ActionSpawnSubAgent`（`Mode: verdict`）：调用 `subagent.Runner.Run`；`PASS` 放行，`FAIL`/`BLOCKED` 转 `ActionBlockStop`（`FailOnStopLimit: true`），超限转 `ActionTerminate("verification_failed")` |

### 7.2 终态终止与诚实降级契约

- `pkg/harness/core/errors.go` 新增 `ErrVerificationFailed = errors.New("verification_failed")`。
- `ActionTerminate` 触发时，`loop.Executor` 发射 `EventGateAction`（含 `TerminationCode` 与 `Evidence`），返回 `core.Outcome{Status: "failed", Error: action.TerminationCode, FinalText: degradationSummary, StepsCompleted: step + 1, Usage: e.Control.Usage()}` 及对应哨兵错误（`core.ErrBudget` / `core.ErrVerificationFailed`）。
- [internal/hosts/mass/orchestrator/supervisor.go](file:///Volumes/FXS790_HD/go/src/github.com/imalimin/mass/internal/hosts/mass/orchestrator/supervisor.go) 的 `Code(err)` 新增 `harness.ErrVerificationFailed -> "verification_failed"`。
- `cmd/mass-bench` 在 `ActionTerminate` 终止时返回退出码 `1`，向 stderr 打印降级原因与 `Evidence`，并将 `termination_reason`、`termination_evidence`、`gate_events` 原子写入 ATIF `extra`。

---

## 8. 极简配置与阈值推导（代码内聚）

### 8.1 上下文压力阈值：代码内固定比例 + 硬封顶（取自 `ModelConfig.ContextWindow`）

```go
const (
	contextRotAuditRatio = 0.50
	contextRotAuditCap   = 80_000
)

func deriveContextRotAuditTokens(maxContextWindow int64) int64 {
	if maxContextWindow <= 0 {
		return contextRotAuditCap
	}
	return min(int64(float64(maxContextWindow)*contextRotAuditRatio), contextRotAuditCap)
}
```

### 8.2 代码侧 `gates.Config`（纯 Go 结构体，默认开启）

门禁所有行为与成本阈值全部内聚在 `pkg/harness/gates/config.go` 的 `DefaultConfig()` 中（不暴露到 `mass.yaml`）。整轮累计输出上限统一命名为 **`MaxRunOutputTokens`**，与模型单步回复上限 `ModelConfig.MaxOutputTokens` 完全解耦：

```go
type Config struct {
	Enabled             bool // 默认 true
	GlobalCooldownSteps int  // 默认 2

	Budget struct {
		MaxRunOutputTokens int64   // 整轮累计输出 Token 硬上限（含思维链），默认 200_000（0 表示不限累计输出，仅看 MaxSteps）
		SoftRatio          float64 // 默认 0.80
	}

	ExplorationStall struct {
		ReadOnlyStreak int // 默认 12（按步数计）
		CooldownSteps  int // 默认 8
	}

	RedBeforeGreen struct {
		CooldownSteps int // 默认 6
		MaxStopBlocks int // 默认 2
	}

	FreshContextAudit struct {
		MinStepForContextRot int   // 默认 10（避免开局刚读几批文件就误触高上下文审计）
		OutputTokenThreshold int64 // 默认 40_000
		SameErrorThreshold   int   // 默认 3
		MaxTriggers          int   // 默认 2
		SubAgentMaxSteps     int   // 默认 8
		SubAgentMaxOutput    int64 // 默认 15_000
		EnableReadOnlyExec   bool  // 默认 false
	}
}
```

### 8.3 双宿主配置面

- **`mass.yaml`（生产宿主）**：仅在 `runtime:` 下保留一个布尔参数，省略时默认 `true`：
  ```yaml
  runtime:
    gates:
      enabled: true
  ```
  - `internal/bootstrap/config.go` 解析 `Runtime.Gates.Enabled *bool`（`nil` 默认 `true`），经 `internal/bootstrap/runtime.go` 透传至 `mass.NewRunner`。
  - 其余参数（包括 `MaxRunOutputTokens: 200_000`）全部走代码侧 `gates.DefaultConfig()`。
  - 仅当 Agent 工具集包含 `write_file`/`edit_file`/`run_command` 至少其一时，装配工程向门禁；否则仅启用预算门禁。
- **`cmd/mass-bench`（评测宿主）**：
  - 默认开启 `gates.DefaultConfig()`（提供可选 `--gates=true|false` 开关）；
  - 提供可选 `--max-run-output-tokens` 命令行参数按需覆盖整轮累计输出上限（默认采用代码侧 `200_000`），不引入额外的 `--gates-config` 配置文件。

---

## 9. 审计可观测性

- `pkg/harness/core/types.go` 新增 `EventGateAction EventKind = "gate.action"` 与 `GateAuditRecord`（挂在 `core.Event.GateAudit`）。
- **`internal/hosts/cli/observer.go`**：将 `EventGateAction` 写入 ATIF 顶层 `extra.gate_events` 并原子刷盘；原有的 `EventSubagentFinished` 自动汇总 Gate 派生的审计/裁判子代理步数与 Token。
- **`internal/hosts/mass/observer.go`**：将 `EventGateAction` 写入 `diagnostic.Record`（`event="gate.action"`）。

---

## 10. 改动文件清单与分期落地计划

### 涉及改动文件

| 路径 | 改动内容 |
| :--- | :--- |
| `pkg/harness/gates/`（新增） | `types.go`、`engine.go`、`fact_tracker.go`、`readonly_guard.go`、`config.go`、`builtin_budget.go`、`builtin_stall.go`、`builtin_repro.go`、`builtin_audit.go`、`verifier.go` 及单元测试 |
| `pkg/harness/core/types.go`<br>`pkg/harness/core/errors.go` | `SystemNoticeRecord` 增加 `AttachToCallID`；新增 `EventGateAction`、`GateAuditRecord` 与 `ErrVerificationFailed` |
| `pkg/harness/budget/control.go` | 支持 `MaxRunOutputTokens` 累计输出上限，直接升级 `SpawnChild(namespace, ChildOptions)` |
| `pkg/harness/subagent/runner.go` | 抽出唯一执行内核 `Runner.Run(ctx, RunSpec) (RunResult, error)`，`Execute` 瘦身为薄壳，供 `run_subagent` 与 Gate Sub-agent 共用 |
| `pkg/harness/tool/dispatcher.go` | `DispatchAndRecord` 直接返回 `(core.ToolResult, error)`，供 `loop` 组装 `ToolExecFact` |
| `pkg/harness/context/projector.go` | 支持带 `AttachToCallID` 的 `RecordSystemNotice` 在 `renderToolOutcome` 截断后拼接 `ToolSuffix`（含 4 条不变量） |
| `pkg/harness/loop/loop.go` | 在 `BeforeModelCall` / `AfterStep` / `BeforeStop` 三个切面接入 `FactTracker`、`GateEngine` 与 `GateSubAgentSpawner`（子循环强制 `Gates: nil`） |
| `pkg/harness/engine.go`<br>`pkg/harness/types.go`<br>`pkg/harness/errors.go` | 重导出新类型与错误；`EngineConfig` 接入 `GateConfig`（默认 `DefaultConfig()`）与自定义 `[]gates.Gate`，装配 `FactTracker`、`GateEngine` 与 `SubAgentSpawner` |
| `internal/hosts/mass/store.go`<br>`internal/hosts/mass/observer.go`<br>`internal/hosts/mass/convert.go`<br>`internal/hosts/mass/runner.go` | `mass.Store` 支持 Run 级 `RecordSystemNotice`；`mass.Observer` 记录 `EventGateAction`；`mapHarnessError` 映射 `ErrVerificationFailed`；透传 `GateConfig` |
| `internal/hosts/mass/orchestrator/supervisor.go` | `Code(err)` 映射 `ErrVerificationFailed -> "verification_failed"` |
| `internal/bootstrap/config.go`<br>`internal/bootstrap/runtime.go`<br>`mass.yaml` | 仅新增 `runtime.gates.enabled`（默认 `true`）解析与透传 |
| `internal/hosts/cli/observer.go`<br>`cmd/mass-bench/main.go` | 消费 `EventGateAction` 写入 ATIF `extra.gate_events`；支持 `--gates`、`--max-run-output-tokens`（默认 `200_000`）、默认实证原则 `--system-prompt` 及降级退出码 |

### 分期落地顺序

1. **Phase 1（核心框架 + 确定性门禁 + 双宿主贯通）**：
   - 落地 `core` / `budget` / `tool` / `context` / `loop` / `engine` 改造、`pkg/harness/gates` 框架与 `FactTracker`、三大确定性门禁（`BudgetHardStopGate`/`BudgetWindDownGate`、`ExplorationStallGate`、`RedBeforeGreenGate`，按工程工具自动分流）、以及 `internal/hosts/mass`、`internal/bootstrap`、`mass.yaml`（`runtime.gates.enabled: true`）、`cmd/mass-bench` 贯通。
   - **验收**：`pkg/harness/arch_test.go`、`scripts/check-boundaries.mjs`、`scripts/check-acceptance.mjs --full` 与全量 `go test -race` 全部绿灯；验证 `EventAfterStep` 注入不破坏 `context_epoch` 与同 Epoch 增量校准。
2. **Phase 2（统一 `subagent.Runner.Run` + 隔离上下文审计）**：
   - 抽离 `subagent.Runner.Run`，落地 `FreshContextAuditGate`、`ValidateReadOnlyCommand` 以及 ATIF `extra.gate_events` / MASS diagnostic 审计埋点。
   - **验收**：验证审计子代理 100% 剥离主历史、8 步 / 15K 输出上限生效、绝不递归触发门禁、Token 准确计入 ATIF `FinalMetrics` 但不自触发主 Agent 二次审计。
3. **Phase 3（Task Verifier 内核接口）**：
   - 仅在内核侧落地 `EnvProbe` 接口与只读默认实现、`SubAgentVerdict` 裁决协议与 `DeclarativeVerifierGate` / `VerifierSubAgentGate` 可复用框架 + 诚实降级单测，留待后续接入具体任务规则。
