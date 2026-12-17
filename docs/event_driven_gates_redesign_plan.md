# Event-driven Gates 编码实现规格（`pkg/harness`）

## 1. 目标与硬性约束

本规格用于指导 `pkg/harness/gates`、`pkg/harness/loop` 与 `pkg/harness/subagent` 的代码重构，实现以下 4 项能力：

1. **确定性命令分类与事实追踪**：`FactTracker` 统一采用 1-based 步号消除第 0 步与哨兵值 `0` 的冲突，仅基于确定性规则区分标准测试运行器、只读命令与源码写入，记录主 Agent 已读文件清单（`ReadFiles`）及内核工具级变更记录（`ChangeLog`）。
2. **精简运行中门禁**：`RedBeforeGreenGate` 仅保留确定性的 `blind_edit` 与 `EventBeforeStop` 改后验证拦截；`FreshContextAuditGate` 仅在确定性卡死信号（同错连败、高产出无源码修改）时触发，并透传 `ReadFiles`。
3. **新增内置 `DiffReviewGate`**：在 `EventBeforeStop` 节点（当存在源码修改且达到轻量步数门槛 `MinSteps >= 4` 时）复用现有 `ActionSpawnSubAgent` + `SubAgentVerdict` 闭环，基于内核工具级 `ChangeLog`（`edit_file` 补丁块、`write_file` 预览、`run_command` 源码写入命令）执行独立只读代码评审，**不依赖工作区 git**。
4. **子 Agent 末步强制收口**：在 `loop.Executor` 增加 `ForceFinalOnLastStep`，在 `subagent.Runner` 中开启，确保所有子 Agent 在步数耗尽时输出最终结论，不再返回空的 `subagent_max_steps` 错误。

### 约束清单

- **`mass` 与 `mass-bench` 严格同源**：所有默认配置与门禁注册统一写在 `pkg/harness/gates/config.go` 的 `DefaultConfig()` 与 `BuildBuiltinGates()` 中；禁止在 `cmd/mass-bench/main.go` 或 `internal/hosts/mass/runner.go` 中添加差异化门禁配置。
- **提示词保持通用**：所有 Gate 与 Sub-agent 提示词仅描述通用软件工程原则，禁止包含特定仓库、框架或题型名称。
- **保持无环依赖**：`pkg/harness/gates` 仅依赖 `pkg/harness/core`；`pkg/harness/loop` 不引入 `pkg/harness/subagent`。

## 2. 改动文件清单

