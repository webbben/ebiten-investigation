#!/usr/bin/env bash
# Run the repro across Ebitengine versions and collect results.csv.
#
# Usage:
#   ./run-matrix.sh
#   VERSIONS="v2.9.3 v2.10.6" N=1000 OUT=my.csv ./run-matrix.sh
set -euo pipefail
cd "$(dirname "$0")"

VERSIONS="${VERSIONS:-v2.9.3 v2.10.0 v2.10.6}"
N="${N:-300}"
WARMUP="${WARMUP:-30}"
OUT="${OUT:-results.csv}"
DEFAULT_VERSION="${DEFAULT_VERSION:-v2.10.6}"

kv() {
  printf '%s\n' "$1" | awk -v k="$2" '{
    for (i = 1; i <= NF; i++) {
      split($i, a, "=")
      if (a[1] == k) { print a[2]; exit }
    }
  }'
}

printf 'ebiten,mode,work,vsync,n,total_ms,avg_us,p50_us,p90_us,p99_us,max_us,frames,wall_ms\n' > "$OUT"

for v in $VERSIONS; do
  echo "### $v" >&2
  go get "github.com/hajimehoshi/ebiten/v2@$v" >/dev/null 2>&1
  go mod tidy >/dev/null 2>&1
  for mode in goroutine update; do
    for work in write fresh load; do
      for vsync in true false; do
        echo "  $mode/$work/vsync=$vsync" >&2
        errlog="$(mktemp)"
        out="$(go run . -mode="$mode" -work="$work" -vsync="$vsync" -n="$N" -warmup="$WARMUP" 2>"$errlog" || true)"
        line="$(printf '%s\n' "$out" | grep '^RESULT' || true)"
        if [ -z "$line" ]; then
          echo "  MISSING (stderr: $errlog)" >&2
          printf '%s,%s,%s,%s,%s,NA,NA,NA,NA,NA,NA,NA,NA\n' \
            "$v" "$mode" "$work" "$vsync" "$N" >> "$OUT"
          continue
        fi
        rm -f "$errlog"
        printf '%s,%s,%s,%s,%s,%s,%s,%s,%s,%s,%s,%s,%s\n' \
          "$(kv "$line" ebiten)" "$(kv "$line" mode)" "$(kv "$line" work)" \
          "$(kv "$line" vsync)" "$(kv "$line" n)" "$(kv "$line" total_ms)" \
          "$(kv "$line" avg_us)" "$(kv "$line" p50_us)" "$(kv "$line" p90_us)" \
          "$(kv "$line" p99_us)" "$(kv "$line" max_us)" "$(kv "$line" frames)" \
          "$(kv "$line" wall_ms)" >> "$OUT"
      done
    done
  done
done

echo "### restoring $DEFAULT_VERSION" >&2
go get "github.com/hajimehoshi/ebiten/v2@$DEFAULT_VERSION" >/dev/null 2>&1
go mod tidy >/dev/null 2>&1

echo "Wrote $OUT" >&2
