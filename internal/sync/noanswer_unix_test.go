//go:build !windows

package sync

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/MarimerLLC/claude-utils/internal/proc"
)

// A git that gives no answer (killed, refused after KillAll, not started) has
// not said that there is nothing.

// gitKilledAfterPull puts a git first on PATH that dies whenever it is asked
// for HEAD once a rebase has begun. The function returned takes it away.
func gitKilledAfterPull(t *testing.T) (working func()) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	bin := t.TempDir()
	pulled := filepath.Join(bin, "pulled")
	fake := "#!/bin/sh\n" +
		"for last; do :; done\n" +
		"case \" $* \" in\n" +
		"*' rebase '*) : >'" + pulled + "';;\n" +
		"*' rev-parse '*) [ \"$last\" = HEAD ] && [ -e '" + pulled + "' ] && kill -9 $$;;\n" +
		"esac\n" +
		"exec '" + realGit + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(fake), 0o700); err != nil {
		t.Fatal(err)
	}
	old := os.Getenv("PATH")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+old)
	return func() {
		if _, err := os.Stat(pulled); err != nil {
			t.Error("no rebase ran: the test proves nothing")
		}
		t.Setenv("PATH", old)
	}
}

// The service's cycle: git dies right after the pull, with a note held back
// that the peer changed too.
func TestPullTick_GitKilledAfterThePullKeepsThePeersText(t *testing.T) {
	f := newPullFixture(t, map[string]string{"leaky.md": "shared\n"})
	captureLog(t)
	f.loop.pullTick(f.repo, f.roots)
	mine := "mine: " + fakeSecret() + "\n"
	f.editLocal("leaky.md", mine)
	f.peerPush("leaky.md", "from the peer\n")

	working := gitKilledAfterPull(t)
	f.loop.pullTick(f.repo, f.roots)
	working()
	f.loop.pullTick(f.repo, f.roots)

	kept := f.backups("leaky.md")
	if len(kept) != 1 {
		t.Fatalf("copies of the peer's text: %v, want one", kept)
	}
	if b, err := os.ReadFile(kept[0]); err != nil || string(b) != "from the peer\n" {
		t.Errorf("the copy holds %q %v", b, err)
	}
	if got, _ := f.claudeCopy("leaky.md"); got != mine {
		t.Errorf("the note here = %q", got)
	}
	if parkedOnDisk(f) {
		t.Error("the note is still parked")
	}
}

// stoppedRun is a run whose git is killed; the function returned ends it.
func stoppedRun(t *testing.T) (end func()) {
	t.Helper()
	gen := proc.GroupGen()
	proc.KillAll()
	t.Cleanup(proc.Release)
	return func() { proc.ReleaseGen(gen) }
}

func TestFinishParked_AfterAKillLeavesThePark(t *testing.T) {
	f := newPullFixture(t, map[string]string{"leaky.md": "shared\n"})
	captureLog(t)
	f.editLocal("leaky.md", "mine\n")
	f.peerPush("leaky.md", "from the peer\n")
	if _, err := parkUncommitted(f.repo); err != nil {
		t.Fatal(err)
	}
	if err := runPull(f.repo, "main"); err != nil {
		t.Fatal(err)
	}

	for range maxRestoreFailures + 1 { // that many failures would set the path aside
		end := stoppedRun(t)
		err := finishParked(f.repo, f.roots)
		end()
		if err == nil || !parkedOnDisk(f) {
			t.Fatalf("err = %v, parked %v", err, parkedOnDisk(f))
		}
	}
	if err := finishParked(f.repo, f.roots); err != nil {
		t.Fatal(err)
	}
	if kept := f.backups("leaky.md"); len(kept) != 1 {
		t.Errorf("copies of the peer's text: %v, want one", kept)
	}
}

