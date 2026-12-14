#!/bin/bash
# Speed Cam Map (root) - stop: pass-through at once, the services off (runsvdir-scm ends them all), original run
# script back, one clean restart of qtcar-tmserver (only while parked: the map restarts).
R=/run/scm-root RUN=/etc/sv/qtcar-tmserver/run
touch /tmp/scm/off 2>/dev/null
svc=$(cat $R/svc.pid 2>/dev/null)
[ -n "$svc" ] && [ "$(cat /proc/$svc/comm 2>/dev/null)" = runsvdir-scm ] && kill -TERM "$svc" 2>/dev/null
for f in sup edcam-root edadmin; do [ -f $R/$f.pid ] && kill -TERM "$(cat $R/$f.pid)" 2>/dev/null; done
sleep 2
for p in $(pgrep -f "$R/"); do
  case "$(readlink /proc/$p/exe)" in $R/camfetch|$R/edcam-bin|$R/edadmin|$R/runsvdir-scm) kill -9 $p 2>/dev/null;; esac
done
rm -f $R/svc.pid $R/sup.pid $R/edcam-root.pid $R/edadmin.pid
grep -q " $RUN " /proc/self/mountinfo && umount $RUN && sv restart qtcar-tmserver >/dev/null
echo "[$(date +%T)] stopped" >> $R/start.log
