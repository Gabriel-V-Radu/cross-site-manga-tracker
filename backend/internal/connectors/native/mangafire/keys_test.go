package mangafire

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const fakeChunkPath = "/build/mf24/assets/polyfill-test0001.js"

// newRotatedSite is a fake MangaFire that has moved on to the keys in the
// vendored signer_bundle.js, and serves that chunk from its home page the way
// the real one does. A connector built by newTestConnector still signs with
// testKeys, so its first request is answered key_retired.
func newRotatedSite(t *testing.T) (*fakeSite, *apiKeys) {
	t.Helper()
	live, err := readAPIKeys()
	if err != nil {
		t.Fatalf("read the vendored bundle's keys: %v", err)
	}
	chunk, err := os.ReadFile(signerBundleSourceFile)
	if err != nil {
		t.Fatalf("read %s: %v", signerBundleSourceFile, err)
	}
	server := newFakeAPIServer(t)
	server.rotate(live)
	server.servePage("/", "text/html; charset=utf-8", []byte(`<!DOCTYPE html><html><head>
<link rel="modulepreload" as="script" href="`+fakeChunkPath+`" />
<script type="module" src="/build/mf24/assets/main-test0001.js"></script>
</head><body><div id="root"></div></body></html>`))
	server.servePage(fakeChunkPath, "text/javascript", chunk)
	return server, live
}

// When MangaFire retires the keys the connector signs with, it reads the new
// ones from the chunk the home page loads, sends the request again, and keeps
// them: nothing stands down, and the chunk is not read again.
func TestMangaFireRenewsRetiredKeysFromTheLiveSite(t *testing.T) {
	server, live := newRotatedSite(t)
	connector := newTestConnector(server.URL)

	resolved, err := connector.ResolveByURL(context.Background(), "https://mangafire.to/title/dkw-one-piece")
	if err != nil {
		t.Fatalf("resolve after a key rotation: %v", err)
	}
	if resolved.Title != "One Piece" {
		t.Fatalf("resolved %q", resolved.Title)
	}
	keys, err := connector.keys.get()
	if err != nil || keys.id != live.id {
		t.Fatalf("keys after renewal = %v, %v; want key %s", keys, err, live.id)
	}
	if remaining, reason := connector.CooldownRemaining(); remaining > 0 {
		t.Fatalf("stood down for %v (%s) after a renewal that worked", remaining, reason)
	}

	if _, err := connector.SearchByTitle(context.Background(), "one piece", 5); err != nil {
		t.Fatalf("search with the renewed keys: %v", err)
	}
	if hits := server.hitsOn(fakeChunkPath); hits != 1 {
		t.Fatalf("the chunk was fetched %d times, want once", hits)
	}
}

// Every request in flight learns of a rotation at once; the chunk is read for
// one of them, and the rest go out again with what it found.
func TestMangaFireRenewsOnceForConcurrentRequests(t *testing.T) {
	server, live := newRotatedSite(t)
	connector := newTestConnector(server.URL)

	var wg sync.WaitGroup
	var failures atomic.Int32
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := connector.HealthCheck(context.Background()); err != nil {
				failures.Add(1)
				t.Errorf("health check: %v", err)
			}
		}()
	}
	wg.Wait()
	if failures.Load() > 0 {
		return
	}
	if hits := server.hitsOn(fakeChunkPath); hits != 1 {
		t.Fatalf("the chunk was fetched %d times, want once", hits)
	}
	if keys, _ := connector.keys.get(); keys.id != live.id {
		t.Fatalf("keys = %s, want %s", keys.id, live.id)
	}
}

// A renewal whose keys the API refuses too is not retried in a loop: the
// connector stands down and says the fresh keys were refused.
func TestMangaFireStandsDownWhenRenewedKeysAreRefused(t *testing.T) {
	server, _ := newRotatedSite(t)
	server.rotate(rotatedKeys) // the chunk on the home page is not what the API wants
	connector := newTestConnector(server.URL)

	err := connector.HealthCheck(context.Background())
	if err == nil || !strings.Contains(err.Error(), "even with the keys just read from the live site") {
		t.Fatalf("expected the refusal of the renewed keys to be named, got %v", err)
	}
	if got := server.apiHits.Load(); got != 2 {
		t.Fatalf("the API was asked %d times, want twice (old keys, then renewed)", got)
	}
	if remaining, _ := connector.CooldownRemaining(); remaining < 30*time.Minute {
		t.Fatalf("cooldown %v; refused fresh keys need a code change, not a retry", remaining)
	}
}

