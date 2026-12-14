package main

// Direction: blitzer.de has no direction field, but many comments name the
// direction of travel the camera measures: "Rtg. Luzern", "in FR Zürich",
// "aus FR Zürich", "stadteinwärts", "Rtg. Südwest", "beidseitig". travelDir
// turns such a comment into "toward place", "away from place" or a compass
// bearing, or nothing when it measures both directions or the comment names
// nothing we can place. navinject checks per route whether the route runs
// toward or away from that place at the camera and leaves out only cameras
// that clearly measure the other direction.
//
// Places are looked up in a small built-in list of towns, then in the centre
// of the cameras fetched for that town. Anything else stays -1 (kept).

import (
	"fmt"
	"math"
	"regexp"
	"strings"
)

var gazetteer = map[string]point{
	// Switzerland
	"zürich": {47.3769, 8.5417}, "luzern": {47.0502, 8.3093}, "basel": {47.5596, 7.5886},
	"bern": {46.9480, 7.4474}, "genf": {46.2044, 6.1432}, "lausanne": {46.5197, 6.6323},
	"winterthur": {47.4988, 8.7237}, "st. gallen": {47.4245, 9.3767}, "lugano": {46.0037, 8.9511},
	"biel": {47.1368, 7.2468}, "thun": {46.7580, 7.6280}, "zug": {47.1662, 8.5155},
	"chur": {46.8508, 9.5320}, "schaffhausen": {47.6973, 8.6349}, "fribourg": {46.8065, 7.1620},
	"aarau": {47.3925, 8.0444}, "olten": {47.3499, 7.9077}, "baden": {47.4724, 8.3064},
	"solothurn": {47.2088, 7.5323}, "cham": {47.1821, 8.4636}, "baar": {47.1963, 8.5295},
	"rotkreuz": {47.1416, 8.4313}, "ebikon": {47.0797, 8.3407}, "kriens": {47.0353, 8.2775},
	"horw": {47.0168, 8.3108}, "stans": {46.9580, 8.3659}, "altdorf": {46.8805, 8.6440},
	"schwyz": {47.0207, 8.6530}, "sursee": {47.1713, 8.1110}, "wil": {47.4615, 9.0455},
	"rapperswil": {47.2266, 8.8184}, "bellinzona": {46.1946, 9.0175}, "chiasso": {45.8323, 9.0300},
	"kilchberg": {47.3243, 8.5468}, "thalwil": {47.2953, 8.5644}, "dietikon": {47.4017, 8.4001},
	"dübendorf": {47.3972, 8.6185}, "uster": {47.3471, 8.7209}, "kloten": {47.4515, 8.5849},
	"wädenswil": {47.2303, 8.6716}, "buchrain": {47.0960, 8.3470}, "airolo": {46.5285, 8.6107},
	// Germany, Austria, Italy
	"münchen": {48.1351, 11.5820}, "stuttgart": {48.7758, 9.1829}, "frankfurt": {50.1109, 8.6821},
	"berlin": {52.5200, 13.4050}, "hamburg": {53.5511, 9.9937}, "köln": {50.9375, 6.9603},
	"freiburg": {47.9990, 7.8421}, "karlsruhe": {49.0069, 8.4037}, "konstanz": {47.6779, 9.1732},
	"lindau": {47.5460, 9.6829}, "ulm": {48.4011, 9.9876}, "wien": {48.2082, 16.3738},
	"innsbruck": {47.2692, 11.4041}, "salzburg": {47.8095, 13.0550}, "bregenz": {47.5031, 9.7471},
	"feldkirch": {47.2370, 9.5980}, "graz": {47.0707, 15.4395}, "linz": {48.3069, 14.2858},
	"mailand": {45.4642, 9.1900}, "como": {45.8081, 9.0852},
}

var placeAlias = map[string]string{
	"zurich": "zürich", "zuerich": "zürich", "lucerne": "luzern", "lucerna": "luzern",
	"basle": "basel", "berne": "bern", "geneva": "genf", "genève": "genf", "geneve": "genf",
	"st.gallen": "st. gallen", "sankt gallen": "st. gallen", "munich": "münchen", "muenchen": "münchen",
	"vienna": "wien", "milano": "mailand", "milan": "mailand", "cologne": "köln",
	"biel/bienne": "biel", "freiburg im breisgau": "freiburg",
}

var compass = map[string]float64{
	"nord": 0, "norden": 0, "nordost": 45, "nordosten": 45, "ost": 90, "osten": 90,
	"südost": 135, "südosten": 135, "süd": 180, "süden": 180, "südwest": 225, "südwesten": 225,
	"west": 270, "westen": 270, "nordwest": 315, "nordwesten": 315,
}

var (
	reBoth = regexp.MustCompile(`(?i)beidseitig|beide richtungen|beiden richtungen|beide fahrtrichtungen|beidseits`)
	reFrom = regexp.MustCompile(`(?i)\baus\s+(?:der\s+)?(?:fr\.?|rtg\.?|richtung|fahrtrichtung)\s+([^,;()/]+)`)
	reTo   = regexp.MustCompile(`(?i)(?:^|[\s,(])(?:fr\.?|rtg\.?|richtung|fahrtrichtung)\s+([^,;()/]+)`)
	reIn   = regexp.MustCompile(`(?i)stadteinwärts|ortseinwärts`)
	reOut  = regexp.MustCompile(`(?i)stadtauswärts|ortsauswärts`)
)

