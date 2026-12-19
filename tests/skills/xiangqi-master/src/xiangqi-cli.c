/*
 * xiangqi-cli.c - Standalone C11 Xiangqi Master CLI for Android & macOS/Linux.
 *
 * Ports scripts/xiangqi_cli.py and assets/wukong.js (Wukong Xiangqi engine by
 * Code Monkey King) into a zero-dependency static binary with identical CLI
 * subcommands (book, board, analyze, puzzle, perft) and JSON/text output.
 */

#if defined(__APPLE__)
#define _DARWIN_C_SOURCE
#else
#define _XOPEN_SOURCE 700
#endif

#include <ctype.h>
#include <errno.h>
#include <limits.h>
#include <math.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>

#if defined(__APPLE__)
#include <mach-o/dyld.h>
#endif

static const char *START_FEN =
    "rnbakabnr/9/1c5c1/p1p1p1p1p/9/9/P1P1P1P1P/1C5C1/9/RNBAKABNR w - - 0 1";

/* =========================================================================
 * Timing helper
 * ========================================================================= */

static int64_t now_ms(void) {
  struct timespec ts;
  clock_gettime(CLOCK_MONOTONIC, &ts);
  return (int64_t)ts.tv_sec * 1000 + (int64_t)(ts.tv_nsec / 1000000);
}

/* =========================================================================
 * Asset path resolution
 * ========================================================================= */

static bool file_exists(const char *path) {
  struct stat st;
  return stat(path, &st) == 0 && S_ISREG(st.st_mode);
}

static bool resolve_asset_path(const char *argv0, const char *asset_name,
                               char *out, size_t out_sz) {
  char exe_path[PATH_MAX];
  bool have_exe = false;

#if defined(__linux__)
  ssize_t n = readlink("/proc/self/exe", exe_path, sizeof(exe_path) - 1);
  if (n > 0) {
    exe_path[n] = '\0';
    have_exe = true;
  }
#elif defined(__APPLE__)
  uint32_t sz = (uint32_t)sizeof(exe_path);
  if (_NSGetExecutablePath(exe_path, &sz) == 0) {
    char resolved[PATH_MAX];
    if (realpath(exe_path, resolved) != NULL) {
      snprintf(exe_path, sizeof(exe_path), "%s", resolved);
    }
    have_exe = true;
  }
#endif

  if (!have_exe && argv0 != NULL && argv0[0] != '\0') {
    char resolved[PATH_MAX];
    if (realpath(argv0, resolved) != NULL) {
      snprintf(exe_path, sizeof(exe_path), "%s", resolved);
      have_exe = true;
    } else {
      snprintf(exe_path, sizeof(exe_path), "%s", argv0);
      have_exe = true;
    }
  }

  if (have_exe) {
    char dir[PATH_MAX];
    snprintf(dir, sizeof(dir), "%s", exe_path);
    char *slash = strrchr(dir, '/');
    if (slash != NULL) {
      *slash = '\0';
      /* Check <exe_dir>/../assets/<asset_name> */
      char *parent_slash = strrchr(dir, '/');
      if (parent_slash != NULL) {
        char parent[PATH_MAX];
        size_t plen = (size_t)(parent_slash - dir);
        if (plen == 0) {
          parent[0] = '/';
          parent[1] = '\0';
        } else {
          if (plen >= sizeof(parent)) plen = sizeof(parent) - 1;
          memcpy(parent, dir, plen);
          parent[plen] = '\0';
        }
        snprintf(out, out_sz, "%s/assets/%s", parent, asset_name);
        if (file_exists(out)) return true;
      }
      /* Check <exe_dir>/assets/<asset_name> */
      snprintf(out, out_sz, "%s/assets/%s", dir, asset_name);
      if (file_exists(out)) return true;
    }
  }

  /* Fallback to CWD-relative paths */
  snprintf(out, out_sz, "assets/%s", asset_name);
  if (file_exists(out)) return true;

  snprintf(out, out_sz, "../assets/%s", asset_name);
  if (file_exists(out)) return true;

  return false;
}

static char *read_entire_file(const char *path, size_t *out_len) {
  FILE *fp = fopen(path, "rb");
  if (!fp) return NULL;
  if (fseek(fp, 0, SEEK_END) != 0) {
    fclose(fp);
    return NULL;
  }
  long sz = ftell(fp);
  if (sz < 0) {
    fclose(fp);
    return NULL;
  }
  if (fseek(fp, 0, SEEK_SET) != 0) {
    fclose(fp);
    return NULL;
  }
  char *buf = (char *)malloc((size_t)sz + 1);
  if (!buf) {
    fclose(fp);
    return NULL;
  }
  size_t nread = fread(buf, 1, (size_t)sz, fp);
  fclose(fp);
  buf[nread] = '\0';
  if (out_len) *out_len = nread;
  return buf;
}

/* =========================================================================
 * JSON output escaping helper
 * ========================================================================= */

static void print_json_string(const char *s) {
  putchar('"');
  for (; *s != '\0'; s++) {
    unsigned char c = (unsigned char)*s;
    switch (c) {
      case '"': fputs("\\\"", stdout); break;
      case '\\': fputs("\\\\", stdout); break;
      case '\b': fputs("\\b", stdout); break;
      case '\f': fputs("\\f", stdout); break;
      case '\n': fputs("\\n", stdout); break;
      case '\r': fputs("\\r", stdout); break;
      case '\t': fputs("\\t", stdout); break;
      default:
        if (c < 0x20) {
          printf("\\u%04x", c);
        } else {
          putchar((int)c);
        }
        break;
    }
  }
  putchar('"');
}

/* =========================================================================
 * Simple 10x9 board & Chinese traditional notation (matches xiangqi_cli.py)
 * ========================================================================= */

static const char *RED_FILES[9] = {
    "九", "八", "七", "六", "五", "四", "三", "二", "一"};
static const char *BLACK_FILES[9] = {
    "1", "2", "3", "4", "5", "6", "7", "8", "9"};
static const char *CN_NUMS[10] = {
    "", "一", "二", "三", "四", "五", "六", "七", "八", "九"};

static const char *piece_to_cn(char piece) {
  switch (piece) {
    case 'K': return "帅";
    case 'A': return "仕";
    case 'B':
    case 'E': return "相";
    case 'N':
    case 'H': return "马";
    case 'R': return "车";
    case 'C': return "炮";
    case 'P': return "兵";
    case 'k': return "将";
    case 'a': return "士";
    case 'b':
    case 'e': return "象";
    case 'n':
    case 'h': return "马";
    case 'r': return "车";
    case 'c': return "炮";
    case 'p': return "卒";
    default: return "?";
  }
}

static void parse_fen_simple(const char *fen, char board[10][9], char *side) {
  for (int r = 0; r < 10; r++) {
    for (int c = 0; c < 9; c++) {
      board[r][c] = '.';
    }
  }
  *side = 'w';

  const char *p = fen;
  while (*p && isspace((unsigned char)*p)) p++;

  int rank = 9;
  int col = 0;
  while (*p && !isspace((unsigned char)*p)) {
    if (*p == '/') {
      rank--;
      col = 0;
    } else if (*p >= '1' && *p <= '9') {
      col += (*p - '0');
    } else if (isalpha((unsigned char)*p)) {
      if (rank >= 0 && rank < 10 && col >= 0 && col < 9) {
        board[rank][col] = *p;
      }
      col++;
    }
    p++;
  }

  while (*p && isspace((unsigned char)*p)) p++;
  if (*p == 'b' || *p == 'w' || *p == 'r') {
    *side = (*p == 'b') ? 'b' : 'w';
  }
}

static bool sq_to_rc(const char *sq, int *rank, int *col) {
  if (sq[0] < 'a' || sq[0] > 'i' || sq[1] < '0' || sq[1] > '9') return false;
  *col = sq[0] - 'a';
  *rank = sq[1] - '0';
  return true;
}

static void uci_to_chinese(const char board[10][9], const char *move,
                           char *out, size_t out_sz) {
  if (strlen(move) != 4) {
    snprintf(out, out_sz, "%s", move);
    return;
  }
  int r1 = 0, c1 = 0, r2 = 0, c2 = 0;
  if (!sq_to_rc(move, &r1, &c1) || !sq_to_rc(move + 2, &r2, &c2)) {
    snprintf(out, out_sz, "%s", move);
    return;
  }
  char piece = board[r1][c1];
  if (piece == '.') {
    snprintf(out, out_sz, "%s", move);
    return;
  }

  bool is_red = (piece >= 'A' && piece <= 'Z');
  char up = (char)toupper((unsigned char)piece);
  const char *name = piece_to_cn(piece);

  /* Check if another same-type piece is on the same file */
  int same_count = 0;
  int min_r = 10, max_r = -1;
  for (int r = 0; r < 10; r++) {
    if (board[r][c1] == piece) {
      same_count++;
      if (r < min_r) min_r = r;
      if (r > max_r) max_r = r;
    }
  }

  const char *prefix = NULL;
  if (same_count == 2 && up != 'A' && up != 'B' && up != 'E' && up != 'K') {
    int front_rank = is_red ? max_r : min_r;
    prefix = (r1 == front_rank) ? "前" : "后";
  }

  const char *src_f = is_red ? RED_FILES[c1] : BLACK_FILES[c1];
  const char *dst_f = is_red ? RED_FILES[c2] : BLACK_FILES[c2];
  int dr = is_red ? (r2 - r1) : (r1 - r2);

  const char *action = "平";
  char target_buf[16];
  const char *target = dst_f;
  bool diag_piece = (up == 'N' || up == 'H' || up == 'B' || up == 'E' || up == 'A');

  if (dr == 0) {
    action = "平";
    target = dst_f;
  } else if (dr > 0) {
    action = "进";
    if (diag_piece) {
      target = dst_f;
    } else if (is_red) {
      target = (dr >= 1 && dr <= 9) ? CN_NUMS[dr] : "";
    } else {
      snprintf(target_buf, sizeof(target_buf), "%d", dr);
      target = target_buf;
    }
  } else {
    action = "退";
    int adr = -dr;
    if (diag_piece) {
      target = dst_f;
    } else if (is_red) {
      target = (adr >= 1 && adr <= 9) ? CN_NUMS[adr] : "";
    } else {
      snprintf(target_buf, sizeof(target_buf), "%d", adr);
      target = target_buf;
    }
  }

  if (prefix) {
    snprintf(out, out_sz, "%s%s%s%s", prefix, name, action, target);
  } else {
    snprintf(out, out_sz, "%s%s%s%s", name, src_f, action, target);
  }
}

