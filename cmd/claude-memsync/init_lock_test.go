package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MarimerLLC/claude-utils/internal/config"
	"github.com/MarimerLLC/claude-utils/internal/lock"
	syncpkg "github.com/MarimerLLC/claude-utils/internal/sync"
)

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// While a service has the sync dir, init --force changes nothing and says what to do.
func TestInitLock_RefusedWhileTheServiceRuns(t *testing.T) {
	cfg, origin := initFixture(t)
	if err := bootstrap(cfg, false, nil); err != nil {
		t.Fatal(err)
	}
	conf, _ := os.ReadFile(cfg.Path())
	head, pushed := gitOut(t, cfg.SyncDir, "rev-parse", "HEAD"), gitOut(t, origin, "rev-parse", "main")
	if err := os.WriteFile(filepath.Join(cfg.ClaudeProjectsDir, "p1", "memory", "new.md"), []byte("new\n"), 0600); err != nil {
		t.Fatal(err)
	}
	service, err := lock.Acquire(cfg.SyncDir)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Release()

	again := cfg
	again.HostLabel = "other-label"
	err = bootstrap(again, true, nil)
	if !errors.Is(err, lock.ErrHeld) {
		t.Fatalf("init --force went on beside a running service: %v", err)
	}
	for _, want := range []string{"claude-memsync stop", "then this command", "claude-memsync start", "Nothing was changed"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not say %q: %v", want, err)
		}
	}
	id := filepath.Join(t.TempDir(), "id")
	if err := bootstrapWith(again, true, nil, &encryptSpec{IdentityPath: id}); !errors.Is(err, lock.ErrHeld) {
		t.Errorf("init --force --encrypt went on beside a running service: %v", err)
	}
	if _, err := os.Stat(id); err == nil {
		t.Error("the refused init made an identity")
	}
	if now, _ := os.ReadFile(cfg.Path()); !bytes.Equal(now, conf) {
		t.Errorf("the refused init rewrote config.json:\n%s", now)
	}
	if now := gitOut(t, cfg.SyncDir, "rev-parse", "HEAD"); now != head {
		t.Error("the refused init committed")
	}
	if now := gitOut(t, origin, "rev-parse", "main"); now != pushed {
		t.Error("the refused init pushed")
	}
}

