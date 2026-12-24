package sync

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/fsnotify/fsnotify"

	"github.com/MarimerLLC/claude-utils/internal/agecrypt"
	"github.com/MarimerLLC/claude-utils/internal/gitwt"
	"github.com/MarimerLLC/claude-utils/internal/testenv"
)

// The property: text written in the Claude tree of this host is never replaced
// or deleted by what another host pushed unless a copy of it is kept, in the
// Claude tree, in the sync repo's work-tree or in its git objects.

const (
	writtenHere  = "written on this host\n"
	changedThere = "changed on the other host\n"
)

// textAnywhere lists the places that hold text: files, then git objects, those
// no ref reaches included, in the clear or readable with this host's key.
func textAnywhere(t *testing.T, repo *gitwt.Repo, claude, text string) []string {
	t.Helper()
	var at []string
	for _, root := range []string{claude, repo.Dir} {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == ".git" {
					return filepath.SkipDir
				}
				return nil
			}
			b, err := os.ReadFile(p)
			if err == nil && strings.Contains(string(b), text) {
				rel, _ := filepath.Rel(filepath.Dir(root), p)
				at = append(at, rel)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	out, err := repo.Run("cat-file", "--batch-all-objects", "--batch-check")
	if err != nil {
		t.Fatal(err)
	}
	var oids []string
	for _, l := range strings.Split(out, "\n") {
		if f := strings.Fields(l); len(f) == 3 && f[1] == "blob" {
			oids = append(oids, f[0])
		}
	}
	blobs, err := repo.BlobContents(oids)
	if err != nil {
		t.Fatal(err)
	}
	read := agecrypt.PlainReader(repo)
	for i, b := range blobs {
		if p, err := read(b); err == nil && strings.Contains(string(p), text) {
			at = append(at, "git object "+oids[i][:8])
		}
	}
	return at
}

// event hands the loop the watcher's event for a note.
func (f *pullFixture) event(name string) {
	f.t.Helper()
	p := filepath.Join(f.roots.Claude, "p1", "memory", name)
	if _, err := f.loop.handleEvent(nil, f.roots, fsnotify.Event{Name: p, Op: fsnotify.Write}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *pullFixture) write(name, content string) {
	f.t.Helper()
	writeMem(f.t, f.roots.Claude, "p1", name, content)
}

// otherEdit is an edit of another note, with its event, and the cycle it starts.
func (f *pullFixture) otherEdit() {
	f.t.Helper()
	f.write("other.md", "another note\n")
	f.event("other.md")
	if err := f.loop.flush(f.repo, f.roots, true); err != nil {
		f.t.Logf("flush: %v", err)
	}
}

// duringPull runs do once, right before the pull of the next cycle.
func duringPull(t *testing.T, do func()) {
	t.Helper()
	ran := false
	beforePullCheck = func(*gitwt.Repo) {
		if !ran {
			ran = true
			do()
		}
	}
	t.Cleanup(func() {
		beforePullCheck = func(*gitwt.Repo) {}
		if !ran {
			t.Error("setup: no cycle got as far as the pull")
		}
	})
}

func TestNoteReplaced(t *testing.T) {
	for _, c := range []struct {
		name string
		run  func(t *testing.T, f *pullFixture)
		only bool // only that the text is somewhere: the note is in conflict, or the sync repo wins
	}{
		{"control: an edit with its event, then the pull", func(t *testing.T, f *pullFixture) {
			f.peerPush("n.md", changedThere)
			f.write("n.md", writtenHere)
			f.event("n.md")
			f.otherEdit()
		}, true},
		{"control: an edit without its event, then the tick", func(t *testing.T, f *pullFixture) {
			f.peerPush("n.md", changedThere)
			f.write("n.md", writtenHere)
			f.loop.pullTick(f.repo, f.roots)
		}, true},
		{"an edit while the pull runs", func(t *testing.T, f *pullFixture) {
			f.peerPush("n.md", changedThere)
			duringPull(t, func() { f.write("n.md", writtenHere) })
			f.otherEdit()
			f.event("n.md") // it comes after the pull
		}, false},
		{"an edit while the pull of the tick runs", func(t *testing.T, f *pullFixture) {
			f.peerPush("n.md", changedThere)
			duringPull(t, func() { f.write("n.md", writtenHere) })
			f.loop.pullTick(f.repo, f.roots)
			f.event("n.md")
		}, false},
		{"an edit while the pull runs, the note deleted there", func(t *testing.T, f *pullFixture) {
			f.peerPush("n.md", "")
			duringPull(t, func() { f.write("n.md", writtenHere) })
			f.otherEdit()
		}, false},
		{"an edit while the pull runs, the note renamed there", func(t *testing.T, f *pullFixture) {
			f.peerRename("n.md", "renamed.md")
			duringPull(t, func() { f.write("n.md", writtenHere) })
			f.otherEdit()
		}, false},
		{"a new note without its event, one of the same name there", func(t *testing.T, f *pullFixture) {
			f.peerPush("new.md", changedThere)
			f.write("new.md", writtenHere)
			f.otherEdit()
		}, false},
		{"an edit during a hold in the middle of a run", func(t *testing.T, f *pullFixture) {
			held := true
			f.loop.Hold = func() bool { return held }
			f.write("n.md", writtenHere)
			f.event("n.md") // dropped
			f.peerPush("n.md", changedThere)
			held = false
			f.otherEdit()
		}, false},
		{"an edit before a start on hold", func(t *testing.T, f *pullFixture) {
			f.write("n.md", writtenHere)
			f.peerPush("n.md", changedThere)
			var free atomic.Bool
			loop := &Loop{Cfg: f.loop.Cfg, Branch: "main", Hostname: "pc-a", Hold: func() bool { return !free.Load() }}
			loop.Cfg.DebounceMs = 10
			flushes := make(chan error, 64)
			loop.OnFlush = func(_ bool, err error) { flushes <- err }
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- loop.Run(ctx) }()
			awaitFlush(t, flushes, "startup flush")
			free.Store(true)
			f.write("other.md", "another note\n")
			awaitFlush(t, flushes, "flush after the edit")
			cancel()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}, false},
		{"an edit before a start that meets a rebase by hand", func(t *testing.T, f *pullFixture) {
			t.Setenv("GIT_EDITOR", "true")
			rel := "projects/p1/memory/c.md"
			f.peerPush("c.md", "their line\n")
			writeRepoFile(t, f.repo, rel, "our line\n")
			mustGit(t, f.repo, "add", rel)
			mustGit(t, f.repo, "commit", "-q", "-m", "ours")
			if _, err := f.repo.Run("pull", "--rebase", "origin", "main"); err == nil {
				t.Fatal("setup: the pull should stop on a conflict")
			}
			f.write("n.md", writtenHere)
			f.restart()
			f.loop = &Loop{Cfg: f.loop.Cfg, Branch: "main", Hostname: "pc-a"} // that daemon, its start behind it
			writeRepoFile(t, f.repo, rel, "both lines\n")
			mustGit(t, f.repo, "add", rel)
			mustGit(t, f.repo, "rebase", "--continue")
			f.peerPush("n.md", changedThere)
			f.otherEdit()
		}, false},
		{"a Reconcile that fails for a moment, then the pull", func(t *testing.T, f *pullFixture) {
			if os.Geteuid() == 0 {
				t.Fatal("setup: run this as a plain user")
			}
			dir := filepath.Join(f.roots.Mirror, "p1", "memory")
			f.peerPush("n.md", changedThere)
			f.write("n.md", writtenHere)
			if err := os.Chmod(dir, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(dir, 0o700) })
			duringPull(t, func() { os.Chmod(dir, 0o700) })
			f.loop.pullTick(f.repo, f.roots)
		}, false},
		{"a note edited on a read-only host, the tick", func(t *testing.T, f *pullFixture) {
			f.loop.Cfg.ReadOnly = true
			f.write("n.md", writtenHere)
			f.loop.pullTick(f.repo, f.roots)
		}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newPullFixture(t, map[string]string{"n.md": "first text\n", "other.md": "first other\n"})
			logs := captureLog(t)
			f.loop.pullTick(f.repo, f.roots)
			logs.Reset()
			c.run(t, f)
			at := textAnywhere(t, f.repo, f.roots.Claude, writtenHere)
			now, _ := f.claudeCopy("n.md")
			t.Logf("n.md in the Claude tree: %q; the text is in: %q; log:\n%s", now, at, logs)
			if len(at) == 0 {
				t.Error("the text written on this host is gone, no copy anywhere")
			}
			if c.only {
				return
			}
			note := "n.md"
			if got, ok := f.claudeCopy("new.md"); ok && got == writtenHere {
				note = "new.md"
			}
			if got, _ := f.claudeCopy(note); got != writtenHere {
				t.Errorf("%s in the Claude tree is now %q", note, got)
			}
			if n := strings.Count(logs.String(), "propagate: 1 note(s) changed here"); n != 1 {
				t.Errorf("the log says it %d times, want once", n)
			}
			// The other host's text is kept beside it, and the next tick shares
			// this host's.
			if inc := textAnywhere(t, f.repo, f.roots.Claude, changedThere); f.mirrorOf(note, changedThere) != (len(inc) > 0) {
				t.Errorf("the incoming text is not kept beside %s: %q", note, inc)
			}
			f.loop.pullTick(f.repo, f.roots)
			if got := f.originFile(note); got != writtenHere {
				t.Errorf("%s on origin after the next tick: %q", note, got)
			}
		})
	}
}

