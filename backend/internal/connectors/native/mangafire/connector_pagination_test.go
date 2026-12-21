package mangafire

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newPagedChaptersServer serves a title with `total` English chapters numbered
// total..1 (newest first), paginated like the live API, behind the fake site's
// token check. It records how many chapter pages were requested.
func newPagedChaptersServer(t *testing.T, hid string, total int) (*fakeSite, func() int) {
	t.Helper()

	var mu sync.Mutex
	pageRequests := 0

	mux := http.NewServeMux()
	mux.HandleFunc(apiRoot+"/titles/"+hid+"/chapters", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		pageRequests++
		mu.Unlock()

		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 {
			limit = 60
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page <= 0 {
			page = 1
		}

		start := (page - 1) * limit // 0-based offset into the descending list
		var items []string
		for i := start; i < start+limit && i < total; i++ {
			number := total - i // descending: page 1 starts at the highest number
			items = append(items, fmt.Sprintf(
				`{"id":"ch%d","number":%d,"language":"en","type":"official","created_at":%d}`,
				number, number, 1_700_000_000+number))
		}
		hasMore := start+limit < total

		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"data":[%s],"meta":{"page":%d,"limit":%d,"has_more":%t,"language":"en"}}`,
			strings.Join(items, ","), page, limit, hasMore)
	})

	return newFakeSite(t, mux), func() int {
		mu.Lock()
		defer mu.Unlock()
		return pageRequests
	}
}

func TestMangaFireResolveChapterPaginates(t *testing.T) {
	const hid = "big"
	server, pageCount := newPagedChaptersServer(t, hid, 250)

	connector := newTestConnector(server.URL)
	sourceURL := "https://mangafire.to/title/" + hid + "-some-title"

	// A chapter on the second page must still be found (the old single-request
	// fetch only saw the first page).
	chapterURL, err := connector.ResolveChapterURL(context.Background(), sourceURL, 10)
	if err != nil {
		t.Fatalf("resolve deep chapter: %v", err)
	}
	if want := "https://mangafire.to/title/" + hid + "-some-title/chapter/ch10"; chapterURL != want {
		t.Fatalf("unexpected chapter url:\n got  %s\n want %s", chapterURL, want)
	}
	if got := pageCount(); got < 2 {
		t.Fatalf("expected to page past the first page, only %d page(s) fetched", got)
	}
}

func TestMangaFireResolveRecentChapterEarlyExits(t *testing.T) {
	const hid = "big"
	server, pageCount := newPagedChaptersServer(t, hid, 250)

	connector := newTestConnector(server.URL)
	sourceURL := "https://mangafire.to/title/" + hid + "-some-title"

	// Chapter 200 sits on the first page (numbers 250..51 at limit 200), so
	// resolution should not request any further pages.
	if _, err := connector.ResolveChapterURL(context.Background(), sourceURL, 200); err != nil {
		t.Fatalf("resolve recent chapter: %v", err)
	}
	if got := pageCount(); got != 1 {
		t.Fatalf("expected a single page request for a recent chapter, got %d", got)
	}
}

// TestMangaFireResolveChapterCrossesLanguageStraddle covers the case where a
// chapter number's non-English variant ends one page and its English variant
// begins the next. The resolver must keep paging until it is past the target
// number so pickChapterEntry can still prefer the English entry.
func TestMangaFireResolveChapterCrossesLanguageStraddle(t *testing.T) {
	const hid = "strad"

	// Ordered newest-first: 250..52 (en), then chapter 51 as [es, en], then 50..1 (en).
	type entry struct {
		number int
		lang   string
		id     string
	}
	var entries []entry
	for n := 250; n >= 52; n-- {
		entries = append(entries, entry{n, "en", fmt.Sprintf("en%d", n)})
	}
	entries = append(entries, entry{51, "es", "es51"}) // tail of page 1 at limit 200
	entries = append(entries, entry{51, "en", "en51"}) // head of page 2
	for n := 50; n >= 1; n-- {
		entries = append(entries, entry{n, "en", fmt.Sprintf("en%d", n)})
	}

	mux := http.NewServeMux()
	mux.HandleFunc(apiRoot+"/titles/"+hid+"/chapters", func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 {
			limit = 60
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page <= 0 {
			page = 1
		}
		start := (page - 1) * limit
		var items []string
		for i := start; i < start+limit && i < len(entries); i++ {
			e := entries[i]
			items = append(items, fmt.Sprintf(
				`{"id":%q,"number":%d,"language":%q,"type":"official","created_at":%d}`,
				e.id, e.number, e.lang, 1_700_000_000+e.number))
		}
		hasMore := start+limit < len(entries)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"data":[%s],"meta":{"has_more":%t}}`, strings.Join(items, ","), hasMore)
	})
	server := newFakeSite(t, mux)

	connector := newTestConnector(server.URL)
	chapterURL, err := connector.ResolveChapterURL(context.Background(), "https://mangafire.to/title/"+hid+"-x", 51)
	if err != nil {
		t.Fatalf("resolve straddled chapter: %v", err)
	}
	if want := "https://mangafire.to/title/" + hid + "-x/chapter/en51"; chapterURL != want {
		t.Fatalf("expected English variant across page boundary:\n got  %s\n want %s", chapterURL, want)
	}
}

