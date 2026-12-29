#!/usr/bin/env python3
"""复星 HTTP 网关客户端，仅依赖 Python 标准库。"""
import argparse
import getpass
import hashlib
import http.client
import json
import os
import sys
import tempfile
from pathlib import Path
import urllib.error
import urllib.parse
import urllib.request
from typing import NamedTuple


class Command(NamedTuple):
    method: str
    path: str
    summary: str
    required: str = ""
    optional: str = ""
    write: bool = False


GATEWAY_URL = "https://fosun.afinn.cn"
CREDENTIALS_SUBDIR = Path(".config") / "afinn-fosun"
KLINE = "start_time end_time time num suspension"
REF = "client_id product_type"
TERMS = (REF + " price trig_price tail_type tail_amount tail_pct spread"
         " profit_trig_price profit_quantity stop_loss_trig_price stop_loss_quantity")
CONTRACT = "time_in_force expiry strike right"
ORDER = "/trade/orders/{order_id}"

COMMANDS = {
    "accounts": Command("GET", "/accounts", "账户列表"),
    "assets": Command("GET", "/portfolio/assets", "资产汇总", optional="sub_account_id client_id currency"),
    "holdings": Command("GET", "/portfolio/holdings", "持仓", optional=(
        "sub_account_id client_id start count product_types currencies symbols"
        " use_us_pre use_us_post use_us_night sub_account_class")),
    "interest": Command("GET", "/portfolio/interest", "每日利息",
                        optional="sub_account_id client_id currency from_date to_date"),
    "cash-flows": Command("GET", "/trade/cash-flows", "资金流水", "sub_account_id",
                          "trade_date_from trade_date_to flow_type business_type date sub_account_class"),
    "quote": Command("POST", "/market/quote", "批量报价", "codes", "fields"),
    "kline": Command("GET", "/market/kline", "K 线", "code ktype", KLINE + " delay right"),
    "minute": Command("GET", "/market/minute", "分时", "code", "count"),
    "orderbook": Command("GET", "/market/orderbook", "盘口", "code", "count"),
    "tick": Command("GET", "/market/tick", "逐笔成交", "code", "count id ts"),
    "brokers": Command("GET", "/market/brokers", "经纪商队列", "code"),
    "option quote": Command("POST", "/option/quote", "期权报价", "codes", "fields"),
    "option kline": Command("GET", "/option/kline", "期权 K 线", "code ktype", KLINE + " interval"),
    "option minute": Command("GET", "/option/minute", "期权多日分时", "code", "num"),
    "option orderbook": Command("GET", "/option/orderbook", "期权盘口", "code"),
    "option tick": Command("GET", "/option/tick", "期权逐笔成交", "code", "count id"),
    "bid-ask": Command("GET", "/trade/bid-ask", "买卖信息", "sub_account_id stock_code",
                       f"{REF} market_code order_type direction quantity price {CONTRACT}"),
    "orders": Command("GET", "/trade/orders", "订单列表", "sub_account_id",
                      "start count stock_code status_arr from_date to_date direction market sort client_id show_type"),
    "order detail": Command("GET", ORDER, "订单详情", "sub_account_id order_id", REF),
    "order create": Command("POST", "/trade/orders", "下单",
                            "sub_account_id stock_code market_code currency direction order_type quantity",
                            f"{TERMS} {CONTRACT} exp_type short_sell_type", write=True),
    "order modify": Command("PATCH", ORDER, "改单", "sub_account_id order_id modify_type",
                            TERMS + " quantity", write=True),
    "order cancel": Command("DELETE", ORDER, "撤单", "sub_account_id order_id", REF, write=True),
    "sim create": Command("POST", "/accounts/sim", "创建模拟账户", write=True),
    "sim reset": Command("POST", "/accounts/sim/reset", "重置模拟账户", "sub_account_id", write=True),
}
ALIASES = {"sub_account_id": "account", "order_id": "id", "from_date": "from", "to_date": "to",
           "trade_date_from": "from", "trade_date_to": "to"}
