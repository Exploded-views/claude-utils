package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A real merge in a made-up repo with this program as MEMORY.md's driver. One
// branch empties the file. When the other branch changed it too, git runs the
// driver and the text stays. When the other branch left it alone, git takes the
// empty file by itself and the driver never runs: a known limit.
func TestDriverEmptiedFileInARealMerge(t *testing.T) {
	const base = "# Memory index\n\n- [One](one.md) — one\n"
	const added = base + "- [Two](two.md) — two\n"
	for _, c := range []struct{ name, other, want string }{
		{"other side added an entry", added, added},
		{"other side untouched", base, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("XDG_CONFIG_HOME", dir)
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			t.Setenv("TMPDIR", dir)
			t.Setenv(runMainEnv, "1") // inherited by the driver git starts
			repo := filepath.Join(dir, "repo")
			git := func(args ...string) {
				t.Helper()
				args = append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)
				if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v: %s", args, err, out)
				}
			}
			write := func(name, content string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			commit := func(msg string) {
				git("add", "-A")
				git("commit", "-qm", msg)
			}

			if err := os.Mkdir(repo, 0o700); err != nil {
				t.Fatal(err)
			}
			git("init", "-q", "-b", "main")
			git("config", "merge.m.driver", "'"+os.Args[0]+"' %O %A %B %L %P")
			write(".gitattributes", "MEMORY.md merge=m\n")
			write("MEMORY.md", base)
			commit("base")
			git("checkout", "-q", "-b", "emptied")
			write("MEMORY.md", "")
			commit("emptied")
			git("checkout", "-q", "main")
			write("MEMORY.md", c.other)
			write("other.md", "a note\n") // so that both branches have a commit
			commit("other side")
			git("merge", "-q", "--no-edit", "emptied")

			got, err := os.ReadFile(filepath.Join(repo, "MEMORY.md"))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}
