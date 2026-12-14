# Speed Cam Map – Root-Dienst (Blitzer)

Zeigt die Blitzer von blitzer.de entlang der aktiven Route auf der Karte des Autos. Läuft als root, ohne CoilShift-Sandbox.

Er besteht aus zwei Teilen:

- **camfetch**:
  - holt die Blitzer von der öffentlichen blitzer.de-Karte, entlang der Route und rund ums Auto, in Kacheln von etwa 8–10 km;
  - schreibt die Liste nach `/tmp/scm/cameras.txt`;
  - stellt auf `127.0.0.1:29880` die Datei `ahead.json` bereit (Blitzer voraus), zum Beispiel für das Paket FSD Speed;
  - hält feste Blitzer dauerhaft in `/var/lib/scm-root/fixed.json` und mobile 15 Minuten.
- **libscmhook.so**, ein Hook in `QtCarTMServer` (per `LD_PRELOAD`, ohne ptrace):
  - fängt die Navigationsantworten ab und fügt die Blitzer als Kartenpunkte in die Route ein;
  - schreibt die aktuelle Route für camfetch nach `/tmp/scm/route.txt`.

Nichts am Auto wird dauerhaft verändert. Der Hook kommt über eine Kopie des Startskripts von `qtcar-tmserver` hinein, die per bind-mount über `/etc/sv/qtcar-tmserver/run` gelegt wird. Nach einem Neustart des Autos ist alles wieder original.

Die Enhanced Dashcam ist eine eigene Installation (`/var/lib/edcam-root`) und läuft unabhängig davon.

## Rechtliches – bitte zuerst lesen

- **Verbote:** Warnungen vor Geschwindigkeitskontrollen sind in mehreren Ländern verboten, schon das Mitführen oder Betreiben eines solchen Systems im Fahrzeug.
  - **Schweiz:** Art. 98a SVG.
  - **Deutschland:** § 23 Abs. 1c StVO.
  - Prüfe die Regeln dort, wo du fährst. Die Verantwortung liegt bei dir.
- **Eingriff in die Software des Autos:** Root-Zugang und ein Hook in der Navigation können Garantie, Updates und den Betrieb des Fahrzeugs beeinträchtigen. Nutzung auf eigenes Risiko.
- **Projekt:** Ein inoffizielles Projekt ohne Verbindung zu Tesla oder blitzer.de. Die Blitzerdaten kommen von der öffentlichen Karte von blitzer.de, deren Nutzungsbedingungen gelten.

## Wie es zusammenspielt

```
QtCarTMServer (Navigation)                              camfetch (root)
──────────────────────────                              ───────────────────────────────────
libscmhook.so  ── route.txt ─────────────────────────►  Route in 8-km-Stücke teilen,
               ◄─ cameras.txt ───────────────────────   blitzer.de-Kacheln holen
fügt die Blitzer in road_object_data der Route ein      ahead.json auf 127.0.0.1:29880
```

**Dateien in `/tmp/scm`** (die Sandbox von QtCarTMServer sieht diesen Ordner):

| Datei | |
|---|---|
| `cameras.txt` | Blitzerliste von camfetch (`lat lon typ limit id [richtung]`) |
| `route.txt` | aktuelle Route (polyline6 pro Etappe), vom Hook |
| `routecams.txt` | die tatsächlich eingefügten Blitzer, vom Hook |
| `off` | **Notschalter:** Solange die Datei existiert, reicht der Hook alles unverändert durch |
| `busy` | existiert nur, während der Hook arbeitet. Liegt sie beim Start noch da, ist der Prozess beim letzten Mal im Hook abgestürzt, und der Hook bleibt aus, bis jemand sie löscht |

Bei jedem Fehler parst der Hook die Originalantwort, das Auto verhält sich dann wie ohne Hook. Das gilt für einen Fehler beim Umbau, eine leere Liste und eine abgelehnte Antwort.

**Prozesse:**
- camfetch läuft unter dem Elternprozess `runsvdir-scm`, einer Kopie von `/bin/bash`.
- Der Name ist wichtig: Teslas `runmode_helper` tötet bei jedem Wechsel des Betriebsmodus jeden direkten Kindprozess von PID 1, dessen Name nicht `runsvdir` enthält.
- Nach einem Absturz startet camfetch neu, die Wartezeit wächst von 5 s bis höchstens 5 min.

