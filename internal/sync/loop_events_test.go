package sync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MarimerLLC/claude-utils/internal/config"
)

// awaitFlush receives the next OnFlush result or fails after a generous bound.
// The bound only matters when the loop is broken; a healthy run never waits on it.
func awaitFlush(t *testing.T, flushes <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-flushes:
		return err
	case <-time.After(30 * time.Second):
		t.Fatalf("no flush: %s", what)
		return nil
	}
}

// awaitStart receives the first OnFlush result of a Run just started. A Run that
// ended meanwhile, as one without a file watcher does, fails with its error.
func awaitStart(t *testing.T, flushes, done <-chan error) error {
	t.Helper()
	flushed, broken := firstFlush(flushes, done, 30*time.Second)
	if broken != nil {
		t.Fatal(broken)
	}
	return flushed
}

func firstFlush(flushes, done <-chan error, limit time.Duration) (flushed, broken error) {
	select {
	case err := <-flushes:
		return err, nil
	case err := <-done: // too early, also with a flush before it
		return nil, fmt.Errorf("Run ended before the test ended it: %v", err)
	case <-time.After(limit):
		return nil, errors.New("no startup flush, and Run goes on")
	}
}

func TestFirstFlush_NamesTheErrorOfARunThatEnded(t *testing.T) {
	loop := &Loop{Cfg: config.Config{SyncDir: t.TempDir()}} // no git repo: Run ends at once
	flushes, done := make(chan error, 1), make(chan error, 1)
	loop.OnFlush = func(_ bool, err error) { flushes <- err }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { done <- loop.Run(ctx) }()
	if _, broken := firstFlush(flushes, done, 30*time.Second); broken == nil || !strings.Contains(broken.Error(), "is not a git repo") {
		t.Errorf("broken = %v, want Run's own error in it", broken)
	}

	if _, broken := firstFlush(flushes, done, time.Millisecond); broken == nil || !strings.Contains(broken.Error(), "Run goes on") {
		t.Errorf("neither a flush nor an end: broken = %v", broken)
	}

	want := errors.New("the flush failed")
	for range 20 { // both are there: select picks at random, and takes one only
		flushes <- want
		done <- nil
		got, broken := firstFlush(flushes, done, 30*time.Second)
		if broken == nil && (got != want || len(done) != 1) {
			t.Fatalf("a flush: got %v, %d end(s) left", got, len(done))
		}
		if broken != nil && len(flushes) != 1 {
			t.Fatal("an end took the flush too")
		}
		for len(flushes)+len(done) > 0 {
			select {
			case <-flushes:
			case <-done:
			}
		}
	}
}

// The daemon's watcher branches, driven deterministically. Run's event cases
// are otherwise reached only by whatever events the startup work happens to
// leave queued when a test cancels the context, and select picks at random
// between a ready event and a cancelled context.
//
// Handshake: an event the loop ignores is written first, then one it acts on.
// inotify delivers in order, so by the time the acted-on event's debounced
// flush reports, the ignored one has been dispatched too. The mirror copy
// appears before that flush, so each flush is checked for it.
func TestLoop_WatcherEventsDispatchDeterministically(t *testing.T) {
	f := newPullFixture(t, map[string]string{"note.md": "alpha\n"})
	captureLog(t)
	f.loop.Cfg.DebounceMs = 10
	flushes := make(chan error, 64)
	f.loop.OnFlush = func(_ bool, err error) { flushes <- err }
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel) // a failing test must not leave the loop running
	done := make(chan error, 1)
	go func() { done <- f.loop.Run(ctx) }()

	awaitStart(t, flushes, done) // the watcher is registered before it

	// Unhandled: outside <hash>/memory/, and an ignored dotfile in memory/.
	if err := os.WriteFile(filepath.Join(f.roots.Claude, "stray.txt"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	writeMem(t, f.roots.Claude, "p1", ".hidden", "x")
	// Handled: a new memory file.
	writeMem(t, f.roots.Claude, "p1", "new.md", "fresh\n")

	mirrored := filepath.Join(f.roots.Mirror, "p1", "memory", "new.md")
	deadline := time.Now().Add(time.Minute) // overall bound: flushes may keep coming without the copy
	for {
		if _, err := os.Stat(mirrored); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the new memory file never reached the mirror")
		}
		awaitFlush(t, flushes, "debounced flush after a memory file was written")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