| 文件路径 | 改动类型 | 核心改动摘要 |
| :--- | :--- | :--- |
| `pkg/harness/gates/types.go` | 修改 | 新增 `ChangeRecord`；`RunSnapshot` 新增 `ReadFiles []string`、`ChangeLog []ChangeRecord`、`LastVerifyStep`/`LastVerifyExitCode`、`StopBlocksByGate map[string]int` 与 `HasSourceEdits()`；清理不再使用的启发式字段 |
| `pkg/harness/gates/fact_tracker.go` | 修改 | 统一使用 1-based 步号；收紧 `classifyCommand` 为“标准测试运行器 → 只读命令 → 源码写入 → 其他执行”；记录 `ReadFiles`（上限 30）、`ChangeLog`（总计上限 16 KiB）、`LastVerifyStep`/`LastVerifyExitCode` 与按门禁隔离的 `StopBlocksByGate` |
| `pkg/harness/gates/engine.go` | 修改 | `EngineOption` 新增全局总闸 `MaxTotalStopBlocks`（默认 `4`）；`ApplyStopBreaker` 将按门禁拦截次数与全局总闸解耦，避免前序启发式门禁挤占后续评审额度 |
| `pkg/harness/gates/builtin_budget.go` | 修改 | `BudgetWindDownGate` 对齐 1-based `snap.Step`（判断与展示直接使用 `snap.Step`） |
| `pkg/harness/gates/builtin_repro.go` | 修改 | 移除 `false_positive_repro` 逻辑；保留 `blind_edit`（单次）与 `EventBeforeStop` 改后验证拦截（基于 1-based `LastSourceEditStep` / `LastVerifyStep`） |
| `pkg/harness/gates/builtin_audit.go` | 修改 | 仅保留 `repeated_same_error` 与 `high_output_without_progress`（统一使用 `!snap.HasSourceEdits()`）；冷却设为 `10`；`buildAuditPrompt` 注入 `ReadFiles` |
| `pkg/harness/gates/builtin_diff_review.go` | 新增 | 实现 `DiffReviewGate`（`EventBeforeStop`，`Priority=55`，`FailOnStopLimit=false`，轻量门槛 `MinSteps=4`，入口校验总闸前置止损），基于内核 `ChangeLog` 触发独立只读评审 |
| `pkg/harness/gates/config.go` | 修改 | 清理 `MinStepForContextRot` 与 `DeriveContextRotAuditTokens`；新增 `MaxTotalStopBlocks`；调整 `FreshContextAudit` 默认步数/产出上限；新增 `DiffReview` 配置并在 `BuildBuiltinGates(..., engineering=true)` 中注册 |
| `pkg/harness/engine.go` | 修改 | 向 `gates.NewEngine` 透传 `MaxTotalStopBlocks` |
| `pkg/harness/loop/loop.go` | 修改 | `Executor` 新增 `ForceFinalOnLastStep bool`，在 `step == maxSteps-1` 时清空当步 `prepared.Tools` 并追加临时收口提示；`RecordStopBlock` 透传 `GateName` |
| `pkg/harness/subagent/runner.go` | 修改 | 构造 `childLoop` 时设置 `ForceFinalOnLastStep: true` |

## 3. 分文件实现规格

### 3.1 `pkg/harness/gates/types.go`

- **新增 `ChangeRecord` 结构体**（纯内核工具级源码变更记录，不依赖 git）：
  ```go
  type ChangeRecord struct {
  	Step    int    // 1-based 步号
  	Tool    string // "edit_file" | "write_file" | "run_command"
  	Path    string // 规范化后的目标路径（run_command 为空）
  	Summary string // 格式化后的补丁块（- old / + new）、写入预览或命令原文
  }
  ```
- 在 `RunSnapshot` 中（所有事实步号字段 `LastSourceEditStep`、`LastTestStep`、`LastVerifyStep` 统一为 **1-based**，`0` 严格表示从未发生）：
  - **新增字段**：
    - `ReadFiles []string`：主 Agent 通过 `read_file` 读取过的文件路径列表（规范化去重，保留最近 30 条）。
    - `ChangeLog []ChangeRecord`：主 Agent 对目标源码的确定性变更记录（不含测试/临时文件，保留最新变更，总计不超过 `16 KiB`）。
    - `LastVerifyStep int`：最近一次执行测试或非只读验证命令的 1-based 步骤号（`0` 表示从未执行）。
    - `LastVerifyExitCode *int`：最近一次验证命令的退出码（未正常退出时为 `nil`）。
    - `StopBlocksByGate map[string]int`：按门禁名独立记录 `EventBeforeStop` 拦截次数。
  - **新增方法**：
    ```go
    func (s *RunSnapshot) HasSourceEdits() bool {
    	return s != nil && (len(s.EditedSourceFiles) > 0 || s.LastSourceEditStep > 0)
    }
    ```
  - **清理字段**：移除仅用于 `false_positive_repro` 的 `HasFailingRepro`、`StepHadTestPass`、`StepHadTestFail`（同步清理 `fact_tracker.go`、`gates_test.go`、`gates_integration_test.go` 中的引用）。

### 3.2 `pkg/harness/gates/fact_tracker.go`

