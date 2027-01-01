package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MarimerLLC/claude-utils/internal/config"
	"github.com/MarimerLLC/claude-utils/internal/foreign"
	"github.com/MarimerLLC/claude-utils/internal/lock"
	"github.com/MarimerLLC/claude-utils/internal/proc"
	"github.com/MarimerLLC/claude-utils/internal/route"
	"github.com/MarimerLLC/claude-utils/internal/secretcmd"
	syncpkg "github.com/MarimerLLC/claude-utils/internal/sync"
)

// singleRepoName labels the repo of a host without a routes file.
const singleRepoName = "memory"

// defaultSyncTimeout is the longest a whole run takes unless --timeout says
// otherwise.
const defaultSyncTimeout = 10 * time.Minute

// syncGrace is how long the repo being synced may still take after a first
// signal; a variable so a test can shorten it.
var syncGrace = 60 * time.Second

var (
	errSyncLocked  = errors.New("the claude-memsync service or another sync has this repo and syncs it by itself")
	errSyncForeign = errors.New("a foreign writer is active: nothing is mirrored, committed or pushed for this repo until it is cleaned up")
	errSyncPaused  = errors.New("paused since a foreign writer was seen: clean up the copies it left, check that the writer is off, then add --ignore-foreign-writers to this command one time")
)

// syncPlan is what `sync --once` acts on.
type syncPlan struct {
	set        *routedSet // nil: a single repo without a routes file
	configPath string     // that repo's config.json
	routes     string     // the routes file, when set is not nil
	names      []string
	cfgs       map[string]config.Config
}

// runSync implements `claude-memsync sync --once`: one pull and push of every
// repo in the foreground, for a host without the service or for a timer.
func runSync(args []string) int {
	flags := flag.NewFlagSet("sync", flag.ContinueOnError)
	once := flags.Bool("once", false, "pull and push one time, then exit (required)")
	repo := flags.String("repo", "", "sync only this repo of routes.json (default: every repo this host has)")
	cfgPath := flags.String("config", "", "path to config.json of the one repo to sync")
	routes := flags.String("routes", "", "path to routes.json (default: $"+routesEnv+", then ~/.config/claude-memsync/routes.json if it exists)")
	timeout := flags.Duration("timeout", defaultSyncTimeout, "longest the whole run may take, such as 90s or 30m (0: no limit)")
	var opts guardOpts
	flags.BoolVar(&opts.IgnoreForeign, "ignore-foreign-writers", false, "sync although a foreignWriters entry is active or cannot be checked, and end a pause (logged); with a routes file, or for a paused repo, an active writer still holds it")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	repoGiven := false
	flags.Visit(func(f *flag.Flag) { repoGiven = repoGiven || f.Name == "repo" })
	switch {
	case flags.NArg() > 0:
		fmt.Fprintf(os.Stderr, "sync: unexpected argument %q\n", flags.Arg(0))
		return 2
	case !*once:
		fmt.Fprintln(os.Stderr, "sync: give --once; `claude-memsync run` or the installed service is what syncs all the time")
		return 2
	case repoGiven && *repo == "":
		// An unset variable in a script must not mean every repo.
		fmt.Fprintln(os.Stderr, "sync: --repo is empty; name a repo or leave the flag out")
		return 2
	case *repo != "" && *cfgPath != "":
		fmt.Fprintln(os.Stderr, "sync: --repo and --config both name a repo; give one")
		return 2
	case *timeout < 0:
		fmt.Fprintln(os.Stderr, "sync: --timeout must not be negative")
		return 2
	}
	plan, code, err := planSync(repoSel{Repo: *repo, Config: *cfgPath, Routes: *routes})
	if err != nil {
		fmt.Fprintln(os.Stderr, "sync:", err)
		return code
	}
	return plan.run(opts, *timeout)
}

