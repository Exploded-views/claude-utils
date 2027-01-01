package sync

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/MarimerLLC/claude-utils/internal/agecrypt"
	"github.com/MarimerLLC/claude-utils/internal/config"
	"github.com/MarimerLLC/claude-utils/internal/distill"
	"github.com/MarimerLLC/claude-utils/internal/gitwt"
)

// Loop is the long-running daemon body. It watches the Claude memory tree,
// mirrors file changes into the sync work-tree, and runs git commit/pull/push
// cycles on a debounce.
type Loop struct {
	Cfg      config.Config
	Branch   string
	Hostname string
	OnFlush  func(localChanges bool, err error) // optional, for tests/observability

	// PushAllowed, when set, is asked before each push. Returning false
	// keeps committing and pulling locally but does not push (the remote is
	// no longer private).
	PushAllowed func() bool

	// Hold, when set and true, pauses the loop: nothing is mirrored, committed,
	// pulled or pushed until it returns false. Used while a foreign writer is
	// active in the Claude folders.
	Hold func() bool

	// Now is the clock the expiry check reads (nil: time.Now); tests inject one.
	Now func() time.Time

	// MaintainEvery is the gap between housekeeping runs (0: 24 h) and
	// MaintainTimeout the longest one may take (0: 10 min).
	MaintainEvery, MaintainTimeout time.Duration

	// Name labels this loop's log lines when several repos run in one process.
	Name string
	// Owns gates which Claude folders this loop may touch (see Roots.Owns).
	// nil means all of them: one repo per host.
	Owns func(folder string) bool

	// recovered is the outcome of a recoverLeftovers the cycle already ran
	// before flush, so flush does not repeat it: a path whose restore keeps
	// failing is counted once per cycle.
	recovered *recovery
	// refused is the last pull-refused reason logged, so it is logged once.
	refused    string
	lastMaint  time.Time
	ctx        context.Context // Run's ctx; housekeeping derives its timeout from it
	expiryOnce sync.Once
	waiting    bool // the last key check that gave an answer said keyless
	unfinished bool // a cycle could not finish and none has compared the trees since
	collect    bool // Once is running: record in missed what the cycle passes over
	missed     []error
}

// errRekeyUnfinished ends a cycle on a repo whose rekey-pq is unfinished.
var errRekeyUnfinished = errors.New("syncing is stopped: rekey-pq is unfinished")

// rekeyHold reports (and logs, every cycle) that this repo's rekey-pq is
// unfinished: the daemon must not commit, pull or push it meanwhile.
func (l *Loop) rekeyHold(repo *gitwt.Repo) bool {
	why, blocked := agecrypt.RekeyBlocksSync(repo)
	if blocked {
		l.logln("rekey-pq: not syncing this repo this cycle: " + why)
	}
	return blocked
}

// alreadyLogged is an error a cycle has already logged itself.
func alreadyLogged(err error) bool {
	return errors.Is(err, errHandResolving) || errors.Is(err, ErrLocalOnlyTracked) || errors.Is(err, errRekeyUnfinished)
}

func (l *Loop) logRefusal(err error) {
	if m := err.Error(); m != l.refused {
		l.refused = m
		l.logln(m)
	}
}

type recovery struct{ err error }

// Run blocks until ctx is canceled. Returns the first fatal error or nil
// when ctx ends. Recoverable errors (transient git failures) are logged.
func (l *Loop) Run(ctx context.Context) error {
	repo, roots, err := l.prepare(ctx)
	if err != nil {
		return err
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("create watcher: %w", err)
	}
	defer watcher.Close()

	if err := os.MkdirAll(roots.Claude, 0700); err != nil {
		return err
	}
	if err := watcher.Add(roots.Claude); err != nil {
		return fmt.Errorf("watch %s: %w", roots.Claude, err)
	}
	if err := refreshMemoryWatches(watcher, roots.Claude); err != nil {
		l.logln("refresh memory watches:", newPathGuard(l.Cfg).Err(err))
	}

	debounce := time.NewTimer(time.Hour)
	if !debounce.Stop() {
		<-debounce.C
	}
	debounceDur := time.Duration(l.Cfg.DebounceMs) * time.Millisecond
	pullTicker := time.NewTicker(time.Duration(l.Cfg.PullIntervalSec) * time.Second)
	defer pullTicker.Stop()

	pendingLocal := false

	l.firstCycle(repo, roots) // it logs and reports its own failures

	for {
		select {
		case <-ctx.Done():
			return nil

		case ev, ok := <-watcher.Events:
			if !ok {
				return nil
			}
			handled, err := l.handleEvent(watcher, roots, ev)
			if err != nil {
				l.logln("event:", newPathGuard(l.Cfg).Err(err))
				continue
			}
			if !handled {
				continue
			}
			pendingLocal = true
			debounce.Reset(debounceDur)

		case err, ok := <-watcher.Errors:
			if !ok {
				return nil
			}
			l.logln("watcher error:", newPathGuard(l.Cfg).Err(err))

		case <-debounce.C:
			l.localTick(repo, roots)
			pendingLocal = false

		case <-pullTicker.C:
			if pendingLocal {
				continue // debounce will handle it
			}
			l.pullTick(repo, roots)
		}
	}
}

