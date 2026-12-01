package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MarimerLLC/claude-utils/internal/config"
	"github.com/MarimerLLC/claude-utils/internal/ghguard"
	"github.com/MarimerLLC/claude-utils/internal/gitwt"
	"github.com/MarimerLLC/claude-utils/internal/hosts"
	"github.com/MarimerLLC/claude-utils/internal/secretcmd"
)

// guardClient builds an API client from config. A nil client with a nil error
// means no token: none configured, or a configured source that gave none
// (tokenSourceConfigured tells the two apart).
func guardClient(cfg config.Config) (*ghguard.Client, error) {
	c, err := guardClientRaw(cfg)
	if c != nil {
		// Doctor and init (stderr) and the daemon (its log) all show this.
		c.Warn = func(w string) { log.Printf("warning: %s", w) }
	}
	return c, err
}

func guardClientRaw(cfg config.Config) (*ghguard.Client, error) {
	cfg = sanitizeCfg(cfg)
	if err := checkAPIHost(cfg); err != nil {
		return nil, err
	}
	var app ghguard.TokenSource
	baseURL := cfg.GitHubAPIURL
	if cfg.GitHubApp != "" {
		m, a, err := appMinter(cfg.GitHubApp, "")
		if err != nil {
			return nil, err
		}
		// The app's JWT and tokens go only where apps.json says. A different
		// githubApiUrl (config.json is not the place to decide that) is refused
		// rather than followed.
		if cfg.GitHubAPIURL != "" && strings.TrimRight(cfg.GitHubAPIURL, "/") != a.API() {
			return nil, errors.New("githubApiUrl differs from the app's apiBase in apps.json; refusing to send the app's token there")
		}
		app, baseURL = m, a.API()
	}
	src := ghguard.SelectSource(app, cfg.GitHubTokenFile, cfg.GitHubTokenCmd, cfg.GitHubTokenEnv)
	if _, isCmd := src.(ghguard.CmdSource); isCmd {
		// The token comes from a command, run now to see that it works and
		// again for every request; it is never kept on the client.
		if _, err := src.Token(context.Background()); err != nil {
			return nil, nil // no token now; daemonGuard holds when a source is configured
		}
		return &ghguard.Client{BaseURL: cfg.GitHubAPIURL, Source: src, Host: cfg.GitHubHost, Resolve: hostResolver}, nil
	}
	tok, err := src.Token(context.Background())
	if err != nil {
		return nil, err
	}
	if tok == "" {
		return nil, nil
	}
	if app != nil {
		// refreshed per request; the first token above proved the app works
		return &ghguard.Client{BaseURL: baseURL, Source: src, Host: cfg.GitHubHost, Resolve: hostResolver}, nil
	}
	return &ghguard.Client{BaseURL: cfg.GitHubAPIURL, Token: tok, Host: cfg.GitHubHost, Resolve: hostResolver}, nil
}

// hostResolver maps ssh aliases to real hostnames; nil means `ssh -G`. Tests
// replace it so they need no ssh.
var hostResolver ghguard.HostResolver

func allowedHost(cfg config.Config) string {
	return ghguard.AllowedHost(cfg.GitHubHost, cfg.GitHubAPIURL)
}

// validateRemoteOffline needs no token or network: a mem-* name on the allowed
// git host.
func validateRemoteOffline(cfg config.Config) error {
	if err := checkAPIHost(cfg); err != nil {
		return err
	}
	if err := checkSSHOverride(cfg); err != nil {
		return err
	}
	_, _, err := ghguard.ValidateRemote(cfg.RemoteURL, allowedHost(cfg), hostResolver)
	if err != nil {
		return fmt.Errorf("remote refused: %w", err)
	}
	return nil
}

// skipAPIHostCheck lets tests point the API at httptest.
var skipAPIHostCheck bool

func checkAPIHost(cfg config.Config) error {
	if skipAPIHostCheck {
		return nil
	}
	return ghguard.ValidateHostAPI(allowedHost(cfg), cfg.GitHubAPIURL)
}