1. **统一 1-based 步号（消除第 0 步与哨兵值 `0` 冲突）**：
   - `OnModelReply(step int, ...)` 与 `OnStepToolsCompleted(step int, ...)` 内部统一将 `loop.Executor` 传入的 0-based `step` 转换为 `stepNum := step + 1`，用于更新 `snap.Step`、`LastSourceEditStep`、`LastTestStep`、`LastVerifyStep` 与 `ChangeRecord.Step`。
   - 保持 `EventBeforeModelCall` 中 `loop.go` 传入已完成步数 `snap.Step = step`（0-based），确保 `BudgetHardStopGate` 的 `snap.Step >= snap.MaxSteps` 判断语义不变；`BudgetWindDownGate` 同步改为按 1-based `snap.Step` 判断（`float64(snap.Step) >= float64(snap.MaxSteps)*g.softRatio`）。

2. **记录 `ReadFiles`**：
   - `FactTracker` 新增 `readSet map[string]bool`（在 `NewFactTracker` 中初始化）。
   - 在 `OnStepToolsCompleted` 处理 `core.ReadFileTool` 时，若 `fact.Status == "completed" && fact.TargetPath != ""`，调用 `f.addReadFileLocked(fact.TargetPath)`（路径用 `filepath.ToSlash(strings.TrimSpace(path))` 规范化，去重，超过 `maxReadFiles = 30` 时淘汰最早一条并同步从 `readSet` 删除）。
   - 在 `Snapshot()` 中深拷贝 `ReadFiles`、`ChangeLog`、`StopBlocksByGate` 与 `LastVerifyExitCode`。

3. **记录内核工具级 `ChangeLog`（单条上限 `2 KiB`、总计上限 `16 KiB` / `40` 条）**：
   - 仅记录**成功完成且面向目标源码**（排除 `isTestOrTempPath`）的变更；超出总预算时淘汰最早记录并保留最新变更：
     - **`edit_file`**：提取 `fact.Args["edits"]` 中的每组 `{old_text, new_text}`，格式化为紧凑的 `--- old\n...\n+++ new\n...` 补丁块追加 `ChangeRecord`。
     - **`write_file`**：提取 `fact.Args["content"]`，记录字节数、行数及 `core.FormatHeadTailPreview` 首尾预览追加 `ChangeRecord`。
     - **`run_command`（`cmdKindSourceWrite`）**：记录命令原文（上限 `1 KiB`）追加 `ChangeRecord{Step: stepNum, Tool: core.CommandTool, Summary: cmd}`。

4. **重构 `classifyCommand`**：
   - 定义 `commandKind`：`cmdKindReadOnly`、`cmdKindTest`、`cmdKindSourceWrite`、`cmdKindOtherExec`。
   - 判定顺序严格如下：
     ```go
     func classifyCommand(cmd string) commandKind {
     	trimmed := strings.TrimSpace(cmd)
     	if trimmed == "" {
     		return cmdKindReadOnly
     	}
     	if isStandardTestRunner(trimmed) {
     		return cmdKindTest
     	}
     	if ValidateReadOnlyCommand(trimmed) == nil {
     		return cmdKindReadOnly
     	}
     	if isWorkspaceSourceWriteCommand(trimmed) {
     		return cmdKindSourceWrite
     	}
     	return cmdKindOtherExec
     }
     ```
   - `isStandardTestRunner(cmd string) bool` 仅匹配明确的标准测试框架，**不匹配任意 `python`/`python3`/`node`/`ruby`/`perl`/`bash`/`sh`/`./`/`/tmp/` 命令**：
     - 直接测试命令：`pytest`、`py.test`、`vitest`、`jest`、`mocha`、`rspec`、`phpunit`、`ctest`、`tox`、`nox`、`bats`、`nose2`。
     - 子命令测试运行器：
       - `go test` / `go vet`
       - `cargo test` / `cargo check` / `cargo clippy`
       - `npm`/`pnpm`/`yarn`/`bun` 接 `test` 或 `run <含 test 的脚本名>`
       - `make test` / `make check`
       - `mvn`/`gradle`/`./gradlew` 含 `test`/`check`/`verify`
       - `python`/`python3` 接 `-m pytest`、`-m unittest`、`-m nose2`
   - 在 `OnStepToolsCompleted` 的 `core.CommandTool` 分支：
     - `cmdKindReadOnly`：`sawReadOnly = true`（不刷新 `LastVerifyStep` / `LastTestStep`）。
     - `cmdKindTest`：`sawNonReadOnly = true`，同时更新 `LastTestStep = stepNum`、`LastTestExitCode` 与 `LastVerifyStep = stepNum`、`LastVerifyExitCode`。
     - `cmdKindOtherExec`：`sawNonReadOnly = true`，更新 `LastVerifyStep = stepNum` 与 `LastVerifyExitCode`（不更新 `LastTestStep`）。
     - `cmdKindSourceWrite`：`sawNonReadOnly = true`；若 `fact.Status == "completed"`，更新 `LastSourceEditStep = stepNum`、`StepHadSourceEdit = true` 并写入 `ChangeLog`。

