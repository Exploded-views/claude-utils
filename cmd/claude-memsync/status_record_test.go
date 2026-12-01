package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/MarimerLLC/claude-utils/internal/config"
	syncpkg "github.com/MarimerLLC/claude-utils/internal/sync"
)

// A dead loop whose error text starts with the hold prefix is a dead loop:
// the record says how it was written, not what the error text starts with.
func TestStatusRecord_DeadLoopNeverReadsAsAHold(t *testing.T) {
	cfg := config.Defaults()
	cfg.SyncDir = t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	fake := func(c context.Context, l *syncpkg.Loop) error {
		calls++
		if calls >= 2 {
			cancel()
		}
		return errors.New(heldMarker + "check failed, nothing syncs until it passes: spoofed by a dead loop")
	}
	superviseLoopWith(ctx, &syncpkg.Loop{Name: "x", Cfg: cfg}, nil, fake, time.Millisecond)
	b, err := os.ReadFile(loopFailedPath(cfg.SyncDir))
	if err != nil {
		t.Fatal(err)
	}
	if isHeldRecord(b) {
		t.Errorf("a dead loop's record reads as a hold: %q", b)
	}
	if l := loopFailedLine(b); !strings.HasPrefix(l, "loop stopped") {
		t.Errorf("status line = %q, want a dead loop's line", l)
	}
}

// A real hold, as awaitPrivate writes it, and one an older build wrote, both
// still read as holds.
func TestStatusRecord_HoldRecordsStillReadAsHolds(t *testing.T) {
	old := []byte("2026-11-01T00:00:00Z " + heldMarker + "check failed, nothing syncs until it passes: x\n")
	if !isHeldRecord(old) {
		t.Errorf("an older hold record must stay a hold (fail closed): %q", old)
	}
	if l := loopFailedLine(old); !strings.HasPrefix(l, "waiting for the private-only check") {
		t.Errorf("status line = %q", l)
	}
}

// status shows the record through the hook's sanitizer: no control or format
// character reaches the terminal.
func TestStatusRecord_LineHasNoControlOrFormatCharacters(t *testing.T) {
	rec := "2026-11-01T00:00:00Z died \x1b[31mred\x1b[0m ‮evil​⁦x\x00y\r\nsecond\tline\n"
	for _, in := range []string{rec, strings.Replace(rec, "died", heldMarker+"died", 1)} {
		l := loopFailedLine([]byte(in))
		for _, r := range l {
			if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
				t.Errorf("status line holds %U: %q", r, l)
				break
			}
		}
		if !strings.Contains(l, "second line") {
			t.Errorf("the text is kept, only the characters go: %q", l)
		}
	}
}
