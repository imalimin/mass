#!/usr/bin/env python3
"""Deterministic pre-delivery / pre-order mandate and parameter validator.

Pure Python 3 standard library. Validates proposal.json against live afinn-fosun
accounts, per-currency assets, holdings, and optional quote snapshots before an
advisory proposal is surfaced to the user.
"""
import argparse
import hashlib
import json
import sys
from decimal import Decimal, InvalidOperation
from pathlib import Path
from typing import Any

MARKET_CURRENCY = {
    "hk": "HKD",
    "us": "USD",
    "sh": "CNH",
    "sz": "CNH",
}

MARKET_PRODUCT_TYPE = {
    "hk": 5,
    "us": 6,
    "sh": 7,
    "sz": 7,
}

VALID_TIME_IN_FORCE = {0, 2, 4}

LIMIT_ORDER_TYPES = {1, 3, 4, 5, 6, 31, 32}
VALID_ORDER_TYPES = {1, 2, 3, 4, 5, 6, 9, 31, 32, 33, 35}


def to_decimal(val: Any) -> Decimal | None:
    if val is None or val == "":
        return None
    try:
        return Decimal(str(val).strip())
    except (InvalidOperation, ValueError):
        return None


def pick(obj: dict[str, Any], *keys: str) -> Any:
    for k in keys:
        if k in obj and obj[k] is not None and obj[k] != "":
            return obj[k]
    return None


def normalize_symbol(market_code: str, stock_code: str) -> str:
    m = market_code.strip().lower()
    s = stock_code.strip()
    if m == "hk" and s.isdigit():
        s = s.zfill(5)
    elif m == "us":
        s = s.upper()
    return f"{m}{s}"


def symbol_variants(market_code: str, stock_code: str, raw_symbol: str = "") -> set[str]:
    m = market_code.strip().lower()
    s = stock_code.strip()
    norm = normalize_symbol(m, s)
    variants = {
        norm.lower(),
        s.lower(),
        f"{s}.{m}".lower(),
        f"{m}.{s}".lower(),
    }
    if raw_symbol:
        variants.add(raw_symbol.strip().lower())
    return variants


def load_json(path: str) -> Any:
    return json.loads(Path(path).read_text(encoding="utf-8"))


def parse_accounts(path: str | None) -> dict[str, dict[str, Any]]:
    if not path:
        return {}
    raw = load_json(path)
    data = raw.get("data", raw) if isinstance(raw, dict) else {}
    subs = []
    if isinstance(data, dict):
        subs = data.get("subAccounts") or data.get("sub_accounts") or data.get("list") or []
    elif isinstance(data, list):
        subs = data
    out: dict[str, dict[str, Any]] = {}
    for item in subs:
        if not isinstance(item, dict):
            continue
        sid = str(pick(item, "subAccountId", "sub_account_id", "id") or "").strip()
        if sid:
            out[sid] = item
    return out


def parse_assets(paths: list[str]) -> dict[str, dict[str, Decimal]]:
    by_ccy: dict[str, dict[str, Decimal]] = {}

    def record(ccy: str, item: dict[str, Any]) -> None:
        c = ccy.upper()
        ledger = to_decimal(pick(item, "ledgerBalance", "cashBalance", "cash", "availableCash")) or Decimal("0")
        mpp = to_decimal(pick(item, "maxPurchasingPower", "buyingPower"))
        if mpp is None:
            mpp = ledger
        entry = by_ccy.setdefault(c, {})
        entry["ledger_balance"] = ledger
        entry["max_purchasing_power"] = mpp

    for p in paths:
        raw = load_json(p)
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


def parse_holdings(path: str | None) -> list[dict[str, Any]]:
    if not path:
        return []
    raw = load_json(path)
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


