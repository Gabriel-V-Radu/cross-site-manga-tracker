package webtoons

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

	"github.com/gabriel/cross-site-tracker/backend/internal/connectors"
)

// webtoonsOriginalCard is one Originals card of the live search page's markup
// (2026-12-18).
func webtoonsOriginalCard(titleNo int, path string, title string, thumb string) string {
	return fmt.Sprintf(`<li>
	<a href="https://www.webtoons.com/en/%[2]s/list?title_no=%[1]d"
	   class="link _card_item" data-title-no="%[1]d" data-webtoon-type="WEBTOON">
		<div class="image_wrap" data-title-unsuitable-for-children="false" data-title-unsuitable-for-children-skin="harmful_black_skin1">
			<img src="%[4]s" width="192" height="249" alt="">
<div class="badge_area _badge_area">
</div>
		</div>
		<div class="info_text">
			<strong class="title">%[3]s</strong>
			<div class="author">honeyskein / damcho</div>
			<div class="view_count">16M Views</div>
		</div>
	</a>
</li>`, titleNo, path, title, thumb)
}

// webtoonsCanvasCard is one Canvas card of the live search page's markup
// (2026-12-18), which spells the link's attributes in another order.
func webtoonsCanvasCard(titleNo int, slug string, title string, thumb string) string {
	return fmt.Sprintf(`<li>
	<a href="https://www.webtoons.com/en/canvas/%[2]s/list?title_no=%[1]d" class="link _card_item"
	   data-title-no="%[1]d" data-webtoon-type="CHALLENGE">
		<div class="image_wrap" data-title-unsuitable-for-children="true" data-title-unsuitable-for-children-skin="harmful_black_skin1">
			<img src="%[4]s" width="192" height="192" alt="">
<div class="badge_area">
		<span class="badge_up2">UP</span>
</div>
		</div>
		<div class="info_text">
			<strong class="title">%[3]s</strong>
			<div class="author">PeaCh88</div>
			<div class="view_count">3M Views</div>
		</div>
	</a>
</li>`, titleNo, slug, title, thumb)
}

// webtoonsSearchPage lays cards out the way the live search page does: an
// Originals section, then a Canvas one.
func webtoonsSearchPage(originals []string, canvas []string) string {
	return fmt.Sprintf(`<!DOCTYPE html>
<html>
<body>
	<div class="section_header"><div class="section_title_area"><h2 class="section_title">ORIGINALS</h2></div></div>
	<ul class="webtoon_list">%s</ul>
	<div class="section_header"><div class="section_title_area"><h2 class="section_title">CANVAS</h2></div>
		<a href="/en/search/canvas?keyword=x" class="button_view_all _more_area_canvas">View all</a>
	</div>
	<ul class="webtoon_list type_small">%s</ul>
</body>
</html>`, strings.Join(originals, "\n"), strings.Join(canvas, "\n"))
}

// webtoonsEpisode is one entry of the episodes API's list: its episode_no and
// when it went up (zero for an entry the API leaves undated).
type webtoonsEpisode struct {
	no       int
	released time.Time
}

// webtoonsRun is episodes 1 through last, without the ones taken down, a week
// apart and the newest released at newest.
func webtoonsRun(last int, newest time.Time, takenDown ...int) []webtoonsEpisode {
	gone := make(map[int]bool, len(takenDown))
	for _, no := range takenDown {
		gone[no] = true
	}
	var episodes []webtoonsEpisode
	for no := 1; no <= last; no++ {
		if gone[no] {
			continue
		}
		episodes = append(episodes, webtoonsEpisode{no: no, released: newest.AddDate(0, 0, -7*(last-no))})
	}
	return episodes
}

// webtoonsEpisodesJSON is an episodes API answer the way the live one spells
// it (2026-12-18): oldest first, a viewer link relative to the site, and the
// cursor to continue after (0 on the last page). path is the series' page
// path without its leading slash ("en/romance/maybe-meant-to-be").
func webtoonsEpisodesJSON(titleNo int, path string, nextCursor int, episodes []webtoonsEpisode) string {
	items := make([]string, 0, len(episodes))
	for _, episode := range episodes {
		var millis int64
		if !episode.released.IsZero() {
			millis = episode.released.UnixMilli()
		}
		items = append(items, fmt.Sprintf(`{"episodeNo":%[1]d,"thumbnail":"/thumb_%[1]d.jpg","episodeTitle":"Episode %[1]d","viewerLink":"/%[2]s/episode-%[1]d/viewer?title_no=%[3]d\u0026episode_no=%[1]d","exposureDateMillis":%[4]d,"displayUp":false,"hasBgm":false}`,
			episode.no, path, titleNo, millis))
	}
	return fmt.Sprintf(`{"result":{"episodeList":[%s],"nextCursor":%d},"success":true}`, strings.Join(items, ","), nextCursor)
}

// serveEpisodes answers the episodes API for one title with one page.
func serveEpisodes(mux *http.ServeMux, catalogue string, titleNo int, path string, episodes []webtoonsEpisode) {
	mux.HandleFunc(fmt.Sprintf("/api/v1/%s/%d/episodes", catalogue, titleNo), func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(webtoonsEpisodesJSON(titleNo, path, 0, episodes)))
	})
}

