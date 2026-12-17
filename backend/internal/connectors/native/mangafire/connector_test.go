package mangafire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/gabriel/cross-site-tracker/backend/internal/connectors"
)

// The payloads below mirror the live API's shapes, captured from /api/v2 on
// 2026-12-17: snake_case fields, the hid under "id", string chapter ids,
// {"id","name"} label lists, a {average,count} rating and a links list.
const (
	onePieceSearchRow = `{"id":"dkw","slug":"one-piece","url":"/title/dkw-one-piece","title":"One Piece","type":"manga","status":"releasing","content_rating":"safe","poster":{"small":"https://cdn.example/op@100.jpg","medium":"https://cdn.example/op@280.jpg","large":"https://cdn.example/op.jpg"},"latest_chapter":1188,"chapter_updated_at":1783300000,"year":1997,"rank":3,"rated_avg":9.12}`

	onePieceDetail = `{"data":{"id":"dkw","slug":"one-piece","url":"/title/dkw-one-piece","title":"One Piece","type":"manga","status":"releasing","content_rating":"safe",
		"poster":{"small":"https://cdn.example/op@100.jpg","medium":"https://cdn.example/op@280.jpg","large":"https://cdn.example/op.jpg"},
		"latest_chapter":1188,"chapter_updated_at":1783300000,"year":1997,"rank":3,"rated_avg":9.12,
		"alt_titles":["ワンピース","One Piece. Большой куш","Pirate Legacy"],
		"synopsis_html":"Gol D. Roger was known as the &quot;Pirate King&quot;. <br>\nHis last words sent the world to sea.<br>\n<br>\nThe Great Pirate Era begins.",
		"rating":{"average":9.12,"count":4821},"follows":120000,"languages":["en","ja","fr"],"has_volumes":true,
		"links":[{"site":"mal","name":"MyAnimeList","host":"myanimelist.net","url":"https://myanimelist.net/manga/13/"}],"mal_id":"13","anilist_id":"30013",
		"genres":[{"id":1,"name":"Action"},{"id":2,"name":"Adventure"},{"id":5,"name":"Comedy"}],
		"themes":[{"id":31,"name":"Pirates"},{"id":32,"name":"Super Power"}],
		"demographics":[{"id":40,"name":"Shounen"}],
		"formats":[{"id":9,"name":"Long Strip"}],
		"tags":[{"id":3,"name":"pirates"}],
		"authors":[{"id":7,"name":"ODA Eiichiro"}],
		"artists":[{"id":8,"name":"Oda Eiichiro"}]}}`

	// Every language, regardless of the `language` param: the API ignores
	// params it does not recognise, so the connector's own filter has to be
	// what keeps other languages out.
	onePieceChapters = `{"data":[
		{"id":"8k0018z","number":1188,"name":"raw","volume":null,"language":"ja","type":"official","created_at":1783300000,"updated_at":1783300000},
		{"id":"75ll77z","number":1187,"name":"The Cause","volume":null,"language":"en","type":"unofficial","created_at":1783047602,"updated_at":1783047602},
		{"id":"74p244z","number":1186,"name":"Encore une fois","volume":null,"language":"fr","type":"unofficial","created_at":1782659714,"updated_at":1782659714},
		{"id":"746o702","number":1186,"name":"One More Time","volume":null,"language":"en","type":"official","created_at":1782777604,"updated_at":1782777604}
	],"meta":{"page":1,"limit":200,"has_more":false,"language":"en"}}`
)

func newFakeAPIServer(t *testing.T) *fakeSite {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc(apiRoot+"/titles", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("keyword") {
		case "", "one", "piece":
			_, _ = w.Write([]byte(`{"data":[` + onePieceSearchRow + `,
				{"id":"oo4","slug":"one-punch-man","url":"/title/oo4-one-punch-man","title":"One-Punch Man","poster":{"medium":"https://cdn.example/opm@280.jpg"},"latest_chapter":264,"chapter_updated_at":1780000000}
			],"meta":{"page":1,"limit":10,"has_more":false}}`))
		default:
			_, _ = w.Write([]byte(`{"data":[],"meta":{"page":1,"limit":10,"has_more":false}}`))
		}
	})
	mux.HandleFunc(apiRoot+"/titles/dkw", jsonHandler(onePieceDetail))
	mux.HandleFunc(apiRoot+"/titles/dkw/chapters", jsonHandler(onePieceChapters))

	return newFakeSite(t, mux)
}

