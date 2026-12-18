package handlers

import "time"

// FailCacheSpoolWrites makes every write to a read-through cache spool fail
// with err until restore runs. It stands in for a cache volume that runs out
// of space mid-copy, which a test cannot make a real disk do. Not for a
// parallel test: it replaces a package variable.
func FailCacheSpoolWrites(err error) (restore func()) {
	previous := wrapCacheSpool
	wrapCacheSpool = func(f spoolFile) spoolFile { return failingWrites{spoolFile: f, err: err} }
	return func() { wrapCacheSpool = previous }
}

// failingWrites is a spool whose every write fails.
type failingWrites struct {
	spoolFile
	err error
}

func (f failingWrites) Write([]byte) (int, error) { return 0, f.err }

// LimitStoreReads makes every read route built until restore runs allow n
// reads from the store at once. Not for a parallel test: it replaces a
// package variable.
func LimitStoreReads(n int) (restore func()) {
	previous := maxStoreReads
	maxStoreReads = n
	return func() { maxStoreReads = previous }
}

// LimitServeOnceWrites makes every response served from a spool that is not
// kept, until restore runs, take at most d to send, whatever its size. Not for
// a parallel test: it replaces package variables.
func LimitServeOnceWrites(d time.Duration) (restore func()) {
	previousTime, previousRate := serveOnceMinTime, serveOnceMinRate
	serveOnceMinTime, serveOnceMinRate = d, 0
	return func() { serveOnceMinTime, serveOnceMinRate = previousTime, previousRate }
}
