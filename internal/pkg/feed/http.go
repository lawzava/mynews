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
	"sync/atomic"
	"time"
)

const (
	maxPeers          = 4096
	requestsPerMinute = 60
	headerTimeout     = 5 * time.Second
	writeTimeout      = 15 * time.Second
	idleTimeout       = 30 * time.Second
	headerBytes       = 16 << 10
	readMethods       = "GET, HEAD"
	jsonRoute         = "/feed.json"
)

type limiter struct {
	mu     sync.Mutex
	until  time.Time
	counts map[netip.Addr]int
}

type endpoint struct {
	cache     atomic.Pointer[representations]
	previews  *previewStore
	peers     limiter
	private   *privateAccess
	sanitized bool
	proxy     netip.Addr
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

func clientAddress(req *http.Request, proxy netip.Addr) netip.Addr {
	peer, err := netip.ParseAddrPort(req.RemoteAddr)
	if err != nil || peer.Port() == 0 {
		return netip.Addr{}
	}

	socket := peer.Addr().Unmap()
	if socket != proxy {
		return socket
	}

	return forwardedAddress(req.Header.Values("X-Forwarded-For"), socket)
}

func forwardedAddress(values []string, socket netip.Addr) netip.Addr {
	// Only the last hop appended by the trusted proxy is authoritative.
	if len(values) == 0 {
		return socket
	}

	last := values[len(values)-1]

	client, err := netip.ParseAddr(strings.Trim(last[strings.LastIndexByte(last, ',')+1:], " \t"))
	if err != nil || client.Zone() != "" {
		return socket
	}

	client = client.Unmap()
	if !client.IsGlobalUnicast() && !client.IsLoopback() && !client.IsLinkLocalUnicast() {
		return socket
	}

	return client
}

// Refuse new peers when full instead of evicting active counters and letting
// a rotating set of clients reset the limit.
func (l *limiter) retryAfter(address netip.Addr) int {
	if !address.IsValid() {
		return 1
	}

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

func (e *endpoint) ServeHTTP(writer http.ResponseWriter, req *http.Request) {
	headers := writer.Header()
	headers.Set("X-Content-Type-Options", "nosniff")
	headers.Set("Cache-Control", "no-store")

	if e.private != nil && !e.private.allows(req) {
		writer.WriteHeader(http.StatusForbidden)

		return
	}

	path := req.URL.RequestURI()

	if e.sanitized {
		path = req.RequestURI // reject absolute-form targets and all encoded variants
		if e.serveReader(writer, req) {
			return
		}

		headers.Set("Access-Control-Allow-Origin", "*")
		headers.Set("Access-Control-Expose-Headers", "ETag, Retry-After")
	}

	if path != jsonRoute && path != "/feed.xml" {
		writer.WriteHeader(http.StatusNotFound)

		return
	}

	if !e.allowRequest(writer, req, e.sanitized) {
		return
	}

	if req.Method == http.MethodOptions {
		handlePreflight(writer, req)

		return
	}

	writeFeed(writer, req, e.cache.Load(), path, e.private != nil)
}

func allowedMethod(req *http.Request, preflight bool) bool {
	return req.Method == http.MethodGet || req.Method == http.MethodHead ||
		(preflight && req.Method == http.MethodOptions && req.Header.Get("Origin") != "")
}

func handlePreflight(writer http.ResponseWriter, req *http.Request) {
	method := req.Header.Get("Access-Control-Request-Method")
	fields := req.Header.Values("Access-Control-Request-Headers")

	if (method != http.MethodGet && method != http.MethodHead) ||
		(len(fields) != 0 && (len(fields) != 1 || !strings.EqualFold(fields[0], "If-None-Match"))) {
		writer.WriteHeader(http.StatusForbidden)

		return
	}

	writer.Header().Set("Access-Control-Allow-Methods", readMethods)
	writer.Header().Set("Access-Control-Allow-Headers", "If-None-Match")
	writer.WriteHeader(http.StatusNoContent)
}

func writeFeed(writer http.ResponseWriter, req *http.Request, cache *representations, path string, private bool) {
	if cache == nil {
		writer.WriteHeader(http.StatusServiceUnavailable)

		return
	}

	content := cache.rss
	if path == jsonRoute {
		content = cache.json
	}

	headers := writer.Header()
	if private {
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
func (e *endpoint) Serve(ctx context.Context, listener net.Listener) error {
	server := &http.Server{ //nolint:exhaustruct // use net/http defaults outside the explicit limits
		Handler: e, ReadHeaderTimeout: headerTimeout, ReadTimeout: headerTimeout,
		WriteTimeout: writeTimeout, IdleTimeout: idleTimeout, MaxHeaderBytes: headerBytes,
		DisableGeneralOptionsHandler: e.private != nil || e.sanitized,
	}
	done := make(chan error, 1)

	go func() { done <- server.Serve(listener) }()

	select {
	case <-ctx.Done():
		err := drainServer(ctx, server)

		// If cancellation won before Serve started, it still owns the
		// listener. Join it before returning so an immediate rebind works.
		return errors.Join(err, serveError(<-done))
	case err := <-done:
		return errors.Join(serveError(err), server.Close())
	}
}

func (e *endpoint) serveReader(writer http.ResponseWriter, req *http.Request) bool {
	if strings.HasPrefix(req.URL.Path, previewPrefix) || strings.HasPrefix(req.URL.Path, cardPrefix) {
		e.servePreview(writer, req)

		return true
	}

	reader, found := readerAssets[req.RequestURI]

	if req.RequestURI == "/reader.json" {
		cache := e.cache.Load()
		if cache == nil {
			writer.WriteHeader(http.StatusServiceUnavailable)

			return true
		}

		reader, found = cache.reader, true
	}

	if found && e.allowRequest(writer, req, false) {
		writeReader(writer, req, reader)
	}

	return found
}

func (e *endpoint) allowRequest(writer http.ResponseWriter, req *http.Request, preflight bool) bool {
	if !allowedMethod(req, preflight) {
		writer.Header().Set("Allow", readMethods)
		writer.WriteHeader(http.StatusMethodNotAllowed)

		return false
	}

	return e.withinBudget(writer, req)
}

func (e *endpoint) withinBudget(writer http.ResponseWriter, req *http.Request) bool {
	if delay := e.peers.retryAfter(e.budgetKey(req)); delay > 0 {
		writer.Header().Set("Retry-After", strconv.Itoa(delay))
		writer.WriteHeader(http.StatusTooManyRequests)

		return false
	}

	return true
}

func (e *endpoint) budgetKey(req *http.Request) netip.Addr {
	addr := clientAddress(req, e.proxy)
	if e.sanitized && addr.Is6() {
		// Treat rotating IPv6 privacy addresses as one public reader.
		const subnetBits = 64

		return netip.PrefixFrom(addr, subnetBits).Masked().Addr()
	}

	return addr
}

func serveError(err error) error {
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}

	return fmt.Errorf("serving feed: %w", err)
}

func drainServer(ctx context.Context, server *http.Server) error {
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
}