// mirrorOf reports whether a copy set aside beside the mirror's note holds text.
func (f *pullFixture) mirrorOf(name, text string) bool {
	f.t.Helper()
	files, err := filepath.Glob(filepath.Join(f.roots.Mirror, "p1", "memory", name+".from-remote-*"))
	if err != nil {
		f.t.Fatal(err)
	}
	for _, p := range files {
		if b, err := os.ReadFile(p); err == nil && string(b) == text {
			return true
		}
	}
	return false
}

// A MEMORY.md written during a pull is merged with the incoming one, section by
// section; where both changed the same text, this host's stays.
func TestNoteReplaced_IndexWrittenWhileThePullRuns(t *testing.T) {
	const list, text = "- [a](a.md) one\n", "## S\n\n"
	for _, c := range []struct{ name, base, here, there, want string }{
		{"two entries", list, list + "- [h](h.md) here\n", list + "- [t](t.md) there\n", ""},
		{"the same text", text + "old\n", text + "text here\n", text + "text there\n", text + "text here\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newPullFixture(t, map[string]string{"MEMORY.md": c.base, "other.md": "first other\n"})
			captureLog(t)
			f.loop.pullTick(f.repo, f.roots)
			f.peerPush("MEMORY.md", c.there)
			duringPull(t, func() { f.write("MEMORY.md", c.here) })
			f.otherEdit()
			got, _ := f.claudeCopy("MEMORY.md")
			if c.want != "" {
				if got != c.want || !f.mirrorOf("MEMORY.md", c.there) {
					t.Errorf("MEMORY.md = %q; the incoming one kept beside it: %v", got, f.mirrorOf("MEMORY.md", c.there))
				}
				return
			}
			for _, s := range []string{"(a.md) one", "(h.md) here", "(t.md) there"} {
				if !strings.Contains(got, s) {
					t.Errorf("%q is missing in %q", s, got)
				}
			}
			f.loop.pullTick(f.repo, f.roots)
			if o := f.originFile("MEMORY.md"); o != got {
				t.Errorf("origin has %q, this host %q", o, got)
			}
		})
	}
}

