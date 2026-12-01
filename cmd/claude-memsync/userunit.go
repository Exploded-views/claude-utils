package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// kardianos/service writes `WantedBy=multi-user.target` into every systemd
// unit it generates, user units included. A `systemctl --user` manager has no
// multi-user.target, so such a unit shows "enabled" yet never starts at boot.
// A user unit must be WantedBy=default.target. The service option
// SystemdScript could replace the template, but that copies all of it (and the
// template functions are unexported); the unit is fixed after the write
// instead, which keeps every other line as kardianos generated it.

const (
	userUnitName  = "claude-memsync.service"
	wrongWantedBy = "WantedBy=multi-user.target"
	rightWantedBy = "WantedBy=default.target"
	userTarget    = "default.target"
)

// unitGOOS is runtime.GOOS; tests replace it.
var unitGOOS = runtime.GOOS

// userUnitPathFn is the systemd user unit's path; tests replace it.
var userUnitPathFn = func() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "systemd", "user", userUnitName), nil
}

// systemctlFn runs `systemctl --user <args>`; tests replace it.
var systemctlFn = func(args ...string) error {
	out, err := exec.Command("systemctl", append([]string{"--user"}, args...)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl --user %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// installLines are the indexes of the lines inside the [Install] section.
func installLines(lines []string) []int {
	var idx []int
	in := false
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]") {
			in = t == "[Install]"
			continue
		}
		if in {
			idx = append(idx, i)
		}
	}
	return idx
}

// fixUnitTarget points the [Install] WantedBy of a user unit at
// default.target. Only a whole line `WantedBy=multi-user.target` inside
// [Install] changes; comments, other sections and multi-value lines are left
// as they are. changed is false when there is nothing to do, so the fix is
// idempotent.
func fixUnitTarget(content string) (string, bool) {
	lines := strings.Split(content, "\n")
	changed := false
	for _, i := range installLines(lines) {
		if strings.TrimSuffix(lines[i], "\r") == wrongWantedBy {
			lines[i] = strings.Replace(lines[i], wrongWantedBy, rightWantedBy, 1)
			changed = true
		}
	}
	return strings.Join(lines, "\n"), changed
}

// targetRight is true when [Install] has exactly one WantedBy line and it is
// `WantedBy=default.target`.
func targetRight(content string) bool {
	lines := strings.Split(content, "\n")
	n := 0
	for _, i := range installLines(lines) {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "WantedBy=") {
			n++
			if strings.TrimSuffix(lines[i], "\r") != rightWantedBy {
				return false
			}
		}
	}
	return n == 1
}

// linkRight is true when default.target.wants/<unit> is a symlink (lstat, not
// followed for the check) that resolves to the unit. Any error is "no".
func linkRight(unitPath string) bool {
	link := filepath.Join(filepath.Dir(unitPath), userTarget+".wants", userUnitName)
	st, err := os.Lstat(link)
	if err != nil || st.Mode()&os.ModeSymlink == 0 {
		return false
	}
	got, err := filepath.EvalSymlinks(link)
	if err != nil {
		return false
	}
	want, err := filepath.EvalSymlinks(unitPath)
	return err == nil && got == want
}

// autostartConfirmed is the only way a unit counts as OK: the file says
// default.target AND the enable link exists. A rewritten file whose reload or
// enable failed is therefore still reported.
func autostartConfirmed(path, content string) bool {
	return targetRight(content) && linkRight(path)
}

// loadUserUnit reads the installed unit. found is false (with a nil err) on
// a non-Linux host or a missing unit; any other failure to find or read it is
// err, which callers must report: an unreadable unit is never silent.
func loadUserUnit() (path, content string, found bool, err error) {
	if unitGOOS != "linux" {
		return "", "", false, nil
	}
	p, err := userUnitPathFn()
	if err != nil {
		return "", "", false, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return "", "", false, nil
	}
	if err != nil {
		return p, "", false, err
	}
	return p, string(b), true, nil
}

// unreadableWarning is the message for a unit that cannot be read.
func unreadableWarning(err error) string {
	return "warning: cannot read the service unit (" + err.Error() + "); autostart not confirmed"
}