// localTick is the cycle that follows edits in the Claude tree.
func (l *Loop) localTick(repo *gitwt.Repo, roots Roots) {
	if l.waiting || l.unfinished {
		// This may be the first cycle after the admission, or after one that
		// could not finish: what was written and deleted meanwhile is compared
		// first.
		l.pullTick(repo, roots)
		return
	}
	err := l.flush(repo, roots, true)
	if err != nil && !alreadyLogged(err) {
		l.logln("flush (local):", newPathGuard(l.Cfg).Err(err))
	}
	l.refreshManifest(roots)
	l.rebuildDistilledIndex()
	if l.OnFlush != nil {
		l.OnFlush(true, err)
	}
}

// prepare fills in the defaults and opens the sync repo and the two trees.
func (l *Loop) prepare(ctx context.Context) (*gitwt.Repo, Roots, error) {
	l.ctx = ctx
	if l.Branch == "" {
		l.Branch = "main"
	}
	if l.Hostname == "" {
		h, _ := os.Hostname()
		l.Hostname = h
	}

	repo := gitwt.New(l.Cfg.SyncDir)
	if !repo.IsRepo() {
		return nil, Roots{}, fmt.Errorf("sync dir %s is not a git repo: stop the service, run `claude-memsync init`, then start it", l.Cfg.SyncDir)
	}

	mirrorProjects := filepath.Join(l.Cfg.SyncDir, "projects")
	return repo, Roots{Claude: l.Cfg.ClaudeProjectsDir, Mirror: mirrorProjects, Owns: l.Owns, miss: l.miss}, nil
}

// firstCycle is the sync at startup, which is all of Once: reconcile local with
// mirror (using manifest to detect deletes that happened while the daemon was
// off), then flush. It returns the flush's error.
func (l *Loop) firstCycle(repo *gitwt.Repo, roots Roots) error {
	manifest, err := LoadManifest(l.Cfg.SyncDir)
	if err != nil {
		l.logln("load manifest (continuing without delete detection):", newPathGuard(l.Cfg).Err(err))
		l.miss(fmt.Errorf("load manifest: %w", err))
		manifest = NewManifest()
	}
	l.spendHashes(manifest)
	// What a crash left behind is undone before Reconcile compares the trees: a
	// stopped rebase or merge holds conflict markers, and the parked mirror
	// copies of an unfinished park differ from the Claude ones.
	if l.held() {
		l.missHeld()
	} else if !l.startCycle(repo, roots) {
		l.miss(errors.New("the repo could not be reconciled: it may not sync now, or an earlier cycle is unfinished (see the log)"))
	} else if err := l.reconcile(roots, manifest); err != nil {
		l.logln("initial reconcile:", newPathGuard(l.Cfg).Err(err))
		l.miss(fmt.Errorf("initial reconcile: %w", err))
	}
	flushErr := l.flush(repo, roots, true)
	if flushErr != nil {
		if !alreadyLogged(flushErr) { // already logged
			l.logln("initial flush:", newPathGuard(l.Cfg).Err(flushErr))
		}
		if l.OnFlush != nil {
			l.OnFlush(true, flushErr)
		}
	} else if l.OnFlush != nil {
		l.OnFlush(true, nil)
	}
	l.noticeKeyless(repo) // a start on hold has not asked yet
	l.refreshManifest(roots)
	l.rebuildDistilledIndex()
	return flushErr
}

// reconcile is Reconcile, except on a read-only host, where notes only flow
// from the mirror into the Claude tree.
func (l *Loop) reconcile(roots Roots, m *Manifest) error {
	if l.Cfg.ReadOnly {
		_, err := PopulateClaude(roots)
		return err
	}
	_, err := Reconcile(roots, m)
	return err
}

// held is the pause: a foreign writer is active, or the host has expired.
func (l *Loop) held() bool { return (l.Hold != nil && l.Hold()) || l.Expired() }

// Expired reports whether this host's expiresAt date has passed. An expired
// loop holds exactly like a foreign-writer hold: nothing is mirrored,
// committed, pulled or pushed.
func (l *Loop) Expired() bool {
	now := time.Now
	if l.Now != nil {
		now = l.Now
	}
	if !l.Cfg.Expired(now()) {
		return false
	}
	l.expiryOnce.Do(func() {
		l.logln("this host expired on", l.Cfg.ExpiresAt+": syncing is held; run `claude-memsync host retire` for it from another host, or set a later expiresAt")
	})
	return true
}

// keyless reports (and logs) that encryption is on but this host's identity
// cannot read the repo.
func (l *Loop) keyless(repo *gitwt.Repo) bool {
	err := agecrypt.CheckKeyed(repo)
	if errors.Is(err, agecrypt.ErrKeyless) {
		l.waiting = true
		log.Println("encryption: keyless, syncing stopped:", err)
		return true
	}
	if err != nil {
		log.Println("encryption: key check failed:", err)
		l.miss(fmt.Errorf("encryption: key check failed: %w", err))
	} else {
		l.waiting = false
	}
	return false
}