// On a read-only host the sync repo wins, but a text it replaces is kept, once.
func TestReadOnly_KeepsTheTextItReplaces(t *testing.T) {
	f := newPullFixture(t, map[string]string{"n.md": "first text\n"})
	logs := captureLog(t)
	f.loop.Cfg.ReadOnly = true
	for range 2 {
		f.write("n.md", writtenHere)
		f.loop.pullTick(f.repo, f.roots)
		if got, _ := f.claudeCopy("n.md"); got != "first text\n" {
			t.Errorf("n.md = %q", got)
		}
	}
	files, _ := filepath.Glob(filepath.Join(f.repo.Dir, ".state", "replaced", "p1", "n.md.*"))
	if len(files) != 1 {
		t.Fatalf("kept copies: %q, want one", files)
	}
	if b, _ := os.ReadFile(files[0]); string(b) != writtenHere {
		t.Errorf("the kept copy holds %q", b)
	}
	if !strings.Contains(logs.String(), ".state/replaced") || strings.Contains(logs.String(), "n.md") {
		t.Errorf("the log should name the folder and no note:\n%s", logs)
	}
	if st := mustGit(t, f.repo, "status", "--porcelain"); strings.TrimSpace(st) != "" {
		t.Errorf("the kept copy shows up in git: %s", st)
	}
}

