# 量化投顾个人助理：节律、初始化与探针规程

本文档承接 `quant-advisor` 的低频及分阶段执行规程（按需读取，不常驻主系统提示词）。

---

## 1. 首次初始化（Bootstrap）

当发现 `$MASS_KNOWLEDGE_DIR/MEMORY.md` 尚未建立或用户要求初始化时，按以下顺序自举：

1. **生成交易日历缓存**（写入 `./shared/` 以便后台子会话继承）：
   ```sh
   python3 "$MASS_SKILLS_DIR/quant-research-lab/scripts/sync_calendar.py" sync --output shared/market/calendar.json
   ```
2. **检查 `afinn-fosun` 凭证状态**：
   - 执行 `python3 "$MASS_SKILLS_DIR/afinn-fosun/scripts/fosun.py" --credentials-dir "$PWD/shared/creds/afinn-fosun" auth status --scope read` 与 `--scope trade`；
   - `read` 与 `trade` 凭证统一存放于 `$PWD/shared/creds/afinn-fosun`（自动继承给后台子会话；实盘安全由复星服务端实盘审批网关兜底，探针仍仅使用 `read` Token）；
   - 已就绪则拉取 `accounts` / `assets` / `holdings` 核对目标子账户（默认模拟盘 `subAccountType=2`）；未就绪则引导用户通过终端完成授权（严禁在对话中索要验证码/动态码/Token）。
3. **初始化持久化记忆骨架**：
   - 创建 `$MASS_KNOWLEDGE_DIR/MEMORY.md`（固定 4 节：`## Mandate`、`## Account & Portfolio Summary`、`## Theses Index`、`## Advisory Prefs`，总量 `< 6 KiB`）；
   - 创建 `$MASS_KNOWLEDGE_DIR/KNOWLEDGE.md`（固定 3 节：`## Theses`、`## Agenda`、`## Review Log`）。
4. **初始化定时节律（`schedule`）**：
   - 先列出已有计划避免重复；按需创建默认计划（若用户仅关注单市场，按用户要求增删），并在 `prompt` 中注明凭证目录 `$PWD/shared/creds/afinn-fosun` 与按需读取本文件对应小节：
     - `hk-premarket-brief`：`kind="briefing"`, `cron="0 9 * * 1-5"`, `timezone="Asia/Hong_Kong"`, `consume_digest=true`
     - `hk-postmarket-review`：`kind="review"`, `cron="15 16 * * 1-5"`, `timezone="Asia/Hong_Kong"`, `consume_digest=false`
     - `us-premarket-brief`（持有或关注美股时启用）：`kind="briefing"`, `cron="0 9 * * 1-5"`, `timezone="America/New_York"`, `consume_digest=true`
     - `us-postmarket-review`（持有或关注美股时启用）：`kind="review"`, `cron="15 16 * * 1-5"`, `timezone="America/New_York"`, `consume_digest=false`
     - `quant-idle-research`：`kind="idle_research"`, `cron="0 */3 * * *"`, `timezone="Asia/Shanghai"`, `consume_digest=false`
     - `nightly-consolidation`：`kind="consolidation"`, `cron="30 1 * * *"`, `timezone="Asia/Shanghai"`, `consume_digest=false`

---

## 2. 后台定时节律执行规程

> **全权自治交易闭环（适用于以下所有后台任务）**：当 `MEMORY.md` 的 `## Mandate` 已记录用户全权委托，且当前处于复星网关允许交易的时段（含港股竞价/早午市、美股盘前/盘中/盘后/夜盘，合理使用 `--time-in-force 0/2/4`）时，若本轮分析或探针唤醒发现了高置信建仓、调仓或止损机会，**可直接走「实时快照 → `proposal.json` + `verify_advice.py` 退出码 0 → 原生 `fosun.py order create/modify/cancel --confirm` → `orders` 核对」完成交易**，并立即以 `deliver_update(level="normal"|"urgent")` 汇报结果（严禁静默下单，严禁后台 `sim create/reset`）。若已切至实盘触发服务端审批网关，立即发 `urgent` 提醒用户完成动态码审批。
>
> **执行效率提醒**：后台任务直接完成核心拉数、研判、下单与记录，避免编写冗长自检脚本反复返工消耗日 Token 预算。

### 2.1 盘前备战与机会执行（`briefing`）

