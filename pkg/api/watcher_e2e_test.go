package api

import (
	"io/ioutil"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// waitForInitialSnapshot blocks until the first watch-mode build has
// committed watch data, which is what makes subsequent file events
// observable.
func waitForInitialSnapshot(t *testing.T, internal *internalContext) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		internal.watcher.mutex.Lock()
		ready := internal.watcher.data.Paths != nil && internal.watcher.generation > 0
		internal.watcher.mutex.Unlock()
		if ready {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("timed out waiting for the initial watch snapshot")
}

// waitForResult waits until the watcher has delivered at least "count"
// observable build outcomes, or fails the test after a deadline.
func waitForResult(t *testing.T, mu *sync.Mutex, got *[]WatchBuildResult, count int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(*got)
		mu.Unlock()
		if n >= count {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	t.Fatalf("timed out waiting for %d watch results, have %d: %+v", count, len(*got), *got)
}

// waitForOutfile polls until the output file contains "want" or the deadline
// passes.
func waitForOutfile(t *testing.T, outfile, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := ioutil.ReadFile(outfile); err == nil && string(data) == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	data, err := ioutil.ReadFile(outfile)
	t.Fatalf("outfile never became %q (last=%q err=%v)", want, string(data), err)
}

// TestWatchEndToEndLifecycle drives a real context through a successful edit,
// a syntax-error failure, a delete/restore cycle, and an explicit dispose.
// It asserts the observable success/failure kinds and confirms dispose fully
// tears the watcher down.
func TestWatchEndToEndLifecycle(t *testing.T) {
	dir, err := ioutil.TempDir("", "esbuild-watch-e2e")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	input := filepath.Join(dir, "in.js")
	outfile := filepath.Join(dir, "out.js")
	if err := ioutil.WriteFile(input, []byte("throw 1\n"), 0644); err != nil {
		t.Fatal(err)
	}

	ctx, ctxErr := Context(BuildOptions{
		EntryPoints: []string{input},
		Outfile:     outfile,
		LogLevel:    LogLevelSilent,
		Write:       true,
	})
	if ctxErr != nil {
		t.Fatalf("context creation failed: %+v", ctxErr.Errors)
	}
	internal := ctx.(*internalContext)

	if err := ctx.Watch(WatchOptions{}); err != nil {
		t.Fatalf("watch failed: %v", err)
	}

	// The initial watch-mode build runs through the plain Rebuild() path and
	// so is not a watcher batch. Wait for it to commit an initial watch
	// snapshot before registering an observer, so every outcome we collect
	// corresponds to a file-driven batch.
	waitForInitialSnapshot(t, internal)

	var mu sync.Mutex
	var outcomes []WatchBuildResult
	unobserve := internal.watcher.observeBuild(func(r WatchBuildResult) {
		mu.Lock()
		outcomes = append(outcomes, r)
		mu.Unlock()
	})
	defer unobserve()

	// First outcome: a successful rebuild after editing the entry point.
	if err := ioutil.WriteFile(input, []byte("throw 2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	waitForResult(t, &mu, &outcomes, 1)
	mu.Lock()
	if outcomes[0].Kind != WatchBuildSuccess || len(outcomes[0].ChangedPaths) == 0 {
		t.Fatalf("expected success with changed paths, got %+v", outcomes[0])
	}
	mu.Unlock()
	waitForOutfile(t, outfile, "throw 2;\n")

	// Second outcome: a failure after introducing a syntax error.
	if err := ioutil.WriteFile(input, []byte("throw 1 2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	waitForResult(t, &mu, &outcomes, 2)
	mu.Lock()
	if outcomes[1].Kind != WatchBuildFailure || len(outcomes[1].Result.Errors) == 0 {
		t.Fatalf("expected failure with errors, got %+v", outcomes[1])
	}
	mu.Unlock()

	// Third outcome: recovery back to success after fixing the file.
	if err := ioutil.WriteFile(input, []byte("throw 3\n"), 0644); err != nil {
		t.Fatal(err)
	}
	waitForResult(t, &mu, &outcomes, 3)
	mu.Lock()
	if outcomes[2].Kind != WatchBuildSuccess {
		t.Fatalf("expected recovery success, got %+v", outcomes[2])
	}
	mu.Unlock()
	waitForOutfile(t, outfile, "throw 3;\n")

	// Dispose must block until the watcher goroutine and any in-flight build
	// have fully stopped, and must be safe to call more than once.
	ctx.Dispose()
	ctx.Dispose()

	if atomic.LoadInt32(&internal.watcher.shouldStop) == 0 {
		t.Fatal("watcher must be stopped after dispose")
	}
	internal.watcher.mutex.Lock()
	if internal.watcher.observers != nil || internal.watcher.buildActive {
		t.Fatal("dispose must drain observers and leave no active build")
	}
	internal.watcher.mutex.Unlock()
}

// TestWatchCancellationIsConfirmableAndRecoverable verifies that Cancel()
// returns promptly (its resource release is confirmable by the caller), is
// safe to invoke when no build is active, and that the watcher keeps serving
// edits and converges to fresh output afterward. The precise cancellation
// of a held in-flight build is covered deterministically at the watcher unit
// level by TestWatcherCanceledBuildRetainsSnapshotAndReportsCancellation;
// here we assert the externally visible contract without depending on
// build-timing races.
func TestWatchCancellationIsConfirmableAndRecoverable(t *testing.T) {
	dir, err := ioutil.TempDir("", "esbuild-watch-cancel")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	input := filepath.Join(dir, "in.js")
	outfile := filepath.Join(dir, "out.js")
	if err := ioutil.WriteFile(input, []byte("throw 1\n"), 0644); err != nil {
		t.Fatal(err)
	}

	ctx, ctxErr := Context(BuildOptions{
		EntryPoints: []string{input},
		Outfile:     outfile,
		LogLevel:    LogLevelSilent,
		Write:       true,
	})
	if ctxErr != nil {
		t.Fatalf("context creation failed: %+v", ctxErr.Errors)
	}
	defer ctx.Dispose()
	internal := ctx.(*internalContext)

	if err := ctx.Watch(WatchOptions{}); err != nil {
		t.Fatalf("watch failed: %v", err)
	}
	waitForInitialSnapshot(t, internal)
	waitForOutfile(t, outfile, "throw 1;\n")

	// Repeated cancellation while idle must return promptly and never wedge
	// the watcher or leak an active build.
	done := make(chan struct{})
	go func() {
		ctx.Cancel()
		ctx.Cancel()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Cancel() did not return confirmably")
	}
	internal.mutex.Lock()
	active := internal.activeBuild != nil
	internal.mutex.Unlock()
	if active {
		t.Fatal("no build may remain active after Cancel() returns")
	}

	// After cancellation, the watcher must still service an edit end to end.
	if err := ioutil.WriteFile(input, []byte("throw 42\n"), 0644); err != nil {
		t.Fatal(err)
	}
	waitForOutfile(t, outfile, "throw 42;\n")

	// The caches that earlier (including any canceled) builds populated are
	// retained: the context's cache set is still wired into subsequent builds
	// rather than being dropped on cancellation.
	if internal.args.caches == nil {
		t.Fatal("the shared cache set must be retained across cancellation")
	}
}
