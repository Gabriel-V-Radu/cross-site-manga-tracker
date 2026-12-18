package webtoons

import (
	"context"
	"fmt"
	"html"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gabriel/cross-site-tracker/backend/internal/connectors"
)

const (
	canonicalBaseURL = "https://www.webtoons.com"
	// searchLocale scopes the search page to the English site, which is the
	// only catalogue whose episode numbers this app tracks.
	searchLocale = "en"
	// The search page's thumbnails sit on refererBoundImageHost, which refuses
	// a request that does not come from the site (403 without its Referer,
	// checked 2026-12-18), so a hotlinked cover would never load.
	// openImageHost serves the same paths to anyone, and it is the host the
	// episode-list page's og:image already names.
	refererBoundImageHost = "webtoon-phinf.pstatic.net"
	openImageHost         = "swebtoon-phinf.pstatic.net"
	// canvasItemPrefix sets a Canvas title's source item id apart from an
	// Original's: the two catalogues number their titles separately (see
	// titleRef).
	canvasItemPrefix = "canvas-"
	// maxEpisodePageSteps bounds how many pages a chapter-link lookup steps
	// away from its estimated episode-list page; each step is one more paced
	// request, and a gap wider than this is rare enough to give up on.
	maxEpisodePageSteps = 2
	// previewRegistrationLead is how much later than the newest listed episode
	// a finished title's own last-registered stamp must fall for the list to
	// count as a free preview (see freePreviewOnly). On every whole list
	// checked live (2026-11-08) the two agreed within about a day — the row
	// shows the site's display day, the stamp the UTC instant — while a
	// preview's rows are the series' opening episodes, years older than its
	// finale. A week sits far from both.
	previewRegistrationLead = 7 * 24 * time.Hour
)

// site is the connector's identity. The regional, mobile and www sites are all
// subdomains of webtoons.com, which connectors.HostAllowed covers; the
// thumbnail CDN is Naver's shared image host and is deliberately not claimed.
// WEBTOON is a readable site in the default tier.
var site = connectors.Site{
	SiteKey:   "webtoons",
	SiteName:  "WEBTOON",
	SiteHosts: []string{"webtoons.com"},
	Home:      canonicalBaseURL,
	Rank:      connectors.ReaderRankDefault,
}