static void render_board(const char board[10][9], char side) {
  puts("   1 2 3 4 5 6 7 8 9  (Black)");
  for (int rank = 9; rank >= 0; rank--) {
    printf("%d  ", rank);
    for (int col = 0; col < 9; col++) {
      putchar(board[rank][col]);
      if (col < 8) putchar(' ');
    }
    putchar('\n');
    if (rank == 5) {
      puts("   ~~~~~~~~~~~~~~~~~  (River)");
    }
  }
  puts("   a b c d e f g h i");
  puts("   九八七六五四三二一  (Red)");
  printf("Side to move: %s\n", (side == 'w') ? "Red (w)" : "Black (b)");
}

typedef struct {
  char uci[8];
  char cn[32];
} MoveHistoryItem;

static int parse_move_tokens(const char *moves_str, char out_moves[][8],
                             int max_moves) {
  int count = 0;
  const char *p = moves_str;
  while (*p && count < max_moves) {
    while (*p && isspace((unsigned char)*p)) p++;
    if (!*p) break;
    int len = 0;
    while (*p && !isspace((unsigned char)*p)) {
      if (len < 7) out_moves[count][len++] = *p;
      p++;
    }
    out_moves[count][len] = '\0';
    if (len > 0) count++;
  }
  return count;
}

static int apply_moves_simple(const char *fen, const char *moves_str,
                              char board[10][9], char *side,
                              MoveHistoryItem *hist, int max_hist) {
  parse_fen_simple(fen, board, side);
  if (!moves_str || !*moves_str) return 0;

  char tokens[512][8];
  int n = parse_move_tokens(moves_str, tokens, 512);
  int hcount = 0;

  for (int i = 0; i < n; i++) {
    char cn[32];
    uci_to_chinese(board, tokens[i], cn, sizeof(cn));
    if (hist && hcount < max_hist) {
      snprintf(hist[hcount].uci, sizeof(hist[hcount].uci), "%s", tokens[i]);
      snprintf(hist[hcount].cn, sizeof(hist[hcount].cn), "%s", cn);
      hcount++;
    }
    int r1 = 0, c1 = 0, r2 = 0, c2 = 0;
    if (strlen(tokens[i]) == 4 && sq_to_rc(tokens[i], &r1, &c1) &&
        sq_to_rc(tokens[i] + 2, &r2, &c2)) {
      board[r2][c2] = board[r1][c1];
      board[r1][c1] = '.';
      *side = (*side == 'w') ? 'b' : 'w';
    }
  }
  return hcount;
}

/* =========================================================================
 * Minimal JSON scanner for opening_book.json & tactical_puzzles.json
 * ========================================================================= */

typedef struct {
  const char *s;
  size_t pos;
  size_t len;
} JsonScanner;

static void js_skip_ws(JsonScanner *sc) {
  while (sc->pos < sc->len) {
    char c = sc->s[sc->pos];
    if (c == ' ' || c == '\t' || c == '\r' || c == '\n') {
      sc->pos++;
    } else {
      break;
    }
  }
}

static bool js_expect(JsonScanner *sc, char ch) {
  js_skip_ws(sc);
  if (sc->pos < sc->len && sc->s[sc->pos] == ch) {
    sc->pos++;
    return true;
  }
  return false;
}

static bool js_parse_string(JsonScanner *sc, char *out, size_t out_sz) {
  js_skip_ws(sc);
  if (sc->pos >= sc->len || sc->s[sc->pos] != '"') return false;
  sc->pos++;
  size_t w = 0;
  while (sc->pos < sc->len) {
    char c = sc->s[sc->pos++];
    if (c == '"') {
      if (out && out_sz > 0) out[w] = '\0';
      return true;
    }
    if (c == '\\') {
      if (sc->pos >= sc->len) return false;
      char esc = sc->s[sc->pos++];
      char decoded = esc;
      switch (esc) {
        case '"': decoded = '"'; break;
        case '\\': decoded = '\\'; break;
        case '/': decoded = '/'; break;
        case 'b': decoded = '\b'; break;
        case 'f': decoded = '\f'; break;
        case 'n': decoded = '\n'; break;
        case 'r': decoded = '\r'; break;
        case 't': decoded = '\t'; break;
        case 'u': {
          if (sc->pos + 4 > sc->len) return false;
          unsigned int cp = 0;
          for (int i = 0; i < 4; i++) {
            char h = sc->s[sc->pos++];
            cp <<= 4;
            if (h >= '0' && h <= '9') cp |= (unsigned int)(h - '0');
            else if (h >= 'a' && h <= 'f') cp |= (unsigned int)(h - 'a' + 10);
            else if (h >= 'A' && h <= 'F') cp |= (unsigned int)(h - 'A' + 10);
            else return false;
          }
          if (out && out_sz > 0) {
            if (cp < 0x80) {
              if (w + 1 < out_sz) out[w++] = (char)cp;
            } else if (cp < 0x800) {
              if (w + 2 < out_sz) {
                out[w++] = (char)(0xC0 | (cp >> 6));
                out[w++] = (char)(0x80 | (cp & 0x3F));
              }
            } else {
              if (w + 3 < out_sz) {
                out[w++] = (char)(0xE0 | (cp >> 12));
                out[w++] = (char)(0x80 | ((cp >> 6) & 0x3F));
                out[w++] = (char)(0x80 | (cp & 0x3F));
              }
            }
          }
          continue;
        }
        default: break;
      }
      if (out && out_sz > 0 && w + 1 < out_sz) out[w++] = decoded;
    } else {
      if (out && out_sz > 0 && w + 1 < out_sz) out[w++] = c;
    }
  }
  return false;
}

static bool js_parse_int(JsonScanner *sc, int *out_val) {
  js_skip_ws(sc);
  if (sc->pos >= sc->len) return false;
  bool neg = false;
  if (sc->s[sc->pos] == '-') {
    neg = true;
    sc->pos++;
  }
  if (sc->pos >= sc->len || !isdigit((unsigned char)sc->s[sc->pos])) {
    return false;
  }
  long val = 0;
  while (sc->pos < sc->len && isdigit((unsigned char)sc->s[sc->pos])) {
    val = val * 10 + (sc->s[sc->pos++] - '0');
  }
  if (out_val) *out_val = (int)(neg ? -val : val);
  return true;
}

static bool js_skip_value(JsonScanner *sc) {
  js_skip_ws(sc);
  if (sc->pos >= sc->len) return false;
  char c = sc->s[sc->pos];
  if (c == '"') {
    return js_parse_string(sc, NULL, 0);
  }
  if (c == '{') {
    sc->pos++;
    js_skip_ws(sc);
    if (sc->pos < sc->len && sc->s[sc->pos] == '}') {
      sc->pos++;
      return true;
    }
    while (sc->pos < sc->len) {
      if (!js_parse_string(sc, NULL, 0)) return false;
      if (!js_expect(sc, ':')) return false;
      if (!js_skip_value(sc)) return false;
      js_skip_ws(sc);
      if (sc->pos < sc->len && sc->s[sc->pos] == ',') {
        sc->pos++;
        continue;
      }
      if (sc->pos < sc->len && sc->s[sc->pos] == '}') {
        sc->pos++;
        return true;
      }
      return false;
    }
    return false;
  }
  if (c == '[') {
    sc->pos++;
    js_skip_ws(sc);
    if (sc->pos < sc->len && sc->s[sc->pos] == ']') {
      sc->pos++;
      return true;
    }
    while (sc->pos < sc->len) {
      if (!js_skip_value(sc)) return false;
      js_skip_ws(sc);
      if (sc->pos < sc->len && sc->s[sc->pos] == ',') {
        sc->pos++;
        continue;
      }
      if (sc->pos < sc->len && sc->s[sc->pos] == ']') {
        sc->pos++;
        return true;
      }
      return false;
    }
    return false;
  }
  /* number, true, false, null */
  while (sc->pos < sc->len) {
    char ch = sc->s[sc->pos];
    if (ch == ',' || ch == '}' || ch == ']' || isspace((unsigned char)ch)) {
      break;
    }
    sc->pos++;
  }
  return true;
}

/* =========================================================================
 * Wukong Xiangqi Engine (exact 11x14 mailbox port of assets/wukong.js)
 * ========================================================================= */

enum {
  RED = 0,
  BLACK = 1,
  NO_COLOR = 2
};

enum {
  EMPTY = 0,
  RED_PAWN = 1,
  RED_ADVISOR = 2,
  RED_BISHOP = 3,
  RED_KNIGHT = 4,
  RED_CANNON = 5,
  RED_ROOK = 6,
  RED_KING = 7,
  BLACK_PAWN = 8,
  BLACK_ADVISOR = 9,
  BLACK_BISHOP = 10,
  BLACK_KNIGHT = 11,
  BLACK_CANNON = 12,
  BLACK_ROOK = 13,
  BLACK_KING = 14,
  OFFBOARD = 15
};

enum {
  PAWN = 16,
  ADVISOR = 17,
  BISHOP = 18,
  KNIGHT = 19,
  CANNON = 20,
  ROOK = 21,
  KING = 22
};

#define BOARD_SIZE 154
#define MAX_PLY 64
#define MAX_MOVES 256
#define MAX_STACK 2048
#define ENGINE_INFINITY 50000
#define MATE_VALUE 49000
#define MATE_SCORE 48000
#define DO_NULL 1
#define NO_NULL 0
#define ALL_MOVES 0
#define ONLY_CAPTURES 1
#define NO_HASH 100000
#define HASH_EXACT 0
#define HASH_ALPHA 1
#define HASH_BETA 2
#define DEFAULT_HASH_ENTRIES 838860

static const int PIECE_TYPE[16] = {
    0,
    PAWN, ADVISOR, BISHOP, KNIGHT, CANNON, ROOK, KING,
    PAWN, ADVISOR, BISHOP, KNIGHT, CANNON, ROOK, KING,
    0};

static const int PIECE_COLOR[16] = {
    NO_COLOR,
    RED, RED, RED, RED, RED, RED, RED,
    BLACK, BLACK, BLACK, BLACK, BLACK, BLACK, BLACK,
    NO_COLOR};