// readUserUnit is loadUserUnit without the error: ok is false on a non-Linux
// host, a missing or an unreadable unit.
func readUserUnit() (path, content string, ok bool) {
	p, c, found, err := loadUserUnit()
	return p, c, found && err == nil
}

// userUnitWrong reports an installed unit that is not confirmed to autostart.
func userUnitWrong() (path, content string, wrong bool) {
	p, c, ok := readUserUnit()
	if !ok {
		return "", "", false
	}
	return p, c, !autostartConfirmed(p, c)
}

// execStartLine is the ExecStart line kardianos writes for exe and args.
func execStartLine(exe string, args []string) string {
	l := "ExecStart=" + strings.ReplaceAll(exe, " ", `\x20`)
	for _, a := range args {
		l += ` "` + strings.ReplaceAll(a, `"`, `\"`) + `"`
	}
	return l
}

// serviceExecIndex is the index of the ExecStart line inside [Service], or -1.
// Lines in other sections are ignored; a trailing \r (CRLF unit) is not part
// of the line.
func serviceExecIndex(lines []string) int {
	in := false
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]") {
			in = t == "[Service]"
			continue
		}
		if in && strings.HasPrefix(strings.TrimSuffix(l, "\r"), "ExecStart=") {
			return i
		}
	}
	return -1
}

// currentExecStart is the unit's [Service] ExecStart line (without any \r).
func currentExecStart(content string) (string, bool) {
	lines := strings.Split(content, "\n")
	if i := serviceExecIndex(lines); i >= 0 {
		return strings.TrimSuffix(lines[i], "\r"), true
	}
	return "", false
}

// setExecStart replaces the [Service] ExecStart line with want. A line that
// already equals want (ignoring a CRLF) is no change; a replaced line keeps
// its CR.
func setExecStart(content, want string) (string, bool) {
	lines := strings.Split(content, "\n")
	i := serviceExecIndex(lines)
	if i < 0 {
		return content, false
	}
	cur := strings.TrimSuffix(lines[i], "\r")
	if cur == want {
		return content, false
	}
	lines[i] = want + lines[i][len(cur):]
	return strings.Join(lines, "\n"), true
}

// parseExecStart splits an ExecStart line written by execStartLine into the
// executable and its (unquoted) arguments. ok is false for any other shape,
// such as a hand edit; the caller then leaves the line alone.
func parseExecStart(line string) (exe string, args []string, ok bool) {
	rest, found := strings.CutPrefix(line, "ExecStart=")
	if !found {
		return "", nil, false
	}
	return parseExecCommand(rest)
}

// parseExecCommand is parseExecStart for the text after the "Key=".
func parseExecCommand(rest string) (exe string, args []string, ok bool) {
	exe, rest, _ = strings.Cut(rest, " ")
	exe = strings.ReplaceAll(exe, `\x20`, " ")
	for rest != "" {
		if !strings.HasPrefix(rest, `"`) {
			return "", nil, false
		}
		var b strings.Builder
		i := 1
		for ; i < len(rest) && rest[i] != '"'; i++ {
			if rest[i] == '\\' && i+1 < len(rest) && rest[i+1] == '"' {
				i++
			}
			b.WriteByte(rest[i])
		}
		if i >= len(rest) {
			return "", nil, false
		}
		args = append(args, b.String())
		rest = strings.TrimPrefix(rest[i+1:], " ")
	}
	return exe, args, true
}

// The ExecStopPost hook: when the service stops, systemd runs
// `claude-memsync record-stop`, which records an unclean stop. The leading "-"
// makes systemd ignore the hook's exit status, so it can never fail the unit.
const (
	stopPostKey  = "ExecStopPost="
	stopHookArg  = "record-stop"
	stopHookDash = "-"
)

// stopHookLine is the ExecStopPost line for exe, escaped and quoted the way
// execStartLine does. extra are the arguments after record-stop: the unit's
// own --config and --routes, so record-stop scrubs with the daemon's denylists.
func stopHookLine(exe string, extra ...string) string {
	return stopPostKey + stopHookDash + strings.TrimPrefix(execStartLine(exe, append([]string{stopHookArg}, extra...)), "ExecStart=")
}

