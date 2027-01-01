//go:build !windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/MarimerLLC/claude-utils/internal/config"
	"github.com/MarimerLLC/claude-utils/internal/gitwt"
	"github.com/MarimerLLC/claude-utils/internal/route"
)

// What a run that was cut short, or that git answered too late, leaves for the
// next one.

func wantSynced(t *testing.T, name string, args ...string) {
	t.Helper()
	if code, out := syncOnce(t, args...); code != 0 || out != name+": synced\n" {
		t.Fatalf("exit %d, stdout %q, want %s synced", code, out, name)
	}
}

func bareNote(t *testing.T, bare, folder, name string) string {
	t.Helper()
	out, err := gitwt.New(bare).Run("show", "main:projects/"+folder+"/memory/"+name)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func claudeNote(t *testing.T, cfg config.Config, folder, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(cfg.ClaudeProjectsDir, folder, "memory", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSync_KillDuringThePushKeepsThePeersText(t *testing.T) {
	cfg, bare := singleSyncHost(t)
	pushToBare(t, bare, map[string]string{"projects/p1/memory/leaky.md": "shared\n"})
	wantSynced(t, "memory", "--once")

	mine := "mine: ghp_" + strings.Repeat("a", 36) + "\n"
	syncNote(t, cfg, "p1", "leaky.md", mine) // held back by the scrub
	syncNote(t, cfg, "p1", "clean.md", "clean\n")
	pushToBare(t, bare, map[string]string{"projects/p1/memory/leaky.md": "from the peer\n"})

	reached, _ := slowPushHook(t, bare)
	if code, out := syncOnce(t, "--once", "--timeout", "5s"); code != 1 || !strings.Contains(out, "time limit") {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	hookGone(t, reached)
	if err := os.Remove(filepath.Join(bare, "hooks", "pre-receive")); err != nil {
		t.Fatal(err)
	}
	wantSynced(t, "memory", "--once")

	kept, err := filepath.Glob(filepath.Join(cfg.SyncDir, "projects", "p1", "memory", "leaky.md.from-remote-*"))
	if err != nil || len(kept) != 1 {
		t.Fatalf("copies of the peer's text: %v %v, want one", kept, err)
	}
	if b, err := os.ReadFile(kept[0]); err != nil || string(b) != "from the peer\n" {
		t.Errorf("the copy holds %q %v", b, err)
	}
	if got := claudeNote(t, cfg, "p1", "leaky.md"); got != mine {
		t.Errorf("the note here = %q", got)
	}
	if got := bareNote(t, bare, "p1", "leaky.md"); got != "from the peer\n" {
		t.Errorf("the note on the remote = %q", got)
	}
	if got := bareNote(t, bare, "p1", "clean.md"); got != "clean\n" {
		t.Errorf("the clean note on the remote = %q", got)
	}
}

// slowNote makes git run a program for slow.md in the sync repo: the setting
// key names it, with args. It waits, 20 seconds at most, then runs last. next
// is what a user does after the kill, and lets the program go.
func slowNote(t *testing.T, cfg config.Config, key, args, attr, last string) (reached string, next func()) {
	t.Helper()
	tmp := t.TempDir()
	release := filepath.Join(tmp, "release")
	reached = filepath.Join(tmp, "reached")
	program := filepath.Join(tmp, "program")
	script := "#!/bin/sh\n" +
		"echo \"$$ x\" > '" + reached + ".tmp' && mv '" + reached + ".tmp' '" + reached + "'\n" +
		"i=0\nwhile [ ! -f '" + release + "' ] && [ $i -lt 400 ]; do sleep 0.05; i=$((i+1)); done\n" +
		last + "\n"
	if err := os.WriteFile(program, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.WriteFile(release, nil, 0o600) })
	if _, err := gitwt.New(cfg.SyncDir).Run("config", key, "'"+program+"'"+args); err != nil {
		t.Fatal(err)
	}
	info := filepath.Join(cfg.SyncDir, ".git", "info")
	if err := os.MkdirAll(info, 0o700); err != nil {
		t.Fatal(err)
	}
	attrs, err := os.OpenFile(filepath.Join(info, "attributes"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, werr := attrs.WriteString("slow.md " + attr + "\n")
	if err := attrs.Close(); err != nil || werr != nil {
		t.Fatal(err, werr)
	}
	return reached, func() {
		t.Helper()
		// What the docs tell the user to do about a git killed while it wrote.
		if err := os.Remove(filepath.Join(cfg.SyncDir, ".git", "index.lock")); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if err := os.WriteFile(release, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSync_KillDuringTheRebaseIsUndoneByTheNextRun(t *testing.T) {
	cfg, bare := singleSyncHost(t)
	pushToBare(t, bare, map[string]string{"projects/p1/memory/slow.md": "shared\n"})
	wantSynced(t, "memory", "--once")

	// A merge driver that keeps both texts.
	reached, next := slowNote(t, cfg, "merge.slow.driver", " %O %A %B", "merge=slow", "cat \"$3\" >> \"$2\"")
	syncNote(t, cfg, "p1", "slow.md", "mine\n")
	pushToBare(t, bare, map[string]string{"projects/p1/memory/slow.md": "from the peer\n"})
	if code, out := syncOnce(t, "--once", "--timeout", "5s"); code != 1 || !strings.Contains(out, "time limit") {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	hookGone(t, reached)
	next()
	wantSynced(t, "memory", "--once")
	if got := bareNote(t, bare, "p1", "slow.md"); got != "from the peer\nmine\n" {
		t.Errorf("the note on the remote = %q", got)
	}
}

// Git writes the start of a rebase into the reflog only after it has checked out
// the files. In an encrypted repo that is where most of the time goes.
func TestSync_KillDuringTheCheckoutIsUndoneByTheNextRun(t *testing.T) {
	cfg, bare := singleSyncHost(t)
	pushToBare(t, bare, map[string]string{"projects/p1/memory/slow.md": "shared\n"})
	wantSynced(t, "memory", "--once")

	reached, next := slowNote(t, cfg, "filter.slow.smudge", "", "filter=slow", "cat")
	pushToBare(t, bare, map[string]string{"projects/p1/memory/slow.md": "from the peer\n"})
	if code, out := syncOnce(t, "--once", "--timeout", "5s"); code != 1 || !strings.Contains(out, "time limit") {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	hookGone(t, reached)
	if on, err := gitwt.New(cfg.SyncDir).RebaseStopped(); !on || err != nil {
		t.Fatalf("no rebase is stopped: %v", err)
	}
	next()
	wantSynced(t, "memory", "--once")
	if got := bareNote(t, bare, "p1", "slow.md"); got != "from the peer\n" {
		t.Errorf("the note on the remote = %q", got)
	}
	if got := claudeNote(t, cfg, "p1", "slow.md"); got != "from the peer\n" {
		t.Errorf("the note here = %q", got)
	}
}

// remoteRoutedHost is a routed host whose repo b has one folder routed by the
// remote of its project. stall makes git hang for that project alone, until the
// function it returns is called.
func remoteRoutedHost(t *testing.T) (cfg config.Config, bare, folder string, stall func() (working func())) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	useFakeHost(t)
	cfg = routedHost(t, []string{"a", "b"}, "a", []map[string]string{
		{"folder": "-a", "repo": "a"},
		{"remote": "github.com/me/*", "repo": "b"},
	})["b"]
	bare = filepath.Join(t.TempDir(), "remote-b.git")
	repo := gitwt.New(cfg.SyncDir)
	if _, err := repo.Run("init", "-q", "--bare", "-b", "main", bare); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetRemote(bare); err != nil {
		t.Fatal(err)
	}
	if err := repo.Push("main"); err != nil {
		t.Fatal(err)
	}
	proj := filepath.Join(t.TempDir(), "proj")
	project := gitwt.New(proj)
	if err := project.Init("main"); err != nil {
		t.Fatal(err)
	}
	if err := project.SetRemote("https://github.com/me/proj.git"); err != nil {
		t.Fatal(err)
	}
	folder = route.Escape(proj)

	stall = func() func() {
		bin, old := t.TempDir(), os.Getenv("PATH")
		fake := "#!/bin/sh\ncase \"$*\" in *'" + proj + "'*) exec sleep 5;; esac\nexec '" + realGit + "' \"$@\"\n"
		if err := os.WriteFile(filepath.Join(bin, "git"), []byte(fake), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin+string(os.PathListSeparator)+old)
		restore := route.SetGitTimeoutForTest(time.Second)
		return func() {
			restore()
			t.Setenv("PATH", old)
		}
	}
	return cfg, bare, folder, stall
}

// The service gives the start-up lookups less time than one git may take. A run
// that did so would pull before it knows that a folder was skipped.
func TestSync_LateLookupDoesNotUndoAPeersEdit(t *testing.T) {
	cfg, bare, folder, stall := remoteRoutedHost(t)
	syncNote(t, cfg, folder, "note.md", "first\n")
	wantSynced(t, "b", "--once", "--repo", "b")
	pushToBare(t, bare, map[string]string{"projects/" + folder + "/memory/note.md": "from the peer\n"})

	prev := warmDeadline
	t.Cleanup(func() { warmDeadline = prev })
	warmDeadline = 10 * time.Millisecond
	working := stall()
	code, out := syncOnce(t, "--once", "--repo", "b")
	working()
	if code != 1 || !strings.Contains(out, "ran out of time") {
		t.Fatalf("exit %d, stdout %q", code, out)
	}

	wantSynced(t, "b", "--once", "--repo", "b")
	if got := bareNote(t, bare, folder, "note.md"); got != "from the peer\n" {
		t.Errorf("the note on the remote = %q", got)
	}
	if got := claudeNote(t, cfg, folder, "note.md"); got != "from the peer\n" {
		t.Errorf("the note here = %q", got)
	}
}

// A folder only the sync repo has is not looked up before the sync begins.
func TestSync_LookupLateDuringTheSyncStopsThePull(t *testing.T) {
	cfg, bare, folder, stall := remoteRoutedHost(t)
	syncNote(t, cfg, folder, "note.md", "first\n")
	wantSynced(t, "b", "--once", "--repo", "b")
	if err := os.RemoveAll(filepath.Join(cfg.ClaudeProjectsDir, folder)); err != nil {
		t.Fatal(err)
	}
	pushToBare(t, bare, map[string]string{"projects/" + folder + "/memory/new.md": "from the peer\n"})
	head := bareHead(t, cfg.SyncDir)

	working := stall()
	code, out := syncOnce(t, "--once", "--repo", "b")
	working()
	if code != 1 || !strings.Contains(out, "ran out of time") {
		t.Errorf("exit %d, stdout %q", code, out)
	}
	if got := bareHead(t, cfg.SyncDir); got != head {
		t.Errorf("the sync repo moved from %s to %s", head, got)
	}
}

// A check that a signal may have cut short must not hold the repo.
func TestSync_PrivateOnlyCheckAfterASignalRecordsNoHold(t *testing.T) {
	_, cfgs, bares := routedSyncHost(t)
	b := cfgs["b"]
	b.PrivateOnly, b.RemoteURL = true, bares["b"] // refused offline
	if err := config.Save(b); err != nil {
		t.Fatal(err)
	}
	old := notifySignals
	t.Cleanup(func() { notifySignals = old })
	sig := make(chan os.Signal, 1)
	sig <- syscall.SIGINT
	notifySignals = func() (<-chan os.Signal, func()) { return sig, func() {} }

	if code, out := syncOnce(t, "--once"); code != 1 || strings.Contains(out, "synced\n") {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	if fileExists(loopFailedPath(b.SyncDir)) {
		t.Error("the repo is held")
	}
}

// After a signal the run does not wait for the lookups, but it ends them.
func TestSync_LookupsEndWithTheRun(t *testing.T) {
	cfg, _, folder, _ := remoteRoutedHost(t)
	syncNote(t, cfg, folder, "note.md", "first\n")
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	reached := filepath.Join(bin, "reached")
	fake := "#!/bin/sh\ncase \" $* \" in *' get-url '*) echo \"$$ x\" >'" + reached + ".tmp'; mv '" + reached + ".tmp' '" + reached + "'; exec sleep 5;; esac\nexec '" + realGit + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(fake), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	old := notifySignals
	t.Cleanup(func() { notifySignals = old })
	sig := make(chan os.Signal, 1)
	notifySignals = func() (<-chan os.Signal, func()) { return sig, func() {} }
	go func() {
		for i := 0; i < 400 && !fileExists(reached); i++ {
			time.Sleep(25 * time.Millisecond)
		}
		sig <- syscall.SIGINT
	}()
	if code, out := syncOnce(t, "--once", "--repo", "b"); code != 1 {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	pid, _ := readHook(reached)
	if pid <= 0 {
		t.Fatal("no lookup ran: the test proves nothing")
	}
	waitUntil(t, "the lookup to be gone", 2*time.Second, func() bool { return syscall.Kill(pid, 0) != nil })
}
