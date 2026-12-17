//go:build race

package mangafire

import "time"

// The race detector slows goja's run of the bundle by more than an order of
// magnitude: TestBundleReadsTheSitesKeys timed out at 20 s on the CI runner,
// against 1.3 s without it. Race builds of the tests give the run room;
// the server is never built with -race.
func init() {
	readKeysTimeout = 10 * time.Minute
}