// The Japanese raws lead the English release, which is the shape that made
// MangaFire report an unreadable chapter number (Reiwa no Dara-san: 57.5 in
// Japanese against 54 in English). The title payload advertises the Japanese
// number and the English listing the real one; the connector must report the
// latter, and date it from the English upload rather than the raw's.
func TestMangaFireReportsEnglishChapterNotSiteWideLatest(t *testing.T) {
	server := newFakeAPIServer(t)
	connector := newTestConnector(server.URL)

	resolved, err := connector.ResolveByURL(context.Background(), "https://mangafire.to/title/dkw-one-piece")
	if err != nil {
		t.Fatalf("resolve failed: %v", err)
	}
	if resolved.LatestChapter == nil {
		t.Fatalf("expected a latest chapter")
	}
	if *resolved.LatestChapter == 1188 {
		t.Fatalf("reported the Japanese chapter 1188 instead of the English one")
	}
	if *resolved.LatestChapter != 1187 {
		t.Fatalf("expected latest English chapter 1187, got %v", *resolved.LatestChapter)
	}
	if resolved.LastUpdatedAt == nil || !resolved.LastUpdatedAt.Equal(time.Unix(1783047602, 0).UTC()) {
		t.Fatalf("expected the English upload date, got %v", resolved.LastUpdatedAt)
	}
}

// A title MangaFire carries only in other languages has no chapter this reader
// can open, so the connector reports none rather than the foreign number — the
// poller then leaves the tracker's stored progress alone.
func TestMangaFireReportsNoChapterWhenNoEnglishRelease(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc(apiRoot+"/titles/jpn", jsonHandler(`{"data":{"id":"jpn","slug":"raws-only","title":"Raws Only","latest_chapter":57.5,"chapter_updated_at":1768103689}}`))
	mux.HandleFunc(apiRoot+"/titles/jpn/chapters", jsonHandler(`{"data":[{"id":"a1","number":57.5,"language":"ja","created_at":1768103689}],"meta":{"has_more":false}}`))
	server := newFakeSite(t, mux)

	connector := newTestConnector(server.URL)

	resolved, err := connector.ResolveByURL(context.Background(), "https://mangafire.to/title/jpn-raws-only")
	if err != nil {
		t.Fatalf("resolve failed: %v", err)
	}
	if resolved.LatestChapter != nil {
		t.Fatalf("expected no chapter for a title without an English release, got %v", *resolved.LatestChapter)
	}
	if resolved.LastUpdatedAt != nil {
		t.Fatalf("expected no release date without an English release, got %v", resolved.LastUpdatedAt)
	}
	if resolved.Title != "Raws Only" {
		t.Fatalf("expected the title to still resolve, got %q", resolved.Title)
	}
}

