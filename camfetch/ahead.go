package main

// ahead.json: a machine-readable "cameras ahead" feed for other CoilShift
// packages, in the format of the Blitzer alerts app (dev.michije.blitzer-alerts
// 0.2.12, schema 1; see docs/blitzer-ahead-feed-request.md), so a reader such as
// FSD Speed Control can take either file.
//
// The difference: only cameras that are ON THE ACTIVE ROUTE are listed. The list
// comes from navinject (-O routecams.txt): exactly the cameras it injected into
// the main route, after its snap (120 m) and direction checks. Each is placed on
// the route; the car's progress along the route gives along_route_m, and only
// cameras ahead of the car (up to feedRangeM along the route, the nearest
// feedMaxCams) are listed. A camera drops into `passed` when the car went past it.
//
// File: $CSDK_RUN/ahead.json, mode 0644, atomic (tmp + rename), at most 16 KiB,
// tmpfs. While driving it is rewritten when its content changes (other than
// updated_ms / data_age_s) and at least every feedRefresh; parked or without a
// position it is written once with active=false. Removed when camfetch stops.

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	feedSchema     = 1
	feedRangeM     = 2000.0 // along the route ahead of the car
	feedMaxCams    = 5
	feedMaxPassed  = 32
	feedPassedFor  = 60 * time.Second
	feedRefresh    = 5 * time.Second
	feedMaxBytes   = 16 << 10
	feedOnRouteM   = 100.0 // the car counts as on the route this close to the line
	feedCamOnLineM = 30.0  // a listed camera's foot point must lie this close to the current route
	feedPosStale   = 30 * time.Second
	feedNearEvery  = time.Second // position / feed period while a route camera is within feedRangeM
	passNearM      = 150.0       // a camera that vanishes from the list this close ahead counts as passed
	courseWindowM  = 30.0        // course = route bearing over ±this around the car
)

type aheadFeed struct {
	Schema    int            `json:"schema"`
	UpdatedMS int64          `json:"updated_ms"`
	Active    bool           `json:"active"`
	Reason    string         `json:"reason"`
	Source    string         `json:"source"`
	DataAgeS  *int           `json:"data_age_s"`
	Complete  bool           `json:"complete"`
	Position  *aheadPosition `json:"position"`
	Cameras   []aheadCamera  `json:"cameras"`
	InSection *aheadSection  `json:"in_section"`
	Passed    []aheadPassed  `json:"passed"`
}

type aheadPosition struct {
	Lat         float64 `json:"lat"`
	Lon         float64 `json:"lon"`
	SpeedKMH    float64 `json:"speed_kmh"`
	CourseDeg   float64 `json:"course_deg"`
	CourseValid bool    `json:"course_valid"`
}

type aheadCamera struct {
	ID           string        `json:"id"`
	Type         string        `json:"type"`
	TypeRaw      string        `json:"type_raw"`
	Lat          float64       `json:"lat"`
	Lon          float64       `json:"lon"`
	DistanceM    int           `json:"distance_m"`
	AlongRouteM  *int          `json:"along_route_m"`
	BearingDeg   float64       `json:"bearing_deg"`
	Ahead        bool          `json:"ahead"`
	VmaxKMH      int           `json:"vmax_kmh"`
	DirectionDeg *float64      `json:"direction_deg"`
	ReportedAt   string        `json:"reported_at"`
	Counter      int           `json:"counter"`
	Section      *aheadSection `json:"section"`
}

type aheadSection struct {
	ID           string  `json:"id"`
	LimitKMH     int     `json:"limit_kmh"`
	EndLat       float64 `json:"end_lat"`
	EndLon       float64 `json:"end_lon"`
	EndDistanceM int     `json:"end_distance_m"`
}

type aheadPassed struct {
	ID       string `json:"id"`
	PassedMS int64  `json:"passed_ms"`
}

// routeCam is one line of navinject's routecams file, placed on the current route.
type routeCam struct {
	lat, lon     float64 // foot point on the route
	typ, limit   int
	id           string
	along, off   float64 // on a.rt; off = distance of the foot point from that route
	placedOnRtID string
}

