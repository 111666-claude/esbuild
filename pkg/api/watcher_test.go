package api

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evanw/esbuild/internal/fs"
)

// newTestWatcher builds a watcher wired to a synthetic file system. Each
// entry in "files" maps an absolute path to a mutable version counter; the
// returned bump function increments a file's version, which its watch closure
// observes as a change. Logging is disabled so the test doesn't depend on a
// real terminal or path resolver.
func newTestWatcher(t *testing.T, files map[string]*int) (*watcher, func(string)) {
	t.Helper()

	paths := make(map[string]func() string, len(files))
	for path := range files {
		path := path
		version := files[path]
		seen := *version
		// This mirrors esbuild's real watch closures, which report a change
		// once and then re-baseline themselves to the newly observed state.
		paths[path] = func() string {
			if *version != seen {
				seen = *version
				return path
			}
			return ""
		}
	}

	w := &watcher{shouldLog: false}
	w.setWatchData(fs.WatchData{Paths: paths})

	mu := &sync.Mutex{}
	w.rebuild = func() WatchBuildResult {
		mu.Lock()
		defer mu.Unlock()
		return WatchBuildResult{Kind: WatchBuildSuccess}
	}
	return w, func(path string) {
		*files[path]++
	}
}

// pollOnce runs a single watch scan and folds any noticed change into the
// pending batch, mirroring one iteration of the real watch loop.
func (w *watcher) pollOnce() {
	if dirty := w.tryToFindDirtyPath(); dirty != "" {
		w.addDirtyPath(dirty)
	}
}

// waitUntil polls "cond" until it is true or the test deadline passes.
func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition was never met before the deadline")
}

func TestWatcherBatchesMultipleEvents(t *testing.T) {
	files := map[string]*int{
		"/a.js": new(int),
		"/b.js": new(int),
		"/c.js": new(int),
	}
	w, bump := newTestWatcher(t, files)

	var results []WatchBuildResult
	unobserve := w.observeBuild(func(r WatchBuildResult) {
		results = append(results, r)
	})
	defer unobserve()

	// Simulate an editor save/rename burst: three distinct paths change before
	// any rebuild is scheduled. They must collapse into one stable batch.
	bump("/a.js")
	bump("/b.js")
	bump("/c.js")
	for i := 0; i < 3; i++ {
		if dirty := w.tryToFindDirtyPath(); dirty != "" {
			w.addDirtyPath(dirty)
		}
	}

	// Run one batch synchronously, the way the watch loop would.
	w.runBatch()

	if len(results) != 1 {
		t.Fatalf("expected exactly one batched rebuild, got %d", len(results))
	}
	expected := []string{"/a.js", "/b.js", "/c.js"}
	if len(results[0].ChangedPaths) != len(expected) {
		t.Fatalf("expected %v, got %v", expected, results[0].ChangedPaths)
	}
	for i, path := range expected {
		if results[0].ChangedPaths[i] != path {
			t.Fatalf("expected sorted batch %v, got %v", expected, results[0].ChangedPaths)
		}
	}
	if results[0].Kind != WatchBuildSuccess {
		t.Fatalf("expected success, got kind %d", results[0].Kind)
	}
}

func TestWatcherOnlyNewestBatchPublishes(t *testing.T) {
	files := map[string]*int{"/a.js": new(int)}
	w, _ := newTestWatcher(t, files)

	// The first build commits, but a concurrent build commits again before
	// this batch reaches its freshness check. The current generation is then
	// strictly newer than this build's own committed generation, so the result
	// must be treated as stale.
	var published []WatchBuildKind
	w.rebuild = func() WatchBuildResult {
		// This build's own commit advances the counter to N.
		myGeneration := w.currentGeneration() + 1
		w.setWatchData(w.data)
		// A concurrent build commits once more, reaching N+1.
		w.setWatchData(w.data)
		return WatchBuildResult{Kind: WatchBuildSuccess, committedGeneration: myGeneration}
	}
	unobserve := w.observeBuild(func(r WatchBuildResult) {
		published = append(published, r.Kind)
	})
	defer unobserve()

	w.addDirtyPath("/a.js")
	w.runBatch()

	// The stale result must not have been published; a recovery is queued.
	if len(published) != 0 {
		t.Fatalf("stale batch was published, kinds=%v", published)
	}
	w.mutex.Lock()
	recovery := w.recoveryPending
	w.mutex.Unlock()
	if !recovery {
		t.Fatal("expected a controlled full recovery to be scheduled after a stale batch")
	}

	// The recovery rebuild is the newest commit and is published.
	w.rebuild = func() WatchBuildResult {
		w.setWatchData(w.data)
		return WatchBuildResult{
			Kind:                WatchBuildSuccess,
			committedGeneration: w.currentGeneration(),
		}
	}
	w.runBatch()
	if len(published) != 1 || published[0] != WatchBuildSuccess {
		t.Fatalf("expected the fresh recovery to publish once, got %v", published)
	}
}

