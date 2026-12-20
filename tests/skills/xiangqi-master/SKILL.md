---
name: xiangqi-master
description: Play, analyze, and teach Chinese Chess (Xiangqi / 中国象棋) using a 40,711-game master opening book, deterministic Wukong engine search, UCI-to-Chinese notation conversion, and 200 curated verified checkmate puzzles from maksimKorzh/wukong-xiangqi. Use whenever the user asks to play a game of Chinese Chess / Xiangqi, analyze a Xiangqi FEN or PGN position, choose the best next move, look up master Xiangqi openings (中炮, 屏风马, 仙人指路, 飞相局), convert Xiangqi notation, or practice/evaluate Xiangqi tactical checkmates.
---
# Xiangqi Master

Play and analyze Chinese Chess (Xiangqi) with zero illegal moves, master-level openings grounded in 40,711 tournament games, and deterministic tactical calculation powered by the bundled Wukong Xiangqi engine and helper CLI.

## When to Use

- The user wants to play a live game of Chinese Chess (Xiangqi) against the agent.
- The user asks for the best move, evaluation, or tactical refutation for a Xiangqi FEN, move sequence, or board state.
- The user asks about Xiangqi opening theory, master statistics, or Grandmaster repertoires (Hu Ronghua, Liu Dahua).
- The user wants to convert between UCI/ICCS coordinates (`h2e2`) and Chinese traditional notation (`炮二平五`), or visualize a Xiangqi board.
- The user wants to solve or benchmark an agent on verified Xiangqi mate-in-N tactical puzzles.

## Core Workflow

Always verify board state and candidate moves with the bundled CLI instead of calculating Xiangqi board geometry purely in prose. LLMs frequently hallucinate illegal moves (blocked horse legs, elephant eyes, cannon screens, flying general); deterministic verification eliminates this failure mode.

### CLI Priority (Binary-First, Script Fallback)

1. **Prefer the static C binary `scripts/xiangqi-cli`** (ARM64 Linux/Android static musl binary, zero Python/Node.js dependency, millisecond-level search).
2. **Fallback to `python3 scripts/xiangqi_cli.py`** (which uses `assets/wukong.js` via Node.js for `analyze`) only if `scripts/xiangqi-cli` cannot execute on the current host (for example, `Exec format error` on macOS/x86_64 or missing execute permission). Both entrypoints accept identical subcommands, flags, and JSON/text output formats.

If running on an unknown host architecture, you can select the binary automatically in one line:

```sh
if scripts/xiangqi-cli --help >/dev/null 2>&1; then XQ="scripts/xiangqi-cli"; else XQ="python3 scripts/xiangqi_cli.py"; fi
```

### Step 1: Normalize Position and Render Board

Convert user input (FEN or space-separated UCI moves) into a verified board state and Chinese move list:

```bash
scripts/xiangqi-cli board --moves "h2e2 h9g7 h0g2 i9h9"
```

If the user gives Chinese notation (for example, `炮二平五`), map it to UCI (`h2e2`) using the coordinate rules below, then verify legality via `analyze --show-all-legal --depth 0` before proceeding.

### Step 2: Query the 40,711-Game Master Opening Book (Ply 0-14)

For opening positions (first 14 plies from the starting board), query the master opening book first so the agent plays sound tournament theory rather than shallow engine moves:

```bash
scripts/xiangqi-cli book --moves "h2e2 h9g7"
```

Expected output is JSON containing `in_book`, `total_master_games`, and ranked `candidates` with `uci`, `chinese`, `games`, and `pct`.

