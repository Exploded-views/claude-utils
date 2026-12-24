package sync

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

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
	return newPathGuard(l.Cfg).Err(errors.Join(errs...))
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
	if sha, lerr := repo.LsRemoteHead(l.Branch); lerr == nil && sha == "" {
		return
	}
	l.miss(fmt.Errorf("pull: %w", err))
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