// noticeKeyless sets waiting on a host that has become keyless, without a word
// in the log: the next cycle says it. It never clears it. That is for the cycle
// that begins keyed, which compares the trees first.
func (l *Loop) noticeKeyless(repo *gitwt.Repo) {
	if errors.Is(agecrypt.CheckKeyed(repo), agecrypt.ErrKeyless) {
		l.waiting = true
	}
}

// keylessPull is all a keyless host does in a cycle: fetch and rebase what
// others pushed, which is how the recipients change that admits this host
// arrives. Nothing is committed, propagated to the Claude tree or pushed, and
// the synced head is not recorded, so catchUp copies the new content once the
// host can read it.
func (l *Loop) keylessPull(repo *gitwt.Repo) {
	if on, err := operationStopped(repo); on || err != nil {
		return
	}
	if err := runPull(repo, l.Branch); err != nil {
		if errors.Is(err, ErrLocalOnlyTracked) {
			l.logRefusal(err)
		} else if repo.RebaseInProgress() {
			_ = abortRebaseConflict(repo)
		} else {
			log.Println("pull:", newPathGuard(l.Cfg).Err(err))
		}
	}
	clearPullMark(repo)
}

// recoverLeftovers undoes what a crash or an earlier failed cycle left: a
// rebase or merge the daemon's own pull left stopped, then an unfinished park.
// A rebase or merge the daemon did not start is the user's: it returns
// errHandResolving and nothing else is done. Last, it copies into the
// Claude tree whatever moved the sync repo's HEAD outside a cycle (catchUp).
func (l *Loop) recoverLeftovers(repo *gitwt.Repo, roots Roots) error {
	if err := abortDaemonInterrupted(repo); err != nil {
		if errors.Is(err, errHandResolving) {
			return err
		}
		return fmt.Errorf("abort interrupted rebase or merge: %w", err)
	}
	if err := finishParked(repo, roots); err != nil {
		return fmt.Errorf("finish earlier park: %w", err)
	}
	if err := l.catchUp(repo, roots); err != nil {
		return fmt.Errorf("catch up with the sync repo: %w", err)
	}
	return nil
}

// takeRecovery is recoverLeftovers for flush, unless the cycle already ran it.
func (l *Loop) takeRecovery(repo *gitwt.Repo, roots Roots) error {
	if r := l.recovered; r != nil {
		l.recovered = nil
		return r.err
	}
	err := l.recoverLeftovers(repo, roots)
	if errors.Is(err, errHandResolving) {
		l.logln(err)
	}
	return err
}

// startCycle runs recoverLeftovers ahead of a Reconcile and keeps the result
// for the flush that follows. It reports whether Reconcile may run: not while
// a park is unfinished (the parked mirror copies are not the user's, and
// Reconcile would merge them into the Claude tree), nor while a rebase or
// merge is still stopped, nor before catchUp has copied what the sync repo got
// (the older Claude copies would win).
func (l *Loop) startCycle(repo *gitwt.Repo, roots Roots) bool {
	// flush says why when it ends the cycle; nothing may run before that.
	if _, blocked := agecrypt.RekeyBlocksSync(repo); blocked {
		return false
	}
	// A keyless clone holds ciphertext: Reconcile would copy it into the
	// Claude tree.
	if l.keyless(repo) {
		return false
	}
	err := l.recoverLeftovers(repo, roots)
	l.recovered = &recovery{err}
	if errors.Is(err, errHandResolving) {
		l.logln(err)
		return false
	}
	if err != nil {
		l.logln("recover earlier cycle:", newPathGuard(l.Cfg).Err(err))
	}
	if on, serr := operationStopped(repo); err != nil || on || serr != nil || parkedExists(repo) {
		l.logln("reconcile skipped: an earlier cycle is not put in order yet (files still parked, a rebase/merge unresolved, or git gave no answer); retrying next cycle")
		return false
	}
	l.unfinished = false // the edits that waited are compared now
	return true
}

// noteUnfinished is the end of every flush. After a cycle that could not finish
// the mirror may hold the only checked-out copy of a peer's text, so edits stay
// in the Claude tree (see handleEvent) until startCycle has put it in order.
// That is logged, and recorded for `status`.
func (l *Loop) noteUnfinished(repo *gitwt.Repo, unfinished bool) {
	if unfinished {
		l.logln("this cycle could not finish; until one can, notes written here stay in the Claude tree and are not shared")
		l.unfinished = true
		markSince(unfinishedPath(repo.Dir))
	} else if !l.unfinished {
		_ = os.Remove(unfinishedPath(repo.Dir))
	}
}

// pullTick is the periodic cycle: re-walk the Claude tree, then flush.
func (l *Loop) pullTick(repo *gitwt.Repo, roots Roots) {
	// Safety net: re-walk the Claude tree to catch any watcher events
	// missed by races (e.g., a new project dir and memory file created
	// in rapid succession before the new dir's watcher was registered).
	// Using the on-disk manifest also lets us propagate deletes the
	// watcher missed.
	m, err := LoadManifest(l.Cfg.SyncDir)
	if err != nil {
		l.logln("load manifest:", newPathGuard(l.Cfg).Err(err))
		m = NewManifest()
	}
	m.hashes = nil // only Once uses them
	if !l.held() && l.startCycle(repo, roots) {
		if err := l.reconcile(roots, m); err != nil {
			l.logln("reconcile:", newPathGuard(l.Cfg).Err(err))
		}
	}
	err = l.flush(repo, roots, true)
	if err != nil && !alreadyLogged(err) {
		l.logln("flush (pull):", newPathGuard(l.Cfg).Err(err))
	}
	l.refreshManifest(roots)
	l.rebuildDistilledIndex()
	if l.OnFlush != nil {
		l.OnFlush(false, err)
	}
	l.maybeMaintain(repo)
}