// The English listing's numbers go through the same ValidChapter guard every
// other connector applies: a junk number at the top of the listing is skipped
// for the real latest chapter, and a listing with nothing valid reports no
// chapter rather than a 0.
func TestMangaFireSkipsInvalidChapterNumbers(t *testing.T) {
	cases := []struct {
		name        string
		items       string
		wantChapter float64
		wantRelease int64
		wantNone    bool
	}{
		{
			name: "junk number above the real latest",
			items: `{"id":"c3","number":20240501,"language":"en","created_at":1783300000},
				{"id":"c2","number":54,"language":"en","created_at":1783047602},
				{"id":"c1","number":53,"language":"en","created_at":1782659714}`,
			wantChapter: 54,
			wantRelease: 1783047602,
		},
		{
			name:     "only a prologue numbered 0",
			items:    `{"id":"c1","number":0,"language":"en","created_at":1782659714}`,
			wantNone: true,
		},
		{
			name:     "a oneshot without a number",
			items:    `{"id":"c1","number":null,"language":"en","created_at":1782659714}`,
			wantNone: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc(apiRoot+"/titles/dkw", jsonHandler(`{"data":{"id":"dkw","slug":"one-piece","title":"One Piece"}}`))
			mux.HandleFunc(apiRoot+"/titles/dkw/chapters", jsonHandler(`{"data":[`+tc.items+`],"meta":{"has_more":false}}`))
			server := newFakeSite(t, mux)

			connector := newTestConnector(server.URL)
			resolved, err := connector.ResolveByURL(context.Background(), "https://mangafire.to/title/dkw-one-piece")
			if err != nil {
				t.Fatalf("resolve failed: %v", err)
			}
			if tc.wantNone {
				if resolved.LatestChapter != nil || resolved.LastUpdatedAt != nil {
					t.Fatalf("expected no chapter, got %v at %v", resolved.LatestChapter, resolved.LastUpdatedAt)
				}
				return
			}
			if resolved.LatestChapter == nil || *resolved.LatestChapter != tc.wantChapter {
				t.Fatalf("latest chapter = %v, want %v", resolved.LatestChapter, tc.wantChapter)
			}
			if resolved.LastUpdatedAt == nil || !resolved.LastUpdatedAt.Equal(time.Unix(tc.wantRelease, 0).UTC()) {
				t.Fatalf("release date = %v, want the upload of chapter %v", resolved.LastUpdatedAt, tc.wantChapter)
			}
		})
	}
}

// The chapter listing is now what the reported number rests on, so a failure to
// read it has to surface as a failed poll rather than as "no chapters" — which
// the poller would take at face value.
func TestMangaFireChapterFetchFailureIsAnError(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc(apiRoot+"/titles/dkw", jsonHandler(`{"data":{"id":"dkw","slug":"one-piece","title":"One Piece","latest_chapter":1187}}`))
	mux.HandleFunc(apiRoot+"/titles/dkw/chapters", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	server := newFakeSite(t, mux)

	connector := newTestConnector(server.URL)

	if _, err := connector.ResolveByURL(context.Background(), "https://mangafire.to/title/dkw-one-piece"); err == nil {
		t.Fatalf("expected an unreadable chapter listing to fail the resolve")
	}
}

// A title the API does not know answers 404 in plain JSON, unsealed; the
// resolve reports it as not found, which the poller tells apart from an outage.
func TestMangaFireUnknownTitleIsNotFound(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc(apiRoot+"/titles/x1zpv", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Title not found."}`))
	})
	server := newFakeSite(t, mux)

	_, err := newTestConnector(server.URL).ResolveByURL(context.Background(), "https://mangafire.to/title/x1zpv")
	if !connectors.IsNotFound(err) {
		t.Fatalf("expected a not-found error, got %v", err)
	}
}

func TestMangaFireConnector(t *testing.T) {
	server := newFakeAPIServer(t)
	connector := newTestConnector(server.URL)

	if err := connector.HealthCheck(context.Background()); err != nil {
		t.Fatalf("health check failed: %v", err)
	}

	resolved, err := connector.ResolveByURL(context.Background(), "https://mangafire.to/title/dkw-one-piece")
	if err != nil {
		t.Fatalf("resolve failed: %v", err)
	}
	if resolved.SourceItemID != "dkw-one-piece" {
		t.Fatalf("expected source item id dkw-one-piece, got %s", resolved.SourceItemID)
	}
	if resolved.Title != "One Piece" {
		t.Fatalf("expected title One Piece, got %s", resolved.Title)
	}
	if resolved.URL != "https://mangafire.to/title/dkw-one-piece" {
		t.Fatalf("unexpected canonical url: %s", resolved.URL)
	}
	if resolved.LatestChapter == nil || *resolved.LatestChapter != 1187 {
		t.Fatalf("expected latest chapter 1187, got %v", resolved.LatestChapter)
	}
	if resolved.CoverImageURL != "https://cdn.example/op.jpg" {
		t.Fatalf("unexpected cover image: %s", resolved.CoverImageURL)
	}
	if resolved.LastUpdatedAt == nil {
		t.Fatalf("expected release date from chapters endpoint")
	}
	expectedReleaseAt := time.Unix(1783047602, 0).UTC()
	if !resolved.LastUpdatedAt.Equal(expectedReleaseAt) {
		t.Fatalf("expected release date %s, got %s", expectedReleaseAt.Format(time.RFC3339), resolved.LastUpdatedAt.Format(time.RFC3339))
	}

	foundAlias := false
	for _, related := range resolved.RelatedTitles {
		if related == resolved.Title {
			t.Fatalf("did not expect primary title in related titles: %q", related)
		}
		if related == "Pirate Legacy" {
			foundAlias = true
		}
		if related == "ワンピース" {
			t.Fatalf("did not expect non-English alt title in related titles")
		}
	}
	if !foundAlias {
		t.Fatalf("expected related titles to include English alias, got %v", resolved.RelatedTitles)
	}
}

