#!/usr/bin/env python3
"""Deterministic quantitative analytics & backtest lab for afinn-fosun outputs.

Uses DuckDB when installed and seamlessly falls back to Python stdlib sqlite3
with identical CLI, SQL schema, and JSON output format.
"""
import argparse
import datetime as dt
import json
import math
import sqlite3
import sys
from decimal import Decimal, InvalidOperation
from pathlib import Path
from typing import Any


def fail(code: str, message: str) -> None:
    print(json.dumps({"code": code, "message": message}, ensure_ascii=False), file=sys.stderr)
    raise SystemExit(1)


def to_decimal(val: Any, default: Decimal | None = None) -> Decimal | None:
    if val is None or val == "":
        return default
    try:
        return Decimal(str(val).strip())
    except (InvalidOperation, ValueError):
        return default


def to_float(val: Any, default: float | None = None) -> float | None:
    if val is None or val == "":
        return default
    try:
        return float(val)
    except (ValueError, TypeError):
        return default


def pick(obj: dict[str, Any], *keys: str) -> Any:
    for k in keys:
        if k in obj and obj[k] is not None and obj[k] != "":
            return obj[k]
    return None


class LabDB:
    """Thin abstraction over DuckDB (preferred) or sqlite3 (stdlib fallback)."""

    def __init__(self, path: Path) -> None:
        self.path = path
        self.path.parent.mkdir(parents=True, exist_ok=True)
        try:
            import duckdb  # type: ignore

            self.engine = "duckdb"
            self.conn = duckdb.connect(str(path))
        except Exception:
            self.engine = "sqlite3"
            db_path = path if path.suffix != ".duckdb" else path.with_suffix(".sqlite")
            self.path = db_path
            self.conn = sqlite3.connect(str(db_path))
        self._init_schema()

    def _init_schema(self) -> None:
        self.conn.execute(
            """
            CREATE TABLE IF NOT EXISTS klines (
                code TEXT NOT NULL,
                ktype TEXT NOT NULL,
                ts TEXT NOT NULL,
                open DOUBLE NOT NULL,
                high DOUBLE NOT NULL,
                low DOUBLE NOT NULL,
                close DOUBLE NOT NULL,
                volume DOUBLE NOT NULL,
                turnover DOUBLE NOT NULL,
                PRIMARY KEY (code, ktype, ts)
            )
            """
        )
        self.conn.execute(
            """
            CREATE TABLE IF NOT EXISTS portfolio_snapshots (
                snapshot_date TEXT NOT NULL,
                currency TEXT NOT NULL,
                total_equity DOUBLE NOT NULL,
                cash_balance DOUBLE NOT NULL,
                holdings_value DOUBLE NOT NULL,
                PRIMARY KEY (snapshot_date, currency)
            )
            """
        )
        if self.engine == "sqlite3":
            self.conn.commit()

    def upsert_klines(self, rows: list[tuple[Any, ...]]) -> int:
        if not rows:
            return 0
        sql = (
            "INSERT OR REPLACE INTO klines "
            "(code, ktype, ts, open, high, low, close, volume, turnover) "
            "VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)"
        )
        if self.engine == "duckdb":
            self.conn.executemany(sql, rows)
        else:
            self.conn.executemany(sql, rows)
            self.conn.commit()
        return len(rows)

    def fetch_klines(self, code: str, ktype: str) -> list[dict[str, Any]]:
        cur = self.conn.execute(
            "SELECT ts, open, high, low, close, volume, turnover "
            "FROM klines WHERE code = ? AND ktype = ? ORDER BY ts ASC",
            (code, ktype),
        )
        cols = ["ts", "open", "high", "low", "close", "volume", "turnover"]
        return [dict(zip(cols, row)) for row in cur.fetchall()]

    def upsert_snapshot(
        self, snapshot_date: str, currency: str, total_equity: float, cash_balance: float, holdings_value: float
    ) -> None:
        self.conn.execute(
            "INSERT OR REPLACE INTO portfolio_snapshots "
            "(snapshot_date, currency, total_equity, cash_balance, holdings_value) "
            "VALUES (?, ?, ?, ?, ?)",
            (snapshot_date, currency, total_equity, cash_balance, holdings_value),
        )
        if self.engine == "sqlite3":
            self.conn.commit()

    def fetch_snapshots(self, currency: str) -> list[tuple[str, float]]:
        cur = self.conn.execute(
            "SELECT snapshot_date, total_equity FROM portfolio_snapshots "
            "WHERE currency = ? ORDER BY snapshot_date ASC",
            (currency,),
        )
        return [(str(r[0]), float(r[1])) for r in cur.fetchall()]

    def close(self) -> None:
        self.conn.close()