// checkSSHOverride refuses when something other than ssh's own config decides
// how git connects, because `ssh -G` would not see it.
func checkSSHOverride(cfg config.Config) error {
	if strings.HasPrefix(strings.TrimSpace(cfg.RemoteURL), "https://") {
		return nil
	}
	if os.Getenv("GIT_SSH_COMMAND") != "" || os.Getenv("GIT_SSH") != "" {
		return errors.New("GIT_SSH_COMMAND or GIT_SSH is set; the ssh host check cannot see it, so private-only mode refuses")
	}
	dir := ""
	if st, err := os.Stat(cfg.SyncDir); err == nil && st.IsDir() {
		dir = cfg.SyncDir
	}
	cmd := gitwt.Command(gitwt.Opts{Dir: dir}, "config", "--get", "core.sshCommand")
	if out, err := cmd.Output(); err == nil && strings.TrimSpace(string(out)) != "" {
		return errors.New("git config core.sshCommand is set; the ssh host check cannot see it, so private-only mode refuses")
	}
	return nil
}

func normURL(s string) string {
	s = strings.TrimRight(strings.TrimSpace(s), "/")
	return strings.ToLower(strings.TrimSuffix(s, ".git"))
}

// checkPushURL refuses when git would push somewhere other than cfg.RemoteURL
// (insteadOf / pushInsteadOf rewrites, or a changed origin).
func checkPushURL(cfg config.Config, repoDir string) error {
	out, err := gitwt.New(repoDir).Run("remote", "get-url", "--push", "origin")
	if err != nil {
		return fmt.Errorf("cannot read the push URL: %w", err)
	}
	if normURL(out) != normURL(cfg.RemoteURL) {
		return errors.New("git would push to a different URL than the configured remote (an insteadOf or pushInsteadOf rule?); refusing")
	}
	return nil
}

// applyTokenCmdFlag sets the one-run token command from --token-cmd (shell-style
// quotes, no shell); it wins over a token file and is not saved by doctor or
// repo create.
func applyTokenCmdFlag(cfg *config.Config, flagVal string) {
	argv, err := secretcmd.SplitArgs(flagVal)
	if err != nil {
		argv = nil // an unbalanced quote runs nothing; the caller reports "no token"
	}
	if len(argv) > 0 {
		cfg.GitHubTokenCmd = argv
		cfg.TokenCmdFromFlag = true
		cfg.GitHubTokenFile = ""
		cfg.GitHubApp = "" // a typed token source beats the config's app
	}
}

var errNoToken = errors.New("no GitHub token configured (set " + ghguard.DefaultTokenEnv + ", githubTokenFile, githubTokenCmd or githubApp); a deploy key cannot call the API, so the private-only check needs one")

// guardRemote is the check run by init before anything is cloned or pushed.
// It fails closed, including when no token is available.
func guardRemote(cfg config.Config) error {
	if !cfg.PrivateOnly {
		return nil
	}
	if err := validateRemoteOffline(cfg); err != nil {
		return err
	}
	c, err := guardClient(cfg)
	if err != nil {
		return err
	}
	if c == nil {
		return noTokenFor(cfg)
	}
	return c.CheckRemote(cfg.RemoteURL)
}

// daemonGuard is the private-only check at daemon start. The API must say
// private: with no token source, or a source that gives no token, the check
// fails and the repo is held, as for a repo that is not private.
func daemonGuard(cfg config.Config, logf func(format string, args ...any)) error {
	_, err := privateCheck(cfg, logf)
	return err
}

// releaseCheck is the only check that may release a held repo (awaitPrivate):
// it passes only when the GitHub API was asked and said private. A check that
// was skipped for want of a token source (none configured, or config.json no
// longer trusted so its sources are dropped) never releases a held repo.
func releaseCheck(cfg config.Config, logf func(format string, args ...any)) error {
	if !cfg.ForDaemon().PrivateOnly {
		// Decision: switching privateOnly off does not lift a hold; release
		// is a deliberate manual step.
		return heldEarlierError(cfg.SyncDir)
	}
	asked, err := privateCheck(cfg, logf)
	if err != nil {
		return err
	}
	if !asked {
		return errNotAPIVerified
	}
	return nil
}

// errHeldEarlier: a repo held when the daemon last stopped, whose config no
// longer asks for the private-only check. awaitPrivate shows this message as
// is, so it starts with the real reason.
var errHeldEarlier = errors.New("held from an earlier run")

func heldEarlierError(syncDir string) error {
	return fmt.Errorf("%w: privateOnly is off now, which does not lift a private-only hold; to release it, stop the service (claude-memsync stop, which runs launchctl on macOS and systemctl --user on Linux), delete %s, then claude-memsync start", errHeldEarlier, loopFailedPath(syncDir))
}

