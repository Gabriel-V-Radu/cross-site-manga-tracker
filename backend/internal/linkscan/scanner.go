// Package linkscan finds candidate links on a source for trackers that lack
// one, and stores them as suggestions for in-app review. It replaces the old
// flow of producing a CSV, reviewing it in a spreadsheet and feeding it to
// link-alternate-sources.
package linkscan

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/gabriel/cross-site-tracker/backend/internal/connectors"
	"github.com/gabriel/cross-site-tracker/backend/internal/mangabaka"
	"github.com/gabriel/cross-site-tracker/backend/internal/repository"
	"github.com/gabriel/cross-site-tracker/backend/internal/searchutil"
)

// minKeepScore is the floor below which a search hit is not even worth showing
// as a suggestion; maxCandidatesPerTracker keeps the review card readable.
const (
	minKeepScore            = 0.35
	maxCandidatesPerTracker = 3
	perRequestTimeout       = 15 * time.Second

	// maxIDChecks is how many search hits a scan asks for their cross links
	// when the scanned site can name the tracker's other pages: one request
	// each on a cold record, and the right series is rarely ranked lower.
	maxIDChecks = 4

	// behindIDScore is what an id match scores when its site is behind the
	// tracker: the right series, still offered, but kept out of the bulk
	// accept. A site taking turns in the poller's rotation that answers with
	// an older chapter ends that poll on it (scheduler.pollTracker), so linking
	// one makes new chapters slower to find, not faster.
	behindIDScore = 0.9

	// behindTolerance is how far behind the tracker's chapter a site may be
	// and still count as in step: sites pick a chapter up hours apart.
	behindTolerance = 1.0

	// selfPublishedScore is the most a self-published candidate (a WEBTOON
	// Canvas title) scores. Anyone can post there under any title, and
	// re-uploads of other sites' series carry theirs exactly, so an exact
	// title is still offered for review but kept out of the bulk accept.
	selfPublishedScore = 0.9
)

// shutdownGrace is how long Close waits for a running scan to notice the
// cancelled context and return. It only has to cover unwinding an already
// aborted request, and the process is on its way out: waiting longer would
// hold up shutdown for nothing.
const shutdownGrace = 2 * time.Second

// Progress is a snapshot of one scan, running or finished, for the
// dashboard's polling indicator.
type Progress struct {
	// ProfileID is the profile that started the scan. A scan walks that
	// profile's trackers only, so its progress, its Stop and its result are
	// that profile's alone: shown to every profile, a second profile's page
	// offered a Stop that cut the first one's scan short and then reported
	// that scan as its own last result.
	ProfileID int64
	Running   bool
	// Starting is a scan that has not counted its trackers yet. Total is not
	// known until then, and the "0/0 series checked" it rendered read as a
	// scan that had found nothing to do.
	Starting   bool
	SourceID   int64
	SourceName string
	Total      int
	Done       int
	// WithCandidates counts scanned trackers that yielded at least one
	// suggestion; the rest land in the queue's "no candidate found" section.
	WithCandidates int
	// SearchFailed counts scanned trackers whose search of the source failed
	// and turned up nothing. Their stored candidates were left as they were:
	// a search that never ran says nothing about what the source has.
	// LastError carries the same count in words, which is how it reaches the
	// status line.
	SearchFailed int
	// Replacements counts linked trackers whose stored link on the source a
	// cross link contradicts: each is offered in the queue as a replacement.
	Replacements int
	StartedAt    time.Time
	FinishedAt   *time.Time
	LastError    string
	// Stopped records that the user cut the scan short; what was already
	// stored stays stored, the rest simply was not visited.
	Stopped bool
	// Stopping is a running scan the user asked to stop. Stop only raises a
	// flag the walk checks between trackers, and the tracker in flight can
	// take an aggregator lookup, several searches and a resolve; without this
	// the status kept reading "Scanning" with a Stop button that seemed to do
	// nothing.
	Stopping bool
}

// ErrScanRunning is Start's refusal while the same profile's scan is running,
// including one still finishing its current tracker after Stop.
var ErrScanRunning = errors.New("a link scan is already running")

// ErrScanRunningElsewhere is Start's refusal while another profile's scan is
// running. Only one scan runs at a time whoever starts it — two would share
// the sites' pacing — but that profile is the only one that can stop it, so
// the refused one is told to wait rather than shown a scan it cannot act on.
var ErrScanRunningElsewhere = errors.New("another profile's link scan is running")

// Status is one profile's view of the scanner.
type Status struct {
	// Progress is the profile's own scan: the one running, or the last one it
	// finished. The zero value when it has not scanned since the process
	// started.
	Progress Progress
	// BusyElsewhere reports a scan another profile started, running now: this
	// profile cannot start one until it ends, and gets no Stop for it.
	BusyElsewhere bool
}

