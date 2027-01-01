#!/usr/bin/env python3
"""End-to-end unit tests for quant-research-lab and quant-mandate-guard skills."""
import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent
AGENT_DIR = REPO_ROOT / "tests" / "agents" / "quant-advisor"
SYNC_CAL = AGENT_DIR / "quant-research-lab" / "scripts" / "sync_calendar.py"
DUCKDB_LAB = AGENT_DIR / "quant-research-lab" / "scripts" / "duckdb_lab.py"
VERIFY_ADVICE = AGENT_DIR / "quant-mandate-guard" / "scripts" / "verify_advice.py"


def run_py(script: Path, *args: str) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        [sys.executable, str(script), *args],
        text=True,
        capture_output=True,
        check=False,
    )


class QuantAdvisorSkillsTest(unittest.TestCase):
    def test_agent_and_skill_frontmatter_and_config(self) -> None:
        agents_md = (AGENT_DIR / "AGENTS.md").read_text(encoding="utf-8")
        for heading in ("## Mandate", "## Account & Portfolio Summary", "## Theses Index", "## Advisory Prefs"):
            self.assertIn(heading, agents_md)
        cfg = json.loads((AGENT_DIR / "config.json").read_text(encoding="utf-8"))
        self.assertEqual(cfg["schema_version"], 1)
        self.assertEqual(cfg["name"], "quant-advisor")
        self.assertIn("background_task", cfg["tools"])
        # Companion host tools are injected automatically by runtime, never in static tools list.
        for host_only in ("schedule", "deliver_update", "watcher"):
            self.assertNotIn(host_only, cfg["tools"])

        for skill_name in ("quant-research-lab", "quant-mandate-guard", "afinn-fosun"):
            skill_md = (AGENT_DIR / skill_name / "SKILL.md").read_text(encoding="utf-8")
            self.assertTrue(skill_md.startswith("---\n"))
            self.assertIn(f"name: {skill_name}\n", skill_md)

    def test_sync_calendar_and_holiday_check(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            cal = Path(td) / "market" / "calendar.json"
            p = run_py(SYNC_CAL, "sync", "--output", str(cal), "--start", "2026-12-01", "--end", "2026-12-31")
            self.assertEqual(p.returncode, 0, p.stderr)
            out = json.loads(p.stdout)
            self.assertGreater(out["counts"]["HK"], 15)
            self.assertGreater(out["counts"]["US"], 15)

            # Christmas Day 2026-12-25 is closed for both HK and US.
            for market in ("HK", "US"):
                chk = run_py(SYNC_CAL, "check", "--market", market, "--date", "2026-12-25", "--calendar", str(cal))
                self.assertEqual(chk.returncode, 0, chk.stderr)
                res = json.loads(chk.stdout)
                self.assertFalse(res["is_trading_day"])

            # Regular Tuesday 2026-12-29 is open.
            chk = run_py(SYNC_CAL, "check", "--market", "HK", "--date", "2026-12-29", "--calendar", str(cal))
            self.assertEqual(chk.returncode, 0, chk.stderr)
            res = json.loads(chk.stdout)
            self.assertTrue(res["is_trading_day"])
            self.assertEqual(res["prev_trading_day"], "2026-12-28")
            self.assertEqual(res["next_trading_day"], "2026-12-30")

    def test_duckdb_lab_kline_metrics_backtest_and_portfolio_review(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            db = tmp / "market" / "quant.duckdb"
            # Generate 80 daily bars with an upward drift.
            bars = []
            price = 350.0
            for i in range(80):
                day = f"2026-09-{i + 1:02d}" if i < 30 else (
                    f"2026-10-{i - 29:02d}" if i < 61 else f"2026-11-{i - 60:02d}"
                )
                delta = 2.0 if (i % 7) != 0 else -3.0
                open_p = price
                close_p = max(10.0, price + delta)
                bars.append({
                    "time": day,
                    "open": f"{open_p:.2f}",
                    "high": f"{max(open_p, close_p) + 1.5:.2f}",
                    "low": f"{min(open_p, close_p) - 1.5:.2f}",
                    "close": f"{close_p:.2f}",
                    "volume": 1000000,
                })
                price = close_p

            kline_file = tmp / "kline.json"
            kline_file.write_text(json.dumps({"code": 0, "data": {"list": bars}}), encoding="utf-8")

            p = run_py(DUCKDB_LAB, "ingest-kline", "--db", str(db), "--code", "hk00700", "--ktype", "day", "--input", str(kline_file))
            self.assertEqual(p.returncode, 0, p.stderr)
            ing = json.loads(p.stdout)
            self.assertEqual(ing["ingested_rows"], 80)

            p = run_py(DUCKDB_LAB, "metrics", "--db", str(db), "--code", "hk00700", "--ktype", "day", "--window", "60")
            self.assertEqual(p.returncode, 0, p.stderr)
            met = json.loads(p.stdout)
            self.assertEqual(met["bars_total"], 80)
            self.assertIsNotNone(met["sma20"])
            self.assertIsNotNone(met["rsi14"])
            self.assertIsNotNone(met["atr14"])

            p = run_py(DUCKDB_LAB, "backtest-sma", "--db", str(db), "--code", "hk00700", "--fast", "5", "--slow", "20", "--fee-bps", "15", "--slippage-bps", "5")
            self.assertEqual(p.returncode, 0, p.stderr)
            bt = json.loads(p.stdout)
            self.assertIn("total_return_pct", bt["in_sample"])
            self.assertIn("passed_benchmark", bt["out_of_sample"])

            # Currency-isolated portfolio review across HKD and USD + drawdown tracking.
            assets_hkd = tmp / "assets_hkd.json"
            assets_usd = tmp / "assets_usd.json"
            holdings = tmp / "holdings.json"
            assets_hkd.write_text(json.dumps({"code": 0, "data": {"summary": {"currency": "HKD", "ledgerBalance": "60000.00", "cashPurchasingPower": "60000.00"}}}), encoding="utf-8")
            assets_usd.write_text(json.dumps({"code": 0, "data": {"summary": {"currency": "USD", "ledgerBalance": "80000.00", "cashPurchasingPower": "80000.00"}}}), encoding="utf-8")
            holdings.write_text(json.dumps({
                "code": 0,
                "data": {
                    "list": [
                        {"marketCode": "hk", "stockCode": "00700", "symbol": "hk00700", "currency": "HKD", "quantity": "100", "quantityAvail": "100", "price": "400.00", "avgCost": "380.00", "closePrice": "395.00"},
                        {"marketCode": "us", "stockCode": "AAPL", "symbol": "usAAPL", "currency": "USD", "quantity": "100", "quantityAvail": "100", "price": "200.00", "avgCost": "190.00", "closePrice": "205.00"},
                    ]
                },
            }), encoding="utf-8")

            p = run_py(DUCKDB_LAB, "portfolio-review", "--assets", str(assets_hkd), "--assets", str(assets_usd), "--holdings", str(holdings), "--db", str(db), "--snapshot-date", "2026-12-28")
            self.assertEqual(p.returncode, 0, p.stderr)
            rev = json.loads(p.stdout)
            self.assertEqual(rev["currencies"]["HKD"]["total_equity"], "100000.00")
            self.assertEqual(rev["currencies"]["HKD"]["cash_weight_pct"], 60.0)
            self.assertEqual(rev["currencies"]["USD"]["total_equity"], "100000.00")
            self.assertEqual(rev["currencies"]["USD"]["total_day_pnl"], "-500.00")

    def test_verify_advice_pass_and_guardrails(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            accounts = tmp / "accounts.json"
            assets_usd = tmp / "assets_usd.json"
            holdings = tmp / "holdings.json"
            quote = tmp / "quote.json"

            accounts.write_text(json.dumps({
                "code": 0,
                "data": {"subAccounts": [
                    {"subAccountId": "SIM-001", "subAccountType": 2},
                    {"subAccountId": "LIVE-001", "subAccountType": 0},
                ]},
            }), encoding="utf-8")
            assets_usd.write_text(json.dumps({
                "code": 0,
                "data": {"summary": {"currency": "USD", "ledgerBalance": "80000.00", "cashPurchasingPower": "0", "maxPurchasingPower": "80000.00"}},
            }), encoding="utf-8")
            holdings.write_text(json.dumps({
                "code": 0,
                "data": {"list": [
                    {"marketCode": "us", "stockCode": "MSFT", "symbol": "usMSFT", "currency": "USD", "quantity": "50", "quantityAvail": "50", "price": "400.00"},
                ]},
            }), encoding="utf-8")
            quote.write_text(json.dumps({
                "code": 0,
                "data": {"quotes": [{"code": "usAAPL", "last": "200.00"}, {"code": "usTSLA", "last": "250.00"}]},
            }), encoding="utf-8")

            def run_proposal(prop: dict) -> tuple[int, dict]:
                pf = tmp / "proposal.json"
                pf.write_text(json.dumps(prop), encoding="utf-8")
                p = run_py(
                    VERIFY_ADVICE,
                    "--proposal", str(pf),
                    "--accounts", str(accounts),
                    "--assets", str(assets_usd),
                    "--holdings", str(holdings),
                    "--quote", str(quote),
                )
                return p.returncode, json.loads(p.stdout)

            base_mandate = {
                "allowed_markets": ["hk", "us"],
                "allow_options": False,
                "max_single_weight_pct": 20.0,
                "min_cash_weight_pct": 15.0,
                "blacklist": ["usTSLA"],
            }

            # 1. Valid US regular limit order with extended-hours time_in_force=2 (product_type=6, 15% post weight, 65% cash).
            rc, res = run_proposal({
                "sub_account_id": "SIM-001",
                "sub_account_type": 2,
                "mandate": {**base_mandate, "max_drawdown_pct": 20.0},
                "orders": [{
                    "market_code": "us", "stock_code": "AAPL", "currency": "USD",
                    "direction": 1, "order_type": 3, "product_type": 6, "time_in_force": 2,
                    "quantity": "75", "price": "200.00",
                }],
            })
            self.assertEqual(rc, 0, res)
            self.assertTrue(res["passed"])
            self.assertTrue(res["verification_digest"].startswith("sha256:"))
            self.assertEqual(res["post_trade_summary"]["USD"]["post_position_weights_pct"]["usAAPL"], 15.0)

            # 1b. Overnight time_in_force=4 and min_cash_weight_pct=0 (full investment allowed, not overridden to 15%).
            rc, res = run_proposal({
                "sub_account_id": "SIM-001",
                "sub_account_type": 2,
                "mandate": {
                    "allowed_markets": ["hk", "us"],
                    "allow_options": False,
                    "max_single_weight_pct": 85.0,
                    "min_cash_weight_pct": 0.0,
                    "blacklist": [],
                },
                "orders": [{
                    "market_code": "us", "stock_code": "AAPL", "currency": "USD",
                    "direction": 1, "order_type": 3, "product_type": 6, "time_in_force": 4,
                    "quantity": "400", "price": "200.00",
                }],
            })
            self.assertEqual(rc, 0, res)
            self.assertEqual(res["post_trade_summary"]["USD"]["post_cash_weight_pct"], 0.0)

            # 1c. Invalid product_type=1 and invalid time_in_force=99 are caught before hitting Fosun gateway.
            rc, res = run_proposal({
                "sub_account_id": "SIM-001",
                "sub_account_type": 2,
                "mandate": base_mandate,
                "orders": [{
                    "market_code": "us", "stock_code": "AAPL", "currency": "USD",
                    "direction": 1, "order_type": 3, "product_type": 1, "time_in_force": 99,
                    "quantity": "10", "price": "200.00",
                }],
            })
            self.assertEqual(rc, 2)
            codes = {v["code"] for v in res["violations"]}
            self.assertIn("INVALID_PRODUCT_TYPE", codes)
            self.assertIn("INVALID_TIME_IN_FORCE", codes)

            # 2. Invalid US limit order_type=1 + blacklisted + options + quote deviation.
            rc, res = run_proposal({
                "sub_account_id": "LIVE-001",
                "sub_account_type": 2,
                "mandate": base_mandate,
                "orders": [{
                    "market_code": "us", "stock_code": "TSLA", "currency": "USD",
                    "direction": 1, "order_type": 1, "product_type": 15, "quantity": "150", "price": "500.00",
                }],
            })
            self.assertEqual(rc, 2)
            codes = {v["code"] for v in res["violations"]}
            self.assertTrue({
                "ACCOUNT_TYPE_MISMATCH",
                "OPTIONS_FORBIDDEN",
                "BLACKLISTED_SYMBOL",
                "US_INVALID_ORDER_TYPE_1",
                "PRICE_DEVIATES_FROM_QUOTE",
                "EXCEEDS_MAX_SINGLE_WEIGHT",
                "BELOW_MIN_CASH_WEIGHT",
            }.issubset(codes), codes)

            # 3. Exceeds buying power & insufficient sell quantity.
            rc, res = run_proposal({
                "sub_account_id": "SIM-001",
                "sub_account_type": 2,
                "mandate": base_mandate,
                "orders": [
                    {"market_code": "us", "stock_code": "AAPL", "currency": "USD", "direction": 1, "order_type": 3, "quantity": "500", "price": "200.00"},
                    {"market_code": "us", "stock_code": "MSFT", "currency": "USD", "direction": 2, "order_type": 3, "quantity": "60", "price": "400.00"},
                ],
            })
            self.assertEqual(rc, 2)
            codes = {v["code"] for v in res["violations"]}
            self.assertIn("EXCEEDS_BUYING_POWER", codes)
            self.assertIn("INSUFFICIENT_SELLABLE_QUANTITY", codes)


if __name__ == "__main__":
    unittest.main()