// noTokenError is errNoToken with a message fitted to the config: when
// recheckTokenCmd is false the daemon never runs githubTokenCmd, so the
// message names only the sources it can use, and mentions the command only
// when one is configured.
type noTokenError struct{ msg string }

func (e noTokenError) Error() string        { return e.msg }
func (e noTokenError) Is(target error) bool { return target == errNoToken }

// ignoredTokenError is the no-token error for a config whose token keys were
// dropped because config.json is not trusted (owner, mode or tracked by git):
// setting them again in the same file would change nothing, so the message
// says they were ignored and why. It is built from the sanitized config, and
// is nil when no token key was dropped.
func ignoredTokenError(cfg config.Config) error {
	cfg = sanitizeCfg(cfg)
	if cfg.TokenCmdFromFlag {
		return nil // the user's own --token-cmd failed: config.json is not the cause
	}
	cmdRuns := cfg.RecheckTokenCmd == nil || *cfg.RecheckTokenCmd
	var keys []string
	for _, k := range cfg.IgnoredKeys {
		// A dropped token command is worth restoring only if the daemon would run it.
		if (k == "githubTokenCmd" && cmdRuns) || k == "githubTokenFile" || k == "githubApp" {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	return noTokenError{"no GitHub token the daemon can use: " + strings.Join(keys, ", ") + " in config.json were ignored because config.json is not trusted (" + cfg.IgnoredWhy + "); fix that, pass the value as a flag, or set a token in the service's environment (githubTokenEnv, default " + ghguard.DefaultTokenEnv + "), then restart the service"}
}

// noTokenFor is errNoToken, or the message of ignoredTokenError when config.json
// was not trusted.
func noTokenFor(cfg config.Config) error {
	if err := ignoredTokenError(cfg); err != nil {
		return err
	}
	return errNoToken
}

const noTokenSources = "set githubApp (a check App), githubTokenFile, or a token in the service's environment (githubTokenEnv, default MEMSYNC_GITHUB_TOKEN), then restart the service"

func noTokenCmdOff(hasCmd bool) error {
	if hasCmd {
		return noTokenError{"no GitHub token the daemon can use: recheckTokenCmd is false, so the configured token command is not run here; " + noTokenSources}
	}
	return noTokenError{"no GitHub token the daemon can use: " + noTokenSources}
}

var errNotAPIVerified = errors.New("no GitHub token source the daemon can use, so the repo cannot be verified private; a held repo stays held")

// privateCheck runs the private-only check and reports whether the API was
// asked (false with a nil error only when privateOnly is off).
func privateCheck(cfg config.Config, logf func(format string, args ...any)) (bool, error) {
	cfg = sanitizeCfg(cfg)
	hasCmd := len(cfg.GitHubTokenCmd) > 0
	cfg = cfg.ForDaemon()
	if !cfg.PrivateOnly {
		return false, nil
	}
	if err := validateRemoteOffline(cfg); err != nil {
		return false, err
	}
	if err := checkPushURL(cfg, cfg.SyncDir); err != nil {
		return false, err
	}
	c, err := guardClient(cfg)
	if err != nil {
		return false, err
	}
	if c == nil {
		if tokenSourceConfigured(cfg) {
			return false, errSourceGaveNoToken
		}
		if err := ignoredTokenError(cfg); err != nil {
			return false, err
		}
		if cfg.RecheckTokenCmd != nil && !*cfg.RecheckTokenCmd {
			return false, noTokenCmdOff(hasCmd)
		}
		return false, errNoToken // privateOnly needs a check the daemon can run
	}
	return true, c.CheckRemote(cfg.RemoteURL)
}

// errSourceGaveNoToken: a token source is configured but gave no token (a failing
// command, an empty file, an unset named variable). That is an unverified
// check, never "no token configured".
var errSourceGaveNoToken = errors.New("the configured GitHub token source gave no token, so the repo cannot be verified private")

// tokenSourceConfigured says whether cfg names a token source the daemon may
// use, after the same filtering guardClient applies.
func tokenSourceConfigured(cfg config.Config) bool {
	cfg = sanitizeCfg(cfg.ForDaemon())
	return cfg.GitHubApp != "" || cfg.GitHubTokenFile != "" || len(cfg.GitHubTokenCmd) > 0 || cfg.GitHubTokenEnv != ""
}

func orgFor(cfg config.Config, flagOrg string) (string, error) {
	if flagOrg != "" {
		return flagOrg, nil
	}
	if cfg.GitHubOrg != "" {
		return cfg.GitHubOrg, nil
	}
	if cfg.RemoteURL != "" {
		if o, _, err := ghguard.ParseRemote(cfg.RemoteURL); err == nil {
			return o, nil
		}
	}
	return "", errors.New("no org: pass --org")
}

// doctorRun lists the org's repos and the repos this host joined. It prints
// repo names only and returns non-zero if any problem is found.
func doctorRun(cfg config.Config, org string, out, errw io.Writer) int {
	var joined []string
	if cfg.RemoteURL != "" {
		joined = append(joined, cfg.RemoteURL)
	}
	return doctorRunJoined(cfg, org, joined, out, errw)
}

// doctorRunJoined is doctorRun over an explicit list of joined remotes: with
// several routed repos, every one of them is checked, not only cfg's.
func doctorRunJoined(cfg config.Config, org string, joined []string, out, errw io.Writer) int {
	c, err := guardClient(cfg)
	if err != nil {
		fmt.Fprintln(errw, "doctor:", err)
		return 1
	}
	if c == nil {
		fmt.Fprintln(errw, "doctor:", noTokenFor(cfg))
		return 1
	}
	org, err = orgFor(cfg, org)
	if err != nil {
		fmt.Fprintln(errw, "doctor:", err)
		return 2
	}
	bad, err := c.Doctor(org, joined)
	if err != nil {
		fmt.Fprintln(errw, "doctor:", err)
		return 1
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		for _, n := range bad {
			fmt.Fprintf(errw, "NOT PRIVATE OR NOT ALLOWED: %s\n", n)
		}
		return 1
	}
	fmt.Fprintf(out, "ok: every mem-* repo in %s is private\n", org)
	return 0
}

// loadCfgOptional reads the config at path (the default path when empty). A
// file that does not exist gives the defaults; any other failure, a mode or
// owner the private rule refuses included, is returned as it is so the caller
// shows it: checking a default config instead would hide the problem.
func loadCfgOptional(path string) (config.Config, error) {
	if path == "" {
		path = defaultConfigPath()
	}
	c, err := loadConfig(path)
	switch {
	case err == nil:
		return c, nil
	case errors.Is(err, fs.ErrNotExist):
		return config.Defaults(), nil
	}
	return config.Config{}, err
}

// loadExisting reads a config this host may already have. exists is false only
// when there is no file; every other failure is an error, so a caller that
// rewrites or relies on the file never falls back to defaults silently.
func loadExisting(path string) (cfg config.Config, exists bool, err error) {
	cfg, err = config.Load(path)
	switch {
	case err == nil:
		return cfg, true, nil
	case errors.Is(err, fs.ErrNotExist):
		return config.Config{}, false, nil
	}
	return config.Config{}, false, err
}

// runDoctor handles `claude-memsync doctor`.
func runDoctor(args []string) int { return doctorCmd(os.Stdout, os.Stderr, args) }

func doctorCmd(stdout, stderr io.Writer, args []string) int {
	unitBad := false
	code := doctorCmdInner(stdout, stderr, args, &unitBad)
	if unitBad && code == 0 {
		return 1
	}
	return code
}

func doctorCmdInner(stdout, stderr io.Writer, args []string, unitBad *bool) int {
	flags := flag.NewFlagSet("doctor", flag.ContinueOnError)
	flags.SetOutput(stderr)
	org := flags.String("org", "", "GitHub org to check (default: config githubOrg, else owner of the remote)")
	cfgPath := flags.String("config", "", "path to config.json")
	tokenFile := flags.String("token-file", "", "file holding a GitHub token for this run (as for init; or set MEMSYNC_GITHUB_TOKEN); not saved")
	ghApp := flags.String("github-app", "", "apps.json entry to mint the GitHub token from, for this run; not saved")
	tokenCmd := flags.String("token-cmd", "", "command (shell-style quotes, no shell) printing a GitHub token, e.g. \"gh auth token\"; run at call time, never saved")
	routes := flags.String("routes", "", "path to routes.json: check every repo it routes (default: as for run, unless --config is given)")
	timer := flags.Bool("install-timer", false, "write a daily user timer (systemd) or launchd agent for doctor; does not enable it")
	unitDir := flags.String("unit-dir", "", "with --install-timer: directory to write units into")
	unattended := flags.Bool("unattended", false, "run without a person at the keyboard (the timer sets this): token commands keep the short timeout and print no prompt text")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *unattended {
		secretcmd.SetDaemon(true)
	}
	cfg, err := loadCfgOptional(*cfgPath)
	if err != nil {
		fmt.Fprintln(stderr, "doctor:", err)
		return 2
	}
	if *tokenFile != "" {
		if abs, err := filepath.Abs(*tokenFile); err == nil {
			*tokenFile = abs // a timer unit must not depend on the working directory
		}
	}
	tokenFlags{File: *tokenFile, Cmd: *tokenCmd, App: *ghApp}.apply(&cfg)
	if w := unitTargetWarning(); w != "" && !*timer {
		fmt.Fprintln(stdout, w)
	}
	if !*timer {
		*unitBad = !reportUnitVersion(stderr, unitVersionCheck())
	}
	if *timer {
		o, err := orgFor(cfg, *org)
		if err != nil {
			fmt.Fprintln(stderr, "doctor:", err)
			return 2
		}
		exe, err := os.Executable()
		if err != nil {
			fmt.Fprintln(stderr, "doctor:", err)
			return 1
		}
		cp := *cfgPath
		if cp == "" {
			cp = defaultConfigPath()
		}
		if abs, err := filepath.Abs(cp); err == nil {
			cp = abs
		}
		tf := cfg.GitHubTokenFile
		if tf == "" && (cfg.GitHubApp != "" || len(cfg.GitHubTokenCmd) > 0) {
			tf = "(configured)" // presence check only; a timer has no environment but can run a command
		}
		return installTimerRun(runtime.GOOS, exe, o, cp, tf, *unitDir, stdout, stderr)
	}
	if *cfgPath == "" {
		if path, ok, err := resolveRoutesPath(*routes); err != nil {
			fmt.Fprintln(stderr, "doctor:", err)
			return 1
		} else if ok {
			set, err := loadRouted(path)
			if err != nil {
				fmt.Fprintln(stderr, "doctor:", err)
				return 1
			}
			if *tokenFile != "" || *tokenCmd != "" || *ghApp != "" {
				for n, c := range set.Cfgs {
					tokenFlags{File: *tokenFile, Cmd: *tokenCmd, App: *ghApp}.apply(&c)
					set.Cfgs[n] = c
				}
			}
			return doctorWithHosts(routedDoctor(set, *org, stdout, stderr), repoSel{Routes: *routes}, tokenFlags{File: *tokenFile, Cmd: *tokenCmd, App: *ghApp}, *org, stdout, stderr)
		}
	}
	return doctorWithHosts(doctorRun(cfg, *org, stdout, stderr), repoSel{Config: *cfgPath}, tokenFlags{File: *tokenFile, Cmd: *tokenCmd, App: *ghApp}, *org, stdout, stderr)
}

// tokenFlags are the one-run token sources typed on a command line:
// --token-file, --token-cmd and --github-app. None is saved.
type tokenFlags struct{ File, Cmd, App string }

// apply sets them on cfg, marked as flags so they are always honoured.
//
// An explicit flag wins over everything the config names: the config's other
// token sources are cleared, so a host whose config.json names the
// Metadata-only check app can still act with the token the operator passes.
func (tf tokenFlags) apply(cfg *config.Config) {
	if tf.File != "" || tf.Cmd != "" || tf.App != "" {
		cfg.GitHubApp, cfg.GitHubTokenFile, cfg.GitHubTokenCmd = "", "", nil
	}
	if tf.File != "" {
		cfg.GitHubTokenFile = tf.File
		cfg.MarkFlag("githubTokenFile")
	}
	applyTokenCmdFlag(cfg, tf.Cmd)
	if tf.App != "" {
		cfg.GitHubApp = tf.App
		cfg.MarkFlag("githubApp")
	}
}

// doctorWithHosts adds the host lifecycle lines to a doctor run that passed: a
// one-line summary of stale and expired hosts, and the check-key capacity
// warning. Both are silent when there is nothing to say. A check that cannot
// be made (the token cannot read deploy keys) is noted on stderr and never
// changes the exit code.
func doctorWithHosts(code int, sel repoSel, tf tokenFlags, org string, stdout, stderr io.Writer) int {
	if code != 0 {
		return code
	}
	hc, err := loadHostCtx(sel)
	if err != nil {
		return code
	}
	tf.apply(&hc.cfg)
	o, err := hc.orgName(org)
	if err != nil {
		return code
	}
	c, err := hc.client()
	if err != nil {
		return code
	}
	rep, err := hc.buildReport(c, o, hosts.DefaultStaleDays, hc.cfg.CheckKeyWarn)
	if err != nil {
		fmt.Fprintln(stderr, "doctor: hosts not checked:", err)
		return code
	}
	if s := rep.Summary(); s != "" {
		fmt.Fprintln(stdout, s)
	}
	for _, w := range rep.Warnings() {
		fmt.Fprintln(stdout, "warning:", w)
	}
	return code
}

// installTimerRun writes the generated unit files. It never enables or starts
// anything; it prints the command for the user to run.
func installTimerRun(goos, exe, org, cfgPath, tokenFile, dir string, out, errw io.Writer) int {
	if tokenFile == "" {
		fmt.Fprintln(errw, "doctor: the timer runs without your environment, so it needs githubTokenFile, githubTokenCmd or githubApp set in config.json; refusing to install")
		return 1
	}
	home, _ := os.UserHomeDir()
	if dir == "" {
		switch goos {
		case "linux":
			dir = filepath.Join(home, ".config", "systemd", "user")
		case "darwin":
			dir = filepath.Join(home, "Library", "LaunchAgents")
		default:
			fmt.Fprintln(errw, "doctor: --install-timer supports linux and darwin only")
			return 1
		}
	}
	units, err := ghguard.TimerUnits(goos, exe, org, home, cfgPath)
	if err != nil {
		fmt.Fprintln(errw, "doctor:", err)
		return 1
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		fmt.Fprintln(errw, "doctor:", err)
		return 1
	}
	for name, text := range units {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0644); err != nil {
			fmt.Fprintln(errw, "doctor:", err)
			return 1
		}
		fmt.Fprintln(out, "wrote", filepath.Join(dir, name))
	}
	if goos == "linux" {
		fmt.Fprintln(out, "enable with: systemctl --user daemon-reload && systemctl --user enable --now claude-memsync-doctor.timer")
	} else {
		fmt.Fprintln(out, "enable with: launchctl load "+filepath.Join(dir, "claude-memsync-doctor.plist"))
	}
	return 0
}

// repoCreateRun creates a private mem-* repo and verifies it by reading it back.
func repoCreateRun(cfg config.Config, org, name string, out, errw io.Writer) int {
	if err := ghguard.ValidName(name); err != nil {
		fmt.Fprintln(errw, "repo create:", err)
		return 1
	}
	c, err := guardClient(cfg)
	if err != nil {
		fmt.Fprintln(errw, "repo create:", err)
		return 1
	}
	if c == nil {
		fmt.Fprintln(errw, "repo create:", noTokenFor(cfg))
		return 1
	}
	org, err = orgFor(cfg, org)
	if err != nil {
		fmt.Fprintln(errw, "repo create:", err)
		return 2
	}
	if err := c.CreateRepo(org, name); err != nil {
		fmt.Fprintln(errw, "repo create:", err)
		return 1
	}
	fmt.Fprintf(out, "created %s/%s and verified it is private\n", org, name)
	return 0
}

// runRepo handles `claude-memsync repo <create> ...`.
func runRepo(args []string) int {
	if len(args) < 1 || args[0] != "create" {
		fmt.Fprintln(os.Stderr, "usage: claude-memsync repo create [--org <org>] [--config <path>] [--token-cmd \"<cmd>\"] <name>")
		return 2
	}
	flags := flag.NewFlagSet("repo create", flag.ContinueOnError)
	org := flags.String("org", "", "GitHub org to create the repo in")
	cfgPath := flags.String("config", "", "path to config.json")
	tokenCmd := flags.String("token-cmd", "", "command (shell-style quotes, no shell) printing a GitHub token, e.g. \"gh auth token\"; never saved")
	if err := flags.Parse(args[1:]); err != nil {
		return 2
	}
	if flags.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: claude-memsync repo create [--org <org>] [--config <path>] [--token-cmd \"<cmd>\"] <name>")
		return 2
	}
	cfg, err := loadCfgOptional(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "repo create:", err)
		return 2
	}
	applyTokenCmdFlag(&cfg, *tokenCmd)
	return repoCreateRun(cfg, *org, flags.Arg(0), os.Stdout, os.Stderr)
}