// feedState is camfetch's side of the feed.
type feedState struct {
	sig      fileSig
	cams     []routeCam
	lastKey  []byte
	at       time.Time
	failed   bool
	logged   string
	near     bool               // a route camera is within feedRangeM ahead: read the position every second
	prev     map[string]float64 // last distance ahead per camera id
	passed   []aheadPassed
	idx      map[string]*marker // camID -> marker, rebuilt after the boxes changed
	speedKMH float64
	spdLat   float64
	spdLon   float64
	spdAt    time.Time
}

// readRouteCams re-reads navinject's file when it changed (stat signature).
func (a *app) readRouteCams() {
	if a.cfg.routeCams == "" {
		return
	}
	s := statSig(a.cfg.routeCams)
	if s == a.feed.sig {
		return
	}
	a.feed.sig = s
	a.feed.cams = a.feed.cams[:0]
	b, err := os.ReadFile(a.cfg.routeCams)
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 5 || strings.HasPrefix(f[0], "#") {
			continue
		}
		lat, e1 := strconv.ParseFloat(f[0], 64)
		lon, e2 := strconv.ParseFloat(f[1], 64)
		typ, e3 := strconv.Atoi(f[2])
		lim, e4 := strconv.Atoi(f[3])
		if e1 != nil || e2 != nil || e3 != nil || e4 != nil || !validCoordinate(lat, lon) {
			continue
		}
		a.feed.cams = append(a.feed.cams, routeCam{lat: lat, lon: lon, typ: typ, limit: lim, id: f[4]})
	}
}

// placeRouteCams puts each camera on the current route (once per route / list).
func (a *app) placeRouteCams() {
	if a.rt == nil {
		return
	}
	for i := range a.feed.cams {
		c := &a.feed.cams[i]
		if c.placedOnRtID == a.rt.ID {
			continue
		}
		c.along, c.off, _ = a.rt.progress(c.lat, c.lon, 0)
		c.placedOnRtID = a.rt.ID
	}
}

// setPos records a new position fix and derives the speed from the last one.
func (a *app) setPos(lat, lon float64, now time.Time) {
	f := &a.feed
	if !f.spdAt.IsZero() {
		if dt := now.Sub(f.spdAt).Seconds(); dt > 0.5 && dt <= 30 {
			f.speedKMH = haversine(f.spdLat, f.spdLon, lat, lon) / dt * 3.6
		} else if dt > 30 {
			f.speedKMH = 0
		}
	}
	f.spdLat, f.spdLon, f.spdAt = lat, lon, now
	a.lat, a.lon, a.havePos, a.posAt = lat, lon, true, now
}

func (a *app) markerByID(id string) *marker {
	if a.feed.idx == nil {
		a.feed.idx = map[string]*marker{}
		for _, c := range a.fixed.cams {
			a.feed.idx[camID(c.M)] = &c.M
		}
		for _, f := range a.boxes {
			for i := range f.markers {
				a.feed.idx[camID(f.markers[i])] = &f.markers[i]
			}
		}
	}
	return a.feed.idx[id]
}

// buildFeed makes the snapshot for now. It also keeps the passed list and the
// near flag up to date.
func (a *app) buildFeed(now time.Time) aheadFeed {
	feed := a.buildFeedCams(now)
	if feed.Active {
		feed.Passed = a.passedSince(now)
	}
	return feed
}

