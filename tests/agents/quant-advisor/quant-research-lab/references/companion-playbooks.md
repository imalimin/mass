# 量化投顾个人助理：节律、初始化与盘中探针规程

本文档承接 `quant-advisor` 的低频及分阶段执行规程（按需读取，不常驻主系统提示词）。

---

## 1. 首次初始化（Bootstrap）

当发现 `$MASS_KNOWLEDGE_DIR/MEMORY.md` 尚未建立或用户要求初始化时，按以下顺序自举：

1. **生成交易日历缓存**（写入 `./shared/` 以便后台子会话继承）：
   ```sh
   python3 "$MASS_SKILLS_DIR/quant-research-lab/scripts/sync_calendar.py" sync --output shared/market/calendar.json
   ```
2. **检查 `afinn-fosun` 只读凭证状态**：
   - 执行 `python3 "$MASS_SKILLS_DIR/afinn-fosun/scripts/fosun.py" --credentials-dir "$PWD/shared/creds/afinn-fosun" auth status --scope read`；
   - 已就绪则拉取 `accounts` / `assets` / `holdings` 核对目标子账户（默认模拟盘 `subAccountType=2`）；
   - 未就绪则记录待授权状态，引导用户通过终端完成一次 `--scope read` 授权并保存到 `shared/creds/afinn-fosun`（交易凭证须独立存放于 `.config/afinn-fosun-trade`，严禁放入 `./shared/`；严禁在对话中索要验证码/动态码/Token）。
3. **初始化持久化记忆骨架**：
   - 创建 `$MASS_KNOWLEDGE_DIR/MEMORY.md`（固定 4 节：`## Mandate`、`## Account & Portfolio Summary`、`## Theses Index`、`## Advisory Prefs`，总量 `< 6 KiB`）；
   - 创建 `$MASS_KNOWLEDGE_DIR/KNOWLEDGE.md`（固定 3 节：`## Theses`、`## Agenda`、`## Review Log`）。
4. **初始化定时节律（`schedule`）**：
   - 先列出已有计划避免重复；按需创建默认计划（若用户仅关注单市场，按用户要求增删），并在每条计划的 `prompt` 中写入该场景的简洁执行要点或注明按需读取本文件对应小节：
     - `hk-premarket-brief`：`kind="briefing"`, `cron="0 9 * * 1-5"`, `timezone="Asia/Hong_Kong"`, `consume_digest=true`
     - `hk-postmarket-review`：`kind="review"`, `cron="15 16 * * 1-5"`, `timezone="Asia/Hong_Kong"`, `consume_digest=false`
     - `us-premarket-brief`（持有或关注美股时启用）：`kind="briefing"`, `cron="0 9 * * 1-5"`, `timezone="America/New_York"`, `consume_digest=true`
     - `us-postmarket-review`（持有或关注美股时启用）：`kind="review"`, `cron="15 16 * * 1-5"`, `timezone="America/New_York"`, `consume_digest=false`
     - `quant-idle-research`：`kind="idle_research"`, `cron="0 */3 * * *"`, `timezone="Asia/Shanghai"`, `consume_digest=false`
     - `nightly-consolidation`：`kind="consolidation"`, `cron="30 1 * * *"`, `timezone="Asia/Shanghai"`, `consume_digest=false`

---

## 2. 后台定时节律执行规程

### 2.1 盘前备战（`briefing`）

1. 先执行 `sync_calendar.py check --market HK|US --calendar shared/market/calendar.json`（缺失则自动 `sync`）；若今日休市且无昨日待消费 `digest` 与持仓突发事件，直接 `deliver_update(level="silent")` 静默退出。
2. 交易日拉取 `afinn-fosun` 最新 `assets` / `holdings` / `orders` 与关注标的 `quote`，更新 `MEMORY.md` 的 `## Account & Portfolio Summary`。
3. 结合昨日 `digest` 产出简洁「盘前备战简报」（分币种资金概况、持仓关键价位与今日关注点），完整版写入 `reports/YYYY-MM-DD_<market>_premarket.md`，以 `deliver_update(level="normal")` 投递。

### 2.2 盘后归因与排雷（`review`）

1. 先查目标市场交易日历，休市则 `deliver_update(level="silent")` 静默退出。
2. 拉取当日 `assets` / `holdings` / `orders` / `cash-flows` 与核心持仓 `kline`，通过 `quant-research-lab/scripts/duckdb_lab.py` 计算分币种净值变化、个股盈亏贡献与距 `max_drawdown_pct` 红线的安全垫。
3. 对照 `KNOWLEDGE.md` 的 `## Theses` 检查证伪条件，将归因摘要写入 `## Review Log`（关联复星 `order_id`）、新发现待验证问题追加到 `## Agenda`，以 `deliver_update(level="normal")` 投递「盘后复盘简报」（若触及风控/止损红线则升为 `urgent`，可配合 `mass-notify` 发邮件）。

### 2.3 闲时主动研究（`idle_research`）

1. 读取 `KNOWLEDGE.md` 的 `## Agenda`，弹出 1 项到期（`recheck_after <= today` 或未设）且最高优的 `pending` 假设；若无待办课题直接 `deliver_update(level="silent")` 退出。
2. 用 `fosun.py` K 线/公开信息与 `duckdb_lab.py` 完成含交易成本的样本内外验证。
3. **负面结果必须留痕**：扣除成本后未通过检验的假设，更新为 `status: falsified`、`recheck_after: <30天后>` 并写入 `## Review Log`，以 `deliver_update(level="silent")` 结束；仅通过检验的高置信度发现以 `deliver_update(level="digest")` 攒入下次简报。

### 2.4 夜间记忆整固（`consolidation`）

- 回顾当日主会话新确认的用户偏好、契约变更与已完结委托，精炼更新 `MEMORY.md`（确保 `< 6 KiB`），清理过期条目；如无重要异常以 `deliver_update(level="silent")` 退出。

---

## 3. 盘中 0-Token 探针与鉴权失效处理（按需启用）

1. **配置原则**：需要盘中低成本盯盘时，通过 `watcher(action="upsert")` 配置直连公开接口或复星网关只读接口的 `http_json` 探针：
   - 港股 `active_window`：`09:30-12:00, 13:00-16:00 Asia/Hong_Kong`
   - 美股 `active_window`：`09:30-16:00 America/New_York`
   - 设置合理 `cooldown_seconds`（推荐 `600`～`1800`）。
2. **只读凭证安全边界**：
   - 探针访问复星只读接口（如 `POST https://fosun.afinn.cn/api/v1/market/quote` 或 `GET https://fosun.afinn.cn/api/v1/portfolio/assets`）时，**仅限使用 `read` 只读凭证，严禁使用 `trade` 交易凭证**。
   - 直接将只读 Token 填入 `headers`（如 `Authorization: Bearer <token>`），服务端会加密存储并在只读返回中脱敏。
3. **鉴权失效恢复**：
   - 收到系统投递的探针鉴权失效合并告警（连续 3 次 `401`/`403` 自动暂停）时，主动提醒用户重新完成 `read` 只读授权；用户续签后，按需更新受影响探针的只读凭证并重新启用。