static const char *COORDINATES[BOARD_SIZE] = {
    "xx","xx","xx","xx","xx","xx","xx","xx","xx","xx","xx",
    "xx","xx","xx","xx","xx","xx","xx","xx","xx","xx","xx",
    "xx","a9","b9","c9","d9","e9","f9","g9","h9","i9","xx",
    "xx","a8","b8","c8","d8","e8","f8","g8","h8","i8","xx",
    "xx","a7","b7","c7","d7","e7","f7","g7","h7","i7","xx",
    "xx","a6","b6","c6","d6","e6","f6","g6","h6","i6","xx",
    "xx","a5","b5","c5","d5","e5","f5","g5","h5","i5","xx",
    "xx","a4","b4","c4","d4","e4","f4","g4","h4","i4","xx",
    "xx","a3","b3","c3","d3","e3","f3","g3","h3","i3","xx",
    "xx","a2","b2","c2","d2","e2","f2","g2","h2","i2","xx",
    "xx","a1","b1","c1","d1","e1","f1","g1","h1","i1","xx",
    "xx","a0","b0","c0","d0","e0","f0","g0","h0","i0","xx",
    "xx","xx","xx","xx","xx","xx","xx","xx","xx","xx","xx",
    "xx","xx","xx","xx","xx","xx","xx","xx","xx","xx","xx"
};

static const char PIECE_TO_CHAR[15] = {
    '.', 'P', 'A', 'B', 'N', 'C', 'R', 'K', 'p', 'a', 'b', 'n', 'c', 'r', 'k'};

enum {
  DIR_UP = -11,
  DIR_DOWN = 11,
  DIR_LEFT = -1,
  DIR_RIGHT = 1
};

static const int ORTHOGONALS[4] = {DIR_LEFT, DIR_RIGHT, DIR_UP, DIR_DOWN};
static const int DIAGONALS[4] = {
    DIR_UP + DIR_LEFT, DIR_UP + DIR_RIGHT,
    DIR_DOWN + DIR_LEFT, DIR_DOWN + DIR_RIGHT};

static const int PAWN_ATTACK_OFFSETS[2][3] = {
    {DIR_DOWN, DIR_LEFT, DIR_RIGHT},
    {DIR_UP, DIR_LEFT, DIR_RIGHT}};

static const int KNIGHT_ATTACK_OFFSETS[4][2] = {
    {DIR_UP + DIR_UP + DIR_LEFT, DIR_LEFT + DIR_LEFT + DIR_UP},
    {DIR_UP + DIR_UP + DIR_RIGHT, DIR_RIGHT + DIR_RIGHT + DIR_UP},
    {DIR_DOWN + DIR_DOWN + DIR_LEFT, DIR_LEFT + DIR_LEFT + DIR_DOWN},
    {DIR_RIGHT + DIR_RIGHT + DIR_DOWN, DIR_DOWN + DIR_DOWN + DIR_RIGHT}};

static const int PAWN_MOVE_OFFSETS[2][3] = {
    {DIR_UP, DIR_LEFT, DIR_RIGHT},
    {DIR_DOWN, DIR_LEFT, DIR_RIGHT}};

static const int KNIGHT_MOVE_OFFSETS[4][2] = {
    {DIR_LEFT + DIR_LEFT + DIR_UP, DIR_LEFT + DIR_LEFT + DIR_DOWN},
    {DIR_RIGHT + DIR_RIGHT + DIR_UP, DIR_RIGHT + DIR_RIGHT + DIR_DOWN},
    {DIR_UP + DIR_UP + DIR_LEFT, DIR_UP + DIR_UP + DIR_RIGHT},
    {DIR_DOWN + DIR_DOWN + DIR_LEFT, DIR_DOWN + DIR_DOWN + DIR_RIGHT}};

static const int BISHOP_MOVE_OFFSETS[4] = {
    (DIR_UP + DIR_LEFT) * 2, (DIR_UP + DIR_RIGHT) * 2,
    (DIR_DOWN + DIR_LEFT) * 2, (DIR_DOWN + DIR_RIGHT) * 2};

static const uint8_t BOARD_ZONES[2][BOARD_SIZE] = {
  {
    0,0,0,0,0,0,0,0,0,0,0,
    0,0,0,0,0,0,0,0,0,0,0,
    0,0,0,0,0,0,0,0,0,0,0,
    0,0,0,0,0,0,0,0,0,0,0,
    0,0,0,0,0,0,0,0,0,0,0,
    0,0,0,0,0,0,0,0,0,0,0,
    0,0,0,0,0,0,0,0,0,0,0,
    0,1,1,1,1,1,1,1,1,1,0,
    0,1,1,1,1,1,1,1,1,1,0,
    0,1,1,1,2,2,2,1,1,1,0,
    0,1,1,1,2,2,2,1,1,1,0,
    0,1,1,1,2,2,2,1,1,1,0,
    0,0,0,0,0,0,0,0,0,0,0,
    0,0,0,0,0,0,0,0,0,0,0
  },
  {
    0,0,0,0,0,0,0,0,0,0,0,
    0,0,0,0,0,0,0,0,0,0,0,
    0,1,1,1,2,2,2,1,1,1,0,
    0,1,1,1,2,2,2,1,1,1,0,
    0,1,1,1,2,2,2,1,1,1,0,
    0,1,1,1,1,1,1,1,1,1,0,
    0,1,1,1,1,1,1,1,1,1,0,
    0,0,0,0,0,0,0,0,0,0,0,
    0,0,0,0,0,0,0,0,0,0,0,
    0,0,0,0,0,0,0,0,0,0,0,
    0,0,0,0,0,0,0,0,0,0,0,
    0,0,0,0,0,0,0,0,0,0,0,
    0,0,0,0,0,0,0,0,0,0,0,
    0,0,0,0,0,0,0,0,0,0,0
  }
};

static const int EVALUATE_TYPES[7] = {1, 0, 0, 1, 1, 1, 0};

static const int MATERIAL_WEIGHTS[15] = {
    0, 30, 120, 120, 270, 285, 600, 6000,
    -30, -120, -120, -270, -285, -600, -6000};

static const int16_t PST_PAWN[BOARD_SIZE] = {
    0,  0,  0,  0,  0,  0,  0,  0,  0,  0,  0,
    0,  0,  0,  0,  0,  0,  0,  0,  0,  0,  0,
    0,  0,  3,  6,  9, 12,  9,  6,  3,  0,  0,
    0, 18, 36, 56, 80,120, 80, 56, 36, 18,  0,
    0, 14, 26, 42, 60, 80, 60, 42, 26, 14,  0,
    0, 10, 20, 30, 34, 40, 34, 30, 20, 10,  0,
    0,  6, 12, 18, 18, 20, 18, 18, 12,  6,  0,
    0,  2,  0,  8,  0,  8,  0,  8,  0,  2,  0,
    0,  0,  0, -2,  0,  4,  0, -2,  0,  0,  0,
    0,  0,  0,  0,  0,  0,  0,  0,  0,  0,  0,
    0,  0,  0,  0,  0,  0,  0,  0,  0,  0,  0,
    0,  0,  0,  0,  0,  0,  0,  0,  0,  0,  0,
    0,  0,  0,  0,  0,  0,  0,  0,  0,  0,  0,
    0,  0,  0,  0,  0,  0,  0,  0,  0,  0,  0
};

static const int16_t PST_KNIGHT[BOARD_SIZE] = {
    0,  0,  0,  0,  0,  0,  0,  0,  0,  0,  0,
    0,  0,  0,  0,  0,  0,  0,  0,  0,  0,  0,
    0,  4,  8, 16, 12,  4, 12, 16,  8,  4,  0,
    0,  4, 10, 28, 16,  8, 16, 28, 10,  4,  0,
    0, 12, 14, 16, 20, 18, 20, 16, 14, 12,  0,
    0,  8, 24, 18, 24, 20, 24, 18, 24,  8,  0,
    0,  6, 16, 14, 18, 16, 18, 14, 16,  6,  0,
    0,  4, 12, 16, 14, 12, 14, 16, 12,  4,  0,
    0,  2,  6,  8,  6, 10,  6,  8,  6,  2,  0,
    0,  4,  2,  8,  8,  4,  8,  8,  2,  4,  0,
    0,  0,  2,  4,  4, -2,  4,  4,  2,  0,  0,
    0,  0, -4,  0,  0,  0,  0,  0, -4,  0,  0,
    0,  0,  0,  0,  0,  0,  0,  0,  0,  0,  0,
    0,  0,  0,  0,  0,  0,  0,  0,  0,  0,  0
};

static const int16_t PST_CANNON[BOARD_SIZE] = {
    0,  0,  0,  0,  0,  0,  0,  0,  0,  0,  0,
    0,  0,  0,  0,  0,  0,  0,  0,  0,  0,  0,
    0,  6,  4,  0,-10,-12,-10,  0,  4,  6,  0,
    0,  2,  2,  0, -4,-14, -4,  0,  2,  2,  0,
    0,  2,  2,  0,-10, -8,-10,  0,  2,  2,  0,
    0,  0,  0, -2,  4, 10,  4, -2,  0,  0,  0,
    0,  0,  0,  0,  2,  8,  2,  0,  0,  0,  0,
    0, -2,  0,  4,  2,  6,  2,  4,  0, -2,  0,
    0,  0,  0,  0,  2,  4,  2,  0,  0,  0,  0,
    0,  4,  0,  8,  6, 10,  6,  8,  0,  4,  0,
    0,  0,  2,  4,  6,  6,  6,  4,  2,  0,  0,
    0,  0,  0,  2,  6,  6,  6,  2,  0,  0,  0,
    0,  0,  0,  0,  0,  0,  0,  0,  0,  0,  0,
    0,  0,  0,  0,  0,  0,  0,  0,  0,  0,  0
};

static const int16_t PST_ROOK[BOARD_SIZE] = {
    0,  0,  0,  0,  0,  0,  0,  0,  0,  0,  0,
    0,  0,  0,  0,  0,  0,  0,  0,  0,  0,  0,
    0, 14, 14, 12, 18, 16, 18, 12, 14, 14,  0,
    0, 16, 20, 18, 24, 26, 24, 18, 20, 16,  0,
    0, 12, 12, 12, 18, 18, 18, 12, 12, 12,  0,
    0, 12, 18, 16, 22, 22, 22, 16, 18, 12,  0,
    0, 12, 14, 12, 18, 18, 18, 12, 14, 12,  0,
    0, 12, 16, 14, 20, 20, 20, 14, 16, 12,  0,
    0,  6, 10,  8, 14, 14, 14,  8, 10,  6,  0,
    0,  4,  8,  6, 14, 12, 14,  6,  8,  4,  0,
    0,  8,  4,  8, 16,  8, 16,  8,  4,  8,  0,
    0, -2, 10,  6, 14, 12, 14,  6, 10, -2,  0,
    0,  0,  0,  0,  0,  0,  0,  0,  0,  0,  0,
    0,  0,  0,  0,  0,  0,  0,  0,  0,  0,  0
};

