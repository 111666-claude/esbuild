package api

// This file implements a polling file watcher for esbuild (i.e. it detects
// when files are changed by repeatedly checking their contents). Polling is
// used instead of more efficient platform-specific file system APIs because:
//
//   * Go's standard library doesn't have built-in APIs for file watching
//   * Using platform-specific APIs means using cgo, which I want to avoid
//   * Polling is cross-platform and esbuild needs to work on 20+ platforms
//   * Platform-specific APIs might be unreliable and could introduce bugs
//
// That said, this polling system is designed to use relatively little CPU vs.
// a more traditional polling system that scans the whole directory tree at
// once. The file system is still scanned regularly but each scan only checks
// a random subset of your files, which means a change to a file will be picked
// up soon after the change is made but not necessarily instantly.
//
// With the current heuristics, large projects should be completely scanned
// around every 2 seconds so in the worst case it could take up to 2 seconds
// for a change to be noticed. However, after a change has been noticed the
// change's path goes on a short list of recently changed paths which are
// checked on every scan, so further changes to recently changed files should
// be noticed almost instantly.
//
// In addition to the basic polling mechanism above, the watcher coalesces
// bursts of file system events (such as the multiple events generated when an
// editor saves and renames a file) into stable batches. Each batch is
// evaluated against a single immutable snapshot of the watch data, so a build
// can never be affected by events that arrived in the middle of it. At most
// one watch-triggered rebuild runs at a time and only the result of the newest
// batch is allowed to be published. A generation counter detects events that
// were missed while a rebuild was in progress (or while a rebuild was
// canceled) and triggers a controlled full recovery rebuild instead of
// publishing a result computed from a stale snapshot.

import (
	"fmt"
	"math/rand"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evanw/esbuild/internal/fs"
	"github.com/evanw/esbuild/internal/logger"
	"github.com/evanw/esbuild/internal/resolver"
)

// The time to wait between watch intervals
const watchIntervalSleep = 100 * time.Millisecond

// The maximum number of recently-edited items to check every interval
const maxRecentItemCount = 16

// The minimum number of non-recent items to check every interval
const minItemCountPerIter = 64

// The maximum number of intervals before a change is detected
const maxIntervalsBeforeUpdate = 20

// WatchBuildKind describes how a watch-triggered rebuild ended.
type WatchBuildKind uint8

const (
	// WatchBuildSuccess means the rebuild completed without errors and its
	// result was based on the latest file system snapshot.
	WatchBuildSuccess WatchBuildKind = iota

	// WatchBuildFailure means the rebuild ran to completion but the build
	// itself reported errors (e.g. a syntax error or a missing entry point).
	WatchBuildFailure

	// WatchBuildCanceled means the rebuild was canceled before it could
	// finish. Nothing computed by this rebuild was published, although any
	// caches it populated are retained for future builds.
	WatchBuildCanceled
)

// WatchBuildResult is the observable outcome of a single watch-triggered
// rebuild. It is delivered to observers registered with "observeBuild".
type WatchBuildResult struct {
	// Kind is the terminal state of the rebuild.
	Kind WatchBuildKind

	// ChangedPaths is the stable, de-duplicated and sorted set of paths that
	// triggered the rebuild, as observed against a single file snapshot. It
	// may be empty for a controlled full recovery rebuild.
	ChangedPaths []string

	// Result holds the public build result for successful and failed builds.
	// It is the zero value for canceled builds, whose results are never
	// published.
	Result BuildResult

	// Recovery is true when this rebuild was a controlled full recovery that
	// was scheduled because watch events may have been missed.
	Recovery bool

	// committedGeneration is the watcher generation observed immediately
	// after this rebuild committed its own watch data. It is zero for
	// canceled builds, which do not commit. The watcher compares it against
	// the current generation: a strictly newer current generation means some
	// other build committed after this one, making this result stale.
	committedGeneration uint64
}

