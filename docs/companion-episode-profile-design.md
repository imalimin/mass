# Companion Episode 成本与缓存优化方案（单一共享缓存池 + 双轨降本 + Agent 级配额配置）

## 1. 背景与线上实测结论

结合伴随会话 `p4xuelnjovhozujn`（`agent_id=ohgvfuvac6dzqe5t`）及同空间 `szqcoir3iaxi6ay4` 的真实日志与 Ark 返回数据，验证了三条决定架构取舍的核心事实：

1. **跨 Session、跨任务的后台 Episode 之间天然可以互蹭缓存**：
   - 云端 Prefix KV Cache 纯按请求开头的 Token 序列（`[Tools] + [blocks[0]] + [MEMORY.md]`）匹配，不绑定 MASS 的 `session_id`。
   - `background_episode` 因工具集和后台平台后缀与主会话不同，无法蹭主会话缓存（`55q6q3eihrrcptfr` 在主会话结束 74 秒后启动，首步 `cached = 0 / 13,422`）。
   - 但不同 Session、不同任务的后台 Episode 之间可直接命中缓存并接力续命：
     - 同任务不同 Session：`55q6q3eihrrcptfr`（22:20）→ `ncejvatemwpnjlcb`（22:25）首步命中 **`13,184 / 13,422`（98.2%）**。
     - 不同任务不同 Session：`szqcoir3iaxi6ay4` 的「闲时心跳」（00:00，`in=6,184`）→「夜间记忆整固」（01:30，全新 Session，`in=9,651`）首步命中 **`5,888`**；间隔 2 小时的后续心跳持续维持 **`6,016 / 6,256`（96.2%）**。
2. **保留主 Agent 完整 `Instructions` 的前提下，拆成多档位 Tools/Skills 缓存池是负收益**：
   - 保留 13.3 KB 主 `Instructions` + 6.2 KB `MEMORY.md` 后，再把后台拆成多个工具/Skill 子集档位最多只省 ~16% 前缀；一旦多档位引发 1 次跨任务首步 Cache Miss，需要跑 **> 20 步（2 折缓存）或 > 45 步（1 折缓存）** 才能回本，对 2–10 步常规后台任务反而是负收益（多花 50%–358%）。
   - 因此坚持**单一冻结的后台共享缓存池（0 裂桶）**：只做全局统一的无用工具剔除与固定排序，不做动态多档位分拆。
3. **500K 每日后台配额的治理原则**：
   - 维持现有配额统计口径不变（仍按每步原始 `Input + Output` 累加计入 `used_daily_tokens`），把每日后台 Token 阈值开放给用户在 **Agent 编辑页** 按自身等价支付成本自行配置。

---

## 2. 方案一：后台 Episode 全量工具盘点与统一基线裁剪（0 DB 改动）

### 2.1 MASS 全部 15 个内置工具后台适用性审计