static const int16_t *const PST[7] = {
    PST_PAWN, NULL, NULL, PST_KNIGHT, PST_CANNON, PST_ROOK, NULL};

static const uint8_t MIRROR_SQUARE[BOARD_SIZE] = {
    0,   0,   0,   0,   0,   0,   0,   0,   0,   0,   0,
    0,   0,   0,   0,   0,   0,   0,   0,   0,   0,   0,
    0, 122, 123, 124, 125, 126, 127, 128, 129, 130,   0,
    0, 111, 112, 113, 114, 115, 116, 117, 118, 119,   0,
    0, 100, 101, 102, 103, 104, 105, 106, 107, 108,   0,
    0,  89,  90,  91,  92,  93,  94,  95,  96,  97,   0,
    0,  78,  79,  80,  81,  82,  83,  84,  85,  86,   0,
    0,  67,  68,  69,  70,  71,  72,  73,  74,  75,   0,
    0,  56,  57,  58,  59,  60,  61,  62,  63,  64,   0,
    0,  45,  46,  47,  48,  49,  50,  51,  52,  53,   0,
    0,  34,  35,  36,  37,  38,  39,  40,  41,  42,   0,
    0,  23,  24,  25,  26,  27,  28,  29,  30,  31,   0,
    0,   0,   0,   0,   0,   0,   0,   0,   0,   0,   0,
    0,   0,   0,   0,   0,   0,   0,   0,   0,   0,   0
};

static const int16_t MVV_LVA[15 * 15] = {
    0,   0,   0,   0,   0,   0,   0,   0,    0,   0,   0,   0,   0,   0,   0,
    0,   0,   0,   0,   0,   0,   0,   0,  106, 206, 306, 406, 506, 606, 706,
    0,   0,   0,   0,   0,   0,   0,   0,  105, 205, 305, 405, 505, 605, 705,
    0,   0,   0,   0,   0,   0,   0,   0,  104, 204, 304, 404, 504, 604, 704,
    0,   0,   0,   0,   0,   0,   0,   0,  103, 203, 303, 403, 503, 603, 703,
    0,   0,   0,   0,   0,   0,   0,   0,  102, 202, 302, 402, 502, 602, 702,
    0,   0,   0,   0,   0,   0,   0,   0,  101, 201, 301, 401, 501, 601, 701,
    0,   0,   0,   0,   0,   0,   0,   0,  100, 200, 300, 400, 500, 600, 700,

    0, 106, 206, 306, 406, 506, 606, 706,    0,   0,   0,   0,   0,   0,   0,
    0, 105, 205, 305, 405, 505, 605, 705,    0,   0,   0,   0,   0,   0,   0,
    0, 104, 204, 304, 404, 504, 604, 704,    0,   0,   0,   0,   0,   0,   0,
    0, 103, 203, 303, 403, 503, 603, 705,    0,   0,   0,   0,   0,   0,   0,
    0, 102, 202, 302, 402, 502, 602, 704,    0,   0,   0,   0,   0,   0,   0,
    0, 101, 201, 301, 401, 501, 601, 703,    0,   0,   0,   0,   0,   0,   0,
    0, 100, 200, 300, 400, 500, 600, 700,    0,   0,   0,   0,   0,   0,   0
};

typedef struct {
  int32_t move;
  int32_t score;
} MoveItem;

typedef struct {
  MoveItem items[MAX_MOVES];
  int count;
} MoveList;

typedef struct {
  int32_t move;
  int32_t hash_key;
  int16_t sixty;
  uint8_t side;
} MoveUndo;

typedef struct {
  int32_t hash_key;
  int32_t best_move;
  int16_t score;
  uint8_t depth;
  uint8_t flag;
} TTEntry;

typedef struct {
  uint8_t board[BOARD_SIZE];
  int side;
  int sixty;
  int32_t hash_key;
  int king_square[2];
  int search_ply;
  int game_ply;

  MoveUndo move_stack[MAX_STACK];
  int move_stack_len;
  int32_t repetition_table[MAX_STACK];

  int32_t piece_keys[15 * BOARD_SIZE];
  int32_t side_key;

  TTEntry *hash_table;
  size_t hash_entries;

  int64_t nodes;
  int follow_pv;
  int32_t pv_table[MAX_PLY * MAX_PLY];
  int pv_length[MAX_PLY];
  int32_t killer_moves[2 * MAX_PLY];
  int32_t history_moves[15 * BOARD_SIZE];

  char last_info[1024];
} Engine;

static inline int32_t encode_move(int src, int dst, int src_p, int dst_p, int cap) {
  return (src) | (dst << 8) | (src_p << 16) | (dst_p << 20) | (cap << 24);
}
static inline int get_src_sq(int32_t m) { return m & 0xFF; }
static inline int get_dst_sq(int32_t m) { return (m >> 8) & 0xFF; }
static inline int get_src_piece(int32_t m) { return (m >> 16) & 0xF; }
static inline int get_dst_piece(int32_t m) { return (m >> 20) & 0xF; }
static inline int get_cap_flag(int32_t m) { return (m >> 24) & 0x1; }

static int32_t xorshift32(int32_t *state) {
  uint32_t n = (uint32_t)(*state);
  n ^= n << 13;
  int32_t s = (int32_t)n;
  s ^= s >> 17;
  n = (uint32_t)s;
  n ^= n << 5;
  *state = (int32_t)n;
  return *state;
}

static void engine_init_keys(Engine *e) {
  int32_t rng = 1804289383;
  for (int i = 0; i < 15 * BOARD_SIZE; i++) {
    e->piece_keys[i] = xorshift32(&rng);
  }
  e->side_key = xorshift32(&rng);
}

static void engine_init(Engine *e) {
  memset(e, 0, sizeof(*e));
  engine_init_keys(e);
}

static void engine_free(Engine *e) {
  free(e->hash_table);
  e->hash_table = NULL;
  e->hash_entries = 0;
}

static bool engine_alloc_tt(Engine *e, size_t entries) {
  free(e->hash_table);
  e->hash_table = (TTEntry *)calloc(entries, sizeof(TTEntry));
  if (!e->hash_table) {
    e->hash_entries = 0;
    return false;
  }
  e->hash_entries = entries;
  return true;
}

static void engine_reset_board(Engine *e) {
  for (int rank = 0; rank < 14; rank++) {
    for (int file = 0; file < 11; file++) {
      int sq = rank * 11 + file;
      if (COORDINATES[sq][0] != 'x') {
        e->board[sq] = EMPTY;
      } else {
        e->board[sq] = OFFBOARD;
      }
    }
  }
  e->side = RED;
  e->sixty = 0;
  e->hash_key = 0;
  e->king_square[0] = 0;
  e->king_square[1] = 0;
  e->move_stack_len = 0;
  e->search_ply = 0;
  e->game_ply = 0;
  memset(e->repetition_table, 0, sizeof(e->repetition_table));
}

static int32_t engine_generate_hash_key(const Engine *e) {
  int32_t final_key = 0;
  for (int sq = 0; sq < BOARD_SIZE; sq++) {
    uint8_t p = e->board[sq];
    if (p != OFFBOARD && p != EMPTY) {
      final_key ^= e->piece_keys[p * BOARD_SIZE + sq];
    }
  }
  if (e->side == RED) final_key ^= e->side_key;
  return final_key;
}

static uint8_t char_to_piece(char c) {
  switch (c) {
    case 'P': return RED_PAWN;
    case 'A': return RED_ADVISOR;
    case 'B':
    case 'E': return RED_BISHOP;
    case 'N':
    case 'H': return RED_KNIGHT;
    case 'C': return RED_CANNON;
    case 'R': return RED_ROOK;
    case 'K': return RED_KING;
    case 'p': return BLACK_PAWN;
    case 'a': return BLACK_ADVISOR;
    case 'b':
    case 'e': return BLACK_BISHOP;
    case 'n':
    case 'h': return BLACK_KNIGHT;
    case 'c': return BLACK_CANNON;
    case 'r': return BLACK_ROOK;
    case 'k': return BLACK_KING;
    default: return EMPTY;
  }
}

static void engine_set_board(Engine *e, const char *fen) {
  engine_reset_board(e);
  while (*fen && isspace((unsigned char)*fen)) fen++;

  const char *p = fen;
  for (int rank = 2; rank < 12; rank++) {
    int file = 1;
    while (*p && *p != '/' && !isspace((unsigned char)*p)) {
      if (*p >= '1' && *p <= '9') {
        file += (*p - '0');
      } else {
        uint8_t pc = char_to_piece(*p);
        if (pc != EMPTY && file >= 1 && file <= 9) {
          int sq = rank * 11 + file;
          e->board[sq] = pc;
          if (pc == RED_KING) e->king_square[RED] = sq;
          else if (pc == BLACK_KING) e->king_square[BLACK] = sq;
        }
        file++;
      }
      p++;
    }
    if (*p == '/') p++;
  }

  /* Parse side to move */
  while (*p && isspace((unsigned char)*p)) p++;
  if (*p == 'b') {
    e->side = BLACK;
  } else {
    e->side = RED;
  }

  /* Parse optional halfmove clock (5th whitespace-separated field) */
  e->sixty = 0;
  const char *tok = fen;
  int field_idx = 0;
  while (*tok) {
    while (*tok && isspace((unsigned char)*tok)) tok++;
    if (!*tok) break;
    field_idx++;
    if (field_idx == 5) {
      e->sixty = atoi(tok);
      break;
    }
    while (*tok && !isspace((unsigned char)*tok)) tok++;
  }

  e->hash_key = engine_generate_hash_key(e);
}

static void engine_generate_fen(const Engine *e, char *out, size_t out_sz) {
  size_t w = 0;
  for (int rank = 2; rank < 12; rank++) {
    int empty = 0;
    for (int file = 1; file <= 9; file++) {
      uint8_t pc = e->board[rank * 11 + file];
      if (pc == EMPTY) {
        empty++;
      } else {
        if (empty > 0) {
          if (w + 1 < out_sz) out[w++] = (char)('0' + empty);
          empty = 0;
        }
        if (w + 1 < out_sz) out[w++] = PIECE_TO_CHAR[pc];
      }
    }
    if (empty > 0 && w + 1 < out_sz) {
      out[w++] = (char)('0' + empty);
    }
    if (rank < 11 && w + 1 < out_sz) {
      out[w++] = '/';
    }
  }
  snprintf(out + w, out_sz - w, " %c - - 0 1", (e->side == BLACK) ? 'b' : 'w');
}