// Every write into the Claude tree goes through replaceNote. In a function that
// names a Claude path, only the calls listed here may write, all of them to the
// mirror's side.
func TestClaudeTree_OnlyReplaceNoteWrites(t *testing.T) {
	writers := map[string]bool{
		"writeAtomic": true, "writeAtomicIf": true, "writeSynced": true, "writeBackup": true, "renameFile": true, "moveFile": true,
		"os.Remove": true, "os.RemoveAll": true, "os.Rename": true, "os.WriteFile": true, "os.Create": true, "os.OpenFile": true,
		"os.Truncate": true, "os.Link": true, "os.Symlink": true,
	}
	allowed := map[string]string{"replaceNote": "dst", "Reconcile": "mp", "takeIncoming": "mirror", "keepIncoming": "wp", "CopyToMirror": "dst"}
	files, err := filepath.Glob(filepath.Join(testenv.SrcDir(), "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			claude := false
			var targets []string
			ast.Inspect(fn, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.SelectorExpr:
					claude = claude || n.Sel.Name == "Claude"
				case *ast.CallExpr:
					if writers[types.ExprString(n.Fun)] {
						targets = append(targets, types.ExprString(n.Args[0]))
					}
				}
				return true
			})
			if !claude {
				continue
			}
			for _, to := range targets {
				seen++
				if allowed[fn.Name.Name] != to {
					t.Errorf("%s: %s writes to %s; a note in the Claude tree is changed by replaceNote only", name, fn.Name.Name, to)
				}
			}
		}
	}
	if seen < 5 {
		t.Errorf("only %d writes seen: the test no longer finds them", seen)
	}
}

// A member whose identity file is away for a time and comes back: no admission,
// so nothing is encrypted anew for it.
func TestNoteReplaced_IdentityAwayAndBack(t *testing.T) {
	for _, restart := range []bool{false, true} {
		name := "same daemon"
		if restart {
			name = "daemon started anew"
		}
		t.Run(name, func(t *testing.T) {
			origin := ageEnv(t)
			a := newAgeHost(t, origin, "aaa", true)
			a.edit("n.md", "first text\n")
			if err := a.flushRetry(); err != nil {
				t.Fatal(err)
			}
			k := newAgeHost(t, origin, "kkk", false)
			k.join(a)
			k.loop.pullTick(k.repo, k.roots)
			if k.claude("n.md") != "first text\n" {
				t.Fatal("setup: k has not got the note")
			}
			logs := captureLog(t)
			id := agecrypt.IdentityPath(k.repo)
			if err := os.Rename(id, id+".aside"); err != nil {
				t.Fatal(err)
			}
			_ = k.loop.flush(k.repo, k.roots, true)
			writeMem(t, k.roots.Claude, "p1", "n.md", writtenHere)
			p := filepath.Join(k.roots.Claude, "p1", "memory", "n.md")
			if _, err := k.loop.handleEvent(nil, k.roots, fsnotify.Event{Name: p, Op: fsnotify.Write}); err != nil {
				t.Fatal(err)
			}
			theirs := func(text string) {
				a.edit("n.md", text)
				if err := a.flushRetry(); err != nil {
					t.Fatal(err)
				}
			}
			theirs(changedThere)
			_ = k.loop.flush(k.repo, k.roots, true)
			if err := os.Rename(id+".aside", id); err != nil {
				t.Fatal(err)
			}
			if restart {
				k.loop = &Loop{Cfg: k.loop.Cfg, Branch: "main", Hostname: k.loop.Hostname}
			}
			k.loop.pullTick(k.repo, k.roots)
			theirs("changed there once more\n")
			k.loop.pullTick(k.repo, k.roots)
			at := textAnywhere(t, k.repo, k.roots.Claude, writtenHere)
			t.Logf("n.md in the Claude tree: %q; the text is in: %q; log:\n%s", k.claude("n.md"), at, logs)
			if len(at) == 0 {
				t.Error("the text written on this host is gone, no copy anywhere")
			}
		})
	}
}

