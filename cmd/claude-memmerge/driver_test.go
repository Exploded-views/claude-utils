package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/MarimerLLC/claude-utils/internal/testenv"
)

// runMainEnv makes the test binary run as claude-memmerge itself.
const runMainEnv = "MEMMERGE_TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) == "1" {
		main()
		os.Exit(0)
	}
	cleanup, err := testenv.IsolateGitMain()
	if err != nil {
		fmt.Fprintln(os.Stderr, "FAIL git isolation:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

func TestDriverTitleAndListBothAdd(t *testing.T) {
	dir := t.TempDir()
	const head = "# Memory index\n\n- [One](one.md) — one\n"
	paths := []string{}
	for _, f := range []struct{ name, content string }{
		{"base", head},
		{"ours", head + "- [Two](two.md) — two\n"},
		{"theirs", head + "- [Three](three.md) — three\n"},
	} {
		p := filepath.Join(dir, f.name)
		if err := os.WriteFile(p, []byte(f.content), 0o600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}

	cmd := exec.Command(os.Args[0], append(paths, "7", "MEMORY.md")...)
	cmd.Env = append(os.Environ(), runMainEnv+"=1", "TMPDIR="+dir)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		t.Errorf("exit %d, want 0: %s", exit.ExitCode(), out)
	} else if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(paths[1])
	if err != nil {
		t.Fatal(err)
	}
	want := head + "- [Three](three.md) — three\n- [Two](two.md) — two\n"
	if string(got) != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