static void move_to_string(int32_t move, char out[5]) {
  const char *s = COORDINATES[get_src_sq(move)];
  const char *d = COORDINATES[get_dst_sq(move)];
  out[0] = s[0];
  out[1] = s[1];
  out[2] = d[0];
  out[3] = d[1];
  out[4] = '\0';
}

static int engine_is_square_attacked(const Engine *e, int square, int color) {
  if (square <= 0 || square >= BOARD_SIZE) return 0;

  uint8_t knight_p = (color == RED) ? RED_KNIGHT : BLACK_KNIGHT;
  uint8_t rook_p = (color == RED) ? RED_ROOK : BLACK_ROOK;
  uint8_t king_p = (color == RED) ? RED_KING : BLACK_KING;
  uint8_t cannon_p = (color == RED) ? RED_CANNON : BLACK_CANNON;
  uint8_t pawn_p = (color == RED) ? RED_PAWN : BLACK_PAWN;

  /* Knights */
  for (int d = 0; d < 4; d++) {
    int leg = square + DIAGONALS[d];
    if (e->board[leg] == EMPTY) {
      if (e->board[square + KNIGHT_ATTACK_OFFSETS[d][0]] == knight_p ||
          e->board[square + KNIGHT_ATTACK_OFFSETS[d][1]] == knight_p) {
        return 1;
      }
    }
  }

  /* King, rooks & cannons */
  for (int d = 0; d < 4; d++) {
    int step = ORTHOGONALS[d];
    int target = square + step;
    int jump_over = 0;
    while (e->board[target] != OFFBOARD) {
      uint8_t tp = e->board[target];
      if (tp != EMPTY) {
        if (jump_over == 0) {
          if (tp == rook_p || tp == king_p) return 1;
          jump_over = 1;
        } else {
          if (tp == cannon_p) return 1;
          break;
        }
      }
      target += step;
    }
  }

  /* Pawns */
  for (int d = 0; d < 3; d++) {
    if (e->board[square + PAWN_ATTACK_OFFSETS[color][d]] == pawn_p) return 1;
  }

  return 0;
}

static inline void push_move(const Engine *e, MoveList *list, int src_sq,
                             int dst_sq, uint8_t src_p, uint8_t dst_p,
                             int only_captures) {
  if (dst_p == EMPTY || PIECE_COLOR[dst_p] == (e->side ^ 1)) {
    int32_t move = 0;
    if (dst_p != EMPTY) {
      move = encode_move(src_sq, dst_sq, src_p, dst_p, 1);
    } else if (!only_captures) {
      move = encode_move(src_sq, dst_sq, src_p, dst_p, 0);
    }
    if (move == 0) return;

    int32_t score = 0;
    if (get_cap_flag(move)) {
      score = MVV_LVA[src_p * 15 + dst_p] + 10000;
    } else {
      if (e->search_ply < MAX_PLY && e->killer_moves[e->search_ply] == move) {
        score = 9000;
      } else if (e->search_ply < MAX_PLY &&
                 e->killer_moves[MAX_PLY + e->search_ply] == move) {
        score = 8000;
      } else {
        score = e->history_moves[src_p * BOARD_SIZE + dst_sq];
      }
    }

    if (list->count < MAX_MOVES) {
      list->items[list->count].move = move;
      list->items[list->count].score = score;
      list->count++;
    }
  }
}

static void engine_generate_moves(const Engine *e, MoveList *list,
                                  int only_captures) {
  list->count = 0;
  int side = e->side;
  int opp = side ^ 1;

  for (int src = 23; src <= 130; src++) {
    uint8_t piece = e->board[src];
    if (piece == EMPTY || piece == OFFBOARD) continue;
    if (PIECE_COLOR[piece] != side) continue;

    int pt = PIECE_TYPE[piece];

    if (pt == PAWN) {
      for (int d = 0; d < 3; d++) {
        int dst = src + PAWN_MOVE_OFFSETS[side][d];
        uint8_t tp = e->board[dst];
        if (tp != OFFBOARD) {
          push_move(e, list, src, dst, piece, tp, only_captures);
        }
        if (BOARD_ZONES[side][src]) break;
      }
    } else if (pt == KING || pt == ADVISOR) {
      const int *offsets = (pt == KING) ? ORTHOGONALS : DIAGONALS;
      for (int d = 0; d < 4; d++) {
        int dst = src + offsets[d];
        if (BOARD_ZONES[side][dst] == 2) {
          push_move(e, list, src, dst, piece, e->board[dst], only_captures);
        }
      }
    } else if (pt == BISHOP) {
      for (int d = 0; d < 4; d++) {
        int dst = src + BISHOP_MOVE_OFFSETS[d];
        int eye = src + DIAGONALS[d];
        if (BOARD_ZONES[side][dst] && e->board[eye] == EMPTY) {
          push_move(e, list, src, dst, piece, e->board[dst], only_captures);
        }
      }
    } else if (pt == KNIGHT) {
      for (int d = 0; d < 4; d++) {
        int leg = src + ORTHOGONALS[d];
        if (e->board[leg] == EMPTY) {
          for (int k = 0; k < 2; k++) {
            int dst = src + KNIGHT_MOVE_OFFSETS[d][k];
            uint8_t tp = e->board[dst];
            if (tp != OFFBOARD) {
              push_move(e, list, src, dst, piece, tp, only_captures);
            }
          }
        }
      }
    } else if (pt == ROOK) {
      for (int d = 0; d < 4; d++) {
        int step = ORTHOGONALS[d];
        int dst = src + step;
        while (e->board[dst] != OFFBOARD) {
          uint8_t tp = e->board[dst];
          if (tp == EMPTY) {
            push_move(e, list, src, dst, piece, tp, only_captures);
          } else {
            if (PIECE_COLOR[tp] == opp) {
              push_move(e, list, src, dst, piece, tp, only_captures);
            }
            break;
          }
          dst += step;
        }
      }
    } else if (pt == CANNON) {
      for (int d = 0; d < 4; d++) {
        int step = ORTHOGONALS[d];
        int dst = src + step;
        int jump_over = 0;
        while (e->board[dst] != OFFBOARD) {
          uint8_t tp = e->board[dst];
          if (jump_over == 0) {
            if (tp == EMPTY) {
              push_move(e, list, src, dst, piece, tp, only_captures);
            } else {
              jump_over = 1;
            }
          } else {
            if (tp != EMPTY) {
              if (PIECE_COLOR[tp] == opp) {
                push_move(e, list, src, dst, piece, tp, only_captures);
              }
              break;
            }
          }
          dst += step;
        }
      }
    }
  }
}

static void engine_take_back(Engine *e) {
  e->search_ply--;
  e->game_ply--;
  e->move_stack_len--;

  const MoveUndo *u = &e->move_stack[e->move_stack_len];
  int32_t move = u->move;
  int src = get_src_sq(move);
  int dst = get_dst_sq(move);
  uint8_t src_p = (uint8_t)get_src_piece(move);
  uint8_t dst_p = (uint8_t)get_dst_piece(move);

  e->board[src] = src_p;
  e->board[dst] = get_cap_flag(move) ? dst_p : EMPTY;

  if (src_p == RED_KING || src_p == BLACK_KING) {
    e->king_square[e->side ^ 1] = src;
  }

  e->side ^= 1;
  e->sixty = u->sixty;
  e->hash_key = u->hash_key;
}

static int engine_make_move(Engine *e, int32_t move) {
  if (e->move_stack_len >= MAX_STACK - 1 || e->game_ply >= MAX_STACK - 1) {
    return 0;
  }

  e->search_ply++;
  e->game_ply++;
  e->repetition_table[e->game_ply] = e->hash_key;

  MoveUndo *u = &e->move_stack[e->move_stack_len++];
  u->move = move;
  u->hash_key = e->hash_key;
  u->sixty = (int16_t)e->sixty;
  u->side = (uint8_t)e->side;

  int src = get_src_sq(move);
  int dst = get_dst_sq(move);
  uint8_t src_p = (uint8_t)get_src_piece(move);
  uint8_t dst_p = (uint8_t)get_dst_piece(move);
  int cap = get_cap_flag(move);

  e->board[dst] = src_p;
  e->board[src] = EMPTY;

  e->hash_key ^= e->piece_keys[src_p * BOARD_SIZE + src];
  e->hash_key ^= e->piece_keys[src_p * BOARD_SIZE + dst];

  if (cap) {
    e->sixty = 0;
    e->hash_key ^= e->piece_keys[dst_p * BOARD_SIZE + dst];
  } else {
    e->sixty++;
  }

  if (src_p == RED_KING || src_p == BLACK_KING) {
    e->king_square[e->side] = dst;
  }

  e->side ^= 1;
  e->hash_key ^= e->side_key;

  if (engine_is_square_attacked(e, e->king_square[e->side ^ 1], e->side)) {
    engine_take_back(e);
    return 0;
  }
  return 1;
}

static void engine_make_null_move(Engine *e) {
  MoveUndo *u = &e->move_stack[e->move_stack_len++];
  u->move = 0;
  u->side = (uint8_t)e->side;
  u->sixty = (int16_t)e->sixty;
  u->hash_key = e->hash_key;

  e->sixty = 0;
  e->side ^= 1;
  e->hash_key ^= e->side_key;
}

static void engine_take_null_move(Engine *e) {
  e->move_stack_len--;
  const MoveUndo *u = &e->move_stack[e->move_stack_len];
  e->side = u->side;
  e->sixty = u->sixty;
  e->hash_key = u->hash_key;
}

static void engine_generate_legal_moves(Engine *e, MoveList *legal) {
  MoveList pseudo;
  engine_generate_moves(e, &pseudo, ALL_MOVES);
  legal->count = 0;
  for (int i = 0; i < pseudo.count; i++) {
    if (!engine_make_move(e, pseudo.items[i].move)) continue;
    legal->items[legal->count++] = pseudo.items[i];
    engine_take_back(e);
  }
}

