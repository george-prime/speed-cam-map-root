#!/bin/bash
# build.sh: builds everything the car needs into dist/ (linux/amd64):
#   libscmhook.so  the hook in QtCarTMServer (hook/scmhook.c + hook/navinject_core.c; gcc, glibc)
#   camfetch       blitzer.de along the route (camfetch/; Go, static); version in camfetch/VERSION
#   the scripts of root/ and SHA256SUMS
# Usage: ./build.sh            Needs gcc and Go (camfetch/go.mod's version).
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
out=$here/dist
rm -rf "$out" && mkdir -p "$out"
echo "libscmhook.so"
gcc -O2 -fPIC -shared -Wall -s -o "$out/libscmhook.so" "$here/hook/scmhook.c" -ldl -lm -lpthread
cv=$(cat "$here/camfetch/VERSION")
echo "camfetch $cv"
(cd "$here/camfetch" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w -X main.version=$cv" -o "$out/camfetch" .)
cp "$here"/root/*.sh "$here/root/seed.txt" "$out/"
(cd "$out" && sha256sum libscmhook.so camfetch > SHA256SUMS)
printf 'camfetch %s\nrepo %s\n' "$cv" "$(git -C "$here" describe --always --dirty 2>/dev/null || echo unknown)" > "$out/VERSION"
echo "dist/:"; ls -l "$out"
