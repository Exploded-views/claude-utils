package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MarimerLLC/claude-utils/internal/config"
	"github.com/MarimerLLC/claude-utils/internal/route"
)

// projectHost is routedHost for n repos r00.. with realistic configs, where
// repo rNN owns the Claude folder of the real directory dirOf("rNN") (under
// t.TempDir, the folder named by the router's own escaping), so a hook run from
// that directory has rNN as the repo of its project.
func projectHost(t *testing.T, n int) (cfgs map[string]config.Config, names []string, dirOf func(string) string) {
	t.Helper()
	base := t.TempDir()
	dirOf = func(name string) string { return filepath.Join(base, "pf", name) }
	var routes []map[string]string
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("r%02d", i)
		names = append(names, name)
		routes = append(routes, map[string]string{"folder": route.Escape(dirOf(name)), "repo": name})
	}
	cfgs = routedHost(t, names, "", routes)
	realisticConfigs(t, cfgs)
	return cfgs, names, dirOf
}

// projectNote commits a note into the Claude folder of dir.
func projectNote(t *testing.T, cfgs map[string]config.Config, name, dir, tag string) string {
	t.Helper()
	file := "n-" + name + "-" + tag + ".md"
	addNotes(t, cfgs[name].Path(), map[string]string{route.Escape(dir) + "/memory/" + file: tag})
	return file
}

// With more routed repos than slots, the repo routed to the current project is
// last in routes order. A deadline that cuts the run after the first wave must
// still have printed that repo's notice: the project's own notices matter most.
func TestHook_ProjectRepoGetsFirstSlotWhenDeadlineCuts(t *testing.T) {
	cfgs, names, dirOf := projectHost(t, hookRepoParallel+2)
	project := names[len(names)-1] // r09: last in routes order
	in := hookJSON("s-pf1", dirOf(project), "UserPromptSubmit")
	runHook(t, in, "--hook", "--deadline", "0") // baselines
	notes := map[string]string{}
	for _, name := range names {
		notes[name] = projectNote(t, cfgs, name, dirOf(name), "news")
	}
	wait := workerSync(t)
	release := make(chan struct{})
	hookRepoTestHook = func(name string) {
		if name != project {
			<-release // the first wave of the others never finishes
		}
	}
	t.Cleanup(func() { hookRepoTestHook = nil })
	_, out, errs := runHook(t, in, "--hook", "--deadline", "200ms")
	close(release)
	wait()
	if !strings.Contains(errs, "hook deadline exceeded") {
		t.Fatalf("stderr %q: want the deadline path", errs)
	}
	if ctx := hookContext(t, out); !strings.Contains(ctx, notes[project]) {
		t.Errorf("the project's repo %s finished but its notice is missing from this hook's output:\n%s", project, ctx)
	}
	if got := markerOf(cfgs[project], "s-pf1"); got != fileHead(cfgs[project]) {
		t.Errorf("the project's repo marker is %q, want HEAD", got)
	}
}

// A relative --project ("." from inside the project) names the same folder for
// the scheduling and for the report, so the project's repo still goes first and
// its notice still lands.
func TestHook_RelativeProjectFlagGetsFirstSlotAndReports(t *testing.T) {
	cfgs, names, dirOf := projectHost(t, hookRepoParallel+2)
	project := names[len(names)-1]
	if err := os.MkdirAll(dirOf(project), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dirOf(project))
	in := hookJSON("s-pf6", "", "UserPromptSubmit")
	runHook(t, in, "--hook", "--project", ".", "--deadline", "0") // baselines
	notes := map[string]string{}
	for _, name := range names {
		notes[name] = projectNote(t, cfgs, name, dirOf(name), "news")
	}
	wait := workerSync(t)
	release := make(chan struct{})
	hookRepoTestHook = func(name string) {
		if name != project {
			<-release
		}
	}
	t.Cleanup(func() { hookRepoTestHook = nil })
	_, out, errs := runHook(t, in, "--hook", "--project", ".", "--deadline", "200ms")
	close(release)
	wait()
	if !strings.Contains(errs, "hook deadline exceeded") {
		t.Fatalf("stderr %q: want the deadline path", errs)
	}
	if ctx := hookContext(t, out); !strings.Contains(ctx, notes[project]) {
		t.Errorf("--project . : the project's repo %s notice is missing from this hook's output:\n%s", project, ctx)
	}
}
