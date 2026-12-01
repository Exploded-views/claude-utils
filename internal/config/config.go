// Package config loads and saves the claude-memsync daemon configuration.
//
// Config lives at ~/.claudesync/config.json. We keep the format JSON to avoid
// a third-party dependency and keep the config trivially editable by hand.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/MarimerLLC/claude-utils/internal/foreign"
)

// Config controls the daemon's behavior. Defaults() returns a Config with
// reasonable per-platform defaults; only RemoteURL is required from the user.
type Config struct {
	// RemoteURL is the git remote to sync against (e.g.
	// git@github.com:MarimerLLC/claude-memories.git).
	RemoteURL string `json:"remoteUrl"`

	// SyncDir is the local sync work-tree (default: ~/.claudesync).
	SyncDir string `json:"syncDir"`

	// ClaudeProjectsDir is the source of truth for memories
	// (default: ~/.claude/projects).
	ClaudeProjectsDir string `json:"claudeProjectsDir"`

	// MergeDriverPath is the absolute path to the claude-memmerge binary.
	// Defaults to a sibling of the running daemon.
	MergeDriverPath string `json:"mergeDriverPath"`

	// BinDir is where the stable claude-memsync and claude-memmerge links live
	// (default ~/.local/bin). When the link there resolves to the running
	// build, git's filter config names the link, so relinking upgrades the
	// filters. It can only choose a spelling of the running binary, never
	// another program.
	BinDir string `json:"binDir,omitempty"`

	// DistilledDir holds the shared catalog of environment-level memories.
	// Empty means <SyncDir>/distilled (see DistilledPath). It lives inside the
	// work-tree so the daemon's git sync carries it across workstations.
	DistilledDir string `json:"distilledDir,omitempty"`

	// Scrub holds back, at commit time, any memory file that looks like it
	// holds a secret or matches the denylist (default: true). The Claude copy
	// of a held-back file is never touched; the mirror copy is re-checked on
	// the next cycle (and parked around each pull).
	Scrub bool `json:"scrub"`

	// RequireDenylist makes the daemon commit nothing while the denylist file
	// (see DenylistPath) is missing. Default false. Has no effect when Scrub
	// is false.
	RequireDenylist bool `json:"requireDenylist"`

	// PrivateOnly turns on the private-only guard: the mem-* name allowlist
	// and GitHub visibility checks at init and daemon start. Default false,
	// which leaves behavior exactly as without the guard.
	PrivateOnly bool `json:"privateOnly,omitempty"`

	// GitHubTokenEnv names the env var holding a GitHub API token used only
	// for the private-only visibility check (default MEMSYNC_GITHUB_TOKEN).
	GitHubTokenEnv string `json:"githubTokenEnv,omitempty"`

	// GitHubTokenFile is a file holding that token; it wins over the env
	// var. The token itself is never stored in config.json.
	GitHubTokenFile string `json:"githubTokenFile,omitempty"`

	// GitHubTokenCmd is an argv (no shell), e.g. ["gh","auth","token"], whose
	// stdout is the token. It is run at call time, the token is held in memory
	// for the request only, and it is used when githubTokenFile is not set.
	GitHubTokenCmd []string `json:"githubTokenCmd,omitempty"`

	// RecheckTokenCmd false stops the daemon using githubTokenCmd for its
	// hourly visibility re-check (nil: it does).
	RecheckTokenCmd *bool `json:"recheckTokenCmd,omitempty"`

	// GitHubApp names an entry in apps.json: the token is minted from that
	// GitHub App's installation. It wins over githubTokenFile,
	// githubTokenCmd and the env var.
	GitHubApp string `json:"githubApp,omitempty"`

	// GitHubAPIURL overrides the API base URL (GitHub Enterprise, tests).
	GitHubAPIURL string `json:"githubApiUrl,omitempty"`

	// GitHubHost is the git host remotes must use (default github.com, or
	// the host of githubApiUrl). Set it for GitHub Enterprise.
	GitHubHost string `json:"githubHost,omitempty"`

	// RecheckMaxFailures and RecheckMaxAgeHours bound how long the daemon
	// keeps pushing without a successful visibility check (defaults 24 and
	// 24). Past either, pushing stops until a check succeeds.
	RecheckMaxFailures int `json:"recheckMaxFailures,omitempty"`
	RecheckMaxAgeHours int `json:"recheckMaxAgeHours,omitempty"`

	// GitHubOrg is the org `doctor` lists when --org is not given. Empty
	// means the owner parsed from RemoteURL.
	GitHubOrg string `json:"githubOrg,omitempty"`

	// ArchiveDeletes makes the daemon archive instead of delete: a note removed
	// from a Claude memory folder is moved to archive/<date>/<folder>/<file> in
	// the sync repo, and `distill --prune` archives catalog entries. Default
	// false (upstream behaviour); `init --archive-deletes` sets it.
	ArchiveDeletes bool `json:"archiveDeletes"`

	// ReadOnly makes this a read-only member: the daemon pulls and propagates
	// notes into the Claude tree but never commits or pushes, and every command
	// that would commit refuses. Set by `init --read-only`.
	ReadOnly bool `json:"readOnly,omitempty"`

	// ExpiresAt (YYYY-MM-DD) is the last day this host syncs. The day after, the
	// daemon holds like a foreign-writer hold (nothing mirrored, committed,
	// pulled or pushed) and status says "expired: retire me". Set by
	// `init --expires`; published to the registry as hosts/<label>/expiry.
	ExpiresAt string `json:"expiresAt,omitempty"`

	// HostLabel is the name this host goes by in deploy-key titles, recipient
	// comments ("# host:<label>") and the registry (hosts/<label>/). A name
	// you choose, never the machine's host name. Set by `init --host-label`.
	HostLabel string `json:"hostLabel,omitempty"`

	// RecoveryRecipients are the offline recovery keys of the encrypted repo
	// (public age/ssh keys). Only a recipient line with one of these keys is
	// exempt from `join accept`'s no-unlabelled-recipient check. Set by
	// `init --recovery-recipient` and `recipients label recovery`.
	RecoveryRecipients []string `json:"recoveryRecipients,omitempty"`

	// EncryptionScheme is "pq" (hybrid ML-KEM-768 + X25519 age recipients only;
	// the default `init --encrypt` gives a new repo) or "classic" (upstream's
	// X25519 and ssh recipients). Empty means classic: a config written before
	// the field existed describes a classic repo.
	EncryptionScheme string `json:"encryptionScheme,omitempty"`

	// CheckKeyWarn is the count of live check-App keys at which `host list`
	// and `doctor` warn (default 20; GitHub allows 25 per app).
	CheckKeyWarn int `json:"checkKeyWarn,omitempty"`

	// DebounceMs is how long to wait after a file change before committing.
	DebounceMs int `json:"debounceMs"`

	// PullIntervalSec is how often to pull from the remote when idle.
	PullIntervalSec int `json:"pullIntervalSec"`

	// ForeignWriters lists other tools that write into Claude memory folders
	// (a predecessor sync tool). While one is active, run and init refuse to
	// start. With a routes file, its own foreignWriters list is used instead.
	ForeignWriters []foreign.Writer `json:"foreignWriters,omitempty"`

	// StartQuietSec is the start-up quiet window in seconds (nil: 15, 0 turns
	// it off): the owned folders must not change during it, or the run refuses.
	StartQuietSec *int `json:"startQuietSec,omitempty"`

	// ConfigPath is the file Load read this config from ("" for a config that
	// was not loaded). Not part of config.json.
	ConfigPath string `json:"-"`

	// TokenCmdFromFlag marks GitHubTokenCmd as typed on this command line
	// (--token-cmd) rather than read from config.json. Not saved.
	TokenCmdFromFlag bool `json:"-"`

	// IgnoredKeys names the sensitive keys that were dropped from this config
	// because the file they came from is not trusted, and IgnoredWhy says why
	// (set by the caller that drops them, so a later message can say it). Not
	// saved.
	IgnoredKeys []string `json:"-"`
	IgnoredWhy  string   `json:"-"`

	// flagKeys names the keys set from this run's command line rather than
	// read from config.json (see MarkFlag). Not saved.
	flagKeys map[string]bool
}

