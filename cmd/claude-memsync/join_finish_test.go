package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/MarimerLLC/claude-utils/internal/agecrypt"
	"github.com/MarimerLLC/claude-utils/internal/config"
	"github.com/MarimerLLC/claude-utils/internal/gitwt"
)

// editOriginFile commits a change to one file of cfg's origin, straight to the
// bare repo and behind the clone's back (as a member host's push would be).
func editOriginFile(t *testing.T, cfg config.Config, path string, edit func(old string) string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "edit")
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("clone", "-q", cfg.RemoteURL, dir)
	p := filepath.Join(dir, filepath.FromSlash(path))
	old, _ := os.ReadFile(p)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(edit(string(old))), 0o600); err != nil {
		t.Fatal(err)
	}
	run("-C", dir, "add", "-f", path)
	run("-C", dir, "commit", "-q", "-m", "origin edit "+path)
	run("-C", dir, "push", "-q", "origin", "HEAD:main")
}

// originAddsKey is a member host admitting key (with a trailing comment) in
// origin's .age-recipients.
func originAddsKey(t *testing.T, cfg config.Config, key, comment string) {
	t.Helper()
	editOriginFile(t, cfg, agecrypt.RecipientsFile, func(old string) string {
		return strings.TrimRight(old, "\n") + "\n" + key + " " + comment + "\n"
	})
}

func ownKey(t *testing.T, cfg config.Config) string {
	t.Helper()
	own, err := agecrypt.IdentityRecipient(agecrypt.IdentityPath(gitwt.New(cfg.SyncDir)))
	if err != nil {
		t.Fatal(err)
	}
	return own
}

// finishHost is a host with the named encrypted repos, each of which has a
// pending (pulled-later) change to its recipient set: one labelled key, and
// for the first repo a recovery key and an unlabelled one too.
func finishHost(t *testing.T, names ...string) (map[string]config.Config, map[string][]string) {
	t.Helper()
	cfgs := joinAllHost(t, names...)
	keys := map[string][]string{}
	for i, n := range names {
		k := newAgeRecipient(t)
		originAddsKey(t, cfgs[n], k, "# host:laptop")
		keys[n] = append(keys[n], k)
		if i == 0 {
			r := newAgeRecipient(t)
			originAddsKey(t, cfgs[n], r, "# recovery")
			u := newAgeRecipient(t)
			originAddsKey(t, cfgs[n], u, "")
			keys[n] = append(keys[n], r, u)
		}
	}
	return cfgs, keys
}

func runFinish(args ...string) (int, string, string) {
	return runJoinCmd(append([]string{"finish", "--all"}, args...)...)
}

func digestOf(out string) string {
	for _, l := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(l, "digest: "); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func pinsOf(t *testing.T, cfgs map[string]config.Config) map[string]string {
	t.Helper()
	m := map[string]string{}
	for n, c := range cfgs {
		m[n] = strings.Join(agecrypt.PinnedFingerprints(gitwt.New(c.SyncDir)), ",")
	}
	return m
}

func assertPinsUnchanged(t *testing.T, cfgs map[string]config.Config, before map[string]string) {
	t.Helper()
	for n, c := range cfgs {
		if got := pinsOf(t, cfgs)[n]; got != before[n] {
			t.Errorf("%s: the pinned set changed: %q -> %q", n, before[n], got)
		}
		if u, _ := agecrypt.Unreviewed(gitwt.New(c.SyncDir)); !u {
			t.Errorf("%s: the new set was accepted", n)
		}
		if s, _ := gitwt.New(c.SyncDir).Run("log", "-1", "--format=%s"); strings.Contains(s, "recipients updated") {
			t.Errorf("%s: a re-encryption commit was made", n)
		}
	}
}

func daemonFor(t *testing.T, cfgs map[string]config.Config) *fakeSvc {
	t.Helper()
	var dirs []string
	for _, c := range cfgs {
		dirs = append(dirs, c.SyncDir)
	}
	return runningDaemon(t, dirs...)
}

func TestJoinFinishAll_PreviewPrintsOneLabelledTableAndChangesNothing(t *testing.T) {
	cfgs, keys := finishHost(t, "personal", "projects")
	daemonFor(t, cfgs)
	before := pinsOf(t, cfgs)

	code, out, errs := runFinish()
	if code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out, errs)
	}
	for _, want := range []string{"personal", "projects", "host:laptop", "recovery", "unlabelled", "new", "this host"} {
		if !strings.Contains(out, want) {
			t.Errorf("table lacks %q:\n%s", want, out)
		}
	}
	for n, ks := range keys {
		for _, k := range ks {
			fp := agecrypt.GroupFingerprint(agecrypt.JoinFingerprint(k))
			if !strings.Contains(out, fp) {
				t.Errorf("%s: fingerprint %s of a pending key is not shown:\n%s", n, fp, out)
			}
		}
	}
	if d := digestOf(out); len(d) != 32 {
		t.Errorf("want a 128-bit digest (32 hex characters), got %q:\n%s", d, out)
	}
	assertPinsUnchanged(t, cfgs, before)
}