func TestMangaFireConnectorResolvesLegacyMangaURL(t *testing.T) {
	server := newFakeAPIServer(t)
	connector := newTestConnector(server.URL)

	resolved, err := connector.ResolveByURL(context.Background(), "https://mangafire.to/manga/one-piecee.dkw")
	if err != nil {
		t.Fatalf("resolve legacy url failed: %v", err)
	}
	if resolved.SourceItemID != "dkw-one-piece" {
		t.Fatalf("expected canonical source item id dkw-one-piece, got %s", resolved.SourceItemID)
	}
	if resolved.URL != "https://mangafire.to/title/dkw-one-piece" {
		t.Fatalf("expected legacy url to migrate to /title form, got %s", resolved.URL)
	}
}

func TestMangaFireConnectorSearchByTitle(t *testing.T) {
	server := newFakeAPIServer(t)
	connector := newTestConnector(server.URL)

	results, err := connector.SearchByTitle(context.Background(), "one", 10)
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(results))
	}

	for _, item := range results {
		// The search payload's chapter number and date span every language and
		// the endpoint cannot be narrowed to one, so search results carry
		// neither; the form the user submits is filled from ResolveByURL, which
		// reads the English listing.
		if item.LatestChapter != nil {
			t.Fatalf("expected no cross-language chapter number in search results for %s, got %v", item.SourceItemID, *item.LatestChapter)
		}
		if item.LastUpdatedAt != nil {
			t.Fatalf("expected no cross-language release date in search results for %s, got %v", item.SourceItemID, item.LastUpdatedAt)
		}
		// Search rows carry some metadata fields too, but metadata is a
		// resolve-only field: the poller stores it from ResolveByURL.
		if item.Metadata != nil {
			t.Fatalf("expected no metadata in search results for %s, got %+v", item.SourceItemID, item.Metadata)
		}

		switch item.SourceItemID {
		case "dkw-one-piece":
			if item.CoverImageURL != "https://cdn.example/op.jpg" {
				t.Fatalf("unexpected One Piece cover: %s", item.CoverImageURL)
			}
		case "oo4-one-punch-man":
			if item.CoverImageURL != "https://cdn.example/opm@280.jpg" {
				t.Fatalf("expected medium poster fallback, got %s", item.CoverImageURL)
			}
		default:
			t.Fatalf("unexpected search source id: %s", item.SourceItemID)
		}
	}
}

// The listing refuses a limit above 60 with a 422, so a larger search is
// asked for 60.
func TestMangaFireSearchCapsTheLimit(t *testing.T) {
	var limit string
	mux := http.NewServeMux()
	mux.HandleFunc(apiRoot+"/titles", func(w http.ResponseWriter, r *http.Request) {
		limit = r.URL.Query().Get("limit")
		jsonHandler(`{"data":[],"meta":{"has_more":false}}`)(w, r)
	})
	server := newFakeSite(t, mux)

	if _, err := newTestConnector(server.URL).SearchByTitle(context.Background(), "one piece", 500); err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if asked, err := strconv.Atoi(limit); err != nil || asked < 1 || asked > titlesPageLimit {
		t.Fatalf("asked for limit=%q, the listing allows 1..%d", limit, titlesPageLimit)
	}
}