type watcher struct {
	data              fs.WatchData
	fs                fs.FS
	rebuild           func() WatchBuildResult
	delayInMS         time.Duration
	recentItems       []string
	itemsToScan       []string
	mutex             sync.Mutex
	itemsPerIteration int
	shouldStop        int32
	shouldLog         bool
	useColor          logger.UseColor
	pathStyle         logger.PathStyle
	stopWaitGroup     sync.WaitGroup

	// generation is bumped every time new watch data is committed via
	// "setWatchData". The current generation identifies the newest snapshot.
	generation uint64

	// buildActive is true while a watch-triggered rebuild is running. Only
	// one watch-triggered rebuild may run at a time.
	buildActive bool

	// dirtyPaths accumulates paths that changed since the last batch was
	// scheduled. It is de-duplicated and sorted when a batch is created.
	dirtyPaths map[string]bool

	// dirtySince is when the first currently-pending dirty path was noticed.
	// The zero value means there is nothing pending.
	dirtySince time.Time

	// recoveryPending is true when a controlled full recovery rebuild must
	// run against the newest snapshot, even if no path currently looks dirty.
	// It is set when a rebuild was superseded by another build that committed
	// newer watch data while it was running, meaning an event may have been
	// missed. Recovery batches carry an empty changed-path list.
	recoveryPending bool

	// observers are notified, in registration order, of every terminal
	// watch-triggered rebuild. Registration and delivery are serialized by
	// "mutex" so that no observer can outlive a completed "stop()".
	observers []func(WatchBuildResult)
}

func (w *watcher) setWatchData(data fs.WatchData) {
	defer w.mutex.Unlock()
	w.mutex.Lock()

	// Print something for the end of the first build
	if w.shouldLog && w.data.Paths == nil {
		logger.PrintTextWithColor(os.Stderr, w.useColor, func(colors logger.Colors) string {
			var delay string
			if w.delayInMS > 0 {
				delay = fmt.Sprintf(" with a %dms delay", w.delayInMS)
			}
			return fmt.Sprintf("%s[watch] build finished, watching for changes%s...%s\n", colors.Dim, delay, colors.Reset)
		})
	}

	w.data = data
	w.generation++
	w.itemsToScan = w.itemsToScan[:0] // Reuse memory

	// Remove any recent items that weren't a part of the latest build
	end := 0
	for _, path := range w.recentItems {
		if data.Paths[path] != nil {
			w.recentItems[end] = path
			end++
		}
	}
	w.recentItems = w.recentItems[:end]
}

// currentGeneration returns the latest watch-data commit counter.
func (w *watcher) currentGeneration() uint64 {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	return w.generation
}

// observeBuild registers a function that is called with the observable
// outcome of every watch-triggered rebuild (success, failure, or
// cancellation). The returned function unregisters the observer. Repeated
// calls never accumulate observers: each registration can be removed
// exactly once, and "stop()" drains all of them.
//
// The callback runs on the watcher goroutine. It must not call into the
// owning context's blocking teardown (e.g. Dispose), because that teardown
// waits for the watcher goroutine to finish and would therefore deadlock;
// such work should be dispatched to another goroutine instead.
func (w *watcher) observeBuild(fn func(WatchBuildResult)) (cancel func()) {
	w.mutex.Lock()
	w.observers = append(w.observers, fn)
	index := len(w.observers) - 1
	var once sync.Once
	w.mutex.Unlock()

	return func() {
		once.Do(func() {
			w.mutex.Lock()
			// The observer may already have been removed, in which case the
			// stored slot is nil.
			if index < len(w.observers) && w.observers[index] != nil {
				w.observers[index] = nil
			}
			w.mutex.Unlock()
		})
	}
}

// notifyObservers fans an outcome out to every live observer. It must be
// called without holding w.mutex so that an observer can itself call back
// into the watcher without deadlocking.
func (w *watcher) notifyObservers(result WatchBuildResult) {
	w.mutex.Lock()
	observers := make([]func(WatchBuildResult), 0, len(w.observers))
	for _, fn := range w.observers {
		if fn != nil {
			observers = append(observers, fn)
		}
	}
	w.mutex.Unlock()

	for _, fn := range observers {
		fn(result)
	}
}

