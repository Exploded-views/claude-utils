package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MarimerLLC/claude-utils/internal/agecrypt"
	"github.com/MarimerLLC/claude-utils/internal/gitwt"
)

// onceFixture is a pull fixture whose log is kept out of the test output.
func onceFixture(t *testing.T) *pullFixture {
	t.Helper()
	f := newPullFixture(t, map[string]string{"a.md": "a\n"})
	captureLog(t)
	return f
}

// onceFails runs Once and wants an error that says want.
func onceFails(t *testing.T, l *Loop, want string) error {
	t.Helper()
	err := l.Once(context.Background())
	if err == nil {
		t.Fatalf("Once = nil, want an error with %q", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Errorf("Once = %v, want %q in it", err, want)
	}
	return err
}

func TestOnce_PushesAndPulls(t *testing.T) {
	f := onceFixture(t)
	writeMem(t, f.roots.Claude, "p1", "new.md", "written here\n")
	f.peerPush("b.md", "from the peer\n")
	if err := f.loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !f.originHas("projects/p1/memory/new.md") {
		t.Error("the new note did not reach origin")
	}
	if got, _ := f.claudeCopy("b.md"); got != "from the peer\n" {
		t.Errorf("the peer's note in the Claude tree: %q", got)
	}
}

func TestOnce_HeldIsAnError(t *testing.T) {
	f := onceFixture(t)
	f.loop.Hold = func() bool { return true }
	writeMem(t, f.roots.Claude, "p1", "new.md", "x\n")
	before := f.head()
	onceFails(t, f.loop, "held")
	if f.head() != before {
		t.Error("a held repo was committed to")
	}
}

func TestOnce_ExpiredIsAnError(t *testing.T) {
	f := onceFixture(t)
	f.loop.Cfg.ExpiresAt = "2000-01-01"
	onceFails(t, f.loop, "expired")
}

func TestOnce_UnfinishedRekeyIsAnError(t *testing.T) {
	f := onceFixture(t)
	f.writeRekeyRecord(`{"stage":"migrated"}`)
	mustGit(t, f.repo, "config", "memage.scheme", "pq")
	if err := f.loop.Once(context.Background()); !errors.Is(err, errRekeyUnfinished) {
		t.Fatalf("Once = %v, want errRekeyUnfinished", err)
	}
}

func TestOnce_UsersStoppedRebaseIsAnError(t *testing.T) {
	f := userRebase(t)
	if err := f.loop.Once(context.Background()); !errors.Is(err, errHandResolving) {
		t.Fatalf("Once = %v, want errHandResolving", err)
	}
	if !f.repo.RebaseInProgress() {
		t.Error("the user's rebase was touched")
	}
}

func TestOnce_FailedReconcileIsAnError(t *testing.T) {
	f := onceFixture(t)
	writeMem(t, f.roots.Claude, "p1", "new.md", "x\n")
	failWrites(t, "new.md")
	onceFails(t, f.loop, "reconcile")
}

func TestOnce_UnreadableManifestIsAnError(t *testing.T) {
	f := onceFixture(t)
	p := ManifestPath(f.loop.Cfg.SyncDir)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	onceFails(t, f.loop, "manifest")
}

// A read-only host pushes nothing, so a failed pull is all there is to report.
func TestOnce_FailedPullOfAReadOnlyHostIsAnError(t *testing.T) {
	f := onceFixture(t)
	f.loop.Cfg.ReadOnly = true
	mustGit(t, f.repo, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone.git"))
	onceFails(t, f.loop, "pull")
}

func TestOnce_RemoteWithoutABranchIsMadeByThePush(t *testing.T) {
	f := onceFixture(t)
	empty := filepath.Join(t.TempDir(), "empty.git")
	mustGit(t, f.repo, "init", "-q", "--bare", "-b", "main", empty)
	mustGit(t, f.repo, "remote", "set-url", "origin", empty)
	writeMem(t, f.roots.Claude, "p1", "new.md", "x\n")
	if err := f.loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if out := mustGit(t, gitwt.New(empty), "ls-tree", "-r", "--name-only", "main"); !strings.Contains(out, "projects/p1/memory/new.md") {
		t.Errorf("the new remote holds:\n%s", out)
	}
}

func TestOnce_StoppedPushIsAnError(t *testing.T) {
	f := onceFixture(t)
	f.loop.PushAllowed = func() bool { return false }
	writeMem(t, f.roots.Claude, "p1", "new.md", "x\n")
	onceFails(t, f.loop, "push")
	if f.originHas("projects/p1/memory/new.md") {
		t.Error("pushed although PushAllowed said no")
	}
}

// Nothing is left to push, so the cycle ends early as idle and Run reports
// success. Once must not.
func TestOnce_UnreviewedRecipientsAreAnErrorAlthoughRunGoesOn(t *testing.T) {
	origin := ageEnv(t)
	captureLog(t)
	a := newAgeHost(t, origin, "aaa", true)
	a.edit("seed.md", "seed\n")
	if err := a.flushRetry(); err != nil {
		t.Fatal(err)
	}
	other, err := agecrypt.GenerateIdentity(filepath.Join(t.TempDir(), "other"))
	if err != nil {
		t.Fatal(err)
	}
	agecrypt.WriteRecipients(a.repo.Dir, []string{a.rcpt, other})

	flushes := make(chan error, 8)
	a.loop.OnFlush = func(_ bool, err error) { flushes <- err }
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- a.loop.Run(ctx) }()
	if err := awaitFlush(t, flushes, "startup flush"); err != nil {
		t.Errorf("Run's first flush = %v, want nil as before", err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not end")
	}

	a.loop.OnFlush = nil
	if err := a.loop.Once(context.Background()); !errors.Is(err, agecrypt.ErrRecipientsUnreviewed) {
		t.Fatalf("Once = %v, want ErrRecipientsUnreviewed", err)
	}
}

func TestOnce_UnreadableCiphertextIsAnError(t *testing.T) {
	f := onceFixture(t)
	f.peerPush("c.md", "age-encryption.org/v1\n-> X25519 made-up\nbody\n--- mac\nxx\n")
	if err := f.loop.Once(context.Background()); !errors.Is(err, errPendingCiphertext) {
		t.Fatalf("Once = %v, want errPendingCiphertext", err)
	}
	if _, ok := f.claudeCopy("c.md"); ok {
		t.Error("ciphertext was copied into the Claude tree")
	}
}

func TestOnce_DenylistThatBlocksEveryCommitIsAnError(t *testing.T) {
	f := onceFixture(t)
	f.loop.Cfg.RequireDenylist = true
	writeMem(t, f.roots.Claude, "p1", "new.md", "x\n")
	if err := f.loop.Once(context.Background()); !errors.Is(err, ErrDenylistBlocked) {
		t.Fatalf("Once = %v, want ErrDenylistBlocked", err)
	}
}

func TestOnce_HeldBackNoteIsNotAnError(t *testing.T) {
	f := onceFixture(t)
	writeMem(t, f.roots.Claude, "p1", "clean.md", "notes\n")
	writeMem(t, f.roots.Claude, "p1", "leaky.md", "token: "+fakeSecret()+"\n")
	if err := f.loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !f.originHas("projects/p1/memory/clean.md") || f.originHas("projects/p1/memory/leaky.md") {
		t.Error("want the clean note on origin and the held one not")
	}
}

// noteHashes is the hashes the stored manifest holds, read as plain JSON.
func noteHashes(t *testing.T, l *Loop) map[string]string {
	t.Helper()
	b, err := os.ReadFile(ManifestPath(l.Cfg.SyncDir))
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		SHA256 map[string]string `json:"sha256"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m.SHA256
}

func sumOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// goodOnce is a run with nothing wrong, which leaves hashes behind.
func goodOnce(t *testing.T, l *Loop) {
	t.Helper()
	if err := l.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(noteHashes(t, l)) == 0 {
		t.Fatal("a finished run stored no hashes")
	}
}

// keptBeside reports whether text is kept beside the mirror copy of name.
func keptBeside(f *pullFixture, name, text string) bool {
	for _, p := range f.backups(name) {
		if b, err := os.ReadFile(p); err == nil && string(b) == text {
			return true
		}
	}
	return false
}

func TestOnce_RemovedLineStaysRemoved(t *testing.T) {
	const both = "# Memory\n\n- [A](a.md) - one\n- [B](b.md) - two\n"
	const one = "# Memory\n\n- [A](a.md) - one\n"
	f := newPullFixture(t, map[string]string{"MEMORY.md": both})
	captureLog(t)
	if err := f.loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	writeMem(t, f.roots.Claude, "p1", "MEMORY.md", one)
	if err := f.loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.claudeCopy("MEMORY.md"); got != one {
		t.Errorf("the Claude tree holds %q", got)
	}
	if got := f.originFile("MEMORY.md"); got != one {
		t.Errorf("origin holds %q", got)
	}
}

func TestOnce_EditedNoteLeavesNoCopyBeside(t *testing.T) {
	f := onceFixture(t)
	if err := f.loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	writeMem(t, f.roots.Claude, "p1", "a.md", "edited\n")
	if err := f.loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b := f.backups("a.md"); len(b) != 0 {
		t.Errorf("kept beside the note: %d file(s)", len(b))
	}
	if got := f.originFile("a.md"); got != "edited\n" {
		t.Errorf("origin holds %q", got)
	}
}

func TestOnce_BothSidesChangedKeepsBoth(t *testing.T) {
	f := onceFixture(t)
	goodOnce(t, f.loop)
	writeRepoFile(t, f.repo, "projects/p1/memory/a.md", "theirs\n")
	writeMem(t, f.roots.Claude, "p1", "a.md", "ours\n")
	if err := f.loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !keptBeside(f, "a.md", "theirs\n") || f.originFile("a.md") != "ours\n" {
		t.Error("want our text pushed and theirs kept beside it")
	}
}

func TestOnce_UnusableHashMergesAsBefore(t *testing.T) {
	const list = `"version":1,"files":["p1/memory/a.md"]`
	for name, manifest := range map[string]string{
		"the old form":         `{` + list + `}`,
		"no hash for the note": `{` + list + `,"sha256":{}}`,
		"a broken hash":        `{` + list + `,"sha256":{"p1/memory/a.md":"not a hash"}}`,
		"the hash of our text": `{` + list + `,"sha256":{"p1/memory/a.md":"` + sumOf("new\n") + `"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := onceFixture(t)
			goodOnce(t, f.loop)
			if err := os.WriteFile(ManifestPath(f.loop.Cfg.SyncDir), []byte(manifest), 0o600); err != nil {
				t.Fatal(err)
			}
			writeMem(t, f.roots.Claude, "p1", "a.md", "new\n")
			if err := f.loop.Once(context.Background()); err != nil {
				t.Fatal(err)
			}
			if !keptBeside(f, "a.md", "a\n") {
				t.Error("the mirror's text was not kept beside the note")
			}
		})
	}
}

// The service ran in between, and then the mirror holds the old text again:
// the hash of that time must be gone, or our text would win without a trace.
func TestOnce_HashDoesNotOutliveTheService(t *testing.T) {
	f := onceFixture(t)
	goodOnce(t, f.loop)
	f.peerPush("a.md", "from the peer\n")
	f.restart()
	if got, _ := f.claudeCopy("a.md"); got != "from the peer\n" {
		t.Fatalf("after the service ran: %q", got)
	}
	if h := noteHashes(t, f.loop); len(h) != 0 {
		t.Errorf("the service left %d hash(es)", len(h))
	}
	writeRepoFile(t, f.repo, "projects/p1/memory/a.md", "a\n")
	writeMem(t, f.roots.Claude, "p1", "a.md", "ours\n")
	if err := f.loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !keptBeside(f, "a.md", "a\n") {
		t.Error("the text that came back was overwritten without a copy")
	}
}

func TestOnce_UnfinishedCycleStoresNoHashes(t *testing.T) {
	for name, spoil := range map[string]func(*testing.T, *pullFixture){
		"held":    func(_ *testing.T, f *pullFixture) { f.loop.Hold = func() bool { return true } },
		"expired": func(_ *testing.T, f *pullFixture) { f.loop.Cfg.ExpiresAt = "2000-01-01" },
		"stopped at reconcile": func(t *testing.T, f *pullFixture) {
			writeMem(t, f.roots.Claude, "p1", "new.md", "x\n")
			failWrites(t, "new.md")
		},
		"a read-only host": func(_ *testing.T, f *pullFixture) { f.loop.Cfg.ReadOnly = true },
		"a merge begun and not ended": func(t *testing.T, f *pullFixture) {
			if err := os.WriteFile(filepath.Join(f.repo.Dir, ".git", "MERGE_HEAD"), []byte(f.head()+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"a merge begun while the run ends": func(t *testing.T, f *pullFixture) {
			f.loop.OnFlush = func(bool, error) {
				if err := os.WriteFile(filepath.Join(f.repo.Dir, ".git", "MERGE_HEAD"), []byte(f.head()+"\n"), 0o600); err != nil {
					t.Error(err)
				}
			}
		},
		"a mirror that is not clean": func(t *testing.T, f *pullFixture) {
			writeMem(t, f.roots.Claude, "p1", "leaky.md", "token: "+fakeSecret()+"\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := onceFixture(t)
			goodOnce(t, f.loop)
			spoil(t, f)
			_ = f.loop.Once(context.Background()) // some of these are errors, some not
			if h := noteHashes(t, f.loop); len(h) != 0 {
				t.Errorf("stored %d hash(es)", len(h))
			}
		})
	}
}

// A note edited while the run ends has two texts: no hash for it.
func TestOnce_NoHashForANoteWhoseCopiesDiffer(t *testing.T) {
	f := onceFixture(t)
	writeMem(t, f.roots.Claude, "p1", "b.md", "b\n")
	f.loop.OnFlush = func(bool, error) { writeMem(t, f.roots.Claude, "p1", "a.md", "edited just now\n") }
	if err := f.loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	h := noteHashes(t, f.loop)
	if h["p1/memory/b.md"] != sumOf("b\n") {
		t.Errorf("hash of b.md = %q", h["p1/memory/b.md"])
	}
	if got, ok := h["p1/memory/a.md"]; ok {
		t.Errorf("a.md has two texts and the hash %q", got)
	}
}

func TestOnce_KeylessStoresNoHashes(t *testing.T) {
	origin := ageEnv(t)
	captureLog(t)
	a := newAgeHost(t, origin, "aaa", true)
	a.edit("seed.md", "seed\n")
	if err := a.flushRetry(); err != nil {
		t.Fatal(err)
	}
	goodOnce(t, a.loop)
	id := agecrypt.IdentityPath(a.repo)
	if err := os.Rename(id, id+".away"); err != nil {
		t.Fatal(err)
	}
	if err := a.loop.Once(context.Background()); err == nil {
		t.Fatal("Once = nil without an identity")
	}
	if h := noteHashes(t, a.loop); len(h) != 0 {
		t.Errorf("stored %d hash(es)", len(h))
	}
}

func TestOnce_OfflineRunStoresHashes(t *testing.T) {
	f := onceFixture(t)
	goodOnce(t, f.loop)
	mustGit(t, f.repo, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone.git"))
	writeMem(t, f.roots.Claude, "p1", "a.md", "offline\n")
	if err := f.loop.Once(context.Background()); err == nil {
		t.Fatal("Once = nil without a remote")
	}
	if got := noteHashes(t, f.loop)["p1/memory/a.md"]; got != sumOf("offline\n") {
		t.Errorf("hash of a.md = %q", got)
	}
}

// A run that dies after the pull leaves no hashes, and the next one merges.
func TestOnce_KilledRunLeavesNoHashes(t *testing.T) {
	f := onceFixture(t)
	goodOnce(t, f.loop)
	f.peerPush("b.md", "from the peer\n")
	old := propagate
	t.Cleanup(func() { propagate = old })
	propagate = func(*gitwt.Repo, Roots, string, string, map[string]bool, *pathGuard) error {
		panic("killed here")
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the run did not get to its pull")
			}
		}()
		_ = f.loop.Once(context.Background())
	}()
	propagate = old
	if h := noteHashes(t, f.loop); len(h) != 0 {
		t.Errorf("the killed run left %d hash(es)", len(h))
	}
	writeMem(t, f.roots.Claude, "p1", "a.md", "new\n")
	if err := f.loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !keptBeside(f, "a.md", "a\n") {
		t.Error("the next run did not merge as before")
	}
}

func TestOnce_ServiceReadsAManifestWithHashes(t *testing.T) {
	f := onceFixture(t)
	goodOnce(t, f.loop)
	loop := &Loop{Cfg: f.loop.Cfg, Branch: f.loop.Branch, Hostname: f.loop.Hostname}
	flushes := make(chan error, 4)
	loop.OnFlush = func(_ bool, err error) { flushes <- err }
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- loop.Run(ctx) }()
	if err := awaitFlush(t, flushes, "startup flush"); err != nil {
		t.Errorf("Run's first flush = %v", err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not end")
	}
	m, err := LoadManifest(f.loop.Cfg.SyncDir)
	if err != nil || !m.Has("p1/memory/a.md") {
		t.Errorf("the entry is lost: %v", err)
	}
	if h := noteHashes(t, f.loop); len(h) != 0 {
		t.Errorf("the service left %d hash(es)", len(h))
	}
}

// A note deleted while the run is going stays deleted.
func TestOnce_DeleteDuringTheRunIsKept(t *testing.T) {
	f := onceFixture(t)
	if err := f.loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(f.roots.Claude, "p1", "memory", "a.md")
	f.loop.OnFlush = func(bool, error) {
		if err := os.Remove(local); err != nil {
			t.Error(err)
		}
	}
	if err := f.loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.loop.OnFlush = nil
	if err := f.loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.claudeCopy("a.md"); ok || f.originHas("projects/p1/memory/a.md") {
		t.Error("the deleted note came back")
	}
}

func TestOnce_NoteChangedDuringThePullIsAnError(t *testing.T) {
	f := onceFixture(t)
	f.peerPush("a.md", "from the peer\n")
	old := beforePullCheck
	t.Cleanup(func() { beforePullCheck = old })
	beforePullCheck = func(*gitwt.Repo) { writeMem(t, f.roots.Claude, "p1", "a.md", "written meanwhile\n") }
	onceFails(t, f.loop, "during the pull")
}

func TestOnce_DetachedHeadIsAnError(t *testing.T) {
	f := onceFixture(t)
	mustGit(t, f.repo, "checkout", "-q", "--detach")
	writeMem(t, f.roots.Claude, "p1", "new.md", "x\n")
	onceFails(t, f.loop, "branch")
}
