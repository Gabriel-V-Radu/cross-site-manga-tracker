package mangafire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gabriel/cross-site-tracker/backend/internal/connectors"
	"github.com/gabriel/cross-site-tracker/backend/internal/searchutil"
)

// MangaFire is a SPA backed by a JSON API, under /api/v2 since the site's
// relaunch on 2026-12-17 (the /api/titles routes before it now answer 404
// "The route ... could not be found"). Requests are signed and answers sealed;
// see signer.go. Title ids (hids) and slugs survived the relaunch.
//
// Manga pages are /title/{hid}-{slug} (legacy /manga/{slug}.{hid}) and reader
// pages /title/{hid}-{slug}/chapter/{chapterId}, which is the form the site's
// own chapter lists link to; the chapter id is an opaque string since the
// relaunch (it was a number). The router keys on the hid and the chapter id,
// so both slugs are cosmetic.
//
// The legacy /read/... URLs redirect to the series page and drop the chapter
// (verified 2026-09-01). That is why this connector deliberately does not
// implement connectors.OfflineChapterLinker; see ResolveChapterURL.

const (
	canonicalHost    = "mangafire.to"
	canonicalBaseURL = "https://" + canonicalHost

	// apiRoot is where every API path lives.
	apiRoot = "/api/v2"
)

// site is the connector's identity. Its Home is the origin every returned or
// stored URL is built on: deliberately the production host rather than
// baseURL, which is where requests go (a test server in tests), while the URLs
// handed back are stored in trackers and opened by the reader's browser, so
// they must always point at the real site. MangaFire is the reader the user
// prefers among the aggregators, so the reading chain asks it ahead of MangaHub
// (see connectors.ReaderRankPreferred).
var site = connectors.Site{
	SiteKey:   "mangafire",
	SiteName:  "MangaFire",
	SiteHosts: []string{canonicalHost},
	Home:      canonicalBaseURL,
	Rank:      connectors.ReaderRankPreferred,
}

// chapterLanguage is the only language this connector reads. MangaFire hosts a
// title in several languages at once and its title payload describes all of them
// together: `latest_chapter` is the highest number in *any* language, and
// `chapter_updated_at` is when that chapter was uploaded. For a series whose
// Japanese raws run ahead of the English scanlation both fields describe a
// release the English reader cannot read — Reiwa no Dara-san reported chapter
// 57.5 from a Japanese batch six months old while English stood at 54 and had
// updated that day — and neither field moves when a new English chapter lands,
// so such a title looks permanently stalled. The chapter listing is the only
// endpoint that can be scoped to a language, so every chapter number and release
// date this connector reports is derived from it.
const chapterLanguage = "en"

// titlesPageLimit is the most titles one listing page may ask for (more is a
// 422 since the relaunch).
const titlesPageLimit = 60

// Connector reads MangaFire through its signed JSON API. The embedded Site
// supplies Key, Name, Kind, the SiteInfo methods and the URL helpers; baseURL
// is where requests go (the live site, or a test server).
type Connector struct {
	connectors.Site
	baseURL    string
	httpClient *http.Client

	// keys are the API keys: the vendored bundle's at first, the live site's
	// once MangaFire retires those (see signer.go and keys.go).
	keys *keySource

	// breaker classifies outages the shared per-host throttle cannot see
	// (Cloudflare challenges, token rejections) and escalates its cooldown on
	// every relapse. Request pacing lives in the shared throttle: mangafire.to
	// carries a widened host gap there, so the connector no longer paces on
	// top of it.
	breaker *connectors.EscalatingBreaker

	// details keeps each title's detail record (by hid) for a day: it carries
	// the title, cover and metadata, none of which moves between polls, while
	// the English chapter listing — fetched on every resolve — is what does.
	// Caching it halves this site's requests per poll.
	details *connectors.RecordCache[apiTitleDetail]
}

func NewConnector() *Connector {
	return &Connector{
		Site:       site,
		baseURL:    canonicalBaseURL,
		httpClient: connectors.NewThrottledClient(),
		keys:       bundleKeys,
		breaker:    connectors.NewEscalatingBreaker(cooldownRelapseWindow, maxCooldown),
		details:    connectors.NewRecordCache[apiTitleDetail](connectors.SeriesRecordTTL),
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
		baseURL:    strings.TrimRight(baseURL, "/"),
		httpClient: client,
		keys:       bundleKeys,
		breaker:    connectors.NewEscalatingBreaker(cooldownRelapseWindow, maxCooldown),
		details:    connectors.NewRecordCache[apiTitleDetail](connectors.SeriesRecordTTL),
	}
}

