package main

// The ahead.json feed over HTTP, for other packages of the car (CoilShift sandbox, client release 65+): a package
// can no longer read another package's $CSDK_RUN, so camfetch serves the feed read-only on a loopback port
// (-listen, 127.0.0.1:29880 on the car; IPv4 only). Listening needs no capability; a reader declares
// net.outbound:127.0.0.1:29880 (FSD Speed Control).
//
//   GET (or HEAD) /ahead.json -> 200, the latest feed exactly as publishFeed built it (schema 1, <= 16 KiB)
//                             -> 503 before the first feed is built
//   anything else             -> 404 / 405
//
// Costs (AGENTS.md): nothing is written for a request and nothing is logged per request; the body is kept in memory
// and replaced only when publishFeed builds a new one. The reader checks updated_ms for freshness, as it did with the
// file. The listener closes when camfetch stops, so a reader sees "connection refused" = not running.

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// feedListen: the port on the car (bin/service.sh passes it as -listen).
const feedListen = "127.0.0.1:29880"

type feedServer struct {
	mu   sync.RWMutex
	body []byte
}

// set replaces the served feed (nil: none yet / no longer).
func (s *feedServer) set(b []byte) {
	s.mu.Lock()
	s.body = b
	s.mu.Unlock()
}

func (s *feedServer) get() []byte {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.body
}

func (s *feedServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/ahead.json" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	b := s.get()
	w.Header().Set("Cache-Control", "no-store")
	if b == nil {
		http.Error(w, "no feed yet", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(b)
}

// listenLoopback4: a TCP listener on an IPv4 loopback address only (never all interfaces, never IPv6).
func listenLoopback4(addr string) (net.Listener, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if ip := net.ParseIP(host); ip == nil || ip.To4() == nil || !ip.IsLoopback() {
		return nil, &net.AddrError{Err: "not an IPv4 loopback address", Addr: addr}
	}
	return net.Listen("tcp4", addr)
}

// serveFeed serves s on addr until ctx ends. A port that is taken (an older camfetch still stopping) is tried again
// every 30 s; the log gets state changes only.
func serveFeed(ctx context.Context, addr string, s *feedServer, logf func(string, ...any)) {
	failed := ""
	for ctx.Err() == nil {
		l, err := listenLoopback4(addr)
		if err != nil {
			if e := err.Error(); e != failed {
				logf("feed server: %v (retry every 30 s)", err)
				failed = e
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(30 * time.Second):
			}
			continue
		}
		logf("feed server: http://%s/ahead.json", addr)
		failed = ""
		srv := &http.Server{Handler: s, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
			WriteTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 8 << 10}
		done := make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
				sctx, cancel := context.WithTimeout(context.Background(), time.Second)
				_ = srv.Shutdown(sctx)
				cancel()
			case <-done:
			}
		}()
		err = srv.Serve(l)
		close(done)
		if ctx.Err() != nil {
			return
		}
		logf("feed server stopped: %v", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}