func TestWatcherCanceledBuildRetainsSnapshotAndReportsCancellation(t *testing.T) {
	files := map[string]*int{"/a.js": new(int)}
	w, bump := newTestWatcher(t, files)

	var kinds []WatchBuildKind
	unobserve := w.observeBuild(func(r WatchBuildResult) {
		kinds = append(kinds, r.Kind)
	})
	defer unobserve()

	// A canceled build never commits watch data, so the generation must stay
	// fixed and the cancellation must be delivered as an observable outcome.
	generationBefore := w.generation
	w.rebuild = func() WatchBuildResult {
		return WatchBuildResult{Kind: WatchBuildCanceled}
	}
	bump("/a.js")
	w.pollOnce()
	w.runBatch()

	if w.generation != generationBefore {
		t.Fatal("a canceled build must not commit a new watch snapshot")
	}
	if len(kinds) != 1 || kinds[0] != WatchBuildCanceled {
		t.Fatalf("expected one cancellation outcome, got %v", kinds)
	}
}

func TestWatcherEventsDuringBuildSurviveBatchReset(t *testing.T) {
	files := map[string]*int{
		"/a.js": new(int),
		"/b.js": new(int),
	}
	w, bump := newTestWatcher(t, files)

	var batches [][]string
	unobserve := w.observeBuild(func(r WatchBuildResult) {
		batches = append(batches, append([]string(nil), r.ChangedPaths...))
	})
	defer unobserve()

	// First batch: only "/a.js" is dirty.
	bump("/a.js")
	w.pollOnce()

	// While the first build is "running", a change to "/b.js" arrives. It must
	// not be swallowed by the first batch's reset of dirtyPaths.
	buildGate := make(chan struct{})
	w.rebuild = func() WatchBuildResult {
		w.setWatchData(w.data)
		<-buildGate
		return WatchBuildResult{
			Kind:                WatchBuildSuccess,
			committedGeneration: w.currentGeneration(),
		}
	}

	// Drive the first batch in a goroutine so we can inject an event mid-build.
	ran := make(chan struct{})
	go func() {
		w.runBatch()
		close(ran)
	}()

	// Wait until the build is active and holding the gate, then inject a new
	// dirty event that belongs to the next batch.
	waitUntil(t, func() bool {
		w.mutex.Lock()
		active := w.buildActive
		w.mutex.Unlock()
		return active
	})
	bump("/b.js")
	w.addDirtyPath("/b.js")
	close(buildGate)
	<-ran

	// The second event must now drive a follow-up batch of its own.
	for i := 0; i < 100; i++ {
		w.mutex.Lock()
		pending := len(w.dirtyPaths) > 0
		w.mutex.Unlock()
		if !pending {
			break
		}
		w.pollOnce()
	}
	w.runBatch()

	if len(batches) < 2 {
		t.Fatalf("an event during a build must trigger a follow-up batch, got %d batches: %v", len(batches), batches)
	}
	first, second := batches[0], batches[1]
	if len(first) != 1 || first[0] != "/a.js" {
		t.Fatalf("first batch should contain only /a.js, got %v", first)
	}
	if len(second) != 1 || second[0] != "/b.js" {
		t.Fatalf("follow-up batch should contain the event seen during the build (/b.js), got %v", second)
	}
}

func TestWatcherFailureIsObservableAndStillCommits(t *testing.T) {
	files := map[string]*int{"/a.js": new(int)}
	w, bump := newTestWatcher(t, files)

	var got WatchBuildResult
	unobserve := w.observeBuild(func(r WatchBuildResult) {
		got = r
	})
	defer unobserve()

	// A failed build still commits watch data (so the offending file remains
	// watchable) and must be surfaced as a failure, not a cancellation.
	generationBefore := w.generation
	w.rebuild = func() WatchBuildResult {
		w.setWatchData(w.data)
		return WatchBuildResult{
			Kind:                WatchBuildFailure,
			Result:              BuildResult{Errors: []Message{{Text: "boom"}}},
			committedGeneration: w.currentGeneration(),
		}
	}
	bump("/a.js")
	w.pollOnce()
	w.runBatch()

	if got.Kind != WatchBuildFailure || len(got.Result.Errors) != 1 {
		t.Fatalf("expected an observable failure with one error, got %+v", got)
	}
	if w.generation <= generationBefore {
		t.Fatal("a failed build must still commit its watch snapshot")
	}
}