type apiPoster struct {
	Small  string `json:"small"`
	Medium string `json:"medium"`
	Large  string `json:"large"`
}

// apiTitle is a title as the listing and the detail record both carry it.
type apiTitle struct {
	HID       string     `json:"id"`
	Slug      string     `json:"slug"`
	Title     string     `json:"title"`
	Poster    *apiPoster `json:"poster"`
	AltTitles []string   `json:"alt_titles"`

	// LatestChapter describes every language at once (see chapterLanguage),
	// so a resolve never reports it; only the latest-updates feed reads it, as
	// the hint a feed row is. Its companion chapter_updated_at is left
	// unmapped for the same reason.
	LatestChapter *float64 `json:"latest_chapter"`
}

type apiTitlesResponse struct {
	Data []apiTitle `json:"data"`
}

type apiTitleDetailResponse struct {
	Data apiTitleDetail `json:"data"`
}

type apiChapter struct {
	ID        chapterID `json:"id"`
	Number    float64   `json:"number"`
	Language  string    `json:"language"`
	CreatedAt int64     `json:"created_at"`
}

// chapterID is a chapter's id in the reader URL: an opaque string since the
// relaunch ("7me59zz"), a number before it. Either decodes.
type chapterID string

func (id *chapterID) UnmarshalJSON(data []byte) error {
	var text string
	if json.Unmarshal(data, &text) == nil {
		*id = chapterID(strings.TrimSpace(text))
		return nil
	}
	var number json.Number
	if json.Unmarshal(data, &number) == nil {
		*id = chapterID(number.String())
		return nil
	}
	*id = ""
	return nil
}

type apiMeta struct {
	Page    int  `json:"page"`
	Limit   int  `json:"limit"`
	HasMore bool `json:"has_more"`
}

type apiChaptersResponse struct {
	Data []apiChapter `json:"data"`
	Meta apiMeta      `json:"meta"`
}

func (c *Connector) HealthCheck(ctx context.Context) error {
	params := url.Values{}
	params.Set("limit", "1")
	var response apiTitlesResponse
	return c.fetchAPI(ctx, apiRoot+"/titles", params, &response)
}

func (c *Connector) ResolveByURL(ctx context.Context, rawURL string) (*connectors.MangaResult, error) {
	hid, _, err := c.parseTitleURL(rawURL)
	if err != nil {
		return nil, err
	}

	detail, cached, err := c.titleDetail(ctx, hid)
	if err != nil {
		return nil, fmt.Errorf("fetch manga detail: %w", err)
	}

	latestChapter, latestReleaseAt, err := c.latestEnglishChapter(ctx, detail.HID)
	if cached && connectors.IsNotFound(err) {
		// The cached record may name a title the site has since moved or
		// removed; asking for the record again either heals the hid or
		// reports the title gone.
		c.details.Forget(hid)
		if detail, _, err = c.titleDetail(ctx, hid); err != nil {
			return nil, fmt.Errorf("fetch manga detail: %w", err)
		}
		latestChapter, latestReleaseAt, err = c.latestEnglishChapter(ctx, detail.HID)
	}
	if err != nil {
		return nil, fmt.Errorf("fetch latest %s chapter: %w", chapterLanguage, err)
	}

	result := c.resultFromAPITitle(detail.apiTitle)
	// The detail record already carries the series' type, genres and synopsis,
	// so collecting them costs no request.
	result.Metadata = detail.metadata()

	// The title payload's own chapter number and date span every language, so
	// they are replaced wholesale by the English listing rather than used as a
	// fallback: a title MangaFire carries only in other languages reports no
	// chapter at all, which leaves a tracker's stored progress untouched instead
	// of advancing it to a chapter that was never translated.
	result.LatestChapter = latestChapter
	result.LastUpdatedAt = latestReleaseAt

	return &result, nil
}

