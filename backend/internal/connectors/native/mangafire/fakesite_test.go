package mangafire

import (
	"bytes"
	"compress/flate"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The fake site stands in for MangaFire after its 2026-12-17 relaunch: the
// API wants a vrf signed with the current keys, and every successful JSON
// answer goes out sealed. Tests write their API handlers in plain JSON;
// newFakeSite does the rest, so they exercise the connector's whole path —
// keys, token, opening — except running MangaFire's bundle, which
// newTestConnector's key source stands in for (the bundle has tests of its own
// in signer_test.go).

var (
	testKeys    = mustTestKeys("tst", 0x11, 0x22)
	rotatedKeys = mustTestKeys("rot", 0x33, 0x44)
)

func mustTestKeys(id string, signByte, openByte byte) *apiKeys {
	keys, err := newAPIKeys(id, bytes.Repeat([]byte{signByte}, apiKeyBytes), bytes.Repeat([]byte{openByte}, apiKeyBytes))
	if err != nil {
		panic(err)
	}
	return keys
}

// newTestConnector points an unpaced connector at a test server, signing with
// testKeys.
func newTestConnector(baseURL string) *Connector {
	connector := NewConnectorWithOptions(baseURL, []string{"mangafire.to"}, &http.Client{Timeout: 5 * time.Second})
	connector.keys = &keySource{read: func() (*apiKeys, error) { return testKeys, nil }}
	return connector
}

type fakeSite struct {
	*httptest.Server

	mu   sync.Mutex
	keys *apiKeys

	apiHits atomic.Int32
	// answer, when set, replaces the token check's verdict: tests use it to
	// make the API reject every token with a given code.
	answer atomic.Pointer[string]

	// pages are the paths outside the API the site answers (the home page and
	// its key chunk, for renewals), and pageHits counts requests per path.
	pages    map[string]fakePage
	pageHits map[string]int
}

type fakePage struct {
	contentType string
	body        []byte
}

// servePage makes the site answer path with body; any other path outside the
// API is a 404.
func (site *fakeSite) servePage(path string, contentType string, body []byte) {
	site.mu.Lock()
	defer site.mu.Unlock()
	site.pages[path] = fakePage{contentType: contentType, body: body}
}

// hitsOn is how many requests path has had.
func (site *fakeSite) hitsOn(path string) int {
	site.mu.Lock()
	defer site.mu.Unlock()
	return site.pageHits[path]
}

func (site *fakeSite) page(path string) (fakePage, bool) {
	site.mu.Lock()
	defer site.mu.Unlock()
	site.pageHits[path]++
	page, ok := site.pages[path]
	return page, ok
}

// rotate makes the API accept only tokens signed with other keys — and answer
// key_retired to the old ones, as MangaFire does after shipping a new build.
func (site *fakeSite) rotate(keys *apiKeys) {
	site.mu.Lock()
	defer site.mu.Unlock()
	site.keys = keys
}

func (site *fakeSite) current() *apiKeys {
	site.mu.Lock()
	defer site.mu.Unlock()
	return site.keys
}

// rejectEvery makes every API request answer 403 with the given token code.
func (site *fakeSite) rejectEvery(code string) {
	site.answer.Store(&code)
}

func newFakeSite(t *testing.T, api http.Handler) *fakeSite {
	t.Helper()
	site := &fakeSite{keys: testKeys, pages: map[string]fakePage{}, pageHits: map[string]int{}}
	site.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, apiRoot+"/") {
			page, ok := site.page(r.URL.Path)
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", page.contentType)
			_, _ = w.Write(page.body)
			return
		}
		site.apiHits.Add(1)
		if code := site.verify(r); code != "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprintf(w, `{"message":"Token problem.","code":%q}`, code)
			return
		}

		recorder := httptest.NewRecorder()
		api.ServeHTTP(recorder, r)
		answer := recorder.Result()
		body := recorder.Body.Bytes()
		if answer.StatusCode < 200 || answer.StatusCode > 299 || !strings.HasPrefix(answer.Header.Get("Content-Type"), "application/json") {
			for name, values := range answer.Header {
				w.Header()[name] = values
			}
			w.WriteHeader(answer.StatusCode)
			_, _ = w.Write(body)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(sealForTest(t, site.current(), body))
	}))
	t.Cleanup(site.Close)
	return site
}

// verify checks a request's vrf the way the API does, returning the 403 code
// it would answer or "" for a good token.
func (site *fakeSite) verify(r *http.Request) string {
	if forced := site.answer.Load(); forced != nil {
		return *forced
	}
	unsigned, token, ok := strings.Cut(r.RequestURI, "vrf=")
	if !ok || token == "" || strings.Contains(token, "&") {
		return tokenMissing
	}
	unsigned = strings.TrimSuffix(strings.TrimSuffix(unsigned, "&"), "?")
	keys := site.current()
	if !strings.HasPrefix(token, keys.id+".") {
		return tokenRetired
	}
	now := time.Now()
	for _, at := range []time.Time{now, now.Add(-tokenStepSeconds * time.Second), now.Add(tokenStepSeconds * time.Second)} {
		if keys.token(unsigned, at) == token {
			return ""
		}
	}
	return tokenInvalid
}

// sealForTest is the API's answer format: raw deflate, then AES-GCM under a
// fresh nonce, the nonce first.
func sealForTest(t *testing.T, keys *apiKeys, plain []byte) []byte {
	t.Helper()
	var compressed bytes.Buffer
	writer, err := flate.NewWriter(&compressed, flate.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = writer.Write(plain)
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, keys.sealed.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	return keys.sealed.Seal(nonce, nonce, compressed.Bytes(), nil)
}

// jsonHandler answers with a fixed JSON body.
func jsonHandler(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}
}
