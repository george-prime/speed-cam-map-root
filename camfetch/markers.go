package main

// Marker fetch from the public blitzer.de map API, with cluster resolution.
// Ported from michije's Blitzer alerts (dev.michije.blitzer-alerts 0.2.12,
// markers.go, MIT, see LICENSE-michije); alert/UI code dropped.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	markerHost    = "www.blitzer.de"
	markerBase    = "https://www.blitzer.de/karte/api/markers"
	markerTypes   = "0,1,2,3,4,5,6,ts,101,102,103,104,105,106,107,108,109,110,111,112,113,114,115,117"
	maxMarkers    = 1000
	maxMarkerBody = 2 << 20
	userAgent     = "CS-FSDSpeedCam/0.3"
)

type flexType string

func (f *flexType) UnmarshalJSON(b []byte) error {
	text := strings.TrimSpace(string(b))
	if text == "null" {
		*f = ""
		return nil
	}
	if strings.HasPrefix(text, `"`) {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*f = flexType(s)
		return nil
	}
	n, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return errors.New("invalid marker type")
	}
	*f = flexType(strconv.FormatFloat(n, 'f', -1, 64))
	return nil
}

func (f flexType) numeric() (float64, bool) {
	n, err := strconv.ParseFloat(string(f), 64)
	return n, err == nil && !math.IsNaN(n) && !math.IsInf(n, 0)
}

type marker struct {
	Key       string   `json:"key,omitempty"`
	Backend   string   `json:"backend,omitempty"`
	Lat       float64  `json:"lat"`
	Lon       float64  `json:"lng"`
	Type      flexType `json:"type"`
	Vmax      int      `json:"vmax,omitempty"`
	Counter   int      `json:"counter,omitempty"`
	CreatedAt string   `json:"create_date,omitempty"`
	Info      struct {
		Desc string `json:"desc"`
	} `json:"info"`
	Address struct {
		Street string `json:"street"`
		City   string `json:"city"`
	} `json:"address"`
}

// Numeric metadata is inconsistently encoded by the public API: notably
// clusters have vmax:"0", while single markers use numbers or strings.
func (m *marker) UnmarshalJSON(b []byte) error {
	type plain marker
	var value marker
	raw := struct {
		*plain
		Lat     *float64        `json:"lat"`
		Lon     *float64        `json:"lng"`
		Vmax    json.RawMessage `json:"vmax"`
		Counter json.RawMessage `json:"counter"`
	}{plain: (*plain)(&value)}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	if raw.Lat == nil || raw.Lon == nil || !validCoordinate(*raw.Lat, *raw.Lon) || value.Type == "" {
		return errors.New("invalid marker coordinates or type")
	}
	value.Lat, value.Lon = *raw.Lat, *raw.Lon
	var err error
	if value.Vmax, err = markerInteger(raw.Vmax); err != nil {
		return err
	}
	if value.Counter, err = markerInteger(raw.Counter); err != nil {
		return err
	}
	*m = value
	return nil
}

func markerInteger(raw json.RawMessage) (int, error) {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" {
		return 0, nil
	}
	if strings.HasPrefix(text, `"`) {
		var value string
		if json.Unmarshal(raw, &value) != nil {
			return 0, errors.New("invalid marker number")
		}
		text = strings.TrimSpace(value)
		// fixed cameras without a known limit come as "?" (seen on the Swiss
		// A14): unknown, not invalid; dropping them lost real cameras
		if _, err := strconv.Atoi(text); err != nil {
			return 0, nil
		}
	}
	n, err := strconv.Atoi(text)
	if err != nil || n < 0 {
		return 0, errors.New("invalid marker number")
	}
	return n, nil
}

type markerResponse struct {
	Grid    []json.RawMessage `json:"grid"`
	Pois    json.RawMessage   `json:"pois"`
	Message *string           `json:"message"`
}

type markerClient struct {
	http  *http.Client
	types string
}

func newMarkerClient() *markerClient {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 8
	transport.MaxIdleConnsPerHost = 4
	transport.IdleConnTimeout = 60 * time.Second
	return &markerClient{
		http: &http.Client{
			Transport: transport,
			Timeout:   12 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 3 || req.URL.Scheme != "https" || !strings.EqualFold(req.URL.Hostname(), markerHost) {
					return errors.New("redirect refused")
				}
				return nil
			},
		},
		types: markerTypes,
	}
}