// suggestionStore takes the context-carrying repository methods: a scan writes
// from a background goroutine against a one-connection pool, so a statement
// left waiting for that connection while the process shuts down would hang
// with nothing to report it.
type suggestionStore interface {
	ListScanTargets(ctx context.Context, profileID int64, sourceID int64, filter repository.LinkScanFilter) ([]repository.LinkScanTarget, error)
	ListLinkedScanTargets(ctx context.Context, profileID int64, sourceID int64, filter repository.LinkScanFilter) ([]repository.LinkScanTarget, error)
	ReplacePendingSuggestions(ctx context.Context, trackerID int64, sourceID int64, suggestions []repository.LinkSuggestion) error
	ReplacePendingReplacement(ctx context.Context, trackerID int64, sourceID int64, suggestion *repository.LinkSuggestion) error
	DecidedCandidateURLs(ctx context.Context, trackerID int64, sourceID int64) ([]string, error)
	MergeRelatedTitles(ctx context.Context, trackerID int64, titles []string) error
}

// AidLookup is the metadata aggregator consulted per tracker before searching
// the source itself — in production, MangaBaka. A confirmed record contributes
// every alternate title the series has (better scoring, better queries) and
// the series' MangaUpdates id (an exact link instead of a fuzzy search). It is
// read by id when one of the tracker's sites links the record, by title
// otherwise.
type AidLookup interface {
	Search(ctx context.Context, query string, limit int) ([]mangabaka.Series, error)
	SeriesByID(ctx context.Context, id int64) (*mangabaka.Series, error)
}

type Scanner struct {
	store    suggestionStore
	registry *connectors.Registry
	aid      AidLookup
	logger   *slog.Logger

	// The scanner's own lifetime, not any request's. Every scan and every
	// request it makes hangs off this context, so Close cuts the whole scan
	// loose at once — without it a scan kept issuing requests and writing
	// rows while the process was already tearing the database down.
	lifetime context.Context
	shutdown context.CancelFunc

	mu sync.Mutex
	// progress is the scan running now, or the last one to finish.
	progress Progress
	// finished keeps each profile's last finished scan, so a later scan by
	// another profile does not take over its "Last scan" line.
	finished      map[int64]Progress
	stopRequested bool
	// done is closed when the current scan's goroutine returns, so Close can
	// wait for it instead of racing the caller's db.Close().
	done chan struct{}
}

func NewScanner(store suggestionStore, registry *connectors.Registry, aid AidLookup, logger *slog.Logger) *Scanner {
	if logger == nil {
		logger = slog.Default()
	}
	lifetime, shutdown := context.WithCancel(context.Background())
	return &Scanner{
		store:    store,
		registry: registry,
		aid:      aid,
		logger:   logger,
		lifetime: lifetime,
		shutdown: shutdown,
		finished: map[int64]Progress{},
	}
}

// Close cancels any running scan and waits briefly for its goroutine to
// return. The app's shutdown hook calls it: a scan is not request-scoped, so
// nothing else would ever stop it, and the alternative is HTTP requests and
// database writes continuing against a process that is closing its database.
// Whatever the scan already stored stands. Idempotent.
func (s *Scanner) Close() {
	s.shutdown()

	s.mu.Lock()
	done := s.done
	s.mu.Unlock()
	if done == nil {
		return
	}

	select {
	case <-done:
	case <-time.After(shutdownGrace):
		s.logger.Warn("link scan did not stop within the shutdown grace period")
	}
}

// Start launches a scan in the background. Only one scan runs at a time — the
// second caller gets an error rather than a queue, because a scan walks an
// entire library against one site and two of them would defeat the pacing.
func (s *Scanner) Start(profileID int64, sourceID int64, sourceKey string, sourceName string, filter repository.LinkScanFilter) error {
	connector, ok := s.registry.Get(sourceKey)
	if !ok {
		return fmt.Errorf("no connector registered for source %q", sourceKey)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.progress.Running {
		if s.progress.ProfileID != profileID {
			return ErrScanRunningElsewhere
		}
		return ErrScanRunning
	}
	if s.lifetime.Err() != nil {
		// The process is shutting down; a scan launched now would be cancelled
		// on its first request anyway.
		return fmt.Errorf("the scanner is shutting down")
	}
	s.progress = Progress{
		ProfileID:  profileID,
		Running:    true,
		Starting:   true,
		SourceID:   sourceID,
		SourceName: sourceName,
		StartedAt:  time.Now().UTC(),
	}
	s.stopRequested = false
	done := make(chan struct{})
	s.done = done

	go s.run(s.lifetime, done, profileID, sourceID, connector, filter)
	return nil
}

// Stop asks profileID's running scan to wind down after the tracker it is on.
// Whatever it already stored stands — stopping is for "that's enough
// requests", not a rollback. It reports whether that profile had a scan to
// stop: a scan another profile started is not this one's to cut short.
func (s *Scanner) Stop(profileID int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.progress.Running || s.progress.ProfileID != profileID {
		return false
	}
	s.stopRequested = true
	return true
}

// StatusFor returns what profileID's Link Review shows: its own scan, and
// whether another profile's scan holds the scanner right now.
func (s *Scanner) StatusFor(profileID int64) Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.progress.Running && s.progress.ProfileID == profileID {
		progress := s.progress
		progress.Stopping = s.stopRequested
		return Status{Progress: progress}
	}
	return Status{
		Progress:      s.finished[profileID],
		BusyElsewhere: s.progress.Running,
	}
}

