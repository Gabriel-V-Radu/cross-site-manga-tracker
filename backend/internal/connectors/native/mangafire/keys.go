package mangafire

import (
	"bytes"
	"context"
	"crypto/hmac"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"sync"
	"time"
)

// keysRetryAfter is how long a failed key read is remembered before it is
// tried again: the embedded bundle's (a run costs a second or two of CPU, and a
// bundle that failed once fails the same way) and the live site's (a page and a
// chunk fetched, lowered and run). Without it every request of a poll cycle
// would pay for its own failure.
const keysRetryAfter = 10 * time.Minute

// keySource hands out the API keys. A process starts with the ones compiled
// into the vendored bundle — the page's window.__config does not change them
// (any config, or none, reads the same keys) — and moves on to the live site's
// when MangaFire retires those (renew).
type keySource struct {
	mu       sync.Mutex
	keys     *apiKeys
	err      error
	failedAt time.Time

	// read runs the embedded bundle: readAPIKeys, or a stand-in in tests.
	read func() (*apiKeys, error)

	// renewMu lets one renewal run at a time: when MangaFire retires a key,
	// every request in flight learns it at once, and the live chunk is read
	// for the first of them only.
	renewMu       sync.Mutex
	renewErr      error
	renewFailedAt time.Time
}

// bundleKeys is shared by every connector in the process, so the bundle runs
// once however many are built, and a renewal serves them all.
var bundleKeys = &keySource{read: readAPIKeys}

func (source *keySource) get() (*apiKeys, error) {
	source.mu.Lock()
	defer source.mu.Unlock()

	if source.keys != nil {
		return source.keys, nil
	}
	if source.err != nil && time.Since(source.failedAt) < keysRetryAfter {
		return nil, source.err
	}
	keys, err := source.read()
	if err != nil {
		source.err, source.failedAt = fmt.Errorf("read mangafire api keys from signer_bundle.js (see signer_bundle.README.md): %w", err), time.Now()
		return nil, source.err
	}
	source.keys, source.err = keys, nil
	return keys, nil
}

// errSameKeys is a renewal that found the keys it was asked to replace: the
// live site still serves the chunk they came from.
var errSameKeys = errors.New("the live site's bundle carries the keys that were just refused")

// renew replaces stale, the keys a request was just refused with, by the ones
// fetch reads. A request that lost the race to another renewal gets the keys
// that one installed without fetching again, and a renewal that failed is
// remembered for keysRetryAfter so a poll cycle does not repeat it per request.
func (source *keySource) renew(stale *apiKeys, fetch func() (*apiKeys, error)) (*apiKeys, error) {
	source.renewMu.Lock()
	defer source.renewMu.Unlock()

	source.mu.Lock()
	current := source.keys
	source.mu.Unlock()
	if current != nil && current != stale {
		return current, nil
	}
	if source.renewErr != nil && time.Since(source.renewFailedAt) < keysRetryAfter {
		return nil, source.renewErr
	}

	fresh, err := fetch()
	if err == nil && stale != nil && fresh.id == stale.id && hmac.Equal(fresh.sign, stale.sign) {
		err = errSameKeys
	}
	if err != nil {
		source.renewErr, source.renewFailedAt = err, time.Now()
		return nil, err
	}

	source.mu.Lock()
	source.keys, source.err = fresh, nil
	source.mu.Unlock()
	source.renewErr = nil
	return fresh, nil
}

// signerChunkPattern finds the page's "polyfill" chunk, the one that carries
// the keys: a module preload and a script import name it, absolute (on the
// asset CDN) or relative.
var signerChunkPattern = regexp.MustCompile(`(?:https?:)?//[A-Za-z0-9.:-]+/[^"'\s<>]*?/polyfill-[\w-]+\.js|/[^"'\s<>]*?/polyfill-[\w-]+\.js`)

// findSignerChunk returns the absolute URL of the polyfill chunk a home page
// (fetched from home) loads.
func findSignerChunk(page []byte, home string) (string, error) {
	found := signerChunkPattern.Find(page)
	if found == nil {
		return "", errors.New("the home page names no polyfill chunk (the bundle's layout changed; see signer_bundle.README.md)")
	}
	base, err := url.Parse(home)
	if err != nil {
		return "", fmt.Errorf("parse base url: %w", err)
	}
	ref, err := url.Parse(string(found))
	if err != nil {
		return "", fmt.Errorf("parse chunk url %q: %w", found, err)
	}
	return base.ResolveReference(ref).String(), nil
}

// renewKeys replaces the keys a request was refused with by the live site's,
// for every connector in the process (see keySource.renew).
func (c *Connector) renewKeys(ctx context.Context, stale *apiKeys) (*apiKeys, error) {
	return c.keys.renew(stale, func() (*apiKeys, error) { return c.liveKeys(ctx) })
}

// liveKeys reads the keys the site hands its visitors now: it fetches the home
// page, finds the polyfill chunk it loads, lowers it like the vendored one and
// runs it. The chunk is someone else's code run unreviewed, which is why it
// runs where the vendored one does — goja, with no host access beyond the
// shim's stubs, interrupted after readKeysTimeout — and why the keys it yields
// are only kept if the API then accepts them (fetchAPI retries with them once,
// and trips the breaker if they are refused too).
func (c *Connector) liveKeys(ctx context.Context) (*apiKeys, error) {
	home := c.baseURL + "/"
	page, _, err := c.get(ctx, home, "text/html")
	if err != nil {
		return nil, fmt.Errorf("fetch the home page for its key bundle: %w", err)
	}
	chunkURL, err := findSignerChunk(page, home)
	if err != nil {
		return nil, err
	}

	chunk, _, err := c.get(ctx, chunkURL, "*/*")
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", chunkURL, err)
	}
	if !bytes.Contains(chunk, []byte("_readKeys")) {
		return nil, fmt.Errorf("%s does not carry _readKeys (the bundle's layout changed; see signer_bundle.README.md)", chunkURL)
	}
	lowered, err := lowerSignerBundle(string(chunk))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", chunkURL, err)
	}
	keys, err := readAPIKeysFromLowered(chunkURL, lowered)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", chunkURL, err)
	}
	slog.Info("mangafire read new api keys from the live site", "chunk", chunkURL, "keyId", keys.id)
	return keys, nil
}