// planSync picks the repos. On an error code is the exit status: 2 for a repo
// named wrongly, 1 for something that cannot be loaded.
func planSync(sel repoSel) (p *syncPlan, code int, err error) {
	path, routed, err := resolveRoutesPath(sel.Routes)
	if err != nil {
		return nil, 1, err
	}
	if !routed {
		if sel.Repo != "" {
			return nil, 2, errors.New("--repo needs a routes file (see --routes)")
		}
		cp := sel.Config
		if cp == "" {
			cp = defaultConfigPath()
		}
		cfg, err := loadConfig(cp)
		if err != nil {
			return nil, 1, fmt.Errorf("load config %s: %w", cp, err)
		}
		if err := legacyGuard(cfg); err != nil {
			return nil, 1, err
		}
		return &syncPlan{configPath: cp, names: []string{singleRepoName}, cfgs: map[string]config.Config{singleRepoName: cfg}}, 0, nil
	}
	set, err := loadRouted(path)
	if err != nil {
		return nil, 1, err
	}
	if len(set.Cfgs) == 0 {
		return nil, 1, fmt.Errorf("%s: this host has none of the repos", path)
	}
	p = &syncPlan{set: set, routes: path, names: set.names(), cfgs: set.Cfgs}
	if sel.Repo == "" && sel.Config == "" {
		return p, 0, nil
	}
	_, name, err := resolveRepo(sel, false)
	if err != nil {
		if sel.Repo != "" {
			return nil, 2, err
		}
		return nil, 1, err
	}
	if _, ok := set.Cfgs[name]; !ok {
		// Syncing it on its own would mirror other repos' folders into it.
		return nil, 1, fmt.Errorf("%s is not the config of a repo in %s", sel.Config, path)
	}
	p.names = []string{name}
	return p, 0, nil
}

// run takes the locks, does what a service start does for the repos it got, and
// syncs them one after the other. It prints one line per repo on stdout.
func (p *syncPlan) run(opts guardOpts, limit time.Duration) int {
	secretcmd.SetDaemon(true) // a timer has nobody to answer a key command
	defer secretcmd.SetDaemon(false)
	// Every git child leads a group of its own: the terminal's Ctrl-C does not
	// reach it, and KillAll takes its own children (hooks, helpers) with it.
	// Such a group cannot read the terminal, so git must not ask there.
	gen := proc.GroupGen()
	defer proc.ReleaseGen(gen)
	defer noTerminalPrompt()()
	halt, stop := watchSyncStop(limit)
	defer stop()

	// The locks come first, so nothing is written or cleared while a service
	// runs. They are never waited for.
	failed := map[string]error{}
	held := map[string]config.Config{}
	for _, name := range p.names {
		l, err := lock.Acquire(p.cfgs[name].SyncDir)
		switch {
		case errors.Is(err, lock.ErrHeld):
			failed[name] = errSyncLocked
		case err != nil:
			failed[name] = err
		default:
			defer l.Release()
			held[name] = p.cfgs[name]
		}
	}
	defer proc.KillAll() // before the locks are given back: nothing of this run works on

	var guard *routedSet
	var loops map[string]*syncpkg.Loop
	if len(held) > 0 {
		guard, loops = p.start(opts, halt, held, failed)
	}

	code := 0
	for _, name := range p.names {
		err := failed[name]
		if cut := halt.cut(); cut != nil {
			err = cut
		}
		if err == nil && halt.signalled() {
			err = errInterrupted
		}
		if err == nil && guard != nil {
			guard.recheckForeign()
			if guard.held(name) {
				err = errSyncForeign
			}
		}
		if err == nil {
			err = p.lateRouting()
		}
		if err == nil {
			err = loops[name].Once(context.Background())
			// Why it was cut short, or what it could not have known before.
			if late := p.lateRouting(); late != nil {
				err = late
			}
			if cut := halt.cut(); cut != nil {
				err = cut
			}
		}
		if err == nil {
			fmt.Fprintf(os.Stdout, "%s: synced\n", name)
			continue
		}
		code = 1
		log.Printf("sync: [%s] failed: %v", name, err)
		fmt.Fprintf(os.Stdout, "%s: failed: %s\n", name, strings.SplitN(err.Error(), "\n", 2)[0])
	}
	return code
}

