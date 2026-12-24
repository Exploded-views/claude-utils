package sync

import (
	"context"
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

func TestOnce_DetachedHeadIsAnError(t *testing.T) {
	f := onceFixture(t)
	mustGit(t, f.repo, "checkout", "-q", "--detach")
	writeMem(t, f.roots.Claude, "p1", "new.md", "x\n")
	onceFails(t, f.loop, "branch")
}