// A merge keeps one line per link and drops a second one without calling it a
// conflict. A line written here that no merge result and no commit holds is
// kept, whichever step merges.
func TestNoteReplaced_ALineTheMergeDrops(t *testing.T) {
	const list, first, second = "- [a](a.md) one\n", "- [h](h.md) first\n", "- [h](h.md) second\n"
	for _, c := range []struct {
		name string
		run  func(t *testing.T, f *pullFixture)
	}{
		{"written while the pull runs", func(t *testing.T, f *pullFixture) {
			duringPull(t, func() { f.write("MEMORY.md", list+first+second) })
			f.otherEdit()
		}},
		{"written without its event, then the tick", func(t *testing.T, f *pullFixture) {
			f.write("MEMORY.md", list+first+second)
			f.loop.pullTick(f.repo, f.roots)
		}},
		{"held back by the scrub, then the pull", func(t *testing.T, f *pullFixture) {
			f.write("MEMORY.md", list+first+second+"- token: "+fakeSecret()+"\n")
			f.event("MEMORY.md")
			f.otherEdit()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newPullFixture(t, map[string]string{"MEMORY.md": list, "other.md": "first other\n"})
			captureLog(t)
			f.loop.pullTick(f.repo, f.roots)
			f.peerPush("MEMORY.md", list+"- [t](t.md) there\n")
			c.run(t, f)
			for _, s := range []string{first, second} {
				if len(textAnywhere(t, f.repo, f.roots.Claude, s)) == 0 {
					t.Errorf("%q is gone, no copy anywhere", s)
				}
			}
			// Not only in a git object that no commit reaches: git prunes those.
			kept, _ := filepath.Glob(filepath.Join(f.repo.Dir, ".state", "replaced", "p1", "MEMORY.md.*"))
			if len(kept) != 1 {
				t.Fatalf("kept copies: %q, want one", kept)
			}
			if b, _ := os.ReadFile(kept[0]); !strings.Contains(string(b), second) {
				t.Error("the kept copy lacks the dropped line")
			}
			if got, _ := f.claudeCopy("MEMORY.md"); !strings.Contains(got, "(t.md) there") {
				t.Error("setup: nothing was merged")
			}
		})
	}
}

// The merge base is the version before the pull: an entry the other host
// deleted does not come back with the one added here.
func TestNoteReplaced_IndexEntryDeletedThereStaysDeleted(t *testing.T) {
	const a, b, h = "- [a](a.md) one\n", "- [b](b.md) two\n", "- [h](h.md) here\n"
	f := newPullFixture(t, map[string]string{"MEMORY.md": a + b, "other.md": "first other\n"})
	captureLog(t)
	f.loop.pullTick(f.repo, f.roots)
	f.peerPush("MEMORY.md", a)
	duringPull(t, func() { f.write("MEMORY.md", a+b+h) })
	f.otherEdit()
	if got, _ := f.claudeCopy("MEMORY.md"); got != a+h {
		t.Errorf("MEMORY.md = %q, want %q", got, a+h)
	}
}