func TestJoinFinishAll_ConfirmWithTheRightDigestAcceptsBoth(t *testing.T) {
	cfgs, _ := finishHost(t, "personal", "projects")
	f := daemonFor(t, cfgs)
	_, out, _ := runFinish()
	d := digestOf(out)
	if d == "" {
		t.Fatalf("no digest:\n%s", out)
	}
	before := pinsOf(t, cfgs)
	f.calls = nil

	code, out, errs := runFinish("--confirm", d)
	if code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out, errs)
	}
	for n, c := range cfgs {
		repo := gitwt.New(c.SyncDir)
		if !strings.Contains(out, n+": accepted") {
			t.Errorf("no accepted line for %s:\n%s", n, out)
		}
		if u, _ := agecrypt.Unreviewed(repo); u {
			t.Errorf("%s: still unreviewed", n)
		}
		if pinsOf(t, cfgs)[n] == before[n] {
			t.Errorf("%s: the pin did not move", n)
		}
		if s, _ := repo.Run("log", "-1", "--format=%s"); !strings.Contains(s, "memsync: recipients updated") {
			t.Errorf("%s: no re-encryption commit, last is %q", n, s)
		}
	}
	if f.did() != "stop,start" {
		t.Errorf("service calls = %q, want one stop and one start", f.did())
	}
}

func TestJoinFinishAll_AStaleDigestAcceptsNeither(t *testing.T) {
	cfgs, _ := finishHost(t, "personal", "projects")
	daemonFor(t, cfgs)
	_, out, _ := runFinish()
	d := digestOf(out)
	if d == "" {
		t.Fatalf("no digest:\n%s", out)
	}
	before := pinsOf(t, cfgs)
	originAddsKey(t, cfgs["projects"], newAgeRecipient(t), "# host:late") // after the preview

	code, out, errs := runFinish("--confirm", d)
	if code != 1 {
		t.Fatalf("exit %d, want 1\n%s%s", code, out, errs)
	}
	if !strings.Contains(out+errs, "re-run") {
		t.Errorf("no word to re-run the preview:\n%s%s", out, errs)
	}
	if strings.Contains(out, ": accepted") {
		t.Errorf("something was reported accepted:\n%s", out)
	}
	assertPinsUnchanged(t, cfgs, before)
}

