package connectors

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
)

// A Cloudflare site resolves to a couple of the network's anycast addresses,
// but Cloudflare answers for any site it fronts on most of its others too. The
// home connection this app runs on has twice (2026-11-01, 2026-11-08) and
// again on 2026-12-19 lost its route to exactly the addresses MangaFire and
// Asura resolve to — TCP timed out while neighbouring addresses in the same
// block answered — for hours at a time. A browser on the same line kept
// working over HTTP/3 (UDP), which the poller does not speak, so it looked like
// a fault in the app.
//
// edgeFallback rides that out. When every address a Cloudflare-fronted name
// resolves to times out, it tries a few other Cloudflare edges, keeps the first
// one that serves the site's home page (a real answer, not a 403: Cloudflare
// refuses some sites on some edges — Asura answers 403 on 104.16.0.1 and 200
// on the other two), and dials the site through it for a while. Then it goes
// back to the addresses the name resolves to, so a route that has come back is
// used again.

// cloudflareRanges are the address ranges Cloudflare publishes for its edge
// (https://www.cloudflare.com/ips/, 2026-12). Only names that resolve wholly
// inside them get an alternate edge.
var cloudflareRanges = func() []netip.Prefix {
	ranges := []string{
		"173.245.48.0/20", "103.21.244.0/22", "103.22.200.0/22", "103.31.4.0/22",
		"141.101.64.0/18", "108.162.192.0/18", "190.93.240.0/20", "188.114.96.0/20",
		"197.234.240.0/22", "198.41.128.0/17", "162.158.0.0/15", "104.16.0.0/13",
		"104.24.0.0/14", "172.64.0.0/13", "131.0.72.0/22",
		"2400:cb00::/32", "2606:4700::/32", "2803:f800::/32", "2405:b500::/32",
		"2405:8100::/32", "2a06:98c1::/29", "2c0f:f248::/32",
	}
	prefixes := make([]netip.Prefix, 0, len(ranges))
	for _, raw := range ranges {
		prefixes = append(prefixes, netip.MustParsePrefix(raw))
	}
	return prefixes
}()

// alternateEdges are the edges tried, in order. All three served MangaFire
// from the home connection on 2026-12-19, while the two it resolves to
// (188.114.96.5, 188.114.97.5) timed out, and the first two serve Asura; they
// sit in different blocks, so a route lost to one block leaves the others.
var alternateEdges = []string{"188.114.96.1", "188.114.98.0", "104.16.0.1"}

const (
	// edgePinDuration is how long a site is dialed through the edge that
	// worked before its own addresses are tried again. The route outages seen
	// lasted hours; half an hour costs one connect timeout per site per half
	// hour while one lasts, and finds a recovered route that soon.
	edgePinDuration = 30 * time.Minute
	// edgeSearchBackoff is how long a site for which no edge worked is left on
	// its own addresses before the edges are tried again.
	edgeSearchBackoff = 10 * time.Minute
	// edgeProbeTimeout bounds checking one edge: a connect, a TLS handshake and
	// the home page's first bytes, which a working edge gives in about a second.
	edgeProbeTimeout = 8 * time.Second
)

type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

type edgeFallback struct {
	dial   dialFunc
	lookup func(ctx context.Context, host string) ([]netip.Addr, error)
	// probe checks that edge serves host: nil when its home page answers.
	probe  func(ctx context.Context, host, port, edge string) error
	edges  []string
	now    func() time.Time
	logger *slog.Logger

	mu sync.Mutex
	// pins are the sites being dialed through another edge, until a time.
	pins map[string]edgePin
	// noEdge are the sites no edge served, and until when not to look again.
	noEdge map[string]time.Time
	// recovering are the sites whose pin lapsed, so the next connection to
	// their own addresses is news worth logging.
	recovering map[string]bool

	// searchMu lets one search run at a time: every request to a site whose
	// route died fails at once, and one search serves them all.
	searchMu sync.Mutex
}

type edgePin struct {
	edge  string
	until time.Time
}

func newEdgeFallback(dial dialFunc) *edgeFallback {
	fallback := &edgeFallback{
		dial: dial,
		lookup: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		},
		edges:      alternateEdges,
		now:        time.Now,
		pins:       map[string]edgePin{},
		noEdge:     map[string]time.Time{},
		recovering: map[string]bool{},
	}
	fallback.probe = fallback.probeHomePage
	return fallback
}

