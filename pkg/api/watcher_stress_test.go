package api

import (
	"io/ioutil"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestWatchConcurrentStress hammers a watched context with concurrent edits,
// Rebuild, Cancel, and Dispose calls under the race detector. The goal is not
// to assert specific outputs but to prove there are no data races, deadlocks,
// or resource wedges when the new batching/generation machinery is stressed.
func TestWatchConcurrentStress(t *testing.T) {
	dir, err := ioutil.TempDir("", "esbuild-watch-stress")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	input := filepath.Join(dir, "in.js")
	outfile := filepath.Join(dir, "out.js")
	if err := ioutil.WriteFile(input, []byte("let x = 0\n"), 0644); err != nil {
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
	waitForInitialSnapshot(t, internal)

	// Keep an observer registered for the whole run; concurrent registration
	// and unregistration exercise the observer bookkeeping as well.
	var observeWg sync.WaitGroup
	stopObservers := make(chan struct{})
	for i := 0; i < 4; i++ {
		observeWg.Add(1)
		go func() {
			defer observeWg.Done()
			cancel := internal.watcher.observeBuild(func(WatchBuildResult) {})
			<-stopObservers
			cancel()
		}()
	}

	var wg sync.WaitGroup

	// Writers mutate the entry point continuously.
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 40; j++ {
				_ = ioutil.WriteFile(input, []byte("let v = 0\n"), 0644)
			}
		}()
	}

	// External rebuilds.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			ctx.Rebuild()
		}
	}()

	// Cancels.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			ctx.Cancel()
		}
	}()

	wg.Wait()

	// Dispose must return confirmably and be idempotent even after the storm.
	disposed := make(chan struct{})
	go func() {
		ctx.Dispose()
		ctx.Dispose()
		close(disposed)
	}()
	select {
	case <-disposed:
	case <-time.After(10 * time.Second):
		t.Fatal("Dispose() did not return after concurrent stress")
	}

	close(stopObservers)
	observeWg.Wait()

	internal.watcher.mutex.Lock()
	defer internal.watcher.mutex.Unlock()
	if internal.watcher.buildActive {
		t.Fatal("no build may remain active after dispose")
	}
}
