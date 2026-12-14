package main

// Geometry: request boxes, the route line from navinject, its 8 km chunks and
// the car's progress along it. geoBox, boxAround, quadrants and haversine follow
// michije's Blitzer alerts (MIT, see LICENSE-michije).

import (
	"bufio"
	"fmt"
	"math"
	"os"
	"strings"
)

const (
	earthR          = 6371008.8
	metresPerDegree = earthR * math.Pi / 180
)

type geoBox struct {
	South, West, North, East float64
}

func (b geoBox) valid() bool {
	return validCoordinate(b.South, b.West) && validCoordinate(b.North, b.East) &&
		b.South < b.North && b.West < b.East && b.North-b.South <= 1
}

func (b geoBox) query() string {
	return fmt.Sprintf("%.6f,%.6f,%.6f,%.6f", b.South, b.West, b.North, b.East)
}

// contains reports whether o lies completely inside b.
func (b geoBox) contains(o geoBox) bool {
	return o.South >= b.South && o.North <= b.North && o.West >= b.West && o.East <= b.East
}

func (b geoBox) has(lat, lon float64) bool {
	return lat >= b.South && lat <= b.North && lon >= b.West && lon <= b.East
}

// quadrants splits the box into four tiles that share their inner edges.
func (b geoBox) quadrants() []geoBox {
	midLat, midLon := (b.South+b.North)/2, (b.West+b.East)/2
	return []geoBox{
		{b.South, b.West, midLat, midLon}, {b.South, midLon, midLat, b.East},
		{midLat, b.West, b.North, midLon}, {midLat, midLon, b.North, b.East},
	}
}

func clamp(v, lo, hi float64) float64 { return math.Max(lo, math.Min(hi, v)) }

func lonScale(lat float64) float64 { return math.Max(0.01, math.Cos(lat*math.Pi/180)) }

func boxAround(lat, lon, half float64) geoBox {
	dlat := half / metresPerDegree
	dlon := half / (metresPerDegree * lonScale(lat))
	return geoBox{
		South: clamp(lat-dlat, -90, 90), West: clamp(lon-dlon, -180, 180),
		North: clamp(lat+dlat, -90, 90), East: clamp(lon+dlon, -180, 180),
	}
}

func validCoordinate(lat, lon float64) bool {
	return !math.IsNaN(lat) && !math.IsInf(lat, 0) && !math.IsNaN(lon) && !math.IsInf(lon, 0) &&
		lat >= -90 && lat <= 90 && lon >= -180 && lon <= 180
}

func haversine(lat1, lon1, lat2, lon2 float64) float64 {
	rad := math.Pi / 180
	dlat := (lat2 - lat1) * rad
	dlon := (lon2 - lon1) * rad
	q := math.Sin(dlat/2)*math.Sin(dlat/2) + math.Cos(lat1*rad)*math.Cos(lat2*rad)*math.Sin(dlon/2)*math.Sin(dlon/2)
	if q > 1 {
		q = 1
	}
	return 2 * earthR * math.Atan2(math.Sqrt(q), math.Sqrt(1-q))
}

// ---- route --------------------------------------------------------------------

type point struct{ Lat, Lon float64 }

// route is the main route as navinject last saw it: the shape points of all legs
// in order, and the distance along the route at every point.
type route struct {
	ID  string // navinject's hash of the shape; a new ID is a new route
	Pts []point
	Cum []float64 // metres from the start, per point
}

func (r *route) length() float64 {
	if r == nil || len(r.Cum) == 0 {
		return 0
	}
	return r.Cum[len(r.Cum)-1]
}

// decodePolyline6 decodes one Google-style polyline with precision 1e6 (Valhalla).
func decodePolyline6(s string) []point {
	var pts []point
	lat, lon := 0, 0
	i := 0
	next := func() (int, bool) {
		r, sh := 0, 0
		for {
			if i >= len(s) || sh > 60 {
				return 0, false
			}
			c := int(s[i]) - 63
			i++
			r |= (c & 0x1f) << sh
			sh += 5
			if c < 0x20 {
				break
			}
		}
		if r&1 != 0 {
			return ^(r >> 1), true
		}
		return r >> 1, true
	}
	for i < len(s) {
		dl, ok1 := next()
		dn, ok2 := next()
		if !ok1 || !ok2 {
			break
		}
		lat += dl
		lon += dn
		p := point{float64(lat) / 1e6, float64(lon) / 1e6}
		if validCoordinate(p.Lat, p.Lon) {
			pts = append(pts, p)
		}
	}
	return pts
}