func TestJoinFinishAll_AnyErrorRefusesEveryRepo(t *testing.T) {
	cases := []struct {
		name   string
		break_ func(t *testing.T, cfgs map[string]config.Config)
		cause  string
	}{
		{"fetch failure", func(t *testing.T, cfgs map[string]config.Config) {
			if _, err := gitwt.New(cfgs["projects"].SyncDir).Run("remote", "set-url", "origin", filepath.Join(t.TempDir(), "nonexistent.git")); err != nil {
				t.Fatal(err)
			}
		}, "projects: cannot sync"},
		{"unparseable recipients file", func(t *testing.T, cfgs map[string]config.Config) {
			originAddsKey(t, cfgs["projects"], "not-a-key", "")
		}, "projects: recipient file does not parse"},
		{"uncommitted gitattributes change", func(t *testing.T, cfgs map[string]config.Config) {
			p := filepath.Join(cfgs["projects"].SyncDir, ".gitattributes")
			old, _ := os.ReadFile(p)
			if err := os.WriteFile(p, append(old, "# local, not committed\n"...), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "projects: uncommitted .gitattributes change"},
		{"own key missing", func(t *testing.T, cfgs map[string]config.Config) {
			own := ownKey(t, cfgs["projects"])
			editOriginFile(t, cfgs["projects"], agecrypt.RecipientsFile, func(old string) string {
				var keep []string
				for _, l := range strings.Split(old, "\n") {
					if !strings.Contains(l, own) {
						keep = append(keep, l)
					}
				}
				return strings.Join(keep, "\n")
			})
		}, "projects: this host's own key is not in the pending set"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfgs, _ := finishHost(t, "personal", "projects")
			f := daemonFor(t, cfgs)
			_, out, _ := runFinish()
			d := digestOf(out)
			if d == "" {
				t.Fatalf("no digest:\n%s", out)
			}
			before := pinsOf(t, cfgs)
			c.break_(t, cfgs)
			f.calls = nil

			code, out, errs := runFinish()
			if code != 1 || digestOf(out) != "" || !strings.Contains(out, c.cause) {
				t.Errorf("preview: exit %d, want 1 with %q and no digest\n%s%s", code, c.cause, out, errs)
			}
			code, out, errs = runFinish("--confirm", d)
			if code != 1 || !strings.Contains(out, c.cause) {
				t.Errorf("confirm: exit %d, want 1 naming %q\n%s%s", code, c.cause, out, errs)
			}
			if strings.Contains(out, ": accepted") {
				t.Errorf("something was reported accepted:\n%s", out)
			}
			if !strings.Contains(out, "personal: not accepted") {
				t.Errorf("the healthy repo is not reported as refused too:\n%s", out)
			}
			assertPinsUnchanged(t, map[string]config.Config{"personal": cfgs["personal"]}, before)
			if u, _ := agecrypt.Unreviewed(gitwt.New(cfgs["projects"].SyncDir)); !u {
				t.Error("projects was accepted")
			}
			if pinsOf(t, cfgs)["projects"] != before["projects"] {
				t.Error("projects' pin moved")
			}
		})
	}
}

// A repo with nothing pending is not an error: it is reported and left alone,
// as accept --all leaves a repo with no request. If nothing is pending
// anywhere there is nothing to finish.
func TestJoinFinishAll_ARepoWithNothingPendingIsSkippedAndReported(t *testing.T) {
	cfgs := joinAllHost(t, "personal", "projects")
	originAddsKey(t, cfgs["personal"], newAgeRecipient(t), "# host:laptop")
	daemonFor(t, cfgs)
	_, out, errs := runFinish()
	d := digestOf(out)
	if d == "" || !strings.Contains(out, "projects: nothing pending") {
		t.Fatalf("preview:\n%s%s", out, errs)
	}
	code, out, errs := runFinish("--confirm", d)
	if code != 0 || !strings.Contains(out, "personal: accepted") || !strings.Contains(out, "projects: nothing pending") {
		t.Fatalf("exit %d\n%s%s", code, out, errs)
	}
	if u, _ := agecrypt.Unreviewed(gitwt.New(cfgs["personal"].SyncDir)); u {
		t.Error("personal was not accepted")
	}
}

func TestJoinFinishAll_NothingPendingAnywhereIsNothingToFinish(t *testing.T) {
	cfgs := joinAllHost(t, "personal", "projects")
	daemonFor(t, cfgs)
	code, out, errs := runFinish()
	if code != 1 || !strings.Contains(out+errs, "nothing to finish") || digestOf(out) != "" {
		t.Fatalf("exit %d\n%s%s", code, out, errs)
	}
}

func TestJoinFinishAll_Usage(t *testing.T) {
	joinAllHost(t, "personal")
	if code, _, _ := runJoinCmd("finish"); code != 2 {
		t.Errorf("finish without --all: exit %d, want 2", code)
	}
	if code, _, _ := runJoinCmd("finish", "--all", "--repo", "personal"); code != 2 {
		t.Errorf("finish --all --repo: exit %d, want 2", code)
	}
	if code, _, _ := runJoinCmd("list", "--all", "--confirm", "abc"); code != 2 {
		t.Errorf("--confirm on list: exit %d, want 2", code)
	}
}

func TestJoinFinishAll_AnInterruptStopsBetweenReposAndReportsWhatWasAccepted(t *testing.T) {
	cfgs, _ := finishHost(t, "personal", "projects")
	f := daemonFor(t, cfgs)
	_, out, _ := runFinish()
	d := digestOf(out)
	if d == "" {
		t.Fatalf("no digest:\n%s", out)
	}
	f.calls = nil
	sig := make(chan os.Signal, 2)
	notifySignals = func() (<-chan os.Signal, func()) { return sig, func() {} }
	// The interrupt arrives while the first repo is being accepted.
	finishAcceptHook = func(string) {
		finishAcceptHook = nil
		sig <- syscall.SIGINT
		for i := 0; i < 400 && !syncInterrupted.Load(); i++ {
			time.Sleep(5 * time.Millisecond)
		}
	}
	t.Cleanup(func() { finishAcceptHook = nil })

	code, out, errs := runFinish("--confirm", d)
	if code != 1 {
		t.Fatalf("exit %d, want 1\n%s%s", code, out, errs)
	}
	if !strings.Contains(out, "personal: accepted") {
		t.Errorf("the accepted repo is not reported:\n%s", out)
	}
	if !strings.Contains(out, "projects: not run (interrupted)") {
		t.Errorf("the repo that never ran is not reported:\n%s", out)
	}
	if u, _ := agecrypt.Unreviewed(gitwt.New(cfgs["projects"].SyncDir)); !u {
		t.Error("projects was accepted after the interrupt")
	}
	if u, _ := agecrypt.Unreviewed(gitwt.New(cfgs["personal"].SyncDir)); u {
		t.Error("personal was not accepted")
	}
	if f.did() != "stop,start" {
		t.Errorf("service calls = %q", f.did())
	}
}
