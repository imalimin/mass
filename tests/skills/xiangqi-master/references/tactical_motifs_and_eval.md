# Tactical Motifs and Evaluation Model

Distilled from `maksimKorzh/wukong-xiangqi` (`puzzles_verified_sorted.json` with 3,386 verified checkmate puzzles and `src/engine/wukong.js`).

## Verified Checkmate Puzzle Corpus (3,386 Puzzles)

- Mate in 1 move: 1,061 puzzles
- Mate in 2 moves: 1,018 puzzles
- Mate in 3 moves: 762 puzzles
- Mate in 4 moves: 361 puzzles
- Mate in 5+ moves: 184 puzzles

A curated 200-puzzle benchmark (50 each of Mate in 1, 2, 3, and 4) is bundled in `assets/tactical_puzzles.json` and accessible via `scripts/xiangqi_cli.py puzzle`.

## Core Checkmate Patterns to Scan Every Turn

Before choosing a quiet positional move, scan both sides for these classic Xiangqi mating patterns:

1. **Double Cannon (重炮 / 天地炮)**: Two cannons aligned on the same file or rank using each other as the screen, cutting off the general's escape.
2. **Horse-Behind-Cannon (马后炮)**: A horse checks or controls escape squares while a cannon behind it delivers check along the same line.
3. **Palace-Corner Horse (卧槽马)**: A horse lands on `c7`/`g7` (Red attacking Black) or `c2`/`g2` (Black attacking Red), forcing the general out and setting up a chariot/cannon mate.
4. **Iron Bolt (铁门栓)**: Central cannon pins the central advisor while a chariot (or pawn) delivers mate on the d/f files against an immobilized general.
5. **White-Face General (白脸将 / 对面笑)**: Using your own general's open central file to restrict the enemy general's horizontal movement, enabling a chariot or pawn mate.
6. **Chariot-Horse / Double-Chariot Coordination (车马冷着 / 双车错)**: Alternating checks with two chariots or using a chariot to sacrifice for an advisor/elephant so the horse delivers mate.

## Wukong Engine Material and Positional Model

From `src/engine/wukong.js` (Yen et al. 2004 material weights; Li 2008 AdaBoost PSTs):

| Piece | Symbol | Base Value (cp) | Positional Notes |
| --- | --- | --- | --- |
| Chariot (车) | `R / r` | 600 | Dominates open files, rib rank (肋道 d/f files), and enemy river bank (巡河/骑河). |
| Cannon (炮) | `C / c` | 285 | Slightly stronger than horse in the opening (many screens); weakens in sparse endgames. |
| Horse (马) | `N / n` | 270 | Stronger than cannon in open endgames; avoid edge squares (`a`/`i` files) and blocked legs. |
| Advisor (仕/士) | `A / a` | 120 | Essential king safety; losing both advisors leaves the general exposed to chariot-cannon mates. |
| Elephant (相/象) | `B / b` | 120 | Protects the river bank and bottom rank; keep connected (`连环象`) to avoid holes. |
| Pawn (兵/卒) | `P / p` | 30 | Jumps dramatically in value after crossing the river (up to +120 PST bonus near the enemy palace); bottom-rank pawns (`老兵`) lose value. |
| General (帅/将) | `K / k` | 6000 | Never expose on an open file without cover; remember flying-general rule. |

## Endgame Heuristics

- **Horse vs Cannon in Endgame**: Prefer keeping the horse when few pieces remain and cannon screens disappear.
- **High Pawn Value**: A crossed-river pawn approaching the palace (`九宫`) is worth nearly a minor piece; coordinate it with the general (`白脸将`).
- **Perpetual Check / Chase (长将 / 长捉)**: Unlike Western chess, perpetual check or perpetual chase against an unprotected piece is generally a loss for the chasing side under Xiangqi rules. Avoid repeating positions when ahead or behind unless verifying legal draw conditions.
