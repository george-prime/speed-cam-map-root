package main

// Cache: the fetched boxes and the chunk state of the current route are kept
// in a file on tmpfs ($CSDK_RUN), so a camfetch restart (package update,
// service restart, crash) does not fetch the whole route again. It survives
// everything except a reboot and never touches flash. Written atomically, at
// most every cacheEvery while something changed, and once at stop.

import (
	"encoding/json"
	"os"
	"time"
)

const (
	cacheVersion = 1
	cacheEvery   = 10 * time.Second
	cacheMax     = 8 << 20 // a cache file larger than this is ignored
)

type cacheBox struct {
	Box      geoBox    `json:"box"`
	At       time.Time `json:"at"`
	Markers  []marker  `json:"markers"`
	Complete bool      `json:"complete"`
	What     string    `json:"what"`
	Route    string    `json:"route,omitempty"`
	Chunk    int       `json:"chunk"`
}

type cacheFile struct {
	Version int               `json:"version"`
	Saved   time.Time         `json:"saved"`
	Boxes   []cacheBox        `json:"boxes"`
	Route   string            `json:"route,omitempty"` // route whose chunk state follows
	Done    map[int]bool      `json:"done,omitempty"`
	ChunkAt map[int]time.Time `json:"chunk_at,omitempty"`
}

// loadCache restores boxes and remembers the chunk state for checkRoute.
func (a *app) loadCache() {
	if a.cfg.cache == "" {
		return
	}
	st, err := os.Stat(a.cfg.cache)
	if err != nil || st.Size() > cacheMax {
		return
	}
	b, err := os.ReadFile(a.cfg.cache)
	if err != nil {
		return
	}
	var c cacheFile
	if json.Unmarshal(b, &c) != nil || c.Version != cacheVersion {
		a.log.printf("cache: unreadable, ignored")
		return
	}
	now := a.now()
	n := 0
	for _, x := range c.Boxes {
		// route chunk boxes stay while that route is current; others age out
		if !x.Box.valid() || (x.Route == "" && now.Sub(x.At) >= keepFor) {
			continue
		}
		a.boxes = append(a.boxes, &fetched{box: x.Box, at: x.At, markers: x.Markers, complete: x.Complete,
			what: x.What, route: x.Route, chunk: x.Chunk})
		n += len(x.Markers)
	}
	a.expireMobile(now) // expired mobile cameras never come back from the cache
	a.cacheRoute, a.cacheDone, a.cacheAt = c.Route, c.Done, c.ChunkAt
	a.outDirty = true
	a.log.printf("cache: %d box(es), %d camera(s), saved %s ago", len(a.boxes), n, now.Sub(c.Saved).Round(time.Second))
}

// restoreRoute applies the cached chunk state when the cached route is the current one.
func (a *app) restoreRoute() {
	if a.rt == nil || a.cacheRoute == "" || a.rt.ID != a.cacheRoute {
		return
	}
	for k, v := range a.cacheDone {
		if v {
			a.done[k] = true
		}
	}
	for k, t := range a.cacheAt {
		a.chunkAt[k] = t
	}
	a.log.printf("cache: route %s, %d chunk(s) already loaded", a.rt.ID, len(a.cacheDone))
	a.cacheRoute, a.cacheDone, a.cacheAt = "", nil, nil // once
}

func (a *app) maybeSaveCache(now time.Time, force bool) {
	if a.cfg.cache == "" || !a.cacheDirty {
		return
	}
	if !force && now.Sub(a.cacheSaved) < cacheEvery {
		return
	}
	a.cacheDirty, a.cacheSaved = false, now
	c := cacheFile{Version: cacheVersion, Saved: now}
	for _, f := range a.boxes {
		c.Boxes = append(c.Boxes, cacheBox{f.box, f.at, f.markers, f.complete, f.what, f.route, f.chunk})
	}
	if a.rt != nil {
		c.Route, c.Done, c.ChunkAt = a.rt.ID, a.done, a.chunkAt
	}
	b, err := json.Marshal(c)
	if err != nil {
		return
	}
	tmp := a.cfg.cache + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		a.log.printf("cache: %v", err)
		return
	}
	if err := os.Rename(tmp, a.cfg.cache); err != nil {
		a.log.printf("cache: %v", err)
	}
}