func (s *Scanner) shouldStop() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopRequested
}

func (s *Scanner) run(ctx context.Context, done chan struct{}, profileID int64, sourceID int64, connector connectors.Connector, filter repository.LinkScanFilter) {
	// Trackers skipped because their search failed, with the last cause. One
	// log line for the whole scan: a source that is cooling down fails every
	// tracker the same way, and a line each would bury everything else.
	searchFailed := 0
	var lastSearchErr error

	defer func() {
		if searchFailed > 0 {
			s.logger.Info("link scan left stored candidates untouched where the search failed",
				"source", connector.Key(), "trackers", searchFailed, "lastError", lastSearchErr)
		}

		s.mu.Lock()
		now := time.Now().UTC()
		s.progress.Running = false
		s.progress.Starting = false
		s.progress.FinishedAt = &now
		s.progress.Stopped = s.stopRequested
		s.finished[profileID] = s.progress
		s.mu.Unlock()
		close(done)
	}()

	targets, err := s.store.ListScanTargets(ctx, profileID, sourceID, filter)
	if err != nil {
		s.setError(fmt.Sprintf("load scan targets: %v", err))
		return
	}

	// The trackers already linked to the source are checked too, when some
	// linked site can name the source's page: a stored link its cross link
	// contradicts is offered for replacement. Without a site that could say,
	// there is nothing to check them against.
	var linked []repository.LinkScanTarget
	if s.crossLinkable(connector.Key()) {
		if linked, err = s.store.ListLinkedScanTargets(ctx, profileID, sourceID, filter); err != nil {
			s.setError(fmt.Sprintf("load linked trackers: %v", err))
			return
		}
	}

	s.mu.Lock()
	s.progress.Total = len(targets) + len(linked)
	s.progress.Starting = false
	s.mu.Unlock()

	for _, target := range targets {
		// The user's stop and the process's shutdown end the walk the same
		// way: no new work, and what is already stored stays stored.
		if s.shouldStop() || ctx.Err() != nil {
			return
		}

		decided, err := s.store.DecidedCandidateURLs(ctx, target.TrackerID, sourceID)
		if err != nil {
			// Not fatal: the store still refuses to reopen a decided candidate,
			// the tracker just loses the next-best hits that would have taken
			// its place.
			s.logger.Warn("link scan could not load decided candidates", "trackerId", target.TrackerID, "error", err)
		}

		suggestions, searchErr := s.findCandidates(ctx, connector, target, sourceID, decided)

		// A cancelled scan comes back from the searches above with nothing to
		// show for them, and storing that nothing would erase the candidates
		// this tracker already had. Shutdown must cost a scan, never data.
		if ctx.Err() != nil {
			return
		}

		if searchErr != nil && len(suggestions) == 0 {
			// The same rule for a search that failed on its own — a timeout, a
			// source cooling down, an HTTP error. It found nothing because it
			// did not run, and replacing with that nothing deleted every pending
			// candidate of every tracker a rescan of a struggling site walked
			// past. The tracker still counts as checked: the scan is done with
			// it, and what it had is what it keeps.
			searchFailed++
			lastSearchErr = searchErr
			s.noteSearchFailed(searchFailed, searchErr)
		} else if err := s.store.ReplacePendingSuggestions(ctx, target.TrackerID, sourceID, suggestions); err != nil {
			s.logger.Warn("link scan store failed", "trackerId", target.TrackerID, "error", err)
			s.setError(fmt.Sprintf("store suggestions: %v", err))
		}

		s.mu.Lock()
		s.progress.Done++
		if len(suggestions) > 0 {
			s.progress.WithCandidates++
		}
		s.mu.Unlock()
	}

	for _, target := range linked {
		if s.shouldStop() || ctx.Err() != nil {
			return
		}
		found := s.checkReplacement(ctx, connector, target, sourceID)
		s.mu.Lock()
		s.progress.Done++
		if found {
			s.progress.Replacements++
		}
		s.mu.Unlock()
	}
}

