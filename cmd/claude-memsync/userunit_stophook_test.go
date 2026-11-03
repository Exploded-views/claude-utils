//go:build !windows

package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/kardianos/service"
)

// stopLines are the unit's ExecStopPost lines (without any \r).
func stopLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "ExecStopPost=") {
			out = append(out, strings.TrimSuffix(l, "\r"))
		}
	}
	return out
}

// oldConfirmed is a confirmed unit as an older release wrote it: no
// ExecStopPost line.
func oldConfirmed(t *testing.T) (path string, calls *[]string) {
	t.Helper()
	path, calls = unitEnv(t, strings.Replace(brokenUnit, "multi-user.target", "default.target", 1))
	if err := os.MkdirAll(filepath.Dir(wantsLink(path)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, wantsLink(path)); err != nil {
		t.Fatal(err)
	}
	return path, calls
}

func thisExe(t *testing.T) string {
	t.Helper()
	e, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// currentBuildUnit rewrites the unit so Condition and ExecStart name this test
// binary, as an install of the running build leaves them; extra lines go
// right after ExecStart.
func currentBuildUnit(t *testing.T, path string, extra ...string) (exe string) {
	t.Helper()
	exe = thisExe(t)
	b, _ := os.ReadFile(path)
	repl := execStartLine(exe, []string{"run", "--config", "/x/config.json"})
	for _, e := range extra {
		repl += "\n" + e
	}
	cur := strings.Replace(string(b), execLine(t, path), repl, 1)
	cur = strings.Replace(cur, conditionKey+"/usr/local/bin/claude-memsync", conditionKey+exe, 1)
	if err := os.WriteFile(path, []byte(cur), 0o644); err != nil {
		t.Fatal(err)
	}
	return exe
}

func TestStopHookLine_HasDashPrefixAndEscaping(t *testing.T) {
	if got, want := stopHookLine("/opt/b/claude-memsync"), `ExecStopPost=-/opt/b/claude-memsync "record-stop"`; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got, want := stopHookLine("/home/a b/claude-memsync"), `ExecStopPost=-/home/a\x20b/claude-memsync "record-stop"`; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestSetStopHook_InsertsAfterExecStartInService(t *testing.T) {
	want := stopHookLine("/opt/b/claude-memsync")
	in := strings.Replace(brokenUnit, "multi-user.target", "default.target", 1)
	got, changed := setStopHook(in, want)
	if !changed {
		t.Fatal("a unit without the hook must change")
	}
	exp := strings.Replace(in, "\nRestart=always", "\n"+want+"\nRestart=always", 1)
	if got != exp {
		t.Errorf("exact output:\n got: %q\nwant: %q", got, exp)
	}
	if again, changed := setStopHook(got, want); changed || again != got {
		t.Error("a second call must change nothing")
	}
	// CRLF: the inserted line carries CRLF too, and stays idempotent.
	crlf := strings.ReplaceAll(in, "\n", "\r\n")
	g2, changed := setStopHook(crlf, want)
	if !changed || !strings.Contains(g2, "\r\n"+want+"\r\nRestart=always") {
		t.Errorf("CRLF unit: %q", g2)
	}
	if _, changed := setStopHook(g2, want); changed {
		t.Error("CRLF unit: second call must change nothing")
	}
}

func TestSetStopHook_NeverInsertsOutsideService(t *testing.T) {
	want := stopHookLine("/opt/b/claude-memsync")
	noExec := "[Unit]\nDescription=x\n\n[Service]\nRestart=always\n\n[Install]\nWantedBy=default.target\n"
	if got, changed := setStopHook(noExec, want); changed || got != noExec {
		t.Errorf("no ExecStart in [Service]: nothing to anchor on, got %q", got)
	}
	wrong := "[Unit]\nExecStart=/x\n\n[Install]\nWantedBy=default.target\n"
	if got, changed := setStopHook(wrong, want); changed || got != wrong {
		t.Errorf("ExecStart outside [Service] must be ignored, got %q", got)
	}
}

func TestSetStopHook_LeavesForeignExecStopPostAlone(t *testing.T) {
	want := stopHookLine("/opt/b/claude-memsync")
	in := strings.Replace(brokenUnit, "Restart=always", "ExecStopPost=/bin/true\nExecStopPost=-/usr/bin/logger \"bye\"\nRestart=always", 1)
	got, changed := setStopHook(in, want)
	if !changed || strings.Count(got, want) != 1 {
		t.Fatalf("ours must be added once:\n%s", got)
	}
	if !strings.Contains(got, "ExecStopPost=/bin/true\n") || !strings.Contains(got, "ExecStopPost=-/usr/bin/logger \"bye\"\n") {
		t.Errorf("a user's own lines must stay:\n%s", got)
	}
	if again, changed := setStopHook(got, want); changed || again != got {
		t.Error("idempotent with foreign lines present")
	}
}

func TestSetStopHook_ReplacesStaleExePath(t *testing.T) {
	want := stopHookLine("/opt/new/claude-memsync")
	stale := stopHookLine("/opt/old/claude-memsync")
	in := strings.Replace(brokenUnit, "Restart=always", stale+"\nRestart=always", 1)
	got, changed := setStopHook(in, want)
	if !changed {
		t.Fatal("a stale path must be rewritten")
	}
	if exp := strings.Replace(in, stale, want, 1); got != exp {
		t.Errorf("only our line may change:\n got: %q\nwant: %q", got, exp)
	}
	// A hook that lost its dash is still ours and is put right.
	nodash := strings.Replace(in, stale, `ExecStopPost=/opt/new/claude-memsync "record-stop"`, 1)
	if g, changed := setStopHook(nodash, want); !changed || strings.Count(g, "record-stop") != 1 || !strings.Contains(g, want) {
		t.Errorf("a dashless line of ours must be rewritten, got %q", g)
	}
}

func TestSetStopHook_NeverDuplicates(t *testing.T) {
	want := stopHookLine("/opt/new/claude-memsync")
	stale := stopHookLine("/opt/old/claude-memsync")
	in := strings.Replace(brokenUnit, "Restart=always", stale+"\n"+want+"\n"+stale+"\nRestart=always", 1)
	got, changed := setStopHook(in, want)
	if !changed || strings.Count(got, "record-stop") != 1 || strings.Count(got, want) != 1 {
		t.Errorf("duplicates of ours must collapse to one:\n%s", got)
	}
	if again, changed := setStopHook(got, want); changed || again != got {
		t.Error("idempotent after collapsing")
	}
}

func TestEnsureUserUnitTarget_AddsMissingStopHookIdempotently(t *testing.T) {
	path, calls := oldConfirmed(t)
	var out bytes.Buffer
	if err := ensureUserUnitTarget(&out); err != nil {
		t.Fatal(err)
	}
	// ExecStart names /usr/local/bin/claude-memsync (the exeThrowawayFn seam passes it).
	got := stopLines(t, path)
	if len(got) != 1 || got[0] != stopHookLine("/usr/local/bin/claude-memsync") {
		t.Fatalf("hook = %q", got)
	}
	if !strings.Contains(out.String(), "ExecStopPost") {
		t.Errorf("say what changed: %q", out.String())
	}
	want := []string{"daemon-reload", "daemon-reload", "enable " + userUnitName}
	if strings.Join(*calls, "|") != strings.Join(want, "|") {
		t.Errorf("calls = %v, want %v (no disable: the target was already right)", *calls, want)
	}
	before, _ := os.ReadFile(path)
	*calls = nil
	out.Reset()
	if err := ensureUserUnitTarget(&out); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) || len(*calls) != 0 || out.Len() != 0 {
		t.Errorf("second run must change nothing: calls %v out %q", *calls, out.String())
	}
}

func TestEnsureUserUnitTarget_UnsafeExecStartExeGetsNoHook(t *testing.T) {
	path, calls := oldConfirmed(t)
	exeThrowawayFn = func(string) error { return errors.New("temp dir") }
	if err := ensureUserUnitTarget(&bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if got := stopLines(t, path); len(got) != 0 || len(*calls) != 0 {
		t.Errorf("an unsafe exe must not be named by a new line: %q, calls %v", got, *calls)
	}
}

func TestInstallRerun_AddsMissingStopHook(t *testing.T) {
	path, calls := oldConfirmed(t)
	exe := currentBuildUnit(t, path)
	installed := false
	kardianosInstall = func(service.Service) error { installed = true; return nil }
	stderr := captureStderr(t, func() {
		if err := installTask("/x/config.json"); err != nil {
			t.Fatal(err)
		}
	})
	if installed {
		t.Error("kardianos Install must not run over an existing unit")
	}
	if got := stopLines(t, path); len(got) != 1 || got[0] != stopHookLine(exe) {
		t.Fatalf("hook = %q, want %q", got, stopHookLine(exe))
	}
	want := []string{"daemon-reload", "daemon-reload", "enable " + userUnitName}
	if strings.Join(*calls, "|") != strings.Join(want, "|") {
		t.Errorf("calls = %v, want %v", *calls, want)
	}
	if !strings.Contains(stderr, "ExecStopPost") {
		t.Errorf("the message must say the hook was added: %q", stderr)
	}
}

func TestInstallRerun_StaleForeignBuildHookIsRewrittenOnce(t *testing.T) {
	path, _ := oldConfirmed(t)
	exe := currentBuildUnit(t, path, stopHookLine("/other/build/claude-memsync"), "ExecStopPost=/bin/true")
	kardianosInstall = func(service.Service) error { return nil }
	captureStderr(t, func() {
		if err := installTask("/x/config.json"); err != nil {
			t.Fatal(err)
		}
	})
	got := stopLines(t, path)
	if len(got) != 2 || got[0] != stopHookLine(exe) || got[1] != "ExecStopPost=/bin/true" {
		t.Errorf("lines = %q", got)
	}
}

func TestInstallRerun_CorrectHookIsLeftAlone(t *testing.T) {
	path, calls := oldConfirmed(t)
	currentBuildUnit(t, path, stopHookLine(thisExe(t)))
	installed := false
	kardianosInstall = func(service.Service) error { installed = true; return nil }
	if err := installTask("/x/config.json"); err != nil {
		t.Fatal(err)
	}
	if !installed || len(*calls) != 0 {
		t.Errorf("nothing to repair: installed=%v calls=%v", installed, *calls)
	}
}

func TestInstallRerun_HookOnlyChangeKeepsModeAndDoesNotDisable(t *testing.T) {
	path, calls := oldConfirmed(t)
	currentBuildUnit(t, path)
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	kardianosInstall = func(service.Service) error { return nil }
	captureStderr(t, func() { _ = installTask("/x/config.json") })
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o640 {
		t.Errorf("mode = %v", st.Mode().Perm())
	}
	if len(stopLines(t, path)) != 1 {
		t.Error("the hook must have been added")
	}
	for _, c := range *calls {
		if strings.HasPrefix(c, "disable") {
			t.Errorf("a hook-only repair must not disable: %v", *calls)
		}
	}
}

func TestStart_AddsMissingStopHookThenStarts(t *testing.T) {
	path, _ := oldConfirmed(t)
	started := false
	kardianosStart = func(service.Service) error { started = true; return nil }
	if err := startTask(); err != nil {
		t.Fatal(err)
	}
	if !started {
		t.Error("start must still start the service")
	}
	if got := stopLines(t, path); len(got) != 1 || !strings.HasPrefix(got[0], "ExecStopPost=-") || !strings.HasSuffix(got[0], ` "record-stop"`) {
		t.Errorf("hook = %q", got)
	}
}

func TestRepair_RefusesSymlinkedUnitWhenOnlyTheHookIsPending(t *testing.T) {
	path, _ := unitEnv(t, "")
	real := filepath.Join(filepath.Dir(path), "real.service")
	os.WriteFile(real, []byte(strings.Replace(brokenUnit, "multi-user.target", "default.target", 1)), 0o644)
	if err := os.Symlink(real, path); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Dir(wantsLink(path)), 0o755)
	os.Symlink(path, wantsLink(path))
	var out bytes.Buffer
	err := ensureUserUnitTarget(&out)
	if err == nil || !strings.Contains(err.Error()+out.String(), "symlink") {
		t.Errorf("want a symlink refusal, got %v / %q", err, out.String())
	}
	if b, _ := os.ReadFile(real); strings.Contains(string(b), "record-stop") {
		t.Error("the link target must be untouched")
	}
}

func TestBusUnreachable_ChangesNothingWithTheHookPending(t *testing.T) {
	path, _ := oldConfirmed(t)
	ctlFail = func(call string, n int) error { return errors.New("no bus") }
	before, _ := os.ReadFile(path)
	var out bytes.Buffer
	if err := ensureUserUnitTarget(&out); err == nil {
		t.Error("an unreachable manager is an error")
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Errorf("the unit must not change:\n%s", after)
	}
}

// The hook can never fail the unit: the leading dash makes systemd ignore its
// exit status. Every way the program writes the line keeps it.
func TestUnitNeverFails_StopHookExitIgnored(t *testing.T) {
	path, _ := oldConfirmed(t)
	if err := ensureUserUnitTarget(&bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	lines := stopLines(t, path)
	if len(lines) != 1 {
		t.Fatalf("want one hook line, got %q", lines)
	}
	for _, l := range lines {
		if !strings.HasPrefix(l, "ExecStopPost=-") {
			t.Errorf("the hook line lacks the - prefix: %q", l)
		}
	}
	for _, exe := range []string{"/a/claude-memsync", "/a b/claude-memsync"} {
		if !strings.HasPrefix(stopHookLine(exe), "ExecStopPost=-/") {
			t.Errorf("stopHookLine(%q) = %q", exe, stopHookLine(exe))
		}
	}
}

func TestUnitVersionCheck_ReportsAStaleStopHook(t *testing.T) {
	lib, bin := buildDirs(t)
	one, two := lib["build-one"], lib["build-two"]
	link := filepath.Join(bin, "claude-memsync")
	for _, c := range []struct {
		name, hook string
		ok         bool
	}{
		{"hook agrees", stopHookLine(one), true},
		{"hook on another build", stopHookLine(two), false},
		{"no hook is not a mismatch", "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := unitFor(t, one, one)
			if c.hook != "" {
				b, _ := os.ReadFile(path)
				u := strings.Replace(string(b), "\nRestart=always", "\n"+c.hook+"\nRestart=always", 1)
				os.WriteFile(path, []byte(u), 0o644)
			}
			os.Remove(link)
			if err := os.Symlink(one, link); err != nil {
				t.Fatal(err)
			}
			r := unitVersionCheck()
			if r.OK != c.ok {
				t.Fatalf("OK = %v, want %v:\n%s", r.OK, c.ok, r.Detail)
			}
			if !c.ok && (!strings.Contains(r.Detail, "ExecStopPost") || !strings.Contains(r.Detail, two)) {
				t.Errorf("name the piece and its path:\n%s", r.Detail)
			}
		})
	}
}

// The real kardianos template, then the repair, in a temp HOME: the unit ends
// with exactly one hook and the target is still right. systemctl is a fake.
func TestGeneratedUserUnit_HasStopHook(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("systemd units are Linux only")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "rpm-ostree"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	all := service.AvailableSystems()
	t.Cleanup(func() { service.ChooseSystem(all...) })
	home := t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("HOME", home)
	for _, sys := range all {
		if strings.Contains(sys.String(), "systemd") {
			service.ChooseSystem(sys)
		}
	}
	svc, err := userSvc("/x/config.json")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(svc.Platform(), "systemd") {
		t.Skipf("not a systemd host (%s)", svc.Platform())
	}
	unit := filepath.Join(home, ".config/systemd/user", userUnitName)
	oldP, oldS, oldG, oldT := userUnitPathFn, systemctlFn, unitGOOS, exeThrowawayFn
	userUnitPathFn = func() (string, error) { return unit, nil }
	systemctlFn = func(args ...string) error {
		if args[0] == "enable" {
			os.MkdirAll(filepath.Dir(wantsLink(unit)), 0o755)
			os.Symlink(unit, wantsLink(unit))
		}
		return nil
	}
	unitGOOS = "linux"
	exeThrowawayFn = func(string) error { return nil } // the test binary lives in a temp dir
	t.Cleanup(func() { userUnitPathFn, systemctlFn, unitGOOS, exeThrowawayFn = oldP, oldS, oldG, oldT })

	if err := installTask("/x/config.json"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(unit)
	if n := strings.Count(string(b), "record-stop"); n != 1 {
		t.Fatalf("want exactly one hook, got %d:\n%s", n, b)
	}
	got := stopLines(t, unit)
	if len(got) != 1 || !strings.HasPrefix(got[0], "ExecStopPost=-") || !strings.HasSuffix(got[0], ` "record-stop"`) {
		t.Errorf("hook = %q", got)
	}
	svcPart := string(b)[strings.Index(string(b), "[Service]"):strings.Index(string(b), "[Install]")]
	if !strings.Contains(svcPart, got[0]) {
		t.Errorf("the hook must be in [Service]:\n%s", b)
	}
	if !targetRight(string(b)) {
		t.Errorf("the target must still be right:\n%s", b)
	}
}