// Housekeeping defaults: git's auto maintenance is off for every product git
// call (gitwt.NoAutoMaintenance), so the loop runs `gc --auto` itself.
const (
	defaultMaintainEvery   = 24 * time.Hour
	defaultMaintainTimeout = 10 * time.Minute
)

// maybeMaintain runs the daemon's own housekeeping when it is due: at most
// once per MaintainEvery, in the foreground, killed after MaintainTimeout. It
// runs on the loop's goroutine, so it never races a sync cycle of this sync
// dir (the daemon holds the dir's lock for its lifetime), and it is never
// called from the changes hook. A held loop does nothing.
func (l *Loop) maybeMaintain(repo *gitwt.Repo) {
	if l.held() {
		return
	}
	now := time.Now
	if l.Now != nil {
		now = l.Now
	}
	every, timeout := l.MaintainEvery, l.MaintainTimeout
	if every <= 0 {
		every = defaultMaintainEvery
	}
	if timeout <= 0 {
		timeout = defaultMaintainTimeout
	}
	if l.lastMaint.IsZero() {
		l.lastMaint = readMaintained(l.Cfg.SyncDir)
	}
	if t := now(); l.lastMaint.After(t.Add(maintainSkew)) {
		l.lastMaint = time.Time{} // recorded in the future (clock skew): due now
	}
	if t := now(); !l.lastMaint.IsZero() && t.Sub(l.lastMaint) < every {
		return
	}
	parent := l.ctx
	if parent == nil {
		parent = context.Background()
	}
	// One housekeeping at a time in the process: a Pi with many routed repos
	// must not repack them all at once. A loop never waits for another's run
	// (it would stall its own sync cycles): it skips and retries next tick.
	select {
	case maintainSem <- struct{}{}:
		defer func() { <-maintainSem }()
	default:
		return
	}
	l.lastMaint = now() // a failure or timeout waits for the next period too
	if err := writeSynced(maintainedPath(l.Cfg.SyncDir), []byte(l.lastMaint.UTC().Format(time.RFC3339)+"\n")); err != nil {
		l.logln("housekeeping: cannot record the run:", newPathGuard(l.Cfg).Err(err))
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	if err := repo.Maintain(ctx); err != nil && parent.Err() == nil {
		l.logln("housekeeping:", newPathGuard(l.Cfg).Err(err))
	}
}

// maintainSkew is how far ahead of the clock a recorded run may be before it
// is taken for a clock error rather than a run.
const maintainSkew = 5 * time.Minute

// maintainSem lets one loop at a time run housekeeping.
var maintainSem = make(chan struct{}, 1)

// maintainedPath records, in the sync dir's .state, when housekeeping last
// ran, so a restart does not run it again within the period.
func maintainedPath(syncDir string) string {
	return filepath.Join(syncDir, manifestStateDir, "maintained")
}

func readMaintained(syncDir string) time.Time {
	b, err := os.ReadFile(maintainedPath(syncDir))
	if err != nil {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(string(b)))
	if err != nil {
		return time.Time{}
	}
	return t
}

// handleEvent filters and reacts to a single fsnotify event. Returns
// (handled, error). handled=true means the change was relevant and should
// trigger a debounced flush.
func (l *Loop) handleEvent(watcher *fsnotify.Watcher, roots Roots, ev fsnotify.Event) (bool, error) {
	if l.held() || l.Cfg.ReadOnly {
		return false, nil // a read-only host mirrors nothing it could not commit
	}
	rel, err := filepath.Rel(roots.Claude, ev.Name)
	if err != nil {
		return false, nil
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")

	// Discover newly-created project dirs and start watching their memory subdir.
	if ev.Op&fsnotify.Create != 0 {
		if info, err := os.Stat(ev.Name); err == nil && info.IsDir() {
			// either a new <hash>/ dir or a new memory/ inside one we already watched.
			_ = watcher.Add(ev.Name) // best-effort
			_ = refreshMemoryWatches(watcher, roots.Claude)
			return false, nil
		}
	}

	// We only care about files under <hash>/memory/<filename>.
	if len(parts) != 3 || parts[1] != "memory" {
		return false, nil
	}
	hash, name := parts[0], parts[2]
	if shouldIgnoreFile(name) || !roots.owns(hash) {
		return false, nil
	}
	if l.waiting {
		// Nothing is committed while the host is keyless, so a mirrored note
		// would stay an uncommitted file in the sync repo, and git refuses to
		// pull over it as soon as a member pushes one of that name: the
		// admission itself would never arrive. The note stays in the Claude
		// tree; a Reconcile after the admission takes it from there.
		return true, nil
	}
	if l.unfinished {
		return true, nil // the same, until the trees are compared (noteUnfinished)
	}

	switch {
	case ev.Op&(fsnotify.Create|fsnotify.Write) != 0:
		if err := CopyToMirror(roots, hash, name); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				// Race: file vanished between event and read. Treat as remove.
				if err := RemoveFromMirror(roots, hash, name); err != nil {
					return true, newPathGuard(l.Cfg).PathErr("remove from mirror", "projects/"+hash+"/memory/"+name, err)
				}
				return true, nil
			}
			return false, newPathGuard(l.Cfg).PathErr("copy to mirror", "projects/"+hash+"/memory/"+name, err)
		}
		return true, nil

	case ev.Op&(fsnotify.Remove|fsnotify.Rename) != 0:
		if err := RemoveFromMirror(roots, hash, name); err != nil {
			return false, newPathGuard(l.Cfg).PathErr("remove from mirror", "projects/"+hash+"/memory/"+name, err)
		}
		return true, nil
	}
	return false, nil
}