- When `in_book` is `true` and `total_master_games >= 20`, pick among the top 1-3 master continuations (preferring the top line for maximum strength, or matching the user's requested style).
- Always cross-check the chosen book move with `analyze` if the user deviated from standard lines or if a tactical capture/check is on the board.

### Step 3: Run Deterministic Engine Analysis (Out of Book / Tactics / Endgame)

Once out of book, or whenever analyzing a custom FEN, tactical puzzle, or middlegame/endgame position, run the bundled Wukong engine:

```bash
scripts/xiangqi-cli analyze --fen "<FEN>" --moves "<optional UCI moves>" --depth 5
```

- Use `--depth 4` or `5` for fast interactive replies (< 50 ms with the C binary) and `--depth 6` for sharp tactical middlegames and mate-in-2/3 puzzles.
- Check `in_check`, `is_repetition`, `best_move_uci`, `best_move_chinese`, and `search_info` (centipawn score and principal variation `pv`).
- Never suggest a move that is not in `legal_moves` (pass `--show-all-legal` when checking user moves for legality).

### Step 4: Present the Move and Strategic Explanation

When replying to the user during a game or analysis:

1. State the chosen move clearly in both Chinese traditional notation and UCI coordinates (for example, `马二进三 (h0g2)`).
2. Explain the concrete tactical or strategic reason (piece development, chariot file control, central pawn defense, or forcing mate line from `pv`).
3. When playing a multi-turn game, keep track of the full UCI move history or updated FEN so the next turn stays 100% synchronized.

### Step 5: Practice or Evaluate with Verified Tactical Puzzles

Sample verified Mate-in-1 through Mate-in-4 puzzles from the 200-puzzle curated set (drawn from 3,386 verified puzzles):

```bash
scripts/xiangqi-cli puzzle --mate 2 --index 0
```

Verify any proposed puzzle solution by running `scripts/xiangqi-cli analyze --fen "<puzzle FEN>" --depth 5`.

## Coordinate System Reference

- **Files (columns)**: `a` through `i` (left to right from Red's perspective).
  - Red Chinese files: `a=九, b=八, c=七, d=六, e=五, f=四, g=三, h=二, i=一`.
  - Black Chinese files: `a=1, b=2, c=3, d=4, e=5, f=6, g=7, h=8, i=9`.
- **Ranks (rows)**: `0` through `9` (Red bottom rank is `0`, river sits between `4` and `5`, Black back rank is `9`).
- **FEN piece letters**: Uppercase = Red (`R` 车, `N` 马, `B` 相, `A` 仕, `K` 帅, `C` 炮, `P` 兵); lowercase = Black (`r n b a k c p`). Always prefer canonical `N`/`n` (马) and `B`/`b` (相/象); `H`/`h` and `E`/`e` aliases are also supported on input, and `analyze` always outputs canonical `N`/`B` FEN.

## Live App & Timed Match Guidelines (e.g., 天天象棋)

When playing a live timed game in an app via UI automation, clock management and visual accuracy matter more than deep search:

- **Depth & clock budget**: Use `book` in the opening and cap `analyze` at `--depth 6` (or `--depth 7` for sharp tactics, ~1.1–1.5s with the C binary). Avoid `--depth 8+` in timed games, run at most **1 engine call per turn**, and target **15–20s total per move** (watch the 30s opening step clock `步时`).
- **FEN cross-check every move**: Validate every visually read opponent move against your tracked UCI/FEN state immediately to catch off-by-one file/rank misreads (`b1↔d1`, `f4↔g4`, `d2↔e2`) before calculating.
- **One clean capture, no guesswork loops**: When a low-res (e.g., 800px) screenshot is ambiguous, capture one higher-resolution screenshot to resolve it in one step—do not burn clock with repeated `read_file`/`glob` re-checks.
- **No mid-game package installs or ad-hoc CV scripting**: While a timed match clock is running, **never** install packages (`pip install`, `apt`, etc.) or write/debug custom image-processing, board-recognition, or auto-play scripts (e.g., Python/PIL scripts). Read the screenshot directly and validate against `scripts/xiangqi-cli` FEN so you never time out while debugging code.
- **Board-only taps**: Only tap your own piece's origin and destination grid intersections; never tap peripheral buttons (`认输`, `求和`, `退出`, `推演`, `邀请旁观`) unless explicitly asked.

Read `references/live_app_playbook.md` before starting a live timed app match for the full turn loop and recovery checklist.

## Supplementary References

- Read `references/master_openings_stats.md` for statistical breakdowns of the 40,711 master games, main opening systems, and Hu Ronghua / Liu Dahua repertoires.
- Read `references/tactical_motifs_and_eval.md` for classic Xiangqi checkmate patterns (重炮, 马后炮, 卧槽马, 铁门栓, 白脸将) and Wukong's material/positional evaluation weights.
- Read `references/live_app_playbook.md` for timed live-app match practices (clock/depth budgeting, FEN-verified board reading, minimal-round loops, and safe UI tap boundaries).

## Gotchas

- **Horse leg (蹩马腿) and Elephant eye (塞象眼)**: Never trust mental visualization for horse or elephant moves; always verify with `scripts/xiangqi-cli analyze --show-all-legal` (or fallback `python3 scripts/xiangqi_cli.py analyze --show-all-legal`).
- **Flying general (将帅照面)**: Moving a piece off the central file can illegally expose the two generals to each other; Wukong's legal move generator enforces this automatically.
- **Perpetual check / chase (长将 / 长捉)**: In Xiangqi, repeating checks or chasing an unprotected piece is generally a loss for the attacker, not a draw. Check `is_repetition` in `analyze` output and avoid repeating when better alternatives exist.
- **Cannon captures**: Cannons move like chariots when not capturing, but require exactly one intervening screen piece (`炮架`) to capture.
- **Crossed-river pawns**: Pawns only gain sideways movement after crossing the river (rank `5+` for Red, rank `4-` for Black) and can never move backward.
- **Visual off-by-one misreads in live apps**: Adjacent files/ranks are easily misread on scaled screenshots; always cross-check the inferred opponent move against the engine's legal move list before moving, and resync if a step clock (`步时`) triggers a system auto-move.
