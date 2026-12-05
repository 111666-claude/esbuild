package fs

import (
	"io/ioutil"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Repointing a symlink must change its ModKey even when the new target's
// followed "stat" metadata is identical (same size and modification time).
func TestModKeyChangesWhenSymlinkIsRepointed(t *testing.T) {
	dir, err := ioutil.TempDir("", "esbuild-modkey-symlink")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	a := filepath.Join(dir, "a.js")
	b := filepath.Join(dir, "b.js")
	link := filepath.Join(dir, "link.js")

	// Same size and mode so the followed ("stat") metadata can match
	if err := ioutil.WriteFile(a, []byte("AAAA"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := ioutil.WriteFile(b, []byte("BBBB"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(a, link); err != nil {
		t.Fatal(err)
	}

	old := time.Now().Add(-10 * time.Second)
	for _, p := range []string{a, b, link} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}

	key1, err := modKey(link)
	if err != nil {
		t.Fatal(err)
	}
	if !key1.symlink {
		t.Fatal("expected the first key to record that the path is a symlink")
	}

	// Re-reading the unchanged link must produce an identical key so stable
	// results stay cached.
	key1Again, err := modKey(link)
	if err != nil {
		t.Fatal(err)
	}
	if key1 != key1Again {
		t.Fatal("an unchanged symlink produced a different ModKey")
	}

	// Repoint the link at the second target and pin matching timestamps
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(b, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(b, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(link, old, old); err != nil {
		t.Fatal(err)
	}

	key2, err := modKey(link)
	if err != nil {
		t.Fatal(err)
	}
	if !key2.symlink {
		t.Fatal("expected the second key to record that the path is a symlink")
	}
	if key1 == key2 {
		t.Fatal("repointing the symlink did not change its ModKey")
	}
}

// A regular (non-symlink) file must not be flagged as a symlink.
func TestModKeyRegularFileIsNotSymlink(t *testing.T) {
	dir, err := ioutil.TempDir("", "esbuild-modkey-regular")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	f := filepath.Join(dir, "f.js")
	if err := ioutil.WriteFile(f, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(f, time.Now().Add(-10*time.Second), time.Now().Add(-10*time.Second)); err != nil {
		t.Fatal(err)
	}

	key, err := modKey(f)
	if err != nil {
		t.Fatal(err)
	}
	if key.symlink {
		t.Fatal("a regular file must not be recorded as a symlink")
	}
}