// flush stages local changes, optionally commits, pulls remote work, propagates
// any pull-driven changes back to the Claude tree, and pushes.
//
// Before doing any pull/push, flush asks origin for the current branch SHA
// (a single ls-remote round-trip). If origin's SHA matches our cached
// refs/remotes/origin/<branch> AND HEAD is level with it, it returns
// early — skipping the full pull/push churn that dominates idle ticks.
func (l *Loop) flush(repo *gitwt.Repo, roots Roots, includeLocal bool) (err error) {
	if l.held() {
		l.missHeld()
		return nil
	}
	if l.rekeyHold(repo) {
		return errRekeyUnfinished
	}
	// Registered first, so it runs last: whatever the cycle returns (including
	// the restore error below) is stripped of denylisted names.
	g := newPathGuard(l.Cfg)
	defer func() { err = g.Err(err) }()
	// Without a key that reads the repo nothing may be committed, pulled into
	// the Claude tree or pushed.
	if l.keyless(repo) {
		l.keylessPull(repo)
		return agecrypt.ErrKeyless
	}
	// A rebase or merge the daemon left stopped goes first (one the user is
	// resolving ends the cycle), before anything is staged, and then
	// a park an earlier cycle (or a crashed run) did not finish: nothing may be
	// committed, or parked over, while files are still away.
	settled := true
	defer func() { l.noteUnfinished(repo, !settled || parkedExists(repo)) }()
	if err := l.takeRecovery(repo, roots); err != nil {
		settled = false
		if errors.Is(err, errHandResolving) {
			markPaused(repo)
			return err // already logged, once for the cycle
		}
		return err
	}
	// The cycle's HEAD is recorded once it is reflected in the Claude tree
	// (see catchUp). A propagate that failed leaves the older record.
	// A cycle that cannot go on says so in its result (and in .state/paused),
	// not as a success.
	pause := func() error {
		settled = false
		markPaused(repo)
		l.logln(errHandResolving)
		return errHandResolving
	}
	// Without git's answer the cycle ends where it stands. Whatever is parked
	// or stopped stays as it is, for the next cycle to put in order.
	noAnswer := func(err error) error {
		settled = false
		return fmt.Errorf("the cycle ends here: %w", err)
	}
	defer func() {
		if settled {
			if rerr := recordHead(repo); rerr != nil {
				l.logln("record synced head:", g.Err(rerr))
				l.miss(fmt.Errorf("record synced head: %w", rerr))
			}
		}
	}()
	// The check in takeRecovery ran at the start of the cycle, which may have
	// been long ago: the user may have started a rebase since. Staging or
	// committing in the middle of it would corrupt it.
	if on, err := operationStopped(repo); err != nil {
		return noAnswer(err)
	} else if on {
		return pause()
	}
	clearPaused(repo)
	logUnreviewed(repo)
	if includeLocal && !l.Cfg.ReadOnly {
		_, err := CommitMirror(repo, l.Cfg, fmt.Sprintf("auto: %s @ %s", l.Hostname, time.Now().UTC().Format(time.RFC3339)))
		// Unreviewed recipients stop commits and pushes; pulling goes on.
		if err != nil && !errors.Is(err, agecrypt.ErrRecipientsUnreviewed) {
			return fmt.Errorf("commit: %w", err)
		}
		l.miss(err)
		if l.collect && denylistBlocks(l.Cfg) {
			l.miss(ErrDenylistBlocked)
		}
	}

	if idle, err := remoteAndLocalIdle(repo, l.Branch); err == nil && idle {
		return nil
	}

	// Whatever CommitMirror left uncommitted (held back by the scrub, or
	// everything when the denylist policy blocks the commit) is parked: reset
	// to HEAD so the pull runs on a clean tree, skipped by propagateChanges,
	// and put back afterwards (see park.go). The deferred finish runs whatever
	// happens below, and tries every path.
	defer func() {
		// Not into a rebase of ours that is still stopped: its abort resets the
		// files. The next cycle does both, in that order.
		if ours, serr := stoppedByMarkedPull(repo); ours || serr != nil {
			settled = false
			err = errors.Join(err, serr)
			return
		}
		if ferr := finishParked(repo, roots); ferr != nil {
			err = errors.Join(err, fmt.Errorf("restore held-back files: %w", ferr))
		}
	}()
	// Once more right before the pull, ahead of the park, which resets files.
	beforePullCheck(repo)
	if on, err := operationStopped(repo); err != nil {
		return noAnswer(err)
	} else if on {
		return pause()
	}
	st, err := parkUncommitted(repo)
	if err != nil {
		return fmt.Errorf("park held-back files: %w", err)
	}
	preRev, err := askHead(repo)
	if err != nil {
		return noAnswer(err)
	}
	var conflictErr error
	// The marker names the rebase for the reflog, so the next start knows a
	// rebase found stopped is ours to abort; it stays while one is.
	if err := runPull(repo, l.Branch); err != nil {
		if errors.Is(err, ErrLocalOnlyTracked) {
			l.logRefusal(err)
			return err // nothing merged, nothing pushed
		}
		l.refused = ""
		stopped, serr := repo.RebaseStopped()
		if serr == nil && stopped && l.Cfg.ArchiveDeletes && !l.Cfg.ReadOnly {
			// Two hosts archiving one note conflict in a way that needs no
			// decision (see archive_resolve.go); anything else stays stopped.
			n, rerr := resolveArchiveConflicts(repo)
			if n > 0 {
				l.logln(resolvedLine(n))
			}
			if rerr != nil {
				l.logln("pull:", g.Err(rerr))
			}
			if stopped, serr = repo.RebaseStopped(); serr == nil && !stopped && rerr == nil {
				err = nil
			}
		}
		if serr != nil {
			l.logln("pull:", g.Err(err))
			return noAnswer(serr)
		}
		if err == nil {
			// resolved: the pull is done
		} else if stopped {
			conflictErr = abortRebaseConflict(repo)
		} else {
			// Don't propagate first-time failure (no upstream yet); push will create it.
			l.logln("pull:", g.Err(err))
			l.missPull(repo, err)
		}
	}
	clearPullMark(repo)
	if errors.Is(conflictErr, errHandResolving) {
		return pause()
	}
	postRev, err := askHead(repo)
	if err != nil {
		return noAnswer(errors.Join(conflictErr, err))
	}
	if conflictErr == nil && l.Cfg.ArchiveDeletes && !l.Cfg.ReadOnly && strings.TrimSpace(preRev) != strings.TrimSpace(postRev) && strings.TrimSpace(preRev) != "" {
		// An edit that merged into an archive copy is put back (archive_repair.go).
		n, rerr := repairEditedArchives(repo, l.Cfg, strings.TrimSpace(preRev), strings.TrimSpace(postRev))
		if rerr != nil {
			// Never leave a mismatched copy: back to where the cycle began.
			if _, e := repo.Run("reset", "--hard", strings.TrimSpace(preRev)); e != nil {
				settled = false // still pulled, and not propagated
				rerr = errors.Join(rerr, e)
			}
			conflictErr = fmt.Errorf("pull: could not restore an edited archived note (%s); the pull was undone, local commits kept, nothing propagated or pushed", g.Err(rerr))
		} else if n > 0 {
			l.logln(fmt.Sprintf("pull: restored %d note(s) edited after they were archived (the archive copies are unchanged)", n))
			if postRev, err = askHead(repo); err != nil {
				return noAnswer(err)
			}
		}
	}
	if conflictErr == nil && strings.TrimSpace(preRev) != strings.TrimSpace(postRev) && strings.TrimSpace(preRev) != "" {
		noteRecipientsChange(repo, strings.TrimSpace(preRev), strings.TrimSpace(postRev))
		l.noticeKeyless(repo) // the pull may have taken this host off the recipients
		roots.readOnly = l.Cfg.ReadOnly
		if err := propagate(repo, roots, strings.TrimSpace(preRev), strings.TrimSpace(postRev), st.skip(), g); err != nil {
			settled = false
			if !errors.Is(err, errPendingCiphertext) { // not a failure: the rest of the cycle goes on
				return fmt.Errorf("propagate: %w", err)
			}
			l.miss(err)
		}
	}
	if conflictErr != nil {
		return conflictErr // nothing to push: origin is ahead
	}

	if l.Cfg.ReadOnly {
		return nil // pulled and propagated; a read-only host never pushes
	}
	if l.PushAllowed != nil && !l.PushAllowed() {
		l.miss(errors.New("pushing is stopped by the private-only check; commits stay local"))
		return nil
	}
	logUnreviewed(repo)
	if err := agecrypt.PushGuard(repo, l.Branch); err != nil {
		if !errors.Is(err, agecrypt.ErrRecipientsUnreviewed) { // logged once by logUnreviewed
			log.Println(err)
		}
		return err
	}
	if err := repo.Push(l.Branch); err != nil {
		return l.pushFailed(repo, fmt.Errorf("push: %w", err))
	}
	return nil
}

