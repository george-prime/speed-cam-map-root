# Speed Cam Map – root service

Shows the speed cameras from blitzer.de along the active route on the car's map. It runs as root, outside the CoilShift sandbox.

It has two parts:

- **camfetch**:
  - fetches the speed cameras from the public blitzer.de map, along the route and around the car, in tiles of about 8–10 km;
  - writes the list to `/tmp/scm/cameras.txt`;
  - serves `ahead.json` (the cameras ahead) on `127.0.0.1:29880`, e.g. for the FSD Speed package;
  - keeps fixed cameras permanently in `/var/lib/scm-root/fixed.json`, and mobile ones for 15 minutes.
- **libscmhook.so**, a hook in `QtCarTMServer` (via `LD_PRELOAD`, no ptrace):
  - intercepts the navigation responses and works out which cameras lie on the route (`routecams.txt`, the source of `ahead.json`);
  - adds them to the route as map points (CoilShift does not draw them). `touch /var/lib/scm-root/nodraw` (then `start.sh`) makes the hook read-only: it still writes the route and the route cameras, but the map stays untouched;
  - writes the current route to `/tmp/scm/route.txt` for camfetch.

Nothing on the car is changed permanently. The hook gets in through a copy of the `qtcar-tmserver` start script, which is bind-mounted over `/etc/sv/qtcar-tmserver/run`. After a reboot of the car everything is stock again. The copy puts the hook first in `LD_PRELOAD` and in `SANDBOX_LD_PRELOAD`: since CoilShift 261222 the sandbox replaces `LD_PRELOAD` with the latter.

## Legal – read this first

- **Bans:** Warning of speed checks is illegal in several countries, including carrying or running such a system in a vehicle.
  - **Switzerland:** Art. 98a SVG.
  - **Germany:** § 23 (1c) StVO.
  - Check the rules where you drive. You are responsible.
- **Modifying the car's software:** Root access and a hook in the navigation may affect warranty, updates and the operation of the vehicle. Use at your own risk.
- **Project:** An unofficial project with no affiliation with Tesla or blitzer.de. The camera data comes from the public blitzer.de map; its terms of use apply.

## How it fits together

```
QtCarTMServer (navigation)                              camfetch (root)
──────────────────────────                              ───────────────────────────────────
libscmhook.so  ── route.txt ─────────────────────────►  splits the route into 8 km pieces,
               ◄─ cameras.txt ───────────────────────   fetches blitzer.de tiles
adds the cameras to the route's road_object_data        ahead.json on 127.0.0.1:29880
```

**Files in `/tmp/scm`** (the QtCarTMServer sandbox sees this folder):

| File | |
|---|---|
| `cameras.txt` | camera list from camfetch (`lat lon type limit id [direction]`) |
| `route.txt` | current route (polyline6 per leg), from the hook |
| `routecams.txt` | the cameras on the route, added to the map (not with `nodraw`), from the hook |
| `noinject` | read-only: route and route cameras are written, the map gets the original response. Created by `start.sh` when `/var/lib/scm-root/nodraw` exists |
| `off` | **Kill switch:** while this file exists, the hook passes everything through unchanged |
| `busy` | exists only while the hook is working. If it is still there at start, the process crashed in the hook last time, and the hook stays off until someone deletes it |

On any error the hook parses the original response, and the car behaves as without the hook. That covers a failed rebuild, an empty list and a rejected response.

**Processes:**
- camfetch runs under the parent process `runsvdir-scm`, a copy of `/bin/bash`.
- The name matters: on every run-mode change, Tesla's `runmode_helper` kills every direct child of PID 1 whose name does not contain `runsvdir`.
- After a crash camfetch restarts; the delay grows from 5 s to at most 5 min.

## Requirements

- A Tesla with root SSH access to the MCU (x86-64).
- **To build:**
  - gcc for x86-64 Linux (glibc);
  - Go, the version in `camfetch/go.mod`.

## Build, install, update

```bash
./build.sh
./install.sh root@<car> [ssh options]      # e.g. ./install.sh root@100.64.0.5 -p 22 -i ~/.ssh/car
```

`install.sh` does the following:

1. It checks the files on the car (`SHA256SUMS`).
2. It replaces them one by one in `/var/lib/scm-root`. `fixed.json` is kept.
3. It restarts camfetch.

A new hook only takes effect when `QtCarTMServer` restarts, which happens at the next reboot of the car. Alternatively, while **parked**: run `stop.sh` and then `start.sh`; the map restarts.

The camfetch version is in `camfetch/VERSION`.

## After a reboot of the car

Nothing starts by itself. Run `start.sh` by hand or set up the watchdog.

**By hand:**
```bash
ssh root@<car> 'nsenter -t 1 -m /bin/bash /var/lib/scm-root/start.sh'
```

**Watchdog:** on a computer that is always on, via cron:
```
*/5 * * * * /path/to/speed-cam-map-root/tools/watch.sh root@<car> -p 22 -i ~/.ssh/car
```

The watchdog:
- starts camfetch and the hook when something is missing;
- restarts `qtcar-tmserver` for the hook only while the car is parked or in the first 30 minutes after a boot. It reads the driving state from the FSD Speed package's log. `start.sh` tries at most 3 restarts per boot; when the hook still does not load, it logs why and stops trying;
- ends orphaned camfetch processes;
- warns when camfetch is not listening on port 29880;
- writes only changes and errors to `tools/watch.log`, plus one line a day.

## On the car

| Command | Effect |
|---|---|
| `bash /var/lib/scm-root/start.sh` | start (idempotent) |
| `bash /var/lib/scm-root/stop.sh` | stop: hook passes through at once, camfetch off, original start script back, one restart of `qtcar-tmserver` (**parked only**) |
| `touch /tmp/scm/off` | hook off at once, without a restart. `rm /tmp/scm/off` turns it back on |
| `touch /var/lib/scm-root/noboot` | the watchdog starts nothing any more |

| Log | Content |
|---|---|
| `/run/scm-root/start.log` | start, stop, crashes |
| `/run/scm-root/camfetch.log` | fetches, routes, cameras |
| `/run/scm-root/svc.err` | error output |

## Uninstall

While parked:
```bash
ssh root@<car> 'bash /var/lib/scm-root/stop.sh; rm -rf /var/lib/scm-root /run/scm-root /tmp/scm'
```

Then remove the watchdog from the crontab.

## Files

```
root/start.sh          start: hook via bind mount, camfetch under runsvdir-scm
root/stop.sh           stop, restore the original
root/svc.sh            parent process runsvdir-scm
root/seed.txt          empty manual camera list (testing)
hook/scmhook.c         the LD_PRELOAD hook (interposes MessageLite::ParseFromArray)
hook/navinject_core.c  rebuilds the navigation response (included by scmhook.c)
camfetch/              blitzer.de fetcher, ahead.json (Go); parts ported from michije's "Blitzer alerts" (MIT, LICENSE-michije)
LICENSE                MIT
build.sh  install.sh   build, copy to the car
tools/watch.sh         watchdog
```