// The lock file lies in the sync dir. It must not get in the way of the clone.
func TestInitLock_NewAndEmptyFoldersAreCloned(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(fmt.Sprintf("empty=%v", empty), func(t *testing.T) {
			first, origin := initFixture(t)
			if err := bootstrap(first, false, nil); err != nil {
				t.Fatal(err)
			}
			seed := gitOut(t, origin, "rev-parse", "main")
			cfg := first
			cfg.SyncDir = filepath.Join(t.TempDir(), "sync")
			cfg.ClaudeProjectsDir = t.TempDir()
			if empty {
				if err := os.Mkdir(cfg.SyncDir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if err := bootstrap(cfg, false, nil); err != nil {
				t.Fatalf("init: %v", err)
			}
			if root := gitOut(t, cfg.SyncDir, "rev-list", "--max-parents=0", "HEAD"); root != seed {
				t.Errorf("the repo was begun anew: first commit %s, want %s", root, seed)
			}
			if _, err := os.Stat(filepath.Join(cfg.ClaudeProjectsDir, "p1", "memory", "ok.md")); err != nil {
				t.Errorf("the notes of the remote did not arrive: %v", err)
			}
		})
	}
}

// init has the lock while it copies notes, in a new folder and in one a service
// has used, and gives it back on every way out.
func TestInitLock_HeldDuringInitAndFreeAfterwards(t *testing.T) {
	cfg, _ := initFixture(t)
	held, free := 0, 0
	owns := func(string) bool {
		l, err := lock.Acquire(cfg.SyncDir)
		if errors.Is(err, lock.ErrHeld) {
			held++
		} else {
			free++
		}
		l.Release()
		return true
	}
	for _, force := range []bool{false, true} {
		held, free = 0, 0
		if err := bootstrapOwned(cfg, force, nil, owns); err != nil {
			t.Fatalf("init, force=%v: %v", force, err)
		}
		if held == 0 || free > 0 {
			t.Errorf("force=%v: while init copied notes the lock was held %d times and free %d times", force, held, free)
		}
		lockIsFree(t, cfg.SyncDir)
	}
	if err := os.WriteFile(cfg.Path(), []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := bootstrapOwned(cfg, true, nil, owns); err == nil {
		t.Fatal("init must refuse a config.json it cannot read")
	}
	lockIsFree(t, cfg.SyncDir)
}

// The early way out: a remote that tracks per-PC files. A new folder is taken
// away again, one that was there stays, and nobody has its lock.
func TestInitLock_FreeAfterARemoteWithPerPCFiles(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(fmt.Sprintf("empty=%v", empty), func(t *testing.T) {
			cfg, origin := initFixture(t)
			scratch := filepath.Join(t.TempDir(), "scratch")
			gitOut(t, filepath.Dir(origin), "clone", "-q", origin, scratch)
			if err := os.WriteFile(filepath.Join(scratch, "config.json"), []byte("{}"), 0600); err != nil {
				t.Fatal(err)
			}
			gitOut(t, scratch, "checkout", "-q", "-b", "main")
			gitOut(t, scratch, "add", "-f", ".")
			gitOut(t, scratch, "commit", "-q", "-m", "plant")
			gitOut(t, scratch, "push", "-q", "origin", "main")
			if empty {
				if err := os.Mkdir(cfg.SyncDir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if err := bootstrap(cfg, false, nil); err == nil || !strings.Contains(err.Error(), "per-PC") {
				t.Fatalf("init must refuse the remote, got %v", err)
			}
			if _, err := os.Stat(cfg.SyncDir); (err == nil) != empty {
				t.Errorf("sync dir after the refusal: %v", err)
			}
			lockIsFree(t, cfg.SyncDir)
		})
	}
}

// A service that takes the lock while init clones: init stops before it writes
// config.json, and says that the set-up is not finished.
func TestInitLock_LateRefusalSaysHowToGoOn(t *testing.T) {
	cfg, _ := initFixture(t)
	old := takeInitLock
	t.Cleanup(func() { takeInitLock = old })
	asked := 0
	takeInitLock = func(dir string) (*lock.Lock, error) {
		asked++
		if _, err := os.Stat(cfg.Path()); err == nil {
			t.Error("config.json was written before the lock was taken")
		}
		return nil, fmt.Errorf("%w (%s)", lock.ErrHeld, dir)
	}
	err := bootstrap(cfg, false, nil)
	if !errors.Is(err, lock.ErrHeld) {
		t.Fatalf("init went on although a service has the lock: %v", err)
	}
	if asked != 1 {
		t.Errorf("the lock was asked for %d times, want 1", asked)
	}
	for _, want := range []string{"not finished", "claude-memsync stop", "this command with --force", "claude-memsync start"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the late refusal does not say %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "Nothing was changed") {
		t.Errorf("the late refusal says that nothing was changed: %v", err)
	}
	if _, err := os.Stat(cfg.Path()); err == nil {
		t.Error("config.json was written without the lock")
	}
	takeInitLock = old
	if err := bootstrap(cfg, true, nil); err != nil {
		t.Errorf("init --force does not finish the set-up: %v", err)
	}
}

// A set-up folder need not have a lock file yet. There too, init --force takes
// the lock before its first change.
func TestInitLock_FirstInASetUpFolderWithoutALockFile(t *testing.T) {
	cfg, _ := initFixture(t)
	if err := bootstrap(cfg, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(lock.Path(cfg.SyncDir)); err != nil {
		t.Fatal(err)
	}
	gitConfig := filepath.Join(cfg.SyncDir, ".git", "config")
	conf, err := os.ReadFile(gitConfig)
	if err != nil {
		t.Fatal(err)
	}
	head := gitOut(t, cfg.SyncDir, "rev-parse", "HEAD")

	old := takeInitLock
	t.Cleanup(func() { takeInitLock = old })
	takeInitLock = func(dir string) (*lock.Lock, error) {
		return nil, fmt.Errorf("%w (%s)", lock.ErrHeld, dir)
	}
	again := cfg
	again.MergeDriverPath = "/nonexistent/other/claude-memmerge"
	err = bootstrap(again, true, nil)
	if !errors.Is(err, lock.ErrHeld) {
		t.Fatalf("init --force went on without the lock: %v", err)
	}
	if !strings.Contains(err.Error(), "Nothing was changed") {
		t.Errorf("the refusal does not say that nothing was changed: %v", err)
	}
	if now, err := os.ReadFile(gitConfig); err != nil || !bytes.Equal(now, conf) {
		t.Errorf("the refused init changed the git config (%v):\n%s", err, now)
	}
	if now := gitOut(t, cfg.SyncDir, "rev-parse", "HEAD"); now != head {
		t.Error("the refused init moved HEAD")
	}

	takeInitLock = old
	if err := bootstrap(again, true, nil); err != nil {
		t.Errorf("init --force with the lock free: %v", err)
	}
	lockIsFree(t, cfg.SyncDir)
}

// The loop of a sync dir without a repo says to stop the service first.
func TestInitLock_LoopWithoutARepoSaysStopFirst(t *testing.T) {
	cfg := config.Defaults()
	cfg.SyncDir = t.TempDir()
	cfg.ClaudeProjectsDir = t.TempDir()
	err := (&syncpkg.Loop{Cfg: cfg}).Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "stop the service, run `claude-memsync init`, then start it") {
		t.Errorf("got %v", err)
	}
}
