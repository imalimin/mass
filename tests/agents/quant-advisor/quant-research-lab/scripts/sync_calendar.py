#!/usr/bin/env python3
"""HK/US trading calendar generator & checker.

Uses `exchange_calendars` (XHKG / XNYS / XNAS) when available, and gracefully
falls back to a deterministic Python stdlib holiday schedule when optional
third-party packages are not installed.
"""
import argparse
import datetime as dt
import json
import sys
from pathlib import Path
from zoneinfo import ZoneInfo

MARKET_META = {
    "HK": {"exchange": "XHKG", "timezone": "Asia/Hong_Kong"},
    "US": {"exchange": "XNYS", "timezone": "America/New_York"},
}


def fail(code: str, message: str) -> None:
    print(json.dumps({"code": code, "message": message}, ensure_ascii=False), file=sys.stderr)
    raise SystemExit(1)


def _easter_sunday(year: int) -> dt.date:
    """Anonymous Gregorian algorithm for Easter Sunday."""
    a = year % 19
    b = year // 100
    c = year % 100
    d = b // 4
    e = b % 4
    f = (b + 8) // 25
    g = (b - f + 1) // 3
    h = (19 * a + b - d - g + 15) % 30
    i = c // 4
    k = c % 4
    l = (32 + 2 * e + 2 * i - h - k) % 7
    m = (a + 11 * h + 22 * l) // 451
    month = (h + l - 7 * m + 114) // 31
    day = ((h + l - 7 * m + 114) % 31) + 1
    return dt.date(year, month, day)


def _nth_weekday(year: int, month: int, weekday: int, n: int) -> dt.date:
    first = dt.date(year, month, 1)
    offset = (weekday - first.weekday()) % 7
    return first + dt.timedelta(days=offset + (n - 1) * 7)


def _last_weekday(year: int, month: int, weekday: int) -> dt.date:
    if month == 12:
        last = dt.date(year, 12, 31)
    else:
        last = dt.date(year, month + 1, 1) - dt.timedelta(days=1)
    offset = (last.weekday() - weekday) % 7
    return last - dt.timedelta(days=offset)


def _observed_us(d: dt.date) -> dt.date:
    if d.weekday() == 5:  # Saturday -> Friday
        return d - dt.timedelta(days=1)
    if d.weekday() == 6:  # Sunday -> Monday
        return d + dt.timedelta(days=1)
    return d


def _us_holidays_for_year(year: int) -> set[dt.date]:
    easter = _easter_sunday(year)
    holidays = {
        _observed_us(dt.date(year, 1, 1)),           # New Year's Day
        _nth_weekday(year, 1, 0, 3),                 # MLK Jr. Day (3rd Mon Jan)
        _nth_weekday(year, 2, 0, 3),                 # Presidents' Day (3rd Mon Feb)
        easter - dt.timedelta(days=2),               # Good Friday
        _last_weekday(year, 5, 0),                   # Memorial Day (Last Mon May)
        _observed_us(dt.date(year, 6, 19)),          # Juneteenth
        _observed_us(dt.date(year, 7, 4)),           # Independence Day
        _nth_weekday(year, 9, 0, 1),                 # Labor Day (1st Mon Sep)
        _nth_weekday(year, 11, 3, 4),                # Thanksgiving (4th Thu Nov)
        _observed_us(dt.date(year, 12, 25)),         # Christmas
    }
    return holidays


# Major statutory HKEX full-day holidays (2025-2027) for fallback mode when
# exchange_calendars is not installed.
_HK_FIXED_FALLBACK: dict[int, list[str]] = {
    2025: [
        "2025-01-01", "2025-01-29", "2025-01-30", "2025-01-31",
        "2025-04-04", "2025-04-18", "2025-04-21", "2025-05-01",
        "2025-05-05", "2025-07-01", "2025-10-01", "2025-10-07",
        "2025-10-29", "2025-12-25", "2025-12-26",
    ],
    2026: [
        "2026-01-01", "2026-02-17", "2026-02-18", "2026-02-19",
        "2026-04-03", "2026-04-06", "2026-04-07", "2026-05-01",
        "2026-05-25", "2026-06-19", "2026-07-01", "2026-09-26",
        "2026-10-01", "2026-10-19", "2026-12-25",
    ],
    2027: [
        "2027-01-01", "2027-02-08", "2027-02-09", "2027-03-26",
        "2027-03-29", "2027-04-05", "2027-05-01", "2027-05-13",
        "2027-06-09", "2027-07-01", "2027-09-16", "2027-10-01",
        "2027-10-08", "2027-12-27",
    ],
}


def _hk_holidays_for_year(year: int) -> set[dt.date]:
    if year in _HK_FIXED_FALLBACK:
        return {dt.date.fromisoformat(s) for s in _HK_FIXED_FALLBACK[year]}
    easter = _easter_sunday(year)
    return {
        dt.date(year, 1, 1),
        easter - dt.timedelta(days=2),
        easter + dt.timedelta(days=1),
        dt.date(year, 5, 1),
        dt.date(year, 7, 1),
        dt.date(year, 10, 1),
        dt.date(year, 12, 25),
        dt.date(year, 12, 26),
    }