| 工具名 | 现状（`background_episode`） | Schema 体积（瘦身后） | 后台是否需要 | 处置建议 |
|---|---|---:|---|---|
| `ask_user` | 已剔除 | ~0.9 KB | 否（无交互前台） | **保持剔除** |
| `schedule` | 已剔除 | ~1.0 KB | 否（前台治理，防后台擅自改日程） | **保持剔除** |
| `background_task` | 已剔除 | ~0.9 KB | 否（禁止嵌套后台任务） | **保持剔除** |
| **`watcher`** | 定时任务仍注入 | **~2.9 KB** | **否**（前台治理，后台不应擅自增删探针/webhook） | **新增剔除** |
| **`update_plan`** | 仍继承 | **~0.5 KB** | **否**（隐藏后台会话无用户可见的进度条 UI） | **新增剔除** |
| **`run_subagent`** | 仍继承 | **~0.9 KB**（+`<available_subagents>` 清单） | **一般不需要**（后台 episode 本身已是异步隔离执行单元；嵌套再开子 Agent 易放大后台 Token 消耗且难控预算；需要专用子 Agent 应直接由主会话指定 `subagent` 派发） | **建议一并剔除**（待最终确认） |
| `read_file` | 继承 | ~0.6 KB | 是（读工作区、`MEMORY.md`/`KNOWLEDGE.md`、`SKILL.md`） | 保留 |
| `write_file` | 继承 | ~0.5 KB | 是（落盘报告、产物与中间文件） | 保留 |
| `edit_file` | 继承 | ~0.4 KB | 是（局部更新 `MEMORY.md`/`KNOWLEDGE.md` 等） | 保留 |
| `glob` | 继承 | ~0.3 KB | 是（按需发现工作区与 `$MASS_SKILLS_DIR/<skill>` 文件） | 保留 |
| `grep` | 继承 | ~0.5 KB | 是（搜索档案与 Skill 目录） | 保留 |
| `run_command` | 继承 | ~0.7 KB | 是（执行技能脚本与 CLI，如 `fosun.py`） | 保留 |
| `web` | 按主 Agent 配置继承 | ~0.7 KB | 是（后台调研、资讯简报；主 Agent 未开启时自动不存在） | 保留 |
| `compact_context` | 自动注入 | ~0.7 KB | 是（防止较长后台调研任务上下文溢出） | 保留 |
| `deliver_update` | 自动注入 | ~1.1 KB | 是（后台四级抗噪投递/静默退出必选） | 保留 |

### 2.2 代码改动点

