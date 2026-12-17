package mangafire

import (
	"encoding/json"
	"math"
	"net/url"
	"strconv"
	"strings"

	"github.com/gabriel/cross-site-tracker/backend/internal/connectors"
)

// apiTitleDetail is the record /api/v2/titles/{hid} answers with: the fields a
// search row shares (apiTitle) plus what the site says about the series. Only
// the detail record is read for metadata; search rows carry some of the same
// fields, but MangaResult.Metadata is a resolve-only field.
//
// Every metadata field is decoded leniently (see looseString and friends): the
// title record is what the resolve rests on, so a field that changes shape — a
// number sent as a string, an object where a list was — must cost that field
// alone, never the whole resolve. The relaunch of 2026-12-17 renamed most of
// them (snake_case) and turned the rating into an object; the record also
// lists formats and user tags now, which are not read.
type apiTitleDetail struct {
	apiTitle

	Type          looseString `json:"type"`
	Status        looseString `json:"status"`
	Year          looseNumber `json:"year"`
	ContentRating looseString `json:"content_rating"`
	Rating        looseRating `json:"rating"`
	SynopsisHTML  looseString `json:"synopsis_html"`
	Genres        looseLabels `json:"genres"`
	Themes        looseLabels `json:"themes"`
	Demographics  looseLabels `json:"demographics"`
	Authors       looseLabels `json:"authors"`
	Artists       looseLabels `json:"artists"`

	// Links are MangaFire's pointers to the series on other sites, under its
	// own short names ("md", "mu", "mb", "al", "mal"); see crossLinks.
	Links looseLinks `json:"links"`
}

// looseRating decodes the record's {"average":6.8,"count":15}. A bare number
// is read as the average, and any other shape as no rating.
type looseRating struct {
	Average looseNumber
	Count   looseNumber
}

func (rating *looseRating) UnmarshalJSON(data []byte) error {
	*rating = looseRating{}
	var object struct {
		Average looseNumber `json:"average"`
		Count   looseNumber `json:"count"`
	}
	if json.Unmarshal(data, &object) == nil {
		rating.Average, rating.Count = object.Average, object.Count
		return nil
	}
	return rating.Average.UnmarshalJSON(data)
}

// crossLinkKeys maps MangaFire's link names onto the keys of
// connectors.CrossLinkReader. Only the sites something here can use are kept:
// MangaDex and MangaUpdates are sources, MangaBaka is the link scan's
// metadata aggregator. AniList and MyAnimeList carry no chapters (and
// MangaBaka's record already merges them).
var crossLinkKeys = map[string]string{
	"md": "mangadex",
	"mu": "mangaupdates",
	"mb": connectors.CrossLinkMangaBaka,
}

// crossLinks returns the record's links under connectors.CrossLinkReader's
// keys, keeping only absolute http(s) URLs; nil when it names none.
func (detail apiTitleDetail) crossLinks() map[string]string {
	var links map[string]string
	for name, rawURL := range detail.Links {
		key, ok := crossLinkKeys[strings.ToLower(strings.TrimSpace(name))]
		if !ok {
			continue
		}
		parsed, err := url.Parse(strings.TrimSpace(rawURL))
		if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Hostname() == "" {
			continue
		}
		if links == nil {
			links = map[string]string{}
		}
		links[key] = parsed.String()
	}
	return links
}

// looseLinks decodes the record's links into name -> URL. Since the relaunch
// they are a list, [{"site":"md","name":"MangaDex","host":"mangadex.org",
// "url":"https://…"}]; before it they were an object, {"md":"https://…"}, sent
// as [] when empty. Both read, and any other shape, like a non-string value,
// costs that entry or the whole field — never the record.
type looseLinks map[string]string

func (links *looseLinks) UnmarshalJSON(data []byte) error {
	*links = nil
	add := func(name string, value string) {
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if name == "" || value == "" {
			return
		}
		if *links == nil {
			*links = looseLinks{}
		}
		(*links)[name] = value
	}

	var list []json.RawMessage
	if json.Unmarshal(data, &list) == nil {
		for _, raw := range list {
			var entry struct {
				Site looseString `json:"site"`
				URL  looseString `json:"url"`
			}
			if json.Unmarshal(raw, &entry) == nil {
				add(string(entry.Site), string(entry.URL))
			}
		}
		return nil
	}

	var entries map[string]json.RawMessage
	if json.Unmarshal(data, &entries) != nil {
		return nil
	}
	for name, raw := range entries {
		var value string
		if json.Unmarshal(raw, &value) == nil {
			add(name, value)
		}
	}
	return nil
}