var (
	canonicalPattern    = regexp.MustCompile(`(?is)<link\s+[^>]*rel=["']canonical["'][^>]*href=["']([^"']+)["']`)
	metaTitlePattern    = regexp.MustCompile(`(?is)<meta\s+[^>]*property=["']og:title["'][^>]*content="([^"]+)"`)
	metaImagePattern    = regexp.MustCompile(`(?is)<meta\s+[^>]*property=["']og:image["'][^>]*content="([^"]+)"`)
	titleHeadingPattern = regexp.MustCompile(`(?is)<h1[^>]*class=["'][^"']*subj[^"']*["'][^>]*>(.*?)</h1>`)
	episodeItemPattern  = regexp.MustCompile(`(?is)<li[^>]*class=["'][^"']*_episodeItem[^"']*["'][^>]*data-episode-no=["'](\d+)["'][^>]*>(.*?)</li>`)
	episodeHrefPattern  = regexp.MustCompile(`(?is)href=["']([^"']*episode_no=\d+[^"']*)["']`)
	episodeDatePattern  = regexp.MustCompile(`(?is)<span[^>]*class=["'][^"']*date[^"']*["'][^>]*>([^<]+)</span>`)

	// The series metadata the episode-list page carries (verified live
	// 2026-11-08). Like the title, the meta values are read from double quotes
	// only, so an apostrophe inside one does not end it.
	metaDescriptionPattern = regexp.MustCompile(`(?is)<meta\s+[^>]*property=["']og:description["'][^>]*content="([^"]*)"`)
	metaAuthorPattern      = regexp.MustCompile(`(?is)<meta\s+[^>]*property=["']com-linewebtoon:webtoon:author["'][^>]*content="([^"]*)"`)
	summaryPattern         = regexp.MustCompile(`(?is)<p[^>]*class=["'][^"']*\bsummary\b[^"']*["'][^>]*>(.*?)</p>`)
	genreHeadingPattern    = regexp.MustCompile(`(?is)<h2[^>]*class=["'][^"']*\bgenre\b[^"']*["'][^>]*>(.*?)</h2>`)
	representGenrePattern  = regexp.MustCompile(`representGenre\s*:\s*['"]([A-Za-z_ ]+)['"]`)
	dayInfoPattern         = regexp.MustCompile(`(?is)<p[^>]*class=["'][^"']*\bday_info\b[^"']*["'][^>]*>(.*?)</p>`)

	// lastEpisodeRegisteredPattern reads when the title's newest episode went
	// up, in epoch milliseconds. The desktop page carries it only as the share
	// script's fbRefresh value; the mobile page names the same number
	// lastEpisodeRegisterYmdt, and on every whole list checked live
	// (2026-11-08) it matched the newest row's release.
	lastEpisodeRegisteredPattern = regexp.MustCompile(`\bfbRefresh\s*:\s*["']?(\d{12,13})["']?`)
	// appOnlyNoticePattern finds the "Read more episodes on the app!" box the
	// page shows above a list the website does not carry in full. Ongoing
	// titles with app-only Fast Pass episodes show it too, so on its own it
	// says nothing about the newest row.
	appOnlyNoticePattern = regexp.MustCompile(`(?i)class=["'][^"']*\bdetail_install_app\b`)

	// The search page lists each hit as a card: a link carrying the series'
	// page, its thumbnail and its title (verified live 2026-12-18). The
	// opening tag's attributes are captured whole, since Originals and Canvas
	// cards spell them in different orders.
	searchCardPattern = regexp.MustCompile(`(?is)<a\s([^>]*\b_card_item\b[^>]*)>(.*?)</a>`)
	cardHrefPattern   = regexp.MustCompile(`(?is)\bhref=["']([^"']+)["']`)
	cardTitlePattern  = regexp.MustCompile(`(?is)<strong[^>]*class=["'][^"']*\btitle\b[^"']*["'][^>]*>(.*?)</strong>`)
	cardImagePattern  = regexp.MustCompile(`(?is)<img\s[^>]*\bsrc=["']([^"']+)["']`)
)

// genreCodeLabels spells out the representGenre codes whose label is not the
// code itself title-cased; the page's genre heading reads "Sci-fi" for "SF".
var genreCodeLabels = map[string]string{
	"SF": "Sci-fi",
}

// Connector reads webtoons.com through its search page and its episode-list
// pages, for Originals and Canvas titles alike. The embedded Site supplies
// Key, Name, Kind, the SiteInfo methods and the URL helpers; baseURL is where
// requests go (the live site, or a test server).
type Connector struct {
	connectors.Site
	baseURL    string
	httpClient *http.Client
}

// titleRef names one series. WEBTOON numbers its Originals and its Canvas
// (self-published) titles separately, and the two ranges overlap: title 8196
// is an Original and also an unrelated Canvas series (checked live
// 2026-12-18). The number alone therefore does not say which page to read: an
// Original's list is /episodeList, a Canvas title's /challenge/episodeList,
// and each answers 404 for the other's titles.
type titleRef struct {
	no     int
	canvas bool
}

// itemID is the ref as a source item id: the bare number for an Original, as
// it always was, and the number behind canvasItemPrefix for a Canvas title, so
// the two never share an id.
func (ref titleRef) itemID() string {
	if ref.canvas {
		return canvasItemPrefix + strconv.Itoa(ref.no)
	}
	return strconv.Itoa(ref.no)
}

// searchCard is one hit as the search page lists it.
type searchCard struct {
	ref   titleRef
	url   string
	title string
	cover string
}

type episodeEntry struct {
	Number  int
	URL     string
	DateRaw string
}

func NewConnector() *Connector {
	return &Connector{
		Site:       site,
		baseURL:    canonicalBaseURL,
		httpClient: connectors.NewThrottledClient(),
	}
}