// pushWatch returns the loop's PushAllowed hook, or nil when private-only is
// off. With a client it re-checks against the API (ghguard.Watch); with a
// configured source that gives no token it blocks until the source works and
// the API says private; with no source configured it runs the local checks only.
func pushWatch(cfg config.Config, logf func(string, ...any)) func() bool {
	cfg = cfg.ForDaemon()
	if !cfg.PrivateOnly {
		return nil
	}
	pre := func() error {
		if err := checkSSHOverride(cfg); err != nil {
			return err
		}
		return checkPushURL(cfg, cfg.SyncDir)
	}
	c, err := guardClient(cfg)
	owner, name, perr := ghguard.ParseRemote(cfg.RemoteURL)
	watch := func(c *ghguard.Client) func() bool {
		w := &ghguard.Watch{C: c, Owner: owner, Name: name, Precheck: pre,
			MaxFailures: cfg.RecheckMaxFailures, MaxAge: time.Duration(cfg.RecheckMaxAgeHours) * time.Hour,
			StateDir: filepath.Join(cfg.SyncDir, ".state"), Logf: logf}
		return w.Allowed
	}
	if (err != nil || c == nil) && perr == nil && tokenSourceConfigured(cfg) {
		// A configured source that gives no token now: block pushes (no
		// falling back to the local checks alone) until it does, then
		// re-check against the API as usual.
		var mu sync.Mutex
		var allowed func() bool
		logged := false
		return func() bool {
			mu.Lock()
			if allowed == nil {
				c, err := guardClient(cfg)
				if err == nil && c == nil {
					err = errSourceGaveNoToken
				}
				if err == nil {
					// Hand over only after the API accepts the token and
					// says private, not merely once the source gives one.
					err = c.CheckRemote(cfg.RemoteURL)
				}
				if err != nil {
					if !logged {
						logged = true
						logf("pushing stopped: %v", err)
					}
					mu.Unlock()
					return false
				}
				if logged {
					logf("the GitHub token source works again; repo verified private")
				}
				allowed = watch(c)
			}
			mu.Unlock()
			return allowed()
		}
	}
	if err != nil || c == nil || perr != nil {
		// No token: nothing to re-check against the API, but the local
		// checks still run before every push.
		var mu sync.Mutex
		bad := false
		return func() bool {
			e := pre()
			mu.Lock()
			defer mu.Unlock()
			if e != nil && !bad {
				logf("pushing stopped: %v", e)
			} else if e == nil && bad {
				logf("push target check passes again")
			}
			bad = e != nil
			return e == nil
		}
	}
	return watch(c)
}

