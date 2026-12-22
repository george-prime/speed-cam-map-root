#!/bin/bash
# Speed Cam Map (root, without CoilShift) - start. Run as root: bash /var/lib/scm-root/start.sh
# (the Enhanced Dashcam's recorder and admin page are a separate install since 2026-12-14: /var/lib/edcam-root)
# The package lives on flash in /var/lib/scm-root (noexec), so everything executable is copied to tmpfs first:
#   /run/scm-root   camfetch + supervisor state      /tmp/scm   libscmhook.so + the files the hook shares with
#                                                                QtCarTMServer (its sandbox bind-mounts /tmp)
# Steps (idempotent: a second run changes nothing):
#   1. QtCarTMServer gets LD_PRELOAD=/tmp/scm/libscmhook.so through a copy of its run script bind-mounted over
#      /etc/sv/qtcar-tmserver/run (nothing written to the rootfs; a reboot is stock), then one restart.
#   2. camfetch (blitzer.de along the route -> /tmp/scm/cameras.txt; ahead.json on 127.0.0.1:29880), a child of one
#      parent named runsvdir-scm (svc.sh; why that name: see there - Tesla's runmode_helper kills every other child
#      of PID 1 at each run-mode change), restarted with a back-off.
# Off: bash /var/lib/scm-root/stop.sh
set -u
P=/var/lib/scm-root R=/run/scm-root S=/tmp/scm RUN=/etc/sv/qtcar-tmserver/run
log() { echo "[$(date +%T)] $*" >> $R/start.log; }
[ "$(id -u)" = 0 ] || { echo "root only"; exit 1; }
mkdir -p $R && chmod 700 $R
for f in libscmhook.so camfetch; do
  want=$(grep " $f\$" $P/SHA256SUMS | cut -d' ' -f1)
  [ "$(sha256sum < $P/$f | cut -d' ' -f1)" = "$want" ] || { log "FATAL: $f checksum mismatch"; exit 1; }
done
mkdir -p $S && chown tmserver:tmserver $S && chmod 755 $S
rm -f $S/off
# read-only hook (route and route cameras for camfetch, nothing drawn: CoilShift draws the blitzer.de cameras
# itself). touch $P/draw to let the hook draw them again.
if [ -e $P/draw ]; then rm -f $S/noinject; else : > $S/noinject; chmod 644 $S/noinject; fi
cmp -s $P/libscmhook.so $S/libscmhook.so || install -m 0644 $P/libscmhook.so $S/libscmhook.so
cmp -s $P/camfetch $R/camfetch || install -m 0700 $P/camfetch $R/camfetch
cmp -s /bin/bash $R/runsvdir-scm || install -m 0700 /bin/bash $R/runsvdir-scm
# 1. the hook. The line goes in front of StartJobInSandbox and puts the hook first in LD_PRELOAD and, when set, in
#    SANDBOX_LD_PRELOAD: since CoilShift 261222 RunQtCar.vars sets SANDBOX_LD_PRELOAD and sandbox.bash then replaces
#    LD_PRELOAD with it (a plain LD_PRELOAD= was dropped, 2026-12-22). A copy already mounted is renewed in place.
hookrun() {  # hookrun <run script>: the script with the hook line (an older hook line removed)
  awk '/libscmhook/{next}
    /^StartJobInSandbox/{
      print "export LD_PRELOAD=\"/tmp/scm/libscmhook.so${LD_PRELOAD:+:$LD_PRELOAD}\""
      print "if [ -n \"${SANDBOX_LD_PRELOAD:-}\" ]; then export SANDBOX_LD_PRELOAD=\"/tmp/scm/libscmhook.so:$SANDBOX_LD_PRELOAD\"; fi"
    } {print}' "$1"
}
if grep -q " $RUN " /proc/self/mountinfo; then
  hookrun $R/tmserver-run > $R/tmserver-run.new
  cmp -s $R/tmserver-run.new $R/tmserver-run || { cat $R/tmserver-run.new > $R/tmserver-run && log "run script renewed"; }
  rm -f $R/tmserver-run.new
else
  grep -q "^StartJobInSandbox" $RUN || { log "FATAL: $RUN has no StartJobInSandbox line (new firmware?)"; exit 1; }
  hookrun $RUN > $R/tmserver-run
  chmod 755 $R/tmserver-run
  mount --bind $R/tmserver-run $RUN && log "run script bind-mounted" || { log "FATAL: bind mount failed"; exit 1; }
fi
tm() { for p in $(pgrep -f QtCarTMServer); do case "$(readlink /proc/$p/exe)" in */QtCarTMServer) echo $p; return;; esac; done; }
T=$(tm)
if [ -z "$T" ] || ! grep -q /tmp/scm/libscmhook.so /proc/$T/maps; then
  # at most 3 restarts per boot ($R is tmpfs): a hook that does not load is not worth restarting the map every 5 min
  n=$(cat $R/hook-tries 2>/dev/null || echo 0)
  if [ "$n" -ge 3 ]; then
    log "hook not loaded after $n restarts of qtcar-tmserver: no more this boot (rm $R/hook-tries to try again)"
  else
    echo $((n + 1)) > $R/hook-tries
    sv restart qtcar-tmserver >/dev/null && log "qtcar-tmserver restarted with the hook"
    for i in 1 2 3 4 5 6 7 8 9 10; do sleep 2; T=$(tm); [ -n "$T" ] && grep -q /tmp/scm/libscmhook.so /proc/$T/maps 2>/dev/null && break; done
    if [ -n "$T" ] && grep -q /tmp/scm/libscmhook.so /proc/$T/maps 2>/dev/null; then rm -f $R/hook-tries; log "hook loaded (QtCarTMServer $T)"
    else log "WARN: hook not loaded after the restart (LD_PRELOAD: $(tr '\0' '\n' < /proc/$T/environ 2>/dev/null | sed -n 's/^LD_PRELOAD=//p'))"; fi
  fi
fi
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
