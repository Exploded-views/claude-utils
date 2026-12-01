package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/MarimerLLC/claude-utils/internal/agecrypt"
	"github.com/MarimerLLC/claude-utils/internal/config"
	"github.com/MarimerLLC/claude-utils/internal/gitwt"
	"github.com/MarimerLLC/claude-utils/internal/lock"
)

// finishAcceptHook lets tests see (and interrupt) the accept of each repo.
var finishAcceptHook func(repo string)

// finishPlan is what `join finish --all` found in one routed repo.
type finishPlan struct {
	name     string
	cfg      config.Config
	status   string // the repo's line; "" until it is settled
	problem  string // why this repo blocks the whole set; "" when it does not
	pending  bool   // has an unreviewed recipient set that can be accepted
	list     []agecrypt.PendingRecipient
	removed  int
	ran      bool
	accepted bool
	failed   bool
}

// causeOf is the part of a problem before its parenthesised detail.
func causeOf(problem string) string { return strings.SplitN(problem, " (", 2)[0] }

// finishLabel is how a pending recipient's line is described.
func finishLabel(r agecrypt.PendingRecipient) string {
	if r.Desc == "" {
		return "unlabelled"
	}
	return r.Desc
}

// finishDigest is a short hash of exactly what the preview shows: for every
// repo with a pending set, in name order, each recipient's key, description
// and whether it is new or this host's own (in key order), and the count of
// pinned keys that are gone. A repo with nothing pending contributes nothing.
func finishDigest(plans []*finishPlan) string {
	h := sha256.New()
	io.WriteString(h, "claude-memsync join finish v1\n")
	for _, p := range plans {
		if !p.pending {
			continue
		}
		fmt.Fprintf(h, "repo %q\n", p.name)
		rs := append([]agecrypt.PendingRecipient(nil), p.list...)
		sort.Slice(rs, func(i, k int) bool { return rs[i].Key < rs[k].Key })
		for _, r := range rs {
			fmt.Fprintf(h, "key %q %q new=%t own=%t\n", r.Key, finishLabel(r), r.New, r.Own)
		}
		fmt.Fprintf(h, "removed %d\n", p.removed)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// finishSnapshot brings one repo up to date with origin and reads its pending
// recipient set. Called with the repo's lock held. A problem blocks every repo.
func finishSnapshot(p *finishPlan) {
	p.pending, p.list, p.removed, p.problem = false, nil, 0, ""
	repo := gitwt.New(p.cfg.SyncDir)
	if err := agecrypt.SyncFromOrigin(repo); err != nil {
		p.problem = fmt.Sprintf("cannot sync (%v)", err)
		return
	}
	if u, _ := agecrypt.Unreviewed(repo); !u {
		return // nothing pending: left alone
	}
	if _, changed := agecrypt.AttrsChanged(repo); changed {
		p.problem = fmt.Sprintf("unreviewed .gitattributes change (review it with `git -C %s log -p -- .gitattributes`, then run `claude-memsync recipients accept --yes` in that repo yourself)", repo.Dir)
		return
	}
	list, removed, err := agecrypt.PendingRecipients(repo)
	if err != nil {
		p.problem = fmt.Sprintf("recipient file does not parse (%v)", err)
		return
	}
	own := false
	for _, r := range list {
		own = own || r.Own
	}
	if !own {
		p.problem = "this host's own key is not in the pending set (do not accept it: this host would not be able to read the repo)"
		return
	}
	p.pending, p.list, p.removed = true, list, removed
}

// joinFinish is `join finish --all [--confirm <digest>]`, run on the new host
// after a member accepted it. Without --confirm it pulls every routed repo and
// shows the pending recipient sets in one table with a digest; it pins nothing.
// With the digest of that table it accepts every set, each by the code of
// `recipients accept --yes`, but only if nothing at all is wrong and the set it
// finds after pulling again has the same digest. A repo with nothing pending is
// skipped and reported, as `join accept --all` skips a repo with no request; if
// no repo has anything pending there is nothing to finish.
func joinFinish(stdout, stderr io.Writer, sel repoSel, all bool, confirm string) int {
	if !all {
		fmt.Fprintf(stderr, "join finish: needs --all\n%s\n", joinUsage)
		return 2
	}
	if sel.Repo != "" || sel.Config != "" {
		fmt.Fprintln(stderr, "join: --all does not go with --repo or --config")
		return 2
	}
	path, ok, err := resolveRoutesPath(sel.Routes)
	if err != nil || !ok {
		fmt.Fprintln(stderr, "join: --all needs a routes file")
		return 1
	}
	set, err := loadRouted(path)
	if err != nil {
		fmt.Fprintln(stderr, "join:", err)
		return 1
	}
	confirm = strings.ToLower(strings.TrimSpace(confirm))

	var plans, cands []*finishPlan
	var dirs []string
	for _, n := range set.names() {
		p := &finishPlan{name: n, cfg: set.Cfgs[n]}
		plans = append(plans, p)
		repo := gitwt.New(p.cfg.SyncDir)
		switch {
		case !repo.IsRepo():
			p.status = "skipped (missing: not a git clone)"
		case !agecrypt.Enabled(repo):
			p.status = "skipped (unencrypted)"
		default:
			cands = append(cands, p)
			dirs = append(dirs, p.cfg.SyncDir)
		}
	}
	if len(cands) == 0 {
		printFinishLines(stdout, plans)
		fmt.Fprintln(stderr, "join finish --all: nothing to finish: no encrypted repo on this host")
		return 1
	}

	var digest string  // of the set found under the locks
	var blocked string // the problems, when the set cannot be accepted
	var stale bool     // --confirm named another digest
	err = withSyncLocksStopping(stderr, dirs, func() error {
		var causes []string
		for _, p := range cands {
			finishSnapshot(p)
			if p.problem != "" {
				causes = append(causes, p.name+": "+causeOf(p.problem))
			}
		}
		if len(causes) > 0 {
			blocked = strings.Join(causes, ", ")
			return nil
		}
		digest = finishDigest(cands)
		if confirm == "" || confirm != digest {
			stale = confirm != ""
			return nil
		}
		// The set is the one that was reviewed: accept it, repo by repo, until
		// interrupted.
		stopped := ""
		for _, p := range cands {
			if !p.pending {
				continue
			}
			switch {
			case syncInterrupted.Load():
				p.status = "not run (interrupted)"
				continue
			case stopped != "":
				p.status = "not run (stopped after " + stopped + " failed)"
				continue
			}
			p.ran = true
			if finishAcceptHook != nil {
				finishAcceptHook(p.name)
			}
			if err := recipientsAcceptor(p.cfg)(gitwt.New(p.cfg.SyncDir)); err != nil {
				p.status, p.failed, stopped = fmt.Sprintf("refused (%v)", err), true, p.name
				continue
			}
			p.status, p.accepted = "accepted (pinned and re-encrypted; syncing resumes on the next cycle)", true
		}
		return nil
	})
	if err != nil {
		why := "not run (" + err.Error() + ")"
		if errors.Is(err, errInterrupted) {
			why = "not run (interrupted)"
		}
		for _, p := range cands {
			if p.status == "" && !p.ran {
				p.status, p.failed = why, true
			}
		}
		printFinishLines(stdout, plans)
		fmt.Fprintf(stderr, "join finish --all: %v\n", err)
		if errors.Is(err, lock.ErrHeld) {
			fmt.Fprintln(stderr, "the daemon is running on a sync dir; run `claude-memsync stop`, then this command, then `claude-memsync start`")
		}
		return 1
	}

	switch {
	case blocked != "":
		// Every repo is refused, with the real cause named on each line.
		for _, p := range cands {
			switch {
			case p.problem != "":
				p.status = p.problem
			case p.pending:
				p.status = "not accepted (blocked by " + blocked + ")"
			}
		}
		printFinishLines(stdout, plans)
		fmt.Fprintf(stderr, "join finish --all: refusing every repo, blocked by %s; nothing was accepted. Fix that (or review and accept that repo yourself with `claude-memsync recipients accept --yes`), then run this again.\n", blocked)
		return 1
	case digest != "" && !anyPending(cands):
		printFinishLines(stdout, plans)
		fmt.Fprintln(stderr, "join finish --all: nothing to finish: no repo has a recipient set waiting for review (has the member accepted this host, and have the repos been pulled?)")
		return 1
	case stale:
		for _, p := range cands {
			if p.pending {
				p.status = "not accepted (the pending set changed since the preview)"
			}
		}
		printFinishLines(stdout, plans)
		fmt.Fprintf(stderr, "join finish --all: the pending set now has digest %s, not %s: nothing was accepted; re-run `claude-memsync join finish --all` for a new preview and compare it again.\n", digest, confirm)
		return 1
	case confirm == "":
		printFinishTable(stdout, plans)
		fmt.Fprintf(stdout, "digest: %s\n", digest)
		fmt.Fprintf(stdout, "compare these keys with `claude-memsync join list` and `recipients list` on a member host; if every key is expected, accept them all with:\n  claude-memsync join finish --all --confirm %s\n", digest)
		return 0
	}
	// --confirm with the right digest: report what was accepted.
	printFinishLines(stdout, plans)
	for _, p := range plans {
		if p.failed {
			return 1
		}
		if p.pending && !p.accepted {
			return 1
		}
	}
	return 0
}

func anyPending(plans []*finishPlan) bool {
	for _, p := range plans {
		if p.pending {
			return true
		}
	}
	return false
}

// printFinishLines is one line per repo: what happened to it.
func printFinishLines(w io.Writer, plans []*finishPlan) {
	for _, p := range plans {
		st := p.status
		if st == "" {
			st = "nothing pending (skipped)"
		}
		fmt.Fprintf(w, "%s: %s\n", p.name, st)
	}
}

// printFinishTable is the preview: one table across repos, then a line for
// each repo that has nothing pending.
func printFinishTable(w io.Writer, plans []*finishPlan) {
	fmt.Fprintln(w, "repo\tfingerprint\tlabel\tnotes")
	for _, p := range plans {
		if !p.pending {
			continue
		}
		rs := append([]agecrypt.PendingRecipient(nil), p.list...)
		sort.Slice(rs, func(i, k int) bool { return rs[i].Fingerprint < rs[k].Fingerprint })
		for _, r := range rs {
			var tags []string
			if r.New {
				tags = append(tags, "new")
			}
			if r.Own {
				tags = append(tags, "this host")
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", p.name, agecrypt.GroupFingerprint(r.Fingerprint), finishLabel(r), strings.Join(tags, ", "))
		}
		if p.removed > 0 {
			fmt.Fprintf(w, "%s: %d pinned key(s) are gone from the new set\n", p.name, p.removed)
		}
	}
	for _, p := range plans {
		if p.pending {
			continue
		}
		st := p.status
		if st == "" {
			st = "nothing pending (skipped)"
		}
		fmt.Fprintf(w, "%s: %s\n", p.name, st)
	}
}
