package sync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/MarimerLLC/claude-utils/internal/agecrypt"
	"github.com/MarimerLLC/claude-utils/internal/config"
	"github.com/MarimerLLC/claude-utils/internal/gitwt"
)

// Once is Run's first cycle and nothing after it. It returns nil only when the
// repo is level with its remote as far as this host may bring it: what a cycle
// logs or passes over, because the service tries again later, is an error here,
// as there is no later. Notes the scrub holds back are held on purpose and are
// not one.
func (l *Loop) Once(ctx context.Context) error {
	l.collect, l.missed = true, nil
	defer func() { l.collect, l.missed = false, nil }()

	repo, roots, err := l.prepare(ctx)
	if err != nil {
		return newPathGuard(l.Cfg).Err(err)
	}
	if err := os.MkdirAll(roots.Claude, 0700); err != nil {
		return newPathGuard(l.Cfg).Err(err)
	}
	// The flush error comes first: it names the cause more closely than what
	// was recorded on the way.
	flushErr := l.firstCycle(repo, roots)
	errs := []error{flushErr}
	if l.waiting && !errors.Is(flushErr, agecrypt.ErrKeyless) {
		errs = append(errs, agecrypt.ErrKeyless) // the pull took this host off the recipients
	}
	// Only the branch is pushed: commits anywhere else never leave this host,
	// although the push succeeds.
	if b, err := repo.CurrentBranch(); err == nil && b != l.Branch && !handResolving(repo) {
		errs = append(errs, fmt.Errorf("the sync repo is not on branch %s (detached HEAD or another branch): what is committed there is not pushed", l.Branch))
	}
	errs = append(errs, l.missed...)
	if l.mayRecordHashes(repo, errs) {
		l.recordHashes(roots)
	}
	return newPathGuard(l.Cfg).Err(errors.Join(errs...))
}

// spendHashes takes the hashes out of the stored manifest before anything else
// is read or changed: a hash that outlives a run which did not renew it can
// match an older text that a peer brought back, and then our old text would
// win. Once keeps them in memory for this one cycle, unless that save fails.
func (l *Loop) spendHashes(m *Manifest) {
	kept := m.hashes
	if len(kept) == 0 {
		return
	}
	m.hashes = nil
	if err := m.Save(l.Cfg.SyncDir); err != nil {
		l.logln("save manifest:", newPathGuard(l.Cfg).Err(err))
		l.miss(fmt.Errorf("save manifest: %w", err))
		return
	}
	if l.collect {
		m.hashes = kept
	}
}

// mayRecordHashes reports that the cycle did all it had to. A remote that could
// not be reached is the one failure that leaves the two trees in order.
func (l *Loop) mayRecordHashes(repo *gitwt.Repo, errs []error) bool {
	if l.Cfg.ReadOnly || l.waiting || l.held() || handResolving(repo) {
		return false
	}
	for _, err := range errs {
		if !onlyUnreached(err) {
			return false
		}
	}
	out, err := repo.Run("status", "--porcelain", "--untracked-files=all", "--", "projects")
	return err == nil && strings.TrimSpace(out) == ""
}

// recordHashes adds to the manifest just written the hash of every owned note
// whose two copies are alike.
func (l *Loop) recordHashes(roots Roots) {
	m, err := LoadManifest(l.Cfg.SyncDir)
	var dirs []string
	if err == nil {
		dirs, err = roots.MemoryDirs()
	}
	if err != nil {
		l.logln("record note hashes:", newPathGuard(l.Cfg).Err(err))
		return
	}
	hashes := map[string]string{}
	for _, hash := range dirs {
		entries, err := os.ReadDir(filepath.Join(roots.Mirror, hash, "memory"))
		if err != nil {
			continue // no hash only means that the next run merges
		}
		for _, e := range entries {
			name := e.Name()
			if !e.Type().IsRegular() || shouldIgnoreFile(name) || strings.Contains(name, ".from-remote-") || skipIfLinked(roots, hash, name) {
				continue
			}
			here, herr := readRegular(filepath.Join(roots.Claude, hash, "memory", name))
			there, terr := readRegular(filepath.Join(roots.Mirror, hash, "memory", name))
			if herr == nil && terr == nil && bytes.Equal(here, there) && !agecrypt.IsCiphertext(there) {
				hashes[hash+"/memory/"+name] = textSum(there)
			}
		}
	}
	m.hashes = hashes
	if err := m.Save(l.Cfg.SyncDir); err != nil {
		l.logln("record note hashes:", newPathGuard(l.Cfg).Err(err))
	}
}

