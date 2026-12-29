# 行情

证券代码包含市场前缀，港股保留前导零。期权代码可能包含空格，整个代码用引号包裹。以下为参数格式示例，实际合约以复星可用代码为准。

```bash
python3 scripts/fosun.py quote --codes hk00700,usAAPL --fields last,bid,ask
python3 scripts/fosun.py kline --code hk00700 --ktype day --num 120
python3 scripts/fosun.py minute --code usAAPL --count 5
python3 scripts/fosun.py orderbook --code hk00700 --count 5
python3 scripts/fosun.py tick --code hk00700 --count 20 --id -1
python3 scripts/fosun.py brokers --code hk00700
python3 scripts/fosun.py option quote --codes "usAAPL 20270319 270.0 CALL"
python3 scripts/fosun.py option kline --code "usAAPL 20270319 270.0 CALL" --ktype min5 --num 30
```

- 证券 K 线周期示例为 `day`、`5`、`15`。期权示例为 `day`、`min5`、`min15`。时间区间用 `--start-time` 和 `--end-time`，按 SDK 示例传毫秒时间戳。
- 期权还支持 `option orderbook`、`option minute` 和 `option tick`，均需 `--code`。批量期权报价最多 300 个代码，期权分时 `--num` 为 1 至 10 天，期权逐笔 `--count` 范围为 -500 至 500。
- 逐笔的 `--id` 是行情游标。行情权限和延迟取决于账户及市场，缺失字段不能按零处理。