func TestWebtoonsConnectorSearchResolveAndChapterURL(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/en/search", func(w http.ResponseWriter, _ *http.Request) {
		// The page also lists titles it matched by an author's name.
		_, _ = w.Write([]byte(webtoonsSearchPage([]string{
			webtoonsOriginalCard(4208, "romance/maybe-meant-to-be", "Maybe Meant to Be", "https://webtoon-phinf.pstatic.net/20251108_267/176254899384398Kaq_JPEG/4208.jpg?type=q90"),
			webtoonsOriginalCard(5000, "romance/damchos-other-series", "Damcho's Other Series", "https://webtoon-phinf.pstatic.net/5000.jpg?type=q90"),
		}, nil)))
	})
	mux.HandleFunc("/episodeList", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("titleNo") != "4208" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`
<!DOCTYPE html>
<html>
<head>
	<link rel="canonical" href="https://www.webtoons.com/en/romance/maybe-meant-to-be/list?title_no=4208" />
	<meta property="og:title" content="Maybe Meant to Be" />
	<meta property="og:type" content="com-linewebtoon:webtoon" />
	<meta property="og:image" content="https://swebtoon-phinf.pstatic.net/20241128_42/173275051448173fPT_JPEG/cover.jpg?type=crop540_540" />
	<meta property="og:description" content="Yuna&rsquo;s blind date turns out to be the boy she couldn&#39;t stand in high school&hellip; and he hasn't changed a bit." />
	<meta property="com-linewebtoon:webtoon:author" content="honeyskein / damcho" />
</head>
<body>
	<div class="detail_header type_white">
		<div class="info">
			<h2 class="genre g_romance">Romance</h2>
			<h1 class="subj">Maybe Meant to Be</h1>
			<div class="author_area">honeyskein , damcho <button type="button" class="ico_info2 _btnAuthorInfo">author info</button></div>
		</div>
	</div>
	<div class="aside detail" id="_asideDetail">
		<p class="day_info"><span class="txt_ico_completed"></span>COMPLETED</p>
		<p class="summary">Yuna&rsquo;s blind date turns out to be the boy she couldn&#39;t stand in high school&hellip; and he hasn't changed a bit.</p>
	</div>
	<ul class="lst_type1">
		<li><p class="genre g_fantasy">Fantasy</p><p class="author">seokyeong / mangnanyong</p></li>
	</ul>
	<script type="text/javascript">
		var options = {
			logParam: {
				titleNo: 4208
				, title: 'Maybe Meant to Be'
				, webtoonType: 'WEBTOON'
				, representGenre: 'ROMANCE'
				, contentLang: 'en'
			},
		};
	</script>
</body>
</html>`))
	})
	// Episode 13 was taken down, so the 125 published episodes run to
	// episode_no 126 and the site shows that newest one as #125.
	serveEpisodes(mux, "webtoon", 4208, "en/romance/maybe-meant-to-be", webtoonsRun(126, time.Date(2026, 2, 18, 15, 0, 0, 0, time.UTC), 13))

	server := httptest.NewServer(mux)
	defer server.Close()

	connector := NewConnectorWithOptions(server.URL, []string{"webtoons.com"}, &http.Client{Timeout: 5 * time.Second})

	if err := connector.HealthCheck(context.Background()); err != nil {
		t.Fatalf("health check failed: %v", err)
	}

	searchResults, err := connector.SearchByTitle(context.Background(), "Meant Maybe to Be", 8)
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if len(searchResults) != 1 {
		t.Fatalf("expected 1 search result, got %d", len(searchResults))
	}
	if searchResults[0].SourceItemID != "4208" {
		t.Fatalf("expected source item id 4208, got %s", searchResults[0].SourceItemID)
	}
	if searchResults[0].Title != "Maybe Meant to Be" {
		t.Fatalf("expected search title Maybe Meant to Be, got %s", searchResults[0].Title)
	}
	expectedSearchURL := "https://www.webtoons.com/en/romance/maybe-meant-to-be/list?title_no=4208"
	if searchResults[0].URL != expectedSearchURL {
		t.Fatalf("expected search url %s, got %s", expectedSearchURL, searchResults[0].URL)
	}
	expectedThumb := "https://swebtoon-phinf.pstatic.net/20241128_42/173275051448173fPT_JPEG/cover.jpg?type=crop540_540"
	if searchResults[0].CoverImageURL != expectedThumb {
		t.Fatalf("expected thumb %s, got %s", expectedThumb, searchResults[0].CoverImageURL)
	}
	if searchResults[0].LatestChapter == nil || *searchResults[0].LatestChapter != 125 {
		t.Fatalf("expected search latest chapter 125, got %v", searchResults[0].LatestChapter)
	}
	if searchResults[0].LastUpdatedAt == nil || searchResults[0].LastUpdatedAt.Format("2006-01-02") != "2026-02-18" {
		t.Fatalf("expected search latest release date 2026-02-18, got %v", searchResults[0].LastUpdatedAt)
	}
	// Search enriches its hits from the same page a resolve reads, but only a
	// resolve reports metadata.
	if searchResults[0].Metadata != nil {
		t.Fatalf("expected no metadata on a search result, got %+v", searchResults[0].Metadata)
	}

	resolved, err := connector.ResolveByURL(context.Background(), "https://www.webtoons.com/en/romance/maybe-meant-to-be/list?title_no=4208")
	if err != nil {
		t.Fatalf("resolve failed: %v", err)
	}
	if resolved.SourceItemID != "4208" {
		t.Fatalf("expected resolved source item id 4208, got %s", resolved.SourceItemID)
	}
	if resolved.Title != "Maybe Meant to Be" {
		t.Fatalf("expected resolved title Maybe Meant to Be, got %s", resolved.Title)
	}
	if resolved.URL != "https://www.webtoons.com/en/romance/maybe-meant-to-be/list?title_no=4208" {
		t.Fatalf("unexpected resolved url: %s", resolved.URL)
	}
	if resolved.CoverImageURL != "https://swebtoon-phinf.pstatic.net/20241128_42/173275051448173fPT_JPEG/cover.jpg?type=crop540_540" {
		t.Fatalf("unexpected resolved cover url: %s", resolved.CoverImageURL)
	}
	if resolved.LatestChapter == nil || *resolved.LatestChapter != 125 {
		t.Fatalf("expected latest chapter 125, got %v", resolved.LatestChapter)
	}
	if want := time.Date(2026, 2, 18, 15, 0, 0, 0, time.UTC); resolved.LastUpdatedAt == nil || !resolved.LastUpdatedAt.Equal(want) {
		t.Fatalf("expected the newest episode's release %v, got %v", want, resolved.LastUpdatedAt)
	}
	metadata := resolved.Metadata
	if metadata == nil {
		t.Fatal("expected metadata from the episode-list page")
	}
	if metadata.Status != connectors.SeriesStatusCompleted {
		t.Fatalf("expected status completed, got %q", metadata.Status)
	}
	// The recommendation rail's genre and authors belong to other titles.
	if strings.Join(metadata.Genres, "|") != "Romance" {
		t.Fatalf("expected genres [Romance], got %v", metadata.Genres)
	}
	if strings.Join(metadata.Authors, "|") != "honeyskein|damcho" {
		t.Fatalf("expected authors [honeyskein damcho], got %v", metadata.Authors)
	}
	if metadata.Artists != nil || metadata.Type != "" {
		t.Fatalf("expected no artists and no type, got %v and %q", metadata.Artists, metadata.Type)
	}
	wantDescription := "Yuna’s blind date turns out to be the boy she couldn't stand in high school… and he hasn't changed a bit."
	if metadata.Description != wantDescription {
		t.Fatalf("expected description %q, got %q", wantDescription, metadata.Description)
	}

	// Chapter links follow the site's #N: #12 is still episode_no 12, but
	// from the taken-down 13 on, #N is episode_no N+1.
	seriesURL := "https://www.webtoons.com/en/romance/maybe-meant-to-be/list?title_no=4208"
	for chapter, want := range map[float64]string{
		12:  "https://www.webtoons.com/en/romance/maybe-meant-to-be/episode-12/viewer?title_no=4208&episode_no=12",
		13:  "https://www.webtoons.com/en/romance/maybe-meant-to-be/episode-14/viewer?title_no=4208&episode_no=14",
		125: "https://www.webtoons.com/en/romance/maybe-meant-to-be/episode-126/viewer?title_no=4208&episode_no=126",
	} {
		chapterURL, err := connector.ResolveChapterURL(context.Background(), seriesURL, chapter)
		if err != nil {
			t.Fatalf("resolve chapter %v url failed: %v", chapter, err)
		}
		if chapterURL != want {
			t.Fatalf("chapter %v: expected %s, got %s", chapter, want, chapterURL)
		}
	}
	if _, err := connector.ResolveChapterURL(context.Background(), seriesURL, 126); !errors.Is(err, connectors.ErrChapterNotFound) {
		t.Fatalf("expected #126 to be not carried, got %v", err)
	}
	if _, err := connector.ResolveChapterURL(context.Background(), seriesURL, 12.5); err == nil {
		t.Fatal("expected a half chapter to be refused")
	}
}

