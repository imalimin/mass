# Live App & Timed Match Playbook (e.g., 天天象棋)

Practical lessons from live timed matches (20-minute real-player games with 30-second opening step clocks) played via on-device UI automation + `scripts/xiangqi-cli`. In real matches, the engine's tactical strength is rarely the bottleneck—**board-reading accuracy and clock management decide the game**.

## 1. Clock & Search Depth Budget

The compiled `scripts/xiangqi-cli` binary searches `--depth 6~7` in **~1.1–1.5 seconds**, which is already strong enough to build decisive middlegame advantages in standard online matches. Going to `--depth 8~10` can spike to **8–12+ seconds** per call and causes avoidable time trouble.

- **Target turn budget**: Keep total wall-clock time per move (wait + capture + read + analyze + tap) within **15–20 seconds** in a 20-minute game.
- **Opening (first 3 moves / 30s 步时)**: Query `scripts/xiangqi-cli book` first; if out of book, use `--depth 5` or `6` so the 30-second opening step clock never expires and triggers an automatic system move.
- **Middlegame & Endgame**: Lock search depth to **`--depth 6` (default) or `--depth 7` (critical tactics)**. Never run `--depth 8+` in timed matches unless you have a large clock cushion.
- **One engine call per turn**: Run `analyze` once per turn to get the best move and updated FEN. Do not re-run multiple depths or second-guess the engine output.

## 2. Board Reading & FEN State-Machine Verification

Most blunders and time losses come from **off-by-one coordinate misreads** on adjacent files or ranks (for example, `b1` vs `d1`, `g9` vs `c9`, `b0` vs `b1`, `f4` vs `g4`, `d2` vs `e2`), followed by multi-turn confusion trying to reconcile the board.

- **Maintain a strict move/FEN state machine**: Track the exact UCI move history (or canonical FEN) from move 1. Every time the opponent moves, immediately validate their inferred UCI move against `scripts/xiangqi-cli` (`analyze` or `--show-all-legal`).
- **Catch misreads immediately**: If the inferred opponent move is illegal in the tracked FEN—or if a piece appears to vanish/teleport—stop and re-read the board from one clean frame before making your own move. Never calculate on a desynced FEN.
- **Avoid low-res guesswork loops**: Do not repeatedly inspect blurry 800px full-screen screenshots, guess wrong, and burn 5–10 turns calling `read_file` / `glob` to cross-check old frames. Take one clean higher-resolution screenshot when piece positions are ambiguous and resolve the move in a single step.
- **Never install packages or write/debug CV scripts mid-game**: While a timed match is active, **never** run package installations (`pip install`, `apt`, etc.) or write, iterate on, or debug custom Python/PIL board-recognition, cropping, or auto-play scripts. Developing vision tooling on a live clock burns minutes and causes immediate forfeit losses on time—read the screenshot directly and rely on `scripts/xiangqi-cli` FEN verification instead.
- **Handle system auto-moves**: If a step clock (`步时`) expires and the app auto-moves a piece for you, read the actual move made on the board and append it to your UCI history before continuing.

## 3. Minimal-Round Execution Loop

LLM round-trips and redundant file inspections consume far more clock than the C engine itself.

- **Compress each turn into the fewest tool steps**:
  1. Capture/confirm opponent's move and update UCI history.
  2. Run `scripts/xiangqi-cli book` (ply 0–14) or `analyze --depth 6` (or `7`) once.
  3. Tap your piece's origin intersection and destination intersection, then take one confirmation capture if needed.
- **Eliminate inspection churn**: Do not scan screenshot directories with `glob` or re-read older screenshots mid-game unless recovering from a confirmed state desync. Keep a concise in-context record of the current UCI move list and last confirmed FEN.
- **Poll efficiently**: Avoid long chains of short `sleep` + screenshot loops that inflate step counts and trigger runaway-step audits; pace waits to match the opponent's actual thinking rhythm.

## 4. Safe UI Interaction Boundaries

- **Board intersections only**: During an active game, only tap valid board grid intersections corresponding to your own piece's origin and destination squares.
- **Never touch peripheral buttons**: Do not tap `认输` (resign), `求和` (offer draw), `退出` (exit), `推演` (variation analysis), or `邀请旁观` (invite spectator) unless the user explicitly instructs you to.
- **Verify tap coordinates**: Double-check both origin and destination pixel coordinates against the calibrated 9×10 grid before tapping—an unintended tap on a different piece can execute an accidental legal move (e.g., moving a cannon instead of the general) or leave the wrong piece selected.