def parse_quotes(path: str | None) -> dict[str, Decimal]:
    """Map lower-cased symbol variants -> latest price Decimal."""
    if not path:
        return {}
    raw = load_json(path)
    items: list[dict[str, Any]] = []
    if isinstance(raw, list):
        items = [x for x in raw if isinstance(x, dict)]
    elif isinstance(raw, dict):
        data = raw.get("data", raw)
        if isinstance(data, list):
            items = [x for x in data if isinstance(x, dict)]
        elif isinstance(data, dict):
            for key in ("quotes", "list", "items", "data"):
                if isinstance(data.get(key), list):
                    items = [x for x in data[key] if isinstance(x, dict)]
                    break
            if not items and pick(data, "code", "symbol", "stockCode"):
                items = [data]

    prices: dict[str, Decimal] = {}
    for item in items:
        p = to_decimal(pick(item, "last", "lastPrice", "last_price", "price", "close", "closePrice"))
        if p is None or p <= 0:
            continue
        sym = str(pick(item, "code", "symbol") or "").strip()
        mc = str(pick(item, "marketCode", "market_code") or "").strip()
        sc = str(pick(item, "stockCode", "stock_code") or "").strip()
        if sym:
            prices[sym.lower()] = p
            if "." in sym:
                left, right = sym.split(".", 1)
                prices[f"{right}{left}".lower()] = p
                prices[left.lower()] = p
        if mc and sc:
            for v in symbol_variants(mc, sc, sym):
                prices[v] = p
    return prices


