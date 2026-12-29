# 账户与资产

查询使用通过 Authenticator 签发的只读 Token。用 `auth login --scope read` 签发本地凭证，或在调用环境的 `AFINN_FOSUN_TOKEN` 中提供已签发的凭证。将下方 `$ACCOUNT` 替换为账户列表中的子账户 ID，按字符串保留原值。

```bash
python3 scripts/fosun.py accounts
python3 scripts/fosun.py assets --account "$ACCOUNT" --currency HKD
python3 scripts/fosun.py holdings --account "$ACCOUNT" --start 0 --count 100 --currencies HKD,USD
python3 scripts/fosun.py interest --account "$ACCOUNT" --from 2026-01-01 --to 2026-01-31
python3 scripts/fosun.py cash-flows --account "$ACCOUNT" --from 2026-01-01 --to 2026-01-31
```

资产、持仓和利息可省略账户筛选，资金流水必须给出账户。持仓的 `start` 是从 0 开始的偏移量。需要完整数据时按返回的总数或实际条数翻页。不同币种分开汇总，除非有明确汇率和折算时点。持仓接口返回当前持仓，不提供历史快照。

每日利息起止日期格式为 YYYY-MM-DD，省略时 SDK 注明默认近 30 天，跨度上限 90 天。资金流水的 `--from` 和 `--to` 对应交易日期范围。