static int32_t engine_move_from_string(const Engine *e, const char *ms) {
  if (!ms || strlen(ms) != 4) return 0;
  if (ms[0] < 'a' || ms[0] > 'i' || ms[1] < '0' || ms[1] > '9' ||
      ms[2] < 'a' || ms[2] > 'i' || ms[3] < '0' || ms[3] > '9') {
    return 0;
  }
  int src = (11 - (ms[1] - '0')) * 11 + (ms[0] - 'a' + 1);
  int dst = (11 - (ms[3] - '0')) * 11 + (ms[2] - 'a' + 1);

  MoveList list;
  engine_generate_moves(e, &list, ALL_MOVES);
  for (int i = 0; i < list.count; i++) {
    int32_t m = list.items[i].move;
    if (get_src_sq(m) == src && get_dst_sq(m) == dst) {
      return m;
    }
  }
  return 0;
}

static void engine_load_moves(Engine *e, const char *moves_str) {
  if (!moves_str || !*moves_str) return;
  char tokens[512][8];
  int n = parse_move_tokens(moves_str, tokens, 512);
  for (int i = 0; i < n; i++) {
    int32_t m = engine_move_from_string(e, tokens[i]);
    if (m) {
      engine_make_move(e, m);
    }
  }
  e->search_ply = 0;
}

static int engine_evaluate(const Engine *e) {
  int score = 0;
  for (int sq = 23; sq <= 130; sq++) {
    uint8_t piece = e->board[sq];
    if (piece == EMPTY || piece == OFFBOARD) continue;
    int pst_idx = PIECE_TYPE[piece] - 16;
    int pc = PIECE_COLOR[piece];
    score += MATERIAL_WEIGHTS[piece];
    if (EVALUATE_TYPES[pst_idx]) {
      if (pc == RED) {
        score += PST[pst_idx][sq];
      } else {
        score -= PST[pst_idx][MIRROR_SQUARE[sq]];
      }
    }
  }
  return (e->side == RED) ? score : -score;
}

static int engine_read_hash(const Engine *e, int alpha, int beta,
                            int32_t *best_move, int depth) {
  if (!e->hash_table || e->hash_entries == 0) return NO_HASH;
  size_t idx = (size_t)((uint32_t)(e->hash_key & 0x7fffffff) % e->hash_entries);
  const TTEntry *entry = &e->hash_table[idx];
  if (entry->hash_key == e->hash_key) {
    if ((int)entry->depth >= depth) {
      int score = (int)entry->score;
      if (score < -MATE_SCORE) score += e->search_ply;
      if (score > MATE_SCORE) score -= e->search_ply;

      if (entry->flag == HASH_EXACT) return score;
      if (entry->flag == HASH_ALPHA && score <= alpha) return alpha;
      if (entry->flag == HASH_BETA && score >= beta) return beta;
    }
    *best_move = entry->best_move;
  }
  return NO_HASH;
}

static void engine_write_hash(Engine *e, int score, int32_t best_move,
                              int depth, uint8_t flag) {
  if (!e->hash_table || e->hash_entries == 0) return;
  size_t idx = (size_t)((uint32_t)(e->hash_key & 0x7fffffff) % e->hash_entries);
  TTEntry *entry = &e->hash_table[idx];
  if (score < -MATE_SCORE) score -= e->search_ply;
  if (score > MATE_SCORE) score += e->search_ply;
  entry->hash_key = e->hash_key;
  entry->score = (int16_t)score;
  entry->flag = flag;
  entry->depth = (uint8_t)(depth < 0 ? 0 : (depth > 255 ? 255 : depth));
  entry->best_move = best_move;
}

static int engine_is_repetition(const Engine *e) {
  for (int i = 0; i < e->game_ply; i++) {
    if (e->repetition_table[i] == e->hash_key) return 1;
  }
  return 0;
}

static inline void sort_moves(int current, MoveList *list) {
  int best = current;
  int32_t best_score = list->items[current].score;
  for (int next = current + 1; next < list->count; next++) {
    if (list->items[next].score > best_score) {
      best_score = list->items[next].score;
      best = next;
    }
  }
  if (best != current) {
    MoveItem tmp = list->items[current];
    list->items[current] = list->items[best];
    list->items[best] = tmp;
  }
}

static void sort_pv_move(Engine *e, MoveList *list, int32_t best_move) {
  if (best_move != 0) {
    for (int i = 0; i < list->count; i++) {
      if (list->items[i].move == best_move) {
        list->items[i].score = 30000;
        return;
      }
    }
  }
  if (e->search_ply && e->follow_pv) {
    e->follow_pv = 0;
    for (int i = 0; i < list->count; i++) {
      if (list->items[i].move == e->pv_table[e->search_ply]) {
        e->follow_pv = 1;
        list->items[i].score = 20000;
        break;
      }
    }
  }
}

static inline void store_pv_move(Engine *e, int32_t move) {
  int ply = e->search_ply;
  if (ply >= MAX_PLY - 1) return;
  e->pv_table[ply * MAX_PLY + ply] = move;
  for (int next = ply + 1; next < e->pv_length[ply + 1]; next++) {
    e->pv_table[ply * MAX_PLY + next] = e->pv_table[(ply + 1) * MAX_PLY + next];
  }
  e->pv_length[ply] = e->pv_length[ply + 1];
}

static int engine_quiescence(Engine *e, int alpha, int beta) {
  if (e->search_ply >= MAX_PLY - 1) return engine_evaluate(e);
  e->pv_length[e->search_ply] = e->search_ply;
  e->nodes++;

  int eval = engine_evaluate(e);
  if (eval >= beta) return beta;
  if (eval > alpha) alpha = eval;

  MoveList list;
  engine_generate_moves(e, &list, ONLY_CAPTURES);
  sort_pv_move(e, &list, 0);

  for (int i = 0; i < list.count; i++) {
    sort_moves(i, &list);
    int32_t move = list.items[i].move;
    if (!engine_make_move(e, move)) continue;
    int score = -engine_quiescence(e, -beta, -alpha);
    engine_take_back(e);

    if (score > alpha) {
      store_pv_move(e, move);
      alpha = score;
      if (score >= beta) return beta;
    }
  }
  return alpha;
}

static int engine_negamax(Engine *e, int alpha, int beta, int depth,
                          int null_move) {
  if (e->search_ply >= MAX_PLY - 1) return engine_evaluate(e);
  e->pv_length[e->search_ply] = e->search_ply;

  int32_t best_move = 0;
  uint8_t hash_flag = HASH_ALPHA;
  int score = 0;
  int pv_node = (beta - alpha > 1);
  int futility_pruning = 0;

  if (e->search_ply &&
      (score = engine_read_hash(e, alpha, beta, &best_move, depth)) != NO_HASH &&
      !pv_node) {
    return score;
  }

  if (e->sixty >= 120) return 0;
  if (e->search_ply && engine_is_repetition(e)) {
    return -MATERIAL_WEIGHTS[RED_CANNON];
  }
  if (depth <= 0) {
    e->nodes++;
    return engine_quiescence(e, alpha, beta);
  }

  /* Mate distance pruning */
  if (alpha < -MATE_VALUE) alpha = -MATE_VALUE;
  if (beta > MATE_VALUE - 1) beta = MATE_VALUE - 1;
  if (alpha >= beta) return alpha;

  int legal_moves = 0;
  int in_check = engine_is_square_attacked(e, e->king_square[e->side], e->side ^ 1);

  if (in_check) depth++;

  if (!in_check && !pv_node) {
    int static_eval = engine_evaluate(e);

    /* Evaluation pruning */
    if (depth < 3 && abs(beta - 1) > -MATE_VALUE + 100) {
      int eval_margin = MATERIAL_WEIGHTS[RED_PAWN] * depth;
      if (static_eval - eval_margin >= beta) return static_eval - eval_margin;
    }

    if (null_move) {
      /* Null move pruning */
      if (e->search_ply && depth > 2 && static_eval >= beta) {
        engine_make_null_move(e);
        score = -engine_negamax(e, -beta, -beta + 1, depth - 1 - 2, NO_NULL);
        engine_take_null_move(e);
        if (score >= beta) return beta;
      }

      /* Razoring */
      score = static_eval + MATERIAL_WEIGHTS[RED_PAWN];
      if (score < beta && depth == 1) {
        int new_score = engine_quiescence(e, alpha, beta);
        return (new_score > score) ? new_score : score;
      }
      score += MATERIAL_WEIGHTS[RED_PAWN];
      if (score < beta && depth < 4) {
        int new_score = engine_quiescence(e, alpha, beta);
        if (new_score < beta) return (new_score > score) ? new_score : score;
      }
    }

    /* Futility pruning condition */
    static const int futility_margin[4] = {0, 30, 270, 285};
    if (depth < 4 && abs(alpha) < MATE_SCORE &&
        static_eval + futility_margin[depth] <= alpha) {
      futility_pruning = 1;
    }
  }

  int moves_searched = 0;
  MoveList list;
  engine_generate_moves(e, &list, ALL_MOVES);
  sort_pv_move(e, &list, best_move);

  for (int i = 0; i < list.count; i++) {
    sort_moves(i, &list);
    int32_t move = list.items[i].move;
    if (!engine_make_move(e, move)) continue;
    legal_moves++;

    /* Futility pruning */
    if (futility_pruning && moves_searched && get_cap_flag(move) == 0 &&
        engine_is_square_attacked(e, e->king_square[e->side], e->side ^ 1) == 0) {
      engine_take_back(e);
      continue;
    }

    if (moves_searched == 0) {
      score = -engine_negamax(e, -beta, -alpha, depth - 1, DO_NULL);
    } else {
      /* LMR */
      int32_t k0 = e->killer_moves[e->search_ply];
      int32_t k1 = e->killer_moves[MAX_PLY + e->search_ply];
      if (!pv_node && moves_searched > 3 && depth > 2 && !in_check &&
          (get_src_sq(move) != get_src_sq(k0) || get_dst_sq(move) != get_dst_sq(k0)) &&
          (get_src_sq(move) != get_src_sq(k1) || get_dst_sq(move) != get_dst_sq(k1)) &&
          get_cap_flag(move) == 0) {
        score = -engine_negamax(e, -alpha - 1, -alpha, depth - 2, DO_NULL);
      } else {
        score = alpha + 1;
      }

      /* PVS */
      if (score > alpha) {
        score = -engine_negamax(e, -alpha - 1, -alpha, depth - 1, DO_NULL);
        if (score > alpha && score < beta) {
          score = -engine_negamax(e, -beta, -alpha, depth - 1, DO_NULL);
        }
      }
    }

    engine_take_back(e);
    moves_searched++;

    if (score > alpha) {
      hash_flag = HASH_EXACT;
      best_move = move;
      alpha = score;
      store_pv_move(e, move);

      if (get_cap_flag(move) == 0) {
        e->history_moves[e->board[get_src_sq(move)] * BOARD_SIZE + get_dst_sq(move)] += depth;
      }

      if (score >= beta) {
        engine_write_hash(e, beta, best_move, depth, HASH_BETA);
        if (get_cap_flag(move) == 0) {
          e->killer_moves[MAX_PLY + e->search_ply] = e->killer_moves[e->search_ply];
          e->killer_moves[e->search_ply] = move;
        }
        return beta;
      }
    }
  }

  if (legal_moves == 0) return -MATE_VALUE + e->search_ply;

  engine_write_hash(e, alpha, best_move, depth, hash_flag);
  return alpha;
}