// A token the API rejects is a signing problem — a stale bundle — not a
// Cloudflare rate-limit, and it is named as one. The same token is not sent
// again: the breaker stands the connector down until a refreshed bundle is
// deployed.
func TestMangaFireTokenRejectionIsDistinct(t *testing.T) {
	server := newFakeAPIServer(t)
	server.rejectEvery(tokenInvalid)
	connector := newTestConnector(server.URL)

	err := connector.HealthCheck(context.Background())
	if err == nil {
		t.Fatalf("expected error on token rejection")
	}
	if !strings.Contains(err.Error(), "rejected request token") || !strings.Contains(err.Error(), tokenInvalid) {
		t.Fatalf("expected a distinct token-rejection error naming the code, got: %v", err)
	}

	// The subsequent cooldown must also describe the token problem, not a rate-limit.
	_, err = connector.SearchByTitle(context.Background(), "one piece", 5)
	if err == nil {
		t.Fatalf("expected fail-fast during cooldown")
	}
	if !strings.Contains(err.Error(), "signer token rejected") {
		t.Fatalf("expected cooldown to cite the token problem, got: %v", err)
	}
	if got := server.apiHits.Load(); got != 1 {
		t.Fatalf("the API was asked %d times, want once", got)
	}
}

// When MangaFire ships a build with new keys, tokens signed with the old ones
// answer key_retired, and the connector reads the new ones from the live site
// (keys_test.go). When the site does not give them up — here its home page is
// missing — it says so, names the README, and stands down long enough not to
// try again every poll.
func TestMangaFireRetiredKeysStandDownWhenTheSiteHasNoNewOnes(t *testing.T) {
	server := newFakeAPIServer(t)
	connector := newTestConnector(server.URL)

	if _, err := connector.ResolveByURL(context.Background(), "https://mangafire.to/title/dkw-one-piece"); err != nil {
		t.Fatalf("first resolve: %v", err)
	}
	server.rotate(rotatedKeys)

	err := connector.HealthCheck(context.Background())
	if err == nil || !strings.Contains(err.Error(), tokenRetired) ||
		!strings.Contains(err.Error(), "reading new ones from the live site failed") ||
		!strings.Contains(err.Error(), "signer_bundle.README.md") {
		t.Fatalf("expected an error naming key_retired, the failed renewal and the README, got %v", err)
	}
	if server.hitsOn("/") != 1 {
		t.Fatalf("the home page was asked %d times, want once", server.hitsOn("/"))
	}
	remaining, _ := connector.CooldownRemaining()
	if remaining < 30*time.Minute {
		t.Fatalf("cooldown %v; a stale bundle does not heal in minutes", remaining)
	}
	asked := server.apiHits.Load()
	if _, err := connector.SearchByTitle(context.Background(), "one piece", 5); err == nil {
		t.Fatalf("expected fail-fast during cooldown")
	}
	if server.apiHits.Load() != asked {
		t.Fatalf("the cooldown let a request through")
	}
}

