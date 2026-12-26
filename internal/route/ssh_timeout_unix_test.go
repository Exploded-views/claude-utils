//go:build !windows

package route

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// An ssh that does not say in time what an alias stands for has not said that
// it stands for itself: the folder goes nowhere, and it is counted.
func TestSSHLookupOutOfTimeIsNoAnswer(t *testing.T) {
	gitEnv(t)
	d := filepath.Join(t.TempDir(), "r")
	initRepo(t, d, "git@work:o/r.git")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\nexec sleep 8\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	r := New(fileOf(Rule{Remote: "github.com/o/*", Repo: "projects"}, Rule{Remote: "work/o/*", Repo: "client-a"}),
		func(string) bool { return true })
	r.Logf = func(string, ...any) {}
	if got := r.Decide(escape(d)); got.Repo != "" {
		t.Errorf("%+v, want denied", got)
	}
	if n := r.Timeouts(); n != 1 {
		t.Errorf("Timeouts = %d, want 1", n)
	}
}

// The same for one that was killed.
func TestKilledLookupIsNoAnswer(t *testing.T) {
	for name, script := range map[string]string{
		"git": "case \" $* \" in *' get-url '*) kill -9 $$;; esac\nexec '%s' \"$@\"\n",
		"ssh": "kill -9 $$\n",
	} {
		t.Run(name, func(t *testing.T) {
			gitEnv(t)
			d := filepath.Join(t.TempDir(), "r")
			initRepo(t, d, "git@work:o/r.git")
			realGit, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			bin := t.TempDir()
			script = "#!/bin/sh\n" + strings.ReplaceAll(script, "%s", realGit)
			if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

			r := New(fileOf(Rule{Remote: "github.com/o/*", Repo: "projects"}, Rule{Remote: "work/o/*", Repo: "client-a"}),
				func(string) bool { return true })
			r.Logf = func(string, ...any) {}
			if got := r.Decide(escape(d)); got.Repo != "" {
				t.Errorf("%+v, want denied", got)
			}
			if n := r.Timeouts(); n != 1 {
				t.Errorf("Timeouts = %d, want 1", n)
			}
		})
	}
}