func (a *app) buildFeedCams(now time.Time) aheadFeed {
	f := &a.feed
	feed := aheadFeed{Schema: feedSchema, UpdatedMS: now.UnixMilli(), Source: "blitzer.de",
		Cameras: []aheadCamera{}, Passed: []aheadPassed{}}
	f.near = false
	switch {
	case a.parked:
		feed.Reason = "parked"
		return feed
	case !a.havePos || now.Sub(a.posAt) > feedPosStale:
		feed.Reason = "no_position"
		return feed
	}
	feed.Active = true
	pos := &aheadPosition{Lat: round6(a.lat), Lon: round6(a.lon), SpeedKMH: math.Round(f.speedKMH*10) / 10}
	feed.Position = pos
	if a.rt == nil {
		feed.Reason = "no_route"
		return feed
	}
	if a.off > feedOnRouteM {
		feed.Reason = "off_route"
		return feed
	}
	pos.CourseDeg = roundDeg1(a.rt.bearingAt(a.along, courseWindowM))
	pos.CourseValid = true

	// data: the chunks from the car to feedRangeM ahead
	feed.Complete = true
	var oldest time.Time
	for k := int(a.along / a.cfg.chunkLen); float64(k)*a.cfg.chunkLen < a.along+feedRangeM && float64(k)*a.cfg.chunkLen < a.rt.length(); k++ {
		if !a.done[k] {
			feed.Complete = false
			continue
		}
		if t := a.chunkAt[k]; !t.IsZero() && (oldest.IsZero() || t.Before(oldest)) {
			oldest = t
		}
	}
	if !oldest.IsZero() {
		age := int(now.Sub(oldest).Seconds())
		feed.DataAgeS = &age
	}
	if !feed.Complete {
		feed.Reason = "loading"
	}

	a.placeRouteCams()
	if f.prev == nil {
		f.prev = map[string]float64{}
	}
	seen := map[string]bool{}
	type cand struct {
		d float64
		c *routeCam
	}
	var cands []cand
	for i := range a.feed.cams {
		c := &a.feed.cams[i]
		if c.off > feedCamOnLineM {
			continue // from another route response; navinject rewrites the list at the next one
		}
		d := c.along - a.along
		prev, had := f.prev[c.id]
		if d <= 0 {
			if had && prev > 0 {
				a.markPassed(c.id, now)
			}
			delete(f.prev, c.id)
			continue
		}
		seen[c.id] = true
		f.prev[c.id] = d
		if d <= feedRangeM {
			cands = append(cands, cand{d, c})
		}
	}
	for id, d := range f.prev {
		if !seen[id] {
			if d < passNearM {
				a.markPassed(id, now) // the new route starts behind it
			}
			delete(f.prev, id)
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].d != cands[j].d {
			return cands[i].d < cands[j].d
		}
		return cands[i].c.id < cands[j].c.id
	})
	if len(cands) > feedMaxCams {
		cands = cands[:feedMaxCams]
	}
	f.near = len(cands) > 0
	for _, cd := range cands {
		c := cd.c
		along := int(math.Round(cd.d))
		cam := aheadCamera{ID: c.id, Type: "unknown", TypeRaw: strconv.Itoa(c.typ), Lat: round6(c.lat), Lon: round6(c.lon),
			AlongRouteM: &along, Ahead: true, VmaxKMH: c.limit}
		if c.typ == 5 {
			cam.Type = "fixed" // navinject's object type for a manual camera
		}
		if m := a.markerByID(c.id); m != nil {
			cam.Type, cam.TypeRaw = cameraType(*m), string(m.Type)
			cam.Lat, cam.Lon = round6(m.Lat), round6(m.Lon)
			cam.Counter = m.Counter
			cam.ReportedAt = formatReportedAt(m.CreatedAt)
			if m.Vmax > 0 {
				cam.VmaxKMH = m.Vmax
			}
		}
		cam.DistanceM = int(math.Round(haversine(a.lat, a.lon, cam.Lat, cam.Lon)))
		cam.BearingDeg = roundDeg1(bearing(point{a.lat, a.lon}, point{cam.Lat, cam.Lon}))
		feed.Cameras = append(feed.Cameras, cam)
	}
	return feed
}

func (a *app) markPassed(id string, now time.Time) {
	a.feed.passed = append(a.feed.passed, aheadPassed{ID: id, PassedMS: now.UnixMilli()})
}

func (a *app) passedSince(now time.Time) []aheadPassed {
	keep := a.feed.passed[:0]
	for _, p := range a.feed.passed {
		if now.Sub(time.UnixMilli(p.PassedMS)) <= feedPassedFor {
			keep = append(keep, p)
		}
	}
	if len(keep) > feedMaxPassed {
		keep = keep[len(keep)-feedMaxPassed:]
	}
	a.feed.passed = keep
	out := make([]aheadPassed, len(keep))
	copy(out, keep)
	return out
}