// TestWebtoonsEpisodeListWithoutEpisodesFailsResolveButNotSearch pins the
// pulled-title case: the series page lands on the home page (200) and the
// episode list is empty. The poll path must report a failed resolve rather
// than a successful check, while search keeps the hit built from the search
// page's own card: its title (entities unescaped), its link, and its thumbnail
// moved onto the image host that serves without the site's Referer.
func TestWebtoonsEpisodeListWithoutEpisodesFailsResolveButNotSearch(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/en/search", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(webtoonsSearchPage([]string{
			webtoonsOriginalCard(4208, "romance/maybe-meant-to-be", "Maybe Meant to Be &#39;25", "https://webtoon-phinf.pstatic.net/20250204_159/thumb.jpg?type=q90"),
		}, nil)))
	})
	mux.HandleFunc("/episodeList", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`
<!DOCTYPE html>
<html>
<head>
	<link rel="canonical" href="https://www.webtoons.com/en/" />
	<meta property="og:title" content="WEBTOON" />
</head>
<body><div class="home">Popular series</div></body>
</html>`))
	})
	serveEpisodes(mux, "webtoon", 4208, "en/romance/maybe-meant-to-be", nil)

	server := httptest.NewServer(mux)
	defer server.Close()

	connector := NewConnectorWithOptions(server.URL, []string{"webtoons.com"}, &http.Client{Timeout: 5 * time.Second})

	resolved, err := connector.ResolveByURL(context.Background(), "https://www.webtoons.com/en/romance/maybe-meant-to-be/list?title_no=4208")
	if !errors.Is(err, connectors.ErrNoChaptersListed) {
		t.Fatalf("expected the no-chapters verdict, got result %v and error %v", resolved, err)
	}

	results, err := connector.SearchByTitle(context.Background(), "Maybe Meant to Be", 8)
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("expected the search hit to survive, got %d results", len(results))
	}
	if results[0].Title != "Maybe Meant to Be '25" {
		t.Fatalf("expected the search card's title, got %q", results[0].Title)
	}
	if results[0].URL != "https://www.webtoons.com/en/romance/maybe-meant-to-be/list?title_no=4208" {
		t.Fatalf("expected the search card's link, got %q", results[0].URL)
	}
	if want := "https://swebtoon-phinf.pstatic.net/20250204_159/thumb.jpg?type=q90"; results[0].CoverImageURL != want {
		t.Fatalf("expected cover %s, got %s", want, results[0].CoverImageURL)
	}
	if results[0].SourceItemID != "4208" || results[0].SelfPublished {
		t.Fatalf("expected an Original with item id 4208, got %q (self-published %v)", results[0].SourceItemID, results[0].SelfPublished)
	}
	if results[0].LatestChapter != nil {
		t.Fatalf("expected no chapter, got %v", *results[0].LatestChapter)
	}
}

// TestWebtoonsResolveKeepsOnlyAURLNamingTheSameTitle pins that the resolved
// URL, which the poller stores over the tracker's, still names the title that
// was asked for. A canonical or redirect URL without that title_no would fail
// every later poll and chapter-link lookup, with nothing to restore it.
func TestWebtoonsResolveKeepsOnlyAURLNamingTheSameTitle(t *testing.T) {
	cases := []struct {
		name      string
		canonical string
		want      string
	}{
		{
			name:      "canonical naming the title",
			canonical: "https://www.webtoons.com/en/romance/maybe-meant-to-be/list?title_no=4208",
			want:      "https://www.webtoons.com/en/romance/maybe-meant-to-be/list?title_no=4208",
		},
		{
			name:      "canonical without a title number",
			canonical: "https://www.webtoons.com/en/",
			want:      "https://www.webtoons.com/episodeList?titleNo=4208",
		},
		{
			name:      "canonical naming another title",
			canonical: "https://www.webtoons.com/en/romance/other/list?title_no=9999",
			want:      "https://www.webtoons.com/episodeList?titleNo=4208",
		},
		{
			name:      "canonical on another site",
			canonical: "https://example.com/list?title_no=4208",
			want:      "https://www.webtoons.com/episodeList?titleNo=4208",
		},
		{
			// Canvas numbers its titles apart from Originals, so the same
			// number there is another series.
			name:      "canonical naming the number in Canvas",
			canonical: "https://www.webtoons.com/en/canvas/other/list?title_no=4208",
			want:      "https://www.webtoons.com/episodeList?titleNo=4208",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/episodeList", func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, `<html><head><link rel="canonical" href="%s" /><meta property="og:title" content="Maybe Meant to Be" /></head><body></body></html>`, tc.canonical)
			})
			serveEpisodes(mux, "webtoon", 4208, "en/romance/maybe-meant-to-be", webtoonsRun(125, time.Date(2026, 2, 18, 0, 0, 0, 0, time.UTC)))

			server := httptest.NewServer(mux)
			defer server.Close()

			connector := NewConnectorWithOptions(server.URL, []string{"webtoons.com"}, &http.Client{Timeout: 5 * time.Second})
			resolved, err := connector.ResolveByURL(context.Background(), "https://www.webtoons.com/en/romance/maybe-meant-to-be/list?title_no=4208")
			if err != nil {
				t.Fatalf("resolve failed: %v", err)
			}
			if resolved.URL != tc.want {
				t.Fatalf("expected url %s, got %s", tc.want, resolved.URL)
			}
		})
	}
}