// NewConnectorWithOptions points the connector at another base URL (a test
// server), optionally claiming other hosts. A nil client gets the shared
// throttled one, so no caller can construct an unpaced connector by accident;
// tests that want to stay unpaced pass their own.
func NewConnectorWithOptions(baseURL string, allowedHost []string, client *http.Client) *Connector {
	if client == nil {
		client = connectors.NewThrottledClient()
	}
	identity := site
	if len(allowedHost) > 0 {
		identity.SiteHosts = allowedHost
	}
	return &Connector{
		Site:       identity,
		baseURL:    strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		httpClient: client,
	}
}

func (c *Connector) HealthCheck(ctx context.Context) error {
	cards, err := c.searchTitles(ctx, "webtoon")
	if err != nil {
		return err
	}
	// The page answers 200 whatever its markup, so a search that reads no card
	// at all is the sign the cards changed shape and every search would come
	// back empty without an error.
	if len(cards) == 0 {
		return fmt.Errorf("webtoons search page listed no titles")
	}
	return nil
}

func (c *Connector) ResolveByURL(ctx context.Context, rawURL string) (*connectors.MangaResult, error) {
	ref, err := c.parseTitleURL(rawURL)
	if err != nil {
		return nil, err
	}
	return c.resolveByRef(ctx, ref)
}

// SearchByTitle reads the site's own search page, which lists the matching
// Originals and then the matching Canvas titles. The search API the site's
// search box suggests from (/search/immediate) covers Originals only, so a
// Canvas series could not be found at all through it.
func (c *Connector) SearchByTitle(ctx context.Context, title string, limit int) ([]connectors.MangaResult, error) {
	query, err := connectors.PrepareSearch(title, limit)
	if err != nil {
		return nil, err
	}

	cards, err := c.searchTitles(ctx, query.Raw)
	if err != nil {
		return nil, err
	}

	seen := make(map[titleRef]struct{}, len(cards))
	results := make([]connectors.MangaResult, 0, min(query.Limit, len(cards)))
	for _, card := range cards {
		// The page also lists titles it matched by author name.
		if !query.Matches(card.title) {
			continue
		}
		if _, ok := seen[card.ref]; ok {
			continue
		}

		result := connectors.MangaResult{
			SourceKey:     c.Key(),
			SourceItemID:  card.ref.itemID(),
			Title:         card.title,
			URL:           card.url,
			CoverImageURL: card.cover,
			SelfPublished: card.ref.canvas,
		}

		// Enrich with latest episode/date to improve tracker auto-fill
		// reliability. The search page carries neither, so each hit costs a
		// series page; the timeout bounds one slow page instead of letting it
		// hold up the whole result set.
		resolveCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
		resolved, resolveErr := c.resolveByRef(resolveCtx, card.ref)
		cancel()
		if resolveErr == nil && resolved != nil {
			if strings.TrimSpace(resolved.Title) != "" {
				result.Title = resolved.Title
			}
			if strings.TrimSpace(resolved.URL) != "" {
				result.URL = resolved.URL
			}
			if strings.TrimSpace(resolved.CoverImageURL) != "" {
				result.CoverImageURL = resolved.CoverImageURL
			}
			result.LatestChapter = resolved.LatestChapter
			result.LastUpdatedAt = resolved.LastUpdatedAt
			// resolved.Metadata is deliberately not copied: search results
			// carry none (see connectors.MangaResult).
		}

		results = append(results, result)
		seen[card.ref] = struct{}{}

		if len(results) >= query.Limit {
			break
		}
	}

	return results, nil
}

