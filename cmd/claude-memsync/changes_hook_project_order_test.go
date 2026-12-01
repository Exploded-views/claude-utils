package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// firstWave is the set of repos that got a slot before any was released, for a
// hook run from cwd.
func firstWave(t *testing.T, session, cwd string) []string {
	t.Helper()
	in := hookJSON(session, cwd, "UserPromptSubmit")
	runHook(t, in, "--hook", "--deadline", "0") // baselines
	var entered atomic.Int32
	var mu sync.Mutex
	var first []string
	release := make(chan struct{})
	hookRepoTestHook = func(name string) {
		mu.Lock()
		first = append(first, name)
		mu.Unlock()
		entered.Add(1)
		<-release
	}
	t.Cleanup(func() { hookRepoTestHook = nil })
	finished := make(chan struct{})
	go func() { runHook(t, in, "--hook", "--deadline", "0"); close(finished) }()
	for start := time.Now(); entered.Load() < hookRepoParallel && time.Since(start) < 20*time.Second; {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond) // time for any more to get in
	mu.Lock()
	snap := append([]string(nil), first...)
	mu.Unlock()
	close(release)
	<-finished
	hookRepoTestHook = nil
	sort.Strings(snap)
	return snap
}

func TestHook_ProjectRepoTakesAFirstWaveSlot(t *testing.T) {
	_, names, dirOf := projectHost(t, hookRepoParallel+2)
	project := names[len(names)-1]
	got := firstWave(t, "s-pf2", dirOf(project))
	want := append([]string{project}, names[:hookRepoParallel-1]...)
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("first wave %v, want the project's repo then routes order: %v", got, want)
	}
}

// With no project, or one no repo owns, the first wave is the first repos in
// routes order, as before.
func TestHook_NoOwnedProjectKeepsRoutesOrder(t *testing.T) {
	_, names, dirOf := projectHost(t, hookRepoParallel+2)
	want := strings.Join(names[:hookRepoParallel], ",")
	if got := strings.Join(firstWave(t, "s-pf3", ""), ","); got != want {
		t.Errorf("no project: first wave %s, want %s", got, want)
	}
	if got := strings.Join(firstWave(t, "s-pf4", dirOf("nobody")), ","); got != want {
		t.Errorf("unowned project: first wave %s, want %s", got, want)
	}
}

// An empty project is no project: with the process cwd inside an owned project
// dir, no repo is named for it (the related-repo lines) and the scheduling is
// still routes order. A "." project, by contrast, does resolve to that dir.
func TestHook_EmptyProjectOwnsNoRepo(t *testing.T) {
	_, names, dirOf := projectHost(t, hookRepoParallel+2)
	owned := dirOf(names[len(names)-1])
	if err := os.MkdirAll(owned, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(owned)
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	set, err := loadRoutedWith(os.Getenv(routesEnv), loadConfigHook)
	if err != nil {
		t.Fatal(err)
	}
	rc := &relCtx{set: set}
	if _, ok := rc.owningRepoRemote("."); !ok {
		t.Fatal("control: \".\" inside the owned dir names no repo, so the test proves nothing")
	}
	if owner, ok := rc.owningRepoRemote(""); ok {
		t.Errorf("an empty project owns repo %q (it resolved to the process cwd)", owner)
	}
	want := strings.Join(names[:hookRepoParallel], ",")
	if got := strings.Join(firstWave(t, "s-pf7", ""), ","); got != want {
		t.Errorf("empty project: first wave %s, want routes order %s", got, want)
	}
}

// Scheduling the project's repo first does not reorder the output: the repos'
// stderr lines stay in target (routes) order, though the project's repo ran
// first. Three repos, the project's last among them, fail the same way.
func TestHook_ProjectFirstKeepsStderrInTargetOrder(t *testing.T) {
	cfgs, names, dirOf := projectHost(t, hookRepoParallel+2)
	project := names[len(names)-1]
	in := hookJSON("s-pf5", dirOf(project), "UserPromptSubmit")
	runHook(t, in, "--hook", "--deadline", "0")
	broken := []string{"r01", "r05", project}
	for _, name := range broken { // HEAD names no commit: that repo's report fails
		head := filepath.Join(cfgs[name].SyncDir, ".git", "HEAD")
		if err := os.WriteFile(head, []byte("ref: refs/heads/gone\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, _, errs := runHook(t, in, "--hook", "--deadline", "0")
	last := -1
	for _, name := range broken {
		at := strings.Index(errs, "changes: repo "+name+": ")
		if at < 0 {
			t.Fatalf("repo %s: no error line in stderr:\n%s", name, errs)
		}
		if at < last {
			t.Errorf("repo %s's line is out of target order:\n%s", name, errs)
		}
		last = at
	}
}
