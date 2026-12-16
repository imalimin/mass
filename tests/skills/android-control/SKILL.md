---
name: android-control
description: Control the local Android device (inspect UI trees, capture Set-of-Mark and coordinate-grid screenshots, launch apps, tap, swipe, scroll, enter Chinese/Unicode text, press system keys, send local notifications, batch taps, wait for a stable screen change, and return to MASS) via the MASS Android Accessibility DeviceControlServer.
---

# Android 本机自控 Skill (`android-control`)

本 Skill 内置 `linux/arm64` 的 C / musl 静态客户端 `android-ctl`，在 Android 的 QEMU 沙箱内直接运行。

## 命令入口

在 `run_command` 中直接执行：

```sh
CTL="$MASS_SKILLS_DIR/android-control/scripts/android-ctl"
"$CTL" status
```

`android-ctl` 默认通过 QEMU 宿主机网关 `http://10.0.2.2:15338` 直连 Android 宿主机内置的 `DeviceControlServer`，并自动透传当前会话环境变量 `MASS_SESSION_ID`（用于按会话 + 目标应用粒度的弹窗授权）。

---

## 高效控机工作流（少步骤、合并命令、精准定位）

1. **尽量在同一次 `run_command` 中合并连续动作**，减少模型往返轮次（例如打开应用后读取界面）：
   ```sh
   CTL="$MASS_SKILLS_DIR/android-control/scripts/android-ctl"
   "$CTL" app open 微信 && sleep 0.6 && "$CTL" ui
   ```
   - 如果尚未确认设备就绪或首次报错，再查 `"$CTL" status`：
     - `accessibility_enabled: false` → 用 `ask_user` 提醒用户在 MASS「设置 → 本机自控（无障碍服务）」开启；
     - `device_locked: true` → 用 `ask_user` 提醒用户解锁屏幕。
2. **优先使用无障碍 `ui` 控件编号 `--ref`**（有树时最快最准）：
   - 当 `ui` 返回 `node_count > 0` 时，直接用 `"$CTL" tap --ref <n> --snapshot <id>` 与 `"$CTL" input "文本" --ref <n> --enter`。
   - **精准滚动定位**：滚动前先确认当前页面锚点（例如目标 Tab/标题，切勿只凭包名就在错误页面循环盲滑）。`scroll` 默认采用安全区无惯性精准拖拽（终点停顿消惯性，不会过冲或误拉状态栏）；查找目标项优先用 `"$CTL" scroll down --until-text "目标" [--ref <容器>]`，命中后直接返回 `matched_node` 与最新 `snapshot_id`，遇到 `changed: false` 或 `stop_reason: "boundary_reached"` 立即停止。仅在确需快速甩屏翻页时再加 `--fling`。
3. **无障碍树为空（`node_count: 0`）或纯视觉控件时，直接切视觉网格模式**：
   - **重要提速规则**：一旦某个 App 首次 `ui` 返回 `node_count: 0`，**后续在该 App 内不要反复再调 `ui`**，直接用 `screenshot`！
   - `screenshot` 默认（未传 `--no-grid` 时，或在 `--som` 控件 `< 5` 时）**自动叠加 `0..1000` 归一化坐标网格**（青色主线每 `100` 格、琥珀色水平辅线每 `50` 格，且绿色十字 `last(nx,ny)` 标出最近一次点击落点），默认以 **10 图循环覆写**写入 `.android-ctl/screen-0.jpg` ~ `screen-9.jpg`。
   - **直接按画面上的 `0..1000` 网格标号作为 `--norm` / `--tap` 坐标**，切勿把缩放后的截图像素（如 `image_width: 900`）当成 `0..1000` 归一化坐标（否则会出现约 10% 偏移）。优先配合 `run_command` 的 `image_output` 同轮直接回图（无需额外再调 `read_file`），并尽量用 `batch` 合并点击与末帧截屏：
     ```sh
     "$CTL" batch --tap 400,200 --delay-ms 600 --screenshot --out .android-ctl/step-01.jpg
     ```
   - **严禁把 `android-ctl` 输出管道给 `python3` 或 `head`**：输出 JSON 本身已精简且 `frame_id` 位于最前面，直接读取即可；在虚拟机内为解析字段而启动 `python3` 会额外浪费 ~1 秒，管道还会掩盖命令的真实退出码。
   - 输入文本时优先用 `"$CTL" input "内容" --norm <x,y>`（点击聚焦并依次尝试 `ACTION_SET_TEXT` 与剪贴板 `ACTION_PASTE`，返回 `verified: true` 表示已写入成功）；若返回 `clipboard_copied: true` 且 `verified: false`（例如微信忽略程序化粘贴），说明文本已进入剪贴板，此时直接截屏看网格点击屏幕上的「粘贴」浮条或输入法剪贴板候选词即可。
4. **任务完成后切回 MASS**：
   - 确认最后一步操作完成（例如消息已发出、目标信息已读取）后，执行：
     ```sh
     "$CTL" app return
     ```
     将 MASS 切回前台，再向用户汇报最终结果（即使忘记调用，MASS 也会在 Run 结束时自动切回前台）。

## 批量操作和画面变化等待

一次 `batch` 可顺序执行一至两次归一化点击、每次点击后最多 1000 毫秒的延时，以及最后一张截图。收到 `failed_index` 和 `completed_taps` 时，用它们判断执行到了哪一步。请求超时、断线或部分执行后先观察当前画面，避免重复点击。

```sh
"$CTL" batch --tap 300,420 --delay-ms 150 --tap 410,510 \
  --delay-ms 250 --screenshot --max-width 640 --no-grid
```