5. **按门禁隔离记录 `BeforeStop` 拦截次数**：
   - `RecordStopBlock(gateName, verifierHash, evidence string)` 同时递增 `snap.StopBlockCount++`（全 Run 全局总次数）与 `snap.StopBlocksByGate[gateName]++`（单门禁独立次数）。

### 3.3 `pkg/harness/gates/engine.go`

- `EngineOption` 新增 `MaxTotalStopBlocks int`（默认 `DefaultMaxTotalStopBlocks = 4`）。
- `ApplyStopBreaker` 解耦“单门禁拦截额度”与“全局防死循环总闸”：
  - 取本门禁拦截次数 `gateBlocks`（若 `snap.StopBlocksByGate != nil` 取 `snap.StopBlocksByGate[action.GateName]`，否则兼容旧单测回退 `snap.StopBlockCount`）。
  - **强 Verifier（`FailOnStopLimit == true`）**：`gateBlocks >= maxStopBlocks || repeatedFailure` → 升级为 `ActionTerminate("verification_failed")`；
  - **启发式门禁（`FailOnStopLimit == false`，含 `RedBeforeGreenGate` 与 `DiffReviewGate`）**：`gateBlocks >= maxStopBlocks || snap.StopBlockCount >= maxTotalStopBlocks || repeatedFailure` → 记审计事件并放行停止，确保前序 `RedBeforeGreenGate` 拦截不会挤占 `DiffReviewGate` 自身额度。

### 3.4 `pkg/harness/gates/builtin_repro.go`

- **删除** `EventAfterStep` 中的 `false_positive_repro` 分支。
- **保留 `EventAfterStep` 的 `blind_edit` 单次软提醒**：
  - 触发条件：`snap.StepHadSourceEdit && snap.LastVerifyStep == 0` 且 `!g.blindEditWarned`（因 `LastVerifyStep` 为 1-based，第 0 步跑过测试时 `LastVerifyStep == 1`，不会误报）。
  - 触发后置 `g.blindEditWarned = true`，提醒主 Agent 运行可执行验证命令确认改动并防范回归。
- **保留 `EventBeforeStop` 的改后验证拦截（`Priority = 60`，`FailOnStopLimit = false`）**：
  - 当 `snap.LastSourceEditStep > 0` 时（第 0 步改源码时 `LastSourceEditStep == 1 > 0`，不会漏检）：
    - `unverified := snap.LastVerifyStep <= snap.LastSourceEditStep`
    - `failedOrIncomplete := snap.LastVerifyExitCode == nil || *snap.LastVerifyExitCode != 0`
    - 若 `unverified || failedOrIncomplete`，返回 `ActionBlockStop`，要求在最新一次源码修改后执行验证命令并确认退出码为 0。