func (c *Connector) ResolveChapterURL(ctx context.Context, rawURL string, chapter float64) (string, error) {
	episodeNo, err := parseEpisodeNumber(chapter)
	if err != nil {
		return "", err
	}

	ref, err := c.parseTitleURL(rawURL)
	if err != nil {
		return "", err
	}

	pageOneBody, pageOneURL, err := c.fetchPage(ctx, c.episodeListURL(ref, 1))
	if err != nil {
		return "", err
	}
	pageOneEntries := c.extractEpisodeEntries(pageOneBody)
	if len(pageOneEntries) == 0 {
		return "", fmt.Errorf("webtoons episode list is empty")
	}

	if entry := findEpisodeEntry(pageOneEntries, episodeNo); entry != nil && strings.TrimSpace(entry.URL) != "" {
		return strings.TrimSpace(entry.URL), nil
	}

	// Above the newest row is not carried, and that holds for a finished
	// series showing only its free preview too (freePreviewOnly): the episodes
	// the site sells in its app have no page on the website, and their viewer
	// URLs answer 404, so a link built for one would open nothing.
	latestEpisode := findLatestEpisodeNumber(pageOneEntries)
	if episodeNo > latestEpisode {
		return "", fmt.Errorf("episode %d not found: %w", episodeNo, connectors.ErrChapterNotFound)
	}

	// The page is estimated at ten rows a page with no gap in the numbering,
	// but an episode the site took down (a hiatus notice, say) moves every
	// older one up a row, onto an earlier page than the arithmetic says, and
	// one fetch of the estimate answered "not carried" for an episode one page
	// away. A miss therefore reads which side of the target the fetched page
	// landed on and steps toward it, a couple of pages at most.
	page := ((latestEpisode - episodeNo) / 10) + 1
	for step := 0; step <= maxEpisodePageSteps && page > 1; step++ {
		pageEntries, fetchErr := c.fetchEpisodeListEntries(ctx, c.listPageURL(pageOneURL, ref, page))
		if fetchErr != nil {
			// A page that could not be read says nothing about whether the
			// site carries the episode, so it is not reported as not carried.
			return "", fmt.Errorf("fetch episode list page %d: %w", page, fetchErr)
		}
		if entry := findEpisodeEntry(pageEntries, episodeNo); entry != nil && strings.TrimSpace(entry.URL) != "" {
			return strings.TrimSpace(entry.URL), nil
		}

		lowest, highest, ok := episodeRange(pageEntries)
		if !ok || (episodeNo >= lowest && episodeNo <= highest) {
			// Past the last page, or inside this page's range and still
			// missing: the site skipped that number.
			break
		}
		if episodeNo > highest {
			page--
		} else {
			page++
		}
	}

	return "", fmt.Errorf("episode %d not found: %w", episodeNo, connectors.ErrChapterNotFound)
}

// parseTitleURL checks the URL is this site's and reads which title it names.
func (c *Connector) parseTitleURL(rawURL string) (titleRef, error) {
	parsedURL, err := c.ParseOwnedURL(rawURL)
	if err != nil {
		return titleRef{}, err
	}
	return extractTitleRef(parsedURL)
}

// searchTitles reads the search page's cards, in the page's order: Originals
// first, then Canvas. A page with no card is a search that matched nothing.
func (c *Connector) searchTitles(ctx context.Context, query string) ([]searchCard, error) {
	endpoint := c.baseURL + "/" + searchLocale + "/search?keyword=" + url.QueryEscape(strings.TrimSpace(query))
	body, _, err := c.fetchPage(ctx, endpoint)
	if err != nil {
		return nil, fmt.Errorf("search webtoons titles: %w", err)
	}
	return c.extractSearchCards(body), nil
}

// extractSearchCards reads every card that links to a title on this site. A
// card whose link names no title, or that has no title text, is skipped.
func (c *Connector) extractSearchCards(body string) []searchCard {
	var cards []searchCard
	for _, match := range searchCardPattern.FindAllStringSubmatch(body, -1) {
		href := c.AbsoluteURL(html.UnescapeString(connectors.FirstSubmatch(cardHrefPattern, match[1])))
		parsed, err := c.ParseOwnedURL(href)
		if err != nil {
			continue
		}
		ref, err := extractTitleRef(parsed)
		if err != nil {
			continue
		}
		title := connectors.CleanText(connectors.FirstSubmatch(cardTitlePattern, match[2]))
		if title == "" {
			continue
		}
		cards = append(cards, searchCard{
			ref:   ref,
			url:   href,
			title: title,
			cover: openImageURL(c.AbsoluteURL(html.UnescapeString(connectors.FirstSubmatch(cardImagePattern, match[2])))),
		})
	}
	return cards
}

