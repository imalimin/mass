#!/usr/bin/env python3
"""
Xiangqi Master CLI - Deterministic opening book, notation converter,
board renderer, Wukong engine analyzer, and tactical puzzle sampler.
"""
import argparse
import json
import os
import shutil
import subprocess
import sys

SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
SKILL_ROOT = os.path.dirname(SCRIPT_DIR)
BOOK_PATH = os.path.join(SKILL_ROOT, "assets", "opening_book.json")
PUZZLES_PATH = os.path.join(SKILL_ROOT, "assets", "tactical_puzzles.json")
ENGINE_PATH = os.path.join(SKILL_ROOT, "assets", "wukong.js")

START_FEN = "rnbakabnr/9/1c5c1/p1p1p1p1p/9/9/P1P1P1P1P/1C5C1/9/RNBAKABNR w - - 0 1"

RED_FILES = ["九", "八", "七", "六", "五", "四", "三", "二", "一"]
BLACK_FILES = ["1", "2", "3", "4", "5", "6", "7", "8", "9"]
CN_NUMS = ["", "一", "二", "三", "四", "五", "六", "七", "八", "九"]

PIECE_CN = {
    "K": "帅", "A": "仕", "B": "相", "E": "相", "N": "马", "H": "马", "R": "车", "C": "炮", "P": "兵",
    "k": "将", "a": "士", "b": "象", "e": "象", "n": "马", "h": "马", "r": "车", "c": "炮", "p": "卒",
}


def parse_fen(fen: str):
    parts = fen.strip().split()
    rows = parts[0].split("/")
    board = [["." for _ in range(9)] for _ in range(10)]
    for r_idx, row_str in enumerate(rows):
        rank = 9 - r_idx
        c = 0
        for ch in row_str:
            if ch.isdigit():
                c += int(ch)
            else:
                board[rank][c] = ch
                c += 1
    side = parts[1] if len(parts) > 1 else "w"
    return board, side


def sq_to_rc(sq: str):
    col = ord(sq[0]) - ord("a")
    rank = int(sq[1])
    return rank, col


def uci_to_chinese(board, move: str) -> str:
    if len(move) != 4:
        return move
    r1, c1 = sq_to_rc(move[:2])
    r2, c2 = sq_to_rc(move[2:])
    piece = board[r1][c1]
    if piece == ".":
        return move
    is_red = piece.isupper()
    name = PIECE_CN.get(piece, piece)

    # Check if another same-type piece is on the same file
    same_file_ranks = [r for r in range(10) if board[r][c1] == piece]
    prefix = None
    if len(same_file_ranks) == 2 and piece.upper() not in ("A", "B", "E", "K"):
        # For Red, higher rank is 前; for Black, lower rank is 前
        front_rank = max(same_file_ranks) if is_red else min(same_file_ranks)
        prefix = "前" if r1 == front_rank else "后"

    if is_red:
        src_f = RED_FILES[c1]
        dst_f = RED_FILES[c2]
        dr = r2 - r1
        if dr == 0:
            action = "平"
            target = dst_f
        elif dr > 0:
            action = "进"
            target = dst_f if piece in ("N", "H", "B", "E", "A") else CN_NUMS[dr]
        else:
            action = "退"
            target = dst_f if piece in ("N", "H", "B", "E", "A") else CN_NUMS[-dr]
    else:
        src_f = BLACK_FILES[c1]
        dst_f = BLACK_FILES[c2]
        dr = r1 - r2
        if dr == 0:
            action = "平"
            target = dst_f
        elif dr > 0:
            action = "进"
            target = dst_f if piece in ("n", "h", "b", "e", "a") else str(dr)
        else:
            action = "退"
            target = dst_f if piece in ("n", "h", "b", "e", "a") else str(-dr)

    if prefix:
        return f"{prefix}{name}{action}{target}"
    return f"{name}{src_f}{action}{target}"


def apply_moves(fen: str, moves):
    board, side = parse_fen(fen)
    cn_history = []
    for m in moves:
        cn = uci_to_chinese(board, m)
        cn_history.append((m, cn))
        r1, c1 = sq_to_rc(m[:2])
        r2, c2 = sq_to_rc(m[2:])
        board[r2][c2] = board[r1][c1]
        board[r1][c1] = "."
        side = "b" if side == "w" else "w"
    return board, side, cn_history