### 3.5 `pkg/harness/gates/builtin_audit.go`

- **移除** `minStepForContextRot` 字段及 `high_context_without_progress` 分支。
- **`CooldownSteps()`** 返回 `10`。
- **触发条件**（`g.triggers < g.maxTriggers` 时评估）：
  ```go
  reason := ""
  switch {
  case snap.StepHadError && hasRepeatedTailHash(snap.RecentErrorHashes, g.sameErrorThreshold):
  	reason = "repeated_same_error"
  case !snap.HasSourceEdits() && snap.MainOutputTokens >= g.outputTokenThreshold:
  	reason = "high_output_without_progress"
  }
  ```
- **`buildAuditPrompt` 增强**：
  - 当 `len(snap.ReadFiles) > 0` 时，新增 `## Files Inspected by Main Agent` 列表段落，帮助只读子 Agent 快速聚焦已查文件并核查被遗漏的边界条件与假设。
  - 在 `SystemPrompt` 中明确要求子 Agent 在步数预算内收敛输出不超过 300 词的诊断简报（含精确文件路径、行号与最高价值的下一步验证实验）。

### 3.6 `pkg/harness/gates/builtin_diff_review.go`（新增）

实现 `DiffReviewGate`，复用 `loop.Executor.handleBeforeStop` 中已有的 `ActionSpawnSubAgent` → `ParseSubAgentVerdict` → `ApplyStopBreaker` 流程，**完全基于内核工具级 `ChangeLog`，不调用任何 `git` 命令**：

- **元信息**：
  - `Name()`: `"diff_review"`
  - `SubscribedEvents()`: `[]EventType{EventBeforeStop}`
  - `Priority()`: `55`（低于 `RedBeforeGreenGate(60)`、`VerifierSubAgentGate(85)`、`DeclarativeVerifierGate(90)`，保证主 Agent 先通过本地改后验证，再进入独立变更评审）
  - `CooldownSteps()`: `0`
- **入口门控（均在递增 `g.reviews++` 之前校验，确保零白跑）**：
  1. `snap == nil || !snap.HasSourceEdits()` → `ActionNoop`（覆盖 `write_file`/`edit_file` 与命令行 `cmdKindSourceWrite`，未改源码的只读/问答任务零开销）。
  2. `g.minSteps > 0 && snap.Step < g.minSteps` → `ActionNoop`（轻量步数门槛，默认 `MinSteps = 4`，避免 1~3 步简单小改动引入额外评审延迟与成本）。
  3. `g.maxTotalStopBlocks > 0 && snap.StopBlockCount >= g.maxTotalStopBlocks` → `ActionNoop`（全局总闸前置止损，避免启动一个 `FAIL` 注定被熔断器丢弃的评审子 Agent）。
  4. `g.reviews >= g.maxReviews`（默认 `MaxReviews = 1`）→ `ActionNoop`。
  5. 全部通过后递增 `g.reviews++`。
- **变更上下文装配（`formatChangeLog(snap.ChangeLog, maxEmbeddedDiffBytes)`）**：
  - 直接从 `snap.ChangeLog` 格式化出变更摘要（`maxEmbeddedDiffBytes = 16 * 1024`，超限时优先保留最新变更并附 `... [earlier changes omitted]` 标记），同时附带 `snap.EditedSourceFiles` 与 `snap.ReadFiles`。
  - `edit_file` 提供精确 `old_text -> new_text` 补丁块；`write_file` 提供新建/覆写文件路径、规模与首尾预览；`run_command` 源码写入提供命令原文。