// An expired token is the clock, which no keys cure: nothing is renewed.
func TestMangaFireDoesNotRenewForAnExpiredToken(t *testing.T) {
	server, _ := newRotatedSite(t)
	server.rejectEvery(tokenExpired)
	connector := newTestConnector(server.URL)

	if err := connector.HealthCheck(context.Background()); err == nil {
		t.Fatalf("expected the expired token to be reported")
	}
	if hits := server.hitsOn("/"); hits != 0 {
		t.Fatalf("the home page was fetched %d times for an expired token", hits)
	}
}

func TestKeySourceRenewal(t *testing.T) {
	t.Run("a failure is remembered", func(t *testing.T) {
		source := &keySource{keys: testKeys}
		var fetches atomic.Int32
		broken := func() (*apiKeys, error) { fetches.Add(1); return nil, errors.New("site down") }
		for i := 0; i < 3; i++ {
			if _, err := source.renew(testKeys, broken); err == nil {
				t.Fatal("expected the failed renewal to be reported")
			}
		}
		if fetches.Load() != 1 {
			t.Fatalf("fetched %d times within keysRetryAfter, want once", fetches.Load())
		}
		source.renewFailedAt = time.Now().Add(-2 * keysRetryAfter)
		keys, err := source.renew(testKeys, func() (*apiKeys, error) { return rotatedKeys, nil })
		if err != nil || keys != rotatedKeys {
			t.Fatalf("renew after the pause = %v, %v", keys, err)
		}
		if current, _ := source.get(); current != rotatedKeys {
			t.Fatal("the renewed keys were not kept")
		}
	})

	t.Run("the same keys are no renewal", func(t *testing.T) {
		source := &keySource{keys: testKeys}
		same := mustTestKeys(testKeys.id, 0x11, 0x22)
		if _, err := source.renew(testKeys, func() (*apiKeys, error) { return same, nil }); !errors.Is(err, errSameKeys) {
			t.Fatalf("err = %v, want errSameKeys", err)
		}
	})

	t.Run("a request that lost the race gets the winner's keys", func(t *testing.T) {
		source := &keySource{keys: rotatedKeys}
		keys, err := source.renew(testKeys, func() (*apiKeys, error) {
			t.Fatal("fetched although another renewal had already replaced the keys")
			return nil, nil
		})
		if err != nil || keys != rotatedKeys {
			t.Fatalf("renew = %v, %v; want the keys already installed", keys, err)
		}
	})
}

func TestFindSignerChunk(t *testing.T) {
	// From the live home page on 2026-12-21.
	live := []byte(`<link rel="modulepreload" as="script" href="https://s.mfcdn.nl/build/mf24/assets/rolldown-runtime-mxwmvn0mDilRcmsr.js" /><link rel="modulepreload" as="script" href="https://s.mfcdn.nl/build/mf24/assets/polyfill-mxwmvn0mCoA6Udqi.js" />`)
	cases := []struct {
		name string
		page []byte
		want string
	}{
		{"absolute, on the CDN", live, "https://s.mfcdn.nl/build/mf24/assets/polyfill-mxwmvn0mCoA6Udqi.js"},
		{"relative", []byte(`<script src="/build/mf24/assets/polyfill-AbC_1-2.js"></script>`), "https://mangafire.to/build/mf24/assets/polyfill-AbC_1-2.js"},
		{"scheme-relative", []byte(`<link href='//s.mfcdn.nl/a/polyfill-x.js'>`), "https://s.mfcdn.nl/a/polyfill-x.js"},
	}
	for _, tc := range cases {
		got, err := findSignerChunk(tc.page, "https://mangafire.to/")
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
	if _, err := findSignerChunk([]byte(`<script src="/main.js"></script>`), "https://mangafire.to/"); err == nil {
		t.Error("a page without the chunk must be an error")
	}
}