func (s *Scanner) setError(message string) {
	s.mu.Lock()
	s.progress.LastError = message
	s.mu.Unlock()
}

// maxSearchErrorLength keeps a connector's error — which can quote a whole
// URL or a response body — from pushing the status line off the page.
const maxSearchErrorLength = 160

// noteSearchFailed records that one more tracker was left as it was because
// its search failed. The count goes into LastError as well as SearchFailed:
// the status line renders LastError, during the scan and after it.
func (s *Scanner) noteSearchFailed(total int, cause error) {
	reason := []rune(strings.TrimSpace(cause.Error()))
	if len(reason) > maxSearchErrorLength {
		reason = append(reason[:maxSearchErrorLength], '…')
	}

	s.mu.Lock()
	s.progress.SearchFailed = total
	s.progress.LastError = fmt.Sprintf("%d series could not be searched and kept the candidates they had (last error: %s)", total, string(reason))
	s.mu.Unlock()
}

// findCandidates searches the source for one tracker and scores what comes
// back. Id evidence comes first, title matching after it:
//
//   - The tracker's linked sites that publish cross links are asked where else
//     the series lives. When one names the series' page on this source, that
//     page is the tracker's single candidate — an id match, not a title guess
//     (MangaFire naming its MangaDex page, say).
//   - The metadata aggregator is read next — by id when a cross link names its
//     record, by title otherwise. A confirmed record widens the title set
//     candidates are scored against, and on MangaUpdates it skips the fuzzy
//     search in favour of the record's exact series id.
//   - The search runs last. When this source itself publishes cross links,
//     the best hits are asked for theirs: a hit linking one of the tracker's
//     own pages is the series, one linking a different page on a site the
//     tracker is linked to is not, and is dropped.
//
// An id match on a site that takes turns in the poller's rotation is offered
// as exact only while it is in step with the tracker (see behindIDScore).
//
// decidedURLs are candidates the user already accepted or rejected for this
// tracker. They are dropped before ranking: left in, three rejected hits
// filled every slot, the store then skipped all three, and the fourth hit —
// often the right series — was thrown away along with the alternate-title
// queries that only run when nothing was found.
//
// The error is the last search of the source that failed, nil when every one
// it ran was answered. It comes back beside whatever the other searches found
// rather than instead of it: candidates are worth storing however they were
// reached, and only the caller can tell an empty result that means "the source
// has nothing" from one that means "the source was not asked".
func (s *Scanner) findCandidates(ctx context.Context, connector connectors.Connector, target repository.LinkScanTarget, sourceID int64, decidedURLs []string) ([]repository.LinkSuggestion, error) {
	wanted := append([]string{target.Title}, target.RelatedTitles...)

	decided := make(map[string]struct{}, len(decidedURLs))
	for _, url := range decidedURLs {
		decided[strings.TrimSpace(url)] = struct{}{}
	}

	links, _ := s.crossLinks(ctx, connector, target)

	// A linked site names the series' page here.
	if link, ok := links[connector.Key()]; ok {
		if suggestion := s.directSuggestion(ctx, connector, target, sourceID, link.URL); suggestion != nil {
			if _, done := decided[suggestion.CandidateURL]; !done {
				suggestion.Basis = link.from
				gateBehind(connector, target, suggestion)
				return []repository.LinkSuggestion{*suggestion}, nil
			}
		}
	}

	if aid := s.lookupAid(ctx, target, links); aid != nil {
		wanted = searchutil.UniqueNonEmpty(append(wanted, aid.Titles...))
		// Names learned from a confirmed record outlive this scan: they make
		// every future scan and dashboard search match better.
		if err := s.store.MergeRelatedTitles(ctx, target.TrackerID, aid.Titles); err != nil {
			s.logger.Warn("merge related titles failed", "trackerId", target.TrackerID, "error", err)
		}

		// A novel's record lends its titles to a manga tracker, never its
		// MangaUpdates entry: that is the novel's, and linking it is how nine
		// trackers ended up following light novels (found 2026-11-25).
		if connector.Key() == "mangaupdates" && (!aid.IsNovel() || readsProse(target)) {
			if suggestion := s.directSuggestion(ctx, connector, target, sourceID, aid.MangaUpdatesURL()); suggestion != nil {
				if _, done := decided[suggestion.CandidateURL]; !done {
					return []repository.LinkSuggestion{*suggestion}, nil
				}
			}
		}
	}

	// When this source publishes cross links of its own, a few more hits are
	// kept to be asked for them: the right series ranked fourth by title is
	// still found by id.
	reader, checkIDs := s.idChecker(connector, target)
	keep := maxCandidatesPerTracker
	if checkIDs {
		keep = maxIDChecks
	}

	queries := []string{target.Title}
	// A couple of alternate-title queries are enough of a second chance:
	// every extra query multiplies a full-library scan's request count.
	for _, alternate := range searchutil.FilterEnglishAlphabetNames(wanted) {
		if len(queries) >= 3 {
			break
		}
		if searchutil.Normalize(alternate) == searchutil.Normalize(target.Title) {
			continue
		}
		queries = append(queries, alternate)
	}

	seen := map[string]struct{}{}
	best := make([]repository.LinkSuggestion, 0, maxCandidatesPerTracker)
	var searchErr error
	for attempt, query := range queries {
		if attempt > 0 && len(best) > 0 {
			break
		}

		results, err := s.search(ctx, connector, query)
		if err != nil {
			// The next query still gets its chance: a title the site chokes
			// on does not make its alternates unsearchable.
			searchErr = err
			continue
		}
		for _, result := range results {
			url := strings.TrimSpace(result.URL)
			if url == "" {
				continue
			}
			if _, dup := seen[url]; dup {
				continue
			}
			seen[url] = struct{}{}
			if _, done := decided[url]; done {
				continue
			}

			score := ScoreCandidate(result.Title, wanted)
			if result.SelfPublished {
				score = min(score, selfPublishedScore)
			}
			if score < minKeepScore {
				continue
			}

			suggestion := repository.LinkSuggestion{
				TrackerID:      target.TrackerID,
				SourceID:       sourceID,
				CandidateURL:   url,
				CandidateTitle: strings.TrimSpace(result.Title),
				Score:          score,
			}
			if itemID := strings.TrimSpace(result.SourceItemID); itemID != "" {
				suggestion.CandidateItemID = &itemID
			}
			if cover := strings.TrimSpace(result.CoverImageURL); cover != "" {
				suggestion.CandidateCoverURL = &cover
			}
			suggestion.CandidateLatestChapter = result.LatestChapter
			suggestion.CandidateReleaseAt = result.LastUpdatedAt

			best = insertRanked(best, suggestion, keep)
		}
	}

	confirmed := false
	if checkIDs {
		best, confirmed = s.confirmByID(ctx, connector, reader, target, best)
	}
	if len(best) > maxCandidatesPerTracker {
		best = best[:maxCandidatesPerTracker]
	}

	// Resolve the top candidate so the review card can show its latest
	// chapter and release date next to the tracker's — that comparison is
	// what settles most ambiguous matches. Only the top one: resolving every
	// candidate would double or triple a full-library scan.
	if len(best) > 0 && best[0].CandidateLatestChapter == nil {
		if resolved := s.resolve(ctx, connector, best[0].CandidateURL); resolved != nil {
			best[0].CandidateLatestChapter = resolved.LatestChapter
			best[0].CandidateReleaseAt = resolved.LastUpdatedAt
			if best[0].CandidateCoverURL == nil {
				if cover := strings.TrimSpace(resolved.CoverImageURL); cover != "" {
					best[0].CandidateCoverURL = &cover
				}
			}
		}
	}
	if confirmed {
		gateBehind(connector, target, &best[0])
	}

	return best, searchErr
}

