package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func skipNoUnixModes(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symlinks and permission bits differ on Windows")
	}
}

// The hook-markers directory is checked before a marker goes in it: a real
// directory wider than 0700 is tightened, and a symlink is not written through.
func TestMarkerDir_WriteMarkerTightensAWiderDirectory(t *testing.T) {
	skipNoUnixModes(t)
	dir := filepath.Join(t.TempDir(), "hook-markers")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeMarker(filepath.Join(dir, "s.held"), "d\n")
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("directory mode = %v, %v; want 0700", fi.Mode().Perm(), err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "s.held")); err != nil || string(b) != "d\n" {
		t.Errorf("marker = %q, %v", b, err)
	}
}

func TestMarkerDir_WriteMarkerSkipsASymlinkedDirectory(t *testing.T) {
	skipNoUnixModes(t)
	base := t.TempDir()
	target := filepath.Join(base, "elsewhere")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "hook-markers")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	writeMarker(filepath.Join(link, "s.held"), "d\n")
	if ents, _ := os.ReadDir(target); len(ents) != 0 {
		t.Errorf("a marker was written through the symlink: %v", ents)
	}
	if fi, _ := os.Stat(target); fi.Mode().Perm() != 0o755 {
		t.Errorf("the symlink's target was chmodded to %v", fi.Mode().Perm())
	}
}

func TestMarkerDir_WriteMarkerCreatesAMissingDirectoryAt0700(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".state", "hook-markers")
	writeMarker(filepath.Join(dir, "s.held"), "d\n")
	if b, err := os.ReadFile(filepath.Join(dir, "s.held")); err != nil || string(b) != "d\n" {
		t.Fatalf("marker = %q, %v", b, err)
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("directory mode = %v, %v; want 0700", fi.Mode().Perm(), err)
		}
	}
}

// Through the whole hook: the held alert still goes out, and no marker lands
// in the directory a symlink points at; a wider real directory is tightened.
func TestMarkerDir_HookDoesNotWriteThroughASymlink(t *testing.T) {
	skipNoUnixModes(t)
	cfgPath, _ := changesRepo(t)
	cfg, err := loadDistillConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	writeRecord(t, cfgPath, "2026-10-26T02:50:29Z "+heldMarker+"check failed\n")
	target := t.TempDir()
	dir := filepath.Join(cfg.SyncDir, ".state", "hook-markers")
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, dir); err != nil {
		t.Fatal(err)
	}
	in := hookJSON("sess-link", "/home/alice/src/app", "UserPromptSubmit")
	_, out, _ := runHook(t, in, "--config", cfgPath, "--hook")
	if !strings.Contains(hookContext(t, out), "is HELD") {
		t.Errorf("the held alert must still go out: %q", out)
	}
	if ents, _ := os.ReadDir(target); len(ents) != 0 {
		t.Errorf("the hook wrote through the symlink: %v", ents)
	}
}

// The skip line is on stderr as one line, and a chmod that fails says so
// instead of calling the directory not plain.
func TestMarkerDir_HookSaysWhyItSkippedARepo(t *testing.T) {
	skipNoUnixModes(t)
	cfgPath, _ := changesRepo(t)
	cfg, err := loadDistillConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cfg.SyncDir, ".state", "hook-markers")
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), dir); err != nil {
		t.Fatal(err)
	}
	in := hookJSON("sess-why", "/home/alice/src/app", "UserPromptSubmit")
	_, _, errs := runHook(t, in, "--config", cfgPath, "--hook")
	if !strings.Contains(errs, "is not a plain directory; skipped") || strings.Count(strings.TrimRight(errs, "\n"), "\n") != 0 {
		t.Errorf("stderr = %q; want one line saying the directory is not a plain directory", errs)
	}

	// A real but wide directory whose chmod fails.
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	old := markerChmod
	markerChmod = func(string, os.FileMode) error { return os.ErrPermission }
	t.Cleanup(func() { markerChmod = old })
	_, _, errs = runHook(t, in, "--config", cfgPath, "--hook")
	if !strings.Contains(errs, "chmod") || strings.Contains(errs, "not a plain directory") {
		t.Errorf("stderr = %q; want a chmod failure line, not the not-plain wording", errs)
	}
}

func TestMarkerDir_HookTightensAWiderDirectory(t *testing.T) {
	skipNoUnixModes(t)
	cfgPath, _ := changesRepo(t)
	cfg, err := loadDistillConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cfg.SyncDir, ".state", "hook-markers")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	in := hookJSON("sess-wide", "/home/alice/src/app", "UserPromptSubmit")
	runHook(t, in, "--config", cfgPath, "--hook")
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("directory mode = %v, %v; want 0700", fi.Mode().Perm(), err)
	}
}
