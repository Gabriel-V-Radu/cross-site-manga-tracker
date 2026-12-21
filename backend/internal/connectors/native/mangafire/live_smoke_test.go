//go:build live

package mangafire

import (
	"context"
	"testing"
	"time"
)

// Live smoke test against the real site. Run with: go test -tags live -run TestLive -v ./internal/connectors/native/mangafire
func TestLiveMangaFire(t *testing.T) {
	connector := NewConnector()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	if err := connector.HealthCheck(ctx); err != nil {
		t.Fatalf("health check failed: %v", err)
	}

	resolved, err := connector.ResolveByURL(ctx, "https://mangafire.to/manga/one-piecee.dkw")
	if err != nil {
		t.Fatalf("resolve legacy url failed: %v", err)
	}
	// LatestChapter is nil for a title MangaFire carries in no English edition,
	// so it is reported rather than dereferenced.
	if resolved.LatestChapter == nil {
		t.Fatalf("expected a latest English chapter for One Piece, got none")
	}
	t.Logf("resolved legacy: id=%s title=%q url=%s latest=%v cover=%s updated=%v related=%d",
		resolved.SourceItemID, resolved.Title, resolved.URL, *resolved.LatestChapter, resolved.CoverImageURL, resolved.LastUpdatedAt, len(resolved.RelatedTitles))
	if resolved.Metadata == nil || len(resolved.Metadata.Genres) == 0 {
		t.Fatalf("expected series metadata, got %+v", resolved.Metadata)
	}
	t.Logf("metadata: %+v", *resolved.Metadata)

	results, err := connector.SearchByTitle(ctx, "blue lock", 5)
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if len(results) == 0 {
		t.Fatalf("expected search results")
	}
	for _, item := range results {
		t.Logf("search: id=%s title=%q latest=%v updated=%v", item.SourceItemID, item.Title, item.LatestChapter, item.LastUpdatedAt)
	}

	chapterURL, err := connector.ResolveChapterURL(ctx, resolved.URL, 1186)
	if err != nil {
		t.Fatalf("resolve chapter url failed: %v", err)
	}
	t.Logf("chapter url: %s", chapterURL)

	links, err := connector.CrossLinks(ctx, resolved.URL)
	if err != nil {
		t.Fatalf("cross links: %v", err)
	}
	t.Logf("cross links: %v", links)

	updates, err := connector.RecentUpdates(ctx)
	if err != nil {
		t.Fatalf("recent updates: %v", err)
	}
	if len(updates) == 0 {
		t.Fatalf("expected recent updates")
	}
	t.Logf("recent updates: %d rows, first %+v", len(updates), updates[0])
}

// A connector that starts with keys the site does not know must read the
// current ones from the live site and carry on: the whole renewal path — home
// page, chunk, lowering, goja, retry — against the real thing.
func TestLiveMangaFireRenewsStaleKeys(t *testing.T) {
	connector := NewConnector()
	stale := mustTestKeys("old", 0x01, 0x02)
	connector.keys = &keySource{read: func() (*apiKeys, error) { return stale, nil }}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	if err := connector.HealthCheck(ctx); err != nil {
		t.Fatalf("health check with stale keys did not recover: %v", err)
	}
	keys, err := connector.keys.get()
	if err != nil || keys == stale {
		t.Fatalf("keys after renewal = %v, %v; want the live site's", keys, err)
	}
	t.Logf("renewed to key %s", keys.id)
}
