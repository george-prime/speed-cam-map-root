// camfetch keeps navinject's camera list filled with cameras from the public
// blitzer.de map along the active route.
//
//   - While the service is on, no route is known and the car is out of P, one
//     10x10 km box around the car is fetched ("start box") and refetched only
//     after the car moved 3 km, at most every 5 minutes. Parked without a route,
//     the start box is fetched once and never again while parked. Parked with a
//     route, the route is loaded as below.
//   - When navinject reports a new route (-route file), the route is cut into
//     8 km chunks. Chunks 0..2 are fetched right away (three requests, ~24 km);
//     after that the chunk the car is in plus two ahead are kept fetched (~16-24 km).
//     A chunk already covered by a fresh box (start box, earlier route) costs
//     no request.
//   - The rest of the route is fetched slowly in the background (prefill.go):
//     one request per 10 s at most, chunk by chunk, also while parked, so the
//     list grows towards the destination. A chunk fetched more than 30 minutes
//     before the car reaches it is fetched again when it enters the window.
//   - Boxes of the current route ahead of the car are kept until the car has
//     passed them; other boxes are dropped after 2 hours.
//   - Mobile cameras expire 15 minutes after their fetch (also in the cache);
//     while driving, the chunk of the car and the next are fetched again every
//     5 minutes. Stationary cameras are kept permanently (fixedstore.go).
//   - The merged list (manual list first, then fetched cameras) goes to -out,
//     written atomically and only when its bytes change. navinject re-reads it
//     at the next route response.
//
// Everything it writes lives in $CSDK_RUN (tmpfs). It never writes to flash.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var version = "dev"

type config struct {
	out, routePath, manual, logPath, endpoint, posFile, cache string
	feed, routeCams, fixed, listen                            string
	chunkLen, margin, startHalf, moveRefetch                  float64
	ahead                                                     int
	tick, prefillEvery                                        time.Duration
}

// fetched is one fetched box and the single markers in it.
type fetched struct {
	box      geoBox
	at       time.Time
	markers  []marker
	complete bool
	what     string
	route    string // route ID for chunk boxes, "" for the start box
	chunk    int    // chunk index on that route, -1 for the start box
	noMobile bool   // the mobile cameras of this box have expired and were dropped
}

// expireMobile drops the mobile cameras of every box older than mobileFor.
func (a *app) expireMobile(now time.Time) {
	for _, f := range a.boxes {
		if f.noMobile || now.Sub(f.at) < mobileFor {
			continue
		}
		f.noMobile = true
		kept := make([]marker, 0, len(f.markers))
		for _, m := range f.markers {
			if cameraType(m) != "mobile" {
				kept = append(kept, m)
			}
		}
		if len(kept) != len(f.markers) {
			f.markers = kept
			a.outDirty, a.cacheDirty = true, true
		}
	}
}

type fileSig struct {
	size  int64
	mtime time.Time
	ok    bool
}

func statSig(path string) fileSig {
	st, err := os.Stat(path)
	if err != nil {
		return fileSig{}
	}
	return fileSig{st.Size(), st.ModTime(), true}
}

const (
	freshFor     = 15 * time.Minute // the start box is refetched after this while driving
	coverFor     = 30 * time.Minute // a box this young covers a chunk without a new request
	keepFor      = 2 * time.Hour    // boxes older than this are dropped
	maxBoxes     = 400              // other boxes (earlier routes, start box), each kept up to keepFor; ~3000 km
	refreshAfter = 30 * time.Minute // a chunk older than this is refetched when the car gets near
	// Mobile cameras (cameraType "mobile") are spontaneous: they never stay longer than mobileFor - not in the
	// list, not in ahead.json, not in the tmpfs cache (decided 2026-12-06: at most a day; 15 min is far below).
	// While driving, the chunk the car is in and the next one are refetched every mobileRefresh so new ones come
	// in (~12 requests per hour of driving).
	mobileFor      = 15 * time.Minute
	mobileRefresh  = 5 * time.Minute
	startSpacing   = 5 * time.Minute
	roundSpacing   = 2 * time.Second
	budgetWindow   = 10 * time.Minute
	budgetRounds   = 15 // rounds per window; a round is 1 request plus at most 16 cluster splits
	coverInset     = 150.0
	offRouteM      = 2000.0
	maxChunkFails  = 4
	logMax         = 256 << 10
	posEveryRoute  = 5 * time.Second
	posEveryFree   = 20 * time.Second
	shiftEvery     = 10 * time.Second
	maxManualLines = 5000
)

