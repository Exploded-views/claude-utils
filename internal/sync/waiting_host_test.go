package sync

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/MarimerLLC/claude-utils/internal/agecrypt"
	"github.com/MarimerLLC/claude-utils/internal/gitwt"
)

// write is a note written on this host as the daemon sees it: the file in the
// Claude tree, then the watcher's event.
func (h *ageHost) write(name, content string) {
	h.t.Helper()
	writeMem(h.t, h.roots.Claude, "p1", name, content)
	h.event(name, fsnotify.Write)
}

func (h *ageHost) event(name string, op fsnotify.Op) {
	h.t.Helper()
	p := filepath.Join(h.roots.Claude, "p1", "memory", name)
	if handled, err := h.loop.handleEvent(nil, h.roots, fsnotify.Event{Name: p, Op: op}); err != nil || !handled {
		h.t.Fatalf("event for %s: handled %v, %v", name, handled, err)
	}
}

func (h *ageHost) mirror(name string) string {
	return filepath.Join(h.roots.Mirror, "p1", "memory", name)
}

// kept is all this host holds of a note: its Claude copy, the mirror's, and the
// copies set aside next to that.
func (h *ageHost) kept(name string) string {
	h.t.Helper()
	all := h.claude(name)
	files, err := filepath.Glob(h.mirror(name) + "*")
	if err != nil {
		h.t.Fatal(err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			h.t.Fatal(err)
		}
		all += "\n" + string(b)
	}
	return all
}

func (h *ageHost) waits(when string) {
	h.t.Helper()
	if err := h.loop.flush(h.repo, h.roots, true); !errors.Is(err, agecrypt.ErrKeyless) {
		h.t.Fatalf("%s: flush = %v, want ErrKeyless", when, err)
	}
}

// A host that waits for its admission writes notes of its own, some under the
// same names as a member's. The admission still arrives, and nothing either
// side wrote is lost.
func TestAge_WaitingHostIsAdmittedAndItsNotesAreShared(t *testing.T) {
	for _, recorded := range []bool{false, true} { // whether a synced head is on record from before
		name := "new host"
		if recorded {
			name = "host with a synced head"
		}
		t.Run(name, func(t *testing.T) {
			origin := ageEnv(t)
			a := newAgeHost(t, origin, "aaa", true)
			a.edit("seed.md", "seed\n") // the key check needs one note
			if err := a.flushRetry(); err != nil {
				t.Fatal(err)
			}
			k := newAgeHost(t, origin, "kkk", false) // not a recipient
			if recorded {
				if err := recordHead(k.repo); err != nil {
					t.Fatal(err)
				}
			}
			k.waits("the daemon's first cycle")

			k.write("MEMORY.md", "- [k](k.md) from k\n")
			k.write("n.md", "text of k\n")
			k.write("mine.md", "only k has this\n")
			a.edit("MEMORY.md", "- [a](a.md) from a\n")
			a.edit("n.md", "text of a\n")
			if err := a.flushRetry(); err != nil {
				t.Fatal(err)
			}
			k.waits("a member pushed notes")
			if err := agecrypt.AddRecipient(a.repo, k.rcpt); err != nil {
				t.Fatal(err)
			}
			if err := a.flushRetry(); err != nil {
				t.Fatal(err)
			}
			if k.claude("n.md") != "text of k\n" || k.claude("mine.md") != "only k has this\n" || k.claude("MEMORY.md") != "- [k](k.md) from k\n" {
				t.Error("a note of the waiting host changed before its admission")
			}

			k.waits("the cycle that brings the admission")
			tip := strings.TrimSpace(mustGit(t, gitwt.New(origin), "rev-parse", "main"))
			if got := strings.TrimSpace(mustGit(t, k.repo, "rev-parse", "HEAD")); got != tip {
				t.Fatalf("the waiting host is at %s, origin at %s: the admission did not arrive", got, tip)
			}
			if err := agecrypt.AcceptRecipients(k.repo); err != nil { // the owner reviewed it
				t.Fatal(err)
			}
			k.loop.pullTick(k.repo, k.roots)

			if got := k.claude("mine.md"); got != "only k has this\n" {
				t.Errorf("mine.md after the admission: %q", got)
			}
			for note, sides := range map[string][]string{
				"MEMORY.md": {"from k", "from a"},
				"n.md":      {"text of k", "text of a"},
			} {
				for _, s := range sides {
					if !strings.Contains(k.kept(note), s) {
						t.Errorf("%s: %q is gone from the admitted host", note, s)
					}
				}
			}
			a.loop.pullTick(a.repo, a.roots)
			if got := a.claude("mine.md"); got != "only k has this\n" {
				t.Errorf("the note written while waiting did not reach the member: %q", got)
			}
			if !strings.Contains(a.claude("MEMORY.md"), "from k") {
				t.Error("the index line written while waiting did not reach the member")
			}

			// Admitted, its events are mirrored at once again.
			k.write("later.md", "after\n")
			if b, _ := os.ReadFile(k.mirror("later.md")); string(b) != "after\n" {
				t.Errorf("an event after the admission was not mirrored: %q", b)
			}
		})
	}
}