def validate_proposal(
    proposal: dict[str, Any],
    accounts: dict[str, dict[str, Any]],
    assets: dict[str, dict[str, Decimal]],
    holdings: list[dict[str, Any]],
    quotes: dict[str, Decimal],
    max_quote_dev_pct: Decimal,
) -> dict[str, Any]:
    violations: list[dict[str, Any]] = []

    def add_violation(code: str, message: str, order_index: int | None = None) -> None:
        v: dict[str, Any] = {"code": code, "message": message}
        if order_index is not None:
            v["order_index"] = order_index
        violations.append(v)

    sub_id = str(proposal.get("sub_account_id") or "").strip()
    sub_type = proposal.get("sub_account_type")
    if not sub_id:
        add_violation("MISSING_ACCOUNT", "proposal.sub_account_id is required")
    if sub_type not in (0, 1, 2):
        add_violation("INVALID_ACCOUNT_TYPE", f"proposal.sub_account_type must be 0, 1, or 2; got {sub_type!r}")
    elif accounts:
        acct = accounts.get(sub_id)
        if acct is None:
            add_violation("UNKNOWN_ACCOUNT", f"sub_account_id {sub_id!r} not found in fosun accounts snapshot")
        else:
            actual_type = pick(acct, "subAccountType", "sub_account_type")
            if actual_type is not None and int(actual_type) != int(sub_type):
                add_violation(
                    "ACCOUNT_TYPE_MISMATCH",
                    f"sub_account_id {sub_id!r} has subAccountType={actual_type}, proposal declared {sub_type}",
                )

    mandate = proposal.get("mandate") or {}
    allowed_markets = {str(m).strip().lower() for m in mandate.get("allowed_markets", ["hk", "us"])}
    allow_options = bool(mandate.get("allow_options", False))
    max_single_weight = to_decimal(mandate.get("max_single_weight_pct"))
    if max_single_weight is None:
        max_single_weight = Decimal("20")
    min_cash_weight = to_decimal(mandate.get("min_cash_weight_pct"))
    if min_cash_weight is None:
        min_cash_weight = Decimal("15")
    blacklist = {str(b).strip().lower() for b in mandate.get("blacklist", []) if str(b).strip()}

    orders = proposal.get("orders")
    if not isinstance(orders, list) or not orders:
        add_violation("EMPTY_ORDERS", "proposal.orders must be a non-empty list")
        orders = []

    # Build current holdings state per currency and normalized symbol.
    # state[ccy][norm_sym] = {"qty": Decimal, "avail": Decimal, "price": Decimal | None}
    cur_positions: dict[str, dict[str, dict[str, Any]]] = {}
    for h in holdings:
        ccy = str(pick(h, "currency") or "").upper()
        mc = str(pick(h, "marketCode", "market_code") or "").lower()
        sc = str(pick(h, "stockCode", "stock_code") or "")
        if not ccy or not mc or not sc:
            continue
        norm = normalize_symbol(mc, sc)
        qty = to_decimal(pick(h, "quantity", "qty")) or Decimal("0")
        avail = to_decimal(pick(h, "quantityAvail", "quantity_avail"))
        if avail is None:
            avail = qty
        price = to_decimal(pick(h, "price", "lastPrice", "closePrice"))
        cur_positions.setdefault(ccy, {})[norm] = {
            "qty": qty,
            "avail": avail,
            "price": price,
            "variants": symbol_variants(mc, sc, str(pick(h, "symbol") or "")),
        }

    # Track per-currency simulated deltas.
    buy_notional_by_ccy: dict[str, Decimal] = {}
    sell_notional_by_ccy: dict[str, Decimal] = {}
    bought_syms_by_ccy: dict[str, set[str]] = {}
    # Clone quantities for post-trade simulation.
    sim_positions: dict[str, dict[str, dict[str, Any]]] = {
        ccy: {sym: dict(pos) for sym, pos in syms.items()}
        for ccy, syms in cur_positions.items()
    }

    for idx, order in enumerate(orders):
        if not isinstance(order, dict):
            add_violation("INVALID_ORDER", "order must be an object", idx)
            continue
        mc = str(order.get("market_code") or "").strip().lower()
        sc = str(order.get("stock_code") or "").strip()
        ccy = str(order.get("currency") or "").strip().upper()
        direction = order.get("direction")
        order_type = order.get("order_type")
        expected_pt = MARKET_PRODUCT_TYPE.get(mc)
        raw_pt = order.get("product_type")
        product_type = expected_pt if raw_pt is None else raw_pt
        time_in_force = order.get("time_in_force")
        qty = to_decimal(order.get("quantity"))
        price = to_decimal(order.get("price"))

        if mc not in allowed_markets:
            add_violation("MARKET_NOT_ALLOWED", f"market_code {mc!r} is not in allowed_markets {sorted(allowed_markets)}", idx)
        expected_ccy = MARKET_CURRENCY.get(mc)
        if expected_ccy and ccy != expected_ccy:
            add_violation("CURRENCY_MARKET_MISMATCH", f"market {mc!r} requires currency {expected_ccy}, got {ccy!r}", idx)
        if not sc:
            add_violation("MISSING_STOCK_CODE", "stock_code is required", idx)

        if product_type == 15:
            if sub_type == 2 or not allow_options:
                add_violation("OPTIONS_FORBIDDEN", "options (product_type=15) are forbidden in sim mode or current mandate", idx)
        elif expected_pt is not None and product_type != expected_pt:
            add_violation(
                "INVALID_PRODUCT_TYPE",
                f"market {mc!r} stock order requires product_type={expected_pt} (5=hk, 6=us, 7=a-share, 15=option), got {product_type!r}",
                idx,
            )

        if time_in_force is not None and time_in_force not in VALID_TIME_IN_FORCE:
            add_violation(
                "INVALID_TIME_IN_FORCE",
                f"unsupported time_in_force {time_in_force!r}; expected one of 0 (day), 2 (us pre/post), 4 (overnight)",
                idx,
            )

        variants = symbol_variants(mc, sc) if (mc and sc) else set()
        if variants & blacklist:
            add_violation("BLACKLISTED_SYMBOL", f"symbol {mc}{sc} is in mandate blacklist", idx)

        if direction not in (1, 2):
            add_violation("INVALID_DIRECTION", f"direction must be 1 (buy) or 2 (sell); got {direction!r}", idx)
        if order_type not in VALID_ORDER_TYPES:
            add_violation("INVALID_ORDER_TYPE", f"unsupported order_type {order_type!r}", idx)
        if mc == "us" and order_type == 1:
            add_violation(
                "US_INVALID_ORDER_TYPE_1",
                "US regular limit order must use order_type=3 (order_type=1 is auction limit and invalid for US)",
                idx,
            )

        if qty is None or qty <= 0:
            add_violation("INVALID_QUANTITY", f"quantity must be a positive decimal string, got {order.get('quantity')!r}", idx)
        if order_type in LIMIT_ORDER_TYPES and (price is None or price <= 0):
            add_violation("MISSING_LIMIT_PRICE", f"order_type={order_type} requires a positive decimal price", idx)

        norm = normalize_symbol(mc, sc) if (mc and sc) else ""
        ref_price = price
        quote_price = next((quotes[v] for v in variants if v in quotes), None) if quotes else None
        if ref_price is None:
            ref_price = quote_price
            if ref_price is None and ccy in cur_positions and norm in cur_positions[ccy]:
                ref_price = cur_positions[ccy][norm].get("price")

        if price is not None and quote_price is not None and quote_price > 0:
            dev_pct = (abs(price - quote_price) / quote_price) * Decimal("100")
            if dev_pct > max_quote_dev_pct:
                add_violation(
                    "PRICE_DEVIATES_FROM_QUOTE",
                    f"proposed price {price} deviates {dev_pct:.2f}% from live quote {quote_price} (limit {max_quote_dev_pct}%)",
                    idx,
                )

        if ref_price is None or ref_price <= 0:
            add_violation("MISSING_REFERENCE_PRICE", f"cannot value order for {norm}: provide price or quote snapshot", idx)
            continue
        if qty is None or qty <= 0 or not ccy or not norm:
            continue

        notional = qty * ref_price
        pos_map = sim_positions.setdefault(ccy, {})
        pos = pos_map.setdefault(norm, {"qty": Decimal("0"), "avail": Decimal("0"), "price": ref_price})
        if pos.get("price") is None:
            pos["price"] = ref_price

        if direction == 1:
            buy_notional_by_ccy[ccy] = buy_notional_by_ccy.get(ccy, Decimal("0")) + notional
            bought_syms_by_ccy.setdefault(ccy, set()).add(norm)
            pos["qty"] = pos["qty"] + qty
        elif direction == 2:
            if qty > pos["avail"]:
                add_violation(
                    "INSUFFICIENT_SELLABLE_QUANTITY",
                    f"sell quantity {qty} exceeds available holding {pos['avail']} for {norm}",
                    idx,
                )
            sell_notional_by_ccy[ccy] = sell_notional_by_ccy.get(ccy, Decimal("0")) + notional
            pos["qty"] = max(Decimal("0"), pos["qty"] - qty)
            pos["avail"] = max(Decimal("0"), pos["avail"] - qty)

    # Per-currency buying power, cash floor, and single-position concentration checks.
    post_trade_summary: dict[str, Any] = {}
    affected_ccys = sorted(set(buy_notional_by_ccy.keys()) | set(sell_notional_by_ccy.keys()))
    for ccy in affected_ccys:
        buy_notional = buy_notional_by_ccy.get(ccy, Decimal("0"))
        sell_notional = sell_notional_by_ccy.get(ccy, Decimal("0"))
        asset = assets.get(ccy)
        if asset is None:
            add_violation("MISSING_CURRENCY_ASSETS", f"missing fosun assets snapshot for currency {ccy}")
            continue

        cash = asset["ledger_balance"]
        mpp = asset["max_purchasing_power"]
        if buy_notional > mpp:
            add_violation(
                "EXCEEDS_BUYING_POWER",
                f"{ccy} buy notional {buy_notional:.2f} exceeds maxPurchasingPower {mpp:.2f}",
            )

        post_cash = cash - buy_notional + sell_notional
        pos_map = sim_positions.get(ccy, {})
        post_holdings_val = Decimal("0")
        pos_values: dict[str, Decimal] = {}
        for sym, pos in pos_map.items():
            if pos["qty"] <= 0:
                continue
            p = pos.get("price")
            if p is None or p <= 0:
                add_violation("MISSING_HOLDING_PRICE", f"holding {sym} ({ccy}) missing price for weight calculation")
                continue
            mv = pos["qty"] * p
            pos_values[sym] = mv
            post_holdings_val += mv

        post_equity = post_cash + post_holdings_val
        if post_equity <= 0:
            add_violation("NON_POSITIVE_EQUITY", f"{ccy} post-trade equity is non-positive ({post_equity:.2f})")
            continue

        post_cash_pct = (post_cash / post_equity) * Decimal("100")
        if buy_notional > 0 and post_cash_pct < min_cash_weight:
            add_violation(
                "BELOW_MIN_CASH_WEIGHT",
                f"{ccy} post-trade cash weight {post_cash_pct:.2f}% is below mandate floor {min_cash_weight:.2f}%",
            )

        weights_pct: dict[str, float] = {}
        bought_syms = bought_syms_by_ccy.get(ccy, set())
        for sym, mv in sorted(pos_values.items()):
            w_pct = (mv / post_equity) * Decimal("100")
            weights_pct[sym] = round(float(w_pct), 2)
            if sym in bought_syms and w_pct > max_single_weight:
                add_violation(
                    "EXCEEDS_MAX_SINGLE_WEIGHT",
                    f"{sym} ({ccy}) post-trade weight {w_pct:.2f}% exceeds mandate cap {max_single_weight:.2f}%",
                )

        post_trade_summary[ccy] = {
            "currency": ccy,
            "buy_notional": f"{buy_notional:.2f}",
            "sell_notional": f"{sell_notional:.2f}",
            "available_buying_power": f"{mpp:.2f}",
            "post_cash": f"{post_cash:.2f}",
            "post_holdings_value": f"{post_holdings_val:.2f}",
            "post_total_equity": f"{post_equity:.2f}",
            "post_cash_weight_pct": round(float(post_cash_pct), 2),
            "post_position_weights_pct": weights_pct,
        }

    passed = len(violations) == 0
    digest_payload = json.dumps(
        {
            "passed": passed,
            "sub_account_id": sub_id,
            "sub_account_type": sub_type,
            "orders": orders,
            "post_trade_summary": post_trade_summary,
        },
        sort_keys=True,
        ensure_ascii=False,
        separators=(",", ":"),
    ).encode("utf-8")
    digest = hashlib.sha256(digest_payload).hexdigest()[:24]

    return {
        "passed": passed,
        "verification_digest": f"sha256:{digest}",
        "violation_count": len(violations),
        "violations": violations,
        "post_trade_summary": post_trade_summary,
    }


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(description="Deterministic pre-delivery mandate & order validator")
    parser.add_argument("--proposal", required=True, help="Path to proposal.json")
    parser.add_argument("--accounts", help="Path to fosun.py accounts JSON")
    parser.add_argument("--assets", action="append", default=[], help="Path to fosun.py assets JSON (repeatable)")
    parser.add_argument("--holdings", help="Path to fosun.py holdings JSON")
    parser.add_argument("--quote", help="Optional path to fosun.py quote JSON")
    parser.add_argument("--max-quote-deviation-pct", type=str, default="15.0")
    args = parser.parse_args(argv)

    proposal = load_json(args.proposal)
    accounts = parse_accounts(args.accounts)
    assets = parse_assets(args.assets)
    holdings = parse_holdings(args.holdings)
    quotes = parse_quotes(args.quote)
    max_dev = to_decimal(args.max_quote_deviation_pct) or Decimal("15.0")

    result = validate_proposal(proposal, accounts, assets, holdings, quotes, max_dev)
    print(json.dumps(result, ensure_ascii=False, indent=2))
    return 0 if result["passed"] else 2


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