func (c *Connector) resolveByRef(ctx context.Context, ref titleRef) (*connectors.MangaResult, error) {
	body, finalURL, err := c.fetchPage(ctx, c.episodeListURL(ref, 1))
	if err != nil {
		return nil, err
	}

	// The page states its own canonical URL (the localized, slugged one a
	// reader recognizes), so it wins over the URL the request happened to end
	// on, which in turn beats the bare episodeList form. Either is kept only
	// while it still names this title in the same catalogue: the poller stores
	// the resolved URL over the tracker's, and one that lost its title_no (a
	// redirect to the home page) would fail every later poll and chapter-link
	// lookup, with nothing left to put the right one back.
	canonicalURL := c.titleURLOrEmpty(html.UnescapeString(connectors.FirstSubmatch(canonicalPattern, body)), ref)
	if canonicalURL == "" {
		canonicalURL = c.titleURLOrEmpty(finalURL, ref)
	}
	if canonicalURL == "" {
		canonicalURL = c.canonicalEpisodeListURL(ref)
	}

	// metaTitlePattern (like metaImagePattern) reads the value from double
	// quotes only, so a raw apostrophe does not end the title: search puts
	// this title over the search page's, and a value class that also stopped
	// at ' cut it off there.
	title := strings.TrimSpace(html.UnescapeString(connectors.FirstSubmatch(metaTitlePattern, body)))
	if title == "" {
		title = strings.TrimSpace(html.UnescapeString(connectors.CleanText(connectors.FirstSubmatch(titleHeadingPattern, body))))
	}
	if title == "" {
		title = "WEBTOON " + strconv.Itoa(ref.no)
	}

	coverImageURL := c.AbsoluteURL(strings.TrimSpace(html.UnescapeString(connectors.FirstSubmatch(metaImagePattern, body))))

	// Episode numbers were validated in extractEpisodeEntries.
	var latest connectors.LatestReading
	for _, entry := range c.extractEpisodeEntries(body) {
		latest.Add(float64(entry.Number), parseWebtoonsDate(entry.DateRaw))
	}
	latestChapter, latestUpdatedAt := latest.Result()
	// An episode list with no episode row is not a series with nothing new: a
	// pulled or region-locked title redirects to the site's home page, which
	// answers 200, and a markup change does the same to every title. Taken as
	// a success it would stamp the tracker as checked with no log line and no
	// turn for its other sources. Search does not need the result: it already
	// holds the title, link and cover from the search page.
	if latestChapter == nil {
		return nil, fmt.Errorf("webtoons title %s: %w", ref.itemID(), connectors.ErrNoChaptersListed)
	}
	// A finished series the site now sells in its app lists only its free
	// opening episodes, so the newest row is episode 9 of a 280-episode run.
	// That number is not reported: on a WEBTOON-primary tracker the poller
	// takes its primary's lower number at once (decideChapter), and the
	// preview walked real trackers back by hundreds of episodes. No page the
	// site serves carries the true number — the mobile list, its episodes API
	// and the RSS feed all stop at the same preview, and the sold episodes'
	// viewer pages answer 404 — so the answer is no chapter at all. That
	// leaves the stored chapter alone, hands the turn to the tracker's other
	// sites, and still delivers the title, link and metadata.
	if freePreviewOnly(body, latestUpdatedAt) {
		latestChapter, latestUpdatedAt = nil, nil
	}

	return &connectors.MangaResult{
		SourceKey:     c.Key(),
		SourceItemID:  ref.itemID(),
		Title:         title,
		URL:           canonicalURL,
		CoverImageURL: coverImageURL,
		LatestChapter: latestChapter,
		LastUpdatedAt: latestUpdatedAt,
		Metadata:      pageMetadata(body),
		SelfPublished: ref.canvas,
	}, nil
}

// freePreviewOnly reports whether the episode list is only the free opening of
// a finished series, newestReleaseAt being the newest listed episode's date.
// Only a completed title qualifies: a running one keeps today's reading, its
// newest free episode, even when the site sells the next few in its app. The
// evidence is the page's own stamp of when its last episode went up, falling
// well after the newest row; a page without the stamp, or with an undated
// newest row, falls back to the app-only notice. Holding back the number of a
// finished series costs little, since nothing new is coming, while reporting
// the preview's newest episode walks a tracker backwards.
func freePreviewOnly(body string, newestReleaseAt *time.Time) bool {
	if seriesStatus(connectors.FirstSubmatch(dayInfoPattern, body)) != connectors.SeriesStatusCompleted {
		return false
	}
	if registered := lastEpisodeRegisteredAt(body); registered != nil && newestReleaseAt != nil {
		return registered.Sub(*newestReleaseAt) > previewRegistrationLead
	}
	return appOnlyNoticePattern.MatchString(body)
}