// TestWebtoonsEpisodeListFollowsTheCursor pins a list longer than one page:
// the next page is asked for after the cursor the last one named, the #N keep
// counting across the pages, and a page answered twice (a cursor that does
// not move forward) neither repeats its episodes nor loops.
func TestWebtoonsEpisodeListFollowsTheCursor(t *testing.T) {
	newest := time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
	run := webtoonsRun(7, newest, 4)

	var mu sync.Mutex
	var asked []string
	mux := http.NewServeMux()
	mux.HandleFunc("/episodeList", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<html><head><meta property="og:title" content="Space Boy" /></head><body></body></html>`))
	})
	mux.HandleFunc("/api/v1/webtoon/400/episodes", func(w http.ResponseWriter, r *http.Request) {
		cursor := r.URL.Query().Get("cursor")
		mu.Lock()
		asked = append(asked, r.URL.Query().Get("pageSize")+"@"+cursor)
		mu.Unlock()
		switch cursor {
		case "":
			_, _ = w.Write([]byte(webtoonsEpisodesJSON(400, "en/sf/space-boy", 3, run[:3])))
		case "3":
			_, _ = w.Write([]byte(webtoonsEpisodesJSON(400, "en/sf/space-boy", 6, run[3:5])))
		case "6":
			// Answers the page before again, then the rest, and names the
			// same cursor once more.
			_, _ = w.Write([]byte(webtoonsEpisodesJSON(400, "en/sf/space-boy", 6, run[3:])))
		default:
			http.NotFound(w, r)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	connector := NewConnectorWithOptions(server.URL, []string{"webtoons.com"}, &http.Client{Timeout: 5 * time.Second})
	seriesURL := "https://www.webtoons.com/en/sf/space-boy/list?title_no=400"
	resolved, err := connector.ResolveByURL(context.Background(), seriesURL)
	if err != nil {
		t.Fatalf("resolve failed: %v", err)
	}
	// Episodes 1-3, 5-7: six published, the newest shown as #6.
	if resolved.LatestChapter == nil || *resolved.LatestChapter != 6 {
		t.Fatalf("expected latest chapter 6, got %v", resolved.LatestChapter)
	}
	if want := "1000@,1000@3,1000@6"; strings.Join(asked, ",") != want {
		t.Fatalf("expected pages %s, got %s", want, strings.Join(asked, ","))
	}

	chapterURL, err := connector.ResolveChapterURL(context.Background(), seriesURL, 4)
	if err != nil {
		t.Fatalf("resolve chapter url failed: %v", err)
	}
	if want := "https://www.webtoons.com/en/sf/space-boy/episode-5/viewer?title_no=400&episode_no=5"; chapterURL != want {
		t.Fatalf("expected %s, got %s", want, chapterURL)
	}
}

// TestWebtoonsResolveChapterURLReportsAFailedListFetch pins that a list that
// could not be read comes back as that failure, not as the site saying it
// does not carry the episode.
func TestWebtoonsResolveChapterURLReportsAFailedListFetch(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/webtoon/4208/episodes", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	connector := NewConnectorWithOptions(server.URL, []string{"webtoons.com"}, &http.Client{Timeout: 5 * time.Second})
	_, err := connector.ResolveChapterURL(context.Background(), "https://www.webtoons.com/en/x/list?title_no=4208", 100)
	if err == nil {
		t.Fatal("expected the failed list fetch to be reported")
	}
	if errors.Is(err, connectors.ErrChapterNotFound) {
		t.Fatalf("a failed list fetch must not read as not carried, got %v", err)
	}
	if !connectors.IsHTTPStatus(err, http.StatusServiceUnavailable) {
		t.Fatalf("expected the 503 to be carried, got %v", err)
	}
}

// TestWebtoonsApostropheTitleIsNotCutOff pins that a raw apostrophe inside a
// double-quoted og:title stays part of the title. Search replaces the search
// page's title with the series page's, so a cut-off page title ("A Villain")
// used to overwrite a correct one.
func TestWebtoonsApostropheTitleIsNotCutOff(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/en/search", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(webtoonsSearchPage([]string{
			webtoonsOriginalCard(5000, "fantasy/a-villains-will-to-survive", "A Villain&#39;s Will to Survive", "https://webtoon-phinf.pstatic.net/thumb.jpg"),
		}, nil)))
	})
	mux.HandleFunc("/episodeList", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<html><head>
	<link rel="canonical" href="https://www.webtoons.com/en/fantasy/a-villains-will-to-survive/list?title_no=5000" />
	<meta property="og:title" content="A Villain's Will to Survive" />
	<meta property="og:image" content="https://swebtoon-phinf.pstatic.net/cover's.jpg" />
</head><body></body></html>`))
	})
	serveEpisodes(mux, "webtoon", 5000, "en/fantasy/a-villains-will-to-survive", webtoonsRun(49, time.Date(2026, 3, 20, 0, 0, 0, 0, time.UTC)))

	server := httptest.NewServer(mux)
	defer server.Close()

	connector := NewConnectorWithOptions(server.URL, []string{"webtoons.com"}, &http.Client{Timeout: 5 * time.Second})

	resolved, err := connector.ResolveByURL(context.Background(), "https://www.webtoons.com/en/fantasy/a-villains-will-to-survive/list?title_no=5000")
	if err != nil {
		t.Fatalf("resolve failed: %v", err)
	}
	if resolved.Title != "A Villain's Will to Survive" {
		t.Fatalf("expected the full apostrophe title, got %q", resolved.Title)
	}
	if resolved.CoverImageURL != "https://swebtoon-phinf.pstatic.net/cover's.jpg" {
		t.Fatalf("expected the full cover URL, got %q", resolved.CoverImageURL)
	}

	results, err := connector.SearchByTitle(context.Background(), "villain's will", 8)
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if len(results) != 1 || results[0].Title != "A Villain's Will to Survive" {
		t.Fatalf("expected the full apostrophe title in search, got %+v", results)
	}
}