// A host taken out of the recipients leaves the sync repo's files alone, too: an
// edit or a delete there would stop every later pull.
func TestAge_RemovedHostMirrorsNoEvent(t *testing.T) {
	origin := ageEnv(t)
	a := newAgeHost(t, origin, "aaa", true)
	a.edit("n.md", "one\n")
	a.edit("o.md", "two\n")
	if err := a.flushRetry(); err != nil {
		t.Fatal(err)
	}
	k := newAgeHost(t, origin, "kkk", false)
	k.join(a)
	k.loop.pullTick(k.repo, k.roots) // brings the notes into the Claude tree
	if k.claude("n.md") != "one\n" || k.claude("o.md") != "two\n" {
		t.Fatal("setup: k has not got the notes")
	}
	if err := agecrypt.RemoveRecipient(a.repo, k.rcpt); err != nil {
		t.Fatal(err)
	}
	if err := a.flushRetry(); err != nil {
		t.Fatal(err)
	}
	_ = k.loop.flush(k.repo, k.roots, true) // pulls the removal; the edits below come before another cycle
	n, _ := os.ReadFile(k.mirror("n.md"))
	o, _ := os.ReadFile(k.mirror("o.md"))
	if len(n) == 0 || len(o) == 0 {
		t.Fatal("setup: the notes are not in the sync repo of the removed host")
	}

	k.write("n.md", "changed here\n")
	if err := os.Remove(filepath.Join(k.roots.Claude, "p1", "memory", "o.md")); err != nil {
		t.Fatal(err)
	}
	k.event("o.md", fsnotify.Remove)
	if b, _ := os.ReadFile(k.mirror("n.md")); string(b) != string(n) {
		t.Error("an edit was mirrored on a host that is no recipient")
	}
	if b, _ := os.ReadFile(k.mirror("o.md")); string(b) != string(o) {
		t.Error("a delete was mirrored on a host that is no recipient")
	}
	if got := k.claude("n.md"); got != "changed here\n" {
		t.Errorf("the note on disk: %q", got)
	}
	k.waits("after the edits")
}

// daemon starts this host's loop as the service does and returns what each
// cycle's flush said, and a stop that waits for its end.
func (h *ageHost) daemon(hold func() bool) (flushes chan error, stop func()) {
	h.t.Helper()
	cfg := h.loop.Cfg
	cfg.DebounceMs = 10
	loop := &Loop{Cfg: cfg, Branch: h.loop.Branch, Hostname: h.loop.Hostname, Hold: hold}
	flushes = make(chan error, 64)
	loop.OnFlush = func(_ bool, err error) { flushes <- err }
	ctx, cancel := context.WithCancel(context.Background())
	h.t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- loop.Run(ctx) }()
	awaitFlush(h.t, flushes, "startup flush")
	return flushes, func() {
		h.t.Helper()
		cancel()
		if err := <-done; err != nil {
			h.t.Fatal(err)
		}
	}
}