// errPendingCiphertext is propagateChanges' report that some files hold
// ciphertext this host cannot read. They were not copied; the synced head is
// not advanced past them.
var errPendingCiphertext = errors.New("some files hold ciphertext this host cannot read")

// propagate is propagateChanges; a variable so a test can make it fail.
var propagate = propagateChanges

// beforePullCheck runs just before the check for a rebase or merge ahead of the
// pull; a variable so a test can start one there.
var beforePullCheck = func(*gitwt.Repo) {}

// abortRebaseConflict deals with a `pull --rebase` that stopped on a conflict
// (both PCs edited the same lines of a committed file). It aborts the rebase, so
// the work-tree never holds conflict markers for propagateChanges to copy into
// the Claude tree. Nothing decides the conflict for the user: the local commits
// are kept, nothing is propagated or pushed, and every cycle fails the same way
// until the user resolves it (see "Rebase conflicts" in the docs). The error is
// the cycle's one log line; it gives the count only, as the paths may match the
// denylist.
//
// Only a rebase this pull started is aborted (see stoppedByMarkedPull). One the
// user started in the meantime makes the pull fail without touching it; that
// is errHandResolving.
func abortRebaseConflict(repo *gitwt.Repo) error {
	if ours, err := stoppedByMarkedPull(repo); err != nil {
		return fmt.Errorf("pull: %w", err)
	} else if !ours {
		return errHandResolving
	}
	conflicted, _ := repo.UnmergedPaths()
	n := len(conflicted)
	if err := repo.RebaseAbort(); err != nil {
		return fmt.Errorf("pull: rebase conflict in %d file(s) and abort failed; resolve in %s", n, repo.Dir)
	}
	return fmt.Errorf("pull: rebase conflict in %d file(s); rebase aborted, local commits kept, nothing propagated or pushed until you resolve it (see docs: Rebase conflicts)", n)
}