def is_in_check(board, side: str) -> bool:
    """Independent check detector (rook, flying general, cannon, knight, pawn)."""
    is_red = side in ("w", "r")
    my_k = "K" if is_red else "k"
    opp_k = "k" if is_red else "K"
    opp_r = "r" if is_red else "R"
    opp_c = "c" if is_red else "C"
    opp_n = ("n", "h") if is_red else ("N", "H")
    opp_p = "p" if is_red else "P"

    kr = kc = -1
    for r in range(10):
        for c in range(9):
            if board[r][c] == my_k:
                kr, kc = r, c
                break
        if kr != -1:
            break
    if kr == -1:
        return False

    # Orthogonal: rook, flying general, cannon (exactly 1 screen)
    for dr, dc in ((1, 0), (-1, 0), (0, 1), (0, -1)):
        r, c = kr + dr, kc + dc
        screens = 0
        while 0 <= r < 10 and 0 <= c < 9:
            p = board[r][c]
            if p != ".":
                if screens == 0:
                    if p == opp_r or p == opp_k:
                        return True
                    screens = 1
                else:
                    if p == opp_c:
                        return True
                    break
            r += dr
            c += dc

    # Knight (horse leg must be empty)
    for dr, dc, lr, lc in (
        (2, 1, 1, 1), (2, -1, 1, -1), (-2, 1, -1, 1), (-2, -1, -1, -1),
        (1, 2, 1, 1), (1, -2, 1, -1), (-1, 2, -1, 1), (-1, -2, -1, -1),
    ):
        r, c, mr, mc = kr + dr, kc + dc, kr + lr, kc + lc
        if 0 <= r < 10 and 0 <= c < 9 and board[mr][mc] == "." and board[r][c] in opp_n:
            return True

    # Pawn
    p_dirs = ((1, 0), (0, 1), (0, -1)) if is_red else ((-1, 0), (0, 1), (0, -1))
    for dr, dc in p_dirs:
        r, c = kr + dr, kc + dc
        if 0 <= r < 10 and 0 <= c < 9 and board[r][c] == opp_p:
            return True

    return False


def render_board(board, side):
    lines = ["   1 2 3 4 5 6 7 8 9  (Black)"]
    for rank in range(9, -1, -1):
        row = " ".join(board[rank])
        lines.append(f"{rank}  {row}")
        if rank == 5:
            lines.append("   ~~~~~~~~~~~~~~~~~  (River)")
    lines.append("   a b c d e f g h i")
    lines.append("   九八七六五四三二一  (Red)")
    lines.append(f"Side to move: {'Red (w)' if side == 'w' else 'Black (b)'}")
    return "\n".join(lines)


def cmd_book(args):
    with open(BOOK_PATH, encoding="utf-8") as f:
        data = json.load(f)
    moves = args.moves.strip().split() if args.moves.strip() else []
    key = " ".join(moves)
    board, side, cn_hist = apply_moves(START_FEN, moves)
    entry = data["book"].get(key)
    result = {
        "position_moves": key,
        "chinese_history": [cn for _, cn in cn_hist],
        "side_to_move": "red" if side == "w" else "black",
        "in_book": entry is not None,
        "total_master_games": entry["n"] if entry else 0,
        "candidates": [],
    }
    if entry:
        total = entry["n"]
        for m, cnt in entry["m"]:
            result["candidates"].append({
                "uci": m,
                "chinese": uci_to_chinese(board, m),
                "games": cnt,
                "pct": round(cnt / total * 100, 1),
            })
    print(json.dumps(result, ensure_ascii=False, indent=2))


def cmd_board(args):
    moves = args.moves.strip().split() if args.moves.strip() else []
    board, side, cn_hist = apply_moves(args.fen, moves)
    print(render_board(board, side))
    if cn_hist:
        formatted = []
        for i in range(0, len(cn_hist), 2):
            rnd = i // 2 + 1
            r_m, r_cn = cn_hist[i]
            if i + 1 < len(cn_hist):
                b_m, b_cn = cn_hist[i + 1]
                formatted.append(f"{rnd}. {r_cn}({r_m}) {b_cn}({b_m})")
            else:
                formatted.append(f"{rnd}. {r_cn}({r_m})")
        print("\nMoves:", "  ".join(formatted))


