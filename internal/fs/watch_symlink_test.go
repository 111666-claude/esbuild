package fs

import (
	"io/ioutil"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// This exercises watch-mode tracking of symbolic links. A symbolic link that is
// repointed at a different target must invalidate the build even though its
// entry name and presence are unchanged, while an unchanged link must not.
func TestWatchDataSymlinkTracking(t *testing.T) {
	dir, err := ioutil.TempDir("", "esbuild-wsym")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	a := filepath.Join(dir, "a")
	b := filepath.Join(dir, "b")
	for _, d := range []string{a, b} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(dir, "pkg")
	if err := os.Symlink(a, link); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-10 * time.Second)
	if err := os.Chtimes(link, old, old); err != nil {
		t.Fatal(err)
	}

	theFS, err := RealFS(RealFSOptions{AbsWorkingDir: dir, WantWatchData: true})
	if err != nil {
		t.Fatal(err)
	}
	rfs := theFS.(*zipFS).inner.(*realFS)

	// Observe the directory entry and resolve its symbolic-link target, as the
	// resolver does when following links.
	entries, _, _ := rfs.ReadDirectory(dir)
	entry, _ := entries.Get("pkg")
	if entry == nil {
		t.Fatal("no pkg entry")
	}
	if target := entry.Symlink(rfs); target != a {
		t.Fatalf("expected target %q, got %q", a, target)
	}

	// The resolved target must have been recorded for watch mode.
	rec := rfs.watchData[dir].accessedEntries
	rec.mutex.Lock()
	gotTarget, ok := rec.symlinkTargets["pkg"]
	rec.mutex.Unlock()
	if !ok || gotTarget != a {
		t.Fatalf("expected recorded symlink target %q, got %q (present=%v)", a, gotTarget, ok)
	}

	watchData := rfs.WatchData()
	dirWatcher := watchData.Paths[dir]
	if dirWatcher == nil {
		t.Fatal("no watcher registered for the directory")
	}

	// An unchanged link must not be reported as changed (stable results).
	if changed := dirWatcher(); changed != "" {
		t.Fatalf("unchanged symlink incorrectly reported as changed: %q", changed)
	}

	// Repoint the link at a different target while keeping its name and presence.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(b, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(link, old, old); err != nil {
		t.Fatal(err)
	}

	if changed := dirWatcher(); changed == "" {
		t.Fatal("repointing the symlink was not detected")
	} else if changed != link {
		t.Fatalf("expected changed path %q, got %q", link, changed)
	}
}

// A regular (non-symlink) entry must continue to behave exactly as before: it
// records an empty target and an unchanged entry does not invalidate anything.
func TestWatchDataRegularEntryStable(t *testing.T) {
	dir, err := ioutil.TempDir("", "esbuild-wreg")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	file := filepath.Join(dir, "f.js")
	if err := ioutil.WriteFile(file, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(file, time.Now().Add(-10*time.Second), time.Now().Add(-10*time.Second)); err != nil {
		t.Fatal(err)
	}

	theFS, err := RealFS(RealFSOptions{AbsWorkingDir: dir, WantWatchData: true})
	if err != nil {
		t.Fatal(err)
	}
	rfs := theFS.(*zipFS).inner.(*realFS)

	entries, _, _ := rfs.ReadDirectory(dir)
	entry, _ := entries.Get("f.js")
	if entry == nil {
		t.Fatal("no f.js entry")
	}
	if kind := entry.Kind(rfs); kind != FileEntry {
		t.Fatalf("expected a file entry, got %v", kind)
	}

	rec := rfs.watchData[dir].accessedEntries
	rec.mutex.Lock()
	target, ok := rec.symlinkTargets["f.js"]
	rec.mutex.Unlock()
	if !ok || target != "" {
		t.Fatalf("expected an empty recorded target for a regular file, got %q (present=%v)", target, ok)
	}

	if changed := rfs.WatchData().Paths[dir](); changed != "" {
		t.Fatalf("unchanged regular entry reported as changed: %q", changed)
	}
}