// An expired token is the clock's fault, not the keys': the error says what to
// check, and the cooldown is short.
func TestMangaFireExpiredTokenBlamesTheClock(t *testing.T) {
	server := newFakeAPIServer(t)
	server.rejectEvery(tokenExpired)
	connector := newTestConnector(server.URL)

	err := connector.HealthCheck(context.Background())
	if err == nil || !strings.Contains(err.Error(), "clock") {
		t.Fatalf("expected an error about the clock, got %v", err)
	}
	if remaining, _ := connector.CooldownRemaining(); remaining <= 0 || remaining > 5*time.Minute {
		t.Fatalf("cooldown %v, want a short one", remaining)
	}
}

// The bundle runs once per process however many requests ask for keys, and a
// bundle that fails is not run again for every request — only after
// keysRetryAfter.
func TestKeySourceReadsOnceAndRemembersFailure(t *testing.T) {
	var reads atomic.Int32
	failing := true
	source := &keySource{read: func() (*apiKeys, error) {
		reads.Add(1)
		if failing {
			return nil, errors.New("bundle broke")
		}
		return testKeys, nil
	}}

	for i := 0; i < 3; i++ {
		if _, err := source.get(); err == nil {
			t.Fatalf("expected the failed read to be reported")
		}
	}
	if reads.Load() != 1 {
		t.Fatalf("a failed bundle ran %d times, want once within keysRetryAfter", reads.Load())
	}

	failing = false
	source.failedAt = time.Now().Add(-2 * keysRetryAfter)
	for i := 0; i < 3; i++ {
		if keys, err := source.get(); err != nil || keys != testKeys {
			t.Fatalf("get = %v, %v; want the keys", keys, err)
		}
	}
	if reads.Load() != 2 {
		t.Fatalf("the bundle ran %d times, want twice (the failure, then once for good)", reads.Load())
	}
}

// TestMangaFireCloudflareChallengeIsDistinct verifies a managed-challenge 403 is
// reported as browser verification rather than as a rate-limit a retry would clear.
func TestMangaFireCloudflareChallengeIsDistinct(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cf-Mitigated", "challenge")
		w.Header().Set("Content-Type", "text/html; charset=UTF-8")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<!DOCTYPE html><html><head><title>Just a moment...</title></head></html>`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	connector := newTestConnector(server.URL)

	err := connector.HealthCheck(context.Background())
	if err == nil {
		t.Fatalf("expected error on Cloudflare challenge")
	}
	if !strings.Contains(err.Error(), "Cloudflare browser challenge") {
		t.Fatalf("expected a distinct challenge error, got: %v", err)
	}
	if strings.Contains(err.Error(), "rejected request token") {
		t.Fatalf("challenge must not be reported as a token rejection: %v", err)
	}

	// The cooldown must name the challenge, so an operator is not left waiting
	// out a throttle that was never the problem.
	_, err = connector.SearchByTitle(context.Background(), "one piece", 5)
	if err == nil {
		t.Fatalf("expected fail-fast during cooldown")
	}
	if !strings.Contains(err.Error(), "Cloudflare browser challenge") {
		t.Fatalf("expected cooldown to cite the challenge, got: %v", err)
	}
	if strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("challenge cooldown must not be labelled a rate limit: %v", err)
	}
}

func TestMangaFireRequestsCarryToken(t *testing.T) {
	const hid = "big"
	server, _ := newPagedChaptersServer(t, hid, 30)

	connector := newTestConnector(server.URL)
	sourceURL := "https://mangafire.to/title/" + hid + "-some-title"

	// The fake site rejects any request without a token its keys signed; a
	// successful resolve proves the connector signed the request.
	if _, err := connector.ResolveChapterURL(context.Background(), sourceURL, 5); err != nil {
		t.Fatalf("resolve with token failed (signing not applied?): %v", err)
	}
}
