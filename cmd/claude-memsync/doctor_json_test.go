package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/MarimerLLC/claude-utils/internal/config"
)

// The documented shape of `doctor --json`. Decoding with
// DisallowUnknownFields pins the exact field set.
type djDoc struct {
	Schema string    `json:"schema"`
	Checks []djCheck `json:"checks"`
}

type djCheck struct {
	ID      string `json:"id"`
	Result  string `json:"result"`
	Summary string `json:"summary"`
	Fix     string `json:"fix,omitempty"`
}

// djHostile is every marker a sync repo, a remote or a host could plant.
// None may reach stdout.
var djHostile = []string{
	"HOSTILE-1", "HOSTILE-2", "HOSTILE-3", "HOSTILE-4", "HOSTILE-5",
	"fake-host.example.invalid", `"}],"x":"`, "\n\n",
}

// djRun runs doctor in text mode and then with --json against the same setup
// and returns both exit codes plus the --json stdout and stderr.
func djRun(t *testing.T, args ...string) (textCode, jsonCode int, jsonOut, jsonErr string) {
	t.Helper()
	var out, errb bytes.Buffer
	textCode = doctorCmd(&out, &errb, args)
	out.Reset()
	errb.Reset()
	jsonCode = doctorCmd(&out, &errb, append(append([]string{}, args...), "--json"))
	return textCode, jsonCode, out.String(), errb.String()
}

// djDecode decodes stdout strictly: one document, known fields only, then EOF.
func djDecode(t *testing.T, stdout string) djDoc {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(stdout))
	dec.DisallowUnknownFields()
	var d djDoc
	if err := dec.Decode(&d); err != nil {
		t.Fatalf("stdout is not the documented JSON document: %v\n%q", err, stdout)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		t.Fatalf("stdout holds more than one JSON document (next token err = %v):\n%q", err, stdout)
	}
	if d.Schema != "claude-memsync.doctor/1" {
		t.Errorf("schema = %q", d.Schema)
	}
	return d
}

func (d djDoc) get(id string) (djCheck, bool) {
	for _, c := range d.Checks {
		if c.ID == id {
			return c, true
		}
	}
	return djCheck{}, false
}

func (d djDoc) want(t *testing.T, id, result, fix string) {
	t.Helper()
	c, ok := d.get(id)
	if !ok {
		t.Errorf("no check %q in %+v", id, d.Checks)
		return
	}
	if c.Result != result || c.Fix != fix {
		t.Errorf("check %q = result %q fix %q, want %q %q", id, c.Result, c.Fix, result, fix)
	}
	if c.Summary == "" {
		t.Errorf("check %q has no summary", id)
	}
}