// crossLink is one page a linked site names for the series, with the key of
// the site that named it.
type crossLink struct {
	URL  string
	from string
}

// crossLinks asks the tracker's linked sites that publish cross links where
// else the series lives, keyed like connectors.CrossLinkReader's answers. Only
// readers that could name something this scan uses are asked: the scanned
// site, or the aggregator. The scanned site's own link is not asked about
// itself. The first site to name a key wins. complete is false when a site
// that was asked failed to answer: its silence then says nothing.
func (s *Scanner) crossLinks(parent context.Context, scanned connectors.Connector, target repository.LinkScanTarget) (links map[string]crossLink, complete bool) {
	links = map[string]crossLink{}
	complete = true
	for _, link := range target.Links {
		if link.SourceKey == scanned.Key() {
			continue
		}
		connector, ok := s.registry.Get(link.SourceKey)
		if !ok {
			continue
		}
		reader, ok := connector.(connectors.CrossLinkReader)
		if !ok {
			continue
		}
		useful := namesKey(reader, scanned.Key()) || (s.aid != nil && namesKey(reader, connectors.CrossLinkMangaBaka))
		if !useful {
			continue
		}

		ctx, cancel := context.WithTimeout(parent, perRequestTimeout)
		named, err := reader.CrossLinks(ctx, link.URL)
		cancel()
		if err != nil {
			s.logger.Debug("cross links unavailable", "trackerId", target.TrackerID, "source", link.SourceKey, "error", err)
			complete = false
			continue
		}
		for key, url := range named {
			if _, taken := links[key]; !taken && strings.TrimSpace(url) != "" {
				links[key] = crossLink{URL: strings.TrimSpace(url), from: link.SourceKey}
			}
		}
	}
	return links, complete
}