// resolveMetadataTestPage serves one episode-list page made of head and body,
// with a 410-episode list, and resolves it.
func resolveMetadataTestPage(t *testing.T, head string, body string) *connectors.MangaResult {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/episodeList", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `<html><head><meta property="og:title" content="Space Boy" />%s</head><body>%s</body></html>`, head, body)
	})
	serveEpisodes(mux, "webtoon", 400, "en/sf/space-boy", webtoonsRun(410, time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	connector := NewConnectorWithOptions(server.URL, []string{"webtoons.com"}, &http.Client{Timeout: 5 * time.Second})
	resolved, err := connector.ResolveByURL(context.Background(), "https://www.webtoons.com/en/sf/space-boy/list?title_no=400")
	if err != nil {
		t.Fatalf("resolve failed: %v", err)
	}
	if resolved.LatestChapter == nil || *resolved.LatestChapter != 410 {
		t.Fatalf("expected latest chapter 410, got %v", resolved.LatestChapter)
	}
	return resolved
}

// TestWebtoonsMetadataOfARunningSeries pins the live page's shapes for an
// ongoing title: the schedule line means ongoing, the genre heading's label
// wins over the script's code ("Sci-fi", not "Sf"), and the synopsis falls back
// to the page's summary paragraph when there is no og:description.
func TestWebtoonsMetadataOfARunningSeries(t *testing.T) {
	resolved := resolveMetadataTestPage(t,
		`<meta property="com-linewebtoon:webtoon:author" content="Stephen McCranie" />`,
		`<h2 class="genre g_sf">Sci-fi</h2>
<p class="day_info"><span class="txt_ico_up">UP</span>EVERY THURSDAY</p>
<p class="summary">A girl who belongs in a different time. A boy possessed by an emptiness as deep as space.</p>
<script>var logParam = { titleNo: 400, representGenre: 'SF', contentLang: 'en' };</script>`)

	metadata := resolved.Metadata
	if metadata == nil {
		t.Fatal("expected metadata")
	}
	if metadata.Status != connectors.SeriesStatusOngoing {
		t.Fatalf("expected status ongoing, got %q", metadata.Status)
	}
	if strings.Join(metadata.Genres, "|") != "Sci-fi" {
		t.Fatalf("expected genres [Sci-fi], got %v", metadata.Genres)
	}
	if strings.Join(metadata.Authors, "|") != "Stephen McCranie" {
		t.Fatalf("expected authors [Stephen McCranie], got %v", metadata.Authors)
	}
	if metadata.Description != "A girl who belongs in a different time. A boy possessed by an emptiness as deep as space." {
		t.Fatalf("unexpected description %q", metadata.Description)
	}
}

// TestWebtoonsMetadataFallsBackToTheGenreCode pins the script's representGenre
// code as the genre source when the heading is gone.
func TestWebtoonsMetadataFallsBackToTheGenreCode(t *testing.T) {
	resolved := resolveMetadataTestPage(t, "", `<script>var logParam = { titleNo: 400, representGenre: 'SLICE_OF_LIFE' };</script>`)
	if resolved.Metadata == nil || strings.Join(resolved.Metadata.Genres, "|") != "Slice of life" {
		t.Fatalf("expected genres [Slice of life], got %+v", resolved.Metadata)
	}
	if got := genreLabelFromCode("SF"); got != "Sci-fi" {
		t.Fatalf("genreLabelFromCode(SF) = %q", got)
	}
	if got := genreLabelFromCode("ROMANCE"); got != "Romance" {
		t.Fatalf("genreLabelFromCode(ROMANCE) = %q", got)
	}
}

// TestWebtoonsMissingMetadataDoesNotFailTheResolve pins that a page with none
// of the metadata markup, or with only blank values, still resolves its
// chapter and simply reports no metadata.
func TestWebtoonsMissingMetadataDoesNotFailTheResolve(t *testing.T) {
	resolved := resolveMetadataTestPage(t,
		`<meta property="og:description" content="  " /><meta property="com-linewebtoon:webtoon:author" content=" / " />`,
		`<h2 class="genre"></h2><p class="day_info"></p>`)
	if resolved.Metadata != nil {
		t.Fatalf("expected no metadata, got %+v", resolved.Metadata)
	}
}

func TestWebtoonsSeriesStatus(t *testing.T) {
	cases := []struct {
		dayInfo string
		want    string
	}{
		{dayInfo: `<span class="txt_ico_up">UP</span>EVERY THURSDAY`, want: connectors.SeriesStatusOngoing},
		{dayInfo: `<span class="txt_ico_up">UP</span>MON, THU`, want: connectors.SeriesStatusOngoing},
		{dayInfo: `EVERY DAY`, want: connectors.SeriesStatusOngoing},
		{dayInfo: `<span class="txt_ico_completed"></span>COMPLETED`, want: connectors.SeriesStatusCompleted},
		{dayInfo: `COMPLETED`, want: connectors.SeriesStatusCompleted},
		// Both badges at once is a page this connector does not understand.
		{dayInfo: `<span class="txt_ico_completed"></span>UP EVERY THURSDAY`, want: ""},
		{dayInfo: `ON HIATUS`, want: connectors.SeriesStatusHiatus},
		{dayInfo: ``, want: ""},
		{dayInfo: `<span class="txt_ico_new">NEW</span>`, want: ""},
	}
	for _, tc := range cases {
		if got := seriesStatus(tc.dayInfo); got != tc.want {
			t.Errorf("seriesStatus(%q) = %q, want %q", tc.dayInfo, got, tc.want)
		}
	}
}

// The episode-list markup of a finished series the site now sells in its app,
// cut from the live page (Lore Olympus, 2026-11-08): the app-only notice and
// the share script's stamp of the last episode going up, 2024-06-23. Its
// episode list is the free preview, episodes 9 down to 1 of a run that ended
// at 280.
const (
	appOnlyNoticeMarkup = `<div class="detail_install_app">
	<strong>Read more episodes on the app!</strong><br/>Scan the QR code to download the <em>WEBTOON</em> app on the App Store or Google Play.
	<img src="/qr/app/episodeList/webtoon/1320" alt="QR Code" width="71" height="73" class="img_qrcode">
</div>`
	completedDayInfoMarkup = `<p class="day_info"><span class="txt_ico_completed"></span>COMPLETED</p>`
	loreOlympusRegistered  = "1719104476000"
)

// webtoonsEpisodeListPage assembles an episode-list page the way the live one
// lays it out: notice above the list, schedule line in the aside, and the
// share script carrying the last-registered stamp (left out when empty).
func webtoonsEpisodeListPage(title string, notice string, dayInfo string, registered string) string {
	script := ""
	if registered != "" {
		script = fmt.Sprintf(`<script type="text/javascript">
	window.__episodeListState__ = {
		shareComponentParam : {
			serviceZone: "GLOBAL",
			isChallenge : false,
			fbRefresh : "%s",
			languageCode : "en",
		},
	};
</script>`, registered)
	}
	return fmt.Sprintf(`<!DOCTYPE html>
<html>
<head>
	<meta property="og:title" content="%s" />
</head>
<body>
	<div class="detail_body banner">
		<div class="detail_list_area">
			%s
			<ul id="_listUl" class="detail_list"></ul>
		</div>
		<div class="aside detail" id="_asideDetail">
			%s
		</div>
	</div>
	%s
</body>
</html>`, title, notice, dayInfo, script)
}

// mustDay reads a day the way the site's list prints it, as midnight UTC.
func mustDay(t *testing.T, day string) time.Time {
	t.Helper()
	parsed, err := time.Parse("Jan 2, 2006", day)
	if err != nil {
		t.Fatalf("parse %q: %v", day, err)
	}
	return parsed
}

// TestWebtoonsCompletedFreePreviewReportsNoChapter pins the finished series
// the site now sells in its app: its list shows only the free opening, and
// reporting the preview's newest episode (9) walked WEBTOON-primary trackers
// back from 280. The resolve answers with the title, link and metadata but no
// chapter; search keeps the hit without one; and the chapter-link lookup still
// finds the free episodes while calling the sold ones not carried, in one
// fetch.
func TestWebtoonsCompletedFreePreviewReportsNoChapter(t *testing.T) {
	dates := []string{"Mar 4, 2018", "Mar 4, 2018", "Mar 4, 2018", "Mar 4, 2018", "Mar 11, 2018", "Mar 18, 2018", "Mar 25, 2018", "Apr 1, 2018", "Apr 8, 2018"}
	var preview []webtoonsEpisode
	for episode := 1; episode <= 9; episode++ {
		preview = append(preview, webtoonsEpisode{no: episode, released: mustDay(t, dates[episode-1])})
	}
	page := webtoonsEpisodeListPage("Lore Olympus", appOnlyNoticeMarkup, completedDayInfoMarkup, loreOlympusRegistered)

	var listFetches atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/en/search", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(webtoonsSearchPage([]string{
			webtoonsOriginalCard(1320, "romance/lore-olympus", "Lore Olympus", "https://webtoon-phinf.pstatic.net/thumb.jpg"),
		}, nil)))
	})
	mux.HandleFunc("/episodeList", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("titleNo") != "1320" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(page))
	})
	mux.HandleFunc("/api/v1/webtoon/1320/episodes", func(w http.ResponseWriter, _ *http.Request) {
		listFetches.Add(1)
		_, _ = w.Write([]byte(webtoonsEpisodesJSON(1320, "en/romance/lore-olympus", 0, preview)))
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	connector := NewConnectorWithOptions(server.URL, []string{"webtoons.com"}, &http.Client{Timeout: 5 * time.Second})
	titleURL := "https://www.webtoons.com/en/romance/lore-olympus/list?title_no=1320"

	resolved, err := connector.ResolveByURL(context.Background(), titleURL)
	if err != nil {
		t.Fatalf("resolve failed: %v", err)
	}
	if resolved.LatestChapter != nil || resolved.LastUpdatedAt != nil {
		t.Fatalf("expected no chapter and no date from a free preview, got %v at %v", *resolved.LatestChapter, resolved.LastUpdatedAt)
	}
	if resolved.Title != "Lore Olympus" || resolved.SourceItemID != "1320" {
		t.Fatalf("expected the title to resolve, got %q / %q", resolved.Title, resolved.SourceItemID)
	}
	if resolved.Metadata == nil || resolved.Metadata.Status != connectors.SeriesStatusCompleted {
		t.Fatalf("expected the completed status to come through, got %+v", resolved.Metadata)
	}

	results, err := connector.SearchByTitle(context.Background(), "Lore Olympus", 8)
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if len(results) != 1 || results[0].LatestChapter != nil || results[0].LastUpdatedAt != nil {
		t.Fatalf("expected one search hit with no chapter, got %+v", results)
	}

	chapterURL, err := connector.ResolveChapterURL(context.Background(), titleURL, 9)
	if err != nil {
		t.Fatalf("resolve chapter url for a free episode failed: %v", err)
	}
	if want := "https://www.webtoons.com/en/romance/lore-olympus/episode-9/viewer?title_no=1320&episode_no=9"; chapterURL != want {
		t.Fatalf("expected %s, got %s", want, chapterURL)
	}

	listFetches.Store(0)
	if _, err := connector.ResolveChapterURL(context.Background(), titleURL, 280); !errors.Is(err, connectors.ErrChapterNotFound) {
		t.Fatalf("expected a sold episode to be not carried, got %v", err)
	}
	if got := listFetches.Load(); got != 1 {
		t.Fatalf("expected 1 list fetch, got %d", got)
	}
}

// TestWebtoonsFreePreviewDetection pins which lists count as a free preview.
// Only a finished series qualifies, the page's last-registered stamp decides
// when it can be compared with the newest episode, and the app-only notice
// decides only when it cannot. The stamps and dates are the live pages'
// (2026-11-08).
func TestWebtoonsFreePreviewDetection(t *testing.T) {
	ongoingDayInfo := `<p class="day_info"><span class="txt_ico_up">UP</span>EVERY FRIDAY</p>`
	cases := []struct {
		name       string
		notice     string
		dayInfo    string
		registered string
		newest     int
		released   string  // "" for an undated newest episode
		want       float64 // 0 for no chapter
	}{
		{
			name: "finished, stamp years after the newest episode", notice: appOnlyNoticeMarkup, dayInfo: completedDayInfoMarkup,
			registered: loreOlympusRegistered, newest: 9, released: "Apr 8, 2018", want: 0,
		},
		{
			name: "finished, stamp years after the newest episode, no notice", dayInfo: completedDayInfoMarkup,
			registered: loreOlympusRegistered, newest: 9, released: "Apr 8, 2018", want: 0,
		},
		{
			// SubZero: finished, whole list, episode and stamp the same day.
			name: "finished, stamp on the newest episode's day", dayInfo: completedDayInfoMarkup,
			registered: "1792970100000", newest: 278, released: "Oct 25, 2026", want: 278,
		},
		{
			// A short finished series that shows the notice yet lists through
			// its last registered episode.
			name: "finished, notice, stamp the day after the newest episode", notice: appOnlyNoticeMarkup, dayInfo: completedDayInfoMarkup,
			registered: "1547737224000", newest: 10, released: "Jan 16, 2019", want: 10,
		},
		{
			name: "finished, notice, no stamp", notice: appOnlyNoticeMarkup, dayInfo: completedDayInfoMarkup,
			newest: 9, released: "Apr 8, 2018", want: 0,
		},
		{
			name: "finished, notice, undated newest episode", notice: appOnlyNoticeMarkup, dayInfo: completedDayInfoMarkup,
			registered: loreOlympusRegistered, newest: 9, want: 0,
		},
		{
			name: "finished, neither notice nor stamp", dayInfo: completedDayInfoMarkup,
			newest: 278, released: "Oct 25, 2026", want: 278,
		},
		{
			// I Love Yoo: running, with app-only episodes ahead of the web.
			name: "running, notice", notice: appOnlyNoticeMarkup, dayInfo: ongoingDayInfo,
			registered: "1792717272000", newest: 307, released: "Oct 22, 2026", want: 307,
		},
		{
			name: "running, stamp years after the newest episode", notice: appOnlyNoticeMarkup, dayInfo: ongoingDayInfo,
			registered: loreOlympusRegistered, newest: 9, released: "Apr 8, 2018", want: 9,
		},
		{
			name: "unknown status, notice, no stamp", notice: appOnlyNoticeMarkup,
			newest: 9, released: "Apr 8, 2018", want: 9,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			page := webtoonsEpisodeListPage("Some Title", tc.notice, tc.dayInfo, tc.registered)
			episodes := webtoonsRun(tc.newest, time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC))
			for index := range episodes {
				// Older episodes undated, so the newest decides on its own.
				episodes[index].released = time.Time{}
			}
			if tc.released != "" {
				episodes[len(episodes)-1].released = mustDay(t, tc.released)
			}
			mux := http.NewServeMux()
			mux.HandleFunc("/episodeList", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(page))
			})
			serveEpisodes(mux, "webtoon", 1320, "en/x", episodes)
			server := httptest.NewServer(mux)
			defer server.Close()

			connector := NewConnectorWithOptions(server.URL, []string{"webtoons.com"}, &http.Client{Timeout: 5 * time.Second})
			resolved, err := connector.ResolveByURL(context.Background(), "https://www.webtoons.com/en/x/list?title_no=1320")
			if err != nil {
				t.Fatalf("resolve failed: %v", err)
			}
			switch {
			case tc.want == 0 && resolved.LatestChapter != nil:
				t.Fatalf("expected no chapter, got %v", *resolved.LatestChapter)
			case tc.want != 0 && (resolved.LatestChapter == nil || *resolved.LatestChapter != tc.want):
				t.Fatalf("expected chapter %v, got %v", tc.want, resolved.LatestChapter)
			case tc.want != 0 && resolved.LastUpdatedAt == nil:
				t.Fatal("expected the newest episode's date with its number")
			case tc.want == 0 && resolved.LastUpdatedAt != nil:
				t.Fatalf("expected no date without a chapter, got %v", resolved.LastUpdatedAt)
			}
		})
	}
}

