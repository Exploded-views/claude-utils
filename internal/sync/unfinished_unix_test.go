//go:build !windows

package sync

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/MarimerLLC/claude-utils/internal/gitwt"
)

// What a cycle that could not finish leaves, and what comes after it.

// brokenGit puts a git first on PATH that does action, once or always, when its
// arguments match the shell pattern: from arm on, until working.
func brokenGit(t *testing.T, pattern, action string, once bool) (arm, working func()) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	bin := t.TempDir()
	armed, hit := filepath.Join(bin, "armed"), filepath.Join(bin, "hit")
	disarm := ""
	if once {
		disarm = "rm '" + armed + "'; "
	}
	fake := "#!/bin/sh\n" +
		"if [ -e '" + armed + "' ]; then case \" $* \" in\n" +
		pattern + ") : >'" + hit + "'; " + disarm + action + ";;\n" +
		"esac; fi\n" +
		"exec '" + realGit + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(fake), 0o700); err != nil {
		t.Fatal(err)
	}
	old := os.Getenv("PATH")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+old)
	arm = func() {
		if err := os.WriteFile(armed, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return arm, func() {
		if _, err := os.Stat(hit); err != nil {
			t.Error("git was never asked: the test proves nothing")
		}
		t.Setenv("PATH", old)
	}
}

const (
	dies      = "kill -9 $$"
	asksHead  = "*' rev-parse --verify --quiet HEAD '*"
	readsNote = "*' show '*':projects/'*"
)

func (f *pullFixture) wantBoth(name, want string) {
	f.t.Helper()
	if got := f.originFile(name); got != want {
		f.t.Errorf("%s on the remote = %q, want %q", name, got, want)
	}
	if got, _ := f.claudeCopy(name); got != want {
		f.t.Errorf("%s here = %q, want %q", name, got, want)
	}
}

// wantKept fails unless a copy beside the mirror file holds text.
func (f *pullFixture) wantKept(name, text string) {
	f.t.Helper()
	for _, p := range f.backups(name) {
		if b, err := os.ReadFile(p); err == nil && string(b) == text {
			return
		}
	}
	f.t.Errorf("no copy of %s holds the peer's text", name)
}

// The pull brought the peer's text and the cycle ended there: the mirror has
// the only copy. An edit of that note must not go over it.
func TestUnfinishedCycle_TheNextEditKeepsThePeersText(t *testing.T) {
	for name, held := range map[string]bool{"clean.md": false, "leaky.md": true} {
		t.Run(name, func(t *testing.T) {
			f := newPullFixture(t, map[string]string{name: "shared\n"})
			captureLog(t)
			f.loop.pullTick(f.repo, f.roots)
			mine := "mine\n"
			if held {
				mine = "mine: " + fakeSecret() + "\n"
				f.editLocal(name, "first "+mine)
			}
			f.peerPush(name, "from the peer\n")

			working := gitKilledAfterPull(t)
			f.loop.pullTick(f.repo, f.roots)
			f.write(name, mine)
			f.event(name)
			working()
			_ = f.loop.flush(f.repo, f.roots, true)
			f.loop.refreshManifest(f.roots)
			f.loop.pullTick(f.repo, f.roots)

			f.wantKept(name, "from the peer\n")
			if got, _ := f.claudeCopy(name); got != mine {
				t.Errorf("the note here = %q", redact(got))
			}
			if !held {
				f.wantBoth(name, mine)
			}
		})
	}
}

// What was written and deleted while no cycle went through is taken up by the
// next start of the service.
func TestUnfinishedCycle_ARestartTakesUpTheWaitingEdits(t *testing.T) {
	f := newPullFixture(t, map[string]string{"note.md": "shared\n", "gone.md": "g\n"})
	captureLog(t)
	f.loop.pullTick(f.repo, f.roots)
	f.peerPush("note.md", "from the peer\n")

	working := gitKilledAfterPull(t)
	f.loop.pullTick(f.repo, f.roots)
	f.write("note.md", "mine\n")
	f.event("note.md")
	f.write("new.md", "new\n")
	f.event("new.md")
	gone := filepath.Join(f.roots.Claude, "p1", "memory", "gone.md")
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	if _, err := f.loop.handleEvent(nil, f.roots, fsnotify.Event{Name: gone, Op: fsnotify.Remove}); err != nil {
		t.Fatal(err)
	}
	f.loop.pullTick(f.repo, f.roots) // still no answer
	working()

	started := &Loop{Cfg: f.loop.Cfg, Branch: f.loop.Branch, Hostname: f.loop.Hostname}
	if err := started.firstCycle(f.repo, f.roots); err != nil {
		t.Fatal(err)
	}
	f.wantKept("note.md", "from the peer\n")
	f.wantBoth("note.md", "mine\n")
	f.wantBoth("new.md", "new\n")
	if _, ok := f.claudeCopy("gone.md"); ok || f.originHas("projects/p1/memory/gone.md") {
		t.Error("the deleted note came back")
	}
}

// Without an answer about the record nothing was copied into the Claude tree
// yet: its older note must not win over the one that was pulled.
func TestStartCycle_NoReconcileAfterAnUnansweredCatchUp(t *testing.T) {
	f := newPullFixture(t, map[string]string{"note.md": "shared\n"})
	captureLog(t)
	f.loop.pullTick(f.repo, f.roots)
	f.peerPush("note.md", "from the peer\n")
	mustGit(t, f.repo, "pull", "-q", "--rebase", "origin", "main")

	arm, working := brokenGit(t, "*' cat-file '*", dies, false)
	arm()
	f.loop.pullTick(f.repo, f.roots)
	working()
	f.loop.pullTick(f.repo, f.roots)
	f.wantBoth("note.md", "from the peer\n")
}

func TestPropagate_NoAnswerAboutTheOldText(t *testing.T) {
	f := newPullFixture(t, map[string]string{"note.md": "shared\n"})
	captureLog(t)
	f.loop.pullTick(f.repo, f.roots)
	f.peerPush("note.md", "from the peer\n")

	arm, working := brokenGit(t, readsNote, dies, false)
	arm()
	f.loop.pullTick(f.repo, f.roots)
	working()
	f.loop.pullTick(f.repo, f.roots)
	f.wantBoth("note.md", "from the peer\n")
	if kept := f.backups("note.md"); len(kept) != 0 {
		t.Errorf("copies nobody needs: %v", kept)
	}
}

func TestCatchUp_NoAnswerWritesNoEmptyCopy(t *testing.T) {
	f := newPullFixture(t, map[string]string{"note.md": "shared\n"})
	captureLog(t)
	f.loop.pullTick(f.repo, f.roots)
	f.peerPush("note.md", "from the peer\n")
	mustGit(t, f.repo, "pull", "-q", "--rebase", "origin", "main")
	f.write("note.md", "mine\n")

	arm, working := brokenGit(t, readsNote, dies, false)
	arm()
	if err := f.loop.catchUp(f.repo, f.roots); err == nil {
		t.Error("no error, although git did not answer")
	}
	working()
	if err := f.loop.catchUp(f.repo, f.roots); err != nil {
		t.Fatal(err)
	}
	if kept := f.backups("note.md"); len(kept) != 1 {
		t.Errorf("copies: %v, want one", kept)
	}
	f.wantKept("note.md", "from the peer\n")
}

func TestRefuseLocalOnly_NoAnswerIsNoPermission(t *testing.T) {
	f := newPullFixture(t, map[string]string{"note.md": "shared\n"})
	captureLog(t)
	arm, working := brokenGit(t, "*' refs/remotes/origin/main '*", dies, false)
	arm()
	if err := refuseLocalOnly(f.repo, "main"); err == nil {
		t.Error("the fetched tree was not checked, and nobody says so")
	}
	working()
	if err := refuseLocalOnly(f.repo, "main"); err != nil {
		t.Error(err)
	}
	if err := refuseLocalOnly(f.repo, "none-yet"); err != nil {
		t.Errorf("a branch the remote has not: %v", err)
	}
}

// The abort resets the files, so what was set aside for the pull waits for it.
func TestFlush_AFailedAbortLeavesThePark(t *testing.T) {
	f := newPullFixture(t, map[string]string{"clean.md": "a\nb\n", "leaky.md": "shared\n"})
	captureLog(t)
	f.loop.pullTick(f.repo, f.roots)
	mine := "mine: " + fakeSecret() + "\n"
	f.editLocal("leaky.md", mine)
	f.editLocal("clean.md", "a\nlocal\n")
	f.peerPush("clean.md", "a\npeer\n")

	arm, working := brokenGit(t, "*' rebase --abort '*", "exit 1", false)
	arm()
	f.loop.pullTick(f.repo, f.roots)
	if !f.repo.RebaseInProgress() {
		t.Fatal("no rebase is stopped: the test proves nothing")
	}
	if !parkedOnDisk(f) {
		t.Error("the held-back note was put into the stopped rebase")
	}
	working()
	f.loop.pullTick(f.repo, f.roots)
	if f.repo.RebaseInProgress() || parkedOnDisk(f) {
		t.Errorf("rebase stopped %v, parked %v", f.repo.RebaseInProgress(), parkedOnDisk(f))
	}
	if got, _ := f.workFile("projects/p1/memory/leaky.md"); got != mine {
		t.Errorf("the held-back note = %q", redact(got))
	}
}

// A person begins a rebase and its first editor is open: HEAD is on the branch
// and the reflog knows of no start, as after a kill of ours. An old marker lies
// there too.
func TestInterrupted_HandRebaseWithItsFirstEditorOpen(t *testing.T) {
	f := newPullFixture(t, map[string]string{"clean.md": "a\nb\n", "other.md": "o\n"})
	captureLog(t)
	f.loop.pullTick(f.repo, f.roots)
	f.editLocal("other.md", "local\n")
	if _, err := CommitMirror(f.repo, f.loop.Cfg, "c"); err != nil {
		t.Fatal(err)
	}
	f.peerPush("clean.md", "a\npeer\n")
	mustGit(t, f.repo, "fetch", "-q", "origin")
	markDaemonPull(t, f)

	tmp := t.TempDir()
	opened, closed := filepath.Join(tmp, "opened"), filepath.Join(tmp, "closed")
	editor := filepath.Join(tmp, "editor")
	script := "#!/bin/sh\n: >'" + opened + "'\n" +
		"i=0\nwhile [ ! -f '" + closed + "' ] && [ $i -lt 400 ]; do sleep 0.05; i=$((i+1)); done\n"
	if err := os.WriteFile(editor, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	hand := exec.Command("git", "-C", f.repo.Dir, "rebase", "-i", "origin/main")
	hand.Env = append(os.Environ(), "GIT_SEQUENCE_EDITOR="+editor)
	if err := hand.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- hand.Wait() }()
	t.Cleanup(func() { _ = os.WriteFile(closed, nil, 0o600) })
	for i := 0; ; i++ {
		if _, err := os.Stat(opened); err == nil {
			break
		}
		if i == 400 {
			t.Fatal("the editor never opened")
		}
		time.Sleep(25 * time.Millisecond)
	}
	if branch, err := f.repo.CurrentBranch(); err != nil || branch != "main" || !f.repo.RebaseInProgress() {
		t.Fatalf("setup: on %q %v, rebase %v", branch, err, f.repo.RebaseInProgress())
	}

	f.loop.pullTick(f.repo, f.roots)
	f.loop.pullTick(f.repo, f.roots)
	if !f.repo.RebaseInProgress() {
		t.Error("the rebase begun by hand was aborted")
	}
	if err := os.WriteFile(closed, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Errorf("the rebase begun by hand failed: %v", err)
	}
	if got := mustGit(t, f.repo, "show", "HEAD:projects/p1/memory/clean.md"); got != "a\npeer\n" {
		t.Errorf("after it the note = %q", got)
	}
}

func TestPark_NoAnswerAboutHeadParksNothing(t *testing.T) {
	f := newPullFixture(t, map[string]string{"leaky.md": "shared\n"})
	captureLog(t)
	f.editLocal("leaky.md", "mine\n")
	arm, working := brokenGit(t, asksHead, dies, false)
	arm()
	if _, err := parkUncommitted(f.repo); err == nil {
		t.Error("parked without knowing where the pull begins")
	}
	working()
	if parkedOnDisk(f) {
		t.Error("a park was recorded")
	}
	if got, _ := f.workFile("projects/p1/memory/leaky.md"); got != "mine\n" {
		t.Errorf("the note = %q", got)
	}
}

func TestFlush_NoAnswerRightBeforeThePull(t *testing.T) {
	f := newPullFixture(t, map[string]string{"note.md": "shared\n"})
	captureLog(t)
	f.loop.pullTick(f.repo, f.roots)
	f.peerPush("note.md", "from the peer\n")

	arm, working := brokenGit(t, asksHead, dies, true)
	old := beforePullCheck
	t.Cleanup(func() { beforePullCheck = old })
	beforePullCheck = func(*gitwt.Repo) { arm() }
	f.loop.pullTick(f.repo, f.roots)
	beforePullCheck = old
	working()
	f.loop.pullTick(f.repo, f.roots)
	f.wantBoth("note.md", "from the peer\n")
}

func TestFinishParked_TheBranchLostItsCommit(t *testing.T) {
	f := newPullFixture(t, map[string]string{"leaky.md": "shared\n"})
	captureLog(t)
	f.editLocal("leaky.md", "mine\n")
	if _, err := parkUncommitted(f.repo); err != nil {
		t.Fatal(err)
	}
	mustGit(t, f.repo, "symbolic-ref", "HEAD", "refs/heads/none")
	if err := finishParked(f.repo, f.roots); err == nil || !strings.Contains(err.Error(), "no commit") {
		t.Errorf("err = %v", err)
	}
	if !parkedOnDisk(f) {
		t.Error("the park is gone")
	}
}

// While it lasts the log and `status` say so, and the edits wait. The next cycle
// that edits start shares them, without waiting for the pull tick.
func TestUnfinishedCycle_IsShownAndTheNextEditEndsIt(t *testing.T) {
	f := newPullFixture(t, map[string]string{"note.md": "shared\n"})
	logs := captureLog(t)
	f.loop.pullTick(f.repo, f.roots)
	if _, ok := UnfinishedSince(f.repo.Dir); ok || f.loop.unfinished {
		t.Fatal("unfinished after a good cycle")
	}
	f.peerPush("note.md", "from the peer\n")

	working := gitKilledAfterPull(t)
	f.loop.pullTick(f.repo, f.roots)
	since, ok := UnfinishedSince(f.repo.Dir)
	if !ok || since.IsZero() {
		t.Errorf("status does not know: %v %v", since, ok)
	}
	for range 2 {
		logs.Reset()
		f.write("note.md", "mine\n")
		f.event("note.md")
		f.loop.localTick(f.repo, f.roots)
		if n := strings.Count(logs.String(), "are not shared"); n != 1 {
			t.Errorf("want one line per cycle, got %d:\n%s", n, logs)
		}
	}
	if again, _ := UnfinishedSince(f.repo.Dir); !again.Equal(since) {
		t.Errorf("the time moved: %v -> %v", since, again)
	}
	if got, _ := f.workFile("projects/p1/memory/note.md"); got != "from the peer\n" {
		t.Errorf("the mirror holds %q", got)
	}
	working()

	f.write("note.md", "mine again\n")
	f.event("note.md")
	f.loop.localTick(f.repo, f.roots)
	f.wantKept("note.md", "from the peer\n")
	f.wantBoth("note.md", "mine again\n")
	if _, ok := UnfinishedSince(f.repo.Dir); ok || f.loop.unfinished {
		t.Error("still unfinished after a good cycle")
	}
}