// TestMangaFireSearchDropsUnrelatedResults pins the shared post-filter: the API
// answers "piece" with One-Punch Man as well, which matches neither the title,
// the slug nor an alternate title, so it is not returned.
func TestMangaFireSearchDropsUnrelatedResults(t *testing.T) {
	server := newFakeAPIServer(t)
	connector := newTestConnector(server.URL)

	results, err := connector.SearchByTitle(context.Background(), "piece", 10)
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if len(results) != 1 || results[0].SourceItemID != "dkw-one-piece" {
		t.Fatalf("expected only One Piece to survive the post-filter, got %v", results)
	}
}

func TestMangaFireConnectorResolveChapterURL(t *testing.T) {
	server := newFakeAPIServer(t)
	connector := newTestConnector(server.URL)

	for _, sourceURL := range []string{
		"https://mangafire.to/title/dkw-one-piece",
		"https://mangafire.to/manga/one-piecee.dkw",
	} {
		chapterURL, err := connector.ResolveChapterURL(context.Background(), sourceURL, 1186)
		if err != nil {
			t.Fatalf("resolve chapter url failed for %s: %v", sourceURL, err)
		}
		if chapterURL != "https://mangafire.to/title/dkw-one-piece/chapter/746o702" {
			t.Fatalf("expected english chapter entry to win for %s, got %s", sourceURL, chapterURL)
		}
	}

	if _, err := connector.ResolveChapterURL(context.Background(), "https://mangafire.to/title/dkw-one-piece", 9999); err == nil {
		t.Fatalf("expected error for unknown chapter")
	}
}

// Chapter ids are strings since the relaunch and were numbers before it; both
// decode, and anything else leaves the entry without an id (unlinkable)
// rather than failing the listing.
func TestMangaFireChapterIDDecodesEitherShape(t *testing.T) {
	for raw, want := range map[string]chapterID{
		`"7me59zz"`: "7me59zz",
		`7511775`:   "7511775",
		`null`:      "",
		`{"x":1}`:   "",
	} {
		var entry apiChapter
		if err := json.Unmarshal([]byte(`{"id":`+raw+`,"number":3}`), &entry); err != nil {
			t.Fatalf("%s: the entry must decode, got %v", raw, err)
		}
		if entry.ID != want || entry.Number != 3 {
			t.Fatalf("%s: id %q number %v, want %q and 3", raw, entry.ID, entry.Number, want)
		}
	}
}

func TestParseTitleURL(t *testing.T) {
	connector := NewConnector()

	cases := []struct {
		rawURL   string
		wantHID  string
		wantSlug string
		wantErr  bool
	}{
		{rawURL: "https://mangafire.to/title/dkw-one-piece", wantHID: "dkw", wantSlug: "one-piece"},
		{rawURL: "https://mangafire.to/title/dkw", wantHID: "dkw", wantSlug: ""},
		{rawURL: "https://mangafire.to/manga/one-piecee.dkw", wantHID: "dkw", wantSlug: ""},
		{rawURL: "https://mangafire.to/read/one-piecee.dkw/en/chapter-1", wantHID: "dkw", wantSlug: ""},
		{rawURL: "https://example.com/title/dkw-one-piece", wantErr: true},
		{rawURL: "https://mangafire.to/genre/action", wantErr: true},
		{rawURL: "https://mangafire.to/manga/no-legacy-id", wantErr: true},
	}

	for _, testCase := range cases {
		hid, slug, err := connector.parseTitleURL(testCase.rawURL)
		if testCase.wantErr {
			if err == nil {
				t.Fatalf("expected error for %s", testCase.rawURL)
			}
			continue
		}
		if err != nil {
			t.Fatalf("unexpected error for %s: %v", testCase.rawURL, err)
		}
		if hid != testCase.wantHID || slug != testCase.wantSlug {
			t.Fatalf("parse %s: expected (%s, %s), got (%s, %s)", testCase.rawURL, testCase.wantHID, testCase.wantSlug, hid, slug)
		}
	}
}

