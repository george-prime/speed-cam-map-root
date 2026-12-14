#!/bin/bash
# tools/watch.sh: watchdog for a computer that is always on (cron, every 5 min) - the only autostart of the root
# service: nothing of the car or of CoilShift is changed, so after a reboot of the car nothing runs until started.
# crontab:  */5 * * * * /path/to/speed-cam-map-root/tools/watch.sh root@<car> -p 22 -i ~/.ssh/car
# Over ssh it
#   - starts camfetch and the hook (start.sh) when one is gone. start.sh restarts qtcar-tmserver (the map) when the
#     hook is missing: that only while the car is parked (from fsd-speed-control's log) or in the first 30 min
#     after a boot,
#   - ends orphans (a camfetch whose supervisor died: it would run twice after a new start),
#   - warns when camfetch is not listening although its supervisor runs.
# Log: watch.log next to this script (only changes and errors, one heartbeat a day).
set -u
[ $# -ge 1 ] || { sed -n '4p' "$0"; exit 1; }
D=$(cd "$(dirname "$0")" && pwd)
LOG=$D/watch.log
car=$1; shift
exec 9>"$D/.watch.lock"
flock -n 9 || exit 0
if [ -f "$LOG" ] && [ "$(stat -c %s "$LOG")" -gt 200000 ]; then tail -n 500 "$LOG" > "$LOG.tmp" && mv -f "$LOG.tmp" "$LOG"; fi
ts() { date '+%F %T'; }
remote() { # retries on ssh errors (rc 255)
	local rc
	for i in 1 2 3; do
		ssh -o BatchMode=yes -o ConnectTimeout=20 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 -o LogLevel=ERROR \
			"$@" "$car" 'bash -s' <<'EOF' 2>/dev/null
P=/var/lib/scm-root; R=/run/scm-root; did=""; warn=""
[ -r $P/start.sh ] || { echo "ERROR: $P/start.sh missing - install needed"; exit 3; }
up=$(cut -d. -f1 /proc/uptime)
last=$(cat $R/watch-boot 2>/dev/null); boot=$(cat /proc/sys/kernel/random/boot_id)
[ -n "$last" ] && [ "$last" != "$boot" ] && did="$did reboot(up ${up}s)"
mkdir -p $R && echo "$boot" > $R/watch-boot
if [ "$up" -ge 180 ] && [ ! -e $P/noboot ]; then
	alive() { [ -f $R/$1.pid ] && kill -0 "$(cat $R/$1.pid)" 2>/dev/null; }
	ppid() { awk '/^PPid/{print $2}' /proc/$1/status 2>/dev/null; }
	orph=""
	for p in $(pgrep -f "$R/camfetch"); do [ "$(readlink /proc/$p/exe)" = $R/camfetch ] && [ "$(ppid $p)" = 1 ] && orph="$orph $p"; done
	if [ -n "$orph" ]; then kill $orph 2>/dev/null; sleep 2; kill -9 $orph 2>/dev/null; did="$did orphans-ended:$orph"; fi
	tm=$(pidof QtCarTMServer | cut -d' ' -f1)
	hook=no; [ -n "$tm" ] && grep -q libscmhook /proc/$tm/maps 2>/dev/null && hook=yes
	missing=""
	alive sup || missing="$missing camfetch"
	svc=$(cat $R/svc.pid 2>/dev/null); [ -n "$svc" ] && [ "$(cat /proc/$svc/comm 2>/dev/null)" = runsvdir-scm ] || missing="$missing supervisor"
	[ $hook = yes ] || missing="$missing hook"
	if [ -n "$missing" ]; then
		state=$(grep -hE '^[0-9/]+ [0-9:]+ (driving|parked):' /run/coilshift/pkgs/net.georgeprime.fsd-speed-control/data/speedmenu.log 2>/dev/null | tail -1 | awk '{print $3}')
		if [ $hook = no ] && [ "$state" != "parked:" ] && [ "$up" -ge 1800 ]; then
			warn="$warn missing:$missing - hook missing and the car is not known to be parked (${state:-unknown}): not started"
		else
			nsenter -t 1 -m /bin/bash $P/start.sh || /bin/bash $P/start.sh
			sleep 5
			alive sup && did="$did started(missing:$missing, up ${up}s)" || did="$did started(missing:$missing, up ${up}s) STILL-DOWN"
		fi
	elif [ "$up" -ge 600 ] && ! netstat -ltn 2>/dev/null | grep -q '127.0.0.1:29880 '; then
		warn="$warn camfetch-not-listening($(tail -1 $R/camfetch.log 2>/dev/null))"
	fi
fi
[ -n "$warn" ] && echo "WARN:$warn${did:+ |$did}" || echo "ok${did:+:$did}"
EOF
		rc=$?
		[ $rc -ne 255 ] && return $rc
		sleep 5
	done
	return 255
}
out=$(remote "$@")
rc=$?
case $rc in
	0) [ "$out" = ok ] || echo "$(ts) $out" >> "$LOG" ;;
	255) echo "$(ts) car not reachable" >> "$LOG" ;;
	*) echo "$(ts) rc=$rc $out" >> "$LOG" ;;
esac
grep -q "^$(date +%F) heartbeat" "$LOG" 2>/dev/null || { [ $rc -eq 0 ] && echo "$(date +%F) heartbeat: all ok" >> "$LOG"; }
exit 0