// remoteAndLocalIdle reports whether there is nothing to do: origin's branch
// SHA matches our cached remote-tracking ref AND HEAD is level with it: no
// unpushed commits and none fetched but not yet merged.
// Returns (false, nil) when the gate cannot prove idleness — including the
// first run before refs/remotes/origin/<branch> exists locally.
func remoteAndLocalIdle(repo *gitwt.Repo, branch string) (bool, error) {
	remoteSHA, err := repo.LsRemoteHead(branch)
	if err != nil || remoteSHA == "" {
		return false, err
	}
	cachedSHA, err := repo.Run("rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+branch)
	if err != nil {
		return false, nil // remote-tracking ref missing → can't prove idle
	}
	if strings.TrimSpace(cachedSHA) != remoteSHA {
		return false, nil // remote moved
	}
	// One spawn: "<behind>\t<ahead>" of HEAD against the tracking ref. Behind
	// matters as much as ahead: a fetch not followed by a merge (a manual
	// fetch, another tool, a pull whose rebase aborted) leaves the tracking
	// ref equal to the remote but HEAD behind it, and skipping then would
	// never merge those commits.
	counts, err := repo.Run("rev-list", "--left-right", "--count", "refs/remotes/origin/"+branch+"...HEAD")
	if err != nil {
		return false, nil
	}
	return levelWithTracking(counts), nil
}

// levelWithTracking reports whether `rev-list --left-right --count` output
// is exactly "0<ws>0": nothing behind, nothing ahead. Anything else,
// including unparseable output, is not level.
func levelWithTracking(out string) bool {
	return strings.Join(strings.Fields(out), " ") == "0 0"
}

// propagateChanges replays the file changes between pre and post revisions
// from the mirror back into Claude's tree. Paths in skip (parked, so the
// mirror copy is not the user's) are left alone; that test is on the sync-repo
// path and comes before any mapping to a Claude folder. A Claude copy that is
// not the version at pre was changed here since and is not replaced or deleted
// (see claude_write.go).
func propagateChanges(repo *gitwt.Repo, roots Roots, pre, post string, skip map[string]bool, g *pathGuard) error {
	// -z: "<status>\0<path>\0", or "<status>\0<old>\0<new>\0" for a rename
	// or copy. Unlike the line format, it never quotes or splits a name.
	out, err := repo.Run("diff", "--name-status", "-z", "--find-renames", pre+".."+post)
	if err != nil {
		return err
	}
	fields := strings.Split(out, "\x00")
	pending, kept := 0, 0
	defer func() {
		if kept > 0 {
			// The count only: a path may match the denylist.
			log.Printf("propagate: %d note(s) changed here since the last sync left as they are; incoming versions, where there are any, kept as .from-remote-*", kept)
			roots.note(fmt.Errorf("%d note(s) changed here during the pull are not shared yet", kept))
		}
		if pending > 0 {
			log.Printf("propagate: %d file(s) hold ciphertext this host cannot read; left pending", pending)
		}
	}()
	// before is a note at pre: the version last synced.
	before := func(path string) func() (noteText, error) {
		return func() (noteText, error) {
			b, ok, err := blobAt(repo, pre, path)
			return noteText{ok, b}, err
		}
	}
	// Without git's answer all of it is done again; any other failure is this
	// note's alone.
	failed := func(path string, err error) error {
		if errors.Is(err, gitwt.ErrNoAnswer) {
			return err
		}
		log.Printf("propagate %s: %v", g.Path(path), g.Err(err))
		roots.note(g.PathErr("propagate", path, err))
		return nil
	}
	drop := func(hash, name, path string) error {
		err := replaceNote(roots, hash, name, before(path), noteText{})
		if errors.Is(err, errNoteChanged) {
			kept++
		} else if err != nil {
			return failed(path, err)
		}
		return nil
	}
	for i := 0; i < len(fields); {
		status := fields[i]
		i++
		if status == "" {
			continue
		}
		want := 1
		if status[0] == 'R' || status[0] == 'C' {
			want = 2
		}
		if i+want > len(fields) {
			break
		}
		paths := fields[i : i+want]
		i += want

		// A rename's old path is removed; its new path is the post-image.
		path := paths[want-1]
		if status[0] == 'R' && !skip[paths[0]] {
			if hash, name, ok := splitMirrorPath(paths[0]); ok && roots.owns(hash) {
				if err := drop(hash, name, paths[0]); err != nil {
					return err
				}
			}
		}
		if skip[path] {
			continue
		}
		hash, name, ok := splitMirrorPath(path)
		if !ok || !roots.owns(hash) {
			continue
		}
		switch status[0] {
		case 'D':
			if err := drop(hash, name, path); err != nil {
				return err
			}
		default:
			left, err := takeIncoming(roots, hash, name, before(path))
			if left {
				kept++
			}
			if errors.Is(err, ErrCiphertext) {
				pending++
			} else if err != nil {
				if err := failed(path, err); err != nil {
					return err
				}
			}
		}
	}
	if pending > 0 {
		return errPendingCiphertext
	}
	return nil
}

// splitMirrorPath converts a path of the form "projects/<hash>/memory/<file>"
// (as it appears in `git diff --name-only`) into its parts.
func splitMirrorPath(p string) (hash, name string, ok bool) {
	parts := strings.Split(filepath.ToSlash(p), "/")
	if len(parts) != 4 || parts[0] != "projects" || parts[2] != "memory" {
		return "", "", false
	}
	return parts[1], parts[3], true
}

// refreshMemoryWatches walks the Claude tree and ensures each existing
// <hash>/memory/ directory is watched. Idempotent.
func refreshMemoryWatches(w *fsnotify.Watcher, claudeRoot string) error {
	entries, err := os.ReadDir(claudeRoot)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		mem := filepath.Join(claudeRoot, e.Name(), "memory")
		if info, err := os.Lstat(mem); err == nil && info.IsDir() {
			_ = w.Add(mem) // no-op if already watching
		}
	}
	return nil
}