// webtoonsCanvasListPage is a Canvas series page cut down from the live one
// (Step by step, 2026-12-18): a canonical on /en/canvas/, the creator's meta
// tags, no schedule line, and the share script's Canvas flag.
func webtoonsCanvasListPage(titleNo int, slug string, title string) string {
	return fmt.Sprintf(`<!DOCTYPE html>
<html>
<head>
	<link rel="canonical" href="https://www.webtoons.com/en/canvas/%[2]s/list?title_no=%[1]d" />
	<meta property="og:title" content="%[3]s" />
	<meta property="og:image" content="https://swebtoon-phinf.pstatic.net/canvas/%[1]d/thumbnail.jpg" />
	<meta property="com-linewebtoon:webtoon:author" content="PeaCh88" />
</head>
<body>
	<div class="detail_body challenge">
		<div class="detail_list_area">
			<ul id="_listUl" class="detail_list"></ul>
		</div>
	</div>
	<script>window.__episodeListState__ = { shareComponentParam : { isChallenge : true, fbRefresh : "1797608598000" } }; var logParam = { representGenre: 'ROMANCE' };</script>
</body>
</html>`, titleNo, slug, title)
}

// TestWebtoonsSearchFindsCanvasTitles pins the reported miss: "Step by step"
// is a Canvas series, which the search API (Originals only) never returned.
// The search page lists it after the Originals, and a Canvas title resolves,
// polls and links its chapters through the Canvas list and episodes. Canvas
// numbers its titles apart from Originals — 8196 is one of each on the live
// site — so the two hits sharing a number are two series, each read from its
// own list. The Canvas one lost its episode 13, so its newest, episode_no 26,
// is the #25 the site shows.
func TestWebtoonsSearchFindsCanvasTitles(t *testing.T) {
	newest := time.Date(2026, 12, 18, 3, 3, 18, 0, time.UTC)
	mux := http.NewServeMux()
	mux.HandleFunc("/en/search", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("keyword") != "Step by step" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(webtoonsSearchPage(
			[]string{webtoonsOriginalCard(8196, "drama/step-by-step", "Step by Step", "https://webtoon-phinf.pstatic.net/original.jpg?type=q90")},
			[]string{
				webtoonsCanvasCard(8196, "step-by-step", "Step by step", "https://webtoon-phinf.pstatic.net/canvas.jpg?type=q90"),
				webtoonsCanvasCard(1017187, "a-step-by-step-guide", "a step-by-step guide on how to gouge out your eyes", "https://webtoon-phinf.pstatic.net/other.jpg?type=q90"),
				webtoonsCanvasCard(630617, "my-cute-step-sister", "MY CUTE STEP SISTER", "https://webtoon-phinf.pstatic.net/sister.jpg?type=q90"),
			},
		)))
	})
	mux.HandleFunc("/episodeList", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("titleNo") != "8196" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(webtoonsEpisodeListPage("Step by Step", "", "", "")))
	})
	mux.HandleFunc("/challenge/episodeList", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("titleNo") {
		case "8196":
			_, _ = w.Write([]byte(webtoonsCanvasListPage(8196, "step-by-step", "Step by step")))
		case "1017187":
			_, _ = w.Write([]byte(webtoonsCanvasListPage(1017187, "a-step-by-step-guide", "a step-by-step guide on how to gouge out your eyes")))
		default:
			http.NotFound(w, r)
		}
	})
	serveEpisodes(mux, "webtoon", 8196, "en/drama/step-by-step", webtoonsRun(120, newest))
	serveEpisodes(mux, "canvas", 8196, "en/canvas/step-by-step", webtoonsRun(26, newest, 13))
	serveEpisodes(mux, "canvas", 1017187, "en/canvas/a-step-by-step-guide", webtoonsRun(3, newest))
	server := httptest.NewServer(mux)
	defer server.Close()

	connector := NewConnectorWithOptions(server.URL, []string{"webtoons.com"}, &http.Client{Timeout: 5 * time.Second})

	results, err := connector.SearchByTitle(context.Background(), "Step by step", 8)
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	// "MY CUTE STEP SISTER" lacks a word of the query.
	var got []string
	for _, result := range results {
		latest := "none"
		if result.LatestChapter != nil {
			latest = strconv.FormatFloat(*result.LatestChapter, 'f', -1, 64)
		}
		got = append(got, fmt.Sprintf("%s|%s|%v|%s", result.SourceItemID, result.Title, result.SelfPublished, latest))
	}
	want := []string{
		"8196|Step by Step|false|120",
		"canvas-8196|Step by step|true|25",
		"canvas-1017187|a step-by-step guide on how to gouge out your eyes|true|3",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("search results:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	canvasURL := "https://www.webtoons.com/en/canvas/step-by-step/list?title_no=8196"
	if results[1].URL != canvasURL {
		t.Fatalf("expected the Canvas page %s, got %s", canvasURL, results[1].URL)
	}

	resolved, err := connector.ResolveByURL(context.Background(), canvasURL)
	if err != nil {
		t.Fatalf("resolve failed: %v", err)
	}
	if resolved.SourceItemID != "canvas-8196" || resolved.URL != canvasURL || !resolved.SelfPublished {
		t.Fatalf("expected the Canvas title, got %q at %s (self-published %v)", resolved.SourceItemID, resolved.URL, resolved.SelfPublished)
	}
	if resolved.LatestChapter == nil || *resolved.LatestChapter != 25 {
		t.Fatalf("expected latest chapter 25, got %v", resolved.LatestChapter)
	}
	if resolved.LastUpdatedAt == nil || !resolved.LastUpdatedAt.Equal(newest) {
		t.Fatalf("expected the newest episode's release %v, got %v", newest, resolved.LastUpdatedAt)
	}
	if resolved.Metadata == nil || strings.Join(resolved.Metadata.Genres, "|") != "Romance" || resolved.Metadata.Status != "" {
		t.Fatalf("expected genre Romance and no status, got %+v", resolved.Metadata)
	}

	for chapter, want := range map[float64]string{
		25: "https://www.webtoons.com/en/canvas/step-by-step/episode-26/viewer?title_no=8196&episode_no=26",
		13: "https://www.webtoons.com/en/canvas/step-by-step/episode-14/viewer?title_no=8196&episode_no=14",
		3:  "https://www.webtoons.com/en/canvas/step-by-step/episode-3/viewer?title_no=8196&episode_no=3",
	} {
		chapterURL, err := connector.ResolveChapterURL(context.Background(), canvasURL, chapter)
		if err != nil {
			t.Fatalf("resolve chapter %v url failed: %v", chapter, err)
		}
		if chapterURL != want {
			t.Fatalf("chapter %v: expected %s, got %s", chapter, want, chapterURL)
		}
	}
	if _, err := connector.ResolveChapterURL(context.Background(), canvasURL, 26); !errors.Is(err, connectors.ErrChapterNotFound) {
		t.Fatalf("expected #26 to be not carried, got %v", err)
	}
}

// TestWebtoonsTitleRefReadsTheCatalogue pins which URLs name a Canvas title:
// the section sits first or behind the language code, under its current name
// or its old one, and an Original's slug never counts.
func TestWebtoonsTitleRefReadsTheCatalogue(t *testing.T) {
	cases := []struct {
		raw  string
		want titleRef
	}{
		{"https://www.webtoons.com/en/romance/maybe-meant-to-be/list?title_no=4208", titleRef{no: 4208}},
		{"https://www.webtoons.com/episodeList?titleNo=4208", titleRef{no: 4208}},
		{"https://www.webtoons.com/en/drama/canvas/list?title_no=77", titleRef{no: 77}},
		{"https://www.webtoons.com/en/canvas/step-by-step/list?title_no=1127362", titleRef{no: 1127362, canvas: true}},
		{"https://m.webtoons.com/en/canvas/step-by-step/list?title_no=1127362", titleRef{no: 1127362, canvas: true}},
		{"https://www.webtoons.com/en/canvas/step-by-step/episode-24/viewer?title_no=1127362&episode_no=26", titleRef{no: 1127362, canvas: true}},
		{"https://www.webtoons.com/en/challenge/step-by-step/list?title_no=1127362", titleRef{no: 1127362, canvas: true}},
		{"https://www.webtoons.com/challenge/episodeList?titleNo=1127362", titleRef{no: 1127362, canvas: true}},
	}
	connector := NewConnectorWithOptions("https://www.webtoons.com", []string{"webtoons.com"}, &http.Client{Timeout: 5 * time.Second})
	for _, tc := range cases {
		got, err := connector.parseTitleURL(tc.raw)
		if err != nil {
			t.Errorf("parseTitleURL(%s): %v", tc.raw, err)
			continue
		}
		if got != tc.want {
			t.Errorf("parseTitleURL(%s) = %+v, want %+v", tc.raw, got, tc.want)
		}
	}
	if got := (titleRef{no: 8196, canvas: true}).itemID(); got != "canvas-8196" {
		t.Errorf("Canvas item id = %q", got)
	}
	if got := connector.canonicalEpisodeListURL(titleRef{no: 8196, canvas: true}); got != "https://www.webtoons.com/challenge/episodeList?titleNo=8196" {
		t.Errorf("Canvas episode list URL = %q", got)
	}
}

func TestWebtoonsConnectorRejectsNonWebtoonsURL(t *testing.T) {
	connector := NewConnectorWithOptions("https://www.webtoons.com", []string{"webtoons.com"}, &http.Client{Timeout: 5 * time.Second})
	if _, err := connector.ResolveByURL(context.Background(), "https://example.com/en/romance/maybe-meant-to-be/list?title_no=4208"); err == nil {
		t.Fatalf("expected non-webtoons url to fail")
	}
}
