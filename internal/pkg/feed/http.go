package feed

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxPeers          = 4096
	requestsPerMinute = 60
	headerTimeout     = 5 * time.Second
	writeTimeout      = 15 * time.Second
	idleTimeout       = 30 * time.Second
	headerBytes       = 16 << 10
)

type limiter struct {
	mu     sync.Mutex
	until  time.Time
	counts map[netip.Addr]int
}

type privateAccess struct {
	peer netip.Addr
	port uint16
}

func (a *privateAccess) allows(req *http.Request) bool {
	remote, err := netip.ParseAddrPort(req.RemoteAddr)
	if err != nil || remote.Port() == 0 || remote.Addr().Zone() != "" || remote.Addr().Unmap() != a.peer {
		return false
	}

	// A browser can resolve an attacker's domain to loopback. Accept only
	// literal IP authorities, even from the trusted socket peer.
	host, err := netip.ParseAddrPort(req.Host)
	if err == nil {
		return host.Addr().Zone() == "" && host.Port() == a.port
	}

	host, err = netip.ParseAddrPort(req.Host + ":1")

	return err == nil && host.Addr().Zone() == ""
}

// Use only the socket peer. Refuse new peers when full instead of evicting
// active counters and letting a rotating set of clients reset the limit.
func (l *limiter) retryAfter(remote string) int {
	peer, err := netip.ParseAddrPort(remote)
	if err != nil {
		return 1
	}

	address := peer.Addr().Unmap()

	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	if !now.Before(l.until) {
		l.until = now.Add(time.Minute)
		l.counts = make(map[netip.Addr]int)
	}

	count, found := l.counts[address]
	if count >= requestsPerMinute || (!found && len(l.counts) >= maxPeers) {
		return int(l.until.Sub(now)/time.Second) + 1
	}

	l.counts[address]++

	return 0
}

func (f *Feed) ServeHTTP(writer http.ResponseWriter, req *http.Request) {
	headers := writer.Header()
	headers.Set("X-Content-Type-Options", "nosniff")
	headers.Set("Cache-Control", "no-store")

	if f.private != nil && !f.private.allows(req) {
		writer.WriteHeader(http.StatusForbidden)

		return
	}

	cache := f.cache.Load()

	var content representation

	switch req.URL.RequestURI() {
	case "/feed.json":
		content = cache.json
	case "/feed.xml":
		content = cache.rss
	default:
		writer.WriteHeader(http.StatusNotFound)

		return
	}

	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		headers.Set("Allow", "GET, HEAD")
		writer.WriteHeader(http.StatusMethodNotAllowed)

		return
	}

	if delay := f.peers.retryAfter(req.RemoteAddr); delay > 0 {
		headers.Set("Retry-After", strconv.Itoa(delay))
		writer.WriteHeader(http.StatusTooManyRequests)

		return
	}

	if f.private != nil {
		headers.Set("Cache-Control", "private, no-store")
	} else {
		headers.Set("Cache-Control", "public, max-age=60, s-maxage=300, stale-while-revalidate=60, stale-if-error=300")
	}

	content.write(writer, req)
}

func (r representation) write(writer http.ResponseWriter, req *http.Request) {
	headers := writer.Header()
	headers.Set("ETag", r.tag)
	headers.Set("Content-Type", r.contentType)

	for _, line := range req.Header.Values("If-None-Match") {
		for tag := range strings.SplitSeq(line, ",") {
			tag = strings.TrimSpace(tag)
			if tag == "*" || strings.TrimPrefix(tag, "W/") == r.tag {
				writer.WriteHeader(http.StatusNotModified)

				return
			}
		}
	}

	headers.Set("Content-Length", strconv.Itoa(len(r.data)))

	if req.Method == http.MethodGet {
		_, _ = writer.Write(r.data)
	}
}

// Serve drains in-flight reads on cancellation and never shares the metrics mux.
func (f *Feed) Serve(ctx context.Context, listener net.Listener) error {
	server := &http.Server{ //nolint:exhaustruct // use net/http defaults outside the explicit limits
		Handler: f, ReadHeaderTimeout: headerTimeout, ReadTimeout: headerTimeout,
		WriteTimeout: writeTimeout, IdleTimeout: idleTimeout, MaxHeaderBytes: headerBytes,
		DisableGeneralOptionsHandler: f.private != nil, // check the peer even for OPTIONS *
	}
	done := make(chan error, 1)

	go func() { done <- server.Serve(listener) }()

	select {
	case <-ctx.Done():
		drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), headerTimeout)
		defer cancel()

		err := server.Shutdown(drain)
		if err != nil {
			closeErr := server.Close()
			if errors.Is(err, context.DeadlineExceeded) && closeErr == nil {
				return nil
			}

			return fmt.Errorf("draining feed server: %w", errors.Join(err, closeErr))
		}

		return nil
	case err := <-done:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}

		return fmt.Errorf("serving feed: %w", err)
	}
}
