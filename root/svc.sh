#!/bin/bash
# svc.sh: the parent of the scm-root service camfetch, started by start.sh as
# /run/scm-root/runsvdir-scm - a copy of /bin/bash under that name.
# Why the name: on every run-mode change (wake, sleep, park, ...) Tesla's /sbin/runmode_helper does
#   ps --ppid 1 -o pid=,comm= | grep -v runsvdir ... kill -9      ("Orphaned child procs found, removing")
# Started with setsid, every service was a child of PID 1 and was killed again and again (2026-12-12). Here only this
# shell is a child of PID 1, and its name contains "runsvdir" (as CoilShift's own runsvdir-sshd); the service is its
# child. Nothing of the car or CoilShift is changed. The service runs in a loop of its own (a fork of this shell,
# same name) that restarts it with a back-off. TERM to this shell ends it (stop.sh).
set -u
P=/var/lib/scm-root R=/run/scm-root S=/tmp/scm
log() { echo "[$(date +%T)] $*" >> $R/start.log; }
echo $$ > $R/svc.pid
loop() { # loop <name> <pidfile> <command...>
	local name=$1 pf=$2
	shift 2
	(
		read -r me _ < /proc/self/stat # bash 3.2 on the car: no $BASHPID
		echo $me > "$pf"
		ch="" d=5
		trap '[ -n "$ch" ] && kill -TERM $ch 2>/dev/null; wait; exit 0' TERM INT
		while :; do
			t0=$(date +%s)
			"$@" </dev/null >/dev/null 2>>$R/svc.err &
			ch=$!
			wait $ch
			rc=$?
			ch=""
			log "$name ended (rc $rc)"
			[ $(($(date +%s) - t0)) -gt 300 ] && d=5 || { d=$((d * 2)); [ $d -gt 300 ] && d=300; }
			sleep $d
		done
	) &
}
loop camfetch $R/sup.pid $R/camfetch -out $S/cameras.txt -route $S/route.txt -routecams $S/routecams.txt \
	-manual $P/seed.txt -log $R/camfetch.log -cache $R/camcache.json -fixed $P/fixed.json -listen 127.0.0.1:29880
trap 'kill -TERM $(jobs -p) 2>/dev/null; wait; log "services stopped"; exit 0' TERM INT
log "services started (runsvdir-scm $$)"
while :; do
	sleep 3600 &
	wait $!
done