- **返回的 `GateAction`**：
  - `Type: ActionSpawnSubAgent`
  - `FailOnStopLimit: false`（由 `Engine.ApplyStopBreaker` 按本门禁及全局总闸控制拦截次数，避免评审偶发误判导致任务直接失败）
  - `SubAgentSpec`：
    - `Mode: SubAgentVerdict`
    - `Role: "independent_diff_reviewer"`
    - `MaxSteps: g.subAgentMaxSteps`（默认 `14`）
    - `MaxOutputTokens: g.subAgentMaxOutput`（默认 `20_000`）
    - `EnableReadOnlyExec: g.enableReadOnlyExec`（默认 `false`）
    - `SystemPrompt`：要求以全新上下文的独立只读代码评审者身份审查变更记录，重点核查：（1）改动是否直接切中原始需求的根因而非修偏或过度重构；（2）改动区域及周边调用链是否存在未处理的边界条件（空值、`-1`/越界、状态错位、截断等）；（3）验证方式是否真实覆盖核心路径；对新建、覆写或截断的文件及命令行改动的区域主动调用 `read_file` / `grep` 核查完整实现。最后严格仅输出单条 JSON：`{"verdict": "PASS" | "FAIL", "evidence": "<concise factual justification with file paths and line numbers>"}`。

### 3.7 `pkg/harness/gates/config.go`

- 删除常量 `contextRotAuditRatio`、`contextRotAuditCap` 与函数 `DeriveContextRotAuditTokens`。
- 更新 `Config` 与 `DefaultConfig()`：
  ```go
  MaxTotalStopBlocks int // default 4（全 Run EventBeforeStop 全局防死循环总闸）

  FreshContextAudit struct {
  	OutputTokenThreshold int64 // default 40_000
  	SameErrorThreshold   int   // default 3
  	MaxTriggers          int   // default 2
  	SubAgentMaxSteps     int   // default 14
  	SubAgentMaxOutput    int64 // default 20_000
  	EnableReadOnlyExec   bool  // default false
  }

  DiffReview struct {
  	MinSteps           int   // default 4（1-based 轻量步数门槛；0 表示不限步数）
  	MaxReviews         int   // default 1
  	SubAgentMaxSteps   int   // default 14
  	SubAgentMaxOutput  int64 // default 20_000
  	EnableReadOnlyExec bool  // default false
  }
  ```
- 在 `BuildBuiltinGates(cfg Config, engineering bool)` 的 `if engineering` 分支中注册 `NewDiffReviewGate(cfg)`：
  ```go
  if engineering {
  	out = append(out,
  		NewFreshContextAuditGate(cfg),
  		NewRedBeforeGreenGate(cfg.RedBeforeGreen.CooldownSteps),
  		NewDiffReviewGate(cfg),
  		NewExplorationStallGate(cfg.ExplorationStall.ReadOnlyStreak, cfg.ExplorationStall.CooldownSteps),
  	)
  }
  ```
- `pkg/harness/engine.go` 构造 `gates.NewEngine` 时透传 `MaxTotalStopBlocks: gateCfg.MaxTotalStopBlocks`。

### 3.8 `pkg/harness/loop/loop.go` 与 `pkg/harness/subagent/runner.go`

1. **`pkg/harness/loop/loop.go`**：
   - 在 `Executor` 结构体新增字段：`ForceFinalOnLastStep bool`。
   - 在 `Execute` 循环中，`Planner.Prepare(ctx)` 成功后、`Model.Call(ctx, prepared)` 之前加入：
     ```go
     if err == nil && e.ForceFinalOnLastStep && maxSteps >= 2 && step == maxSteps-1 {
     	prepared.Tools = nil
     	prepared.Messages = append(prepared.Messages, core.Message{
     		Role:    "user",
     		Content: "You have reached your final step budget. Do not call any more tools. Synthesize all evidence gathered so far into your required final response format now.",
     	})
     }
     ```
   - 该临时消息仅修改当次请求 `prepared`，**禁止**写入 `e.Store`，以保证 `resume_id` 历史干净。
   - `handleBeforeStop` 调用 `e.Facts.RecordStopBlock(act.GateName, vHash, act.Evidence)`，传入 `GateName` 支持按门禁独立计数。

