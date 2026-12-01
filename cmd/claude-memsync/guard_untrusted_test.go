package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/MarimerLLC/claude-utils/internal/config"
	"github.com/MarimerLLC/claude-utils/internal/gitwt"
)

// untrustedFixture: a config.json that names a token file and an app but is
// tracked by git in the sync repo, so loadConfig drops both. It returns the raw and the loaded form.
func untrustedFixture(t *testing.T) (raw, loaded config.Config) {
	t.Helper()
	return untrustedFixtureWith(t, func(c *config.Config) {
		c.GitHubTokenFile = t.TempDir() + "/tok"
		c.GitHubApp = "checkapp"
	})
}

// untrustedFixtureWith is untrustedFixture with the token keys set by set.
func untrustedFixtureWith(t *testing.T, set func(*config.Config)) (raw, loaded config.Config) {
	t.Helper()
	cfg := guardCfg(t, privateH(), false)
	warnings(t)
	set(&cfg)
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	// config.Load itself refuses a loose mode or another owner, so what reaches
	// the daemon untrusted is a config.json that git tracks in the sync repo.
	if _, err := gitwt.New(cfg.SyncDir).Run("add", "-f", "config.json"); err != nil {
		t.Fatal(err)
	}
	raw, err := config.Load(cfg.Path())
	if err != nil {
		t.Fatal(err)
	}
	loaded, err = loadConfig(cfg.Path())
	if err != nil {
		t.Fatal(err)
	}
	return raw, loaded
}

func wantIgnoredMessage(t *testing.T, what string, msg string) {
	t.Helper()
	for _, want := range []string{"githubApp", "githubTokenFile", "ignored", "config.json", "tracked"} {
		if !strings.Contains(msg, want) {
			t.Errorf("%s: message lacks %q: %q", what, want, msg)
		}
	}
	if strings.Contains(msg, "set githubApp (a check App), githubTokenFile,") {
		t.Errorf("%s: still tells the user to set keys config.json cannot supply: %q", what, msg)
	}
}

// With an untrusted config.json the keys were dropped for trust reasons; the
// message says so (whether the config reaches the check loaded or raw) instead
// of telling the user to set the same keys in the same file.
func TestNoTokenMessage_UntrustedConfigSaysKeysWereIgnored(t *testing.T) {
	raw, loaded := untrustedFixture(t)
	for name, cfg := range map[string]config.Config{"loaded": loaded, "raw": raw} {
		err := daemonGuard(cfg, func(string, ...any) {})
		if !errors.Is(err, errNoToken) {
			t.Fatalf("%s: want errNoToken, got %v", name, err)
		}
		wantIgnoredMessage(t, name, err.Error())
	}
	var out, errw bytes.Buffer
	if code := doctorRun(loaded, "", &out, &errw); code == 0 {
		t.Fatal("doctor must fail with no token")
	}
	wantIgnoredMessage(t, "doctor", errw.String())
}

// (a) With recheckTokenCmd false the daemon never runs githubTokenCmd, so a
// dropped token command is not worth restoring: only keys it can use are named,
// and when there are none the trust note is left out.
func TestNoTokenMessage_NoteNamesOnlyKeysTheDaemonCouldUse(t *testing.T) {
	off := false
	_, loaded := untrustedFixtureWith(t, func(c *config.Config) {
		c.GitHubTokenCmd = []string{"true"}
		c.GitHubTokenFile = t.TempDir() + "/tok"
		c.RecheckTokenCmd = &off
	})
	err := daemonGuard(loaded, func(string, ...any) {})
	if !errors.Is(err, errNoToken) {
		t.Fatalf("want errNoToken, got %v", err)
	}
	if msg := err.Error(); !strings.Contains(msg, "githubTokenFile") || strings.Contains(msg, "githubTokenCmd") {
		t.Errorf("the note must name githubTokenFile and not githubTokenCmd: %q", msg)
	}

	_, loaded = untrustedFixtureWith(t, func(c *config.Config) {
		c.GitHubTokenCmd = []string{"true"}
		c.RecheckTokenCmd = &off
	})
	err = daemonGuard(loaded, func(string, ...any) {})
	if !errors.Is(err, errNoToken) {
		t.Fatalf("want errNoToken, got %v", err)
	}
	if msg := err.Error(); strings.Contains(msg, "ignored") || strings.Contains(msg, "fix that") {
		t.Errorf("fixing trust would not help here, so no trust note: %q", msg)
	}
}

// (b) A --token-cmd that fails is the user's own flag: the message must not
// blame config.json for keys an earlier load dropped.
func TestNoTokenMessage_FailingTokenCmdFlagDoesNotBlameConfig(t *testing.T) {
	_, loaded := untrustedFixture(t)
	applyTokenCmdFlag(&loaded, "false")
	var out, errw bytes.Buffer
	if code := doctorRun(loaded, "", &out, &errw); code == 0 {
		t.Fatal("doctor must fail when the token command gives no token")
	}
	if msg := errw.String(); strings.Contains(msg, "ignored") || strings.Contains(msg, "config.json") {
		t.Errorf("a failing --token-cmd must not blame config.json: %q", msg)
	}
}

// A trusted config with no token source keeps the plain message.
func TestNoTokenMessage_TrustedConfigIsUnchanged(t *testing.T) {
	cfg := guardCfg(t, privateH(), false)
	err := daemonGuard(cfg, func(string, ...any) {})
	if !errors.Is(err, errNoToken) {
		t.Fatalf("want errNoToken, got %v", err)
	}
	if strings.Contains(err.Error(), "ignored") {
		t.Errorf("nothing was ignored: %q", err)
	}
}
