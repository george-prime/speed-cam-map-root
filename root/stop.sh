#!/bin/bash
# Speed Cam Map (root) - stop: camfetch off (runsvdir-scm ends it). The hook is CoilShift's: untouched.
R=/run/scm-root RUN=/etc/sv/qtcar-tmserver/run
svc=$(cat $R/svc.pid 2>/dev/null)
[ -n "$svc" ] && [ "$(cat /proc/$svc/comm 2>/dev/null)" = runsvdir-scm ] && kill -TERM "$svc" 2>/dev/null
for f in sup edcam-root edadmin; do [ -f $R/$f.pid ] && kill -TERM "$(cat $R/$f.pid)" 2>/dev/null; done
sleep 2
for p in $(pgrep -f "$R/"); do
  case "$(readlink /proc/$p/exe)" in $R/camfetch|$R/edcam-bin|$R/edadmin|$R/runsvdir-scm) kill -9 $p 2>/dev/null;; esac
done
rm -f $R/svc.pid $R/sup.pid $R/edcam-root.pid $R/edadmin.pid
grep -q " $RUN " /proc/self/mountinfo && umount $RUN   # (the old setup)
echo "[$(date +%T)] stopped" >> $R/start.log