// Whatever cycle is the first after the admission, and whatever happened to the
// daemon while the host waited: the notes on disk are compared with the
// members' before a pull can write over them. A member has changed the same
// notes meanwhile; the cycle may end in a conflict that is told to the user, but
// neither text may be lost.
func TestAge_EveryFirstCycleAfterAdmissionKeepsBothSides(t *testing.T) {
	const late = "late text of k\n"
	edit := func(k *ageHost) {
		k.write("o.md", late)
		_ = k.loop.flush(k.repo, k.roots, true)
	}
	for _, c := range []struct {
		name    string
		waiting func(k *ageHost) // before the admission
		first   func(k *ageHost) // after it
		o       string           // o.md on this host afterwards
		pulled  bool             // a command that fast-forwards, such as join request, ran before the list was accepted
	}{
		{name: "a local edit", first: edit, o: late},
		{name: "two edits, then one more", o: late, first: func(k *ageHost) {
			k.write("o.md", "in between\n")
			edit(k)
			edit(k)
		}},
		{name: "the regular tick", first: func(k *ageHost) { k.loop.pullTick(k.repo, k.roots) }},
		{name: "a start", first: func(k *ageHost) {
			_, stop := k.daemon(nil)
			stop()
		}},
		{name: "a restart while waiting, then a local edit", o: late, first: edit, waiting: func(k *ageHost) {
			k.loop = &Loop{Cfg: k.loop.Cfg, Branch: k.loop.Branch, Hostname: k.loop.Hostname}
			k.loop.pullTick(k.repo, k.roots)
		}},
		{name: "a start while syncing is on hold, then a local edit", o: late, first: func(k *ageHost) {
			var free atomic.Bool
			flushes, stop := k.daemon(func() bool { return !free.Load() })
			free.Store(true)
			writeMem(k.t, k.roots.Claude, "p1", "o.md", late)
			awaitFlush(k.t, flushes, "flush after the edit")
			stop()
		}},
		{name: "a command that fast-forwarded the clone, then a local edit", o: late, first: edit, pulled: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			origin := ageEnv(t)
			a := newAgeHost(t, origin, "aaa", true)
			a.edit("seed.md", "seed\n")
			if err := a.flushRetry(); err != nil {
				t.Fatal(err)
			}
			k := newAgeHost(t, origin, "kkk", false)
			k.waits("the daemon's first cycle")
			k.write("n.md", "text of k\n")
			k.write("o.md", "early text of k\n")
			a.edit("n.md", "text of a\n")
			a.edit("o.md", "other text of a\n")
			if err := a.flushRetry(); err != nil {
				t.Fatal(err)
			}
			if c.waiting != nil {
				c.waiting(k)
			}
			if err := agecrypt.AddRecipient(a.repo, k.rcpt); err != nil {
				t.Fatal(err)
			}
			if err := a.flushRetry(); err != nil {
				t.Fatal(err)
			}
			k.waits("the cycle that brings the admission")
			accept := func() {
				if err := agecrypt.AcceptRecipients(k.repo); err != nil {
					t.Fatal(err)
				}
			}
			if !c.pulled {
				accept()
			}
			a.edit("n.md", "newer text of a\n")
			if err := a.flushRetry(); err != nil {
				t.Fatal(err)
			}
			if c.pulled {
				if err := agecrypt.SyncFromOrigin(k.repo); err != nil {
					t.Fatal(err)
				}
				accept()
			}

			c.first(k)
			if got := k.claude("n.md"); got != "text of k\n" {
				t.Errorf("n.md, written while waiting, is now %q", got)
			}
			want := c.o
			if want == "" {
				want = "early text of k\n"
			}
			if got := k.claude("o.md"); got != want {
				t.Errorf("o.md is now %q, want %q", got, want)
			}
			for _, s := range []string{"text of a\n", "newer text of a\n", "other text of a\n"} {
				if len(textAnywhere(t, k.repo, k.roots.Claude, s)) == 0 {
					t.Errorf("%q is gone from the admitted host", s)
				}
			}
		})
	}
}

// A note deleted while the host was out of the recipients is deleted for all
// once it is back, as after any time without syncing.
func TestAge_DeleteWhileWaitingIsSharedAfterReadmission(t *testing.T) {
	origin := ageEnv(t)
	a := newAgeHost(t, origin, "aaa", true)
	a.edit("n.md", "one\n")
	a.edit("o.md", "two\n")
	if err := a.flushRetry(); err != nil {
		t.Fatal(err)
	}
	k := newAgeHost(t, origin, "kkk", false)
	k.join(a)
	k.loop.pullTick(k.repo, k.roots)
	if k.claude("o.md") != "two\n" {
		t.Fatal("setup: k has not got the note")
	}
	if err := agecrypt.RemoveRecipient(a.repo, k.rcpt); err != nil {
		t.Fatal(err)
	}
	if err := a.flushRetry(); err != nil {
		t.Fatal(err)
	}
	_ = k.loop.flush(k.repo, k.roots, true) // pulls the removal
	k.waits("after the removal")
	if err := os.Remove(filepath.Join(k.roots.Claude, "p1", "memory", "o.md")); err != nil {
		t.Fatal(err)
	}
	k.event("o.md", fsnotify.Remove)
	k.loop.pullTick(k.repo, k.roots) // still waiting

	if err := agecrypt.AddRecipient(a.repo, k.rcpt); err != nil {
		t.Fatal(err)
	}
	if err := a.flushRetry(); err != nil {
		t.Fatal(err)
	}
	k.waits("the cycle that brings the admission")
	if err := agecrypt.AcceptRecipients(k.repo); err != nil {
		t.Fatal(err)
	}
	k.loop.pullTick(k.repo, k.roots)
	if got := k.claude("o.md"); got != "" {
		t.Errorf("the deleted note is back: %q", got)
	}
	if got := k.claude("n.md"); got != "one\n" {
		t.Errorf("the other note: %q", got)
	}
	a.loop.pullTick(a.repo, a.roots)
	if got := a.claude("o.md"); got != "" {
		t.Errorf("the delete did not reach the member: %q", got)
	}
}