func (w *watcher) start() {
	w.stopWaitGroup.Add(1)

	go func() {
		// Note: Do not change these log messages without a breaking version change.
		// People want to run regexes over esbuild's stderr stream to look for these
		// messages instead of using esbuild's API.

		defer w.stopWaitGroup.Done()

		for atomic.LoadInt32(&w.shouldStop) == 0 {
			// Sleep for the watch interval
			time.Sleep(watchIntervalSleep)

			// Poll the file system and fold any newly noticed changes into the
			// pending batch. This does not itself start a rebuild. Recovery
			// batches (marked via "markRecoveryPending") don't need a poll.
			var recovery bool
			w.mutex.Lock()
			recovery = w.recoveryPendingLocked()
			w.mutex.Unlock()
			if !recovery {
				if absPath := w.tryToFindDirtyPath(); absPath != "" {
					w.addDirtyPath(absPath)
				}
			}

			// Nothing pending, or a rebuild is already in flight: wait for the
			// next interval. Events that arrive while a rebuild is running keep
			// accumulating in "dirtyPaths" for the next batch.
			w.mutex.Lock()
			shouldStop := atomic.LoadInt32(&w.shouldStop) != 0
			pending := len(w.dirtyPaths) > 0 || w.recoveryPending
			settled := pending && time.Since(w.dirtySince) >= w.delayInMS*time.Millisecond
			active := w.buildActive
			w.mutex.Unlock()

			if shouldStop || !pending || !settled || active {
				continue
			}

			w.runBatch()
		}
	}()
}

// addDirtyPath folds a newly noticed change into the pending batch.
func (w *watcher) addDirtyPath(absPath string) {
	w.mutex.Lock()
	if w.dirtyPaths == nil {
		w.dirtyPaths = make(map[string]bool)
	}
	if !w.dirtyPaths[absPath] {
		w.dirtyPaths[absPath] = true
		if w.dirtySince.IsZero() {
			w.dirtySince = time.Now()
		}
	}
	w.mutex.Unlock()
}

// recoveryPending reports whether a full recovery rebuild is queued. The
// caller must hold w.mutex.
func (w *watcher) recoveryPendingLocked() bool {
	return w.recoveryPending
}