// keepVanished keeps in m the entries of the stored manifest whose note left
// the Claude tree since it was written and is still in the mirror. Forgetting one
// would bring the note back with the next run; the service has its watcher for
// this, except while a cycle is unfinished.
func (l *Loop) keepVanished(m *Manifest, roots Roots) {
	old, err := LoadManifest(l.Cfg.SyncDir)
	if err != nil {
		return // the cycle has already said that it cannot be read
	}
	for rel := range old.files {
		parts := strings.Split(rel, "/")
		if m.Has(rel) || len(parts) != 3 || parts[1] != "memory" || !roots.owns(parts[0]) {
			continue
		}
		_, here := os.Lstat(filepath.Join(roots.Claude, filepath.FromSlash(rel)))
		_, there := os.Lstat(filepath.Join(roots.Mirror, filepath.FromSlash(rel)))
		if errors.Is(here, fs.ErrNotExist) && there == nil {
			m.Add(rel)
		}
	}
}

// unreachedError marks, for Once, a pull or push that did not get to the remote.
type unreachedError struct{ err error }

func (e unreachedError) Error() string { return e.err.Error() }
func (e unreachedError) Unwrap() error { return e.err }

// onlyUnreached reports that err holds nothing but remotes not reached.
func onlyUnreached(err error) bool {
	switch e := err.(type) {
	case nil:
		return true
	case unreachedError:
		return true
	case interface{ Unwrap() []error }:
		for _, one := range e.Unwrap() {
			if !onlyUnreached(one) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		inner := e.Unwrap()
		return inner != nil && onlyUnreached(inner)
	}
	return false
}

// pushFailed marks a failed push for Once when the remote does not answer
// either. A remote that answers has refused the push.
func (l *Loop) pushFailed(repo *gitwt.Repo, err error) error {
	if !l.collect {
		return err
	}
	if _, lerr := repo.LsRemoteHead(l.Branch); lerr != nil {
		return unreachedError{err}
	}
	return err
}

// miss records, for Once, a failure the cycle goes on after. It does nothing in
// Run, which would otherwise collect for ever.
func (l *Loop) miss(err error) {
	if l.collect && err != nil {
		l.missed = append(l.missed, err)
	}
}

// missHeld records why a held cycle did nothing.
func (l *Loop) missHeld() {
	if !l.collect {
		return // Expired logs, so Run must not ask more often than it did
	}
	if l.Expired() {
		l.miss(fmt.Errorf("this host expired on %s: syncing is held", l.Cfg.ExpiresAt))
		return
	}
	l.miss(errors.New("syncing is held: a foreign writer is active"))
}

// missPull records a failed pull, except on a remote that has no branch yet:
// there is nothing to pull there, and the push that follows makes it.
func (l *Loop) missPull(repo *gitwt.Repo, err error) {
	if !l.collect {
		return // asking the remote again is only worth it for Once
	}
	sha, lerr := repo.LsRemoteHead(l.Branch)
	switch {
	case lerr != nil:
		l.miss(unreachedError{fmt.Errorf("pull: %w", err)})
	case sha != "":
		l.miss(fmt.Errorf("pull: %w", err))
	}
}

// denylistBlocks reports that the denylist policy stops every commit, which is
// not the same as holding single notes back.
func denylistBlocks(cfg config.Config) bool {
	if !cfg.Scrub {
		return false
	}
	_, err := loadDenylist(cfg)
	if errors.Is(err, fs.ErrNotExist) {
		return cfg.RequireDenylist
	}
	return err != nil
}