// lastEpisodeRegisteredAt reads the page's stamp of when the title's newest
// episode went up, nil when the page carries none.
func lastEpisodeRegisteredAt(body string) *time.Time {
	millis, err := strconv.ParseInt(connectors.FirstSubmatch(lastEpisodeRegisteredPattern, body), 10, 64)
	if err != nil || millis <= 0 {
		return nil
	}
	registered := time.UnixMilli(millis).UTC()
	return &registered
}

// pageMetadata reads what the episode-list page says about the series, nil
// when it says nothing. No type is reported: WEBTOON is a format, and its
// originals come from Korea, the US, Japan and elsewhere, so the site's own
// classification says nothing about whether a title is a manhwa or a comic.
func pageMetadata(body string) *connectors.SeriesMetadata {
	// Left escaped: PlainDescription unescapes after stripping tags, so an
	// escaped "&lt;3" in the synopsis stays text instead of opening a tag.
	description := connectors.FirstSubmatch(metaDescriptionPattern, body)
	if strings.TrimSpace(description) == "" {
		description = connectors.FirstSubmatch(summaryPattern, body)
	}

	// The genre heading is the site's display label ("Sci-fi"); the script's
	// representGenre code ("SF") is the fallback when the heading is missing.
	var genres []string
	if heading := connectors.CleanText(connectors.FirstSubmatch(genreHeadingPattern, body)); heading != "" {
		genres = []string{heading}
	} else if code := connectors.FirstSubmatch(representGenrePattern, body); code != "" {
		genres = []string{genreLabelFromCode(code)}
	}

	// The writer and the artist share one value ("honeyskein / damcho") with
	// no role attached, so all of them are reported as authors.
	authors := connectors.CleanLabels(strings.FieldsFunc(connectors.FirstSubmatch(metaAuthorPattern, body), func(r rune) bool {
		return r == '/' || r == ','
	}))

	metadata := &connectors.SeriesMetadata{
		Status:      seriesStatus(connectors.FirstSubmatch(dayInfoPattern, body)),
		Genres:      connectors.CleanLabels(genres),
		Description: connectors.PlainDescription(description),
		Authors:     authors,
	}
	if metadata.Empty() {
		return nil
	}
	return metadata
}

// seriesStatus reads the page's schedule line. A running series shows its
// update day behind an "UP" badge ("UP EVERY THURSDAY"), a finished one a
// completed badge and "COMPLETED". Either is taken only when the other is
// absent; a line showing both, or neither, is left to the generic wording
// match (a hiatus notice) or reported as unknown.
func seriesStatus(dayInfo string) string {
	text := connectors.CleanText(dayInfo)
	finished := strings.Contains(dayInfo, "txt_ico_completed") ||
		connectors.NormalizeSeriesStatus(text) == connectors.SeriesStatusCompleted
	scheduled := strings.Contains(dayInfo, "txt_ico_up") || strings.Contains(strings.ToUpper(text), "EVERY")
	switch {
	case finished && scheduled:
		return ""
	case finished:
		return connectors.SeriesStatusCompleted
	case scheduled:
		return connectors.SeriesStatusOngoing
	}
	return connectors.NormalizeSeriesStatus(text)
}

// genreLabelFromCode turns a representGenre code ("ROMANCE", "SLICE_OF_LIFE")
// into a display label ("Romance", "Slice of life").
func genreLabelFromCode(code string) string {
	key := strings.ToUpper(strings.TrimSpace(code))
	if label, ok := genreCodeLabels[key]; ok {
		return label
	}
	label := strings.ToLower(strings.Join(strings.Fields(strings.ReplaceAll(key, "_", " ")), " "))
	if label == "" {
		return ""
	}
	return strings.ToUpper(label[:1]) + label[1:]
}

