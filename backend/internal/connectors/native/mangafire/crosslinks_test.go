package mangafire

import (
	"context"
	"net/http"
	"reflect"
	"sync/atomic"
	"testing"
)

// crossLinksServer answers one title record with the given links field and
// counts the requests it takes.
func crossLinksServer(t *testing.T, links string) (*fakeSite, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc(apiRoot+"/titles/jv30n", func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		jsonHandler(`{"data":{"id":"jv30n","slug":"teasing-master-takagi-san-official-colored",
			"title":"Teasing Master Takagi-san (Official Colored)","links":`+links+`,"mal_id":"78537"}}`)(w, r)
	})
	return newFakeSite(t, mux), &requests
}

// The record's links come back under the keys the link scan uses, only for
// the sites something here reads: AniList and MyAnimeList are dropped.
func TestCrossLinksMapsTheRecordsLinks(t *testing.T) {
	want := map[string]string{
		"mangaupdates": "https://mangaupdates.com/series/3kqrqxe/",
		"mangadex":     "https://mangadex.org/title/db0c471e-d88b-4f71-b35a-dc39f1ea8c15/",
		"mangabaka":    "https://mangabaka.org/6957/",
	}
	for name, links := range map[string]string{
		// Since the relaunch: a list, one entry per site.
		"list": `[
			{"site":"mal","name":"MyAnimeList","host":"myanimelist.net","url":"https://myanimelist.net/manga/78537/"},
			{"site":"al","name":"AniList","host":"anilist.co","url":"https://anilist.co/manga/85533/"},
			{"site":"mu","name":"MangaUpdates","host":"mangaupdates.com","url":"https://mangaupdates.com/series/3kqrqxe/"},
			{"site":"md","name":"MangaDex","host":"mangadex.org","url":"https://mangadex.org/title/db0c471e-d88b-4f71-b35a-dc39f1ea8c15/"},
			{"site":"mb","name":"MangaBaka","host":"mangabaka.org","url":"https://mangabaka.org/6957/"}]`,
		// Before it: an object keyed by site.
		"object": `{
			"mal":"https://myanimelist.net/manga/78537/",
			"al":"https://anilist.co/manga/85533/",
			"mu":"https://mangaupdates.com/series/3kqrqxe/",
			"md":"https://mangadex.org/title/db0c471e-d88b-4f71-b35a-dc39f1ea8c15/",
			"mb":"https://mangabaka.org/6957/"}`,
	} {
		t.Run(name, func(t *testing.T) {
			server, requests := crossLinksServer(t, links)
			connector := newTestConnector(server.URL)

			got, err := connector.CrossLinks(context.Background(), "https://mangafire.to/title/jv30n-teasing-master-takagi-san-official-colored")
			if err != nil {
				t.Fatalf("cross links: %v", err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("links = %v, want %v", got, want)
			}

			// The record is the one resolves cache: asking again costs nothing.
			if _, err := connector.CrossLinks(context.Background(), "https://mangafire.to/title/jv30n"); err != nil {
				t.Fatalf("second ask: %v", err)
			}
			if got := requests.Load(); got != 1 {
				t.Fatalf("two asks cost %d requests, want 1 (the cached record)", got)
			}
		})
	}
}

// A title without links, and any odd shape, mean "no links", never a failed
// record.
func TestCrossLinksToleratesOddShapes(t *testing.T) {
	for name, links := range map[string]string{
		"empty array":      `[]`,
		"null":             `null`,
		"not a url":        `[{"site":"md","url":"mangadex db0c471e"},{"site":"mu","url":42},{"site":"mb","url":""},{"site":"md"},"md",7]`,
		"relative and ftp": `[{"site":"md","url":"/title/db0c471e"},{"site":"mu","url":"ftp://mangaupdates.com/series/3kqrqxe"}]`,
		"object not a url": `{"md":"mangadex db0c471e","mu":42,"mb":""}`,
	} {
		t.Run(name, func(t *testing.T) {
			server, _ := crossLinksServer(t, links)
			connector := newTestConnector(server.URL)
			got, err := connector.CrossLinks(context.Background(), "https://mangafire.to/title/jv30n")
			if err != nil {
				t.Fatalf("an odd links field must not fail the record: %v", err)
			}
			if len(got) != 0 {
				t.Fatalf("links = %v, want none", got)
			}
		})
	}
}