const (
	minPlaceDist = 1000.0 // a named place closer than this says little about the direction
	minCityDist  = 300.0  // stadteinwärts/-auswärts: camera at least this far from the centre
)

// placeIndex resolves place names: the built-in list first, then the centre
// of the fetched cameras whose address names that town.
type placeIndex struct {
	centre map[string]point
}

func normPlace(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimRight(s, ".:")
	if a, ok := placeAlias[s]; ok {
		return a
	}
	return s
}

func newPlaceIndex(boxes []*fetched) *placeIndex {
	type acc struct {
		lat, lon float64
		n        int
	}
	sum := map[string]*acc{}
	for _, f := range boxes {
		for _, m := range f.markers {
			c := normPlace(m.Address.City)
			if c == "" {
				continue
			}
			a := sum[c]
			if a == nil {
				a = &acc{}
				sum[c] = a
			}
			a.lat += m.Lat
			a.lon += m.Lon
			a.n++
		}
	}
	p := &placeIndex{centre: map[string]point{}}
	for c, a := range sum {
		if a.n >= 2 {
			p.centre[c] = point{a.lat / float64(a.n), a.lon / float64(a.n)}
		}
	}
	return p
}

func (p *placeIndex) lookup(name string) (point, bool) {
	n := normPlace(name)
	if q, ok := gazetteer[n]; ok {
		return q, true
	}
	if p != nil {
		if q, ok := p.centre[n]; ok {
			return q, true
		}
	}
	return point{}, false
}

// resolve tries the phrase after "Rtg." as a whole, then its first two words,
// then its first word ("Zürich, Laser" -> "Zürich"; "Basel Nord" -> "Basel").
func (p *placeIndex) resolve(phrase string) (pt point, deg float64, isCompass, ok bool) {
	words := strings.Fields(phrase)
	for n := len(words); n >= 1; n-- {
		if n > 3 {
			continue
		}
		cand := strings.Join(words[:n], " ")
		if d, ok := compass[normPlace(cand)]; ok {
			return point{}, d, true, true
		}
		if q, ok := p.lookup(cand); ok {
			return q, 0, false, true
		}
	}
	return point{}, 0, false, false
}

func bearing(from, to point) float64 {
	rad := math.Pi / 180
	y := math.Sin((to.Lon-from.Lon)*rad) * math.Cos(to.Lat*rad)
	x := math.Cos(from.Lat*rad)*math.Sin(to.Lat*rad) - math.Sin(from.Lat*rad)*math.Cos(to.Lat*rad)*math.Cos((to.Lon-from.Lon)*rad)
	return math.Mod(math.Atan2(y, x)/rad+360, 360)
}

// dirSpec is what a comment says about the measured traffic: driving toward
// a place, away from a place, or along a compass bearing.
type dirSpec struct {
	kind byte // 0 none (both or unknown), 't' toward pt, 'f' from pt, 'c' compass deg
	pt   point
	deg  int
}

// token is the 6th field of the camera list ("" = none): "to:lat,lon",
// "from:lat,lon" or "dir:deg". navinject decides per route whether the route
// runs with or against it.
func (d dirSpec) token() string {
	switch d.kind {
	case 't':
		return fmt.Sprintf("to:%.4f,%.4f", d.pt.Lat, d.pt.Lon)
	case 'f':
		return fmt.Sprintf("from:%.4f,%.4f", d.pt.Lat, d.pt.Lon)
	case 'c':
		return fmt.Sprintf("dir:%d", d.deg)
	}
	return ""
}

// travelDir reads the direction of the measured traffic from the comment.
func travelDir(m marker, places *placeIndex) dirSpec {
	desc := m.Info.Desc
	if desc == "" || reBoth.MatchString(desc) {
		return dirSpec{}
	}
	cam := point{m.Lat, m.Lon}
	placeSpec := func(kind byte, q point) dirSpec {
		if haversine(q.Lat, q.Lon, cam.Lat, cam.Lon) < minPlaceDist {
			return dirSpec{}
		}
		return dirSpec{kind: kind, pt: q}
	}
	if g := reFrom.FindStringSubmatch(desc); g != nil {
		q, d, isC, ok := places.resolve(g[1])
		switch {
		case !ok:
			return dirSpec{}
		case isC:
			return dirSpec{kind: 'c', deg: int(math.Round(d+180)) % 360} // "aus Rtg. Süd": driving north
		default:
			return placeSpec('f', q)
		}
	}
	if g := reTo.FindStringSubmatch(desc); g != nil {
		q, d, isC, ok := places.resolve(g[1])
		switch {
		case !ok:
			return dirSpec{}
		case isC:
			return dirSpec{kind: 'c', deg: int(math.Round(d)) % 360}
		default:
			return placeSpec('t', q)
		}
	}
	in, out := reIn.MatchString(desc), reOut.MatchString(desc)
	if in != out {
		c, ok := places.lookup(m.Address.City)
		if !ok || haversine(c.Lat, c.Lon, cam.Lat, cam.Lon) < minCityDist {
			return dirSpec{}
		}
		if in {
			return dirSpec{kind: 't', pt: c}
		}
		return dirSpec{kind: 'f', pt: c}
	}
	return dirSpec{}
}
