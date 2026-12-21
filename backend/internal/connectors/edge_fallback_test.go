package connectors

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type dialTimeoutError struct{}

func (dialTimeoutError) Error() string   { return "i/o timeout" }
func (dialTimeoutError) Timeout() bool   { return true }
func (dialTimeoutError) Temporary() bool { return true }

// fakeEdges is the network an edgeFallback sees in these tests: addresses
// that time out, edges that serve the site or refuse it, and a clock.
type fakeEdges struct {
	mu      sync.Mutex
	dead    map[string]bool // host:port or ip:port that times out
	refused map[string]bool // ... that refuses the connection
	serving map[string]bool // edges whose probe succeeds
	addrs   []netip.Addr
	dials   []string
	probes  atomic.Int32
	lookups atomic.Int32
	clock   time.Time
}

func newFakeEdges(addrs ...string) *fakeEdges {
	network := &fakeEdges{
		dead:    map[string]bool{},
		refused: map[string]bool{},
		serving: map[string]bool{},
		clock:   time.Date(2026, 12, 19, 18, 0, 0, 0, time.UTC),
	}
	for _, addr := range addrs {
		network.addrs = append(network.addrs, netip.MustParseAddr(addr))
	}
	return network
}

func (n *fakeEdges) fallback() *edgeFallback {
	f := newEdgeFallback(n.dial)
	f.lookup = func(context.Context, string) ([]netip.Addr, error) {
		n.lookups.Add(1)
		return n.addrs, nil
	}
	f.probe = func(_ context.Context, _, _, edge string) error {
		n.probes.Add(1)
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.serving[edge] {
			return nil
		}
		return errors.New("answered 403")
	}
	f.now = func() time.Time {
		n.mu.Lock()
		defer n.mu.Unlock()
		return n.clock
	}
	f.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	return f
}

func (n *fakeEdges) dial(_ context.Context, _, addr string) (net.Conn, error) {
	n.mu.Lock()
	n.dials = append(n.dials, addr)
	dead, refused := n.dead[addr], n.refused[addr]
	n.mu.Unlock()
	switch {
	case dead:
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: dialTimeoutError{}}
	case refused:
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	}
	client, server := net.Pipe()
	_ = server.Close()
	return client, nil
}

func (n *fakeEdges) advance(d time.Duration) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.clock = n.clock.Add(d)
}

func (n *fakeEdges) takeDials() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	dials := n.dials
	n.dials = nil
	return dials
}

func dialOK(t *testing.T, f *edgeFallback, addr string) {
	t.Helper()
	conn, err := f.DialContext(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	_ = conn.Close()
}

// The route to a Cloudflare site's own addresses dies: the first edge that
// serves the site carries it, and later connections go straight there.
func TestEdgeFallbackCarriesASiteWhoseRouteDied(t *testing.T) {
	network := newFakeEdges("188.114.96.5", "188.114.97.5")
	network.dead["mangafire.to:443"] = true
	network.serving["188.114.98.0"] = true // the first edge, .96.1, refuses it
	f := network.fallback()

	dialOK(t, f, "mangafire.to:443")
	if got := network.takeDials(); len(got) != 2 || got[0] != "mangafire.to:443" || got[1] != "188.114.98.0:443" {
		t.Fatalf("dials = %v, want the site, then the edge that serves it", got)
	}
	if network.probes.Load() != 2 {
		t.Fatalf("probed %d edges, want 2 (one refused, one served)", network.probes.Load())
	}

	dialOK(t, f, "mangafire.to:443")
	if got := network.takeDials(); len(got) != 1 || got[0] != "188.114.98.0:443" {
		t.Fatalf("pinned dials = %v, want the edge alone", got)
	}
	if network.probes.Load() != 2 || network.lookups.Load() != 1 {
		t.Fatal("a pinned site was searched for again")
	}
}

// After edgePinDuration the site's own addresses are tried again, and when
// they answer the edge is dropped.
func TestEdgeFallbackReturnsWhenTheRouteComesBack(t *testing.T) {
	network := newFakeEdges("188.114.96.5")
	network.dead["mangafire.to:443"] = true
	network.serving["188.114.96.1"] = true
	f := network.fallback()
	dialOK(t, f, "mangafire.to:443")
	network.takeDials()

	network.advance(edgePinDuration)
	network.mu.Lock()
	network.dead["mangafire.to:443"] = false
	network.mu.Unlock()

	dialOK(t, f, "mangafire.to:443")
	dialOK(t, f, "mangafire.to:443")
	if got := network.takeDials(); len(got) != 2 || got[0] != "mangafire.to:443" || got[1] != "mangafire.to:443" {
		t.Fatalf("dials after the route came back = %v, want the site's own, twice", got)
	}
}

// A pinned edge that stops answering is dropped on the spot.
func TestEdgeFallbackDropsAPinnedEdgeThatFails(t *testing.T) {
	network := newFakeEdges("188.114.96.5")
	network.dead["mangafire.to:443"] = true
	network.serving["188.114.96.1"] = true
	f := network.fallback()
	dialOK(t, f, "mangafire.to:443")
	network.takeDials()

	network.mu.Lock()
	network.refused["188.114.96.1:443"] = true
	network.dead["mangafire.to:443"] = false
	network.mu.Unlock()
	dialOK(t, f, "mangafire.to:443")
	if got := network.takeDials(); len(got) != 2 || got[1] != "mangafire.to:443" {
		t.Fatalf("dials = %v, want the failing edge, then the site's own", got)
	}
	if _, pinned := f.pinned("mangafire.to"); pinned {
		t.Fatal("the failing edge is still pinned")
	}
}

// Nothing changes for what the fallback is not for: a site outside Cloudflare,
// a refused connection, and a caller that gave up.
func TestEdgeFallbackLeavesOtherFailuresAlone(t *testing.T) {
	t.Run("not on Cloudflare", func(t *testing.T) {
		network := newFakeEdges("93.184.215.14")
		network.dead["example.org:443"] = true
		network.serving["188.114.96.1"] = true
		f := network.fallback()
		if _, err := f.DialContext(context.Background(), "tcp", "example.org:443"); err == nil {
			t.Fatal("a site off Cloudflare was carried by a Cloudflare edge")
		}
		if network.probes.Load() != 0 {
			t.Fatal("probed edges for a site off Cloudflare")
		}
	})
	t.Run("connection refused", func(t *testing.T) {
		network := newFakeEdges("188.114.96.5")
		network.refused["mangafire.to:443"] = true
		network.serving["188.114.96.1"] = true
		f := network.fallback()
		if _, err := f.DialContext(context.Background(), "tcp", "mangafire.to:443"); !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatalf("err = %v, want the refusal as it was", err)
		}
		if network.lookups.Load() != 0 {
			t.Fatal("searched for an edge after a refusal")
		}
	})
	t.Run("caller gave up", func(t *testing.T) {
		network := newFakeEdges("188.114.96.5")
		network.dead["mangafire.to:443"] = true
		network.serving["188.114.96.1"] = true
		f := network.fallback()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := f.DialContext(ctx, "tcp", "mangafire.to:443"); err == nil {
			t.Fatal("expected the timeout")
		}
		if network.lookups.Load() != 0 {
			t.Fatal("searched for an edge for a caller that had given up")
		}
	})
	t.Run("an address, not a name", func(t *testing.T) {
		network := newFakeEdges()
		network.dead["188.114.96.5:443"] = true
		network.serving["188.114.96.1"] = true
		f := network.fallback()
		if _, err := f.DialContext(context.Background(), "tcp", "188.114.96.5:443"); err == nil {
			t.Fatal("expected the timeout")
		}
		if network.lookups.Load() != 0 {
			t.Fatal("searched for an edge for a bare address")
		}
	})
}