// titleURLOrEmpty returns raw, trimmed, when it is a URL on this site that
// names ref, and "" otherwise.
func (c *Connector) titleURLOrEmpty(raw string, ref titleRef) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := c.ParseOwnedURL(trimmed)
	if err != nil {
		return ""
	}
	if named, err := extractTitleRef(parsed); err != nil || named != ref {
		return ""
	}
	return trimmed
}

func (c *Connector) fetchEpisodeListEntries(ctx context.Context, endpoint string) ([]episodeEntry, error) {
	body, _, err := c.fetchPage(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	return c.extractEpisodeEntries(body), nil
}

// listPageURL is where page of the episode list is asked for: the address
// page one finished on, with the page number set. The bare episodeList form
// cannot be paged — the site redirects it to the slugged list and drops the
// page number on the way (verified live 2026-11-08), so every later page
// came back as page one and an episode past it read as not carried. Only an
// address on the host asked, or one the site claims, that still names the
// title is built on; anything else falls back to the bare form.
func (c *Connector) listPageURL(pageOneURL string, ref titleRef, page int) string {
	landed, err := url.Parse(strings.TrimSpace(pageOneURL))
	if err != nil || landed.Host == "" {
		return c.episodeListURL(ref, page)
	}
	requested, err := url.Parse(c.baseURL)
	if err != nil || (!strings.EqualFold(landed.Host, requested.Host) && !c.AllowsHost(landed.Hostname())) {
		return c.episodeListURL(ref, page)
	}
	if named, err := extractTitleRef(landed); err != nil || named != ref {
		return c.episodeListURL(ref, page)
	}

	paged := *landed
	values := paged.Query()
	values.Set("page", strconv.Itoa(page))
	paged.RawQuery = values.Encode()
	paged.Fragment = ""
	return paged.String()
}

// episodeListPath is the series page this connector asks for and, when a page
// carries no canonical link of its own, hands back. Canvas keeps its old name,
// "challenge", in this endpoint's path.
func episodeListPath(ref titleRef, page int) string {
	values := url.Values{}
	values.Set("titleNo", strconv.Itoa(ref.no))
	if page > 1 {
		values.Set("page", strconv.Itoa(page))
	}
	if ref.canvas {
		return "/challenge/episodeList?" + values.Encode()
	}
	return "/episodeList?" + values.Encode()
}

func (c *Connector) episodeListURL(ref titleRef, page int) string {
	return c.baseURL + episodeListPath(ref, page)
}

// canonicalEpisodeListURL is the stored form of a series page: only page one,
// because a stored link is where the reader lands, not where a scrape paged to.
func (c *Connector) canonicalEpisodeListURL(ref titleRef) string {
	return c.HomeURL() + episodeListPath(ref, 1)
}

// fetchPage returns the page body together with the URL the request finished
// on. It cannot use connectors.FetchHTML, which drops that final URL, because
// a resolve falls back to it when the page states no canonical link.
func (c *Connector) fetchPage(ctx context.Context, endpoint string) (string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", "", fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")

	body, finalURL, err := connectors.FetchBytes(c.httpClient, req, 0)
	if err != nil {
		return "", "", err
	}

	return string(body), finalURL, nil
}

// openImageURL moves a thumbnail from the image host that wants the site's
// Referer onto the one that serves the same path to anyone (see
// refererBoundImageHost). Any other URL passes through.
func openImageURL(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(parsed.Hostname(), refererBoundImageHost) {
		return strings.TrimSpace(raw)
	}
	parsed.Host = openImageHost
	return parsed.String()
}

// extractTitleRef reads which title a page URL names: its number, and whether
// the page is in the Canvas section.
func extractTitleRef(parsedURL *url.URL) (titleRef, error) {
	titleNo, err := extractTitleNo(parsedURL)
	if err != nil {
		return titleRef{}, err
	}
	return titleRef{no: titleNo, canvas: isCanvasPath(parsedURL)}, nil
}