func namesKey(reader connectors.CrossLinkReader, key string) bool {
	for _, named := range reader.CrossLinkKeys() {
		if named == key {
			return true
		}
	}
	return false
}

// crossLinkable reports whether any registered site publishes cross links
// naming the given site: only then can a stored link to it be contradicted.
func (s *Scanner) crossLinkable(key string) bool {
	for _, connector := range s.registry.Connectors() {
		if reader, ok := connector.(connectors.CrossLinkReader); ok && namesKey(reader, key) {
			return true
		}
	}
	return false
}

// idChecker returns the scanned site as a cross link reader when its hits can
// be checked against the tracker: it names at least one site the tracker is
// linked to.
func (s *Scanner) idChecker(connector connectors.Connector, target repository.LinkScanTarget) (connectors.CrossLinkReader, bool) {
	reader, ok := connector.(connectors.CrossLinkReader)
	if !ok {
		return nil, false
	}
	for _, link := range target.Links {
		if namesKey(reader, link.SourceKey) {
			return reader, true
		}
	}
	return nil, false
}

// confirmByID asks the best hits, in rank order, for their cross links and
// compares them with the tracker's own links. The first hit that links one of
// the tracker's pages is the series: it comes back alone, exact, with the
// scanned site as its basis. A hit linking a different page on a site the
// tracker is linked to is another series and is dropped. Hits that say
// nothing either way — or could not be asked — stay as the title ranked them.
func (s *Scanner) confirmByID(parent context.Context, connector connectors.Connector, reader connectors.CrossLinkReader, target repository.LinkScanTarget, candidates []repository.LinkSuggestion) ([]repository.LinkSuggestion, bool) {
	kept := make([]repository.LinkSuggestion, 0, len(candidates))
	for index, candidate := range candidates {
		if index >= maxIDChecks {
			kept = append(kept, candidates[index:]...)
			break
		}
		ctx, cancel := context.WithTimeout(parent, perRequestTimeout)
		named, err := reader.CrossLinks(ctx, candidate.CandidateURL)
		cancel()
		if err != nil {
			s.logger.Debug("candidate cross links unavailable", "url", candidate.CandidateURL, "error", err)
			kept = append(kept, candidate)
			continue
		}
		switch s.compareLinks(target, named) {
		case linksAgree:
			candidate.Score = 1.0
			candidate.Basis = connector.Key()
			return []repository.LinkSuggestion{candidate}, true
		case linksDisagree:
			continue
		default:
			kept = append(kept, candidate)
		}
	}
	return kept, false
}

type linkVerdict int

const (
	linksSayNothing linkVerdict = iota
	linksAgree
	linksDisagree
)

// compareLinks checks a page's cross links against the tracker's own links:
// agree when any names a page the tracker is linked to, disagree when they
// name only other pages on sites the tracker is linked to.
func (s *Scanner) compareLinks(target repository.LinkScanTarget, named map[string]string) linkVerdict {
	verdict := linksSayNothing
	for key, url := range named {
		connector, ok := s.registry.Get(key)
		if !ok {
			continue
		}
		for _, link := range target.Links {
			if link.SourceKey != key {
				continue
			}
			if connectors.SameSeries(connector, url, link.URL) {
				return linksAgree
			}
			verdict = linksDisagree
		}
	}
	return verdict
}

// gateBehind keeps an id match out of the bulk accept while its site is
// behind the tracker, on a site that takes turns in the poller's rotation
// (see behindIDScore). A trailing feed like MangaUpdates is only ever a
// fallback, so lagging there costs nothing and the match stays exact.
func gateBehind(connector connectors.Connector, target repository.LinkScanTarget, suggestion *repository.LinkSuggestion) {
	if info, ok := connector.(connectors.PollRotationInfo); ok && info.TrailingChapterFeed() {
		return
	}
	if target.LatestKnownChapter == nil {
		return
	}
	if suggestion.CandidateLatestChapter == nil || *suggestion.CandidateLatestChapter < *target.LatestKnownChapter-behindTolerance {
		suggestion.Score = behindIDScore
	}
}

