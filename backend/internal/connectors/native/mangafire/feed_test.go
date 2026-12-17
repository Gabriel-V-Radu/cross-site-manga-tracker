package mangafire

import (
	"context"
	"net/http"
	"testing"
)

// The feed is the home page's "Latest Updates" listing: the titles endpoint,
// signed like every other call, ordered by chapter_updated_at, keyed by hid.
func TestMangaFireRecentUpdatesReadsTheLatestUpdatesListing(t *testing.T) {
	var query map[string][]string
	mux := http.NewServeMux()
	mux.HandleFunc(apiRoot+"/titles", func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query()
		jsonHandler(`{"data":[
			{"id":"82wky","slug":"emperors-sword","title":"Emperor's Sword","latest_chapter":132,"chapter_updated_at":1797460000},
			{"id":"DKW","slug":"one-piece","title":"One Piece","latest_chapter":1188.5,"chapter_updated_at":1797450000},
			{"id":"nochap","slug":"announced","title":"Announced","chapter_updated_at":1797440000},
			{"id":"","slug":"broken","latest_chapter":3}
		],"meta":{"page":1,"limit":60,"has_more":true}}`)(w, r)
	})
	server := newFakeSite(t, mux)

	updates, err := newTestConnector(server.URL).RecentUpdates(context.Background())
	if err != nil {
		t.Fatalf("recent updates: %v", err)
	}

	if got := query["order[chapter_updated_at]"]; len(got) != 1 || got[0] != "desc" {
		t.Fatalf("the listing must be asked newest first, got %v", query)
	}
	// The listing refuses more than 60 rows with a 422.
	if got := query["limit"]; len(got) != 1 || got[0] != "60" {
		t.Fatalf("limit = %v, want 60", got)
	}
	if len(query["vrf"]) != 1 || query["vrf"][0] == "" {
		t.Fatalf("the request must be signed, got %v", query)
	}

	byKey := map[string]float64{}
	for _, update := range updates {
		byKey[update.Key] = update.Chapter
		// The row's number and date span every language (Japanese raws lead
		// English), so the date is not passed on as an English release's.
		if update.UpdatedAt != nil {
			t.Fatalf("the listing's date is not an English release's, got %v", update.UpdatedAt)
		}
	}
	if len(byKey) != 2 || byKey["82wky"] != 132 || byKey["dkw"] != 1188.5 {
		t.Fatalf("rows = %v, want 82wky:132 and dkw:1188.5 (a title without a chapter or a hid is no row)", byKey)
	}
}

// Every URL form a tracker may have stored names the same title.
func TestMangaFireFeedKeyIsTheTitleHid(t *testing.T) {
	connector := NewConnector()
	for _, rawURL := range []string{
		"https://mangafire.to/title/dkw-one-piece",
		"https://mangafire.to/title/DKW",
		"https://mangafire.to/manga/one-piecee.dkw",
		"https://mangafire.to/read/one-piecee.dkw/en/chapter-1",
	} {
		key, ok := connector.FeedKey(rawURL)
		if !ok || key != "dkw" {
			t.Fatalf("FeedKey(%q) = %q, %v; want dkw", rawURL, key, ok)
		}
	}
	if _, ok := connector.FeedKey("https://mangadex.org/title/dkw"); ok {
		t.Fatal("another site's URL has no key in this feed")
	}
}
