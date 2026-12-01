package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/MarimerLLC/claude-utils/internal/agecrypt"
	"github.com/MarimerLLC/claude-utils/internal/config"
	"github.com/MarimerLLC/claude-utils/internal/gitwt"
	"github.com/MarimerLLC/claude-utils/internal/testenv"
)

// firstJoinHost is a host that joined EXISTING encrypted remotes: init pinned
// the recipients before the checkout, so this host is keyless and its pinned
// .gitattributes state is that of an empty tree. The remotes belong to a
// member host (joinAllHost); each repo here is a fresh clone of them.
func firstJoinHost(t *testing.T, names ...string) map[string]config.Config {
	t.Helper()
	cfgs := joinAllHost(t, names...)
	ms, _ := testenv.Binaries(t)
	for n, cfg := range cfgs {
		// The remote holds an encrypted note, as a real one does: a host whose
		// key is not a recipient cannot read it, so the joining host is keyless.
		member := gitwt.New(cfg.SyncDir)
		note := filepath.Join(cfg.SyncDir, "projects", "p", "note.md")
		if err := os.MkdirAll(filepath.Dir(note), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(note, []byte("a note\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := member.AddAll(); err != nil {
			t.Fatal(err)
		}
		if _, err := member.Commit("add a note"); err != nil {
			t.Fatal(err)
		}
		if err := member.Push("main"); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(cfg.SyncDir); err != nil {
			t.Fatal(err)
		}
		// This host has no notes of its own yet: init commits nothing.
		cfg.ClaudeProjectsDir = filepath.Join(t.TempDir(), "projects")
		if err := os.MkdirAll(cfg.ClaudeProjectsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		cfgs[n] = cfg
		enc := &encryptSpec{IdentityPath: filepath.Join(t.TempDir(), "k", "identity.txt"), MemsyncExe: ms}
		if err := bootstrapWith(cfg, false, nil, enc); err != nil {
			t.Fatal(err)
		}
		if agecrypt.CheckKeyed(gitwt.New(cfg.SyncDir)) == nil {
			t.Fatal("the joining host must be keyless")
		}
		// The first-join state: init pinned before the repo's own filter lines
		// were checked out, so the .gitattributes differ from the pinned state.
		if _, changed := agecrypt.AttrsChanged(gitwt.New(cfg.SyncDir)); !changed {
			t.Fatal("setup: a first join must start with a changed .gitattributes state")
		}
	}
	return cfgs
}

// memberAdmits is the member host's accept: it adds this host's key to origin.
func memberAdmits(t *testing.T, cfg config.Config) {
	t.Helper()
	originAddsKey(t, cfg, ownKey(t, cfg), "# host:newhost")
}

var hex32 = regexp.MustCompile(`^[0-9a-f]{32}$`)

func TestJoinFinishAll_ARealFirstJoinPreviewsAndConfirms(t *testing.T) {
	cfgs := firstJoinHost(t, "personal", "projects")
	for _, c := range cfgs {
		memberAdmits(t, c)
	}
	daemonFor(t, cfgs)
	before := pinsOf(t, cfgs)

	code, out, errs := runFinish()
	if code != 0 {
		t.Fatalf("preview: exit %d\n%s%s", code, out, errs)
	}
	d := digestOf(out)
	if !hex32.MatchString(d) {
		t.Fatalf("want a 32-hex digest, got %q\n%s", d, out)
	}
	for _, want := range []string{"personal", "projects", "this host", "host:newhost", ".gitattributes differs from the state pinned"} {
		if !strings.Contains(out, want) {
			t.Errorf("preview lacks %q:\n%s", want, out)
		}
	}
	assertPinsUnchanged(t, cfgs, before)

	code, out, errs = runFinish("--confirm", d)
	if code != 0 {
		t.Fatalf("confirm: exit %d\n%s%s", code, out, errs)
	}
	for n, c := range cfgs {
		if !strings.Contains(out, n+": accepted") {
			t.Errorf("no accepted line for %s:\n%s", n, out)
		}
		if u, _ := agecrypt.Unreviewed(gitwt.New(c.SyncDir)); u {
			t.Errorf("%s: still unreviewed after the accept", n)
		}
	}
}

func TestJoinFinishAll_AGitattributesChangeAfterThePreviewIsStale(t *testing.T) {
	cfgs := firstJoinHost(t, "personal", "projects")
	for _, c := range cfgs {
		memberAdmits(t, c)
	}
	daemonFor(t, cfgs)
	_, out, errs := runFinish()
	d := digestOf(out)
	if d == "" {
		t.Fatalf("no digest:\n%s%s", out, errs)
	}
	before := pinsOf(t, cfgs)
	editOriginFile(t, cfgs["projects"], ".gitattributes", func(old string) string { return old + "# a new rule\n" })

	code, out, errs := runFinish("--confirm", d)
	if code != 1 || !strings.Contains(out+errs, "re-run") || strings.Contains(out, ": accepted") {
		t.Fatalf("exit %d\n%s%s", code, out, errs)
	}
	assertPinsUnchanged(t, cfgs, before)
}

func TestJoinFinishAll_ARepoThisHostIsNotAdmittedToYetIsReportedAndFailsTheRun(t *testing.T) {
	cfgs := firstJoinHost(t, "personal", "projects")
	memberAdmits(t, cfgs["personal"]) // the member's accept skipped projects
	daemonFor(t, cfgs)
	code, out, errs := runFinish()
	if code != 1 || !strings.Contains(out, "projects: not admitted yet") {
		t.Fatalf("preview: exit %d\n%s%s", code, out, errs)
	}
	d := digestOf(out)
	if d == "" {
		t.Fatalf("the admitted repo can still be reviewed:\n%s%s", out, errs)
	}
	code, out, errs = runFinish("--confirm", d)
	if code != 1 || !strings.Contains(out, "personal: accepted") || !strings.Contains(out, "projects: not admitted yet") {
		t.Fatalf("confirm: exit %d\n%s%s", code, out, errs)
	}
}

func TestJoinFinishAll_AChangeOfTheSameShapeChangesTheDigest(t *testing.T) {
	cases := []struct {
		name string
		edit func(t *testing.T, cfgs map[string]config.Config, keys map[string][]string)
	}{
		{"a key swapped for another", func(t *testing.T, cfgs map[string]config.Config, keys map[string][]string) {
			editOriginFile(t, cfgs["projects"], agecrypt.RecipientsFile, func(old string) string {
				return strings.Replace(old, keys["projects"][0], newAgeRecipient(t), 1)
			})
		}},
		{"a label changed", func(t *testing.T, cfgs map[string]config.Config, keys map[string][]string) {
			editOriginFile(t, cfgs["projects"], agecrypt.RecipientsFile, func(old string) string {
				return strings.Replace(old, "# host:laptop", "# host:desktop", 1)
			})
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfgs, keys := finishHost(t, "personal", "projects")
			daemonFor(t, cfgs)
			_, out, _ := runFinish()
			d := digestOf(out)
			if d == "" {
				t.Fatalf("no digest:\n%s", out)
			}
			before := pinsOf(t, cfgs)
			c.edit(t, cfgs, keys)
			code, out, errs := runFinish("--confirm", d)
			if code != 1 || !strings.Contains(out+errs, "re-run") || strings.Contains(out, ": accepted") {
				t.Fatalf("exit %d\n%s%s", code, out, errs)
			}
			assertPinsUnchanged(t, cfgs, before)
		})
	}
}

func TestJoinFinishAll_ARekeyBlockedRepoRefusesEveryRepo(t *testing.T) {
	cfgs, _ := finishHost(t, "personal", "projects")
	if err := os.WriteFile(filepath.Join(cfgs["projects"].SyncDir, ".git", agecrypt.RekeyStateFile), []byte("{garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := daemonFor(t, cfgs)
	before := pinsOf(t, cfgs)
	code, out, errs := runFinish()
	if code != 1 || !strings.Contains(out+errs, "rekey") || digestOf(out) != "" {
		t.Fatalf("exit %d\n%s%s", code, out, errs)
	}
	for n, p := range pinsOf(t, cfgs) {
		if p != before[n] {
			t.Errorf("%s: the pinned set changed", n)
		}
	}
	if f.did() != "" {
		t.Errorf("the service was touched: %q", f.did())
	}
}

func TestJoinFinishAll_RemovedKeysAreListedWithTheirLabels(t *testing.T) {
	cfgs := joinAllHost(t, "personal", "projects")
	old := newAgeRecipient(t)
	repo := gitwt.New(cfgs["personal"].SyncDir)
	if err := agecrypt.AddRecipientLabelled(repo, old, "oldmember"); err != nil {
		t.Fatal(err)
	}
	if err := repo.Push("main"); err != nil {
		t.Fatal(err)
	}
	// Another member host's change: the old key is gone, a new one is in.
	editOriginFile(t, cfgs["personal"], agecrypt.RecipientsFile, func(s string) string {
		var keep []string
		for _, l := range strings.Split(s, "\n") {
			if !strings.Contains(l, old) {
				keep = append(keep, l)
			}
		}
		return strings.Join(keep, "\n")
	})
	originAddsKey(t, cfgs["personal"], newAgeRecipient(t), "# host:laptop")
	daemonFor(t, cfgs)
	code, out, errs := runFinish()
	if code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out, errs)
	}
	fp := agecrypt.GroupFingerprint(agecrypt.JoinFingerprint(old))
	if !strings.Contains(out, fp) || !strings.Contains(out, "host:oldmember") || !strings.Contains(out, "removed") {
		t.Errorf("the removed key is not listed with its fingerprint and label:\n%s", out)
	}
}

func TestJoinFinishAll_RecoveryIsShownOnlyForAConfiguredRecoveryKey(t *testing.T) {
	cfgs, keys := finishHost(t, "personal", "projects")
	daemonFor(t, cfgs)
	_, out, errs := runFinish()
	if !strings.Contains(out, "comment only") {
		t.Fatalf("a recovery comment the host did not configure must say so:\n%s%s", out, errs)
	}
	c := cfgs["personal"]
	c.RecoveryRecipients = []string{keys["personal"][1]}
	if err := config.Save(c); err != nil {
		t.Fatal(err)
	}
	_, out, errs = runFinish()
	if strings.Contains(out, "comment only") || !strings.Contains(out, "recovery") {
		t.Fatalf("a configured recovery key is plain recovery:\n%s%s", out, errs)
	}
}

func TestJoinFinishAll_AMidwayFailureSaysWhichPinsMoved(t *testing.T) {
	cfgs, _ := finishHost(t, "personal", "projects")
	daemonFor(t, cfgs)
	_, out, _ := runFinish()
	d := digestOf(out)
	if d == "" {
		t.Fatalf("no digest:\n%s", out)
	}
	// projects cannot write its pin.
	finishAcceptHook = func(name string) {
		if name == "projects" {
			if err := os.Mkdir(filepath.Join(cfgs[name].SyncDir, ".git", "memage-pinned.tmp"), 0o700); err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(func() { finishAcceptHook = nil })
	code, out, errs := runFinish("--confirm", d)
	if code != 1 || !strings.Contains(out, "personal: accepted") || !strings.Contains(out, "projects: refused") {
		t.Fatalf("exit %d\n%s%s", code, out, errs)
	}
	if !strings.Contains(errs, "pins moved: personal") || !strings.Contains(errs, "not accepted: projects") {
		t.Errorf("no summary of what moved:\n%s", errs)
	}
}

func TestJoinFinishAll_AReadOnlyHostSaysPinnedNotReencrypted(t *testing.T) {
	cfgs, _ := finishHost(t, "personal", "projects")
	for n, c := range cfgs {
		c.ReadOnly = true
		if err := config.Save(c); err != nil {
			t.Fatal(err)
		}
		cfgs[n] = c
	}
	daemonFor(t, cfgs)
	_, out, _ := runFinish()
	d := digestOf(out)
	code, out, errs := runFinish("--confirm", d)
	if code != 0 || !strings.Contains(out, "personal: accepted (pinned only") || strings.Contains(out, "re-encrypted") {
		t.Fatalf("exit %d\n%s%s", code, out, errs)
	}
}

// A path, label or other text that comes from the remote and holds a control,
// format or bidi character must never reach the terminal: every repo is refused.
func TestJoinFinishAll_UnprintableRemoteTextRefusesEveryRepo(t *testing.T) {
	cases := map[string]string{
		"an escape sequence in a directory name": "d\x1b[3A\x1b[J/.gitattributes",
		"a bidi control in a path":               "d‮evil/.gitattributes",
	}
	for name, path := range cases {
		t.Run(name, func(t *testing.T) {
			cfgs, _ := finishHost(t, "personal", "projects")
			daemonFor(t, cfgs)
			editOriginFile(t, cfgs["projects"], path, func(old string) string { return "# x\n" })
			before := pinsOf(t, cfgs)

			code, out, errs := runFinish()
			if strings.ContainsAny(out+errs, "\x1b‮") {
				t.Errorf("a raw control character reached the terminal: %q", out+errs)
			}
			if code != 1 || digestOf(out) != "" || !strings.Contains(out, "projects: unprintable") || !strings.Contains(out, "personal: not accepted") {
				t.Errorf("exit %d, want every repo refused:\n%s%s", code, out, errs)
			}
			assertPinsUnchanged(t, cfgs, before)
		})
	}
}

func TestJoinFinishAll_DeletingEveryGitattributesAfterThePreviewIsStale(t *testing.T) {
	cfgs, _ := finishHost(t, "personal", "projects")
	daemonFor(t, cfgs)
	_, out, errs := runFinish()
	d := digestOf(out)
	if d == "" {
		t.Fatalf("no digest:\n%s%s", out, errs)
	}
	before := pinsOf(t, cfgs)
	dir := filepath.Join(t.TempDir(), "rm")
	for _, args := range [][]string{
		{"clone", "-q", cfgs["projects"].RemoteURL, dir},
		{"-C", dir, "rm", "-q", ".gitattributes"},
		{"-C", dir, "commit", "-q", "-m", "delete the attributes"},
		{"-C", dir, "push", "-q", "origin", "HEAD:main"},
	} {
		if o, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, o)
		}
	}
	code, out, errs := runFinish("--confirm", d)
	if code != 1 || !strings.Contains(out+errs, "re-run") || strings.Contains(out, ": accepted") {
		t.Fatalf("exit %d\n%s%s", code, out, errs)
	}
	assertPinsUnchanged(t, cfgs, before)
}

func TestJoinFinishAll_ARelabelledKeyIsShownOnceAsRelabelled(t *testing.T) {
	cfgs := joinAllHost(t, "personal", "projects")
	k := newAgeRecipient(t)
	repo := gitwt.New(cfgs["personal"].SyncDir)
	if err := agecrypt.AddRecipientLabelled(repo, k, "old"); err != nil {
		t.Fatal(err)
	}
	if err := repo.Push("main"); err != nil {
		t.Fatal(err)
	}
	editOriginFile(t, cfgs["personal"], agecrypt.RecipientsFile, func(s string) string {
		return strings.Replace(s, "# host:old", "# host:new", 1)
	})
	daemonFor(t, cfgs)
	code, out, errs := runFinish()
	if code != 0 || !strings.Contains(out, "relabelled") || !strings.Contains(out, "host:old") || !strings.Contains(out, "host:new") || strings.Contains(out, "removed") {
		t.Fatalf("exit %d\n%s%s", code, out, errs)
	}
}