// DialContext dials addr, through another Cloudflare edge when the site is
// pinned to one or its own addresses time out.
func (f *edgeFallback) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" || net.ParseIP(host) != nil {
		return f.dial(ctx, network, addr)
	}

	if edge, ok := f.pinned(host); ok {
		conn, err := f.dial(ctx, network, net.JoinHostPort(edge, port))
		if err == nil {
			return conn, nil
		}
		f.unpin(host)
	}

	conn, err := f.dial(ctx, network, addr)
	if err == nil {
		f.noteDirect(host)
		return conn, nil
	}
	if !isConnectTimeout(ctx, err) {
		return nil, err
	}
	edge := f.findEdge(ctx, host, port)
	if edge == "" {
		return nil, err
	}
	conn, edgeErr := f.dial(ctx, network, net.JoinHostPort(edge, port))
	if edgeErr != nil {
		return nil, err
	}
	return conn, nil
}

// isConnectTimeout reports a connect that timed out on its own — the dead
// route — rather than one the caller gave up on.
func isConnectTimeout(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func (f *edgeFallback) pinned(host string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pin, ok := f.pins[host]
	if !ok {
		return "", false
	}
	if !f.now().Before(pin.until) {
		delete(f.pins, host)
		f.recovering[host] = true
		return "", false
	}
	return pin.edge, true
}

func (f *edgeFallback) unpin(host string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.pins, host)
}

// noteDirect logs, once, that a site whose own addresses were out of reach
// connects to them again.
func (f *edgeFallback) noteDirect(host string) {
	f.mu.Lock()
	recovered := f.recovering[host]
	delete(f.recovering, host)
	f.mu.Unlock()
	if recovered {
		f.log().Info("site reachable on its own addresses again; alternate edge dropped", "host", host)
	}
}

// findEdge returns an edge that serves host, pinning it, or "" when host is not
// wholly on Cloudflare or no edge serves it.
func (f *edgeFallback) findEdge(ctx context.Context, host, port string) string {
	f.searchMu.Lock()
	defer f.searchMu.Unlock()

	if edge, ok := f.pinned(host); ok {
		return edge // another request found one while this one waited
	}
	f.mu.Lock()
	skipUntil, skip := f.noEdge[host]
	f.mu.Unlock()
	if skip && f.now().Before(skipUntil) {
		return ""
	}

	// The search outlives the request that started it: its answer is what
	// the next requests need, even if this one has given up.
	search, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(len(f.edges)+1)*edgeProbeTimeout)
	defer cancel()

	addrs, err := f.lookup(search, host)
	if err != nil || len(addrs) == 0 || !allOnCloudflare(addrs) {
		return ""
	}
	tried := make([]string, 0, len(f.edges))
	for _, edge := range f.edges {
		if slices.ContainsFunc(addrs, func(addr netip.Addr) bool { return addr.Unmap().String() == edge }) {
			continue
		}
		if err := f.probe(search, host, port, edge); err != nil {
			tried = append(tried, edge+": "+err.Error())
			continue
		}
		f.mu.Lock()
		f.pins[host] = edgePin{edge: edge, until: f.now().Add(edgePinDuration)}
		delete(f.noEdge, host)
		f.mu.Unlock()
		f.log().Warn("site's own addresses time out; dialing it through another Cloudflare edge",
			"host", host, "addresses", addrs, "edge", edge, "for", edgePinDuration)
		return edge
	}
	f.mu.Lock()
	f.noEdge[host] = f.now().Add(edgeSearchBackoff)
	f.mu.Unlock()
	f.log().Warn("site's own addresses time out and no other Cloudflare edge serves it",
		"host", host, "addresses", addrs, "tried", strings.Join(tried, "; "))
	return ""
}

func allOnCloudflare(addrs []netip.Addr) bool {
	for _, addr := range addrs {
		addr = addr.Unmap()
		if !slices.ContainsFunc(cloudflareRanges, func(prefix netip.Prefix) bool { return prefix.Contains(addr) }) {
			return false
		}
	}
	return true
}

// probeHomePage asks edge for host's home page. A 2xx or 3xx answer means the
// edge serves the site; a 403 is Cloudflare refusing it there, and anything
// else is no better.
func (f *edgeFallback) probeHomePage(ctx context.Context, host, port, edge string) error {
	ctx, cancel := context.WithTimeout(ctx, edgeProbeTimeout)
	defer cancel()

	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return f.dial(ctx, network, net.JoinHostPort(edge, port))
		},
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   edgeProbeTimeout,
		ResponseHeaderTimeout: edgeProbeTimeout,
		DisableKeepAlives:     true,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	target := "https://" + host + "/"
	if port != "443" {
		target = "https://" + net.JoinHostPort(host, port) + "/"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", BrowserUserAgent)
	req.Header.Set("Accept", "text/html")
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	res.Body.Close()
	if res.StatusCode >= 400 {
		return fmt.Errorf("answered %d", res.StatusCode)
	}
	return nil
}

func (f *edgeFallback) log() *slog.Logger {
	if f.logger != nil {
		return f.logger
	}
	return slog.Default()
}