static int32_t engine_search(Engine *e, int depth) {
  int64_t start = now_ms();
  e->nodes = 0;
  e->search_ply = 0;
  e->last_info[0] = '\0';
  memset(e->pv_table, 0, sizeof(e->pv_table));
  memset(e->pv_length, 0, sizeof(e->pv_length));
  memset(e->killer_moves, 0, sizeof(e->killer_moves));
  memset(e->history_moves, 0, sizeof(e->history_moves));

  for (int current_depth = 1; current_depth <= depth; current_depth++) {
    e->follow_pv = 1;
    int score = engine_negamax(e, -ENGINE_INFINITY, ENGINE_INFINITY,
                               current_depth, DO_NULL);
    int64_t elapsed = now_ms() - start;

    size_t w = 0;
    bool is_mate = false;
    if (score >= -MATE_VALUE && score <= -MATE_SCORE) {
      int mate_in = -(score + MATE_VALUE) / 2 - 1;
      w = (size_t)snprintf(e->last_info, sizeof(e->last_info),
                           "info score mate %d depth %d nodes %lld time %lld pv ",
                           mate_in, current_depth, (long long)e->nodes,
                           (long long)elapsed);
      is_mate = true;
    } else if (score >= MATE_SCORE && score <= MATE_VALUE) {
      int mate_in = (MATE_VALUE - score) / 2 + 1;
      w = (size_t)snprintf(e->last_info, sizeof(e->last_info),
                           "info score mate %d depth %d nodes %lld time %lld pv ",
                           mate_in, current_depth, (long long)e->nodes,
                           (long long)elapsed);
      is_mate = true;
    } else {
      w = (size_t)snprintf(e->last_info, sizeof(e->last_info),
                           "info score cp %d depth %d nodes %lld time %lld pv ",
                           score, current_depth, (long long)e->nodes,
                           (long long)elapsed);
    }

    for (int i = 0; i < e->pv_length[0] && w + 6 < sizeof(e->last_info); i++) {
      char ms[5];
      move_to_string(e->pv_table[i], ms);
      w += (size_t)snprintf(e->last_info + w, sizeof(e->last_info) - w,
                            "%s ", ms);
    }

    if (is_mate || score == -MATE_VALUE) break;
  }

  return e->pv_table[0];
}

static void engine_perft_driver(Engine *e, int depth) {
  if (depth == 0) {
    e->nodes++;
    return;
  }
  MoveList list;
  engine_generate_moves(e, &list, ALL_MOVES);
  for (int i = 0; i < list.count; i++) {
    if (!engine_make_move(e, list.items[i].move)) continue;
    engine_perft_driver(e, depth - 1);
    engine_take_back(e);
  }
}

/* =========================================================================
 * Subcommand: book
 * ========================================================================= */

typedef struct {
  char uci[8];
  int games;
} BookCandidate;

static int cmd_book(const char *argv0, const char *moves_str) {
  char path[PATH_MAX];
  if (!resolve_asset_path(argv0, "opening_book.json", path, sizeof(path))) {
    puts("{\"error\": \"opening_book.json not found\"}");
    return 1;
  }

  size_t len = 0;
  char *buf = read_entire_file(path, &len);
  if (!buf) {
    puts("{\"error\": \"Failed to read opening_book.json\"}");
    return 1;
  }

  /* Normalize moves key */
  char tokens[512][8];
  int ntok = parse_move_tokens(moves_str ? moves_str : "", tokens, 512);
  char key[4096];
  size_t kw = 0;
  key[0] = '\0';
  for (int i = 0; i < ntok; i++) {
    if (i > 0 && kw + 1 < sizeof(key)) key[kw++] = ' ';
    size_t tl = strlen(tokens[i]);
    if (kw + tl < sizeof(key)) {
      memcpy(key + kw, tokens[i], tl);
      kw += tl;
    }
  }
  key[kw] = '\0';

  char board[10][9];
  char side = 'w';
  MoveHistoryItem hist[512];
  int hcount = apply_moves_simple(START_FEN, key, board, &side, hist, 512);

  /* Scan opening_book.json for "book": { "<key>": { "n": ..., "m": [...] } } */
  bool found = false;
  int total_games = 0;
  BookCandidate cands[128];
  int n_cands = 0;

  JsonScanner sc = {buf, 0, len};
  if (js_expect(&sc, '{')) {
    while (sc.pos < sc.len) {
      js_skip_ws(&sc);
      if (sc.pos < sc.len && sc.s[sc.pos] == '}') break;
      char top_key[64];
      if (!js_parse_string(&sc, top_key, sizeof(top_key))) break;
      if (!js_expect(&sc, ':')) break;

      if (strcmp(top_key, "book") == 0) {
        if (js_expect(&sc, '{')) {
          while (sc.pos < sc.len) {
            js_skip_ws(&sc);
            if (sc.pos < sc.len && sc.s[sc.pos] == '}') {
              sc.pos++;
              break;
            }
            char entry_key[4096];
            if (!js_parse_string(&sc, entry_key, sizeof(entry_key))) break;
            if (!js_expect(&sc, ':')) break;

            if (strcmp(entry_key, key) == 0) {
              found = true;
              if (js_expect(&sc, '{')) {
                while (sc.pos < sc.len) {
                  js_skip_ws(&sc);
                  if (sc.pos < sc.len && sc.s[sc.pos] == '}') {
                    sc.pos++;
                    break;
                  }
                  char fk[32];
                  if (!js_parse_string(&sc, fk, sizeof(fk))) break;
                  if (!js_expect(&sc, ':')) break;
                  if (strcmp(fk, "n") == 0) {
                    js_parse_int(&sc, &total_games);
                  } else if (strcmp(fk, "m") == 0) {
                    if (js_expect(&sc, '[')) {
                      while (sc.pos < sc.len) {
                        js_skip_ws(&sc);
                        if (sc.pos < sc.len && sc.s[sc.pos] == ']') {
                          sc.pos++;
                          break;
                        }
                        if (js_expect(&sc, '[')) {
                          char mv[16];
                          int cnt = 0;
                          if (js_parse_string(&sc, mv, sizeof(mv)) &&
                              js_expect(&sc, ',') &&
                              js_parse_int(&sc, &cnt) &&
                              js_expect(&sc, ']')) {
                            if (n_cands < 128) {
                              snprintf(cands[n_cands].uci,
                                       sizeof(cands[n_cands].uci), "%s", mv);
                              cands[n_cands].games = cnt;
                              n_cands++;
                            }
                          }
                        }
                        js_skip_ws(&sc);
                        if (sc.pos < sc.len && sc.s[sc.pos] == ',') sc.pos++;
                      }
                    }
                  } else {
                    js_skip_value(&sc);
                  }
                  js_skip_ws(&sc);
                  if (sc.pos < sc.len && sc.s[sc.pos] == ',') sc.pos++;
                }
              }
              break;
            } else {
              if (!js_skip_value(&sc)) break;
            }
            js_skip_ws(&sc);
            if (sc.pos < sc.len && sc.s[sc.pos] == ',') sc.pos++;
          }
        }
        break;
      } else {
        if (!js_skip_value(&sc)) break;
      }
      js_skip_ws(&sc);
      if (sc.pos < sc.len && sc.s[sc.pos] == ',') sc.pos++;
    }
  }

  free(buf);

  /* Print JSON matching xiangqi_cli.py */
  puts("{");
  fputs("  \"position_moves\": ", stdout);
  print_json_string(key);
  puts(",");

  if (hcount == 0) {
    puts("  \"chinese_history\": [],");
  } else {
    puts("  \"chinese_history\": [");
    for (int i = 0; i < hcount; i++) {
      fputs("    ", stdout);
      print_json_string(hist[i].cn);
      puts(i + 1 < hcount ? "," : "");
    }
    puts("  ],");
  }

  printf("  \"side_to_move\": \"%s\",\n", (side == 'w') ? "red" : "black");
  printf("  \"in_book\": %s,\n", found ? "true" : "false");
  printf("  \"total_master_games\": %d,\n", found ? total_games : 0);

  if (!found || n_cands == 0) {
    puts("  \"candidates\": []");
  } else {
    puts("  \"candidates\": [");
    for (int i = 0; i < n_cands; i++) {
      char cn[32];
      uci_to_chinese(board, cands[i].uci, cn, sizeof(cn));
      double pct = (total_games > 0)
                       ? floor((double)cands[i].games * 1000.0 / (double)total_games + 0.5) / 10.0
                       : 0.0;
      puts("    {");
      fputs("      \"uci\": ", stdout);
      print_json_string(cands[i].uci);
      puts(",");
      fputs("      \"chinese\": ", stdout);
      print_json_string(cn);
      puts(",");
      printf("      \"games\": %d,\n", cands[i].games);
      printf("      \"pct\": %.1f\n", pct);
      printf("    }%s\n", (i + 1 < n_cands) ? "," : "");
    }
    puts("  ]");
  }
  puts("}");
  return 0;
}

/* =========================================================================
 * Subcommand: board
 * ========================================================================= */

static int cmd_board(const char *fen, const char *moves_str) {
  char board[10][9];
  char side = 'w';
  MoveHistoryItem hist[512];
  int hcount = apply_moves_simple(fen, moves_str, board, &side, hist, 512);
  render_board(board, side);
  if (hcount > 0) {
    fputs("\nMoves: ", stdout);
    for (int i = 0; i < hcount; i += 2) {
      int rnd = i / 2 + 1;
      if (i > 0) fputs("  ", stdout);
      if (i + 1 < hcount) {
        printf("%d. %s(%s) %s(%s)", rnd, hist[i].cn, hist[i].uci,
               hist[i + 1].cn, hist[i + 1].uci);
      } else {
        printf("%d. %s(%s)", rnd, hist[i].cn, hist[i].uci);
      }
    }
    putchar('\n');
  }
  return 0;
}

/* =========================================================================
 * Subcommand: analyze
 * ========================================================================= */