// settle waits for a flush and then until none has followed for a while.
func settle(t *testing.T, flushes chan error, what string) {
	t.Helper()
	awaitFlush(t, flushes, what)
	for {
		select {
		case <-flushes:
		case <-time.After(2 * time.Second):
			return
		}
	}
}

// The same with the daemon running all the time and every cycle begun by an
// edit: the first one after the admission shares the delete as well.
func TestAge_DeleteWhileWaitingIsSharedByAnEditsCycle(t *testing.T) {
	origin := ageEnv(t)
	a := newAgeHost(t, origin, "aaa", true)
	a.edit("n.md", "one\n")
	a.edit("o.md", "two\n")
	if err := a.flushRetry(); err != nil {
		t.Fatal(err)
	}
	k := newAgeHost(t, origin, "kkk", false)
	k.join(a)
	k.loop.pullTick(k.repo, k.roots)
	if k.claude("o.md") != "two\n" {
		t.Fatal("setup: k has not got the note")
	}
	if err := agecrypt.RemoveRecipient(a.repo, k.rcpt); err != nil {
		t.Fatal(err)
	}
	if err := a.flushRetry(); err != nil {
		t.Fatal(err)
	}
	flushes, stop := k.daemon(nil) // its first cycle pulls the removal
	if err := os.Remove(filepath.Join(k.roots.Claude, "p1", "memory", "o.md")); err != nil {
		t.Fatal(err)
	}
	settle(t, flushes, "the delete's cycle")
	if err := agecrypt.AddRecipient(a.repo, k.rcpt); err != nil {
		t.Fatal(err)
	}
	if err := a.flushRetry(); err != nil {
		t.Fatal(err)
	}
	writeMem(t, k.roots.Claude, "p1", "k.md", "from k\n")
	settle(t, flushes, "the cycle that brings the admission")
	if err := agecrypt.AcceptRecipients(k.repo); err != nil {
		t.Fatal(err)
	}
	writeMem(t, k.roots.Claude, "p1", "k2.md", "from k too\n")
	settle(t, flushes, "the first cycle after the admission")
	stop()
	if got := k.claude("o.md"); got != "" {
		t.Errorf("the deleted note is back: %q", got)
	}
	a.loop.pullTick(a.repo, a.roots)
	if got := a.claude("o.md"); got != "" {
		t.Errorf("the delete did not reach the member: %q", got)
	}
	if a.claude("k.md") != "from k\n" || a.claude("k2.md") != "from k too\n" {
		t.Errorf("the notes written meanwhile did not reach the member: %q, %q", a.claude("k.md"), a.claude("k2.md"))
	}
}

// A start on hold checks no key in its first cycle; an edit after the hold must
// not be mirrored on a keyless host all the same.
func TestAge_KeylessHostStartedOnHoldMirrorsNoEvent(t *testing.T) {
	origin := ageEnv(t)
	a := newAgeHost(t, origin, "aaa", true)
	a.edit("seed.md", "seed\n")
	if err := a.flushRetry(); err != nil {
		t.Fatal(err)
	}
	k := newAgeHost(t, origin, "kkk", false)
	writeMem(t, k.roots.Claude, "p1", "n.md", "early\n") // so that the folder is watched
	var free atomic.Bool
	flushes, stop := k.daemon(func() bool { return !free.Load() })
	free.Store(true)
	writeMem(t, k.roots.Claude, "p1", "n.md", "text of k\n")
	awaitFlush(t, flushes, "flush after the edit")
	stop()
	if _, err := os.Stat(k.mirror("n.md")); err == nil {
		t.Error("an edit was mirrored on a keyless host")
	}
}
