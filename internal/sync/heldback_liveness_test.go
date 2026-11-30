package sync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// These tests cover liveness: a note the scrub holds back must not stall sync.
// heldback_pull_test.go checks the held note's Claude copy is preserved; here
// the same scenarios must also keep the rest of the sync going (a peer's
// unrelated note arrives, a later clean local note is pushed, no conflict is
// left stopped) and the held note must go out once the user fixes it.

// heldRecordLists reports whether the held-back record names the note.
func (f *pullFixture) heldRecordLists(name string) bool {
	b, err := os.ReadFile(filepath.Join(f.loop.Cfg.SyncDir, filepath.FromSlash(heldRecordRel)))
	if err != nil {
		return false
	}
	return strings.Contains(string(b), "projects/p1/memory/"+name)
}

// requireNoConflictState fails when the sync repo is left mid-rebase or
// mid-merge, or the daemon reports a rebase conflict (it aborts the rebase and
// returns that error, which is how a conflict is recorded).
func (f *pullFixture) requireNoConflictState(flushErr error) {
	f.t.Helper()
	if f.repo.RebaseInProgress() || f.repo.MergeInProgress() {
		f.t.Errorf("a rebase or merge is left in progress in the sync repo")
	}
	if flushErr != nil && (strings.Contains(flushErr.Error(), "rebase conflict") ||
		strings.Contains(flushErr.Error(), errHandResolving.Error())) {
		f.t.Errorf("flush ended in a conflict state: %s", redact(flushErr.Error()))
	}
	if pullMarked(f.repo) {
		f.t.Errorf("pull marker %s left behind", pullMarkerRel())
	}
}

func pullMarkerRel() string { return filepath.ToSlash(filepath.Join(manifestStateDir, pullMarkerFile)) }

type livenessCase struct {
	name         string
	seed         map[string]string
	requireDeny  bool
	localHeld    string // what the user writes; held back
	localClean   string // the fixed text; "" skips the release step
	peerContent  string // "" deletes the note upstream
	withLocalCmt bool
}

func runHeldBackLiveness(t *testing.T, c livenessCase) {
	f := newPullFixture(t, c.seed)
	f.loop.Cfg.RequireDenylist = c.requireDeny
	captureLog(t)
	const note = "note.md"

	f.editLocal(note, c.localHeld)
	if c.withLocalCmt {
		f.editLocal("clean.md", "clean local note\n")
	}
	f.peerPush(note, c.peerContent)
	f.peerPush("peer-new.md", "unrelated peer note\n")

	err := f.loop.flush(f.repo, f.roots, true)
	f.requirePreserved(note, c.localHeld, err)

	// 1. The peer's unrelated note reaches the Claude tree.
	if got, ok := f.claudeCopy("peer-new.md"); !ok || got != "unrelated peer note\n" {
		t.Errorf("peer's unrelated note did not reach the Claude tree (present=%v, flush err: %v)", ok, err)
	}

	// 3. No conflict state.
	f.requireNoConflictState(err)

	f.editLocal("later.md", "clean\n")
	err2 := f.loop.flush(f.repo, f.roots, true)
	if c.requireDeny {
		// 2. The require-denylist block is a deliberate whole-repo hold (fail
		// closed), unlike a per-note hold: nothing is committed until a denylist
		// exists, and the held record says so.
		if f.originHas("later.md") {
			t.Errorf("later.md reached origin although requireDenylist blocks every commit (flush err: %v)", err2)
		}
		rec, _ := os.ReadFile(filepath.Join(f.loop.Cfg.SyncDir, filepath.FromSlash(heldRecordRel)))
		if !strings.Contains(string(rec), heldBlocked) {
			t.Errorf("held-back record lacks the %s marker: %q", heldBlocked, string(rec))
		}
	} else {
		// 2. A later clean local note reaches origin.
		if !f.originHas("later.md") {
			t.Errorf("clean later.md never reached origin while %s is held back (flush err: %v)", note, err2)
		}
		if c.withLocalCmt && !f.originHas("clean.md") {
			t.Errorf("clean.md (committed locally) never reached origin (flush err: %v)", err2)
		}
	}
	f.requireNoConflictState(err2)

	// 4. Release: the fixed note goes out with no hand step.
	if c.localClean == "" {
		return // requireDenylist with no denylist holds everything until one exists: nothing the user can fix in the note
	}
	f.editLocal(note, c.localClean)
	err3 := f.loop.flush(f.repo, f.roots, true)
	f.requireNoConflictState(err3)
	out, _ := f.repo.Run("show", "origin/main:projects/p1/memory/"+note)
	released := strings.Contains(out, c.localClean)
	if !released && c.peerContent != "" {
		backups, _ := filepath.Glob(filepath.Join(f.roots.Mirror, "p1", "memory", note+".from-remote-*"))
		for _, b := range backups {
			if cb, e := os.ReadFile(b); e == nil && strings.Contains(string(cb), strings.TrimSpace(strings.Split(c.peerContent, "\n")[1])) {
				released = true
			}
		}
	}
	if !released {
		t.Errorf("fixed note never released to origin (flush err: %v); origin has %q", err3, redact(out))
	}
	if f.heldRecordLists(note) {
		t.Errorf("held-back record still lists %s after it was fixed", note)
	}
}

func TestHeldBackLiveness_TrackedFileChangedUpstream(t *testing.T) {
	runHeldBackLiveness(t, livenessCase{
		seed:        map[string]string{"note.md": "alpha\nbeta\ngamma\n"},
		localHeld:   "alpha\nbeta token: " + fakeSecret() + "\ngamma\n",
		localClean:  "alpha\nbeta (redacted)\ngamma\n",
		peerContent: "alpha\nbeta edited on peer\ngamma\n",
	})
}

func TestHeldBackLiveness_TrackedFileChangedUpstreamWithLocalCommit(t *testing.T) {
	runHeldBackLiveness(t, livenessCase{
		seed:         map[string]string{"note.md": "alpha\nbeta\ngamma\n"},
		localHeld:    "alpha\nbeta token: " + fakeSecret() + "\ngamma\n",
		localClean:   "alpha\nbeta (redacted)\ngamma\n",
		peerContent:  "alpha\nbeta edited on peer\ngamma\n",
		withLocalCmt: true,
	})
}

func TestHeldBackLiveness_TrackedFileDeletedUpstream(t *testing.T) {
	runHeldBackLiveness(t, livenessCase{
		seed:       map[string]string{"note.md": "alpha\n", "keep.md": "k\n"},
		localHeld:  "alpha token: " + fakeSecret() + "\n",
		localClean: "alpha (redacted)\n",
	})
}

// Step 4 (release) is skipped: with requireDenylist and no denylist, fixing the
// note does not help, only providing a denylist does.
func TestHeldBackLiveness_RequireDenylistMissing(t *testing.T) {
	runHeldBackLiveness(t, livenessCase{
		seed:        map[string]string{"note.md": "alpha\nbeta\ngamma\n"},
		requireDeny: true,
		localHeld:   "alpha\nbeta edited here\ngamma\n",
		peerContent: "alpha\nbeta edited on peer\ngamma\n",
	})
}