def _generate_via_exchange_calendars(start: dt.date, end: dt.date) -> dict | None:
    try:
        import exchange_calendars as xcals  # type: ignore
    except Exception:
        return None
    markets = {}
    for code, meta in MARKET_META.items():
        cal = xcals.get_calendar(meta["exchange"])
        sessions = cal.sessions_in_range(start.isoformat(), end.isoformat())
        markets[code] = {
            "exchange": meta["exchange"],
            "timezone": meta["timezone"],
            "trading_days": [s.strftime("%Y-%m-%d") for s in sessions],
        }
    return {
        "source": "exchange_calendars",
        "generated_at": dt.datetime.now(dt.timezone.utc).isoformat(),
        "start_date": start.isoformat(),
        "end_date": end.isoformat(),
        "markets": markets,
    }


def _generate_fallback(start: dt.date, end: dt.date) -> dict:
    years = range(start.year, end.year + 1)
    hk_holidays: set[dt.date] = set()
    us_holidays: set[dt.date] = set()
    for y in years:
        hk_holidays |= _hk_holidays_for_year(y)
        us_holidays |= _us_holidays_for_year(y)

    holiday_map = {"HK": hk_holidays, "US": us_holidays}
    markets = {}
    for code, meta in MARKET_META.items():
        days = []
        cur = start
        hols = holiday_map[code]
        while cur <= end:
            if cur.weekday() < 5 and cur not in hols:
                days.append(cur.isoformat())
            cur += dt.timedelta(days=1)
        markets[code] = {
            "exchange": meta["exchange"],
            "timezone": meta["timezone"],
            "trading_days": days,
        }
    return {
        "source": "builtin_fallback",
        "note": "exchange_calendars not installed; generated using built-in HK/US holiday rules",
        "generated_at": dt.datetime.now(dt.timezone.utc).isoformat(),
        "start_date": start.isoformat(),
        "end_date": end.isoformat(),
        "markets": markets,
    }


def sync_calendar(output: Path, start: dt.date, end: dt.date) -> dict:
    payload = _generate_via_exchange_calendars(start, end) or _generate_fallback(start, end)
    output.parent.mkdir(parents=True, exist_ok=True)
    output.write_text(json.dumps(payload, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    return payload


def cmd_sync(args: argparse.Namespace) -> dict:
    today = dt.date.today()
    start = dt.date.fromisoformat(args.start) if args.start else today - dt.timedelta(days=30)
    end = dt.date.fromisoformat(args.end) if args.end else today + dt.timedelta(days=365)
    if end < start:
        fail("INVALID_RANGE", "end date must be >= start date")
    out_path = Path(args.output)
    payload = sync_calendar(out_path, start, end)
    return {
        "output": str(out_path),
        "source": payload["source"],
        "start_date": payload["start_date"],
        "end_date": payload["end_date"],
        "counts": {k: len(v["trading_days"]) for k, v in payload["markets"].items()},
    }


def cmd_check(args: argparse.Namespace) -> dict:
    market = args.market.upper()
    if market not in MARKET_META:
        fail("INVALID_MARKET", f"unsupported market {market!r}; expected HK or US")
    cal_path = Path(args.calendar)
    tz = ZoneInfo(MARKET_META[market]["timezone"])
    if args.date:
        target = dt.date.fromisoformat(args.date)
    else:
        target = dt.datetime.now(tz).date()

    if not cal_path.exists():
        if args.no_auto_sync:
            fail("CALENDAR_MISSING", f"calendar file not found: {cal_path}")
        payload = sync_calendar(cal_path, target - dt.timedelta(days=30), target + dt.timedelta(days=365))
    else:
        payload = json.loads(cal_path.read_text(encoding="utf-8"))
        start_d = dt.date.fromisoformat(payload["start_date"])
        end_d = dt.date.fromisoformat(payload["end_date"])
        if target < start_d or target > end_d:
            if args.no_auto_sync:
                fail("DATE_OUT_OF_RANGE", f"{target} outside calendar [{start_d}, {end_d}]")
            payload = sync_calendar(
                cal_path,
                min(start_d, target - dt.timedelta(days=30)),
                max(end_d, target + dt.timedelta(days=365)),
            )

    mdata = payload["markets"][market]
    days: list[str] = mdata["trading_days"]
    target_s = target.isoformat()
    is_open = target_s in set(days)
    prev_day = next((d for d in reversed(days) if d < target_s), None)
    next_day = next((d for d in days if d > target_s), None)
    return {
        "market": market,
        "exchange": mdata["exchange"],
        "timezone": mdata["timezone"],
        "date": target_s,
        "is_trading_day": is_open,
        "prev_trading_day": prev_day,
        "next_trading_day": next_day,
        "source": payload.get("source", "unknown"),
    }


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(description="HK/US trading calendar sync and check utility")
    sub = parser.add_subparsers(dest="command", required=True)

    p_sync = sub.add_parser("sync", help="Generate or refresh trading calendar JSON")
    p_sync.add_argument("--output", default="market/calendar.json", help="Output JSON path")
    p_sync.add_argument("--start", help="Start date YYYY-MM-DD (default: today - 30d)")
    p_sync.add_argument("--end", help="End date YYYY-MM-DD (default: today + 365d)")

    p_check = sub.add_parser("check", help="Check whether a date is a trading day for HK or US")
    p_check.add_argument("--market", required=True, choices=["HK", "US", "hk", "us"])
    p_check.add_argument("--date", help="Date YYYY-MM-DD (default: today in market timezone)")
    p_check.add_argument("--calendar", default="market/calendar.json", help="Calendar JSON path")
    p_check.add_argument("--no-auto-sync", action="store_true", help="Fail instead of auto-creating missing calendar")

    args = parser.parse_args(argv)
    result = cmd_sync(args) if args.command == "sync" else cmd_check(args)
    print(json.dumps(result, ensure_ascii=False, indent=2))
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
