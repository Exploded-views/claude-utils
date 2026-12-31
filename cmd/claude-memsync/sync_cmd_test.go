package main

import (
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/MarimerLLC/claude-utils/internal/config"
	"github.com/MarimerLLC/claude-utils/internal/foreign"
	"github.com/MarimerLLC/claude-utils/internal/gitwt"
	"github.com/MarimerLLC/claude-utils/internal/lock"
)

// syncOnce runs `sync` with args and returns its exit status and stdout.
func syncOnce(t *testing.T, args ...string) (int, string) {
	t.Helper()
	return captureStdout(t, func() int { return runSync(args) })
}

func syncNote(t *testing.T, cfg config.Config, folder, name, body string) {
	t.Helper()
	p := filepath.Join(cfg.ClaudeProjectsDir, folder, "memory", name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func bareHead(t *testing.T, bare string) string {
	t.Helper()
	out, err := gitwt.New(bare).Run("rev-parse", "main")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

func bareFiles(t *testing.T, bare string) string {
	t.Helper()
	out, err := gitwt.New(bare).Run("ls-tree", "-r", "--name-only", "main")
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// dirSums lists everything under root with a sum of each file's content.
func dirSums(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			fmt.Fprintf(&b, "%s %v\n", p, d.Type())
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			fmt.Fprintf(&b, "%s unreadable\n", p) // a locked file on Windows
			return nil
		}
		fmt.Fprintf(&b, "%s %x\n", p, sha256.Sum256(data))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// singleSyncHost is a host with one repo, no routes file, and a local remote
// that holds one note.
func singleSyncHost(t *testing.T) (config.Config, string) {
	t.Helper()
	useFakeHost(t)
	cfg := singleHost(t)
	bare := bareRemote(t, "mem", map[string]string{
		".gitignore":                   "config.json\ndaemon.pid\n.state/\ndenylist.txt\n*.tmp\n*.from-remote-*\n",
		"projects/p1/memory/remote.md": "from the remote\n",
	})
	if err := gitwt.New(cfg.SyncDir).Clone(bare); err != nil {
		t.Fatal(err)
	}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	return cfg, bare
}

// routedSyncHost is a routed host with repos a and b, each with its own local
// remote and one Claude folder (-a, -b) holding a note not yet synced.
func routedSyncHost(t *testing.T, extra ...string) (*fakeHost, map[string]config.Config, map[string]string) {
	t.Helper()
	h := useFakeHost(t)
	cfgs := routedHost(t, []string{"a", "b"}, "a", []map[string]string{
		{"folder": "-a", "repo": "a"},
		{"folder": "-b", "repo": "b"},
	}, extra...)
	bares := map[string]string{}
	for name, cfg := range cfgs {
		bare := filepath.Join(t.TempDir(), "remote-"+name+".git")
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
		bares[name] = bare
		syncNote(t, cfg, "-"+name, "note-"+name+".md", "from "+name+"\n")
	}
	return h, cfgs, bares
}

// lockIsFree takes the sync dir's lock and gives it back.
func lockIsFree(t *testing.T, syncDir string) {
	t.Helper()
	l, err := lock.Acquire(syncDir)
	if err != nil {
		t.Errorf("the lock is not free: %v", err)
		return
	}
	l.Release()
}

func TestSync_SingleRepoPushesPullsAndLeavesTheLockFree(t *testing.T) {
	cfg, bare := singleSyncHost(t)
	syncNote(t, cfg, "p1", "local.md", "written here\n")

	code, out := syncOnce(t, "--once")
	if code != 0 || out != "memory: synced\n" {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	if files := bareFiles(t, bare); !strings.Contains(files, "projects/p1/memory/local.md") {
		t.Errorf("the remote holds:\n%s", files)
	}
	if b, err := os.ReadFile(filepath.Join(cfg.ClaudeProjectsDir, "p1", "memory", "remote.md")); err != nil || string(b) != "from the remote\n" {
		t.Errorf("the remote's note in the Claude tree: %q %v", b, err)
	}
	lockIsFree(t, cfg.SyncDir)

	head := bareHead(t, bare)
	code, out = syncOnce(t, "--once")
	if code != 0 || out != "memory: synced\n" {
		t.Fatalf("second run: exit %d, stdout %q", code, out)
	}
	if bareHead(t, bare) != head {
		t.Error("a second run with nothing new changed the remote")
	}
}

func TestSync_RoutedSyncsEveryRepoItHas(t *testing.T) {
	_, cfgs, bares := routedSyncHost(t, "client-x") // client-x is not on this host
	code, out := syncOnce(t, "--once")
	if code != 0 || out != "a: synced\nb: synced\n" {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	for name, other := range map[string]string{"a": "b", "b": "a"} {
		files := bareFiles(t, bares[name])
		if !strings.Contains(files, "note-"+name+".md") || strings.Contains(files, "note-"+other+".md") {
			t.Errorf("remote of %s holds:\n%s", name, files)
		}
		lockIsFree(t, cfgs[name].SyncDir)
	}
}

func TestSync_OneUnreachableRemoteDoesNotStopTheOthers(t *testing.T) {
	_, cfgs, bares := routedSyncHost(t)
	if err := gitwt.New(cfgs["a"].SyncDir).SetRemote(filepath.Join(t.TempDir(), "gone.git")); err != nil {
		t.Fatal(err)
	}
	code, out := syncOnce(t, "--once")
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if code != 1 || len(lines) != 2 || !strings.HasPrefix(lines[0], "a: failed: ") || lines[1] != "b: synced" {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	if !strings.Contains(bareFiles(t, bares["b"]), "note-b.md") {
		t.Error("b was not pushed")
	}
}

func TestSync_RepoFlagLeavesTheOtherRepoAlone(t *testing.T) {
	_, cfgs, bares := routedSyncHost(t)
	before, head := dirSums(t, cfgs["a"].SyncDir), bareHead(t, bares["a"])
	code, out := syncOnce(t, "--once", "--repo", "b")
	if code != 0 || out != "b: synced\n" {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	if after := dirSums(t, cfgs["a"].SyncDir); after != before {
		t.Errorf("a's sync folder changed:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if bareHead(t, bares["a"]) != head {
		t.Error("a's remote changed")
	}
}

func TestSync_HeldLockFailsAtOnceAndTouchesNothing(t *testing.T) {
	cfg, bare := singleSyncHost(t)
	syncNote(t, cfg, "p1", "local.md", "x\n")
	l, err := lock.Acquire(cfg.SyncDir)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	var called []string
	oldStatus, oldStop, oldStart := statusFn, stopFn, startFn
	t.Cleanup(func() { statusFn, stopFn, startFn = oldStatus, oldStop, oldStart })
	statusFn = func() (string, error) { called = append(called, "status"); return "running", nil }
	stopFn = func() error { called = append(called, "stop"); return nil }
	startFn = func() error { called = append(called, "start"); return nil }

	before, head := dirSums(t, cfg.SyncDir), bareHead(t, bare)
	began := time.Now()
	code, out := syncOnce(t, "--once")
	if took := time.Since(began); took > 10*time.Second {
		t.Errorf("waited %v for a held lock", took)
	}
	if code != 1 || !strings.HasPrefix(out, "memory: failed: ") || !strings.Contains(out, "service") || strings.Count(out, "\n") != 1 {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	if len(called) != 0 {
		t.Errorf("the service was touched: %v", called)
	}
	if dirSums(t, cfg.SyncDir) != before || bareHead(t, bare) != head {
		t.Error("something changed although the lock was held")
	}
}

func TestSync_HeldLockOfOneRepoLeavesItUntouched(t *testing.T) {
	_, cfgs, _ := routedSyncHost(t)
	l, err := lock.Acquire(cfgs["a"].SyncDir)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	before := dirSums(t, cfgs["a"].SyncDir)
	code, out := syncOnce(t, "--once")
	if code != 1 || !strings.HasPrefix(out, "a: failed: ") || !strings.HasSuffix(out, "\nb: synced\n") {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	if after := dirSums(t, cfgs["a"].SyncDir); after != before {
		t.Errorf("a's sync folder changed:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

// wantOnlyBFailed is a run in which a syncs and b fails, with nothing pushed
// for b.
func wantOnlyBFailed(t *testing.T, bares map[string]string, reason string, args ...string) {
	t.Helper()
	head := bareHead(t, bares["b"])
	code, out := syncOnce(t, args...)
	if code != 1 || !strings.HasPrefix(out, "a: synced\nb: failed: ") || !strings.Contains(out, reason) {
		t.Fatalf("exit %d, stdout %q, want b failed with %q", code, out, reason)
	}
	if bareHead(t, bares["b"]) != head {
		t.Error("b was pushed")
	}
}

func TestSync_FailedPrivateOnlyCheckPushesNothing(t *testing.T) {
	_, cfgs, bares := routedSyncHost(t)
	b := cfgs["b"]
	b.PrivateOnly, b.RemoteURL = true, bares["b"] // not a GitHub mem-* repo: refused offline
	if err := config.Save(b); err != nil {
		t.Fatal(err)
	}
	wantOnlyBFailed(t, bares, "private", "--once")
}

func TestSync_RepoHeldEarlierPushesNothing(t *testing.T) {
	_, cfgs, bares := routedSyncHost(t)
	rec := loopFailedPath(cfgs["b"].SyncDir)
	if err := os.MkdirAll(filepath.Dir(rec), 0o700); err != nil {
		t.Fatal(err)
	}
	body := "2026-01-01T00:00:00Z " + heldMarker + "check failed, nothing syncs until it passes: x\n"
	if err := os.WriteFile(rec, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	wantOnlyBFailed(t, bares, "held", "--once")
	if got, err := os.ReadFile(rec); err != nil || string(got) != body {
		t.Errorf("the hold record changed: %q %v", got, err)
	}
}

func TestSync_ActiveForeignWriter(t *testing.T) {
	h, cfgs, bares := routedSyncHost(t)
	setForeign(t, cfgs["b"], foreign.Writer{SystemdUnit: "old-sync.timer"})
	h.setUnit("old-sync.timer", "enabled")

	// As for a service start, the writer refuses the whole run.
	heads := bareHead(t, bares["a"]) + bareHead(t, bares["b"])
	code, out := syncOnce(t, "--once")
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if code != 1 || len(lines) != 2 || !strings.HasPrefix(lines[0], "a: failed: ") || !strings.HasPrefix(lines[1], "b: failed: ") || !strings.Contains(out, "foreign writer") {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	if bareHead(t, bares["a"])+bareHead(t, bares["b"]) != heads {
		t.Error("something was pushed")
	}
	// Ignoring it at the start still holds the repo that lists it.
	wantOnlyBFailed(t, bares, "foreign writer", "--once", "--ignore-foreign-writers")
}

// The pause outlasts the writer: the next run of a timer is not the cleanup
// that ends it, and would mirror what the writer left behind.
func TestSync_ForeignWriterPauseOutlastsTheWriter(t *testing.T) {
	h, cfgs, bares := routedSyncHost(t)
	setForeign(t, cfgs["b"], foreign.Writer{SystemdUnit: "old-sync.timer"})
	h.setUnit("old-sync.timer", "enabled")
	if code, out := syncOnce(t, "--once"); code != 1 {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	h.setUnit("old-sync.timer", "disabled")
	for range 2 {
		wantOnlyBFailed(t, bares, "foreign writer", "--once")
	}
	if _, err := os.Stat(foreignHeldPath(cfgs["a"].SyncDir)); err == nil {
		t.Error("only the repo that lists the writer is paused")
	}
	if code, out := syncOnce(t, "--once", "--ignore-foreign-writers"); code != 0 || out != "a: synced\nb: synced\n" {
		t.Fatalf("after the cleanup: exit %d, stdout %q", code, out)
	}
	if code, out := syncOnce(t, "--once"); code != 0 {
		t.Fatalf("the pause came back: exit %d, stdout %q", code, out)
	}
}

// A paused repo's record of the last sync stays as it was: written anew during
// the pause it would forget a note deleted meanwhile, and that note came back.
func TestSync_DeleteDuringAForeignWriterPauseIsKept(t *testing.T) {
	h, cfgs, bares := routedSyncHost(t)
	setForeign(t, cfgs["b"], foreign.Writer{SystemdUnit: "old-sync.timer"})
	h.setUnit("old-sync.timer", "disabled")
	const note = "projects/-b/memory/note-b.md"
	if code, out := syncOnce(t, "--once"); code != 0 || !strings.Contains(bareFiles(t, bares["b"]), note) {
		t.Fatalf("exit %d, stdout %q, want the note pushed", code, out)
	}
	h.setUnit("old-sync.timer", "enabled")
	local := filepath.Join(cfgs["b"].ClaudeProjectsDir, "-b", "memory", "note-b.md")
	if err := os.Remove(local); err != nil {
		t.Fatal(err)
	}
	wantOnlyBFailed(t, bares, "foreign writer", "--once", "--ignore-foreign-writers")
	h.setUnit("old-sync.timer", "disabled")
	if code, out := syncOnce(t, "--once", "--ignore-foreign-writers"); code != 0 {
		t.Fatalf("after the cleanup: exit %d, stdout %q", code, out)
	}
	if _, err := os.Stat(local); err == nil || strings.Contains(bareFiles(t, bares["b"]), note) {
		t.Error("the deleted note came back")
	}
}

// A pause the service left is not lifted by a timer either.
func TestSync_KeepsThePauseOfAStoppedService(t *testing.T) {
	_, cfgs, bares := routedSyncHost(t)
	rec := foreignHeldPath(cfgs["b"].SyncDir)
	if err := os.MkdirAll(filepath.Dir(rec), 0o700); err != nil {
		t.Fatal(err)
	}
	body := "2026-01-01T00:00:00Z foreign writer seen: restart after cleanup (x)\n"
	if err := os.WriteFile(rec, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	wantOnlyBFailed(t, bares, "foreign writer", "--once")
	if got, err := os.ReadFile(rec); err != nil || string(got) != body {
		t.Errorf("the pause changed: %q %v", got, err)
	}
}

func TestSync_SingleRepoForeignWriterPause(t *testing.T) {
	cfg, bare := singleSyncHost(t)
	h := useFakeHost(t)
	setForeign(t, cfg, foreign.Writer{SystemdUnit: "old-sync.timer"})
	syncNote(t, cfg, "p1", "local.md", "from here\n")
	head := bareHead(t, bare)
	for _, state := range []string{"enabled", "disabled"} {
		h.setUnit("old-sync.timer", state)
		code, out := syncOnce(t, "--once")
		if code != 1 || !strings.HasPrefix(out, "memory: failed: ") || !strings.Contains(out, "foreign writer") || bareHead(t, bare) != head {
			t.Fatalf("%s: exit %d, stdout %q", state, code, out)
		}
	}
	for _, args := range [][]string{{"--once", "--ignore-foreign-writers"}, {"--once"}} {
		if code, out := syncOnce(t, args...); code != 0 || out != "memory: synced\n" {
			t.Fatalf("%v: exit %d, stdout %q", args, code, out)
		}
	}
}

func TestSync_WrongUsage(t *testing.T) {
	_, _, bares := routedSyncHost(t)
	head := bareHead(t, bares["a"])
	for _, args := range [][]string{
		nil,
		{"--once", "--bogus"},
		{"--once", "--repo", "nope"},
		{"--once", "extra"},
		{"--once", "--repo", ""},
		{"--once", "--timeout", "-1s"},
	} {
		var code int
		out, errs := captureBoth(t, func() { code = runSync(args) })
		if code != 2 || out != "" || errs == "" {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, out, errs)
		}
		if args == nil && (strings.Count(errs, "\n") != 1 || !strings.Contains(errs, "run")) {
			t.Errorf("without --once: %q, want one line that names `run`", errs)
		}
	}
	if bareHead(t, bares["a"]) != head {
		t.Error("a refused command pushed")
	}
}

// The advice must not be a command that drops the flags of this one, and the
// help must hold for a host with a routes file.
func TestSync_PauseAdviceAndHelp(t *testing.T) {
	h, cfgs, _ := routedSyncHost(t)
	setForeign(t, cfgs["b"], foreign.Writer{SystemdUnit: "old-sync.timer"})
	h.setUnit("old-sync.timer", "enabled")
	syncOnce(t, "--once")
	h.setUnit("old-sync.timer", "disabled")
	code, out := syncOnce(t, "--once")
	if code != 1 || !strings.Contains(out, "check that the writer is off") || strings.Contains(out, "claude-memsync sync") {
		t.Errorf("exit %d, stdout %q", code, out)
	}
	_, errs := captureBoth(t, func() { runSync([]string{"-h"}) })
	if !strings.Contains(errs, "still holds it") {
		t.Errorf("help: %q", errs)
	}
}

// A single repo has no hold behind the flag: it must not sync past a writer
// that is still there.
func TestSync_SingleRepoPauseIsNotEndedWhileTheWriterIsActive(t *testing.T) {
	cfg, bare := singleSyncHost(t)
	h := useFakeHost(t)
	setForeign(t, cfg, foreign.Writer{SystemdUnit: "old-sync.timer"})
	syncNote(t, cfg, "p1", "local.md", "from here\n")
	h.setUnit("old-sync.timer", "enabled")
	syncOnce(t, "--once")
	head := bareHead(t, bare)
	code, out := syncOnce(t, "--once", "--ignore-foreign-writers")
	if code != 1 || !strings.Contains(out, "foreign writer") || bareHead(t, bare) != head {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	if _, err := os.Stat(foreignHeldPath(cfg.SyncDir)); err != nil {
		t.Errorf("the pause is gone: %v", err)
	}
}

// A repo that failed the check is held, as by the service: switching
// privateOnly off does not let the next run push it.
func TestSync_FailedPrivateOnlyCheckHoldsTheRepo(t *testing.T) {
	_, cfgs, bares := routedSyncHost(t)
	b := cfgs["b"]
	b.PrivateOnly, b.RemoteURL = true, bares["b"]
	if err := config.Save(b); err != nil {
		t.Fatal(err)
	}
	wantOnlyBFailed(t, bares, "private", "--once")
	rec, err := os.ReadFile(loopFailedPath(b.SyncDir))
	if err != nil || !isHeldRecord(rec) {
		t.Fatalf("no hold record: %q %v", rec, err)
	}
	b.PrivateOnly = false
	if err := config.Save(b); err != nil {
		t.Fatal(err)
	}
	wantOnlyBFailed(t, bares, "held", "--once")
	if got, err := os.ReadFile(loopFailedPath(b.SyncDir)); err != nil || string(got) != string(rec) {
		t.Errorf("the hold record changed: %q %v", got, err)
	}
}

// The signal arrives while the first repo's push is on its way: the remote's
// hook says so and then waits for the test, for a bounded time.
func TestSync_InterruptFinishesTheRepoAndSkipsTheRest(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the remote's hook is a shell script")
	}
	_, cfgs, bares := routedSyncHost(t)
	tmp := t.TempDir()
	reached, release := filepath.Join(tmp, "reached"), filepath.Join(tmp, "release")
	hook := "#!/bin/sh\n: > '" + reached + "'\ni=0\nwhile [ ! -f '" + release + "' ] && [ $i -lt 400 ]; do sleep 0.05; i=$((i+1)); done\n"
	if err := os.MkdirAll(filepath.Join(bares["a"], "hooks"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bares["a"], "hooks", "pre-receive"), []byte(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	letGo := func() { _ = os.WriteFile(release, nil, 0o600) }
	t.Cleanup(letGo)

	sig := make(chan os.Signal, 2)
	oldNotify, oldExit := notifySignals, exitFn
	t.Cleanup(func() { notifySignals, exitFn = oldNotify, oldExit })
	notifySignals = func() (<-chan os.Signal, func()) { return sig, func() {} }
	exitFn = func(int) { t.Error("one signal must not exit") }

	head := bareHead(t, bares["b"])
	stop, signalled := make(chan struct{}), make(chan bool, 1)
	go func() {
		defer letGo()
		deadline := time.After(20 * time.Second)
		for {
			if _, err := os.Stat(reached); err == nil {
				break
			}
			select {
			case <-stop:
				signalled <- false
				return
			case <-deadline:
				signalled <- false
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
		sig <- syscall.SIGINT
		for i := 0; len(sig) > 0 && i < 500; i++ {
			time.Sleep(10 * time.Millisecond)
		}
		taken := len(sig) == 0
		time.Sleep(100 * time.Millisecond) // taken off the channel, now noted
		signalled <- taken
	}()

	code, out := syncOnce(t, "--once")
	close(stop)
	if !<-signalled {
		t.Errorf("the signal was not taken during a's push (exit %d, stdout %q)", code, out)
	}
	if code != 1 || out != "a: synced\nb: failed: interrupted\n" {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	if !strings.Contains(bareFiles(t, bares["a"]), "note-a.md") {
		t.Error("the repo being synced was not finished")
	}
	if bareHead(t, bares["b"]) != head {
		t.Error("b was pushed after the interrupt")
	}
	lockIsFree(t, cfgs["a"].SyncDir)
	lockIsFree(t, cfgs["b"].SyncDir)
}