// The chapter listing used to be fetched only when the title payload's
// latestChapter changed. That signal cannot see an English release on a title
// whose Japanese raws are further ahead — the site-wide number stays put, and so
// did the cached English one, which is how tracked titles went quiet. Every
// resolve must go back to the listing.
func TestMangaFireRereadsChapterListingOnEveryResolve(t *testing.T) {
	chapterRequests := 0
	latestEnglish := 1187

	mux := http.NewServeMux()
	// Frozen: the Japanese raws lead, so neither field moves when English
	// gains a chapter.
	mux.HandleFunc(apiRoot+"/titles/dkw", jsonHandler(`{"data":{"id":"dkw","slug":"one-piece","title":"One Piece","latest_chapter":1200,"chapter_updated_at":1768103689}}`))
	mux.HandleFunc(apiRoot+"/titles/dkw/chapters", func(w http.ResponseWriter, _ *http.Request) {
		chapterRequests++
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"data":[{"id":"c%d","number":%d,"language":"en","created_at":%d}],"meta":{"has_more":false}}`,
			latestEnglish, latestEnglish, 1783047602+latestEnglish)
	})
	server := newFakeSite(t, mux)

	connector := newTestConnector(server.URL)

	first, err := connector.ResolveByURL(context.Background(), "https://mangafire.to/title/dkw-one-piece")
	if err != nil {
		t.Fatalf("first resolve failed: %v", err)
	}
	if first.LatestChapter == nil || *first.LatestChapter != 1187 {
		t.Fatalf("expected latest English chapter 1187, got %v", first.LatestChapter)
	}

	latestEnglish = 1188

	second, err := connector.ResolveByURL(context.Background(), "https://mangafire.to/title/dkw-one-piece")
	if err != nil {
		t.Fatalf("second resolve failed: %v", err)
	}
	if second.LatestChapter == nil || *second.LatestChapter != 1188 {
		t.Fatalf("new English chapter went unnoticed: got %v, want 1188", second.LatestChapter)
	}
	if second.LastUpdatedAt == nil || !second.LastUpdatedAt.Equal(time.Unix(1783047602+1188, 0).UTC()) {
		t.Fatalf("expected the new chapter's release date, got %v", second.LastUpdatedAt)
	}
	if chapterRequests != 2 {
		t.Fatalf("expected the listing to be re-read on each resolve, got %d requests", chapterRequests)
	}
}

func TestMangaFireConnectorCoolsDownAfterForbidden(t *testing.T) {
	requests := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("Access denied"))
	})

	server := httptest.NewServer(mux)
	defer server.Close()

	connector := newTestConnector(server.URL)

	if err := connector.HealthCheck(context.Background()); err == nil {
		t.Fatalf("expected error on forbidden response")
	}
	if requests != 1 {
		t.Fatalf("expected a single request before cooldown, got %d", requests)
	}

	_, err := connector.SearchByTitle(context.Background(), "one piece", 5)
	if err == nil {
		t.Fatalf("expected fail-fast error while cooling down")
	}
	// The refusal is the same typed error the shared throttle returns for its
	// own open circuit, so the poller classifies the two together.
	var cooling *connectors.SourceCoolingDownError
	if !errors.As(err, &cooling) {
		t.Fatalf("expected a SourceCoolingDownError while cooling down, got %v", err)
	}
	if requests != 1 {
		t.Fatalf("expected no additional requests while cooling down, got %d", requests)
	}
}

// The escalation state machine itself (relapse doubling, success reset,
// relapse-window expiry) is pinned in the shared package the machinery moved
// to: internal/connectors/breaker_test.go.

// TestMangaFireBuildsNoOfflineChapterLink guards the regression that sent every
// chapter link on a MangaFire-served card to the series page. The connector used
// to build /read/{slug}.{hid}/en/chapter-{n} from a stored series URL with no
// network; the site now redirects that path to the series page and drops the
// chapter, and the reader URL that replaced it keys on a chapter id only the
// chapters endpoint knows. Implementing OfflineChapterLinker again would hand
// the resolver's second tier a link that opens the wrong page while claiming
// to be a confirmed chapter — so the absence is the fix, and it is pinned here
// rather than left to be re-added by someone reading the old scheme in git
// history.
func TestMangaFireBuildsNoOfflineChapterLink(t *testing.T) {
	var connector any = NewConnector()

	if _, ok := connector.(connectors.OfflineChapterLinker); ok {
		t.Fatalf("mangafire must not build offline chapter links: the /read/... scheme now redirects to the series page")
	}
}