// visibilityLine is the status line for a repo that stopped being private or
// now belongs to another owner.
func visibilityLine(cfg config.Config) string {
	if !cfg.PrivateOnly {
		return ""
	}
	s := ghguard.ReadState(filepath.Join(cfg.SyncDir, ".state"))
	if rest, ok := strings.CutPrefix(s, "held since "); ok {
		since, _, _ := strings.Cut(rest, "Z:") // the RFC 3339 time ends in Z
		since += "Z"
		return "pushing stopped: held: repo now belongs to another owner, since " + since + "; commits stay local"
	}
	if strings.HasPrefix(s, "not private") || strings.HasPrefix(s, "unverifiable") {
		return "pushing stopped: repo " + s + "; commits stay local"
	}
	return ""
}

// routedDoctor runs doctor over every routed repo with that repo's own org (or
// --org) and its own API settings, so repos spanning orgs are each listed in
// their own org. Repos sharing an org and API are grouped into one run.
func routedDoctor(set *routedSet, flagOrg string, out, errw io.Writer) int {
	type group struct {
		cfg    config.Config
		org    string
		joined []string
	}
	var order []string
	groups := map[string]*group{}
	for _, name := range set.names() {
		cfg := set.Cfgs[name]
		org, err := orgFor(cfg, flagOrg)
		if err != nil {
			fmt.Fprintf(errw, "doctor: repo %q: %v\n", name, err)
			return 2
		}
		key := strings.ToLower(org) + "|" + cfg.GitHubAPIURL + "|" + cfg.GitHubHost
		g := groups[key]
		if g == nil {
			g = &group{cfg: cfg, org: org}
			groups[key] = g
			order = append(order, key)
		}
		if cfg.RemoteURL != "" {
			g.joined = append(g.joined, cfg.RemoteURL)
		}
	}
	code := 0
	for _, k := range order {
		g := groups[k]
		if c := doctorRunJoined(g.cfg, g.org, g.joined, out, errw); c > code {
			code = c
		}
	}
	return code
}
