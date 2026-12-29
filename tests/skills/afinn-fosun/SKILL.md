---
name: afinn-fosun
description: 通过复星财富网关查询复星证券账户、资产、持仓、资金流水、委托、港美股及期权行情，或执行用户明确授权的下单、改单、撤单及模拟账户管理。用于指定复星数据源或复星账户的请求。
---

# 复星财富

以本文件所在目录为基准执行 `python3 scripts/fosun.py <命令> --help`。在其他工作目录调用时使用脚本绝对路径。只需 Python 3 标准库。CLI 固定访问 `https://fosun.afinn.cn`。

网页登录始终使用管理邮箱验证码。首次登录后，在账户首页（`/`）绑定 Microsoft Authenticator。CLI 使用 Authenticator 动态码签发凭证，并自动复用本地凭证。用户在终端运行 `python3 scripts/fosun.py auth login` 签发只读凭证，用 `auth login --scope trade` 单独签发交易凭证。用 `auth status --scope read` 或 `auth status --scope trade` 检查。请勿要求用户在对话中粘贴验证码或 Token。

业务接口通过 HTTP 请求头 `Authorization: Bearer <token>` 鉴权。查询接口使用 `read` Token，下单、改单、撤单及模拟账户写操作使用 `trade` Token。CLI 会按命令自动选择对应凭证，直接调用 HTTP 接口时需带上对应的 Token。

Agent 优先使用其可持久化且允许存放私有凭证的工作目录。使用工作目录下的 `.config/afinn-fosun` 子目录，并在子命令前传入 `--credentials-dir` 和该子目录的绝对路径。登录、`send-code`、`verify`、状态检查、业务请求和注销都传同一路径。工作目录需能跨调用保留，凭证目录应排除在 Git 和普通工作区快照之外。无法使用该工作目录时，省略此参数，CLI 会以当前用户主目录为基准保存。主目录无法解析时，CLI 使用当前目录。

- 证券、期权行情见 [行情说明](references/market.md)。批量报价用 `quote --codes hk00700,usAAPL`。
- 账户、持仓、利息和流水见 [账户说明](references/portfolio.md)。找不到指定账户时先用 `accounts` 核实，多账户时不要擅自选择交易账户。
- 买卖信息、订单查询和写操作见 [交易说明](references/trade.md)，参数和响应字段可查阅 [本地交易 OpenAPI 规格](references/trade.openapi.yaml)。查询、分析、制定计划均不构成交易授权。

模拟盘交易前，用 `accounts` 核实所选 `subAccountId` 的 `subAccountType` 为 `2`，并按目标币种核对购买力。模拟盘支持港股和美股，期权暂未开放。美股普通限价单使用 `--order-type 3`，`1` 是竞价限价单。市场、币种和报错处理见 [模拟盘交易规则](references/trade.md#模拟盘交易规则)。

退出码为 0 时读取 stdout 的 JSON，业务结果在 `data`。失败时解析 stderr 的 JSON，向用户说明错误并保留可用的 `request_id`。空数据、无权限和服务失败应区分。仅报告返回数据支持的时间、币种、价格及成交状态，不推断行情一定实时。

写操作前核实用户明确授权的账户、标的、方向、数量、订单类型、价格条件或目标订单。参数不完整或变更时先确认。模拟账户创建和重置也需要对应授权。仅在已获本次授权后附加 `--confirm`。网关开启 SIM 模式时，仅允许模拟账户写入并直接提交复星。关闭 SIM 模式时，下单、改单、撤单及模拟账户写操作均需用户打开审批邮件链接，在网页核对后输入一组未用过的 Authenticator 动态码批准。CLI 会等待结果。根据网关模式说明是否需要网页审批，模式未知时说明以服务端设置为准。若写请求超时、返回 `RESULT_UNKNOWN` 或丢失响应，停止写入，通过查询核对，禁止自动重发。
