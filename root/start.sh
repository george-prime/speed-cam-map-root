#!/bin/bash
# Speed Cam Map (root) - start. Run as root: bash /var/lib/scm-root/start.sh
# Since 2026-12-23 root runs only camfetch, the HTTP server (127.0.0.1:29880: ahead.json, ...) and the camera list in
# /tmp/scm; CoilShift itself brings the hook into QtCarTMServer. Nothing of the car or of CoilShift is changed.
# The package lives on flash in /var/lib/scm-root (noexec), so camfetch is copied to tmpfs (/run/scm-root) first.
# Steps (idempotent: a second run changes nothing):
#   1. leftover of the old setup: our copy of qtcar-tmserver's run script, bind-mounted before 2026-12-23, is
#      unmounted (no restart of the map: the running one keeps what it has, its next start is stock)
#   2. camfetch (blitzer.de along the route -> /tmp/scm/cameras.txt; HTTP on 127.0.0.1:29880), a child of one parent
#      named runsvdir-scm (svc.sh; why that name: see there - Tesla's runmode_helper kills every other child of PID 1
#      at each run-mode change), restarted with a back-off.
# Off: bash /var/lib/scm-root/stop.sh
set -u
P=/var/lib/scm-root R=/run/scm-root S=/tmp/scm RUN=/etc/sv/qtcar-tmserver/run
log() { echo "[$(date +%T)] $*" >> $R/start.log; }
[ "$(id -u)" = 0 ] || { echo "root only"; exit 1; }
mkdir -p $R && chmod 700 $R
for f in camfetch; do
  want=$(grep " $f\$" $P/SHA256SUMS | cut -d' ' -f1)
  [ "$(sha256sum < $P/$f | cut -d' ' -f1)" = "$want" ] || { log "FATAL: $f checksum mismatch"; exit 1; }
done
mkdir -p $S && chown tmserver:tmserver $S && chmod 755 $S
rm -f $S/off
cmp -s $P/camfetch $R/camfetch || install -m 0700 $P/camfetch $R/camfetch
cmp -s /bin/bash $R/runsvdir-scm || install -m 0700 /bin/bash $R/runsvdir-scm
# 1. the old hook setup
grep -q " $RUN " /proc/self/mountinfo && umount $RUN && log "old run script copy unmounted (the hook is CoilShift's now)"
rm -f $R/tmserver-run $R/hook-tries
# 2. camfetch under runsvdir-scm
alive() { p=$(cat $R/$1.pid 2>/dev/null) && kill -0 "$p" 2>/dev/null; }
svc=$(cat $R/svc.pid 2>/dev/null)
if alive svc && [ "$(cat /proc/$svc/comm 2>/dev/null)" = runsvdir-scm ] && alive sup; then
  log "services already running"; exit 0
fi
# an incomplete or old start: end it and what is left of it (also the dashcam services of the combined setup
# before 2026-12-14 and the setsid wrappers of before 2026-12-12)
[ -n "$svc" ] && [ "$(cat /proc/$svc/comm 2>/dev/null)" = runsvdir-scm ] && kill -TERM "$svc" 2>/dev/null
for f in sup edcam-root edadmin; do alive $f && kill -TERM "$(cat $R/$f.pid)" 2>/dev/null; done
sleep 2
for p in $(pgrep -f "$R/"); do
  case "$(readlink /proc/$p/exe)" in $R/camfetch|$R/edcam-bin|$R/edadmin|$R/runsvdir-scm) kill -9 $p 2>/dev/null;; esac
done
rm -f $R/svc.pid $R/sup.pid $R/edcam-root.pid $R/edadmin.pid
cd /
setsid $R/runsvdir-scm $P/svc.sh </dev/null >/dev/null 2>&1 &
for i in 1 2 3 4 5; do sleep 1; alive sup && break; done
log "started (runsvdir-scm $!)"