static int cmd_analyze(const char *fen, const char *moves_str, int depth,
                       bool show_all_legal) {
  Engine *e = (Engine *)malloc(sizeof(Engine));
  if (!e) {
    puts("{\"error\": \"Out of memory\"}");
    return 1;
  }
  engine_init(e);
  engine_set_board(e, fen);
  if (moves_str && *moves_str) {
    engine_load_moves(e, moves_str);
  }

  char current_fen[256];
  engine_generate_fen(e, current_fen, sizeof(current_fen));

  MoveList legal;
  engine_generate_legal_moves(e, &legal);

  bool in_check = engine_is_square_attacked(e, e->king_square[e->side], e->side ^ 1) != 0;
  bool is_rep = engine_is_repetition(e) != 0;

  char best_uci[5] = {0};
  bool has_best = false;
  if (legal.count > 0 && depth > 0) {
    if (!engine_alloc_tt(e, DEFAULT_HASH_ENTRIES)) {
      engine_free(e);
      free(e);
      puts("{\"error\": \"Failed to allocate transposition table\"}");
      return 1;
    }
    int32_t best = engine_search(e, depth);
    if (best != 0) {
      move_to_string(best, best_uci);
      has_best = true;
    }
  }

  char simple_board[10][9];
  char simple_side = 'w';
  parse_fen_simple(current_fen, simple_board, &simple_side);

  char best_cn[32] = {0};
  if (has_best) {
    uci_to_chinese(simple_board, best_uci, best_cn, sizeof(best_cn));
  }

  /* Print JSON matching xiangqi_cli.py */
  puts("{");
  fputs("  \"fen\": ", stdout);
  print_json_string(current_fen);
  puts(",");
  printf("  \"side_to_move\": \"%s\",\n", (e->side == RED) ? "red" : "black");
  printf("  \"in_check\": %s,\n", in_check ? "true" : "false");
  printf("  \"is_repetition\": %s,\n", is_rep ? "true" : "false");
  printf("  \"legal_move_count\": %d,\n", legal.count);

  if (show_all_legal) {
    if (legal.count == 0) {
      puts("  \"legal_moves\": [],");
    } else {
      puts("  \"legal_moves\": [");
      for (int i = 0; i < legal.count; i++) {
        char ms[5];
        move_to_string(legal.items[i].move, ms);
        printf("    \"%s\"%s\n", ms, (i + 1 < legal.count) ? "," : "");
      }
      puts("  ],");
    }
  }

  if (has_best) {
    printf("  \"best_move_uci\": \"%s\",\n", best_uci);
  } else {
    puts("  \"best_move_uci\": null,");
  }

  fputs("  \"search_info\": ", stdout);
  print_json_string(e->last_info);
  if (has_best) {
    puts(",");
    fputs("  \"best_move_chinese\": ", stdout);
    print_json_string(best_cn);
    putchar('\n');
  } else {
    putchar('\n');
  }
  puts("}");

  engine_free(e);
  free(e);
  return 0;
}

/* =========================================================================
 * Subcommand: puzzle
 * ========================================================================= */

typedef struct {
  char id[64];
  char title[128];
  char fen[256];
  char source[128];
} PuzzleItem;

static int cmd_puzzle(const char *argv0, int mate_filter, int index) {
  char path[PATH_MAX];
  if (!resolve_asset_path(argv0, "tactical_puzzles.json", path, sizeof(path))) {
    puts("{\"error\": \"tactical_puzzles.json not found\"}");
    return 1;
  }

  size_t len = 0;
  char *buf = read_entire_file(path, &len);
  if (!buf) {
    puts("{\"error\": \"Failed to read tactical_puzzles.json\"}");
    return 1;
  }

  char prefix[64] = {0};
  if (mate_filter > 0) {
    snprintf(prefix, sizeof(prefix), "Mate in %d move", mate_filter);
  }
  size_t prefix_len = strlen(prefix);

  size_t cap = 256;
  size_t count = 0;
  PuzzleItem *items = (PuzzleItem *)malloc(cap * sizeof(PuzzleItem));
  if (!items) {
    free(buf);
    puts("{\"error\": \"Out of memory\"}");
    return 1;
  }

  JsonScanner sc = {buf, 0, len};
  if (js_expect(&sc, '[')) {
    while (sc.pos < sc.len) {
      js_skip_ws(&sc);
      if (sc.pos < sc.len && sc.s[sc.pos] == ']') break;
      if (!js_expect(&sc, '{')) break;

      PuzzleItem item;
      memset(&item, 0, sizeof(item));
      while (sc.pos < sc.len) {
        js_skip_ws(&sc);
        if (sc.pos < sc.len && sc.s[sc.pos] == '}') {
          sc.pos++;
          break;
        }
        char fk[64];
        if (!js_parse_string(&sc, fk, sizeof(fk))) break;
        if (!js_expect(&sc, ':')) break;
        if (strcmp(fk, "id") == 0) {
          js_parse_string(&sc, item.id, sizeof(item.id));
        } else if (strcmp(fk, "title") == 0) {
          js_parse_string(&sc, item.title, sizeof(item.title));
        } else if (strcmp(fk, "fen") == 0) {
          js_parse_string(&sc, item.fen, sizeof(item.fen));
        } else if (strcmp(fk, "source") == 0) {
          js_parse_string(&sc, item.source, sizeof(item.source));
        } else {
          js_skip_value(&sc);
        }
        js_skip_ws(&sc);
        if (sc.pos < sc.len && sc.s[sc.pos] == ',') sc.pos++;
      }

      if (prefix_len == 0 || strncmp(item.title, prefix, prefix_len) == 0) {
        if (count == cap) {
          cap *= 2;
          PuzzleItem *next = (PuzzleItem *)realloc(items, cap * sizeof(PuzzleItem));
          if (!next) break;
          items = next;
        }
        items[count++] = item;
      }

      js_skip_ws(&sc);
      if (sc.pos < sc.len && sc.s[sc.pos] == ',') sc.pos++;
    }
  }

  free(buf);

  if (count == 0) {
    free(items);
    puts("{\"error\": \"No puzzles matched filter\"}");
    return 1;
  }

  int idx = index % (int)count;
  if (idx < 0) idx += (int)count;
  const PuzzleItem *p = &items[idx];

  char board[10][9];
  char side = 'w';
  parse_fen_simple(p->fen, board, &side);
  printf("[%s] %s | %s\n", p->id, p->title, p->source);
  printf("FEN: %s\n\n", p->fen);
  render_board(board, side);

  free(items);
  return 0;
}

/* =========================================================================
 * Subcommand: perft (for engine verification)
 * ========================================================================= */

static int cmd_perft(const char *fen, int depth) {
  Engine *e = (Engine *)malloc(sizeof(Engine));
  if (!e) return 1;
  engine_init(e);
  engine_set_board(e, fen);
  e->nodes = 0;
  int64_t t0 = now_ms();
  engine_perft_driver(e, depth);
  int64_t elapsed = now_ms() - t0;
  printf("depth %d nodes %lld time_ms %lld\n", depth, (long long)e->nodes,
         (long long)elapsed);
  engine_free(e);
  free(e);
  return 0;
}

/* =========================================================================
 * CLI argument parsing & main
 * ========================================================================= */

static void print_usage(void) {
  fputs(
      "Usage: xiangqi-cli <command> [options]\n"
      "\n"
      "Commands:\n"
      "  book    [--moves \"<uci>\"]\n"
      "  board   [--fen \"<FEN>\"] [--moves \"<uci>\"]\n"
      "  analyze [--fen \"<FEN>\"] [--moves \"<uci>\"] [--depth N] [--show-all-legal]\n"
      "  puzzle  [--mate 1..4] [--index N]\n"
      "  perft   [--fen \"<FEN>\"] [--depth N]\n",
      stderr);
}

static bool match_opt_val(int argc, char **argv, int *i, const char *name,
                          const char **out_val) {
  size_t nlen = strlen(name);
  if (strcmp(argv[*i], name) == 0) {
    if (*i + 1 >= argc) {
      fprintf(stderr, "Missing value for %s\n", name);
      exit(2);
    }
    *out_val = argv[++(*i)];
    return true;
  }
  if (strncmp(argv[*i], name, nlen) == 0 && argv[*i][nlen] == '=') {
    *out_val = argv[*i] + nlen + 1;
    return true;
  }
  return false;
}

int main(int argc, char **argv) {
  if (argc < 2 || strcmp(argv[1], "-h") == 0 || strcmp(argv[1], "--help") == 0) {
    print_usage();
    return (argc < 2) ? 2 : 0;
  }

  const char *cmd = argv[1];
  const char *fen = START_FEN;
  const char *moves = "";
  int depth = 4;
  bool show_all_legal = false;
  int mate = 0;
  int index = 0;

  for (int i = 2; i < argc; i++) {
    const char *val = NULL;
    if (strcmp(argv[i], "-h") == 0 || strcmp(argv[i], "--help") == 0) {
      print_usage();
      return 0;
    } else if (match_opt_val(argc, argv, &i, "--fen", &val)) {
      fen = val;
    } else if (match_opt_val(argc, argv, &i, "--moves", &val)) {
      moves = val;
    } else if (match_opt_val(argc, argv, &i, "--depth", &val)) {
      depth = atoi(val);
    } else if (strcmp(argv[i], "--show-all-legal") == 0) {
      show_all_legal = true;
    } else if (match_opt_val(argc, argv, &i, "--mate", &val)) {
      mate = atoi(val);
      if (mate < 1 || mate > 4) {
        fprintf(stderr, "Invalid --mate value: %s (expected 1..4)\n", val);
        return 2;
      }
    } else if (match_opt_val(argc, argv, &i, "--index", &val)) {
      index = atoi(val);
    } else {
      fprintf(stderr, "Unknown option: %s\n", argv[i]);
      return 2;
    }
  }

  if (strcmp(cmd, "book") == 0) {
    return cmd_book(argv[0], moves);
  } else if (strcmp(cmd, "board") == 0) {
    return cmd_board(fen, moves);
  } else if (strcmp(cmd, "analyze") == 0) {
    return cmd_analyze(fen, moves, depth, show_all_legal);
  } else if (strcmp(cmd, "puzzle") == 0) {
    return cmd_puzzle(argv[0], mate, index);
  } else if (strcmp(cmd, "perft") == 0) {
    return cmd_perft(fen, depth);
  } else {
    fprintf(stderr, "Unknown command: %s\n", cmd);
    print_usage();
    return 2;
  }
}