// isCluster reports a cluster marker: a numeric type of 1000 or more.
func isCluster(m marker) bool {
	s := string(m.Type)
	if s == "" {
		return false
	}
	n := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			v, ok := m.Type.numeric()
			return ok && v >= 1000
		}
		if n < 10000 {
			n = n*10 + int(c-'0')
		}
	}
	return n >= 1000
}

const (
	// maxSubRequests bounds the cluster sub-requests of one round: the four
	// quadrants plus three quadrants split once more. With the primary
	// request a round costs at most 17 requests, at most one round per 30 s.
	maxSubRequests = 16
	// maxClusterDepth is the deepest split: 2.5 km x 2.5 km tiles. Clusters
	// that survive a 16-fold smaller area count as unresolved instead of
	// splitting further.
	maxClusterDepth = 2
	// roundTimeout bounds a whole round, primary and sub-requests, to the
	// single request timeout the coverage reserve assumes.
	roundTimeout = 12 * time.Second
)

// boxFetcher fetches one box; incomplete reports truncation or rejected data.
type boxFetcher func(ctx context.Context, box geoBox) (list []marker, truncated bool, err error)

// roundResult is what a fetch round delivers to the loop.
type roundResult struct {
	Started     time.Time
	Box         geoBox
	Markers     []marker // single markers only; clusters are not stored
	Complete    bool     // every cluster resolved and nothing truncated
	SubRequests int
	Unresolved  int // tiles left unresolved: bound, failure, clusters, truncation
	Err         error
}

// resolveRound fetches the box and resolves clusters by splitting the box
// into quadrants, never by a box around the cluster position: that position
// is not known to bound the members, while a partition of the requested box
// contains every member that lies inside it. Any cluster in a response
// marks that box unresolved, wherever the cluster lies, because the API's
// clustering rule is undocumented. A failed primary request fails the
// round; anything else short of full resolution keeps the markers but
// leaves Complete false.
func resolveRound(ctx context.Context, fetch boxFetcher, box geoBox) roundResult {
	return resolveRoundConcurrent(ctx, fetch, box, 1)
}

func resolveRoundConcurrent(ctx context.Context, fetch boxFetcher, box geoBox, workers int) roundResult {
	r := roundResult{Box: box}
	primary, truncated, err := fetch(ctx, box)
	if err != nil {
		r.Err = err
		return r
	}
	type tile struct {
		box   geoBox
		depth int
	}
	var level []tile
	if truncated {
		r.Unresolved++
	}
	out := singles(nil, primary)
	if hasCluster(primary) {
		for _, q := range box.quadrants() {
			level = append(level, tile{q, 1})
		}
	}
	if workers <= 1 {
		for i := 0; i < len(level); i++ {
			if r.SubRequests >= maxSubRequests || ctx.Err() != nil {
				r.Unresolved += len(level) - i
				break
			}
			t := level[i]
			r.SubRequests++
			list, truncated, err := fetch(ctx, t.box)
			if err != nil {
				r.Unresolved++
				continue
			}
			out = singles(out, list)
			switch {
			case truncated:
				r.Unresolved++
			case !hasCluster(list):
			case t.depth >= maxClusterDepth:
				r.Unresolved++
			default:
				for _, q := range t.box.quadrants() {
					level = append(level, tile{q, t.depth + 1})
				}
			}
		}
	} else {
		type tileResult struct {
			list      []marker
			truncated bool
			err       error
		}
		for len(level) > 0 {
			if r.SubRequests >= maxSubRequests || ctx.Err() != nil {
				r.Unresolved += len(level)
				break
			}
			avail := maxSubRequests - r.SubRequests
			if len(level) > avail {
				r.Unresolved += len(level) - avail
				level = level[:avail]
			}
			r.SubRequests += len(level)
			results := make([]tileResult, len(level))
			var wg sync.WaitGroup
			sem := make(chan struct{}, workers)
			for idx, t := range level {
				if ctx.Err() != nil {
					results[idx] = tileResult{err: ctx.Err()}
					continue
				}
				wg.Add(1)
				sem <- struct{}{}
				go func(i int, b geoBox) {
					defer wg.Done()
					defer func() { <-sem }()
					list, trunc, ferr := fetch(ctx, b)
					results[i] = tileResult{list, trunc, ferr}
				}(idx, t.box)
			}
			wg.Wait()
			var nextLevel []tile
			for idx, res := range results {
				t := level[idx]
				if res.err != nil {
					r.Unresolved++
					continue
				}
				out = singles(out, res.list)
				switch {
				case res.truncated:
					r.Unresolved++
				case !hasCluster(res.list):
				case t.depth >= maxClusterDepth:
					r.Unresolved++
				default:
					for _, q := range t.box.quadrants() {
						nextLevel = append(nextLevel, tile{q, t.depth + 1})
					}
				}
			}
			level = nextLevel
		}
	}
	var capped bool
	r.Markers, capped = dedupe(out)
	if capped {
		r.Unresolved++
	}
	r.Complete = r.Unresolved == 0
	return r
}