// A site no edge serves keeps its error, and the edges
// are not asked again for every request until edgeSearchBackoff has passed.
func TestEdgeFallbackBacksOffWhenNoEdgeServes(t *testing.T) {
	network := newFakeEdges("104.21.16.1", "104.21.32.1")
	network.dead["asurascans.com:443"] = true
	f := network.fallback()

	for i := 0; i < 3; i++ {
		if _, err := f.DialContext(context.Background(), "tcp", "asurascans.com:443"); err == nil {
			t.Fatal("expected the timeout when no edge serves the site")
		}
	}
	if got := network.probes.Load(); got != int32(len(alternateEdges)) {
		t.Fatalf("probed %d times, want each edge once", got)
	}
	network.advance(edgeSearchBackoff)
	_, _ = f.DialContext(context.Background(), "tcp", "asurascans.com:443")
	if got := network.probes.Load(); got != int32(2*len(alternateEdges)) {
		t.Fatalf("probed %d times after the backoff, want a second round", got)
	}
}

// Every request to a site whose route died fails at once; one search serves
// them all.
func TestEdgeFallbackSearchesOnceForConcurrentDials(t *testing.T) {
	network := newFakeEdges("188.114.96.5")
	network.dead["mangafire.to:443"] = true
	network.serving["188.114.96.1"] = true
	f := network.fallback()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := f.DialContext(context.Background(), "tcp", "mangafire.to:443")
			if err != nil {
				t.Errorf("dial: %v", err)
				return
			}
			_ = conn.Close()
		}()
	}
	wg.Wait()
	if network.probes.Load() != 1 || network.lookups.Load() != 1 {
		t.Fatalf("probes %d, lookups %d; want one search", network.probes.Load(), network.lookups.Load())
	}
}

func TestAllOnCloudflare(t *testing.T) {
	cases := map[string]bool{
		"188.114.96.5":        true,
		"104.21.32.1":         true,
		"172.67.0.1":          true,
		"2a06:98c1:3121::5":   true,
		"93.184.215.14":       false,
		"::ffff:188.114.97.5": true,
	}
	for raw, want := range cases {
		if got := allOnCloudflare([]netip.Addr{netip.MustParseAddr(raw)}); got != want {
			t.Errorf("%s: got %v, want %v", raw, got, want)
		}
	}
	if allOnCloudflare([]netip.Addr{netip.MustParseAddr("188.114.96.5"), netip.MustParseAddr("93.184.215.14")}) {
		t.Error("a name half off Cloudflare must not count as on it")
	}
}