// newRoute builds a route from shape points (consecutive duplicates dropped).
func newRoute(id string, pts []point) *route {
	r := &route{ID: id}
	for _, p := range pts {
		if n := len(r.Pts); n > 0 && r.Pts[n-1] == p {
			continue
		}
		d := 0.0
		if n := len(r.Pts); n > 0 {
			d = r.Cum[n-1] + haversine(r.Pts[n-1].Lat, r.Pts[n-1].Lon, p.Lat, p.Lon)
		}
		r.Pts = append(r.Pts, p)
		r.Cum = append(r.Cum, d)
	}
	return r
}

// readRouteFile reads navinject's route file: a line "# id <hash>" and then one
// polyline6 string per leg. A missing file is no route (nil, nil).
func readRouteFile(path string) (*route, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 8<<20)
	id := ""
	var pts []point
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			if f := strings.Fields(line); len(f) >= 3 && f[1] == "id" {
				id = f[2]
			}
			continue
		}
		pts = append(pts, decodePolyline6(line)...)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(pts) < 2 {
		return nil, fmt.Errorf("route file has %d points", len(pts))
	}
	if id == "" {
		id = fmt.Sprintf("n%d-%.5f-%.5f", len(pts), pts[len(pts)-1].Lat, pts[len(pts)-1].Lon)
	}
	return newRoute(id, pts), nil
}

// chunkBox is the request box of chunk k: the bounding box of the route between
// k*chunkLen and (k+1)*chunkLen, widened by margin metres on every side. ok is
// false past the end of the route.
func (r *route) chunkBox(k int, chunkLen, margin float64) (geoBox, bool) {
	from, to := float64(k)*chunkLen, float64(k+1)*chunkLen
	if r == nil || len(r.Pts) == 0 || from > r.length() {
		return geoBox{}, false
	}
	s, w, n, e := 91.0, 181.0, -91.0, -181.0
	add := func(p point) {
		s, n = math.Min(s, p.Lat), math.Max(n, p.Lat)
		w, e = math.Min(w, p.Lon), math.Max(e, p.Lon)
	}
	for i, p := range r.Pts {
		d := r.Cum[i]
		if d < from {
			// the last point before the chunk starts, so the chunk is closed
			if i+1 < len(r.Pts) && r.Cum[i+1] >= from {
				add(p)
			}
			continue
		}
		if d > to {
			add(p) // the first point after the chunk ends
			break
		}
		add(p)
	}
	if s > n {
		return geoBox{}, false
	}
	mid := (s + n) / 2
	dlat := margin / metresPerDegree
	dlon := margin / (metresPerDegree * lonScale(mid))
	return geoBox{clamp(s-dlat, -90, 90), clamp(w-dlon, -180, 180), clamp(n+dlat, -90, 90), clamp(e+dlon, -180, 180)}, true
}

// progress finds where the car is on the route: the distance along the route of
// the nearest point on the line, and how far the car is from the line. hint is
// the last known segment index; the search looks at a window around it first
// and falls back to the whole route when the car is far from that window.
func (r *route) progress(lat, lon float64, hint int) (along, off float64, seg int) {
	n := len(r.Pts)
	if n < 2 {
		return 0, math.Inf(1), 0
	}
	best, bestAlong, bestSeg := math.Inf(1), 0.0, 0
	search := func(from, to int) {
		if from < 0 {
			from = 0
		}
		if to > n-1 {
			to = n - 1
		}
		k := metresPerDegree * lonScale(lat)
		for i := from; i < to; i++ {
			a, b := r.Pts[i], r.Pts[i+1]
			ax, ay := (a.Lon-lon)*k, (a.Lat-lat)*metresPerDegree
			bx, by := (b.Lon-lon)*k, (b.Lat-lat)*metresPerDegree
			dx, dy := bx-ax, by-ay
			l2 := dx*dx + dy*dy
			t := 0.0
			if l2 > 0 {
				t = clamp(-(ax*dx+ay*dy)/l2, 0, 1)
			}
			px, py := ax+t*dx, ay+t*dy
			if d := math.Hypot(px, py); d < best {
				best, bestSeg = d, i
				bestAlong = r.Cum[i] + t*(r.Cum[i+1]-r.Cum[i])
			}
		}
	}
	search(hint-200, hint+2000)
	if best > 500 {
		search(0, n-1)
	}
	return bestAlong, best, bestSeg
}
