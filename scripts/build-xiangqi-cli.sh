#!/bin/sh
# Build the static ARM64 binary distributed in the xiangqi-master Skill.
set -eu

root=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
skill="$root/tests/skills/xiangqi-master"
output=${1:-"$skill/scripts/xiangqi-cli"}
"${MASS_ZIG:-zig}" cc -target aarch64-linux-musl -static -O3 -s -Wall -Wextra -Werror \
  "$skill/src/xiangqi-cli.c" -lm -o "$output"