// checkReplacement compares a linked tracker's stored link on the source with
// the page its other sites name for it there. When they name another series,
// that page is resolved and stored as the tracker's replacement candidate;
// when they agree — or name nothing, having been asked — any pending
// replacement is withdrawn. It reports whether a replacement is on offer. A
// site that could not be asked, or a candidate that would not resolve, leaves
// what was stored before as it was: not knowing is not disagreeing.
func (s *Scanner) checkReplacement(ctx context.Context, connector connectors.Connector, target repository.LinkScanTarget, sourceID int64) bool {
	if len(target.CurrentLinks) == 0 {
		return false
	}
	links, complete := s.crossLinks(ctx, connector, target)
	link, named := links[connector.Key()]
	if !named {
		if complete {
			s.storeReplacement(ctx, target, sourceID, nil)
		}
		return false
	}
	if agreesWithStored(connector, target, link.URL) {
		s.storeReplacement(ctx, target, sourceID, nil)
		return false
	}

	resolved := s.resolve(ctx, connector, link.URL)
	if resolved == nil {
		return false
	}
	candidateURL := strings.TrimSpace(resolved.URL)
	if candidateURL == "" {
		candidateURL = link.URL
	}
	// The cross link may have been another spelling of the stored page that
	// only the resolve canonicalised.
	if agreesWithStored(connector, target, candidateURL) {
		s.storeReplacement(ctx, target, sourceID, nil)
		return false
	}

	// A candidate the reader already turned down — "keep my link" — stays
	// turned down, and is not counted as on offer.
	decided, err := s.store.DecidedCandidateURLs(ctx, target.TrackerID, sourceID)
	if err != nil {
		s.logger.Warn("link scan could not load decided candidates", "trackerId", target.TrackerID, "error", err)
	}
	for _, url := range decided {
		if strings.EqualFold(strings.TrimSpace(url), candidateURL) {
			s.storeReplacement(ctx, target, sourceID, nil)
			return false
		}
	}

	replaces := target.CurrentLinks[0]
	suggestion := repository.LinkSuggestion{
		TrackerID:              target.TrackerID,
		SourceID:               sourceID,
		CandidateURL:           candidateURL,
		CandidateTitle:         strings.TrimSpace(resolved.Title),
		CandidateLatestChapter: resolved.LatestChapter,
		CandidateReleaseAt:     resolved.LastUpdatedAt,
		Score:                  1.0,
		Basis:                  link.from,
		ReplacesURL:            &replaces,
	}
	if itemID := strings.TrimSpace(resolved.SourceItemID); itemID != "" {
		suggestion.CandidateItemID = &itemID
	}
	if cover := strings.TrimSpace(resolved.CoverImageURL); cover != "" {
		suggestion.CandidateCoverURL = &cover
	}
	s.storeReplacement(ctx, target, sourceID, &suggestion)
	return true
}

func agreesWithStored(connector connectors.Connector, target repository.LinkScanTarget, url string) bool {
	for _, current := range target.CurrentLinks {
		if connectors.SameSeries(connector, current, url) {
			return true
		}
	}
	return false
}

func (s *Scanner) storeReplacement(ctx context.Context, target repository.LinkScanTarget, sourceID int64, suggestion *repository.LinkSuggestion) {
	if ctx.Err() != nil {
		return
	}
	if err := s.store.ReplacePendingReplacement(ctx, target.TrackerID, sourceID, suggestion); err != nil {
		s.logger.Warn("link scan could not store a replacement", "trackerId", target.TrackerID, "error", err)
	}
}

