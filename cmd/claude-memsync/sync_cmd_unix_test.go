//go:build !windows

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/MarimerLLC/claude-utils/internal/gitwt"
	"github.com/MarimerLLC/claude-utils/internal/route"
)

// waitUntil polls cond for at most limit.
func waitUntil(t *testing.T, what string, limit time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// slowPushHook gives bare a pre-receive hook that writes its process number and
// GIT_TERMINAL_PROMPT to reached, then waits for release, 20 seconds at most.
func slowPushHook(t *testing.T, bare string) (reached, release string) {
	t.Helper()
	tmp := t.TempDir()
	reached, release = filepath.Join(tmp, "reached"), filepath.Join(tmp, "release")
	hook := "#!/bin/sh\n" +
		"echo \"$$ ${GIT_TERMINAL_PROMPT-unset}\" > '" + reached + ".tmp' && mv '" + reached + ".tmp' '" + reached + "'\n" +
		"i=0\nwhile [ ! -f '" + release + "' ] && [ $i -lt 400 ]; do sleep 0.05; i=$((i+1)); done\n"
	if err := os.MkdirAll(filepath.Join(bare, "hooks"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bare, "hooks", "pre-receive"), []byte(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(release, nil, 0o600)
		pid, _ := readHook(reached)
		if pid <= 0 {
			return
		}
		for i := 0; i < 200 && syscall.Kill(pid, 0) == nil; i++ {
			time.Sleep(10 * time.Millisecond)
		}
		if syscall.Kill(pid, 0) == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return reached, release
}

// readHook is what slowPushHook wrote; pid 0 when it has not run.
func readHook(reached string) (pid int, prompt string) {
	b, err := os.ReadFile(reached)
	if err != nil {
		return 0, ""
	}
	f := strings.Fields(string(b))
	if len(f) != 2 {
		return 0, ""
	}
	pid, _ = strconv.Atoi(f[0])
	return pid, f[1]
}

func hookGone(t *testing.T, reached string) {
	t.Helper()
	pid, _ := readHook(reached)
	if pid <= 0 {
		t.Fatal("the hook never ran")
	}
	waitUntil(t, "the hook's process to be gone", 5*time.Second, func() bool { return syscall.Kill(pid, 0) != nil })
}

const syncChildEnv = "MEMSYNC_TEST_SYNC_CHILD"

// TestSyncSignalChild is not a test: the signal tests start it as a process
// group of its own, on the made-up home they set. It writes the command's exit
// status to the file the variable names.
func TestSyncSignalChild(t *testing.T) {
	codeFile := os.Getenv(syncChildEnv)
	if codeFile == "" {
		t.Skip("a helper of the signal tests")
	}
	useFakeHost(t)
	code := runSync([]string{"--once"})
	if err := os.WriteFile(codeFile, []byte(strconv.Itoa(code)), 0o600); err != nil {
		t.Fatal(err)
	}
}

type signalBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *signalBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *signalBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestSync_SignalsToTheProcessGroup(t *testing.T) {
	for name, twice := range map[string]bool{"one": false, "two": true} {
		t.Run(name, func(t *testing.T) {
			_, cfgs, bares := routedSyncHost(t)
			reached, release := slowPushHook(t, bares["a"])
			head := bareHead(t, bares["b"])
			codeFile := filepath.Join(t.TempDir(), "code")

			var out, errs signalBuf
			cmd := exec.Command(os.Args[0], "-test.run=^TestSyncSignalChild$", "-test.count=1")
			cmd.Env = append(os.Environ(), syncChildEnv+"="+codeFile)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			cmd.Stdout, cmd.Stderr = &out, &errs
			cmd.WaitDelay = 5 * time.Second
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() { _ = cmd.Wait(); close(done) }()
			t.Cleanup(func() {
				select {
				case <-done:
				default:
					_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
					<-done
				}
			})

			waitUntil(t, "a's push", 30*time.Second, func() bool { pid, _ := readHook(reached); return pid > 0 })
			if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGINT); err != nil {
				t.Fatal(err)
			}
			waitUntil(t, "the first signal to be noted", 10*time.Second, func() bool { return strings.Contains(errs.String(), "interrupted") })
			if twice {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGINT) // it may have ended already
			} else if err := os.WriteFile(release, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Fatalf("the command did not end:\n%s", errs.String())
			}

			if twice {
				if code := cmd.ProcessState.ExitCode(); code != 130 {
					t.Fatalf("exit %d, stdout %q", code, out.String())
				}
				hookGone(t, reached)
			} else {
				code, err := os.ReadFile(codeFile)
				if err != nil || string(code) != "1" || !strings.HasPrefix(out.String(), "a: synced\nb: failed: interrupted\n") {
					t.Fatalf("exit %q %v, stdout %q", code, err, out.String())
				}
				if !strings.Contains(bareFiles(t, bares["a"]), "note-a.md") {
					t.Error("the repo being synced was not finished")
				}
			}
			if bareHead(t, bares["b"]) != head {
				t.Error("b was pushed after the interrupt")
			}
			lockIsFree(t, cfgs["a"].SyncDir)
			lockIsFree(t, cfgs["b"].SyncDir)
		})
	}
}

func TestSync_TimeLimitKillsGitAndFreesTheLocks(t *testing.T) {
	_, cfgs, bares := routedSyncHost(t)
	reached, _ := slowPushHook(t, bares["a"])
	heads := bareHead(t, bares["a"]) + bareHead(t, bares["b"])
	t.Setenv("GIT_TERMINAL_PROMPT", "1")

	began := time.Now()
	code, out := syncOnce(t, "--once", "--timeout", "5s")
	if took := time.Since(began); took > 15*time.Second {
		t.Errorf("took %v with a limit of 5s", took)
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if code != 1 || len(lines) != 2 || !strings.HasPrefix(lines[0], "a: failed: ") || !strings.HasPrefix(lines[1], "b: failed: ") ||
		strings.Count(out, "time limit") != 2 {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	if _, prompt := readHook(reached); prompt != "0" {
		t.Errorf("GIT_TERMINAL_PROMPT of git's children = %q", prompt)
	}
	if got := os.Getenv("GIT_TERMINAL_PROMPT"); got != "1" {
		t.Errorf("GIT_TERMINAL_PROMPT after the run = %q", got)
	}
	hookGone(t, reached)
	lockIsFree(t, cfgs["a"].SyncDir)
	lockIsFree(t, cfgs["b"].SyncDir)
	if bareHead(t, bares["a"])+bareHead(t, bares["b"]) != heads {
		t.Error("something was pushed")
	}
}

// A lookup that git does not answer in time is not "no repo": nothing is
// synced, or a pull would overtake the skipped folder. A folder a rule denies
// is no failure.
func TestSync_RouteLookupOutOfTimeSyncsNothing(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	useFakeHost(t)
	cfgs := routedHost(t, []string{"a", "b"}, "a", []map[string]string{
		{"folder": "-a", "repo": "a"},
		{"remote": "github.com/me/*", "repo": "b"},
	})
	// A rule that denies, put first; the helper's rules hold strings only.
	raw, err := os.ReadFile(os.Getenv(routesEnv))
	if err != nil {
		t.Fatal(err)
	}
	var routes map[string]any
	if err := json.Unmarshal(raw, &routes); err != nil {
		t.Fatal(err)
	}
	routes["routes"] = append([]any{map[string]any{"folder": "-x", "deny": true}}, routes["routes"].([]any)...)
	if raw, err = json.Marshal(routes); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv(routesEnv), raw, 0o600); err != nil {
		t.Fatal(err)
	}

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
	}
	proj := filepath.Join(t.TempDir(), "proj")
	project := gitwt.New(proj)
	if err := project.Init("main"); err != nil {
		t.Fatal(err)
	}
	if err := project.SetRemote("https://github.com/me/proj.git"); err != nil {
		t.Fatal(err)
	}
	folder := route.Escape(proj)
	syncNote(t, cfgs["a"], "-a", "note-a.md", "from a\n")
	syncNote(t, cfgs["b"], folder, "note-b.md", "from b\n")
	syncNote(t, cfgs["a"], "-x", "denied.md", "stays here\n")

	if code, out := syncOnce(t, "--once"); code != 0 || out != "a: synced\nb: synced\n" {
		t.Fatalf("with a working git: exit %d, stdout %q", code, out)
	}
	if !strings.Contains(bareFiles(t, bares["b"]), "note-b.md") {
		t.Fatal("the routed folder was not pushed")
	}

	syncNote(t, cfgs["a"], "-a", "more.md", "more\n")
	heads := bareHead(t, bares["a"]) + bareHead(t, bares["b"])
	bin := t.TempDir()
	fake := "#!/bin/sh\ncase \"$*\" in *'" + proj + "'*) exec sleep 5;; esac\nexec '" + realGit + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(fake), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(route.SetGitTimeoutForTest(300 * time.Millisecond))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	code, out := syncOnce(t, "--once")
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if code != 1 || len(lines) != 2 || !strings.HasPrefix(lines[0], "a: failed: ") || !strings.HasPrefix(lines[1], "b: failed: ") ||
		strings.Count(out, "ran out of time") != 2 {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	if strings.Contains(out, folder) || strings.Contains(out, "proj") {
		t.Errorf("a folder name in the output: %q", out)
	}
	if bareHead(t, bares["a"])+bareHead(t, bares["b"]) != heads {
		t.Error("something was pushed")
	}

	// The same when the warm-up is given up before git is: the run learns of it
	// only while it syncs, and must not say synced.
	prev := warmDeadline
	t.Cleanup(func() { warmDeadline = prev })
	warmDeadline = 10 * time.Millisecond
	if code, out := syncOnce(t, "--once"); code != 1 || strings.Contains(out, "synced\n") || strings.Count(out, "ran out of time") != 2 {
		t.Errorf("with a short warm-up: exit %d, stdout %q", code, out)
	}
}