// ourStopHook says whether line (no \r) is this program's hook: an ExecStopPost
// of an executable named exactly claude-memsync (or claude-memsync.test, which
// go test builds) whose arguments are record-stop,
// optionally followed by --config and --routes pairs, with or without the dash
// (a dashless one is ours too, and is put right). Any other program that takes
// the argument record-stop is a user's own line. exe is the executable.
func ourStopHook(line string) (exe string, ok bool) {
	rest, found := strings.CutPrefix(line, stopPostKey)
	if !found {
		return "", false
	}
	exe, args, parsed := parseExecCommand(strings.TrimPrefix(rest, stopHookDash))
	if !parsed || len(args) == 0 || args[0] != stopHookArg || len(args)%2 != 1 {
		return "", false
	}
	for i := 1; i < len(args); i += 2 {
		if args[i] != "--config" && args[i] != "--routes" {
			return "", false
		}
	}
	if b := filepath.Base(exe); b != "claude-memsync" && b != "claude-memsync.test" {
		return "", false
	}
	return exe, true
}

// serviceLines are the indexes of the lines inside the [Service] section.
func serviceLines(lines []string) []int {
	var idx []int
	in := false
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]") {
			in = t == "[Service]"
			continue
		}
		if in {
			idx = append(idx, i)
		}
	}
	return idx
}

// setStopHook makes the [Service] section hold exactly one of our ExecStopPost
// lines, equal to want. A foreign ExecStopPost is never touched. A missing
// line is inserted right after ExecStart (a unit with no ExecStart in
// [Service] is left alone); a stale one is rewritten in place; extra copies
// are removed. changed is false when the unit already has it, so a repair is
// idempotent.
func setStopHook(content, want string) (string, bool) {
	lines := strings.Split(content, "\n")
	var ours []int
	for _, i := range serviceLines(lines) {
		if _, ok := ourStopHook(strings.TrimSuffix(lines[i], "\r")); ok {
			ours = append(ours, i)
		}
	}
	if len(ours) == 0 {
		i := serviceExecIndex(lines)
		if i < 0 {
			return content, false
		}
		line := want
		if strings.HasSuffix(lines[i], "\r") {
			line += "\r"
		}
		lines = slices.Insert(lines, i+1, line)
		return strings.Join(lines, "\n"), true
	}
	changed := false
	if cur := strings.TrimSuffix(lines[ours[0]], "\r"); cur != want {
		lines[ours[0]] = want + lines[ours[0]][len(cur):]
		changed = true
	}
	for k := len(ours) - 1; k >= 1; k-- {
		lines = slices.Delete(lines, ours[k], ours[k]+1)
		changed = true
	}
	return strings.Join(lines, "\n"), changed
}

// currentStopHook is the exe named by our ExecStopPost line in [Service].
func currentStopHook(content string) (exe string, found bool) {
	lines := strings.Split(content, "\n")
	for _, i := range serviceLines(lines) {
		if e, ok := ourStopHook(strings.TrimSuffix(lines[i], "\r")); ok {
			return e, true
		}
	}
	return "", false
}