// lateRouting fails the run's repos once git or ssh ran out of time in routing.
// A pull would move the mirror of the skipped folder on, and the next run would
// take the old Claude copy for the newer one. So every folder is looked up
// before the first repo, and a lookup that is late after that holds the repo
// (see Loop.Hold in start).
func (p *syncPlan) lateRouting() error {
	if p.set == nil {
		return nil
	}
	if n := p.set.Router.Timeouts(); n > 0 {
		return fmt.Errorf("routing: git or ssh ran out of time for %d folder(s); not synced, so that no pull overtakes a skipped folder", n)
	}
	return nil
}

// noTerminalPrompt sets GIT_TERMINAL_PROMPT=0 for the run's children and
// returns the function that puts the old value back.
func noTerminalPrompt() (restore func()) {
	const key = "GIT_TERMINAL_PROMPT"
	old, had := os.LookupEnv(key)
	_ = os.Setenv(key, "0")
	return func() {
		if had {
			_ = os.Setenv(key, old)
			return
		}
		_ = os.Unsetenv(key)
	}
}

// writers is the foreign writers that bear on a repo.
func (p *syncPlan) writers(name string) []foreign.Writer {
	if p.set == nil {
		return p.cfgs[name].ForeignWriters
	}
	return p.set.writersFor(name)
}

// start is the checks of a service start, for the repos whose lock is held and
// no others. A repo that may not sync goes into failed; every other one gets a
// loop. guard, for a routed host, is the set of the held repos.
func (p *syncPlan) start(opts guardOpts, halt *syncStop, held map[string]config.Config, failed map[string]error) (guard *routedSet, loops map[string]*syncpkg.Loop) {
	loops = map[string]*syncpkg.Loop{}
	// A pause outlasts the writer, and a run of a timer is not the cleanup that
	// ends it: the flag, a person's word, does, and on a routed host a service
	// restart. A single repo has no hold to fall back on, so there the flag is
	// refused while the writer is still found.
	for name, cfg := range held {
		if !fileExists(foreignHeldPath(cfg.SyncDir)) {
			continue
		}
		switch {
		case !opts.IgnoreForeign:
			failed[name] = errSyncPaused
		case p.set == nil && len(foreign.Check(p.writers(name), foreignEnv())) > 0:
			failed[name] = errSyncForeign
		default:
			continue
		}
		delete(held, name)
	}
	if len(held) == 0 {
		return nil, loops
	}
	if p.set != nil {
		p.set.Router.Writable()
	}
	isHeld := func(dir string) bool {
		for _, c := range held {
			if c.SyncDir == dir {
				return true
			}
		}
		return false
	}
	if err := startGuardFor(p.configPath, p.routes, p.set != nil, opts, isHeld); err != nil {
		for name, cfg := range held {
			failed[name] = err
			if active := foreign.Check(p.writers(name), foreignEnv()); len(active) > 0 {
				markForeignHeld(cfg.SyncDir, active[0])
			}
		}
		return nil, loops
	}
	for _, name := range p.names {
		cfg, ok := held[name]
		if !ok {
			continue
		}
		if err := refreshEncryption(cfg); err != nil {
			failed[name] = fmt.Errorf("refresh encryption settings: %w", err)
			continue
		}
		// Nothing here stays to retry, but the hold is recorded as the service
		// records it: switching privateOnly off must not lift it. A check that
		// the run itself cut short says nothing about the repo.
		if err := startCheck(cfg); err != nil {
			failed[name] = fmt.Errorf("private-only check: %w", err)
			if halt.cut() == nil && !halt.signalled() {
				keepHold(cfg.SyncDir, err)
			}
			continue
		}
		clearHeld(cfg.SyncDir)
		loop := &syncpkg.Loop{Cfg: cfg, PushAllowed: pushWatch(cfg, log.Printf)}
		if p.set != nil {
			loop.Name, loop.Owns = name, p.set.Router.Owns(name)
		}
		loops[name] = loop
	}
	if p.set == nil {
		for name, cfg := range held {
			if len(foreign.Check(p.writers(name), foreignEnv())) == 0 {
				_ = os.Remove(foreignHeldPath(cfg.SyncDir)) // only there with the flag
			}
		}
		return nil, loops
	}

	// recheckForeign clears and writes a marker in every repo of its set, so it
	// gets a set of the held repos only.
	p.set.fmu.Lock()
	guard = &routedSet{Path: p.set.Path, File: p.set.File, Router: p.set.Router, Cfgs: held, fglobal: p.set.fglobal}
	p.set.fmu.Unlock()
	guard.recheckForeign()
	for name, loop := range loops {
		loop.Hold = func() bool { return guard.held(name) || p.lateRouting() != nil }
	}
	// The expiries are written into the registry, so only while we hold it.
	if p.set.File.Registry != "" {
		dir := route.ExpandHome(p.set.File.Registry)
		for _, c := range held {
			if sameDir(c.SyncDir, dir) {
				p.set.publishExpiries()
				break
			}
		}
	}
	if primary, ok := p.set.Primary(); ok {
		// Unlike the service this waits for every answer (see lateRouting); each
		// git and ssh has its own time limit.
		warm := make(chan struct{})
		go func() {
			defer close(warm)
			p.set.Router.Warm(claudeFolders(primary.ClaudeProjectsDir))
		}()
		select {
		case <-warm:
		case <-halt.ending: // no repo is started any more
		}
	}
	return guard, loops
}