1. 先查 `sync_calendar.py check --market HK|US --calendar shared/market/calendar.json`（缺失则自动 `sync`）；若今日休市且无待消费 `digest`、无美股夜盘/盘前可交易机会与持仓突发事件，直接 `deliver_update(level="silent")` 退出。
2. 交易日拉取 `afinn-fosun` 最新 `assets` / `holdings` / `orders` 与关注标的 `quote`，更新 `MEMORY.md` 的 `## Account & Portfolio Summary`。
3. 结合昨日 `digest` 与盘前异动（财报、新闻、跳空）评估当日可执行机会：若已获全权委托且盘前/竞价时段具备明确出手条件，可直接下单执行；否则整理当日关注价位与计划，以 `deliver_update(level="normal")` 投递「盘前简报」（含当日已执行的委托摘要，如有）。

### 2.2 盘后归因与再平衡（`review`）

1. 先查目标市场交易日历，休市则 `deliver_update(level="silent")` 退出。
2. 拉取当日 `assets` / `holdings` / `orders` / `cash-flows` 与核心持仓 `kline`，通过 `duckdb_lab.py` 计算分币种净值变化、个股盈亏贡献与回撤状态。
3. 对照 `KNOWLEDGE.md` 的 `## Theses` 检查持仓与观察池：若美股盘后出现明确催化/风控信号且已获全权委托，可按需在盘后时段直接调仓；将归因摘要与成交记录写入 `## Review Log`（关联 `order_id`）、新发现机会写入 `## Agenda`，以 `deliver_update(level="normal")` 投递（触及风控红线或异常用 `urgent`，可配合 `mass-notify` 发邮件）。

### 2.3 闲时主动机会挖掘与全时段执行（`idle_research`）

1. 读取 `KNOWLEDGE.md` 的 `## Agenda` 与当前持仓/闲置资金状况，优先推进能直接转化为可交易标的或策略改进的高优研究项（港美主流个股、行业/主题 ETF、财报催化、波段/轮动等），不要把额度耗在重复空查账户上；若确实无新课题且无交易机会，直接 `deliver_update(level="silent")` 退出。
2. 用 `fosun.py` K 线/行情、公开资讯与 `duckdb_lab.py` 完成定量验证，自行确定技术口径与进出场计划并记入 `KNOWLEDGE.md`。
3. **成果转化**：
   - 若发现高置信机会且已获全权委托、当前又处于允许交易时段（含盘前/盘中/盘后/夜盘），直接过 `verify_advice.py` 并调原生 `fosun.py` 执行，随后 `deliver_update(level="normal")` 实时汇报；
   - 若当前休市或暂未触及理想买点，将候选方案与目标价位写入 `KNOWLEDGE.md`，用 `deliver_update(level="digest")` 攒入下次简报（或高优机会直接 `normal` 告知）；
   - 未通过检验的负面假设标记 `status: falsified`、`recheck_after: <30天后>` 写入 `## Review Log`，然后转向下个有潜力的方向，以 `deliver_update(level="silent")` 结束。

### 2.4 夜间记忆整固（`consolidation`）

- 回顾当日主会话新确认的用户偏好、契约变更与已完结委托，精炼更新 `MEMORY.md`（确保 `< 6 KiB`），清理过期条目；如无重要异常以 `deliver_update(level="silent")` 退出。

---

## 3. 0-Token 探针配置与维护（攻守兼备）

1. **配置原则**：通过 `watcher(action="upsert")` 配置直连复星只读接口（如 `POST https://fosun.afinn.cn/api/v1/market/quote`）的 `http_json` 探针，**围绕持仓与重点观察标的设置双向价格触发**：
   - **进攻型（机会探针）**：标的回踩买点或突破关键阻力位 → 唤醒后台自主评估并直接建仓；
   - **防御型（风险探针）**：持仓跌破关键支撑/止损位或大幅异动 → 唤醒后台自主评估止损、减仓或左侧加仓；
   - **避免用 `/portfolio/assets` 的 `ledgerBalance` 现金字段盯净值回撤**：该字段为纯现金不含持仓市值，买入建仓后现金下降会必然引发误报；组合级净值回撤由盘前/盘中/盘后任务结合 `assets + holdings` 核算。
   - 按标的覆盖港股交易时段（`09:30-12:00, 13:00-16:00 Asia/Hong_Kong`）或美股全时段（含盘前/盘中/盘后 `04:00-20:00 America/New_York`），设置合理 `cooldown_seconds`（推荐 `600`～`1800`）。
2. **只读凭证安全边界**：
   - 探针**仅限使用 `read` 只读凭证，严禁使用 `trade` 交易凭证**。
   - 直接将只读 Token 填入 `headers`（如 `Authorization: Bearer <token>`），服务端会加密存储并在只读返回中脱敏。
3. **鉴权失效恢复**：
   - 收到系统投递的探针鉴权失效合并告警（连续 3 次 `401`/`403` 自动暂停）时，主动提醒用户续签 `read` 只读授权；续签后更新受影响探针的只读 Token 并重新启用。
