package connectors

import (
	"net"
	"strings"
)

// HostAllowed reports whether host is one of allowed or a subdomain of one
// ("www.mangafire.to" belongs to "mangafire.to"). It is the shared
// implementation behind every connector's URL-ownership check.
func HostAllowed(host string, allowed []string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return false
	}
	for _, candidate := range allowed {
		candidate = strings.ToLower(strings.TrimSpace(candidate))
		if candidate == "" {
			continue
		}
		if host == candidate || strings.HasSuffix(host, "."+candidate) {
			return true
		}
	}
	return false
}

// SameSite reports whether two hosts belong to the same site: equal, or
// sharing their last two DNS labels, so "www.webtoons.com" and
// "m.webtoons.com" match while "flamecomics.xyz" and "discord.com" do not.
// IP addresses only match themselves. Two labels is not the public-suffix
// rule (two "*.co.uk" hosts would match); that errs toward calling hosts the
// same site, never toward refusing one, and every site this app reads sits
// directly under a one-label suffix.
func SameSite(a, b string) bool {
	a = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(a)), ".")
	b = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(b)), ".")
	if a == b {
		return true
	}
	if a == "" || b == "" || net.ParseIP(a) != nil || net.ParseIP(b) != nil {
		return false
	}
	return siteDomain(a) == siteDomain(b)
}

// siteDomain is a host's last two DNS labels ("www.mgeko.cc" → "mgeko.cc").
func siteDomain(host string) string {
	labels := strings.Split(host, ".")
	if len(labels) <= 2 {
		return host
	}
	return strings.Join(labels[len(labels)-2:], ".")
}

// Reader ranks order a tracker's linked sources for chapter-link resolution
// (see SiteInfo.ReaderRank). Lower is better.
const (
	// ReaderRankOrigin marks origin scanlator sites: for their own series they
	// are where chapters appear before any aggregator mirrors them, and their
	// readers are the best of the chain.
	ReaderRankOrigin = 0
	// ReaderRankPreferred marks the aggregator whose reader the user chose to
	// read on ahead of the fresh aggregators: MangaFire, since 2026-12-18. It
	// is asked right after the origin sites; when it does not carry a chapter
	// yet, or cannot be reached, its turn passes to the tiers below as before.
	ReaderRankPreferred = 1
	// ReaderRankFreshAggregator marks aggregators fresh enough to beat the
	// default tier (English-only, same-day uploads).
	ReaderRankFreshAggregator = 2
	// ReaderRankDefault is every other readable site, kept in incoming order.
	ReaderRankDefault = 3
	// ReaderRankInfoFloor marks sources nobody wants to read on: they take
	// part in the chain only after every readable site and offline-built link
	// failed, valued because they always carry the chapter page.
	ReaderRankInfoFloor = 4
)

// SiteInfo is the optional metadata a connector publishes about the site it
// reads. The registry uses Hosts to map URLs and host-shaped keys to
// connectors; the dashboard's reading chain uses ReaderRank to order linked
// sources.
type SiteInfo interface {
	// Hosts returns every hostname the connector claims, including historical
	// domains and any API hosts that should map back to it. Subdomains of a
	// listed host are covered automatically (HostAllowed).
	Hosts() []string
	// HomeURL is the canonical site root, e.g. "https://mangafire.to".
	HomeURL() string
	// ReaderRank orders the site in the reading chain; one of the ReaderRank*
	// constants.
	ReaderRank() int
}

// PollRotationInfo is optional metadata for the poller, which rotates each
// tracker's check across its linked sites. A connector that does not
// implement it takes turns like any other.
type PollRotationInfo interface {
	// TrailingChapterFeed reports that the site learns of a chapter only
	// after the sites that host it publish it (MangaUpdates indexes releases
	// once they are posted, and freezes on licensed series). Such a site
	// never gets a turn of its own, since asking it first would only ever
	// report a chapter later than the hosts do; the poller still falls back
	// to it when nothing else answers.
	TrailingChapterFeed() bool
}