// keepHold records a failed private-only check. A repo already held keeps its
// record, and with it the time the hold began.
func keepHold(syncDir string, err error) {
	if b, rerr := os.ReadFile(loopFailedPath(syncDir)); rerr == nil && isHeldRecord(b) {
		return
	}
	writeHeld(syncDir, time.Now().UTC().Format(time.RFC3339), heldReason(err))
}

// syncStop ends a run early: after a signal, or when its time is over.
type syncStop struct {
	seen   atomic.Bool
	why    atomic.Pointer[error] // why git was killed, set before it is
	ending chan struct{}         // closed at the first signal, or when git is killed
}

// signalled reports a first signal: no further repo is started.
func (s *syncStop) signalled() bool { return s.seen.Load() }

// cut is why git was killed, or nil while the run may go on.
func (s *syncStop) cut() error {
	if why := s.why.Load(); why != nil {
		return *why
	}
	return nil
}

// watchSyncStop takes over SIGINT and SIGTERM and runs the clocks. The first
// signal lets the repo being synced finish, for syncGrace at most; the second
// kills git and exits. After limit (0: none) git is killed too.
func watchSyncStop(limit time.Duration) (s *syncStop, stop func()) {
	sigs, stopSigs := notifySignals()
	syncOwnsSignals.Store(true)
	s = &syncStop{ending: make(chan struct{})}
	end := sync.OnceFunc(func() { close(s.ending) })
	grace := syncGrace
	var over <-chan time.Time
	var timer *time.Timer
	if limit > 0 {
		timer = time.NewTimer(limit)
		over = timer.C
	}
	done, finished := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		var late <-chan time.Time
		kill := func(why error) {
			s.why.CompareAndSwap(nil, &why)
			proc.KillAll()
			end()
		}
		for {
			select {
			case <-sigs:
				if !s.seen.Swap(true) {
					log.Printf("sync: interrupted: finishing this repo, %s at most (press again to stop now)", grace)
					late = time.After(grace)
					end()
					continue
				}
				proc.KillAll()
				exitFn(130)
				return
			case <-late:
				kill(errInterrupted)
			case <-over:
				kill(fmt.Errorf("the run is over its time limit of %s (--timeout)", limit))
			case <-done:
				return
			}
		}
	}()
	return s, func() {
		close(done)
		<-finished
		if timer != nil {
			timer.Stop()
		}
		syncOwnsSignals.Store(false)
		stopSigs()
	}
}
