//go:build live

package connectors

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"
)

// Against the real network: with the addresses a site resolves to made
// unreachable — as the home connection's route to them was on 2026-12-19 —
// both sites the outage took down still load through another Cloudflare edge.
// Run with:
//
//	go test -tags live -run TestLiveEdgeFallback -count=1 -v ./internal/connectors
func TestLiveEdgeFallback(t *testing.T) {
	for _, tc := range []struct{ host string }{
		{"mangafire.to"},
		{"asurascans.com"},
	} {
		t.Run(tc.host, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			own, err := net.DefaultResolver.LookupHost(ctx, tc.host)
			if err != nil {
				t.Fatalf("resolve: %v", err)
			}
			dead := map[string]bool{}
			for _, addr := range own {
				dead[net.JoinHostPort(addr, "443")] = true
			}
			dialer := &net.Dialer{Timeout: 3 * time.Second}
			// The site's own addresses behave as on 2026-12-19: they time out.
			dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
				host, port, _ := net.SplitHostPort(addr)
				if host == tc.host || dead[addr] {
					return nil, &net.OpError{Op: "dial", Net: network, Err: dialTimeoutError{}}
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(host, port))
			}
			f := newEdgeFallback(dial)
			client := &http.Client{Transport: &http.Transport{DialContext: f.DialContext}, Timeout: 45 * time.Second}

			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+tc.host+"/", nil)
			req.Header.Set("User-Agent", BrowserUserAgent)
			res, err := client.Do(req)
			if err != nil {
				t.Fatalf("home page through the fallback: %v", err)
			}
			res.Body.Close()
			edge, _ := f.pinned(tc.host)
			t.Logf("%s answered %d through edge %s", tc.host, res.StatusCode, edge)
			if res.StatusCode != http.StatusOK || edge == "" {
				t.Fatalf("status %d, edge %q", res.StatusCode, edge)
			}
		})
	}
}