2. **`pkg/harness/subagent/runner.go`**：
   - 在 `Runner.Run` 构造 `childLoop` 时新增 `ForceFinalOnLastStep: true`。

## 4. 测试补齐与验收命令

### 4.1 需更新/新增的单元测试

1. **`pkg/harness/gates/gates_test.go`**：
   - `TestClassifyCommand`：
     - `pytest tests/`、`python3 -m pytest`、`python3 -m unittest`、`go test ./...`、`cargo test` → `cmdKindTest`。
     - `find /app -name '*.py'`、`grep -rn foo /app`、`git diff` → `cmdKindReadOnly`。
     - `python3 -c "import os; print(1)"`、`bash -c "echo hi"`、`python3 /tmp/check.py` → `cmdKindOtherExec`（不判为 `cmdKindTest`）。
   - `TestFactTrackerStep0AndChangeLog`：
     - 验证第 0 步（`step=0`）改源码记录 `LastSourceEditStep=1`（不会被 `BeforeStop` 漏检），第 0 步跑测试记录 `LastVerifyStep=1`（不会触发第 1 步误报 `blind_edit`）。
     - 验证 `read_file` 与只读命令不会清零 `ReadOnlyStreak`；`ReadFiles` 正确去重且上限为 30。
     - 验证 `edit_file`、`write_file` 与 `cmdKindSourceWrite` 正确写入 `ChangeLog`（排除测试/临时文件，总长受 16 KiB 预算约束）。
   - `TestRedBeforeGreenGate`：
     - 验证未改源码前运行任何退出码 0 的命令均返回 `ActionNoop`（无 `false_positive_repro`）。
     - 验证首次未执行过验证即修改源码触发一次 `blind_edit`。
     - 验证改源码后未再执行验证命令、或最新验证退出码非 0 时，`EventBeforeStop` 返回 `ActionBlockStop`；运行退出码 0 的验证命令后放行。
   - `TestFreshContextAuditGate`：
     - 验证高 `LastPromptTokens` 不触发审计；`repeated_same_error` 与 `high_output_without_progress`（基于 `!snap.HasSourceEdits()`）正常触发，且 Prompt 包含 `ReadFiles`。
   - `TestDiffReviewGate`：
     - 验证无源码修改（`!HasSourceEdits()`）或步数低于 `MinSteps` 时返回 `ActionNoop`。
     - 验证达到总闸 `StopBlockCount >= MaxTotalStopBlocks` 时前置止损返回 `ActionNoop`（不递增 `reviews`）。
     - 验证同时覆盖 `edit_file`/`write_file` 与 `cmdKindSourceWrite`（均无需 git），Prompt 嵌入 `ChangeLog` 并返回 `ActionSpawnSubAgent`（`Mode: SubAgentVerdict`，`FailOnStopLimit: false`）。
     - 验证超过 `MaxReviews` 后返回 `ActionNoop`，且与 `RedBeforeGreenGate` 的 `StopBlocksByGate` 额度互不挤占。

2. **`pkg/harness/gates_integration_test.go` & `pkg/harness/subagent/`**：
   - 验证 `ForceFinalOnLastStep: true` 时，子 Agent 在前 `MaxSteps-1` 步连续调用工具、第 `MaxSteps` 步收到无工具的收口请求并正常返回 `Status == "succeeded"` 与非空 `FinalText`。
   - 验证 `EventBeforeStop` 触发 `DiffReviewGate`：首次评审返回 `{"verdict":"FAIL","evidence":"..."}` 时阻断停止并回注主 Agent；主 Agent 修正并重新验证后，再次停止顺利放行。

### 4.2 验收命令

```bash
sh scripts/go.sh test -race -v ./pkg/harness/gates/... ./pkg/harness/subagent/... ./pkg/harness/loop/... ./pkg/harness
```