// isCanvasPath reports whether a page is in the Canvas section: its first path
// segment, or its second behind a language code, is "canvas" (today's pages,
// /en/canvas/{slug}/list) or "challenge" (Canvas's old name, still the
// episode-list endpoint's, /challenge/episodeList, and older links',
// /en/challenge/{slug}/list). An Original's slug sits third
// (/en/{genre}/{slug}/list), so an Original whose slug is "canvas" does not
// read as one.
func isCanvasPath(parsedURL *url.URL) bool {
	segments := connectors.PathSegments(parsedURL)
	for index := 0; index < len(segments) && index < 2; index++ {
		switch strings.ToLower(segments[index]) {
		case "canvas", "challenge":
			return true
		}
	}
	return false
}

func extractTitleNo(parsedURL *url.URL) (int, error) {
	if parsedURL == nil {
		return 0, fmt.Errorf("invalid webtoons url")
	}

	titleRaw := strings.TrimSpace(parsedURL.Query().Get("title_no"))
	if titleRaw == "" {
		titleRaw = strings.TrimSpace(parsedURL.Query().Get("titleNo"))
	}
	if titleRaw == "" {
		return 0, fmt.Errorf("webtoons url must include title_no or titleNo")
	}

	titleNo, err := strconv.Atoi(titleRaw)
	if err != nil || titleNo <= 0 {
		return 0, fmt.Errorf("invalid webtoons title number")
	}

	return titleNo, nil
}

func parseEpisodeNumber(chapter float64) (int, error) {
	if !connectors.ValidChapter(chapter) {
		return 0, fmt.Errorf("invalid chapter")
	}

	// WEBTOON numbers episodes, never half-chapters, so a fractional tracker
	// value cannot address anything on the site.
	rounded := math.Round(chapter)
	if !connectors.SameChapter(chapter, rounded) {
		return 0, fmt.Errorf("webtoons chapter must be a whole episode number")
	}

	episode := int(rounded)
	if episode <= 0 {
		return 0, fmt.Errorf("invalid chapter")
	}
	return episode, nil
}

func (c *Connector) extractEpisodeEntries(body string) []episodeEntry {
	matches := episodeItemPattern.FindAllStringSubmatch(body, -1)
	if len(matches) == 0 {
		return nil
	}

	entries := make([]episodeEntry, 0, len(matches))
	for _, match := range matches {
		if len(match) < 3 {
			continue
		}

		// The episode number drives the tracker, so a row whose attribute is
		// not a plausible episode (a year, an id) is dropped rather than
		// inflating the latest-episode figure.
		number, err := strconv.Atoi(strings.TrimSpace(match[1]))
		if err != nil || !connectors.ValidChapter(float64(number)) {
			continue
		}

		block := match[2]
		href := strings.TrimSpace(html.UnescapeString(connectors.FirstSubmatch(episodeHrefPattern, block)))
		dateRaw := strings.TrimSpace(html.UnescapeString(connectors.FirstSubmatch(episodeDatePattern, block)))

		entry := episodeEntry{
			Number:  number,
			URL:     c.AbsoluteURL(href),
			DateRaw: dateRaw,
		}
		entries = append(entries, entry)
	}

	return entries
}

func findEpisodeEntry(entries []episodeEntry, episodeNo int) *episodeEntry {
	for index := range entries {
		if entries[index].Number == episodeNo {
			return &entries[index]
		}
	}
	return nil
}

// episodeRange returns the lowest and highest episode number in entries; ok is
// false when there are none.
func episodeRange(entries []episodeEntry) (lowest int, highest int, ok bool) {
	for index, entry := range entries {
		if index == 0 || entry.Number < lowest {
			lowest = entry.Number
		}
		if index == 0 || entry.Number > highest {
			highest = entry.Number
		}
	}
	return lowest, highest, len(entries) > 0
}

func findLatestEpisodeNumber(entries []episodeEntry) int {
	latest := 0
	for _, entry := range entries {
		if entry.Number > latest {
			latest = entry.Number
		}
	}
	return latest
}

// parseWebtoonsDate reads an episode row's date. Only the English site's
// formats are listed: a locale spelled otherwise leaves the release undated
// rather than being guessed into the wrong day.
func parseWebtoonsDate(raw string) *time.Time {
	return connectors.ParseFirstTime(raw,
		"Jan 2, 2006",
		"January 2, 2006",
		"2006-01-02",
	)
}
