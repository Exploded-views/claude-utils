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
	cfg := guardCfg(t, privateH(), false)
	warnings(t)
	cfg.GitHubTokenFile = t.TempDir() + "/tok"
	cfg.GitHubApp = "checkapp"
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