// MarkFlag records that key was set from a command-line flag of this run.
func (c *Config) MarkFlag(key string) {
	if key == "githubTokenCmd" {
		c.TokenCmdFromFlag = true
		return
	}
	m := make(map[string]bool, len(c.flagKeys)+1)
	for k, v := range c.flagKeys {
		m[k] = v
	}
	m[key] = true
	c.flagKeys = m
}

// FromFlag reports whether key was set from a flag of this run.
func (c Config) FromFlag(key string) bool {
	if key == "githubTokenCmd" {
		return c.TokenCmdFromFlag
	}
	return c.flagKeys[key]
}

// ForDaemon returns c with the token command dropped when recheckTokenCmd is
// false, so the daemon never runs it.
func (c Config) ForDaemon() Config {
	if c.RecheckTokenCmd != nil && !*c.RecheckTokenCmd {
		c.GitHubTokenCmd = nil
	}
	return c
}

// ExpiryDate parses ExpiresAt; ok is false when none is set.
func (c Config) ExpiryDate() (t time.Time, ok bool) {
	if c.ExpiresAt == "" {
		return time.Time{}, false
	}
	t, err := time.Parse("2006-01-02", c.ExpiresAt)
	return t, err == nil
}

// Expired reports whether now is past the last day of ExpiresAt (UTC dates).
func (c Config) Expired(now time.Time) bool {
	d, ok := c.ExpiryDate()
	if !ok {
		return false
	}
	return now.UTC().Truncate(24 * time.Hour).After(d)
}

