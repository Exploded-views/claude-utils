//go:build !windows

package route

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTimeoutsCountsDecisionsGitDidNotAnswer(t *testing.T) {
	gitEnv(t)
	d := filepath.Join(t.TempDir(), "r")
	initRepo(t, d, "git@github.com:me/r.git")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexec sleep 5\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(SetGitTimeoutForTest(300 * time.Millisecond))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	r := New(fileOf(Rule{Folder: "-denied", Deny: true}, Rule{Remote: "github.com/me/*", Repo: "projects"}),
		func(string) bool { return true })
	r.Logf = func(string, ...any) {}
	r.Decide("-denied")
	if n := r.Timeouts(); n != 0 {
		t.Fatalf("a folder a rule denies counts: %d", n)
	}
	for range 2 { // the second answer is cached
		if got := r.Decide(escape(d)); got.Repo != "" {
			t.Fatalf("%+v, want denied", got)
		}
	}
	if n := r.Timeouts(); n != 1 {
		t.Errorf("Timeouts = %d, want 1", n)
	}
}