func TestLoadPark_UnbornBranchOfAnEarlierVersion(t *testing.T) {
	f := newPullFixture(t, map[string]string{"a.md": "a\n"})
	old := &parkState{PreRev: "HEAD", Paths: []parkedPath{{Path: "projects/p1/memory/a.md", Kind: parkDeleted}}}
	if err := writeParkState(f.repo, old); err != nil {
		t.Fatal(err)
	}
	if st, err := loadPark(f.repo); err != nil || st.PreRev != "" {
		t.Errorf("%+v %v, want no commit", st, err)
	}
}

// Killed after the diff and before the base is read: an index is not merged
// against an empty base, and the stop counts as no failure of the path.
func TestFinishParked_KilledBeforeTheBaseIsRead(t *testing.T) {
	base := "# Memory\n\n## Shared\n- [A](a.md) — a\n"
	f := newPullFixture(t, map[string]string{"MEMORY.md": base})
	captureLog(t)
	f.editLocal("MEMORY.md", base+"\n## Local\n- [L](l.md) — l\n")
	f.peerPush("MEMORY.md", "# Memory\n\n## Peer\n- [P](p.md) — p\n") // and Shared is deleted
	if _, err := parkUncommitted(f.repo); err != nil {
		t.Fatal(err)
	}
	if err := runPull(f.repo, "main"); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(proc.Release)
	for range maxRestoreFailures + 1 {
		gen := proc.GroupGen()
		restore := proc.SetSpawnEndHook(func(_ string, args []string) {
			if slices.Contains(args, "diff") {
				proc.KillAll()
			}
		})
		err := finishParked(f.repo, f.roots)
		restore()
		proc.ReleaseGen(gen)
		if err == nil || !parkedOnDisk(f) {
			t.Fatalf("err = %v, parked %v", err, parkedOnDisk(f))
		}
	}
	if err := finishParked(f.repo, f.roots); err != nil {
		t.Fatal(err)
	}
	got, _ := f.claudeCopy("MEMORY.md")
	if !strings.Contains(got, "## Local") || !strings.Contains(got, "## Peer") || strings.Contains(got, "## Shared") {
		t.Errorf("merged index:\n%s", got)
	}
}

func TestPullMarker_OutlivesAKill(t *testing.T) {
	f := newPullFixture(t, map[string]string{"clean.md": "a\nb\n"})
	captureLog(t)
	f.editLocal("clean.md", "a\nlocal\n")
	if _, err := CommitMirror(f.repo, f.loop.Cfg, "c"); err != nil {
		t.Fatal(err)
	}
	f.peerPush("clean.md", "a\npeer\n")
	if err := runPull(f.repo, "main"); err == nil || !f.repo.RebaseInProgress() {
		t.Fatalf("the pull did not stop: %v", err)
	}

	end := stoppedRun(t)
	clearPullMark(f.repo)
	if !pullMarked(f.repo) {
		t.Fatal("clearPullMark removed the marker of a rebase that is still stopped")
	}
	if err := abortDaemonInterrupted(f.repo); err == nil || errors.Is(err, errHandResolving) {
		t.Errorf("abortDaemonInterrupted = %v, want git's silence", err)
	}
	if !pullMarked(f.repo) {
		t.Fatal("abortDaemonInterrupted removed the marker")
	}
	end()

	if err := abortDaemonInterrupted(f.repo); err != nil {
		t.Fatal(err)
	}
	if f.repo.RebaseInProgress() || pullMarked(f.repo) {
		t.Error("the rebase or its marker is still there")
	}
}

// A run cut short while it saves must leave the old manifest or the new one.
func TestManifestSave_ReplacesTheFile(t *testing.T) {
	dir := t.TempDir()
	m := NewManifest()
	m.Add("p1/memory/a.md")
	if err := m.Save(dir); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(ManifestPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "same-file")
	if err := os.Link(ManifestPath(dir), other); err != nil {
		t.Skip("no hard links here")
	}
	m.Add("p1/memory/b.md")
	if err := m.Save(dir); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(other); err != nil || string(b) != string(before) {
		t.Errorf("Save wrote into the old file: %q %v", b, err)
	}
	if got, err := LoadManifest(dir); err != nil || !got.Has("p1/memory/b.md") {
		t.Errorf("the new manifest: %v", err)
	}
}