1. **收紧 `canUseWatcherTool`（[internal/hosts/mass/runner.go](file:///Volumes/FXS790_HD/go/src/github.com/imalimin/mass/internal/hosts/mass/runner.go#L366-L373)）**：
   - 与 `schedule` 对齐，仅限可见的 `companion_primary` 主会话：
     ```go
     func canUseWatcherTool(s run.Snapshot) bool {
     	return s.SessionKind == run.SessionKindCompanionPrimary && !s.Hide
     }
     ```
2. **统一剔除后台无用工具 + 固定字典序排序（[internal/app/session/companion.go](file:///Volumes/FXS790_HD/go/src/github.com/imalimin/mass/internal/app/session/companion.go#L434-L441)）**：
   - 在 `SpawnBackgroundEpisode` 中统一剔除 `background_task`、`ask_user`、`schedule`、`watcher`、`update_plan`（以及确认后一并剔除 `run_subagent`，连带不向 `blocks[0]` 注入 `<available_subagents>` 清单）。
   - 对最终 `epDef.Tools` 按 `Name` 固定字典序排序、对 `epDef.Skills` 按 `run.SkillMountNames` 固定字典序排序，确保所有后台任务（`background_task` / `schedule` / `watcher` / `webhook`）产出**完全一致的单一缓存池前缀**。
3. **测试更新**：
   - 更新 [internal/hosts/mass/watcher_tool_test.go](file:///Volumes/FXS790_HD/go/src/github.com/imalimin/mass/internal/hosts/mass/watcher_tool_test.go#L63-L71)，断言定时 `background_episode` 不再注入 `watcher`。
   - 新增单测验证后台 episode 不含 `watcher` / `update_plan`（及 `run_subagent`），且跨不同触发源前缀顺序一致。

**收益**：
- 若剔除 `watcher` + `update_plan`：每步直省 **~3.4 KB**；若连同 `run_subagent` 一并剔除：每步直省 **~4.3 KB+**（若主 Agent 绑了多个 Sub-Agent 还能再省掉 `<available_subagents>` 段落），且**保持 1 个统一共享缓存池（0 裂桶）**。

---

## 3. 方案二：大跨度降本“双轨制”——现状盘点与最小补齐项

双轨制的核心是：**主轨维持单一共享缓存池（全量继承主 Agent）；真正要省 80%–95% 成本的高频/轻量任务，切到 0-token `watcher` 或“小模型 + 预配置轻量 `subagent`”。**

### 3.1 当前代码支持现状一览

| 能力 | 现状 | 是否需要改代码 |
|---|---|---|
| **0-token `watcher`（HTTP 轮询 + Webhook）** | **已完整支持** | 不需要 |
| **后台专用小模型 `companion.episode_model`** | **后端已完整支持**（[catalog/types.go](file:///Volumes/FXS790_HD/go/src/github.com/imalimin/mass/internal/app/catalog/types.go#L130)、[companion.go](file:///Volumes/FXS790_HD/go/src/github.com/imalimin/mass/internal/app/session/companion.go#L429)）；但**前端 Agent 编辑页未暴露控件**（[AgentEditor.tsx](file:///Volumes/FXS790_HD/go/src/github.com/imalimin/mass/frontend/src/features/catalog/AgentEditor.tsx#L411-L416) 目前仅透传保留已有 JSON） | **仅需补前端编辑页下拉选择框**（0 后端/DB 改动） |
| **`background_task(spawn)` 绑定预配置 `subagent`** | **已完整支持**（前后端均通） | 不需要 |
| **`schedule` / `watcher` / `webhook` 绑定预配置 `subagent`** | **尚未支持**（规则表与工具参数无 `subagent` 字段） | **可选 Phase 2**：给三张规则表加可空列 `subagent VARCHAR(64) NULL` 并在工具与调度器透传 |

### 3.2 结论
- **现在开箱即可用的降本路径**：0-token `watcher` + `background_task(subagent=...)` + 后端已就绪的 `companion.episode_model`（补一个前端下拉框即可在 Agent 编辑页直接配小模型，立刻对所有 `schedule`/`watcher`/`background_task` 生效）。
- **仅当需要按单条 `schedule`/`watcher` 单独指定不同轻量 `subagent` 时**，才需要走 Phase 2 的轻量 DB 加列（`db/migrations/00031_companion_trigger_subagent.sql`，三张表各加 1 列 `subagent VARCHAR(64) NULL`）。

---

## 4. 方案三：维持配额口径不变，在 Agent 编辑页开放每日后台 Token 阈值配置（0 DB 改动）

### 4.1 设计原则
- **统计口径完全不变**：`sumRunTotalTokens` 继续按原始 `Input + Output` 累加写入 `runs.total_tokens` 与 `companion_policies.used_daily_tokens`（与模型返回和 Trace 统计保持一致，无黑盒折算）。
- **配置归属 Agent 定义**：复用现有 `catalog.CompanionConfig`（与 `companion.episode_model` 同级，存在 Agent 配置 JSON 中，**无需数据库迁移、不改 `session.jsonl`**），由用户在 **Agent 编辑页**按自身等价支付成本设定阈值。

### 4.2 后端改动点（0 DB 改动）

1. **Agent 配置结构扩展（[internal/app/catalog/types.go](file:///Volumes/FXS790_HD/go/src/github.com/imalimin/mass/internal/app/catalog/types.go#L129-L131)）**：
   ```go
   type CompanionConfig struct {
   	EpisodeModel          string  `json:"episode_model,omitempty"`
   	MaxDailyAmbientTokens *uint64 `json:"max_daily_ambient_tokens,omitempty"` // 省略时回退 DefaultMaxDailyAmbientTokens (500,000)；0 表示不限制；上限 1,000,000,000
   }
   ```
   - 同步在 `catalog.Bundle`（或 `run.Definition`）透传 `MaxDailyAmbientTokens *uint64`（注：仅在运行时读取配置，不需修改 `session.jsonl` 结构）。
2. **配置校验（[internal/app/catalog/validate.go](file:///Volumes/FXS790_HD/go/src/github.com/imalimin/mass/internal/app/catalog/validate.go#L142)）**：
   - 若 `c.Companion != nil && c.Companion.MaxDailyAmbientTokens != nil`，校验 `*c.Companion.MaxDailyAmbientTokens <= 1_000_000_000`（与现有 `PatchCompanionPolicy` 上限保持一致）。
3. **生效与同步链路（[internal/app/session/companion.go](file:///Volumes/FXS790_HD/go/src/github.com/imalimin/mass/internal/app/session/companion.go) & [internal/adapter/archive/companion_governance.go](file:///Volumes/FXS790_HD/go/src/github.com/imalimin/mass/internal/adapter/archive/companion_governance.go)）**：
   - **首次初始化伴随会话（`EnsureCompanionInitialized`）**：读取该 Agent 当前版本的 `companion.max_daily_ambient_tokens`；有配置则用配置值初始化 `companion_policies.max_daily_ambient_tokens`，未配置则回退默认值 `500,000`（`run.DefaultMaxDailyAmbientTokens`）。
   - **已有伴随会话同步**：当用户在 Agent 编辑页修改该阈值并发布新版本后，若后续打开/刷新伴随会话（`GetOrCreateCompanionSession` / `GetCompanionPolicy`）或发布版本时，同步将 Agent 最新配置的 `max_daily_ambient_tokens` 写入当前用户在 `(space_id, actor_id, agent_id)` 下的 `companion_policies.max_daily_ambient_tokens`（注：若用户想在伴随会话侧单次微调，也可继续兼容 `PATCH /companion/policy`；以最近一次修改生效，保证在 Agent 编辑页改完发布后立即可见、立即生效）。

### 4.3 前端改动点：Agent 编辑页（[frontend/src/features/catalog/AgentEditor.tsx](file:///Volumes/FXS790_HD/go/src/github.com/imalimin/mass/frontend/src/features/catalog/AgentEditor.tsx)）

在 Agent 编辑页新增「伴随后台配置（Companion）」设置区（在 `materializeConfig()` 中序列化到 `companion` 字段，编辑草稿与发布全链路联动）：
1. **每日后台 Token 阈值（`companion.max_daily_ambient_tokens`）**：
   - 默认留空/占位显示 `500,000`（系统默认），支持手动输入正整数（单位 Token，或支持快捷选项如 `500K` / `2M` / `5M` / `不限 (0)`）；
   - 配简短说明：「按后台任务每步原始输入 + 输出累计（含缓存命中 Token），可按等价支付成本设置更高阈值」。
2. **后台任务模型（`companion.episode_model`）**（顺手把后端已就绪的小模型能力开放出来）：
   - 可选模型下拉框，默认「跟随主模型」，允许直接为后台 episode 指定更轻量的模型。

---

## 5. 实施顺序与确认项

### 推荐第一批立即落地（**0 数据库迁移，不改 `session.jsonl`**）
1. **后台工具统一裁剪 + 固定排序**：
   - 收紧 `canUseWatcherTool` 仅限可见 `companion_primary`；
   - `SpawnBackgroundEpisode` 统一剔除 `watcher`、`update_plan`（以及待你确认的 **`run_subagent`**），并对 `Tools`/`Skills` 固定字典序排序。
2. **Agent 编辑页开放伴随配置**：
   - 后端 `CompanionConfig` 增加 `max_daily_ambient_tokens` 校验与伴随策略初始化/同步；
   - 前端 `AgentEditor.tsx` 开放「每日后台 Token 阈值」与「后台任务模型（`episode_model`）」两项配置控件。

### 可选第二批（涉及 1 个轻量 DB 迁移，按需决定）
- 给 `companion_schedules`、`companion_watchers`、`companion_webhooks` 增加 `subagent VARCHAR(64) NULL` 列，支持单条定时任务/探针绑定预配置轻量 `subagent`。

请确认两个小点，确认后我就可以直接开始实施第一批：
1. 后台 `background_episode` 是否连同 **`run_subagent`** 一起剔除？（即剔除 `watcher` + `update_plan` + `run_subagent`）
2. Agent 编辑页是否顺手把后端已经支持、但前端还没放出来的 **`companion.episode_model`（后台任务模型）** 下拉框一起开放出来？
