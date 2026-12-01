package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// A hook killed between creating a marker's temp file and renaming it leaves
// <session>.held.<n>.tmp (or .heldback.<n>.tmp) behind. The next marker write
// removes the old ones and nothing else.
func TestMarkerTemp_NextWriteRemovesStaleTempFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "hook-markers")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	put := func(name string, age time.Time) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, age, age); err != nil {
			t.Fatal(err)
		}
		return p
	}
	stale := []string{
		put("sess-a.held.123456789.tmp", old),
		put("sess-a.heldback.987654321.tmp", old),
	}
	keep := []string{
		put("sess-b.held.555.tmp", time.Now()),     // a live writer's file
		put("notes.tmp", old),                      // not a marker temp name
		put("sess-c", old),                         // a session marker
		put("sess-c.held", old),                    // a held marker
		put("sess-c.held.abc.tmp", old),            // random part is digits only
		put("sess-c.held.12.tmp.keep", old),        // not ending in .tmp
		put("sess-c.heldback.12.tmp.bak", old),     // likewise
		put("sess-d.held.7.tmp.held.8.tmp.x", old), // likewise
	}
	asDir := filepath.Join(dir, "sess-e.held.99.tmp") // a directory, not a file
	if err := os.Mkdir(asDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(asDir, old, old); err != nil {
		t.Fatal(err)
	}
	keep = append(keep, asDir)
	if runtime.GOOS != "windows" {
		target := filepath.Join(t.TempDir(), "elsewhere")
		if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "sess-f.held.11.tmp")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		keep = append(keep, link, target)
	}

	writeMarker(filepath.Join(dir, "sess-new.held"), "digest\n")

	for _, p := range stale {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("stale temp file %s was not removed", filepath.Base(p))
		}
	}
	for _, p := range keep {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s must be left alone: %v", filepath.Base(p), err)
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "sess-new.held")); err != nil || string(b) != "digest\n" {
		t.Errorf("the marker itself = %q, %v", b, err)
	}
}