// metadata maps the detail record onto the shared vocabulary, nil when the
// record says nothing worth storing. MangaFire keeps genres and themes apart,
// so themes become Tags; its rating is already on a 0-10 scale.
func (detail apiTitleDetail) metadata() *connectors.SeriesMetadata {
	metadata := &connectors.SeriesMetadata{
		Type:          connectors.NormalizeSeriesType(string(detail.Type)),
		Status:        connectors.NormalizeSeriesStatus(string(detail.Status)),
		Year:          detail.Year.year(),
		Genres:        connectors.CleanLabels(detail.Genres),
		Tags:          connectors.CleanLabels(detail.Themes),
		ContentRating: connectors.NormalizeContentRating(string(detail.ContentRating)),
		Description:   connectors.PlainDescription(string(detail.SynopsisHTML)),
		Authors:       connectors.CleanLabels(detail.Authors),
		Artists:       connectors.CleanLabels(detail.Artists),
		Rating:        detail.Rating.Average.rating(10),
	}
	if demographics := connectors.CleanLabels(detail.Demographics); len(demographics) > 0 {
		metadata.Demographic = demographics[0]
	}
	if metadata.Rating != nil {
		metadata.RatingVotes = detail.Rating.Count.count()
	}
	if metadata.Empty() {
		return nil
	}
	return metadata
}

// looseString is a JSON string that decodes anything else (null, a number, an
// object) as empty instead of failing.
type looseString string

func (s *looseString) UnmarshalJSON(data []byte) error {
	var value string
	if json.Unmarshal(data, &value) != nil {
		value = ""
	}
	*s = looseString(value)
	return nil
}

// looseNumber is a JSON number the API may also send as a string ("9.4") or
// null. Anything that does not read as a finite number leaves it unset rather
// than failing the decode.
type looseNumber struct {
	value float64
	set   bool
}

func (n *looseNumber) UnmarshalJSON(data []byte) error {
	*n = looseNumber{}
	text := strings.TrimSpace(string(data))
	if unquoted, err := strconv.Unquote(text); err == nil {
		text = strings.TrimSpace(unquoted)
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return nil
	}
	*n = looseNumber{value: value, set: true}
	return nil
}

// year reads the number as a start year, 0 unless it is a whole number in a
// plausible range: a junk value must not become the series' year.
func (n looseNumber) year() int {
	if !n.set || n.value != math.Trunc(n.value) || n.value < 1800 || n.value > 2200 {
		return 0
	}
	return int(n.value)
}

// count reads the number as a positive whole count, 0 when unknown.
func (n looseNumber) count() int {
	if !n.set || n.value != math.Trunc(n.value) || n.value <= 0 || n.value > math.MaxInt32 {
		return 0
	}
	return int(n.value)
}

// rating reads the number as a score out of outOf, through the shared parser
// so every connector scales and rounds alike.
func (n looseNumber) rating(outOf float64) *float64 {
	if !n.set {
		return nil
	}
	return connectors.ParseRating(strconv.FormatFloat(n.value, 'f', -1, 64), outOf)
}

// looseLabels decodes MangaFire's [{"id":5,"name":"Comedy"}] lists into their
// names ("title" before the relaunch; both read). A plain string entry is taken as is, an entry of any other shape is
// skipped, and a value that is not a list at all decodes as empty.
type looseLabels []string

func (labels *looseLabels) UnmarshalJSON(data []byte) error {
	*labels = nil
	var entries []json.RawMessage
	if json.Unmarshal(data, &entries) != nil {
		return nil
	}
	for _, entry := range entries {
		var text string
		if json.Unmarshal(entry, &text) == nil {
			*labels = append(*labels, text)
			continue
		}
		var named struct {
			Title looseString `json:"title"`
			Name  looseString `json:"name"`
		}
		if json.Unmarshal(entry, &named) != nil {
			continue
		}
		if label := strings.TrimSpace(string(named.Title)); label != "" {
			*labels = append(*labels, label)
		} else if label := strings.TrimSpace(string(named.Name)); label != "" {
			*labels = append(*labels, label)
		}
	}
	return nil
}