// ResolveCoverURL implements connectors.CoverURLResolver: the poster is on the
// title's detail record, so the cover costs no chapters request — and no
// request at all while the record is cached.
func (c *Connector) ResolveCoverURL(ctx context.Context, rawURL string) (string, error) {
	hid, _, err := c.parseTitleURL(rawURL)
	if err != nil {
		return "", err
	}
	detail, _, err := c.titleDetail(ctx, hid)
	if err != nil {
		return "", fmt.Errorf("fetch manga detail: %w", err)
	}
	return posterURL(detail.apiTitle), nil
}

var _ connectors.CrossLinkReader = (*Connector)(nil)

// CrossLinks implements connectors.CrossLinkReader from the title's detail
// record — the one resolves and covers read, cached for a day — so a title the
// poller visited recently answers without a request.
func (c *Connector) CrossLinks(ctx context.Context, rawURL string) (map[string]string, error) {
	hid, _, err := c.parseTitleURL(rawURL)
	if err != nil {
		return nil, err
	}
	detail, _, err := c.titleDetail(ctx, hid)
	if err != nil {
		return nil, fmt.Errorf("fetch manga detail: %w", err)
	}
	return detail.crossLinks(), nil
}

// CrossLinkKeys implements connectors.CrossLinkReader.
func (c *Connector) CrossLinkKeys() []string {
	keys := make([]string, 0, len(crossLinkKeys))
	for _, key := range crossLinkKeys {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func (c *Connector) SearchByTitle(ctx context.Context, title string, limit int) ([]connectors.MangaResult, error) {
	query, err := connectors.PrepareSearch(title, limit)
	if err != nil {
		return nil, err
	}

	params := url.Values{}
	params.Set("keyword", query.Raw)
	params.Set("limit", strconv.Itoa(min(query.Limit, titlesPageLimit)))
	var response apiTitlesResponse
	if err := c.fetchAPI(ctx, apiRoot+"/titles", params, &response); err != nil {
		return nil, fmt.Errorf("search mangafire titles: %w", err)
	}

	results := make([]connectors.MangaResult, 0, len(response.Data))
	for _, item := range response.Data {
		if strings.TrimSpace(item.HID) == "" {
			continue
		}
		result := c.resultFromAPITitle(item)
		if !query.Matches(append([]string{result.Title, item.Slug}, result.RelatedTitles...)...) {
			continue
		}
		results = append(results, result)
		if len(results) >= query.Limit {
			break
		}
	}

	return results, nil
}

func (c *Connector) ResolveChapterURL(ctx context.Context, rawURL string, chapter float64) (string, error) {
	if !connectors.ValidChapter(chapter) {
		return "", fmt.Errorf("invalid chapter")
	}

	hid, slug, err := c.parseTitleURL(rawURL)
	if err != nil {
		return "", err
	}

	// Chapters are paged newest-first, and a number can be uploaded more than
	// once even within one language (an official release beside a scanlation,
	// a second group). All entries sharing a number are contiguous, so we page
	// until one dips *below* the target rather than stopping on the first match
	// that happens to sit at the tail of a page. Recent chapters still resolve
	// in a single page.
	passedTarget := false
	chapters, err := c.fetchChapters(ctx, hid, func(page []apiChapter) bool {
		for i := range page {
			if page[i].Number < chapter {
				passedTarget = true
			}
		}
		return passedTarget
	})
	if err != nil {
		return "", fmt.Errorf("fetch chapters: %w", err)
	}

	match := pickChapterEntry(chapters, chapter)
	if match == nil {
		return "", fmt.Errorf("chapter %s: %w", connectors.FormatChapter(chapter), connectors.ErrChapterNotFound)
	}

	if slug == "" {
		detail, _, detailErr := c.titleDetail(ctx, hid)
		if detailErr != nil {
			return "", fmt.Errorf("fetch manga detail: %w", detailErr)
		}
		slug = detail.Slug
	}

	return c.HomeURL() + "/title/" + titleKey(hid, slug) + "/chapter/" + url.PathEscape(string(match.ID)), nil
}

// Deliberately NOT a connectors.OfflineChapterLinker. Until the SPA rebuild the
// reader URL was derivable from a stored series URL alone
// (/read/{slug}.{hid}/en/chapter-{n}), which let a chapter link be built for a
// reader whose own browser could pass a Cloudflare challenge this server could
// not. That scheme is gone: the site now redirects every /read/... URL to the
// series page and drops the chapter, so a built link silently landed the reader
// on the title — presented, worse, as a confirmed chapter link that badged the
// card and moved its open-to-read button to MangaFire. The current reader URL
// keys on the chapter's id, which only the chapters endpoint knows, so there is
// nothing left to build offline; a chapter here has to be resolved or not
// linked at all.

// parseTitleURL extracts the title hid (and slug when present) from both the
// current /title/{hid}-{slug} URLs and the legacy /manga/{slug}.{hid} and
// /read/{slug}.{hid}/... URLs that existing trackers still have stored.
func (c *Connector) parseTitleURL(rawURL string) (hid string, slug string, err error) {
	parsed, err := c.ParseOwnedURL(rawURL)
	if err != nil {
		return "", "", err
	}

	segments := connectors.PathSegments(parsed)
	if len(segments) < 2 {
		return "", "", fmt.Errorf("mangafire url must include a title id")
	}

	identifier := strings.TrimSpace(segments[1])
	if identifier == "" {
		return "", "", fmt.Errorf("invalid mangafire title id")
	}

	switch segments[0] {
	case "title":
		if dash := strings.IndexRune(identifier, '-'); dash > 0 {
			return identifier[:dash], identifier[dash+1:], nil
		}
		return identifier, "", nil
	case "manga", "read":
		// Legacy slugs differ from the current API slugs, so only the id after
		// the dot is trusted; callers fetch the canonical slug when needed.
		if dot := strings.LastIndexByte(identifier, '.'); dot > 0 && dot < len(identifier)-1 {
			return identifier[dot+1:], "", nil
		}
		return "", "", fmt.Errorf("legacy mangafire url must match /%s/{slug}.{id}", segments[0])
	default:
		return "", "", fmt.Errorf("unsupported mangafire path")
	}
}

// titleDetail returns the title's detail record, from the day-long cache when
// it holds one (reported by the second return) or fetched and cached.
func (c *Connector) titleDetail(ctx context.Context, hid string) (*apiTitleDetail, bool, error) {
	if detail, ok := c.details.Get(hid); ok {
		return &detail, true, nil
	}
	detail, err := c.fetchTitleDetail(ctx, hid)
	if err != nil {
		return nil, false, err
	}
	c.details.Put(hid, *detail)
	return detail, false, nil
}

func (c *Connector) fetchTitleDetail(ctx context.Context, hid string) (*apiTitleDetail, error) {
	path := apiRoot + "/titles/" + url.PathEscape(hid)
	var response apiTitleDetailResponse
	if err := c.fetchAPI(ctx, path, nil, &response); err != nil {
		return nil, err
	}
	if strings.TrimSpace(response.Data.HID) == "" {
		// An empty record is the API's way of saying the hid names no title;
		// typed as a 404 so callers classify it with IsNotFound.
		return nil, fmt.Errorf("mangafire title %q not found: %w", hid, &connectors.HTTPStatusError{StatusCode: http.StatusNotFound, URL: c.baseURL + path})
	}
	return &response.Data, nil
}

// chaptersPageLimit is the API's maximum page size (larger values return 422).
const chaptersPageLimit = 200

// maxChapterPages bounds how deep fetchChapters will page so a caller without
// an early-exit predicate still terminates instead of hammering the API. In
// practice the caller's request deadline is the tighter bound: resolving a
// chapter far below the latest one is best-effort and falls back to the title
// URL if it can't be reached in time.
const maxChapterPages = 60

// fetchChapters walks the paginated chapters endpoint newest-first
// (sort=number, order=desc), accumulating every page. After each page, stop (if
// non-nil) is consulted with the entries that page contributed; returning true
// ends paging early — used to avoid fetching every page of long series when only
// the latest chapter or a specific recent chapter is needed. Paging also stops
// when the API reports no further pages.
//
// Only chapterLanguage entries are returned. The API is asked to filter and the
// answer is checked again here on purpose: it ignores query params it does not
// recognise rather than rejecting them (`lang=en` silently returns every
// language), so were `language` ever renamed the server-side filter alone would
// quietly go back to mixing languages together.
func (c *Connector) fetchChapters(ctx context.Context, hid string, stop func(page []apiChapter) bool) ([]apiChapter, error) {
	path := apiRoot + "/titles/" + url.PathEscape(hid) + "/chapters"
	all := make([]apiChapter, 0, chaptersPageLimit)

	for page := 1; page <= maxChapterPages; page++ {
		params := url.Values{}
		params.Set("sort", "number")
		params.Set("order", "desc")
		params.Set("limit", strconv.Itoa(chaptersPageLimit))
		params.Set("page", strconv.Itoa(page))
		params.Set("language", chapterLanguage)

		var response apiChaptersResponse
		if err := c.fetchAPI(ctx, path, params, &response); err != nil {
			return nil, err
		}

		kept := make([]apiChapter, 0, len(response.Data))
		for _, item := range response.Data {
			if strings.EqualFold(strings.TrimSpace(item.Language), chapterLanguage) {
				kept = append(kept, item)
			}
		}
		all = append(all, kept...)

		if stop != nil && stop(kept) {
			break
		}
		if !response.Meta.HasMore || len(response.Data) == 0 {
			break
		}
	}

	return all, nil
}

// latestEnglishChapter reports the highest English chapter number for a title
// and when it was released. Both come from the chapter listing because the title
// payload can supply neither for a multilingual series (see chapterLanguage).
// A title with no English chapters yields (nil, nil, nil) — absent, not an
// error, and distinct from a fetch that failed.
//
// A number can be uploaded more than once (an official release beside a
// scanlation, a second group); the shared accumulator keeps the first date it
// sees for the winning number rather than the newest upload's, since a
// re-upload is not the release.
func (c *Connector) latestEnglishChapter(ctx context.Context, hid string) (*float64, *time.Time, error) {
	// The listing is newest-first, so the highest number is on the first page.
	chapters, err := c.fetchChapters(ctx, hid, func([]apiChapter) bool { return true })
	if err != nil {
		return nil, nil, err
	}

	var latest connectors.LatestReading
	for _, entry := range chapters {
		// The same guard every other connector applies before the accumulator,
		// which ranks whatever it is given: a 0, a negative or a date-shaped junk
		// number at the top of the listing would otherwise become the reported
		// chapter, and a newly linked tracker has no jump guard to catch it.
		if !connectors.ValidChapter(entry.Number) {
			continue
		}
		var releaseAt *time.Time
		if entry.CreatedAt > 0 {
			createdAt := time.Unix(entry.CreatedAt, 0).UTC()
			releaseAt = &createdAt
		}
		latest.Add(entry.Number, releaseAt)
	}
	chapter, releaseAt := latest.Result()
	return chapter, releaseAt, nil
}

func (c *Connector) resultFromAPITitle(item apiTitle) connectors.MangaResult {
	key := titleKey(item.HID, item.Slug)
	title := strings.TrimSpace(item.Title)
	if title == "" {
		title = connectors.PrettifySlug(item.Slug)
	}

	// LatestChapter and LastUpdatedAt are deliberately left unset: the payload
	// only offers cross-language values (see chapterLanguage). ResolveByURL
	// fills them from the English listing; search results carry no chapter
	// number rather than a number from a language the reader does not follow.
	return connectors.MangaResult{
		SourceKey:     c.Key(),
		SourceItemID:  key,
		Title:         title,
		RelatedTitles: buildRelatedTitles(title, item.Slug, item.AltTitles),
		URL:           c.HomeURL() + "/title/" + key,
		CoverImageURL: posterURL(item),
	}
}

// posterURL picks a title's cover: the large poster, or the medium one when
// the payload lists no large.
func posterURL(item apiTitle) string {
	if item.Poster == nil {
		return ""
	}
	if large := strings.TrimSpace(item.Poster.Large); large != "" {
		return large
	}
	return strings.TrimSpace(item.Poster.Medium)
}

// pickChapterEntry finds a chapter by number. fetchChapters has already narrowed
// its input to chapterLanguage, so any match is one the reader can open; an
// entry without an id could not be linked, so it is passed over.
func pickChapterEntry(chapters []apiChapter, chapter float64) *apiChapter {
	for index := range chapters {
		if chapters[index].ID != "" && connectors.SameChapter(chapters[index].Number, chapter) {
			return &chapters[index]
		}
	}
	return nil
}

func titleKey(hid string, slug string) string {
	hid = strings.TrimSpace(hid)
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return hid
	}
	return hid + "-" + slug
}

// buildRelatedTitles offers the prettified slug alongside the API's alternate
// titles: the slug is often the romanized form a reader searches by.
func buildRelatedTitles(title string, slug string, altTitles []string) []string {
	candidates := make([]string, 0, len(altTitles)+1)
	candidates = append(candidates, connectors.PrettifySlug(slug))
	candidates = append(candidates, altTitles...)
	return searchutil.RelatedTitles(title, candidates)
}

// fetchAPI signs a request to path with params, fetches it and decodes the
// answer into target.
//
// The token is computed over the request URI exactly as sent (path and the
// encoded query, the vrf appended last), and the answer comes back sealed.
//
// Keys the API refuses (key_retired, invalid_token) or answers they cannot
// open mean MangaFire has shipped new keys: the connector reads them from the
// live site (renewKeys) and sends the request once more. Only when that fails,
// or the new keys are refused too, does it stand down; an expired token is
// this machine's clock, which no keys cure, and is not renewed for.
func (c *Connector) fetchAPI(ctx context.Context, path string, params url.Values, target any) error {
	requestURI := path
	if encoded := params.Encode(); encoded != "" {
		requestURI += "?" + encoded
	}
	separator := "?"
	if strings.Contains(requestURI, "?") {
		separator = "&"
	}

	keys, err := c.keys.get()
	if err != nil {
		c.breaker.Trip(staleBundleCooldown, "signer bundle unreadable (see signer_bundle.README.md)")
		return err
	}

	for renewed := false; ; renewed = true {
		endpoint := c.baseURL + requestURI + separator + "vrf=" + url.QueryEscape(keys.token(requestURI, time.Now()))

		body, header, err := c.get(ctx, endpoint, "application/json")
		var rejection *tokenRejectedError
		if errors.As(err, &rejection) {
			var renewErr error
			if !renewed && rejection.keysStale() {
				var fresh *apiKeys
				if fresh, renewErr = c.renewKeys(ctx, keys); renewErr == nil {
					keys = fresh
					continue
				}
			}
			reason, cooldown := rejection.explain(renewed, renewErr)
			c.breaker.Trip(cooldown, reason)
			return fmt.Errorf("mangafire rejected request token (%s): %w", reason, rejection.status)
		}
		if err != nil {
			return err
		}

		plain, err := decodeAnswer(keys, header, body)
		if errors.Is(err, errSealedBody) {
			var renewErr error
			if !renewed {
				var fresh *apiKeys
				if fresh, renewErr = c.renewKeys(ctx, keys); renewErr == nil {
					keys = fresh
					continue
				}
			}
			c.breaker.Trip(staleBundleCooldown, "answers no longer open with the current keys"+renewalOutcome(renewed, renewErr))
		}
		if err != nil {
			return err
		}
		if err := json.Unmarshal(plain, target); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
		return nil
	}
}

// staleBundleCooldown is how long the connector stands down when its keys stop
// working and reading new ones from the live site did not help: that is a
// change in how the site hands out its keys, which needs a code change, and
// the other sources cover the trackers meanwhile.
const staleBundleCooldown = time.Hour

// renewalOutcome finishes a stand-down reason with what the attempt to read
// new keys came to.
func renewalOutcome(renewed bool, renewErr error) string {
	switch {
	case renewed:
		return ", even with the keys just read from the live site (see signer_bundle.README.md)"
	case renewErr != nil:
		return "; reading new ones from the live site failed: " + renewErr.Error() + " (see signer_bundle.README.md)"
	}
	return " (see signer_bundle.README.md)"
}

// decodeAnswer returns a successful answer's JSON: opened when it comes
// sealed (application/octet-stream), as is when it comes as plain JSON.
func decodeAnswer(keys *apiKeys, header http.Header, body []byte) ([]byte, error) {
	mediaType, _, _ := mime.ParseMediaType(header.Get("Content-Type"))
	switch mediaType {
	case "application/octet-stream":
		return keys.open(body)
	case "application/json", "":
		return body, nil
	default:
		return nil, fmt.Errorf("mangafire answered %s where JSON or a sealed payload was expected", mediaType)
	}
}

// Token rejection codes the API sends with a 403.
const (
	tokenMissing = "missing_token"
	tokenInvalid = "invalid_token"
	tokenExpired = "token_expired"
	tokenRetired = "key_retired"
)

// tokenRejectedError is a 403 the API explains as a token problem — not an IP
// block or a Cloudflare challenge — kept apart so fetchAPI can name a stale
// bundle or a wrong clock instead of reporting an outage.
type tokenRejectedError struct {
	code   string
	status *connectors.HTTPStatusError
}

func (e *tokenRejectedError) Error() string {
	return "mangafire rejected the request token (" + e.code + "): " + e.status.Error()
}

func (e *tokenRejectedError) Unwrap() error { return e.status }

// keysStale reports whether new keys might cure the rejection: a retired key
// or a token the keys did not sign right. A missing token is this code's bug
// and an expired one the clock's.
func (e *tokenRejectedError) keysStale() bool {
	return e.code == tokenRetired || e.code == tokenInvalid
}

// explain names the rejection's cause for the breaker, and how long to stand
// down for it, given whether the request already went out with renewed keys
// and why renewing failed if it did.
func (e *tokenRejectedError) explain(renewed bool, renewErr error) (string, time.Duration) {
	switch e.code {
	case tokenExpired:
		return "signer token expired (is this machine's clock off by more than ten minutes?)", 2 * time.Minute
	case tokenRetired:
		return "MangaFire retired the keys (key_retired)" + renewalOutcome(renewed, renewErr), staleBundleCooldown
	}
	return "signer token rejected (" + e.code + ")" + renewalOutcome(renewed, renewErr), staleBundleCooldown
}

// parseTokenRejection reads a 403 body as the API's token error, nil when it
// is something else. The JSON code is preferred; the message is the fallback,
// for an answer that drops the code.
func parseTokenRejection(body []byte, status *connectors.HTTPStatusError) *tokenRejectedError {
	var answer struct {
		Message string `json:"message"`
		Code    string `json:"code"`
	}
	_ = json.Unmarshal(body, &answer)
	code := strings.ToLower(strings.TrimSpace(answer.Code))
	switch code {
	case tokenMissing, tokenInvalid, tokenExpired, tokenRetired:
		return &tokenRejectedError{code: code, status: status}
	}
	message := strings.ToLower(answer.Message)
	if message == "" {
		message = strings.ToLower(string(body))
	}
	switch {
	case strings.Contains(message, "token expired"):
		return &tokenRejectedError{code: tokenExpired, status: status}
	case strings.Contains(message, "missing token"):
		return &tokenRejectedError{code: tokenMissing, status: status}
	case strings.Contains(message, "invalid token"):
		return &tokenRejectedError{code: tokenInvalid, status: status}
	case strings.Contains(message, "out of date"):
		return &tokenRejectedError{code: tokenRetired, status: status}
	}
	return nil
}

// get fetches endpoint and returns the body and headers of a 2xx answer. Any
// other answer is an error, classified on the way: a token rejection comes back
// as a *tokenRejectedError for fetchAPI to judge, a Cloudflare challenge or an
// IP block opens the breaker, and a 429 is retried after a pause.
func (c *Connector) get(ctx context.Context, endpoint string, accept string) ([]byte, http.Header, error) {
	const maxAttempts = 3

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if remaining, reason := c.CooldownRemaining(); remaining > 0 {
			// The same error the shared throttle returns for an open circuit,
			// so callers classify both breakers identically.
			return nil, nil, fmt.Errorf("mangafire %s: %w", reason, &connectors.SourceCoolingDownError{Host: canonicalHost, RetryAfter: remaining})
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, nil, fmt.Errorf("create request: %w", err)
		}

		req.Header.Set("User-Agent", connectors.BrowserUserAgent)
		req.Header.Set("Accept", accept)
		req.Header.Set("Accept-Language", "en-US,en;q=0.9")
		req.Header.Set("Referer", c.baseURL+"/")

		// The response is handled by hand rather than through the shared fetch
		// helpers because the error path needs the response headers and body
		// (Retry-After, Cf-Mitigated, the token-rejection code) to classify
		// what kind of 403 this was.
		res, err := c.httpClient.Do(req)
		if err != nil {
			return nil, nil, fmt.Errorf("request failed: %w", err)
		}

		if res.StatusCode >= 200 && res.StatusCode < 300 {
			rawBody, readErr := connectors.ReadBodyLimited(res.Body, 0)
			res.Body.Close()
			c.breaker.NoteSuccess()
			if readErr != nil {
				return nil, nil, fmt.Errorf("read response body: %w", readErr)
			}
			return rawBody, res.Header, nil
		}

		statusErr := &connectors.HTTPStatusError{StatusCode: res.StatusCode, URL: endpoint}
		retryAfter := res.Header.Get("Retry-After")
		errBody, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		res.Body.Close()

		if res.StatusCode == http.StatusForbidden {
			if rejection := parseTokenRejection(errBody, statusErr); rejection != nil {
				return nil, nil, rejection
			}
			// A managed Cloudflare challenge is a site-wide configuration
			// change, not an IP block that lapses: waiting does not earn access,
			// only MangaFire turning it off does. Back off far longer than the
			// rate-limit cooldown so polling stays quiet, and name it precisely
			// so it is not misread as a throttle that a retry would clear.
			if isCloudflareChallenge(res.Header, errBody) {
				c.breaker.Trip(30*time.Minute, "Cloudflare browser challenge — the site now requires interactive verification")
				return nil, nil, fmt.Errorf("mangafire is behind a Cloudflare browser challenge and cannot be fetched programmatically: %w", statusErr)
			}
			// Otherwise Cloudflare has rate limited the IP ("Access denied");
			// retrying immediately only extends the block, so open the circuit
			// and fail fast until the cooldown expires.
			c.breaker.Trip(5*time.Minute, "rate limited")
			return nil, nil, statusErr
		}

		if res.StatusCode == http.StatusTooManyRequests {
			if attempt < maxAttempts-1 {
				delay := computeRetryDelay(attempt, retryAfter)
				if delay < 2*time.Second {
					delay = 2 * time.Second
				}
				select {
				case <-ctx.Done():
					return nil, nil, ctx.Err()
				case <-time.After(delay):
				}
				continue
			}
			c.breaker.Trip(2*time.Minute, "rate limited")
			return nil, nil, statusErr
		}

		return nil, nil, statusErr
	}

	return nil, nil, &connectors.HTTPStatusError{StatusCode: http.StatusTooManyRequests, URL: endpoint}
}