// publishFeed writes the feed when its content changed, or every feedRefresh while active.
func (a *app) publishFeed(now time.Time) {
	if a.cfg.feed == "" && a.srv == nil {
		return
	}
	a.readRouteCams()
	feed := a.buildFeed(now)
	k := feed
	k.UpdatedMS, k.DataAgeS = 0, nil
	key, err := json.Marshal(k)
	if err != nil {
		return
	}
	f := &a.feed
	if bytes.Equal(key, f.lastKey) && !f.failed && (!feed.Active || now.Sub(f.at) < feedRefresh) {
		return
	}
	b, err := json.Marshal(feed)
	if err != nil || len(b)+1 > feedMaxBytes {
		f.failed = true
		return
	}
	if a.srv != nil {
		a.srv.set(b) // served over HTTP (serve.go)
		f.lastKey, f.at, f.failed = key, now, false
	}
	if a.cfg.feed == "" {
		a.logFeedState(feed)
		return
	}
	tmp := a.cfg.feed + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		a.log.printf("feed: %v", err)
		f.failed = true
		return
	}
	if err := os.Rename(tmp, a.cfg.feed); err != nil {
		a.log.printf("feed: %v", err)
		f.failed = true
		return
	}
	a.logFeedState(feed)
	f.lastKey, f.at, f.failed = key, now, false
}

// logFeedState: state changes only, not every write.
func (a *app) logFeedState(feed aheadFeed) {
	if st := strconv.FormatBool(feed.Active) + " " + feed.Reason; st != a.feed.logged {
		a.feed.logged = st
		a.log.printf("feed: active=%s", st)
	}
}

// bearingAt: the route's direction at along, over ±win metres.
func (r *route) bearingAt(along, win float64) float64 {
	return bearing(r.pointAt(along-win), r.pointAt(along+win))
}

// pointAt: the point at a distance along the route (clamped to its ends).
func (r *route) pointAt(d float64) point {
	n := len(r.Pts)
	if n == 0 {
		return point{}
	}
	if d <= 0 || n == 1 {
		return r.Pts[0]
	}
	if d >= r.Cum[n-1] {
		return r.Pts[n-1]
	}
	i := sort.SearchFloat64s(r.Cum, d) // first Cum >= d, i >= 1
	a, b := r.Pts[i-1], r.Pts[i]
	l := r.Cum[i] - r.Cum[i-1]
	t := 0.0
	if l > 0 {
		t = (d - r.Cum[i-1]) / l
	}
	return point{a.Lat + t*(b.Lat-a.Lat), a.Lon + t*(b.Lon-a.Lon)}
}

func round6(v float64) float64 {
	r := math.Round(v*1e6) / 1e6
	if r == 0 {
		return 0
	}
	return r
}

func roundDeg1(deg float64) float64 {
	n := math.Mod(deg, 360)
	if n < 0 {
		n += 360
	}
	r := math.Round(n*10) / 10
	if r >= 360 {
		return 0
	}
	return r
}

// cameraType maps the blitzer.de type code to the schema v1 category (the same
// mapping as the Blitzer alerts app, MIT, see LICENSE-michije).
func cameraType(m marker) string {
	switch string(m.Type) {
	case "0", "1", "7", "ts":
		return "mobile"
	case "2", "11", "106", "111":
		return "red_light"
	case "110":
		return "red_light_speed"
	case "12", "112":
		return "section"
	case "101", "102", "103", "104", "105", "107", "108", "109", "113", "114", "115", "117":
		return "fixed"
	default:
		return "unknown"
	}
}

// formatReportedAt: blitzer.de's create_date (Europe/Berlin local time) as UTC RFC 3339.
func formatReportedAt(created string) string {
	raw := strings.TrimSpace(created)
	if raw == "" || raw == "0000-00-00 00:00:00" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return berlinToUTC(t).Format(time.RFC3339)
		}
	}
	return ""
}

// berlinToUTC: a naive Europe/Berlin time to UTC by the EU DST rule (the car may
// have no tzdata).
func berlinToUTC(local time.Time) time.Time {
	y := local.Year()
	lastSun := func(m time.Month) int { return 31 - int(time.Date(y, m, 31, 0, 0, 0, 0, time.UTC).Weekday()) }
	start := time.Date(y, time.March, lastSun(time.March), 2, 0, 0, 0, time.UTC)
	end := time.Date(y, time.October, lastSun(time.October), 3, 0, 0, 0, time.UTC)
	if !local.Before(start) && local.Before(end) {
		return local.Add(-2 * time.Hour)
	}
	return local.Add(-time.Hour)
}