// lookupAid asks the aggregator about the tracker and returns its record only
// when one of its titles is an exact normalized match for one of the
// tracker's — a wrong record would poison both the scoring set and the id
// link, so near matches are not good enough.
//
// A record a linked site names (links[mangabaka]) is read by id first. It
// still has to share a title: cross links name the work, not the edition, and
// an "(Official Colored)" tracker given the original's titles would then match
// the black-and-white original everywhere at the exact score. When it shares
// none, the title search decides as it always did.
//
// Among several records sharing a title, a light novel is passed over unless
// the tracker itself reads prose: a novel and its manga share every title,
// and the search lists the novel first as often as not.
func (s *Scanner) lookupAid(parent context.Context, target repository.LinkScanTarget, links map[string]crossLink) *mangabaka.Series {
	if s.aid == nil {
		return nil
	}

	trackerTitles := map[string]struct{}{}
	for _, title := range append([]string{target.Title}, target.RelatedTitles...) {
		if normalized := searchutil.Normalize(title); normalized != "" {
			trackerTitles[normalized] = struct{}{}
		}
	}
	sharesTitle := func(series mangabaka.Series) bool {
		for _, title := range series.Titles {
			if _, ok := trackerTitles[searchutil.Normalize(title)]; ok {
				return true
			}
		}
		return false
	}

	if link, ok := links[connectors.CrossLinkMangaBaka]; ok {
		if id, ok := mangabaka.SeriesIDFromURL(link.URL); ok {
			ctx, cancel := context.WithTimeout(parent, perRequestTimeout)
			series, err := s.aid.SeriesByID(ctx, id)
			cancel()
			switch {
			case err != nil:
				s.logger.Debug("aggregator lookup by id failed", "id", id, "error", err)
			case series != nil && sharesTitle(*series):
				return series
			}
		}
	}

	ctx, cancel := context.WithTimeout(parent, perRequestTimeout)
	defer cancel()

	results, err := s.aid.Search(ctx, target.Title, 8)
	if err != nil {
		s.logger.Debug("aggregator lookup failed", "title", target.Title, "error", err)
		return nil
	}

	readsProse := readsProse(target)
	var novel *mangabaka.Series
	for index, series := range results {
		if !sharesTitle(series) {
			continue
		}
		if series.IsNovel() && !readsProse {
			if novel == nil {
				novel = &results[index]
			}
			continue
		}
		return &results[index]
	}
	// Only a novel shares the title. Its titles are still the series' names,
	// but its MangaUpdates entry is the novel's: the caller does not link it
	// (see findCandidates).
	return novel
}

// readsProse reports a tracker that follows a novel: one linked to a site
// that hosts nothing else.
func readsProse(target repository.LinkScanTarget) bool {
	for _, link := range target.Links {
		if link.SourceKey == "freewebnovel" {
			return true
		}
	}
	return false
}

// directSuggestion resolves a known series URL on the source and wraps it as
// the tracker's single, exact suggestion. Returns nil when there is no URL or
// the source cannot confirm it, letting the caller fall back to searching.
func (s *Scanner) directSuggestion(ctx context.Context, connector connectors.Connector, target repository.LinkScanTarget, sourceID int64, url string) *repository.LinkSuggestion {
	if strings.TrimSpace(url) == "" {
		return nil
	}
	resolved := s.resolve(ctx, connector, url)
	if resolved == nil {
		return nil
	}

	suggestion := repository.LinkSuggestion{
		TrackerID:      target.TrackerID,
		SourceID:       sourceID,
		CandidateURL:   strings.TrimSpace(resolved.URL),
		CandidateTitle: strings.TrimSpace(resolved.Title),
		Score:          1.0,
	}
	if suggestion.CandidateURL == "" {
		suggestion.CandidateURL = url
	}
	if itemID := strings.TrimSpace(resolved.SourceItemID); itemID != "" {
		suggestion.CandidateItemID = &itemID
	}
	if cover := strings.TrimSpace(resolved.CoverImageURL); cover != "" {
		suggestion.CandidateCoverURL = &cover
	}
	suggestion.CandidateLatestChapter = resolved.LatestChapter
	suggestion.CandidateReleaseAt = resolved.LastUpdatedAt
	return &suggestion
}

// search runs one query against the source. The error is returned, not
// swallowed into an empty result: a search that failed and a search that
// matched nothing look the same as slices, and the caller clears a tracker's
// stored candidates on the second but must not on the first.
func (s *Scanner) search(parent context.Context, connector connectors.Connector, query string) ([]connectors.MangaResult, error) {
	ctx, cancel := context.WithTimeout(parent, perRequestTimeout)
	defer cancel()

	results, err := connector.SearchByTitle(ctx, query, 8)
	if err != nil {
		s.logger.Debug("link scan search failed", "query", query, "error", err)
		return nil, err
	}
	return results, nil
}

func (s *Scanner) resolve(parent context.Context, connector connectors.Connector, url string) *connectors.MangaResult {
	ctx, cancel := context.WithTimeout(parent, perRequestTimeout)
	defer cancel()

	result, err := connector.ResolveByURL(ctx, url)
	if err != nil {
		s.logger.Debug("link scan resolve failed", "url", url, "error", err)
		return nil
	}
	return result
}

// insertRanked keeps the slice sorted by score descending, capped at max.
func insertRanked(items []repository.LinkSuggestion, item repository.LinkSuggestion, max int) []repository.LinkSuggestion {
	position := len(items)
	for index, existing := range items {
		if item.Score > existing.Score {
			position = index
			break
		}
	}
	if position >= max {
		return items
	}

	items = append(items, repository.LinkSuggestion{})
	copy(items[position+1:], items[position:])
	items[position] = item
	if len(items) > max {
		items = items[:max]
	}
	return items
}