LISTS = {"codes", "fields", "product_types", "currencies", "symbols", "business_type", "status_arr", "market"}
INTEGERS = {"client_id", "product_type", "direction", "order_type", "time_in_force",
            "exp_type", "tail_type", "modify_type"}


def fail(code, message):
    print(json.dumps({"code": code, "message": message}, ensure_ascii=False), file=sys.stderr)
    raise SystemExit(2 if code == "ARGUMENT" else 1)


class Parser(argparse.ArgumentParser):
    def error(self, message):
        fail("ARGUMENT", message)


def absolute_directory(value):
    path = Path(value)
    if not path.is_absolute():
        raise argparse.ArgumentTypeError("请提供凭证目录的绝对路径")
    return path


def parse(argv):
    root = Parser(description=__doc__)
    root.add_argument("--credentials-dir", type=absolute_directory, metavar="ABS_DIR",
                      help="凭证目录的绝对路径，置于子命令之前")
    commands = root.add_subparsers(required=True)
    auth = commands.add_parser("auth", help="登录、状态与注销")
    actions = auth.add_subparsers(dest="action", required=True)
    for action, label in (("login", "开始验证并登录"), ("send-code", "获取登录验证方式"),
                          ("verify", "从终端或标准输入读取验证码"), ("status", "验证令牌"),
                          ("logout", "撤销本次登录的令牌")):
        parser = actions.add_parser(action, help=label, allow_abbrev=False)
        parser.add_argument("--scope", choices=("read", "trade"), default="read",
                            help="read 只读（默认），trade 交易写入")
    auth.set_defaults(command=None)
    groups = {}
    for name, cmd in COMMANDS.items():
        parent = commands
        if " " in name:
            group, name = name.split()
            if group not in groups:
                labels = {"order": "订单详情与交易", "sim": "模拟账户", "option": "期权行情"}
                groups[group] = commands.add_parser(group, help=labels[group]).add_subparsers(required=True)
            parent = groups[group]
        parser = parent.add_parser(name, help=cmd.summary, description=cmd.summary,
                                   allow_abbrev=False, argument_default=argparse.SUPPRESS)
        parser.set_defaults(command=cmd)
        required = cmd.required.split()
        for key in required + cmd.optional.split():
            flag = "--" + ALIASES.get(key, key).replace("_", "-")
            options = {}
            if key in LISTS:
                options.update(type=lambda s: [v.strip() for v in s.split(",")], help="多个值用逗号分隔")
            elif key in INTEGERS:
                options.update(type=int)
            elif key.startswith("use_us_") or key == "delay":
                options.update(choices=["true", "false"])
            parser.add_argument(flag, dest=key, required=key in required, **options)
        if cmd.write:
            parser.add_argument("--confirm", action="store_true", required=True, help="确认发起本次写操作")
    params = vars(root.parse_args(argv))
    params.pop("confirm", None)
    return params.pop("command"), params


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def local_file(base, scope, *, credentials_dir=None):
    if credentials_dir is None:
        try:
            parent = Path.home()
        except RuntimeError:
            parent = Path.cwd()
        credentials_dir = parent / CREDENTIALS_SUBDIR
    key = hashlib.sha256(base.encode()).hexdigest()
    return credentials_dir / key / f"{scope}.json"


def save(path, value):
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    # NamedTemporaryFile creates a private file (0600 on POSIX).
    with tempfile.NamedTemporaryFile("w", dir=path.parent, delete=False) as file:
        try:
            json.dump(value, file)
            file.close()
            os.replace(file.name, path)
        finally:
            Path(file.name).unlink(missing_ok=True)


def load(path):
    try:
        return json.loads(path.read_text())
    except FileNotFoundError:
        return None


def token_for(base, scope, credentials_dir=None):
    name = "AFINN_FOSUN_TRADE_TOKEN" if scope == "trade" else "AFINN_FOSUN_TOKEN"
    token = os.getenv(name, "").strip()
    if token:
        return token
    saved = load(local_file(base, scope, credentials_dir=credentials_dir))
    if not saved:
        fail("LOGIN_REQUIRED", f"请先执行 auth login --scope {scope}")
    return saved["token"]


