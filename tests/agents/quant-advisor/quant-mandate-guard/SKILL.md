---
name: quant-mandate-guard
description: 投顾建议与下单前的确定性硬校验器（verify_advice.py）。基于 afinn-fosun 实时账户、分币种资产、持仓与报价原始 JSON，核验个人 Mandate 风控红线（单票上限/最低现金/黑名单/购买力）、模拟盘禁期权与复星订单类型合规性，输出可审计的 verification_digest。仅依赖 Python 3 标准库。
---

# 投顾风控契约与下单硬校验 (`quant-mandate-guard`)

在向用户输出或通过 `deliver_update` 投递**任何具体调仓/下单建议之前**，必须先在当前会话工作区生成 `proposal.json` 并跑通本 Skill 的 `verify_advice.py`。

> 本校验器定位在**调仓建议或自动下单前的轻量参数与契约防呆**，防大模型心算偏差与低级接口参数错误（如市场/币种/产品类型错配）；与 `afinn-fosun` 服务端实盘审批网关前后互补、零冲突。**本校验器不限制交易时段，也不因账户回撤幅度拦截买入单**（策略与择时由 Agent 自主判断）。

## 1. `proposal.json` 格式约定

```json
{
  "sub_account_id": "SIM123456",
  "sub_account_type": 2,
  "mandate": {
    "allowed_markets": ["hk", "us"],
    "allow_options": false,
    "max_single_weight_pct": 20.0,
    "min_cash_weight_pct": 15.0,
    "max_drawdown_pct": 8.0,
    "blacklist": ["usTSLA"]
  },
  "valid_until": "2026-12-30T16:00:00+08:00",
  "orders": [
    {
      "market_code": "us",
      "stock_code": "AAPL",
      "currency": "USD",
      "direction": 1,
      "order_type": 3,
      "product_type": 6,
      "time_in_force": 2,
      "quantity": "10",
      "price": "200.00",
      "rationale": "回踩 20 日均线支撑且基本面逻辑未证伪"
    }
  ]
}
```

## 2. 执行校验命令

先用 `afinn-fosun` 拉取当次原始快照文件，再运行校验器：

```sh
python3 "$MASS_SKILLS_DIR/quant-mandate-guard/scripts/verify_advice.py" \
  --proposal proposal.json \
  --accounts /tmp/accounts.json \
  --assets /tmp/assets_hkd.json \
  --assets /tmp/assets_usd.json \
  --holdings /tmp/holdings.json \
  --quote /tmp/quote.json
```

## 3. 校验项与处理纪律

`verify_advice.py` 使用高精度十进制（`Decimal`）执行以下确定性断言：

1. **子账户归属校验**：核实 `sub_account_id` 存在于 `accounts` 且 `subAccountType` 一致（防止模拟盘 `2` 与实盘 `0`/`1` 混淆）；
2. **市场、币种、产品类型与期权限制**：港股对应 `HKD` 与 `product_type=5`、美股对应 `USD` 与 `product_type=6`、A 股对应 `CNH` 与 `product_type=7`；模拟盘（`sub_account_type == 2`）或 `allow_options == false` 时拦截期权（`product_type == 15`）；
3. **黑名单拦截**：拦截命中 `mandate.blacklist` 的任意标的；
4. **复星订单类型与全时段参数合规**：美股普通限价单拦截误填 `--order-type 1`（竞价限价单），要求 `--order-type 3`；支持传入 `time_in_force`（`0` 当日有效、`2` 允许美股盘前盘后、`4` 允许夜盘）；限价类委托强制提供正数 `price`；提供 `--quote` 时校验限价不偏离实时报价超过阈值（默认 `15%`）；
5. **卖出可用数量核验**：卖出委托核验 `quantity <= quantityAvail`；
6. **分币种购买力与交易后仓位红线**：按 `HKD` / `USD` 各自独立模拟成交后的现金与仓位占比，断言：
   - 买入总金额 $\le$ 对应币种最大购买力（`maxPurchasingPower`）；
   - 成交后单标的占比 $\le$ `mandate.max_single_weight_pct`（由用户与助理对话确定并填入 `proposal.json`）；
   - 成交后现金占比 $\ge$ `mandate.min_cash_weight_pct`（支持设为 `0` 表示允许满仓）。
   - **注**：`max_drawdown_pct` 仅用于复盘与风险预警，本脚本**不因回撤过大拦截买入单**，不限制盘前/盘中/盘后/夜盘交易时段。

**门禁规则**：
- **退出码 `0`**：校验通过，将输出中的 `verification_digest` 与关键模拟后仓位数据附入最终回复或 `deliver_update` 胶囊；
- **退出码非 `0`**：校验失败，阅读 `violations` 数组逐项修正 `proposal.json` 后重跑，**严禁将未通过校验的建议发给用户**。
