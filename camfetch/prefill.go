package main

// Prefill: after the chunks around the car, the rest of the route is fetched
// slowly in the background, one HTTP request per prefillEvery (default 10 s)
// at most, so the camera list grows chunk by chunk and navinject picks up more
// cameras at every route update. It also runs while parked.
//
// A background chunk is resolved incrementally: one request per step, cluster
// quadrants queued and fetched in later steps, never in parallel. The loop is
// never blocked for longer than a single request.

import (
	"context"
	"fmt"
	"time"
)

const prefillReqTimeout = 8 * time.Second

type bgTile struct {
	box   geoBox
	depth int
}

// bgJob is one background chunk in progress.
type bgJob struct {
	route      string
	k          int
	box        geoBox
	tiles      []bgTile // still to fetch; tiles[0] of a fresh job is the chunk box
	primary    bool     // primary request done
	out        []marker
	sub        int
	unresolved int
	started    time.Time
}

// prefill runs at most one background request, never in a step that already
// made a priority round and never sooner than prefillEvery after any request.
func (a *app) prefill(ctx context.Context, now time.Time) {
	if a.cfg.prefillEvery <= 0 || a.rt == nil || a.lastRound.Equal(now) {
		return
	}
	if !a.lastReq.IsZero() && now.Sub(a.lastReq) < a.cfg.prefillEvery {
		return
	}
	cur := int(a.along / a.cfg.chunkLen)
	if !a.havePos {
		cur = 0
	}
	window := a.routeActive() // the priority loop owns cur..cur+ahead
	// drop a job whose chunk the car has reached or the priority loop now owns
	if j := a.bg; j != nil && (j.route != a.rt.ID || j.k < cur || (window && j.k <= cur+a.cfg.ahead)) {
		a.bg = nil
	}
	if a.bg == nil {
		a.bg = a.nextBgJob(cur, window, now)
		if a.bg == nil {
			return
		}
	}
	a.bgStep(ctx, now)
}

// nextBgJob picks the first chunk ahead that still needs a request; chunks
// covered by fresh boxes are marked done on the way without a request.
func (a *app) nextBgJob(cur int, window bool, now time.Time) *bgJob {
	from := cur
	if window {
		from = cur + a.cfg.ahead + 1
	}
	for k := from; ; k++ {
		box, ok := a.rt.chunkBox(k, a.cfg.chunkLen, a.cfg.margin)
		if !ok {
			if !a.prefillDone {
				a.prefillDone = true
				a.fixed.flush = true // the stationary cameras of the whole route go to flash now (decided 2026-12-06)
				a.log.printf("prefill: whole route loaded")
			}
			return nil
		}
		if a.done[k] || now.Before(a.retryAt[k]) {
			continue
		}
		if a.covered(k, now, coverFor) {
			a.done[k], a.chunkAt[k], a.cacheDirty = true, now, true
			continue
		}
		a.prefillDone = false
		return &bgJob{route: a.rt.ID, k: k, box: box, tiles: []bgTile{{box, 0}}, started: now}
	}
}

func (a *app) bgStep(ctx context.Context, now time.Time) {
	j := a.bg
	if len(j.tiles) == 0 {
		a.bgFinish(now)
		return
	}
	t := j.tiles[0]
	j.tiles = j.tiles[1:]
	a.lastReq = now
	rctx, cancel := context.WithTimeout(ctx, prefillReqTimeout)
	list, truncated, err := a.client.fetchBox(rctx, a.cfg.endpoint, t.box)
	cancel()
	what := fmt.Sprintf("prefill chunk %d", j.k)
	if !j.primary {
		j.primary = true
		if err != nil {
			a.bg = nil
			a.chunkFailed(j.k, now, what, err)
			return
		}
	} else {
		j.sub++
		if err != nil {
			j.unresolved++
		}
	}
	if err == nil {
		j.out = singles(j.out, list)
		switch {
		case truncated:
			j.unresolved++
		case !hasCluster(list):
		case t.depth >= maxClusterDepth || j.sub+len(j.tiles)+4 > maxSubRequests:
			j.unresolved++
		default:
			for _, q := range t.box.quadrants() {
				j.tiles = append(j.tiles, bgTile{q, t.depth + 1})
			}
		}
	}
	if len(j.tiles) == 0 {
		a.bgFinish(now)
	}
}

func (a *app) bgFinish(now time.Time) {
	j := a.bg
	a.bg = nil
	markers, capped := dedupe(j.out)
	if capped {
		j.unresolved++
	}
	f := &fetched{box: j.box, at: now, markers: markers, complete: j.unresolved == 0,
		what: fmt.Sprintf("prefill chunk %d", j.k), route: j.route, chunk: j.k}
	a.boxes = append(a.boxes, f)
	a.prune(now)
	a.outDirty = true
	a.done[j.k], a.chunkAt[j.k], a.cacheDirty = true, now, true
	note := ""
	if j.unresolved > 0 {
		note = fmt.Sprintf(", %d tile(s) unresolved", j.unresolved)
	}
	a.log.printf("prefill chunk %d (%.0f-%.0f km): %d camera(s), %d request(s) over %s%s", j.k,
		float64(j.k)*a.cfg.chunkLen/1000, float64(j.k+1)*a.cfg.chunkLen/1000,
		len(markers), 1+j.sub, now.Sub(j.started).Round(time.Second), note)
}

// chunkFailed counts a failed primary request of chunk k and schedules a retry
// with backoff, or gives the chunk up after maxChunkFails.
func (a *app) chunkFailed(k int, now time.Time, what string, err error) {
	if err != nil {
		a.log.printf("%s: fetch failed: %v", what, err)
	}
	a.fails[k]++
	if a.fails[k] >= maxChunkFails {
		a.done[k] = true
		a.log.printf("chunk %d: giving up after %d failures", k, a.fails[k])
	} else {
		a.retryAt[k] = now.Add(time.Duration(30<<a.fails[k]) * time.Second / 2)
	}
}
