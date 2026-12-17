package mangafire

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/gabriel/cross-site-tracker/backend/internal/connectors"
)

// recentTitlesLimit is how many titles one read of the latest-updates listing
// asks for: the most a page may hold since the relaunch (60). Measured
// 2026-12-17, sixty titles reached back about four hours — the feed is read
// every few minutes.
const recentTitlesLimit = titlesPageLimit

var _ connectors.UpdateFeed = (*Connector)(nil)

// RecentUpdates implements connectors.UpdateFeed from the listing behind the
// site's "Recently updated": the same signed titles endpoint search uses,
// ordered by chapter_updated_at (order[chapter_updated_at]=desc, the object
// the site's own browse page sends for sort=chapter_updated_at:desc).
//
// Its rows are hints and nothing more, which is all a feed row is asked to
// be. The chapter number is the title payload's latest_chapter, the highest in
// any language (see chapterLanguage), so for a title whose raws run ahead it
// names a chapter the English reader cannot open, and it does not move when an
// English chapter lands behind it; such a title is left to its other sites'
// feeds and to its ordinary turn here. The row's date, chapter_updated_at,
// belongs to that same cross-language chapter, so it is not passed on.
//
// The site's own request also filters by content rating and excluded genres;
// the listing answers without them.
func (c *Connector) RecentUpdates(ctx context.Context) ([]connectors.SeriesUpdate, error) {
	params := url.Values{}
	params.Set("order[chapter_updated_at]", "desc")
	params.Set("page", "1")
	params.Set("limit", strconv.Itoa(recentTitlesLimit))

	var response apiTitlesResponse
	if err := c.fetchAPI(ctx, apiRoot+"/titles", params, &response); err != nil {
		return nil, fmt.Errorf("fetch mangafire latest updates: %w", err)
	}

	var rows connectors.FeedRows
	for _, item := range response.Data {
		if item.LatestChapter == nil {
			continue
		}
		rows.Add(feedKeyOf(item.HID), *item.LatestChapter, nil, connectors.MaxPlausibleChapter)
	}
	return rows.Result(), nil
}

// FeedKey implements connectors.UpdateFeed: the title's hid, which every URL
// form a tracker may have stored carries (see parseTitleURL).
func (c *Connector) FeedKey(rawURL string) (string, bool) {
	hid, _, err := c.parseTitleURL(rawURL)
	if err != nil {
		return "", false
	}
	return feedKeyOf(hid), true
}

func feedKeyOf(hid string) string {
	return strings.ToLower(strings.TrimSpace(hid))
}