## Voraussetzungen

- Tesla mit Root-Zugang per SSH auf den MCU (x86-64).
- **Zum Bauen:**
  - gcc für x86-64 Linux (glibc);
  - Go in der Version aus `camfetch/go.mod`.

## Bauen, installieren, updaten

```bash
./build.sh
./install.sh root@<auto> [ssh-Optionen]      # z. B. ./install.sh root@100.64.0.5 -p 22 -i ~/.ssh/auto
```

`install.sh` macht Folgendes:

1. Es prüft die Dateien auf dem Auto (`SHA256SUMS`).
2. Es ersetzt sie einzeln in `/var/lib/scm-root`. `fixed.json` bleibt dabei erhalten.
3. Es startet camfetch neu.

Ein neuer Hook wirkt erst, wenn `QtCarTMServer` neu startet. Das passiert beim nächsten Neustart des Autos. Alternativ im **Stand**: `stop.sh` und danach `start.sh` ausführen, dabei startet die Karte neu.

Die Version von camfetch steht in `camfetch/VERSION`.

## Nach einem Neustart des Autos

Es startet nichts von selbst. `start.sh` von Hand ausführen oder den Wachhund einrichten.

**Von Hand:**
```bash
ssh root@<auto> 'nsenter -t 1 -m /bin/bash /var/lib/scm-root/start.sh'
```

**Wachhund:** auf einem Rechner, der immer läuft, per cron:
```
*/5 * * * * /pfad/zu/speed-cam-map-root/tools/watch.sh root@<auto> -p 22 -i ~/.ssh/auto
```

Der Wachhund:
- startet camfetch und den Hook, wenn etwas fehlt;
- startet `qtcar-tmserver` für den Hook nur neu, wenn das Auto parkt oder in den ersten 30 Minuten nach einem Neustart. Den Fahrzustand liest er aus dem Log von FSD Speed;
- beendet verwaiste camfetch-Prozesse;
- meldet, wenn camfetch nicht auf Port 29880 lauscht;
- schreibt nur Änderungen und Fehler nach `tools/watch.log`, dazu eine Zeile pro Tag.

## Auf dem Auto

| Befehl | Wirkung |
|---|---|
| `bash /var/lib/scm-root/start.sh` | starten (idempotent) |
| `bash /var/lib/scm-root/stop.sh` | stoppen. Hook sofort durchreichen, camfetch aus, Original-Startskript zurück, `qtcar-tmserver` einmal neu starten (**nur im Stand**) |
| `touch /tmp/scm/off` | Hook sofort aus, ohne Neustart. Mit `rm /tmp/scm/off` wieder an |
| `touch /var/lib/scm-root/noboot` | Wachhund startet nichts mehr |

| Log | Inhalt |
|---|---|
| `/run/scm-root/start.log` | Start, Stopp, Abstürze |
| `/run/scm-root/camfetch.log` | Abrufe, Routen, Blitzer |
| `/run/scm-root/svc.err` | Fehlerausgaben |

## Deinstallieren

Im Stand ausführen:
```bash
ssh root@<auto> 'bash /var/lib/scm-root/stop.sh; rm -rf /var/lib/scm-root /run/scm-root /tmp/scm'
```

Danach den Wachhund aus der crontab nehmen.

## Dateien

```
root/start.sh          starten: Hook per bind-mount, camfetch unter runsvdir-scm
root/stop.sh           stoppen, Original wiederherstellen
root/svc.sh            Elternprozess runsvdir-scm
root/seed.txt          leere manuelle Blitzerliste (Testzwecke)
hook/scmhook.c         der LD_PRELOAD-Hook (interponiert MessageLite::ParseFromArray)
hook/navinject_core.c  Umbau der Navigationsantwort (eingebunden von scmhook.c)
camfetch/              blitzer.de-Abruf, ahead.json (Go); Teile portiert aus michijes „Blitzer alerts“ (MIT, LICENSE-michije)
LICENSE                MIT
build.sh  install.sh   bauen, aufs Auto bringen
tools/watch.sh         Wachhund
```