def build_request(base, method, path, params, token):
    url = base + "/api/v1" + path
    if "order_id" in params:
        url = url.format(order_id=urllib.parse.quote(params.pop("order_id"), safe=""))
    headers = {"Accept": "application/json"}
    if token:
        headers["Authorization"] = "Bearer " + token
    body = None
    if method in ("GET", "DELETE"):
        if params:
            url += "?" + urllib.parse.urlencode(params, doseq=True)
    elif params:
        headers["Content-Type"] = "application/json"
        body = json.dumps(params).encode()
    return urllib.request.Request(url, data=body, headers=headers, method=method)


def call(base, method, path, params, token=None, write=False):
    try:
        request = build_request(base, method, path, params, token)
        try:
            timeout = 240 if write else 80
            response = urllib.request.build_opener(NoRedirect).open(request, timeout=timeout)
        except urllib.error.HTTPError as exc:
            response = exc
        with response:
            result = json.load(response)
            if not isinstance(result, dict) or "code" not in result:
                raise ValueError("无效响应")
            if response.status != 200 or result["code"] != 0:
                print(json.dumps(result, ensure_ascii=False), file=sys.stderr)
                raise SystemExit(1)
            return result
    except (OSError, ValueError, http.client.HTTPException):
        if write:
            fail("RESULT_UNKNOWN", "操作结果未知，请先查询核对，禁止自动重试")
        fail("TRANSPORT", "无法取得有效响应，请检查网关地址和连接")


def auth_command(base, action, scope, credentials_dir=None):
    if action == "status":
        return call(base, "GET", "/auth/status", {}, token_for(base, scope, credentials_dir))
    saved = local_file(base, scope, credentials_dir=credentials_dir)
    if action == "logout":
        token = token_for(base, scope, credentials_dir)
        result = call(base, "POST", "/auth/logout", {}, token)
        if (load(saved) or {}).get("token") == token:
            saved.unlink()
        return result

    pending = saved.with_suffix(".pending")
    if action in ("login", "send-code"):
        sent = call(base, "POST", "/auth/send-code", {"scope": scope})
        attempt = {"challenge_id": sent["data"]["challenge_id"], "method": sent["data"]["method"]}
        if attempt["method"] != "totp":
            fail("AUTH", "CLI 登录需要 Microsoft Authenticator 动态码")
        save(pending, attempt)
        if action == "send-code":
            return sent
    else:
        attempt = load(pending)
        if not attempt:
            fail("LOGIN_REQUIRED", f"请先执行 auth send-code --scope {scope}")
        if attempt.get("method") != "totp":
            fail("AUTH", "请重新发起 Authenticator 登录")

    if sys.stdin.isatty():
        code = getpass.getpass("请输入 Microsoft Authenticator 的 6 位动态码：")
    else:
        code = sys.stdin.readline().strip()
    if len(code) != 6 or not code.isascii() or not code.isdigit():
        fail("ARGUMENT", "请从标准输入提供 6 位数字验证码")
    result = call(base, "POST", "/auth/verify", {"challenge_id": attempt["challenge_id"], "code": code})
    data = result["data"]
    if data["scope"] != scope:
        fail("AUTH", "签发权限与本次申请不一致")
    save(saved, data)
    del data["token"]
    if load(pending) == attempt:
        pending.unlink(missing_ok=True)
    return result


def main(argv):
    cmd, params = parse(argv)
    try:
        if cmd is None:
            result = auth_command(GATEWAY_URL, **params)
        else:
            credentials_dir = params.pop("credentials_dir")
            token = token_for(GATEWAY_URL, "trade" if cmd.write else "read", credentials_dir)
            result = call(GATEWAY_URL, cmd.method, cmd.path, params, token, cmd.write)
    except (OSError, ValueError, KeyError, TypeError):
        fail("CONFIG", "请检查网关配置、本地凭证文件和目录权限")
    print(json.dumps(result, ensure_ascii=False))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
