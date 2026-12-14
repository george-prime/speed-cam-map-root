package main

// Fixed store: the stationary cameras (every type but "mobile") are kept
// permanently in a file in $CSDK_STATE (flash), across reboots (decided
// 2026-12-06). They all go into navinject's list, so a route entered right
// after a start, or while parked, already finds the cameras of every road
// fetched before - the route response is the only chance to inject them.
//
// A complete fetch of a box is the truth for that box: a stored camera inside
// it that blitzer.de no longer lists is deleted; new and changed ones are added.
// Mobile cameras never go in here (they expire after mobileFor).
//
// Flash (AGENTS.md rules 2, 3, 5): written only when the bytes changed,
// atomically (tmp + rename), no fsync (it can be fetched again); at most every
// fixedSaveEvery while something changed, at once when a route is completely
// loaded (its stationary cameras must persist), once when the car is put in P
// and once at stop. Bounded to fixedMax cameras, the oldest stored dropped first.

import (
	"crypto/sha256"
	"encoding/json"
	"os"
	"sort"
	"time"
)

const (
	fixedVersion   = 1
	fixedMax       = 20000 // ~Europe's fixed cameras; ~3 MB
	fixedFileMax   = 16 << 20
	fixedSaveEvery = 30 * time.Minute
)

type fixedCam struct {
	M  marker `json:"m"`
	At int64  `json:"at"` // unix seconds when stored (eviction order)
}

type fixedFile struct {
	Version int        `json:"version"`
	Cams    []fixedCam `json:"cams"`
}

type fixedStore struct {
	cams       map[string]*fixedCam
	dirty      bool
	savedAt    time.Time
	sum        [32]byte // of the bytes last read or written
	flush      bool     // save at the next step: the whole route was just loaded
	wasParked  bool
	haveParked bool
}

// fixedMarker is the stored form: the confirmation counter changes all the
// time and would rewrite the file for nothing, so it is not kept.
func fixedMarker(m marker) marker {
	m.Counter = 0
	return m
}

func (a *app) loadFixed() {
	a.fixed.cams = map[string]*fixedCam{}
	a.fixed.savedAt = a.now() // the first write too waits fixedSaveEvery (or P, or stop)
	if a.cfg.fixed == "" {
		return
	}
	st, err := os.Stat(a.cfg.fixed)
	if err != nil || st.Size() > fixedFileMax {
		return
	}
	b, err := os.ReadFile(a.cfg.fixed)
	if err != nil {
		return
	}
	var f fixedFile
	if json.Unmarshal(b, &f) != nil || f.Version != fixedVersion {
		a.log.printf("fixed store: unreadable, ignored")
		return
	}
	for i := range f.Cams {
		c := f.Cams[i]
		if cameraType(c.M) == "mobile" || !validCoordinate(c.M.Lat, c.M.Lon) {
			continue
		}
		a.fixed.cams[camID(c.M)] = &c
	}
	a.fixed.sum = sha256.Sum256(b)
	a.outDirty = true
	a.log.printf("fixed store: %d stationary camera(s)", len(a.fixed.cams))
}

// fixedUpdate merges a fetched box into the store.
func (a *app) fixedUpdate(f *fetched, now time.Time) {
	if a.cfg.fixed == "" {
		return
	}
	seen := map[string]bool{}
	changed := 0
	for _, m := range f.markers {
		if cameraType(m) == "mobile" {
			continue
		}
		id := camID(m)
		seen[id] = true
		fm := fixedMarker(m)
		if c, ok := a.fixed.cams[id]; ok {
			if c.M != fm {
				c.M = fm
				changed++
			}
			continue
		}
		a.fixed.cams[id] = &fixedCam{M: fm, At: now.Unix()}
		changed++
	}
	if f.complete {
		for id, c := range a.fixed.cams {
			if !seen[id] && f.box.has(c.M.Lat, c.M.Lon) {
				delete(a.fixed.cams, id) // gone from blitzer.de
				changed++
			}
		}
	}
	if n := len(a.fixed.cams) - fixedMax; n > 0 {
		ids := make([]string, 0, len(a.fixed.cams))
		for id := range a.fixed.cams {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool {
			x, y := a.fixed.cams[ids[i]], a.fixed.cams[ids[j]]
			return x.At < y.At || (x.At == y.At && ids[i] < ids[j])
		})
		for _, id := range ids[:n] {
			delete(a.fixed.cams, id)
		}
		changed += n
	}
	if changed > 0 {
		a.fixed.dirty, a.outDirty = true, true
	}
}

// saveFixed writes the store when it changed: at most every fixedSaveEvery,
// at once when the whole route was just loaded, the car was just put in P or
// force is set (stop).
func (a *app) saveFixed(now time.Time, force bool) {
	parkedNow := a.fixed.haveParked && a.parked && !a.fixed.wasParked
	a.fixed.wasParked, a.fixed.haveParked = a.parked, true
	if a.cfg.fixed == "" || !a.fixed.dirty {
		return
	}
	if !force && !parkedNow && !a.fixed.flush && now.Sub(a.fixed.savedAt) < fixedSaveEvery {
		return
	}
	a.fixed.flush = false
	a.fixed.dirty, a.fixed.savedAt = false, now
	ids := make([]string, 0, len(a.fixed.cams))
	for id := range a.fixed.cams {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	f := fixedFile{Version: fixedVersion, Cams: make([]fixedCam, 0, len(ids))}
	for _, id := range ids {
		f.Cams = append(f.Cams, *a.fixed.cams[id])
	}
	b, err := json.Marshal(f)
	if err != nil {
		return
	}
	sum := sha256.Sum256(b)
	if sum == a.fixed.sum {
		return // same bytes: no write
	}
	tmp := a.cfg.fixed + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		a.log.printf("fixed store: %v", err)
		return
	}
	if err := os.Rename(tmp, a.cfg.fixed); err != nil {
		a.log.printf("fixed store: %v", err)
		return
	}
	a.fixed.sum = sum
	a.log.printf("fixed store: saved %d stationary camera(s), %d KB", len(ids), len(b)>>10)
}