// cooldownRelapseWindow is how soon after a cooldown expires a new one must
// open to count as the same outage. It has to outlast a full poll interval
// (30 minutes) plus a cycle's runtime, or the streak would reset between the
// cooldown expiring and the poller's next attempt at the site.
const cooldownRelapseWindow = 90 * time.Minute

// maxCooldown caps the escalation. Long enough that a multi-day challenge
// costs a handful of probes per day, short enough that the connector notices
// the site coming back within one sitting.
const maxCooldown = 6 * time.Hour

// CooldownRemaining implements connectors.CooldownReporter.
func (c *Connector) CooldownRemaining() (time.Duration, string) {
	return c.breaker.Remaining()
}

// isCloudflareChallenge reports whether a 403 is Cloudflare's managed-challenge
// interstitial rather than a token rejection or a plain IP block. Cloudflare
// marks these with `Cf-Mitigated: challenge`; the body sniff is a fallback for
// when that header is stripped by an intermediary.
func isCloudflareChallenge(header http.Header, body []byte) bool {
	if strings.EqualFold(strings.TrimSpace(header.Get("Cf-Mitigated")), "challenge") {
		return true
	}
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "just a moment") ||
		strings.Contains(lower, "challenges.cloudflare.com") ||
		strings.Contains(lower, "cf-challenge")
}

func computeRetryDelay(attempt int, retryAfter string) time.Duration {
	if retryAfter != "" {
		if seconds, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err == nil {
			if seconds < 0 {
				seconds = 0
			}
			if seconds > 4 {
				seconds = 4
			}
			return time.Duration(seconds) * time.Second
		}
	}

	switch attempt {
	case 0:
		return 350 * time.Millisecond
	case 1:
		return 800 * time.Millisecond
	default:
		return 1500 * time.Millisecond
	}
}
