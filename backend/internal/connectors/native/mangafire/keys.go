package mangafire

import (
	"fmt"
	"sync"
	"time"
)

// keysRetryAfter is how long a failed key read is remembered before the
// bundle is run again. A run costs a second or two of CPU and a bundle that
// failed once fails the same way, so without it every request of a poll cycle
// would pay for its own failure.
const keysRetryAfter = 10 * time.Minute

// keySource hands out the API keys. They are compiled into the vendored
// bundle — the page's window.__config does not change them (any config, or
// none, reads the same keys) — so they are read once per process and change
// only with signer_bundle.js. When MangaFire ships a new build with new keys,
// the API answers key_retired and the bundle has to be refreshed (see
// signer_bundle.README.md); nothing read at run time can stand in for that.
type keySource struct {
	mu       sync.Mutex
	keys     *apiKeys
	err      error
	failedAt time.Time

	// read runs the bundle: readAPIKeys, or a stand-in in tests.
	read func() (*apiKeys, error)
}

// bundleKeys is shared by every connector in the process, so the bundle runs
// once however many are built.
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
