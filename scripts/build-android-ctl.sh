#!/bin/sh
# Build the static ARM64 binary distributed in the android-control Skill.
set -eu

root=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
skill="$root/tests/skills/android-control"
output=${1:-"$skill/scripts/android-ctl"}
"${MASS_ZIG:-zig}" cc -target aarch64-linux-musl -static -Os -s -Wall -Wextra -Werror \
  "$skill/src/android-ctl.c" -o "$output"
