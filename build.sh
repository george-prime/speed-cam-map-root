#!/bin/bash
# build.sh: builds everything the car needs into dist/ (linux/amd64):
#   camfetch       blitzer.de along the route (camfetch/; Go, static); version in camfetch/VERSION
#   the scripts of root/ and SHA256SUMS
# (hook/ is not built: CoilShift brings the hook into QtCarTMServer since 2026-12-23.)
# Usage: ./build.sh            Needs Go (camfetch/go.mod's version).
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
out=$here/dist
rm -rf "$out" && mkdir -p "$out"
cv=$(cat "$here/camfetch/VERSION")
echo "camfetch $cv"
(cd "$here/camfetch" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w -X main.version=$cv" -o "$out/camfetch" .)
cp "$here"/root/*.sh "$here/root/seed.txt" "$out/"
(cd "$out" && sha256sum camfetch > SHA256SUMS)
printf 'camfetch %s\nrepo %s\n' "$cv" "$(git -C "$here" describe --always --dirty 2>/dev/null || echo unknown)" > "$out/VERSION"
echo "dist/:"; ls -l "$out"