// A read-only host commits nothing, so nothing may be merged into its mirror: it
// would never follow the repo again.
func TestReadOnly_IndexWrittenWhileThePullRuns(t *testing.T) {
	const list, here = "- [a](a.md) one\n", "- [h](h.md) here\n"
	f := newPullFixture(t, map[string]string{"MEMORY.md": list})
	captureLog(t)
	f.loop.Cfg.ReadOnly = true
	f.loop.pullTick(f.repo, f.roots)
	theirs := list + "- [t](t.md) there\n"
	f.peerPush("MEMORY.md", theirs)
	duringPull(t, func() { f.write("MEMORY.md", list+here) })
	f.loop.pullTick(f.repo, f.roots)
	f.loop.pullTick(f.repo, f.roots)
	if got, _ := f.claudeCopy("MEMORY.md"); got != theirs {
		t.Errorf("MEMORY.md = %q, want the repo's %q", got, theirs)
	}
	if len(textAnywhere(t, f.repo, f.roots.Claude, here)) == 0 {
		t.Error("the text written here is gone, no copy anywhere")
	}
	if st := mustGit(t, f.repo, "status", "--porcelain"); strings.TrimSpace(st) != "" {
		t.Errorf("the mirror of a read-only host is changed: %s", st)
	}
	// What an update replaces was the repo's own text: no copy of that.
	f.peerPush("MEMORY.md", list)
	f.loop.pullTick(f.repo, f.roots)
	if kept, _ := filepath.Glob(filepath.Join(f.repo.Dir, ".state", "replaced", "p1", "*")); len(kept) != 1 {
		t.Errorf("kept copies: %q, want one", kept)
	}
}

// Copies set aside in the mirror are not notes.
func TestPopulateClaude_LeavesCopiesSetAside(t *testing.T) {
	f := newPullFixture(t, map[string]string{"n.md": "first text\n"})
	writeRepoFile(t, f.repo, "projects/p1/memory/n.md.from-remote-0a", "aside\n")
	if _, err := PopulateClaude(f.roots); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.claudeCopy("n.md.from-remote-0a"); ok {
		t.Error("a copy set aside was put among the notes")
	}
}

// A note that cannot be read is neither missing nor a reason to stop: the
// others go on, and it is not taken for deleted.
func TestUnreadableNoteDoesNotStopTheOthers(t *testing.T) {
	if os.Geteuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("needs file modes that hold")
	}
	for _, readOnly := range []bool{false, true} {
		name := "read-write"
		if readOnly {
			name = "read-only"
		}
		t.Run(name, func(t *testing.T) {
			f := newPullFixture(t, map[string]string{"a.md": "a\n", "z.md": "z\n"})
			captureLog(t)
			f.loop.Cfg.ReadOnly = readOnly
			p := filepath.Join(f.roots.Claude, "p1", "memory", "a.md")
			writeMem(t, f.roots.Claude, "p1", "a.md", "changed\n")
			if err := os.Remove(filepath.Join(f.roots.Claude, "p1", "memory", "z.md")); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(p, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(p, 0o600) })
			for range 3 { // the order of the notes is not fixed; the manifest lists a.md after the first
				f.loop.pullTick(f.repo, f.roots)
			}
			if got, _ := f.claudeCopy("z.md"); got != "z\n" {
				t.Errorf("the other note: %q", got)
			}
			if got := f.originFile("a.md"); got != "a\n" {
				t.Errorf("the note that cannot be read is on origin as %q", got)
			}
		})
	}
}

// Line ends git changed at checkout are not an edit for catch-up either.
func TestCatchUp_LineEndsAreNoEdit(t *testing.T) {
	f := newPullFixture(t, map[string]string{"n.md": "first text\n"})
	captureLog(t)
	f.loop.pullTick(f.repo, f.roots)
	f.write("n.md", "first text\r\n")
	f.peerPush("n.md", changedThere)
	mustGit(t, f.repo, "pull", "-q", "origin", "main") // by hand
	if err := f.loop.catchUp(f.repo, f.roots); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.claudeCopy("n.md"); got != changedThere {
		t.Errorf("n.md = %q", got)
	}
}