type app struct {
	cfg    config
	client *markerClient
	reader *dbusReader
	log    *logger
	now    func() time.Time

	boxes []*fetched

	// route
	rt         *route
	rtSig      fileSig
	seg        int
	along, off float64
	done       map[int]bool
	fails      map[int]int
	retryAt    map[int]time.Time
	chunkAt    map[int]time.Time // when chunk k was fetched (or found covered)

	// background prefill
	bg          *bgJob
	prefillDone bool
	lastReq     time.Time // last HTTP request of any kind

	// tmpfs cache (cache.go)
	cacheRoute string
	cacheDone  map[int]bool
	cacheAt    map[int]time.Time
	cacheDirty bool
	cacheSaved time.Time

	// vehicle
	havePos       bool
	lat, lon      float64
	posAt         time.Time
	parked        bool
	shiftAt       time.Time
	posAfterShift bool

	// start box
	start      *fetched
	startTry   time.Time
	startFails int
	lastRound  time.Time
	rounds     []time.Time
	manSig     fileSig
	lastOut    []byte
	outDirty   bool
	routeQuiet bool // logged that the car left the route

	feed  feedState   // ahead.json (ahead.go)
	srv   *feedServer // ahead.json over HTTP (serve.go); nil without -listen
	fixed fixedStore  // stationary cameras kept on flash (fixedstore.go)
}