// stopHookWant is the hook line for the build the unit's ExecStart names, with
// that ExecStart's --config and --routes, so the two always agree: one build,
// one set of arguments. Those two are read the way `run` reads them (a FlagSet
// over the arguments after the run subcommand): the last occurrence wins and
// --flag value, --flag=value and the single-dash forms all count; the hook gets
// the canonical `--config v` / `--routes v` pairs. It is "" when ExecStart is
// absent or unparseable, does not start with run, holds an argument run would
// reject (a flag with no value, an unknown flag), or names an executable
// exeThrowawayFn refuses: a new line never names a binary that could not be
// installed, and a shape that cannot be mirrored gets no hook, not a guess.
func stopHookWant(content string) string {
	cur, found := currentExecStart(content)
	if !found {
		return ""
	}
	exe, args, parsed := parseExecStart(cur)
	if !parsed || exeThrowawayFn(exe) != nil || len(args) == 0 || args[0] != "run" {
		return ""
	}
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cfg := fs.String("config", "", "")
	routes := fs.String("routes", "", "")
	// The other flags of `run` (run.go), so that they parse as it does.
	for _, b := range []string{"ignore-foreign-writers", "quiet-window", "skip-quiet-window"} {
		fs.Bool(b, false, "")
	}
	if fs.Parse(args[1:]) != nil {
		return ""
	}
	var extra []string
	if *cfg != "" {
		extra = append(extra, "--config", *cfg)
	}
	if *routes != "" {
		extra = append(extra, "--routes", *routes)
	}
	return stopHookLine(exe, extra...)
}

// withFlag returns args with the value of flag set (replaced in place, or
// appended when absent).
func withFlag(args []string, flag, value string) []string {
	out := append([]string(nil), args...)
	for i := 0; i+1 < len(out); i++ {
		if out[i] == flag {
			out[i+1] = value
			return out
		}
	}
	return append(out, flag, value)
}

func manualSteps() string {
	return "to fix it by hand: `systemctl --user disable " + userUnitName + "`, change the WantedBy line in [Install] to `WantedBy=" + userTarget + "`, " +
		"`systemctl --user daemon-reload`, `systemctl --user enable " + userUnitName + "` (needs a running user manager: log in, or `loginctl enable-linger`)"
}

// ensureUserUnitTarget repairs the autostart of an installed user unit.
func ensureUserUnitTarget(w io.Writer) error { return repairUserUnit(w, "") }

// repairUserUnit makes an installed user unit start at boot, and, when
// wantExec is not empty, gives it that ExecStart. A unit that is confirmed
// (see autostartConfirmed) with the right ExecStart, an absent unit, or a
// non-Linux host is left alone and nothing is printed.
//
// The user manager is probed first (daemon-reload): if it is unreachable
// nothing is changed and the manual steps are printed. Otherwise: disable
// (while the old file still names multi-user.target, so its .wants link goes),
// rewrite atomically, reload, enable, and confirm.
func repairUserUnit(w io.Writer, wantExec string) error { return repairUserUnitTo(w, wantExec, "") }