// djHostEnv is a passing doctor: a fake org with one private mem-* repo, a
// token, and no unit installed.
func djHostEnv(t *testing.T) (*fakeGH, config.Config) {
	t.Helper()
	f, cfg := hostFixture(t)
	f.repos = []string{"mem-personal"}
	f.keys["mem-personal"] = []fakeKey{{1, "vm-a", false, rdays(900), rdays(2)}}
	if err := os.MkdirAll(cfg.SyncDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	unitEnv(t, "")
	return f, cfg
}

func TestDoctorJSON_IDCatalogIsPinned(t *testing.T) {
	want := []string{"check-key-capacity", "hosts-stale", "repos-private", "service-autostart", "unit-version"}
	got := doctorCheckIDs()
	if !sort.StringsAreSorted(got) || !reflect.DeepEqual(got, want) {
		t.Errorf("id catalog changed (adding or removing an id is a schema change):\n got %q\nwant %q", got, want)
	}
}

func TestDoctorJSON_HealthyPassesAndMatchesTextExit(t *testing.T) {
	_, cfg := djHostEnv(t)
	lib, _ := buildDirs(t)
	unitFor(t, lib["build-one"], lib["build-one"])
	text, js, out, errs := djRun(t, "--config", cfg.Path())
	if text != 0 || js != text {
		t.Fatalf("healthy: text exit %d, json exit %d: %s", text, js, errs)
	}
	d := djDecode(t, out)
	for _, id := range []string{"service-autostart", "unit-version", "repos-private"} {
		d.want(t, id, "pass", "")
	}
	for _, c := range d.Checks {
		if c.Result != "pass" {
			t.Errorf("healthy setup: %+v", c)
		}
	}
}

func TestDoctorJSON_StuckStatesMatchTextExitCodes(t *testing.T) {
	t.Run("service not set to autostart", func(t *testing.T) {
		_, cfg := djHostEnv(t)
		lib, _ := buildDirs(t)
		path := unitFor(t, lib["build-one"], lib["build-one"])
		if err := os.Remove(wantsLink(path)); err != nil {
			t.Fatal(err)
		}
		text, js, out, _ := djRun(t, "--config", cfg.Path())
		if text != 0 || js != text {
			t.Fatalf("exit text %d json %d", text, js)
		}
		d := djDecode(t, out)
		d.want(t, "service-autostart", "warn", "reinstall-service")
		d.want(t, "unit-version", "pass", "")
	})
	t.Run("unit pieces disagree", func(t *testing.T) {
		_, cfg := djHostEnv(t)
		lib, _ := buildDirs(t)
		unitFor(t, lib["build-one"], lib["build-two"])
		text, js, out, _ := djRun(t, "--config", cfg.Path())
		if text == 0 || js != text {
			t.Fatalf("exit text %d json %d", text, js)
		}
		djDecode(t, out).want(t, "unit-version", "fail", "reinstall-service")
	})
	t.Run("repo not private", func(t *testing.T) {
		cfg := guardCfg(t, orgList([]repoJSON{{Name: "mem-project-x", Private: tb(false), Visibility: "public"}}), true)
		cfg.RemoteURL = ""
		if err := config.Save(cfg); err != nil {
			t.Fatal(err)
		}
		unitEnv(t, "")
		text, js, out, _ := djRun(t, "--config", cfg.Path(), "--org", "Org")
		if text == 0 || js != text {
			t.Fatalf("exit text %d json %d", text, js)
		}
		d := djDecode(t, out)
		d.want(t, "repos-private", "fail", "")
		if _, ok := d.get("hosts-stale"); ok {
			t.Error("host checks are not made when the repo check failed; they must be absent, not passing")
		}
	})
	t.Run("no token", func(t *testing.T) {
		cfg := guardCfg(t, orgList(nil), false)
		cfg.RemoteURL = ""
		if err := config.Save(cfg); err != nil {
			t.Fatal(err)
		}
		unitEnv(t, "")
		text, js, out, _ := djRun(t, "--config", cfg.Path(), "--org", "Org")
		if text == 0 || js != text {
			t.Fatalf("exit text %d json %d", text, js)
		}
		djDecode(t, out).want(t, "repos-private", "fail", "")
	})
	t.Run("stale host", func(t *testing.T) {
		f, cfg := djHostEnv(t)
		f.keys["mem-personal"] = append(f.keys["mem-personal"], fakeKey{2, "vm-stale", false, rdays(900), rdays(400)})
		text, js, out, _ := djRun(t, "--config", cfg.Path())
		if text != 0 || js != text {
			t.Fatalf("exit text %d json %d", text, js)
		}
		djDecode(t, out).want(t, "hosts-stale", "warn", "")
	})
}

func TestDoctorJSON_NoRepoTextReachesStdout(t *testing.T) {
	// Every stuck state at once, each carrying planted text.
	f, cfg := djHostEnv(t)
	f.keys["mem-personal"] = append(f.keys["mem-personal"],
		fakeKey{2, "HOSTILE-1\n\n{\"}],\"x\":\"fake-host.example.invalid", false, rdays(900), rdays(400)})
	if err := os.WriteFile(filepath.Join(cfg.SyncDir, `HOSTILE-2"}],"x":".md`), []byte("HOSTILE-3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lib, _ := buildDirs(t)
	hostile := filepath.Join(filepath.Dir(lib["build-one"]), "HOSTILE-4{}")
	if err := os.MkdirAll(hostile, 0o755); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(hostile, "claude-memsync")
	if err := os.WriteFile(other, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := unitFor(t, lib["build-one"], other)
	if err := os.Remove(wantsLink(path)); err != nil {
		t.Fatal(err)
	}
	text, js, out, _ := djRun(t, "--config", cfg.Path())
	if text == 0 || js != text {
		t.Fatalf("exit text %d json %d", text, js)
	}
	d := djDecode(t, out)
	d.want(t, "unit-version", "fail", "reinstall-service")
	d.want(t, "service-autostart", "warn", "reinstall-service")
	d.want(t, "hosts-stale", "warn", "")
	for _, m := range djHostile {
		if strings.Contains(out, m) {
			t.Errorf("stdout carries planted text %q:\n%s", m, out)
		}
	}
	for _, p := range []string{cfg.SyncDir, filepath.Dir(lib["build-one"]), os.TempDir(), "HOSTILE", "git@"} {
		if strings.Contains(out, p) {
			t.Errorf("stdout carries a path or remote text %q:\n%s", p, out)
		}
	}
	// A repo the API names with hostile text, not private.
	bad := guardCfg(t, orgList([]repoJSON{{Name: "mem-HOSTILE-5\"}],\"x\":\"", Private: tb(false), Visibility: "public"}}), true)
	bad.RemoteURL = ""
	if err := config.Save(bad); err != nil {
		t.Fatal(err)
	}
	unitEnv(t, "")
	_, _, out, _ = djRun(t, "--config", bad.Path(), "--org", "Org")
	djDecode(t, out).want(t, "repos-private", "fail", "")
	for _, m := range djHostile {
		if strings.Contains(out, m) {
			t.Errorf("stdout carries planted repo text %q:\n%s", m, out)
		}
	}
}

func TestDoctorJSON_ExitCodesUnchangedAndTextModeUntouched(t *testing.T) {
	_, cfg := djHostEnv(t)
	var out, errb bytes.Buffer
	if code := doctorCmd(&out, &errb, []string{"--config", cfg.Path()}); code != 0 {
		t.Fatalf("text exit %d", code)
	}
	if !strings.Contains(out.String(), "ok: every mem-* repo") || strings.Contains(out.String(), "claude-memsync.doctor/1") {
		t.Errorf("text mode must stay as it was:\n%s", out.String())
	}
	if strings.HasPrefix(strings.TrimSpace(out.String()), "{") {
		t.Error("text mode printed JSON")
	}
}
