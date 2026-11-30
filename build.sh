#!/usr/bin/env sh
# Genera los ejecutables de novu-einvoice en bin/ (windows/amd64, linux/amd64, linux/arm64).
#
# Go puro, sin cgo: la compilación cruzada se hace desde este mismo equipo.
# -trimpath -ldflags="-s -w" quita rutas locales y símbolos (~9.2 MB -> ~6.5 MB).
#
# Uso:
#   ./build.sh                    # las tres plataformas
#   ./build.sh linux              # solo linux/amd64
#   ./build.sh linux-arm64        # solo linux/arm64
#   ./build.sh windows            # solo windows/amd64
#   OUT=dist ./build.sh           # otro directorio de salida (default: bin)

set -eu

TARGET="${1:-all}"
OUT="${OUT:-bin}"

cd "$(dirname "$0")"

targets=""
case "$TARGET" in
  all)
    targets="windows:amd64:novu-einvoice.exe
linux:amd64:novu-einvoice-linux-amd64
linux:arm64:novu-einvoice-linux-arm64"
    ;;
  windows)     targets="windows:amd64:novu-einvoice.exe" ;;
  linux)       targets="linux:amd64:novu-einvoice-linux-amd64" ;;
  linux-arm64) targets="linux:arm64:novu-einvoice-linux-arm64" ;;
  *)
    printf 'ERROR: target inválido %s (use all|windows|linux|linux-arm64)\n' "$TARGET" >&2
    exit 2
    ;;
esac

command -v go >/dev/null 2>&1 || { echo "ERROR: go no está en PATH" >&2; exit 2; }
mkdir -p "$OUT"

# Here-doc (no pipe) para que el bucle corra en este shell y "built" sobreviva.
built=""
while IFS=: read -r goos goarch name; do
  [ -n "$goos" ] || continue
  printf '%s\n' "-> $goos/$goarch  $OUT/$name"
  CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" \
    go build -trimpath -ldflags="-s -w" -o "$OUT/$name" ./cmd/novu-einvoice
  built="$built $name"
done <<TARGETS
$targets
TARGETS

echo
printf '%-28s %8s\n' "ARCHIVO" "MB"
printf '%-28s %8s\n' "----------------------------" "--------"
for name in $built; do
  f="$OUT/$name"
  [ -f "$f" ] || continue
  size=$(wc -c < "$f" | tr -d ' ')
  mb=$(awk "BEGIN { printf \"%.2f\", $size/1048576 }")
  printf '%-28s %8s\n' "$name" "$mb"
done