// repairUserUnitTo is repairUserUnit that also points the unit's
// ConditionFileIsExecutable at wantExe when that is not empty, so the
// Condition and the ExecStart name the same build.
func repairUserUnitTo(w io.Writer, wantExec, wantExe string) error {
	path, content, ok, rerr := loadUserUnit()
	if rerr != nil {
		fmt.Fprintln(w, unreadableWarning(rerr))
		return fmt.Errorf("cannot read the service unit: %w", rerr)
	}
	if !ok {
		return nil
	}
	fixed, targetChanged := fixUnitTarget(content)
	execChanged := false
	if wantExec != "" {
		fixed, execChanged = setExecStart(fixed, wantExec)
	}
	condChanged := false
	if wantExe != "" {
		fixed, condChanged = setCondition(fixed, wantExe)
	}
	// The hook follows the ExecStart that results, so Condition, ExecStart and
	// ExecStopPost name one build.
	stopChanged := false
	if hook := stopHookWant(fixed); hook != "" {
		fixed, stopChanged = setStopHook(fixed, hook)
	}
	if !execChanged && !condChanged && !stopChanged && autostartConfirmed(path, content) {
		return nil
	}
	if !targetRight(fixed) {
		fmt.Fprintln(w, userUnitName+": the [Install] WantedBy is not a plain line this program can rewrite safely; "+manualSteps())
		return fmt.Errorf("%s: cannot repair the WantedBy line automatically", path)
	}
	if fixed != content {
		// Before anything is disabled: a refusal must leave the unit enabled.
		if st, err := os.Lstat(path); err == nil && st.Mode()&os.ModeSymlink != 0 {
			fmt.Fprintf(w, "%s: %s is a symlink; not replacing it, fix the link target by hand\n", userUnitName, path)
			return fmt.Errorf("%s is a symlink; not replacing it", path)
		}
	}
	if err := systemctlFn("daemon-reload"); err != nil {
		fmt.Fprintln(w, userUnitName+": the systemd user manager is not reachable, so nothing was changed; "+manualSteps())
		return fmt.Errorf("systemd user manager unreachable: %w", err)
	}
	if targetChanged {
		_ = systemctlFn("disable", userUnitName) // best effort: the unit may not be enabled
	}
	if fixed != content {
		if err := writeFileAtomic(path, []byte(fixed)); err != nil {
			fmt.Fprintln(w, userUnitName+": "+err.Error()+"; "+manualSteps())
			return fmt.Errorf("fix %s: %w", path, err)
		}
	}
	if err := systemctlFn("daemon-reload"); err != nil {
		return err
	}
	if err := systemctlFn("enable", userUnitName); err != nil {
		return err
	}
	if b, err := os.ReadFile(path); err != nil || !autostartConfirmed(path, string(b)) {
		return fmt.Errorf("%s: enabled, but %s.wants/%s is not a link to the unit", path, userTarget, userUnitName)
	}
	if targetChanged {
		fmt.Fprintf(w, "fixed autostart: %s is now WantedBy=default.target (was multi-user.target, which a user manager never reaches); reloaded and re-enabled\n", userUnitName)
	} else if !execChanged && !condChanged && !stopChanged {
		fmt.Fprintf(w, "re-enabled %s: it said default.target but was not linked into %s.wants\n", userUnitName, userTarget)
	}
	if condChanged {
		old, _ := currentCondition(content)
		fmt.Fprintf(w, "updated the unit's %s%s (was %s)\n", conditionKey, wantExe, old)
	}
	if stopChanged {
		exe, _ := currentStopHook(fixed)
		fmt.Fprintf(w, "updated the unit's ExecStopPost (the record-stop hook, which never fails the unit): %s\n", exe)
	}
	if execChanged {
		old, _ := currentExecStart(content)
		now, _ := currentExecStart(fixed)
		oe, oa, _ := parseExecStart(old)
		ne, na, _ := parseExecStart(now)
		verdict := "arguments updated"
		if slices.Equal(oa, na) {
			verdict = "arguments unchanged"
		}
		if oe == "" { // an unreadable old line: say nothing about its text
			oe = "(unreadable)"
		}
		// Argument text can carry secrets: only the paths are printed.
		fmt.Fprintf(w, "updated the unit's ExecStart (%s):\n  was: %s\n  now: %s\nrestart the daemon to apply it (claude-memsync stop; claude-memsync start)\n", verdict, oe, ne)
	}
	return nil
}

// writeFileAtomic replaces path with data, keeping its mode: temp file in the
// same directory, fsync, rename, fsync of the directory. It refuses a symlink.
func writeFileAtomic(path string, data []byte) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symlink; not replacing it, fix the link target by hand", path)
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".claude-memsync-unit-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(st.Mode().Perm())
	}
	if err == nil {
		err = tmp.Sync()
	}
	err = errors.Join(err, tmp.Close())
	if err == nil {
		err = os.Rename(name, path)
	}
	if err != nil {
		os.Remove(name)
		return err
	}
	if d, derr := os.Open(dir); derr == nil {
		d.Sync()
		d.Close()
	}
	return nil
}

// unitTargetWarning is the doctor/status warning for an installed user unit
// that is not confirmed to start at boot, or "" when there is nothing to warn
// about.
func unitTargetWarning() string {
	if _, _, _, err := loadUserUnit(); err != nil {
		return unreadableWarning(err)
	}
	if _, _, wrong := userUnitWrong(); !wrong {
		return ""
	}
	return "warning: " + userUnitName + " is not set up to start at boot: it needs WantedBy=default.target and a link in default.target.wants " +
		"(older versions wrote WantedBy=multi-user.target, which the systemd user manager never reaches, so the daemon did not start after a reboot). " +
		"Fix: re-run `claude-memsync install` (or `claude-memsync start`); " + manualSteps()
}