// refreshManifest rebuilds the manifest from the current Claude tree state
// and saves it. Called after every successful flush so that the next
// Reconcile reasons against an up-to-date "as of last sync" snapshot. Nothing
// is synced while the host is keyless, so the snapshot stays as it is.
func (l *Loop) refreshManifest(roots Roots) {
	if l.waiting {
		return
	}
	m, err := BuildFromClaudeTreeOwned(roots.Claude, roots.Owns)
	if err != nil {
		l.logln("build manifest:", newPathGuard(l.Cfg).Err(err))
		l.miss(fmt.Errorf("build manifest: %w", err))
		return
	}
	if l.collect || l.unfinished {
		l.keepVanished(m, roots)
	}
	if err := m.Save(l.Cfg.SyncDir); err != nil {
		l.logln("save manifest:", newPathGuard(l.Cfg).Err(err))
		l.miss(fmt.Errorf("save manifest: %w", err))
	}
}

// rebuildDistilledIndex regenerates the local DISTILLED.md catalog index from
// the synced entry files. The index is a derived, git-ignored artifact, so this
// never affects the sync repo; it just keeps the local index fresh after entries
// arrive (from the /distill skill locally or via a pull). Best-effort: a missing
// catalog dir is skipped and errors are logged, never fatal.
func (l *Loop) rebuildDistilledIndex() {
	dir := l.Cfg.DistilledPath()
	if _, err := os.Stat(dir); err != nil {
		return // no catalog on this PC yet
	}
	if _, err := distill.BuildIndex(distill.Options{
		ProjectsDir:  l.Cfg.ClaudeProjectsDir,
		DistilledDir: dir,
	}); err != nil {
		l.logln("rebuild distilled index:", newPathGuard(l.Cfg).Err(err))
	}
}

// shouldIgnoreFile returns true for filenames the daemon should not sync.
func shouldIgnoreFile(name string) bool {
	if name == "" {
		return true
	}
	if strings.HasPrefix(name, ".") {
		return true
	}
	// Atomic-write temp files: a trailing ".tmp", or the
	// "<name>.tmp.<pid>.<hash>" form left behind by interrupted memory writes
	// (the pid-suffixed variant does not end in ".tmp", so the suffix check
	// alone misses it). Neither is a real memory; they must never sync.
	if strings.HasSuffix(name, ".tmp") || strings.Contains(name, ".tmp.") {
		return true
	}
	return false
}

// logln logs like log.Println, prefixed with the loop's name when it has one,
// so the lines of several repos in one process can be told apart.
func (l *Loop) logln(args ...any) {
	if l.Name != "" {
		args = append([]any{"[" + l.Name + "]"}, args...)
	}
	log.Println(args...)
}
