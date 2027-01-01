---
name: quant-research-lab
description: 港美股交易日历同步与休市判断、基于 DuckDB/SQLite 的本地行情入库、分币种持仓归因、技术指标计算与含交易成本的样本内外向量化回测。与 afinn-fosun 配合实现零心算定量研究。
---

# 量化研究与归因实验台 (`quant-research-lab`)

以本文件所在目录为基准执行脚本；在其他工作目录调用时使用 `"$MASS_SKILLS_DIR/quant-research-lab/scripts/<脚本名>"`。所有分析结果均以 JSON 输出到 stdout，错误输出到 stderr。

- 当环境安装了 `exchange_calendars` / `duckdb` 时自动使用完整引擎；未安装时自动无缝回退至 Python 标准库内置日历与 `sqlite3`，零额外依赖即可直接运行。
- 所有需要跨后台子会话共享的缓存文件保存在 `./shared/` 下（推荐 `shared/market/calendar.json` 与 `shared/market/quant.duckdb`），不要写入 `$MASS_KNOWLEDGE_DIR`。

## 1. 交易日历同步与休市判断 (`sync_calendar.py`)

盘前备战与盘后复盘 Run 第一步必须校验目标市场今日是否开市：

```sh
# 同步港/美股交易日历至当前工作区
python3 "$MASS_SKILLS_DIR/quant-research-lab/scripts/sync_calendar.py" \
  sync --output market/calendar.json

# 检查港股或美股今日（按市场当地时区）是否开市；若缓存缺失会自动同步
python3 "$MASS_SKILLS_DIR/quant-research-lab/scripts/sync_calendar.py" \
  check --market HK --calendar market/calendar.json

python3 "$MASS_SKILLS_DIR/quant-research-lab/scripts/sync_calendar.py" \
  check --market US --date 2026-12-29 --calendar market/calendar.json
```

返回字段包含 `is_trading_day`、`prev_trading_day`、`next_trading_day` 与 `source`（`exchange_calendars` 或 `builtin_fallback`）。若 `is_trading_day` 为 `false` 且无持仓突发事件，后台定时任务应按规则静默退出。

## 2. 行情入库、持仓归因与回测 (`duckdb_lab.py`)

### 2.1 将 `afinn-fosun` K 线导入本地分析库

```sh
python3 "$MASS_SKILLS_DIR/afinn-fosun/scripts/fosun.py" \
  --credentials-dir "$PWD/shared/creds/afinn-fosun" \
  kline --code hk00700 --ktype day --num 240 > /tmp/kline_hk00700.json

python3 "$MASS_SKILLS_DIR/quant-research-lab/scripts/duckdb_lab.py" \
  ingest-kline --db shared/market/quant.duckdb --code hk00700 --ktype day --input /tmp/kline_hk00700.json
```

### 2.2 确定性技术指标与波动率计算（零心算）

```sh
python3 "$MASS_SKILLS_DIR/quant-research-lab/scripts/duckdb_lab.py" \
  metrics --db market/quant.duckdb --code hk00700 --ktype day --window 60
```

输出最新收盘价、1/5/20/60 日收益率、SMA20/SMA60、年化波动率、区间最大回撤、RSI(14)、ATR(14) 与区间支撑/阻力位。

### 2.3 分币种持仓归因与回撤安全垫核算

将当次 `fosun.py assets`（可传多份不同币种文件）与 `fosun.py holdings` 原始 JSON 传入，严格按币种（`HKD` / `USD`）独立汇总，绝不擅自跨币种合并：

```sh
python3 "$MASS_SKILLS_DIR/quant-research-lab/scripts/duckdb_lab.py" \
  portfolio-review \
  --assets /tmp/assets_hkd.json \
  --assets /tmp/assets_usd.json \
  --holdings /tmp/holdings.json \
  --db market/quant.duckdb \
  --max-drawdown-pct 8.0
```

当传入 `--db` 时会自动按 `(snapshot_date, currency)` 持久化每日权益快照，并计算历史峰值回撤与距 `max_drawdown_pct` 红线的剩余安全垫。

### 2.4 含交易成本的样本内外回测

用于闲时研究（`idle_research`）验证趋势/均线假设，强制扣除手续费与滑点并区分样本内（In-Sample）与样本外（Out-of-Sample）：

```sh
python3 "$MASS_SKILLS_DIR/quant-research-lab/scripts/duckdb_lab.py" \
  backtest-sma \
  --db market/quant.duckdb \
  --code hk00700 --ktype day \
  --fast 5 --slow 20 \
  --fee-bps 15 --slippage-bps 5 \
  --split-ratio 0.7
```

若 `out_of_sample.passed_benchmark` 为 `false`，应在 `KNOWLEDGE.md` 的 `## Agenda` 中将该假设标记为 `falsified`（设 `recheck_after = +30d`）并静默退出，禁止强行包装为买入理由。

## 3. 个人助理节律与探针规程

首次初始化（Bootstrap）、盘前/盘后/闲时研究/夜间整固执行规程以及盘中 0-Token 探针配置细则，见 [个人助理执行规程](references/companion-playbooks.md)。