func hasCluster(list []marker) bool {
	for _, m := range list {
		if isCluster(m) {
			return true
		}
	}
	return false
}

func singles(out, list []marker) []marker {
	for _, m := range list {
		if !isCluster(m) {
			out = append(out, m)
		}
	}
	return out
}

const clusterWorkers = 4

// round runs one fetch round against base within roundTimeout.
func (c *markerClient) round(ctx context.Context, base string, box geoBox) roundResult {
	parsed, err := url.Parse(base)
	if err != nil {
		return roundResult{Box: box, Err: errors.New("invalid marker endpoint")}
	}
	ctx, cancel := context.WithTimeout(ctx, roundTimeout)
	defer cancel()
	return resolveRoundConcurrent(ctx, func(ctx context.Context, b geoBox) ([]marker, bool, error) {
		return c.fetchParsedBox(ctx, *parsed, b)
	}, box, clusterWorkers)
}

func (c *markerClient) fetchBox(ctx context.Context, base string, box geoBox) ([]marker, bool, error) {
	parsed, err := url.Parse(base)
	if err != nil {
		return nil, false, errors.New("invalid marker endpoint")
	}
	return c.fetchParsedBox(ctx, *parsed, box)
}

func (c *markerClient) fetchParsedBox(ctx context.Context, u url.URL, box geoBox) ([]marker, bool, error) {
	if !box.valid() {
		return nil, false, errors.New("invalid marker box")
	}
	u.RawQuery = "type=" + c.types + "&box=" + box.query() + "&z=18"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, false, errors.New("cannot prepare marker request")
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		var dns *net.DNSError
		if errors.As(err, &dns) {
			return nil, false, errors.New("marker request: DNS lookup failed")
		}
		var network net.Error
		if errors.As(err, &network) && network.Timeout() {
			return nil, false, errors.New("marker request timed out")
		}
		return nil, false, errors.New("marker request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("marker request: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMarkerBody+1))
	if err != nil || len(body) > maxMarkerBody {
		return nil, false, errors.New("marker response too large")
	}
	var raw markerResponse
	if err = json.Unmarshal(body, &raw); err != nil {
		return nil, false, errors.New("invalid marker response")
	}
	if raw.Message != nil && *raw.Message != "" {
		return nil, false, errors.New("marker provider returned a message")
	}
	if string(raw.Pois) == "null" && raw.Grid != nil && len(raw.Grid) == 0 && raw.Message != nil {
		return nil, false, nil
	}
	var pois []json.RawMessage
	if json.Unmarshal(raw.Pois, &pois) != nil || pois == nil {
		return nil, false, errors.New("missing or invalid marker list")
	}
	out := make([]marker, 0, len(pois))
	incomplete := false
	for _, item := range pois {
		if len(item) == 0 || string(item) == "null" {
			continue
		}
		var m marker
		if json.Unmarshal(item, &m) != nil || !validCoordinate(m.Lat, m.Lon) {
			incomplete = true
			continue
		}
		if len(out) >= maxMarkers {
			return out, true, nil
		}
		out = append(out, m)
	}
	return out, incomplete, nil
}

func markerID(m marker) string {
	if m.Key != "" {
		return m.Key
	}
	return fmt.Sprintf("%s:%.6f:%.6f", m.Backend, m.Lat, m.Lon)
}

// dedupe drops repeated markers; capped reports that unique markers beyond
// maxMarkers were dropped.
func dedupe(in []marker) ([]marker, bool) {
	seen := map[string]bool{}
	out := make([]marker, 0, len(in))
	for _, m := range in {
		key := markerID(m)
		if seen[key] {
			continue
		}
		if len(out) >= maxMarkers {
			return out, true
		}
		seen[key] = true
		out = append(out, m)
	}
	return out, false
}