`wait-change` 使用最新截图结果的 `frame_id` 作基准，`--timeout` 取值范围为 **`1..30` 秒**。范围是全屏归一化的左、上、右、下坐标，把计时器和状态栏留在检测范围外。一次调用会阻塞到范围内的画面稳定变化，随即返回完整截图和新 `frame_id`。未变化会返回 `wait_timeout`（不写入新图，且不要用管道吞掉非零退出码；若对方长考可沿用同一个 `frame_id` 再次调用 `wait-change`）。遇到 `stale_frame` 时重新截图。手势成功或画面变化后，仍要按任务确认操作是否生效。

```sh
"$CTL" wait-change --since "$FRAME_ID" --region 20,265,980,745 \
  --timeout 10 --max-width 640 --no-grid --out .android-ctl/next-01.jpg
```

希望同一轮工具结果直接带图时，将 `run_command` 的 `image_output` 设为命令里 `--out` 指定的同一个工作区相对路径。例如上面用 `.android-ctl/next-01.jpg`，每次换一个新文件名。等待秒数应短于外层命令的剩余时限，给截图和回传留出时间。

---

## 常用命令速查

| 命令 | 示例 | 说明 |
|---|---|---|
| 设备状态 | `"$CTL" status` | 查询无障碍、亮屏、锁屏、软键盘、前台应用（免弹窗） |
| 应用列表 | `"$CTL" app list --query 音乐` | 枚举桌面可启动应用（免弹窗） |
| 打开应用 | `"$CTL" app open 微信` | 支持包名或中文应用名 |
| 返回 MASS | `"$CTL" app return` | 隐藏悬浮胶囊并将 MASS 切回前台（免弹窗） |
| 读取界面 | `"$CTL" ui [--all] [--max-nodes 120]` | 返回精简控件树与 `ref` 编号 |
| 截屏 | `"$CTL" screenshot [--som] [--grid\|--no-grid] [--max-width 900]` | API 30+ 截屏（默认画 `0..1000` 网格 + 落点绿十字） |
| 批量操作 | `"$CTL" batch --tap 400,200 --screenshot` | 点击、可选延时、末帧截图 |
| 等待画面变化 | `"$CTL" wait-change --since "$FRAME_ID" --region 20,265,980,745` | 同一请求返回稳定的新截图 |
| 点击 | `"$CTL" tap --ref 3` / `"$CTL" tap --norm 400,200` | 支持 `--ref`、`--text`、`--id`、`--xy`、`--norm` |
| 长按 | `"$CTL" long-press --norm 400,600 --ms 800` | 同 `tap` 选择器 |
| 滚动 | `"$CTL" scroll down [--distance 0.5] [--ref 7] [--until-text "目标"] [--fling]` | 默认安全区无惯性精准滚动，支持容器 `--ref`、闭环查找 `--until-text` 与边界检测 `changed` |
| 自定义滑动 | `"$CTL" swipe 540,1600 540,600 [--ms 450] [--fling]` | 按像素坐标滑动（默认终点停顿消惯性，加 `--fling` 快速甩屏） |
| 输入文本 | `"$CTL" input "你好" [--ref 4 \| --norm 400,950] [--clear] [--enter]` | 自动校验写入并回退剪贴板粘贴 |
| 系统按键 | `"$CTL" key back` | 支持 `back/home/recents/notifications/quick-settings/enter` |
| 等待条件 | `"$CTL" wait --text "搜索结果" --timeout 8` | 也支持 `--pkg` 或 `--idle` |
| 发送通知 | `"$CTL" notify "提醒标题" "详细内容" [--priority high\|default\|low] [--tag T]` | 发送本机系统通知（免弹窗、无需无障碍权限，锁屏可用，点击打开 MASS；`default`/`high` 含声音与震动，`low` 静默） |
| 取消通知 | `"$CTL" notify cancel [--id N \| --tag T \| --all]` | 清除之前通过 `android-ctl notify` 发出的通知 |

---

## 确认与安全守则

1. **常规用户明确指令直接执行，不要多余打断**：
   - 用户已经明确指定目标与内容的常规低风险操作（例如「用微信给置顶的阿芳发消息：test」「在某 App 搜索/打开/播放/收藏」），**直接执行到底，不要再调用 `ask_user` 二次确认**（多余的 `ask_user` 会强行把用户切回 MASS，打断控机并大幅拖慢速度）。
2. **仅对真正的高危、不可逆或有歧义操作调用 `ask_user`**：
   - **资金交易**：付款、转账、红包、充值、提交需付费订单、绑定银行卡；
   - **不可逆删除 / 账号敏感变更**：删除联系人/聊天记录/重要文件、注销账号、修改密码或安全绑定；
   - **系统安全受限页**：遇到 `sensitive_screen_blocked`（系统权限/无障碍/安装器/生物识别页）或 `password_input_blocked`（密码输入框）时，切勿尝试绕过，请用户亲自完成；
   - **目标存在歧义**：例如搜索结果出现多个同名联系人，无法确定用户意图时。
3. **尊重用户授权与急停**：
   - 首次控制目标 App 时手机会弹出授权卡片，等待最多 60 秒；若返回 `user_denied`、`auth_timeout` 或 `emergency_stopped`，**严禁死循环重试**，立即停止并向用户说明。
4. **软键盘遮挡提醒**：当返回 `ime_visible: true` 且目标按钮被键盘遮挡时，可用 `"$CTL" key back` 收起键盘再继续。
5. **禁止泄露敏感凭据**：不要在回复中复述验证码、密码或银行卡号等敏感信息。

## 客户端构建

在仓库根目录使用 Zig 0.15.2 执行 `sh scripts/build-android-ctl.sh`。Skill 包中的 `scripts/android-ctl` 是发布产物。开发机可运行 `python3 tests/android_ctl_test.py`，测试会用本机 C 编译器编译同一份源码。