// runBatch turns the accumulated dirty paths into a stable batch, runs a
// single watch-triggered rebuild for it, and publishes the outcome only if
// the batch still represents the newest file system state. It returns when
// the rebuild has fully completed, which keeps at most one watch-triggered
// rebuild in flight.
func (w *watcher) runBatch() {
	w.mutex.Lock()
	if atomic.LoadInt32(&w.shouldStop) != 0 || (len(w.dirtyPaths) == 0 && !w.recoveryPending) {
		w.mutex.Unlock()
		return
	}

	// Build a stable batch: de-duplicated paths in sorted order. The whole
	// batch is evaluated in a single rebuild so all affected modules are
	// computed from one consistent file state.
	paths := make([]string, 0, len(w.dirtyPaths))
	for path := range w.dirtyPaths {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	isRecovery := w.recoveryPending
	w.dirtyPaths = make(map[string]bool)
	w.dirtySince = time.Time{}
	w.recoveryPending = false
	w.buildActive = true
	w.mutex.Unlock()

	w.logBatchStarted(paths)

	outcome := w.rebuild()
	outcome.ChangedPaths = paths
	outcome.Recovery = isRecovery

	w.mutex.Lock()
	w.buildActive = false

	// A rebuild is stale only when another build committed watch data after
	// this one did. The rebuild reports its own post-commit generation in
	// "committedGeneration"; the current generation being strictly newer
	// proves a concurrent commit superseded this batch. A batch's own commit
	// advancing the counter from its starting generation is expected and does
	// not count as staleness.
	//
	// A canceled build commits nothing, so its committed generation is zero.
	// An unchanged current generation means nothing superseded it and its
	// cancellation is a genuine terminal outcome delivered to observers.
	stale := outcome.committedGeneration != 0 && w.generation > outcome.committedGeneration
	shouldStop := atomic.LoadInt32(&w.shouldStop) != 0
	w.mutex.Unlock()

	if stale {
		// Do not publish the stale result. Schedule a controlled full
		// recovery rebuild against the newest snapshot on the next interval.
		w.markRecoveryPending()
		if w.shouldLog {
			logger.PrintTextWithColor(os.Stderr, w.useColor, func(colors logger.Colors) string {
				return fmt.Sprintf("%s[watch] build result is stale, scheduling a full recovery build%s\n",
					colors.Dim, colors.Reset)
			})
		}
		return
	}

	if shouldStop {
		// The watcher is being disposed. Don't fan out to observers, which
		// may already be torn down.
		return
	}

	w.notifyObservers(outcome)
	w.logBatchFinished(outcome)
}

// markRecoveryPending forces a rebuild on the next interval even if no path
// currently looks dirty. The recovery batch has an empty changed-path list.
func (w *watcher) markRecoveryPending() {
	w.mutex.Lock()
	w.recoveryPending = true
	if w.dirtySince.IsZero() {
		w.dirtySince = time.Now()
	}
	w.mutex.Unlock()
}

func (w *watcher) logBatchStarted(paths []string) {
	if !w.shouldLog || len(paths) == 0 {
		return
	}
	logger.PrintTextWithColor(os.Stderr, w.useColor, func(colors logger.Colors) string {
		prettyPaths := resolver.MakePrettyPaths(w.fs, logger.Path{Text: paths[0], Namespace: "file"})
		return fmt.Sprintf("%s[watch] build started (change: %q)%s\n",
			colors.Dim, prettyPaths.Select(w.pathStyle), colors.Reset)
	})
}

func (w *watcher) logBatchFinished(result WatchBuildResult) {
	if !w.shouldLog {
		return
	}
	logger.PrintTextWithColor(os.Stderr, w.useColor, func(colors logger.Colors) string {
		// Success and failure both report the same stable "build finished"
		// line; the build's errors are emitted separately. Only cancellation,
		// which is a distinct observable state, gets its own line.
		if result.Kind == WatchBuildCanceled {
			return fmt.Sprintf("%s[watch] build canceled%s\n", colors.Dim, colors.Reset)
		}
		return fmt.Sprintf("%s[watch] build finished%s\n", colors.Dim, colors.Reset)
	})
}

func (w *watcher) stop() {
	atomic.StoreInt32(&w.shouldStop, 1)
	w.stopWaitGroup.Wait()

	// Drain observers after the loop has terminated so that no further
	// outcomes can be delivered. This makes resource release observable and
	// confirmable: once "stop()" returns, no registered function will run.
	w.mutex.Lock()
	w.observers = nil
	w.buildActive = false
	w.dirtyPaths = nil
	w.dirtySince = time.Time{}
	w.recoveryPending = false
	w.mutex.Unlock()
}

func (w *watcher) tryToFindDirtyPath() string {
	defer w.mutex.Unlock()
	w.mutex.Lock()

	// If we ran out of items to scan, fill the items back up in a random order
	if len(w.itemsToScan) == 0 {
		items := w.itemsToScan[:0] // Reuse memory
		for path := range w.data.Paths {
			items = append(items, path)
		}
		rand.Seed(time.Now().UnixNano())
		for i := int32(len(items) - 1); i > 0; i-- { // Fisher-Yates shuffle
			j := rand.Int31n(i + 1)
			items[i], items[j] = items[j], items[i]
		}
		w.itemsToScan = items

		// Determine how many items to check every iteration, rounded up
		perIter := (len(items) + maxIntervalsBeforeUpdate - 1) / maxIntervalsBeforeUpdate
		if perIter < minItemCountPerIter {
			perIter = minItemCountPerIter
		}
		w.itemsPerIteration = perIter
	}

	// Always check all recent items every iteration
	for i, path := range w.recentItems {
		if dirtyPath := w.data.Paths[path](); dirtyPath != "" {
			// Move this path to the back of the list (i.e. the "most recent" position)
			copy(w.recentItems[i:], w.recentItems[i+1:])
			w.recentItems[len(w.recentItems)-1] = path
			return dirtyPath
		}
	}

	// Check a constant number of items every iteration
	remainingCount := len(w.itemsToScan) - w.itemsPerIteration
	if remainingCount < 0 {
		remainingCount = 0
	}
	toCheck, remaining := w.itemsToScan[remainingCount:], w.itemsToScan[:remainingCount]
	w.itemsToScan = remaining

	// Check if any of the entries in this iteration have been modified
	for _, path := range toCheck {
		if dirtyPath := w.data.Paths[path](); dirtyPath != "" {
			// Mark this item as recent by adding it to the back of the list
			w.markRecent(path)
			return dirtyPath
		}
	}
	return ""
}

// markRecent appends a path to the short list of paths that are checked on
// every scan, evicting the oldest entry when the list is full. The caller
// must hold w.mutex.
func (w *watcher) markRecent(path string) {
	w.recentItems = append(w.recentItems, path)
	if len(w.recentItems) > maxRecentItemCount {
		// Remove items from the front of the list when we hit the limit
		copy(w.recentItems, w.recentItems[1:])
		w.recentItems = w.recentItems[:maxRecentItemCount]
	}
}