// DefaultQuietSec is the start-up quiet window when config.json does not say.
const DefaultQuietSec = 15

// QuietSec is the start-up quiet window in seconds.
func (c Config) QuietSec() int {
	if c.StartQuietSec == nil {
		return DefaultQuietSec
	}
	return *c.StartQuietSec
}

// Defaults returns a Config populated with platform-appropriate defaults.
// MergeDriverPath is left empty for the caller to fill via DiscoverMergeDriver().
func Defaults() Config {
	home, _ := os.UserHomeDir()
	return Config{
		SyncDir:           filepath.Join(home, ".claudesync"),
		ClaudeProjectsDir: filepath.Join(home, ".claude", "projects"),
		Scrub:             true,
		DebounceMs:        3000,
		PullIntervalSec:   3600,
	}
}

// DiscoverMergeDriver returns the absolute path to claude-memmerge by looking
// for a sibling of the running executable.
func DiscoverMergeDriver() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate executable: %w", err)
	}
	dir := filepath.Dir(exe)
	name := "claude-memmerge"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	candidate := filepath.Join(dir, name)
	if _, err := os.Stat(candidate); err != nil {
		return "", fmt.Errorf("merge driver not found at %s: %w", candidate, err)
	}
	return candidate, nil
}

// Path returns the absolute path to the config file inside SyncDir.
func (c Config) Path() string {
	return filepath.Join(c.SyncDir, "config.json")
}

// DenylistPath returns the user's denylist file: one case-insensitive regular
// expression per line, kept next to config.json and never synced.
func (c Config) DenylistPath() string {
	return filepath.Join(c.SyncDir, "denylist.txt")
}

// DistilledPath returns the distilled-memory catalog directory, defaulting to
// <SyncDir>/distilled when DistilledDir is unset.
func (c Config) DistilledPath() string {
	if c.DistilledDir != "" {
		return c.DistilledDir
	}
	return filepath.Join(c.SyncDir, "distilled")
}

// ErrNotPrivate means a config.json is readable or writable by other users, or
// owned by another user, and was not read.
var ErrNotPrivate = errors.New("config.json is not private to this user")

// Load reads the config from path. The path is typically Config.Path() but
// callers can supply their own (e.g. for tests). A file other users can read
// or write, or that another user owns, is refused (see checkPrivate): the
// daemon honours keys from it that decide what is scrubbed and where it goes.
func Load(path string) (Config, error) {
	if path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		// A "~/" path from routes.json is expanded by route.ExpandHome before it
		// gets here; one that is still literal would name a directory called "~".
		return Config{}, fmt.Errorf("config path %q was not expanded (a literal ~ is not read)", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return Config{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return Config{}, err
	}
	if !st.Mode().IsRegular() {
		return Config{}, fmt.Errorf("%s is not a regular file", path)
	}
	if err := checkPrivate(path, st); err != nil {
		return Config{}, err
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return Config{}, err
	}
	c := Defaults()
	if err := json.Unmarshal(b, &c); err != nil {
		return Config{}, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := foreign.Validate(c.ForeignWriters); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	if c.ExpiresAt != "" {
		if _, err := time.Parse("2006-01-02", c.ExpiresAt); err != nil {
			return Config{}, fmt.Errorf("%s: expiresAt must be a YYYY-MM-DD date", path)
		}
	}
	if c.StartQuietSec != nil && *c.StartQuietSec < 0 {
		return Config{}, fmt.Errorf("%s: startQuietSec must not be negative", path)
	}
	c.ConfigPath = path
	return c, nil
}

// Save writes the config as pretty-printed JSON. Caller is responsible for
// having created SyncDir.
func Save(c Config) error {
	if err := os.MkdirAll(c.SyncDir, 0700); err != nil {
		return err
	}
	return SaveAt(c.Path(), c)
}

// SaveAt writes the config as pretty-printed JSON to path, which is the file
// Load read it from when that is not <SyncDir>/config.json.
func SaveAt(path string, c Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return os.WriteFile(path, b, 0600)
}
