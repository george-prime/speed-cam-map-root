#!/bin/bash
# install.sh: copies dist/ onto the car into /var/lib/scm-root and restarts camfetch.
# Usage: ./install.sh root@<car> [ssh options...]        e.g. ./install.sh root@100.64.0.5 -p 22 -i ~/.ssh/car
# The files are checked on the car (SHA256SUMS) before they replace the old ones, one by one: what else lives in
# /var/lib/scm-root stays (fixed.json, camfetch's permanent store of the stationary cameras).
# camfetch is restarted at once. The hook is CoilShift's (since 2026-12-23): not installed, the old one removed.
set -euo pipefail
[ $# -ge 1 ] || { sed -n '3,4p' "$0"; exit 1; }
here=$(cd "$(dirname "$0")" && pwd)
car=$1; shift
[ -f "$here/dist/SHA256SUMS" ] || { echo "dist/ missing: ./build.sh first"; exit 1; }
tar -czf - -C "$here/dist" . | ssh "$@" "$car" '
set -e
P=/var/lib/scm-root N=/run/scm-root-new R=/run/scm-root
rm -rf $N && mkdir -p $N && tar -xzf - -C $N
cd $N && sha256sum -c SHA256SUMS
mkdir -p $P && chmod 700 $P
for f in *; do cp $N/$f $P/.$f.new && mv -f $P/.$f.new $P/$f; done
chown -R root:root $P
rm -rf $N
# leftovers of the combined setup (Enhanced Dashcam in scm-root, before 2026-12-14; now /var/lib/edcam-root)
rm -f $P/edcam $P/edcam-root.sh $P/edadmin
# the hook of before 2026-12-23 (a running QtCarTMServer keeps its mapped copy)
rm -f $P/libscmhook.so /tmp/scm/libscmhook.so
# camfetch: end the services (start.sh starts them again)
svc=$(cat $R/svc.pid 2>/dev/null) || :
[ -n "$svc" ] && [ "$(cat /proc/$svc/comm 2>/dev/null)" = runsvdir-scm ] && kill -TERM "$svc" 2>/dev/null && sleep 3 || :
nsenter -t 1 -m /bin/bash $P/start.sh || /bin/bash $P/start.sh
tail -2 $R/start.log; cat $P/VERSION'