func main() {
	var c config
	flag.StringVar(&c.out, "out", "", "camera list for navinject -M (written atomically, only on change)")
	flag.StringVar(&c.routePath, "route", "", "route file written by navinject -R")
	flag.StringVar(&c.manual, "manual", "", "manual camera list merged in front (optional)")
	flag.StringVar(&c.logPath, "log", "", "log file (bounded, rotated to .1); default stderr")
	flag.StringVar(&c.endpoint, "endpoint", markerBase, "marker API endpoint")
	flag.StringVar(&c.cache, "cache", "", "tmpfs cache of fetched boxes, kept across restarts (optional)")
	flag.StringVar(&c.feed, "feed", "", "ahead.json feed for other packages: cameras on the route ahead (optional)")
	flag.StringVar(&c.fixed, "fixed", "", "permanent store of the stationary cameras ($CSDK_STATE, optional)")
	flag.StringVar(&c.listen, "listen", "", "serve ahead.json read-only over HTTP on this IPv4 loopback address (FSD Speed Control: "+feedListen+"; optional)")
	flag.StringVar(&c.routeCams, "routecams", "", "cameras navinject injected into the route (navinject -O), for -feed")
	flag.StringVar(&c.posFile, "pos", "", "test: read \"lat lon [P]\" from this file instead of D-Bus")
	flag.Float64Var(&c.chunkLen, "chunk", 8000, "route chunk length in metres")
	flag.Float64Var(&c.margin, "margin", 400, "chunk box margin in metres")
	flag.Float64Var(&c.startHalf, "start-half", 5000, "start box half width in metres")
	flag.Float64Var(&c.moveRefetch, "start-move", 3000, "refetch the start box after this move in metres")
	flag.IntVar(&c.ahead, "ahead", 2, "chunks kept fetched ahead of the current one")
	flag.DurationVar(&c.tick, "tick", 2*time.Second, "loop period")
	flag.DurationVar(&c.prefillEvery, "prefill-every", 10*time.Second, "background prefill of the whole route: at most one request per this period (0 = off)")
	showVersion := flag.Bool("version", false, "print version")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	if c.out == "" || c.routePath == "" {
		fmt.Fprintln(os.Stderr, "usage: camfetch -out FILE -route FILE [-manual FILE] [-log FILE]")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	a := newApp(c)
	srvDone := make(chan struct{})
	if c.listen != "" {
		a.srv = &feedServer{}
		go func() { serveFeed(ctx, c.listen, a.srv, a.log.printf); close(srvDone) }()
	} else {
		close(srvDone)
	}
	a.loadCache()
	a.loadFixed()
	a.log.printf("camfetch %s start (chunk %.0f m, %d ahead, start box %.0f km, prefill every %s)", version, c.chunkLen, c.ahead, 2*c.startHalf/1000, c.prefillEvery)
	a.run(ctx)
	stop()
	<-srvDone
	a.maybeSaveCache(time.Now(), true)
	a.saveFixed(time.Now(), true)
	if c.feed != "" {
		os.Remove(c.feed) // no stale feed once nobody keeps it current
	}
	a.log.printf("camfetch stop")
	a.reader.close()
}

func newApp(c config) *app {
	a := &app{cfg: c, client: newMarkerClient(), reader: newDBusReader(), log: newLogger(c.logPath), now: time.Now}
	a.fixed.cams = map[string]*fixedCam{}
	a.resetRoute()
	if b, err := os.ReadFile(c.out); err == nil {
		a.lastOut = b
	}
	a.outDirty = true // the manual list alone is written at start
	return a
}

func (a *app) resetRoute() {
	a.done, a.fails, a.retryAt, a.chunkAt = map[int]bool{}, map[int]int{}, map[int]time.Time{}, map[int]time.Time{}
	a.bg, a.prefillDone = nil, false
	a.seg, a.along, a.off, a.routeQuiet = 0, 0, 0, false
}

func (a *app) run(ctx context.Context) {
	t := time.NewTimer(a.cfg.tick)
	defer t.Stop()
	for {
		a.step(ctx)
		t.Reset(a.nextTick())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// idleTick is the loop period while there is nothing to do (AGENTS.md rule 7):
// parked with no route, or parked with the route fully loaded. The shift state
// is read every shiftEvery anyway, and a new route is noticed within this period.
const idleTick = shiftEvery

func (a *app) nextTick() time.Duration {
	if a.parked && a.bg == nil && (a.rt == nil || a.prefillDone || a.cfg.prefillEvery <= 0) && a.cfg.tick < idleTick {
		return idleTick
	}
	if a.feed.near && !a.parked && a.cfg.tick > feedNearEvery {
		return feedNearEvery
	}
	return a.cfg.tick
}

// step is one loop pass: route file, vehicle, at most one fetch round, output.
func (a *app) step(ctx context.Context) {
	now := a.now()
	a.checkRoute()
	a.readVehicle(ctx, now)
	if a.rt != nil && a.havePos && a.posAt.Equal(now) {
		a.along, a.off, a.seg = a.rt.progress(a.lat, a.lon, a.seg)
	}
	a.expireMobile(now)
	a.maybeFetch(ctx, now)
	a.prefill(ctx, now)
	if s := statSig(a.cfg.manual); a.cfg.manual != "" && s != a.manSig {
		a.manSig, a.outDirty = s, true
	}
	if a.outDirty {
		a.writeOut()
	}
	a.publishFeed(now)
	a.maybeSaveCache(now, false)
	a.saveFixed(now, false)
}

func (a *app) checkRoute() {
	s := statSig(a.cfg.routePath)
	if s == a.rtSig {
		return
	}
	a.rtSig = s
	if !s.ok {
		return // keep the last route; navinject restarts rewrite the file
	}
	r, err := readRouteFile(a.cfg.routePath)
	if err != nil || r == nil {
		a.log.printf("route: %v", err)
		return
	}
	if a.rt != nil && a.rt.ID == r.ID {
		return
	}
	a.rt = r
	a.resetRoute()
	a.posAt = time.Time{} // read the position now, to place the car on the new route
	n := int(math.Ceil(r.length() / a.cfg.chunkLen))
	a.log.printf("route %s: %.1f km, %d points, %d chunk(s)", r.ID, r.length()/1000, len(r.Pts), n)
	a.restoreRoute()
	a.cacheDirty = true
}

func (a *app) readVehicle(ctx context.Context, now time.Time) {
	if a.cfg.posFile != "" {
		a.readPosFile(now)
		return
	}
	if a.shiftAt.IsZero() || now.Sub(a.shiftAt) >= shiftEvery {
		a.shiftAt = now
		if p, err := a.reader.shiftParked(ctx); err == nil {
			if p != a.parked {
				a.parked = p
				a.posAt = time.Time{}
			}
		}
	}
	every := posEveryFree
	if a.rt != nil {
		every = posEveryRoute
	}
	if a.feed.near {
		every = feedNearEvery // a route camera within 2 km: the feed's distances follow every second
	}
	if a.parked && !a.posAt.IsZero() {
		return // parked: one position is enough
	}
	if !a.posAt.IsZero() && now.Sub(a.posAt) < every {
		return
	}
	lat, lon, err := a.reader.position(ctx)
	if err != nil {
		if a.posAt.IsZero() {
			a.posAt = now.Add(-every + 5*time.Second) // retry in 5 s, not on every tick
		}
		return
	}
	a.setPos(lat, lon, now)
}

func (a *app) readPosFile(now time.Time) {
	b, err := os.ReadFile(a.cfg.posFile)
	if err != nil {
		return
	}
	f := strings.Fields(string(b))
	if len(f) < 2 {
		return
	}
	lat, e1 := strconv.ParseFloat(f[0], 64)
	lon, e2 := strconv.ParseFloat(f[1], 64)
	if e1 != nil || e2 != nil || !validCoordinate(lat, lon) {
		return
	}
	a.setPos(lat, lon, now)
	a.parked = len(f) > 2 && strings.EqualFold(f[2], "P")
}

// routeActive: a route is known, the car is not far off it and not at its end.
func (a *app) routeActive() bool {
	if a.rt == nil {
		return false
	}
	if a.havePos && a.off > offRouteM {
		if !a.routeQuiet {
			a.log.printf("route: car %.1f km off the route, route fetches paused", a.off/1000)
			a.routeQuiet = true
		}
		return false
	}
	if a.routeQuiet {
		a.log.printf("route: back on the route at %.1f km", a.along/1000)
		a.routeQuiet = false
	}
	return a.along < a.rt.length()-200
}

func (a *app) budgetLeft(now time.Time) bool {
	k := 0
	for _, t := range a.rounds {
		if now.Sub(t) < budgetWindow {
			a.rounds[k] = t
			k++
		}
	}
	a.rounds = a.rounds[:k]
	return len(a.rounds) < budgetRounds
}

func (a *app) maybeFetch(ctx context.Context, now time.Time) {
	if now.Sub(a.lastRound) < roundSpacing || !a.budgetLeft(now) {
		return
	}
	if a.routeActive() {
		cur := int(a.along / a.cfg.chunkLen)
		for k := cur; k <= cur+a.cfg.ahead; k++ {
			// the chunk the car is in and the next: every mobileRefresh while driving (mobile cameras)
			maxAge := refreshAfter
			if !a.parked && k <= cur+1 {
				maxAge = mobileRefresh
			}
			if a.done[k] && (a.parked || a.chunkAt[k].IsZero() || now.Sub(a.chunkAt[k]) < maxAge) {
				continue // fetched recently enough, given up, or parked (refresh once moving)
			}
			if now.Before(a.retryAt[k]) {
				continue
			}
			box, ok := a.rt.chunkBox(k, a.cfg.chunkLen, a.cfg.margin)
			if !ok {
				break
			}
			if a.covered(k, now, min(maxAge, coverFor)) {
				a.done[k], a.chunkAt[k], a.cacheDirty = true, now, true
				a.log.printf("chunk %d (%.0f-%.0f km): covered by earlier boxes, no request", k, float64(k)*a.cfg.chunkLen/1000, float64(k+1)*a.cfg.chunkLen/1000)
				continue
			}
			if a.bg != nil && a.bg.k == k {
				a.bg = nil // the priority round takes over this chunk
			}
			what := fmt.Sprintf("chunk %d", k)
			if a.done[k] {
				what = fmt.Sprintf("chunk %d refresh", k)
			}
			f := a.round(ctx, now, box, what)
			if f == nil {
				if a.done[k] {
					a.chunkAt[k] = now // keep the old boxes, try again after refreshAfter
				} else {
					a.chunkFailed(k, now, "", nil)
				}
			} else {
				f.route, f.chunk = a.rt.ID, k
				a.done[k], a.chunkAt[k], a.cacheDirty = true, now, true
				a.prune(now) // a refresh supersedes the chunk's older box
			}
			return // one round per step
		}
		return
	}
	if !a.havePos || (a.parked && a.start != nil) {
		// parked without a route: the start box once (one request), never refetched while parked. A route
		// entered while parked reaches navinject in a single response, before its own chunks could be
		// fetched: the cameras around the car must already be in the list then (bench 2026-12-06).
		return
	}
	need := a.start == nil
	if a.start != nil {
		c := a.start.center()
		moved := haversine(c.Lat, c.Lon, a.lat, a.lon)
		need = moved > a.cfg.moveRefetch || (!a.parked && now.Sub(a.start.at) > freshFor)
		if need && now.Sub(a.start.at) < startSpacing {
			return
		}
	}
	if !need || now.Before(a.startTry) {
		return
	}
	f := a.round(ctx, now, boxAround(a.lat, a.lon, a.cfg.startHalf), "start box")
	if f == nil {
		if a.startFails < 5 {
			a.startFails++
		}
		a.startTry = now.Add(time.Duration(min(60<<a.startFails, 600)) * time.Second / 2)
		return
	}
	a.startFails = 0
	a.start = f
}

func (f *fetched) center() point {
	return point{(f.box.South + f.box.North) / 2, (f.box.West + f.box.East) / 2}
}

// covered: every route point of chunk k lies inside one fresh, complete box,
// at least coverInset metres from its edge.
func (a *app) covered(k int, now time.Time, maxAge time.Duration) bool {
	from, to := float64(k)*a.cfg.chunkLen, float64(k+1)*a.cfg.chunkLen
	var inner []geoBox
	for _, f := range a.boxes {
		if f.complete && now.Sub(f.at) < maxAge {
			inner = append(inner, inset(f.box, coverInset))
		}
	}
	if len(inner) == 0 {
		return false
	}
	seen := false
	for i, p := range a.rt.Pts {
		if a.rt.Cum[i] < from || a.rt.Cum[i] > to {
			continue
		}
		seen = true
		in := false
		for _, b := range inner {
			if b.has(p.Lat, p.Lon) {
				in = true
				break
			}
		}
		if !in {
			return false
		}
	}
	return seen
}

func inset(b geoBox, m float64) geoBox {
	dlat := m / metresPerDegree
	dlon := m / (metresPerDegree * lonScale((b.South+b.North)/2))
	return geoBox{b.South + dlat, b.West + dlon, b.North - dlat, b.East - dlon}
}

// round fetches one box (with cluster splits) and stores it. nil on failure.
func (a *app) round(ctx context.Context, now time.Time, box geoBox, what string) *fetched {
	a.lastRound, a.lastReq = now, now
	a.rounds = append(a.rounds, now)
	t0 := time.Now()
	r := a.client.round(ctx, a.cfg.endpoint, box)
	ms := time.Since(t0).Milliseconds()
	if r.Err != nil {
		a.log.printf("%s: fetch failed after %d ms: %v", what, ms, r.Err)
		return nil
	}
	f := &fetched{box: box, at: now, markers: r.Markers, complete: r.Complete, what: what, chunk: -1}
	a.boxes = append(a.boxes, f)
	a.fixedUpdate(f, now)
	a.prune(now)
	a.outDirty, a.cacheDirty = true, true
	note := ""
	if !r.Complete {
		note = fmt.Sprintf(", %d tile(s) unresolved", r.Unresolved)
	}
	a.log.printf("%s: %d camera(s), %d request(s), %d ms%s", what, len(r.Markers), 1+r.SubRequests, ms, note)
	return f
}

// prune drops old boxes. Boxes of the current route from the chunk before the
// car onwards are kept however old (a refresh replaces them); of the others
// only the newest maxBoxes younger than keepFor stay.
func (a *app) prune(now time.Time) {
	cur := int(a.along / a.cfg.chunkLen)
	var keep, other []*fetched
	newest := map[int]*fetched{}
	for _, f := range a.boxes {
		switch {
		case a.rt != nil && f.route == a.rt.ID && f.chunk >= cur-1,
			a.rt == nil && f.route != "" && f.route == a.cacheRoute: // cached route not read yet
			keep = append(keep, f)
			newest[f.chunk] = f
		case now.Sub(f.at) < keepFor:
			other = append(other, f)
		}
	}
	if len(other) > maxBoxes {
		other = other[len(other)-maxBoxes:]
	}
	boxes := make([]*fetched, 0, len(keep)+len(other))
	for _, f := range keep {
		if newest[f.chunk] == f {
			boxes = append(boxes, f)
		}
	}
	a.boxes = append(boxes, other...)
	if a.start != nil {
		keep := false
		for _, f := range a.boxes {
			if f == a.start {
				keep = true
			}
		}
		if !keep {
			a.start = nil
		}
	}
}

// ---- output -------------------------------------------------------------------

func camID(m marker) string {
	id := markerID(m)
	var b strings.Builder
	b.WriteString("blz-")
	for _, c := range []byte(id) {
		if b.Len() >= 40 {
			break
		}
		if c > ' ' && c < 0x7f {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// buildOut renders the list: manual lines first (as written), then the fetched
// cameras sorted by id, newest box winning for duplicates. Line format:
// "lat lon type limit id [dir]", dir = "to:lat,lon", "from:lat,lon" or
// "dir:deg" when the comment names the measured direction (direction.go).
func (a *app) buildOut() []byte {
	var buf bytes.Buffer
	buf.WriteString("# camfetch: manual list, then blitzer.de cameras along the route\n")
	if a.cfg.manual != "" {
		if b, err := os.ReadFile(a.cfg.manual); err == nil {
			n := 0
			for _, line := range strings.Split(string(b), "\n") {
				line = strings.TrimSpace(line)
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				if n++; n > maxManualLines {
					break
				}
				buf.WriteString(line)
				buf.WriteByte('\n')
			}
		}
	}
	type cam struct {
		lat, lon float64
		vmax     int
		dir      string
	}
	places := newPlaceIndex(a.boxes)
	cams := map[string]cam{}
	for _, c := range a.fixed.cams { // stationary cameras of earlier fetches (fixedstore.go); boxes win
		cams[camID(c.M)] = cam{c.M.Lat, c.M.Lon, c.M.Vmax, travelDir(c.M, places).token()}
	}
	for _, f := range a.boxes {
		for _, m := range f.markers {
			cams[camID(m)] = cam{m.Lat, m.Lon, m.Vmax, travelDir(m, places).token()}
		}
	}
	ids := make([]string, 0, len(cams))
	for id := range cams {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		c := cams[id]
		if c.dir != "" {
			// 6th field: direction of the measured traffic; navinject skips
			// the camera on a route going the other way
			fmt.Fprintf(&buf, "%.6f %.6f 5 %d %s %s\n", c.lat, c.lon, c.vmax, id, c.dir)
		} else {
			fmt.Fprintf(&buf, "%.6f %.6f 5 %d %s\n", c.lat, c.lon, c.vmax, id)
		}
	}
	return buf.Bytes()
}

func (a *app) writeOut() {
	a.outDirty = false
	a.feed.idx = nil // the boxes changed
	b := a.buildOut()
	if bytes.Equal(b, a.lastOut) {
		return
	}
	tmp := a.cfg.out + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		a.log.printf("write %s: %v", tmp, err)
		return
	}
	if err := os.Rename(tmp, a.cfg.out); err != nil {
		a.log.printf("rename %s: %v", a.cfg.out, err)
		return
	}
	a.lastOut = b
	a.log.printf("camera list: %d line(s), sha %x", bytes.Count(b, []byte("\n"))-1, sha256.Sum256(b))
}

// ---- log ----------------------------------------------------------------------

type logger struct {
	path string
	f    *os.File
	size int64
}

func newLogger(path string) *logger {
	l := &logger{path: path}
	if path != "" {
		if f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644); err == nil {
			l.f = f
			if st, err := f.Stat(); err == nil {
				l.size = st.Size()
			}
		}
	}
	return l
}

func (l *logger) printf(format string, args ...any) {
	line := time.Now().Format("[15:04:05] ") + fmt.Sprintf(format, args...) + "\n"
	if l.f == nil {
		os.Stderr.WriteString(line)
		return
	}
	if l.size+int64(len(line)) > logMax {
		_ = l.f.Close()
		_ = os.Rename(l.path, l.path+".1")
		f, err := os.OpenFile(l.path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
		if err != nil {
			l.f = nil
			os.Stderr.WriteString(line)
			return
		}
		l.f, l.size = f, 0
	}
	n, _ := l.f.WriteString(line)
	l.size += int64(n)
}
