# 订单与模拟账户

查阅复星交易接口的参数、枚举和响应字段时，使用随 Skill 分发的 [本地 OpenAPI 规格](trade.openapi.yaml)。复星更新接口后，可从[官方原始 YAML](https://openapi-docs.fosunxcz.com/specs/public/trade/openapi.yaml)刷新本地副本。

## 只读查询

```bash
python3 scripts/fosun.py orders --account "$ACCOUNT" --from "$START_DATE" --to "$END_DATE" --start 0 --count 20
python3 scripts/fosun.py order detail --account "$ACCOUNT" --id "$ORDER_ID"
python3 scripts/fosun.py bid-ask --account "$ACCOUNT" --market-code us --stock-code AAPL --direction 1 --order-type 3 --price 200.00 --quantity 1
```

行情的 `usAAPL` 在交易参数中拆成市场 `us` 和证券代码 `AAPL`。方向 `1` 为买、`2` 为卖。查询买卖信息应使用与目标委托一致的参数，查询结果不能确认订单是否会被受理或成交。若上游 `BidAskInfo` 返回 `404`，说明本次未取得买卖信息，用复星下单规格核对参数，并通过 `orders` 或 `order detail` 核对实际委托。

订单列表的 `--from` 和 `--to` 使用 `YYYY-MM-DD`，核对委托时应覆盖提交当日。`--show-type` 取 0 只查正股、1 查正股和期权、2 只查期权。期权详情传 `--product-type 15`。详情中的 `feeDetail` 和 `transactionList` 分别为费用和成交明细。期权买卖信息还需指定到期日 `--expiry`（YYYYMMDD）、行权价 `--strike` 和 `--right`。

## 模拟盘交易规则

- 从 `accounts` 的 `subAccounts` 里核实 `subAccountType=2`，将该条记录的 `subAccountId` 原样传给 `--account`。`0` 为实盘证券账户，`1` 为实盘期权账户。创建后也可通过 `accounts` 确认新账户。
- 模拟盘支持港股 `hk` 和美股 `us`，期权（`--product-type 15`）暂未开放。港股用 `--currency HKD`，美股用 `--currency USD`。两种币种的购买力各自计算，用 `assets --account "$ACCOUNT" --currency USD` 查美股对应的资金，港股查询改用 `HKD`。
- **美股普通限价单传 `--order-type 3`，并提供 `--price`。** 复星将 `1` 定义为竞价限价单，`2` 为竞价单，`4` 为增强限价单，`9` 为市价单。其他类型及市场适用范围以复星接口规格为准。 [本地交易 OpenAPI 规格](trade.openapi.yaml)
- 下单返回 `60006 orderType invalid` 时，保留 `request_id`，对照复星规格核对 `--market-code` 和 `--order-type`。通过同一子账户的订单列表核对结果。更正参数后，重新获得用户对本次委托的确认再提交。

## 写操作

服务端需启用写入。用户在网页绑定 Authenticator 后，执行 `python3 scripts/fosun.py auth login --scope trade` 并输入动态码。CLI 自动复用该交易 Token。查询使用单独签发的只读凭证。以下命令仅展示参数帮助。

```bash
python3 scripts/fosun.py order create --help
python3 scripts/fosun.py order modify --help
python3 scripts/fosun.py order cancel --help
python3 scripts/fosun.py sim create --help
python3 scripts/fosun.py sim reset --help
```

- 下单需明确账户、市场、证券、币种、方向、数量和订单类型。限价委托需给出价格。使用原始十进制字符串，禁止自行取整。确认账户属于用户指定的实盘或模拟环境。
- 改单、撤单先查同账户的订单详情，核对订单号和状态。SDK 示例中 `--modify-type 1` 修改普通订单参数，`2` 修改条件单参数。
- 模拟账户重置前核对模拟子账户 ID 及用户对重置的明确授权。
- 仅在授权完整后执行带 `--confirm` 的命令。服务端 `AFINN_FOSUN_SIM_MODE=true` 时，仅允许模拟账户写入，核实子账户后直接提交复星，改单和撤单还会核实订单归属。`false` 或未设置时，实盘和模拟盘的下单、改单、撤单及模拟账户写操作都需要通过邮件链接打开网页审批，默认时限 90 秒。每次批准需输入一组未用过的 Authenticator 动态码。两种模式均需通过 Authenticator 签发的交易 Token。按订单详情报告成交进度。
- 结果未知时保留请求 ID。有订单号时查详情，否则用订单列表核对账户、证券、方向、数量、价格和时间。模拟账户操作通过账户列表和资产核对。无法唯一确认时向用户报告，停止操作。