def _extract_kline_items(raw: Any) -> list[dict[str, Any]]:
    if isinstance(raw, list):
        return [x for x in raw if isinstance(x, dict)]
    if isinstance(raw, dict):
        data = raw.get("data", raw)
        if isinstance(data, list):
            return [x for x in data if isinstance(x, dict)]
        if isinstance(data, dict):
            for key in ("list", "items", "klines", "bars", "data", "candles"):
                v = data.get(key)
                if isinstance(v, list):
                    return [x for x in v if isinstance(x, dict)]
    return []


def _normalize_ts(val: Any) -> str:
    if isinstance(val, (int, float)):
        secs = val / 1000.0 if val > 1e11 else float(val)
        return dt.datetime.fromtimestamp(secs, tz=dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    s = str(val).strip()
    if s.isdigit():
        num = int(s)
        if len(s) == 8:
            return f"{s[0:4]}-{s[4:6]}-{s[6:8]}"
        secs = num / 1000.0 if num > 1e11 else float(num)
        return dt.datetime.fromtimestamp(secs, tz=dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    return s


def cmd_ingest_kline(args: argparse.Namespace) -> dict[str, Any]:
    raw = json.loads(Path(args.input).read_text(encoding="utf-8"))
    items = _extract_kline_items(raw)
    if not items:
        fail("EMPTY_KLINE", f"no kline records found in {args.input}")

    rows: list[tuple[Any, ...]] = []
    for item in items:
        ts_raw = pick(item, "ts", "time", "timestamp", "date", "tradeDate", "trade_date", "t")
        o = to_float(pick(item, "open", "openPrice", "open_price", "o"))
        h = to_float(pick(item, "high", "highPrice", "high_price", "h"))
        l = to_float(pick(item, "low", "lowPrice", "low_price", "l"))
        c = to_float(pick(item, "close", "closePrice", "close_price", "c"))
        if ts_raw is None or None in (o, h, l, c):
            continue
        vol = to_float(pick(item, "volume", "vol", "v"), 0.0) or 0.0
        turn = to_float(pick(item, "turnover", "amount", "value"), 0.0) or 0.0
        rows.append((args.code, args.ktype, _normalize_ts(ts_raw), o, h, l, c, vol, turn))

    if not rows:
        fail("INVALID_KLINE", "no valid OHLC rows could be parsed")

    db = LabDB(Path(args.db))
    try:
        count = db.upsert_klines(rows)
        all_rows = db.fetch_klines(args.code, args.ktype)
        return {
            "engine": db.engine,
            "db_path": str(db.path),
            "code": args.code,
            "ktype": args.ktype,
            "ingested_rows": count,
            "total_rows": len(all_rows),
            "first_ts": all_rows[0]["ts"],
            "last_ts": all_rows[-1]["ts"],
        }
    finally:
        db.close()


def _max_drawdown(series: list[float]) -> float:
    if not series:
        return 0.0
    peak = series[0]
    mdd = 0.0
    for v in series:
        if v > peak:
            peak = v
        if peak > 0:
            dd = (v - peak) / peak
            if dd < mdd:
                mdd = dd
    return mdd


def _rsi(closes: list[float], period: int = 14) -> float | None:
    if len(closes) <= period:
        return None
    gains = []
    losses = []
    for i in range(len(closes) - period, len(closes)):
        diff = closes[i] - closes[i - 1]
        gains.append(max(diff, 0.0))
        losses.append(max(-diff, 0.0))
    avg_gain = sum(gains) / period
    avg_loss = sum(losses) / period
    if avg_loss == 0:
        return 100.0
    rs = avg_gain / avg_loss
    return 100.0 - (100.0 / (1.0 + rs))


def _atr(bars: list[dict[str, Any]], period: int = 14) -> float | None:
    if len(bars) <= period:
        return None
    trs = []
    for i in range(len(bars) - period, len(bars)):
        cur = bars[i]
        prev_close = bars[i - 1]["close"]
        tr = max(
            cur["high"] - cur["low"],
            abs(cur["high"] - prev_close),
            abs(cur["low"] - prev_close),
        )
        trs.append(tr)
    return sum(trs) / period


def cmd_metrics(args: argparse.Namespace) -> dict[str, Any]:
    db = LabDB(Path(args.db))
    try:
        bars = db.fetch_klines(args.code, args.ktype)
    finally:
        db.close()

    if len(bars) < 2:
        fail("INSUFFICIENT_DATA", f"need at least 2 bars for {args.code}/{args.ktype}, got {len(bars)}")

    closes = [b["close"] for b in bars]
    window_bars = bars[-args.window :] if args.window > 0 else bars
    w_closes = [b["close"] for b in window_bars]
    latest = bars[-1]

    def ret_n(n: int) -> float | None:
        if len(closes) <= n or closes[-1 - n] == 0:
            return None
        return round((closes[-1] / closes[-1 - n] - 1.0) * 100.0, 4)

    def sma_n(n: int) -> float | None:
        if len(closes) < n:
            return None
        return round(sum(closes[-n:]) / n, 4)

    daily_rets = [
        (w_closes[i] / w_closes[i - 1] - 1.0)
        for i in range(1, len(w_closes))
        if w_closes[i - 1] > 0
    ]
    ann_vol = None
    if len(daily_rets) >= 2:
        mean_r = sum(daily_rets) / len(daily_rets)
        var = sum((r - mean_r) ** 2 for r in daily_rets) / (len(daily_rets) - 1)
        ann_vol = round(math.sqrt(var) * math.sqrt(252.0) * 100.0, 4)

    rsi14 = _rsi(closes, 14)
    atr14 = _atr(bars, 14)

    return {
        "code": args.code,
        "ktype": args.ktype,
        "bars_total": len(bars),
        "window_bars": len(window_bars),
        "latest_ts": latest["ts"],
        "latest_close": round(latest["close"], 4),
        "returns_pct": {
            "1d": ret_n(1),
            "5d": ret_n(5),
            "20d": ret_n(20),
            "60d": ret_n(60),
        },
        "sma20": sma_n(20),
        "sma60": sma_n(60),
        "annualized_volatility_pct": ann_vol,
        "window_max_drawdown_pct": round(_max_drawdown(w_closes) * 100.0, 4),
        "rsi14": round(rsi14, 2) if rsi14 is not None else None,
        "atr14": round(atr14, 4) if atr14 is not None else None,
        "window_low": round(min(b["low"] for b in window_bars), 4),
        "window_high": round(max(b["high"] for b in window_bars), 4),
    }


def _parse_assets_files(paths: list[str]) -> dict[str, dict[str, Decimal]]:
    """Aggregate cash/purchasing power strictly per currency."""
    by_ccy: dict[str, dict[str, Decimal]] = {}

    def record(ccy: str, item: dict[str, Any]) -> None:
        c = ccy.upper()
        ledger = to_decimal(pick(item, "ledgerBalance", "cashBalance", "cash", "availableCash"), Decimal("0"))
        cpp = to_decimal(pick(item, "cashPurchasingPower", "buyingPower", "maxPurchasingPower"), ledger)
        frozen = to_decimal(pick(item, "frozenBalance", "frozenCash"), Decimal("0"))
        total_asset = to_decimal(pick(item, "totalAsset", "netAsset", "netAssets", "totalAssets"))
        entry = by_ccy.setdefault(c, {})
        entry["ledger_balance"] = ledger or Decimal("0")
        entry["cash_purchasing_power"] = cpp or Decimal("0")
        entry["frozen_balance"] = frozen or Decimal("0")
        if total_asset is not None:
            entry["reported_total_asset"] = total_asset

    for p in paths:
        raw = json.loads(Path(p).read_text(encoding="utf-8"))
        data = raw.get("data", raw) if isinstance(raw, dict) else {}
        if not isinstance(data, dict):
            continue
        breakdown = data.get("breakdown")
        if isinstance(breakdown, list) and breakdown:
            for item in breakdown:
                if isinstance(item, dict) and pick(item, "currency"):
                    record(str(item["currency"]), item)
            continue
        summary = data.get("summary")
        if isinstance(summary, dict) and pick(summary, "currency"):
            record(str(summary["currency"]), summary)
            continue
        if pick(data, "currency"):
            record(str(data["currency"]), data)
    return by_ccy


def _parse_holdings_file(path: str) -> list[dict[str, Any]]:
    raw = json.loads(Path(path).read_text(encoding="utf-8"))
    if isinstance(raw, list):
        return [x for x in raw if isinstance(x, dict)]
    if isinstance(raw, dict):
        data = raw.get("data", raw)
        if isinstance(data, list):
            return [x for x in data if isinstance(x, dict)]
        if isinstance(data, dict):
            for key in ("list", "items", "holdings", "positions"):
                v = data.get(key)
                if isinstance(v, list):
                    return [x for x in v if isinstance(x, dict)]
    return []


def cmd_portfolio_review(args: argparse.Namespace) -> dict[str, Any]:
    assets_by_ccy = _parse_assets_files(args.assets)
    holdings_raw = _parse_holdings_file(args.holdings) if args.holdings else []
    snap_date = args.snapshot_date or dt.date.today().isoformat()

    positions_by_ccy: dict[str, list[dict[str, Any]]] = {}
    for h in holdings_raw:
        ccy = str(pick(h, "currency") or "").upper()
        if not ccy:
            continue
        qty = to_decimal(pick(h, "quantity", "qty"), Decimal("0")) or Decimal("0")
        if qty == 0:
            continue
        price = to_decimal(pick(h, "price", "lastPrice", "marketPrice"))
        avg_cost = to_decimal(pick(h, "avgCost", "costPrice"))
        prev_close = to_decimal(pick(h, "closePrice", "prevClose"))
        mv = (qty * price) if price is not None else None
        unrealized = (qty * (price - avg_cost)) if (price is not None and avg_cost is not None) else None
        day_pnl = (qty * (price - prev_close)) if (price is not None and prev_close is not None) else None
        symbol = str(pick(h, "symbol") or f"{pick(h, 'marketCode') or ''}{pick(h, 'stockCode') or ''}")
        positions_by_ccy.setdefault(ccy, []).append(
            {
                "symbol": symbol,
                "market_code": str(pick(h, "marketCode") or "").lower(),
                "stock_code": str(pick(h, "stockCode") or ""),
                "name": str(pick(h, "name") or ""),
                "quantity": str(qty),
                "price": str(price) if price is not None else None,
                "avg_cost": str(avg_cost) if avg_cost is not None else None,
                "prev_close": str(prev_close) if prev_close is not None else None,
                "market_value": mv,
                "unrealized_pnl": unrealized,
                "day_pnl": day_pnl,
            }
        )

    all_ccys = sorted(set(assets_by_ccy.keys()) | set(positions_by_ccy.keys()))
    db = LabDB(Path(args.db)) if args.db else None
    report_by_ccy: dict[str, Any] = {}
    try:
        for ccy in all_ccys:
            asset = assets_by_ccy.get(ccy, {})
            cash = asset.get("ledger_balance", Decimal("0"))
            cpp = asset.get("cash_purchasing_power", cash)
            pos_list = positions_by_ccy.get(ccy, [])
            missing_price_symbols = [p["symbol"] for p in pos_list if p["market_value"] is None]
            holdings_val = sum((p["market_value"] for p in pos_list if p["market_value"] is not None), Decimal("0"))
            total_equity = asset.get("reported_total_asset", cash + holdings_val)

            formatted_positions = []
            max_single_weight = 0.0
            total_day_pnl = Decimal("0")
            has_day_pnl = False
            for p in pos_list:
                mv = p["market_value"]
                weight_pct = float((mv / total_equity) * Decimal("100")) if (mv is not None and total_equity > 0) else None
                if weight_pct is not None and weight_pct > max_single_weight:
                    max_single_weight = weight_pct
                if p["day_pnl"] is not None:
                    total_day_pnl += p["day_pnl"]
                    has_day_pnl = True
                formatted_positions.append(
                    {
                        "symbol": p["symbol"],
                        "market_code": p["market_code"],
                        "stock_code": p["stock_code"],
                        "name": p["name"],
                        "quantity": p["quantity"],
                        "price": p["price"],
                        "avg_cost": p["avg_cost"],
                        "market_value": f"{mv:.2f}" if mv is not None else None,
                        "weight_pct": round(weight_pct, 2) if weight_pct is not None else None,
                        "unrealized_pnl": f"{p['unrealized_pnl']:.2f}" if p["unrealized_pnl"] is not None else None,
                        "day_pnl": f"{p['day_pnl']:.2f}" if p["day_pnl"] is not None else None,
                    }
                )

            cash_weight_pct = float((cash / total_equity) * Decimal("100")) if total_equity > 0 else None
            drawdown_info = None
            if db is not None and total_equity > 0:
                db.upsert_snapshot(snap_date, ccy, float(total_equity), float(cash), float(holdings_val))
                snaps = db.fetch_snapshots(ccy)
                equities = [eq for _, eq in snaps]
                peak = max(equities)
                cur_dd_pct = round(((float(total_equity) - peak) / peak) * 100.0, 4) if peak > 0 else 0.0
                cushion_pct = round(args.max_drawdown_pct + cur_dd_pct, 4)
                drawdown_info = {
                    "snapshot_count": len(snaps),
                    "peak_equity": round(peak, 2),
                    "current_drawdown_pct": cur_dd_pct,
                    "mandate_max_drawdown_pct": args.max_drawdown_pct,
                    "remaining_cushion_pct": cushion_pct,
                    "breached": (-cur_dd_pct) >= args.max_drawdown_pct,
                }

            report_by_ccy[ccy] = {
                "currency": ccy,
                "total_equity": f"{total_equity:.2f}",
                "cash_balance": f"{cash:.2f}",
                "cash_purchasing_power": f"{cpp:.2f}",
                "holdings_market_value": f"{holdings_val:.2f}",
                "cash_weight_pct": round(cash_weight_pct, 2) if cash_weight_pct is not None else None,
                "max_single_weight_pct": round(max_single_weight, 2),
                "total_day_pnl": f"{total_day_pnl:.2f}" if has_day_pnl else None,
                "missing_price_symbols": missing_price_symbols,
                "drawdown": drawdown_info,
                "positions": formatted_positions,
            }
    finally:
        if db is not None:
            db.close()

    return {
        "snapshot_date": snap_date,
        "currency_isolated": True,
        "currencies": report_by_ccy,
    }


def _eval_sma_segment(
    bars: list[dict[str, Any]], fast: int, slow: int, cost_rate: float
) -> dict[str, Any]:
    closes = [b["close"] for b in bars]
    n = len(closes)
    if n <= slow + 1:
        return {"bars": n, "error": "insufficient_bars_for_window"}

    equity = 1.0
    equity_curve = [1.0]
    position = 0  # 0=cash, 1=long
    entry_eq = 1.0
    trades = 0
    wins = 0
    strat_rets: list[float] = []

    for i in range(slow, n - 1):
        fast_ma = sum(closes[i - fast + 1 : i + 1]) / fast
        slow_ma = sum(closes[i - slow + 1 : i + 1]) / slow
        desired = 1 if fast_ma > slow_ma else 0

        # Transition at bar i close (zero lookahead: earns bar i -> i+1 return).
        step_cost = 0.0
        if desired != position:
            step_cost = cost_rate
            if desired == 1:
                entry_eq = equity * (1.0 - step_cost)
            else:
                exit_eq = equity * (1.0 - step_cost)
                trades += 1
                if exit_eq > entry_eq:
                    wins += 1
            position = desired

        bar_ret = (closes[i + 1] / closes[i] - 1.0) if closes[i] > 0 else 0.0
        net_ret = (1.0 - step_cost) * (1.0 + (bar_ret if position == 1 else 0.0)) - 1.0
        equity *= 1.0 + net_ret
        equity_curve.append(equity)
        strat_rets.append(net_ret)

    if position == 1:
        equity *= 1.0 - cost_rate
        trades += 1
        if equity > entry_eq:
            wins += 1
        equity_curve[-1] = equity

    total_ret = equity - 1.0
    bh_ret = (closes[-1] / closes[slow] - 1.0) if closes[slow] > 0 else 0.0
    mdd = _max_drawdown(equity_curve)
    sharpe = None
    if len(strat_rets) >= 2:
        mean_r = sum(strat_rets) / len(strat_rets)
        var = sum((r - mean_r) ** 2 for r in strat_rets) / (len(strat_rets) - 1)
        if var > 0:
            sharpe = round((mean_r / math.sqrt(var)) * math.sqrt(252.0), 3)

    return {
        "bars": n,
        "start_ts": bars[slow]["ts"],
        "end_ts": bars[-1]["ts"],
        "total_return_pct": round(total_ret * 100.0, 4),
        "benchmark_return_pct": round(bh_ret * 100.0, 4),
        "excess_return_pct": round((total_ret - bh_ret) * 100.0, 4),
        "max_drawdown_pct": round(mdd * 100.0, 4),
        "sharpe": sharpe,
        "trades": trades,
        "win_rate_pct": round((wins / trades) * 100.0, 2) if trades > 0 else None,
        "passed_benchmark": total_ret > bh_ret and total_ret > 0.0,
    }


def cmd_backtest_sma(args: argparse.Namespace) -> dict[str, Any]:
    if args.fast <= 0 or args.slow <= args.fast:
        fail("INVALID_PARAMS", "require 0 < fast < slow")
    if not (0.3 <= args.split_ratio <= 0.9):
        fail("INVALID_PARAMS", "split-ratio must be between 0.3 and 0.9")

    db = LabDB(Path(args.db))
    try:
        bars = db.fetch_klines(args.code, args.ktype)
    finally:
        db.close()

    min_bars = args.slow + 10
    if len(bars) < min_bars:
        fail("INSUFFICIENT_DATA", f"need at least {min_bars} bars, got {len(bars)}")

    split_idx = max(args.slow + 2, int(len(bars) * args.split_ratio))
    # Carry `slow` warmup bars into OOS segment so OOS starts cleanly on split_idx.
    in_sample_bars = bars[:split_idx]
    oos_bars = bars[max(0, split_idx - args.slow) :]
    one_way_cost = (args.fee_bps + args.slippage_bps) / 10000.0

    in_sample = _eval_sma_segment(in_sample_bars, args.fast, args.slow, one_way_cost)
    out_of_sample = _eval_sma_segment(oos_bars, args.fast, args.slow, one_way_cost)
    return {
        "code": args.code,
        "ktype": args.ktype,
        "strategy": f"sma_crossover({args.fast},{args.slow})",
        "one_way_cost_bps": args.fee_bps + args.slippage_bps,
        "split_ratio": args.split_ratio,
        "in_sample": in_sample,
        "out_of_sample": out_of_sample,
    }


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(description="Quantitative research & portfolio attribution lab")
    sub = parser.add_subparsers(dest="command", required=True)

    p_ing = sub.add_parser("ingest-kline", help="Ingest afinn-fosun kline JSON into local DB")
    p_ing.add_argument("--db", default="market/quant.duckdb")
    p_ing.add_argument("--code", required=True)
    p_ing.add_argument("--ktype", default="day")
    p_ing.add_argument("--input", required=True)

    p_met = sub.add_parser("metrics", help="Compute deterministic technical & risk metrics")
    p_met.add_argument("--db", default="market/quant.duckdb")
    p_met.add_argument("--code", required=True)
    p_met.add_argument("--ktype", default="day")
    p_met.add_argument("--window", type=int, default=60)

    p_rev = sub.add_parser("portfolio-review", help="Currency-isolated portfolio review & drawdown check")
    p_rev.add_argument("--assets", action="append", default=[], help="Path to fosun.py assets JSON (repeatable)")
    p_rev.add_argument("--holdings", help="Path to fosun.py holdings JSON")
    p_rev.add_argument("--db", help="Optional DB path to persist daily equity snapshots")
    p_rev.add_argument("--max-drawdown-pct", type=float, default=8.0)
    p_rev.add_argument("--snapshot-date", help="Override snapshot date YYYY-MM-DD")

    p_bt = sub.add_parser("backtest-sma", help="In-sample / out-of-sample SMA crossover backtest with costs")
    p_bt.add_argument("--db", default="market/quant.duckdb")
    p_bt.add_argument("--code", required=True)
    p_bt.add_argument("--ktype", default="day")
    p_bt.add_argument("--fast", type=int, default=5)
    p_bt.add_argument("--slow", type=int, default=20)
    p_bt.add_argument("--fee-bps", type=float, default=15.0)
    p_bt.add_argument("--slippage-bps", type=float, default=5.0)
    p_bt.add_argument("--split-ratio", type=float, default=0.7)

    args = parser.parse_args(argv)
    handlers = {
        "ingest-kline": cmd_ingest_kline,
        "metrics": cmd_metrics,
        "portfolio-review": cmd_portfolio_review,
        "backtest-sma": cmd_backtest_sma,
    }
    res = handlers[args.command](args)
    print(json.dumps(res, ensure_ascii=False, indent=2))
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