func TestWatcherMissedEventTriggersRecovery(t *testing.T) {
	files := map[string]*int{"/a.js": new(int)}
	w, _ := newTestWatcher(t, files)

	// Model a missed event: this batch's build commits at generation N, but an
	// event lands and another build commits at N+1 before the batch checks
	// freshness. The batch must not publish and must instead schedule a
	// controlled full recovery against the newest snapshot.
	var published int
	unobserve := w.observeBuild(func(r WatchBuildResult) {
		published++
	})
	defer unobserve()

	w.rebuild = func() WatchBuildResult {
		myGeneration := w.currentGeneration() + 1
		w.setWatchData(w.data) // This build's own commit
		w.setWatchData(w.data) // The missed event's build commits next
		return WatchBuildResult{Kind: WatchBuildSuccess, committedGeneration: myGeneration}
	}
	w.addDirtyPath("/a.js")
	w.runBatch()

	if published != 0 {
		t.Fatal("a build superseded by a newer commit must not publish")
	}
	w.mutex.Lock()
	recovery := w.recoveryPending
	w.mutex.Unlock()
	if !recovery {
		t.Fatal("expected recovery after detecting a missed watch event")
	}

	// The recovery build is the latest commit and carries the recovery flag.
	w.rebuild = func() WatchBuildResult {
		w.setWatchData(w.data)
		return WatchBuildResult{
			Kind:                WatchBuildSuccess,
			committedGeneration: w.currentGeneration(),
		}
	}
	w.runBatch()
	if published != 1 {
		t.Fatalf("expected the recovery build to publish once, got %d", published)
	}
	w.mutex.Lock()
	if w.recoveryPending {
		t.Fatal("recovery flag must clear once the recovery batch runs")
	}
	w.mutex.Unlock()
}

func TestWatcherObserversDoNotAccumulate(t *testing.T) {
	files := map[string]*int{"/a.js": new(int)}
	w, _ := newTestWatcher(t, files)

	var calls int
	cancels := make([]func(), 0, 50)
	for i := 0; i < 50; i++ {
		cancels = append(cancels, w.observeBuild(func(WatchBuildResult) {
			calls++
		}))
	}
	// Unregister every observer, some of them twice to prove idempotence.
	for i, cancel := range cancels {
		cancel()
		if i == 0 {
			cancel()
		}
	}

	w.addDirtyPath("/a.js")
	w.runBatch()
	if calls != 0 {
		t.Fatalf("unregistered observers must not run, got %d calls", calls)
	}

	w.mutex.Lock()
	slots := 0
	for _, fn := range w.observers {
		if fn != nil {
			slots++
		}
	}
	w.mutex.Unlock()
	if slots != 0 {
		t.Fatalf("expected no live observers, got %d", slots)
	}
}

func TestWatcherStopDrainsObserversAndIsIdempotent(t *testing.T) {
	files := map[string]*int{"/a.js": new(int)}
	w, bump := newTestWatcher(t, files)
	w.delayInMS = 0

	var delivered int
	w.observeBuild(func(WatchBuildResult) {
		delivered++
	})

	w.start()
	bump("/a.js")

	// Stopping must block until the loop has exited and must be safe to repeat.
	w.stop()
	w.stop()

	w.mutex.Lock()
	observers := w.observers
	active := w.buildActive
	w.mutex.Unlock()
	if observers != nil {
		t.Fatal("stop must drain the observer list so releases are confirmable")
	}
	if active {
		t.Fatal("no build may remain active after stop")
	}
	if atomic.LoadInt32(&w.shouldStop) == 0 {
		t.Fatal("stop flag must remain set")
	}

	// After stop, a queued change must never reach an observer.
	deliveredBefore := delivered
	bump("/a.js")
	w.pollOnce()
	w.runBatch()
	if delivered != deliveredBefore {
		t.Fatal("no outcome may be delivered after the watcher has stopped")
	}
}

func TestWatcherStartStopReleasesGoroutine(t *testing.T) {
	files := map[string]*int{"/a.js": new(int)}
	w, _ := newTestWatcher(t, files)

	// Repeated start/stop cycles must not leak goroutines or wait-group state.
	for i := 0; i < 5; i++ {
		atomic.StoreInt32(&w.shouldStop, 0)
		w.start()
		w.stop()
	}
	// If stop did not balance every start's Add(1), the wait group would panic
	// on reuse or this test would hang. Reaching here proves balanced cleanup.
}