def cmd_analyze(args):
    if not shutil.which("node"):
        print(json.dumps({"error": "Node.js is required for engine analysis"}, ensure_ascii=False))
        sys.exit(1)

    js_code = r"""
const { Engine } = require(process.argv[1]);
const fen = process.argv[2];
const movesStr = process.argv[3].trim();
const depth = parseInt(process.argv[4], 10);

const origLog = console.log;
const searchLogs = [];
console.log = (...a) => searchLogs.push(a.join(" "));

const engine = new Engine();
engine.setBoard(fen);
if (movesStr) {
  engine.loadMoves(movesStr);
}
const currentFen = engine.generateFen();
const legal = engine.generateLegalMoves().map(m => engine.moveToString(m.move));
const side = engine.getSide() === engine.COLOR.RED ? "w" : "b";
const inCheck = engine.inCheck(engine.getSide()) ? true : false;
const isRep = engine.isRepetition() ? true : false;

let bestMoveStr = null;
if (legal.length > 0 && depth > 0) {
  const best = engine.search(depth);
  bestMoveStr = engine.moveToString(best);
}

let lastInfo = "";
for (let i = searchLogs.length - 1; i >= 0; i--) {
  if (searchLogs[i].startsWith("info ")) {
    lastInfo = searchLogs[i];
    break;
  }
}

origLog(JSON.stringify({
  fen: currentFen,
  side_to_move: side === "w" ? "red" : "black",
  in_check: inCheck,
  is_repetition: isRep,
  legal_move_count: legal.length,
  legal_moves: legal,
  best_move_uci: bestMoveStr,
  search_info: lastInfo
}));
"""
    proc = subprocess.run(
        ["node", "-e", js_code, ENGINE_PATH, args.fen, args.moves, str(args.depth)],
        capture_output=True,
        text=True,
        check=False,
    )
    if proc.returncode != 0:
        print(json.dumps({"error": proc.stderr.strip() or proc.stdout.strip()}, ensure_ascii=False))
        sys.exit(1)

    res = json.loads(proc.stdout.strip())
    board, fen_side = parse_fen(res["fen"])
    res["in_check"] = is_in_check(board, fen_side)
    if res["best_move_uci"]:
        res["best_move_chinese"] = uci_to_chinese(board, res["best_move_uci"])
    if not args.show_all_legal:
        res.pop("legal_moves", None)
    print(json.dumps(res, ensure_ascii=False, indent=2))


def cmd_puzzle(args):
    with open(PUZZLES_PATH, encoding="utf-8") as f:
        puzzles = json.load(f)
    if args.mate:
        target = f"Mate in {args.mate} move"
        puzzles = [p for p in puzzles if p["title"].startswith(target)]
    if not puzzles:
        print(json.dumps({"error": "No puzzles matched filter"}))
        sys.exit(1)
    idx = args.index % len(puzzles)
    p = puzzles[idx]
    board, side = parse_fen(p["fen"])
    print(f"[{p['id']}] {p['title']} | {p['source']}")
    print(f"FEN: {p['fen']}\n")
    print(render_board(board, side))


def main():
    parser = argparse.ArgumentParser(description="Xiangqi Master helper CLI")
    sub = parser.add_subparsers(dest="cmd", required=True)

    p_book = sub.add_parser("book", help="Query 40,711-game master opening book")
    p_book.add_argument("--moves", default="", help="Space-separated UCI moves from start")
    p_book.set_defaults(func=cmd_book)

    p_board = sub.add_parser("board", help="Render board and translate moves to Chinese notation")
    p_board.add_argument("--fen", default=START_FEN, help="Starting FEN")
    p_board.add_argument("--moves", default="", help="Space-separated UCI moves")
    p_board.set_defaults(func=cmd_board)

    p_an = sub.add_parser("analyze", help="Validate legal moves and search with Wukong engine")
    p_an.add_argument("--fen", default=START_FEN, help="Position FEN")
    p_an.add_argument("--moves", default="", help="Space-separated UCI moves from FEN")
    p_an.add_argument("--depth", type=int, default=4, help="Search depth (default 4, use 5-6 for tactics)")
    p_an.add_argument("--show-all-legal", action="store_true", help="Include full legal move list in JSON")
    p_an.set_defaults(func=cmd_analyze)

    p_pz = sub.add_parser("puzzle", help="Display a verified tactical checkmate puzzle")
    p_pz.add_argument("--mate", type=int, choices=[1, 2, 3, 4], help="Filter by mate-in-N")
    p_pz.add_argument("--index", type=int, default=0, help="Puzzle index")
    p_pz.set_defaults(func=cmd_puzzle)

    args = parser.parse_args()
    args.func(args)


if __name__ == "__main__":
    main()
