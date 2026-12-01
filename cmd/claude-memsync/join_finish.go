package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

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
	gone     []agecrypt.RemovedRecipient
	attrs    []agecrypt.AttrsFile // the .gitattributes files, when they differ from the pin
	attrsAt  string               // the last commit that touched them
	attrsNew bool                 // they differ from the pinned state (committed)
	relab    map[string]string    // key -> its old label, for a key whose label changed
	notIn    bool                 // this host's key is not a recipient yet
	ran      bool
	accepted bool
	pinMoved bool
	failed   bool
}

// causeOf is the part of a problem before its parenthesised detail.
func causeOf(problem string) string { return strings.SplitN(problem, " (", 2)[0] }

func isRecoveryKey(key string, recovery []string) bool {
	for _, r := range recovery {
		if f := strings.Fields(r); len(f) > 0 && f[0] == key {
			return true
		}
	}
	return false
}

// finishLabel is how a pending recipient's line is described. "recovery" is
// shown only for a key this host's config names as a recovery key: a
// `# recovery` comment is written by whoever can write the remote.
func finishLabel(r agecrypt.PendingRecipient, recovery []string) string {
	switch {
	case isRecoveryKey(r.Key, recovery):
		return "recovery"
	case r.Desc == "recovery":
		return "recovery (comment only)"
	case r.Desc == "":
		return "unlabelled"
	}
	return r.Desc
}

func goneLabel(r agecrypt.RemovedRecipient, recovery []string) string {
	switch {
	case isRecoveryKey(r.Key, recovery):
		return "recovery"
	case r.Label != "":
		return "host:" + r.Label
	}
	return "unlabelled"
}

// finishDigest is a hash (128 bits, 32 hex characters) of exactly what the
// preview shows: for every repo with a pending set, in name order, each
// recipient's key, the label shown and the label the pin will record, whether
// it is new or this host's own, each pinned key that is gone, and, when the
// .gitattributes files differ from the pinned state, each file with the hash
// of its content. A repo with nothing pending contributes nothing.
func finishDigest(plans []*finishPlan) string {
	h := sha256.New()
	io.WriteString(h, "claude-memsync join finish v2\n")
	for _, p := range plans {
		if !p.pending {
			continue
		}
		fmt.Fprintf(h, "repo %q\n", p.name)
		rs := append([]agecrypt.PendingRecipient(nil), p.list...)
		sort.Slice(rs, func(i, k int) bool { return rs[i].Key < rs[k].Key })
		for _, r := range rs {
			fmt.Fprintf(h, "key %q %q pin=%q new=%t own=%t\n", r.Key, finishLabel(r, p.cfg.RecoveryRecipients), r.Label, r.New, r.Own)
		}
		for _, r := range p.gone { // sorted by key
			fmt.Fprintf(h, "gone %q %q\n", r.Key, goneLabel(r, p.cfg.RecoveryRecipients))
		}
		// The attributes state is bound for every pending repo, changed or not,
		// so deleting every .gitattributes cannot leave the digest as it was.
		fmt.Fprintf(h, "attrs changed=%t files=%d\n", p.attrsNew, len(p.attrs))
		for _, f := range p.attrs {
			fmt.Fprintf(h, "attrs %q %s\n", f.Path, f.Hash)
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// finishSnapshot brings one repo up to date with origin and reads its pending
// recipient set. Called with the repo's lock held. A problem blocks every repo.
func finishSnapshot(p *finishPlan) {
	p.pending, p.list, p.gone, p.attrs, p.attrsNew, p.attrsAt, p.notIn, p.problem, p.relab = false, nil, nil, nil, false, "", false, "", nil
	repo := gitwt.New(p.cfg.SyncDir)
	if err := agecrypt.SyncFromOrigin(repo); err != nil {
		p.problem = fmt.Sprintf("cannot sync (%v)", err)
		return
	}
	list, _, err := agecrypt.PendingRecipients(repo)
	var gone []agecrypt.RemovedRecipient
	if err == nil {
		gone, err = agecrypt.RemovedRecipients(repo)
	}
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			p.problem = fmt.Sprintf("no pinned set or no recipients file (%v)", err)
		} else {
			p.problem = fmt.Sprintf("recipient file does not parse (%v)", err)
		}
		return
	}
	own := false
	for _, r := range list {
		own = own || r.Own
	}
	if !own {
		if key, kerr := agecrypt.IdentityRecipient(agecrypt.IdentityPath(repo)); kerr == nil {
			for _, r := range gone {
				if r.Key == key {
					p.problem = "this host's own key is not in the pending set (do not accept it: this host would not be able to read the repo)"
					return
				}
			}
		}
		p.notIn = true // never pinned either: a member has not admitted this host here yet
		return
	}
	if u, _ := agecrypt.Unreviewed(repo); !u {
		return // nothing pending: left alone
	}
	// Everything below that the table prints comes from the remote: refuse
	// control, format and bidi characters before anything is shown.
	files, ferr := agecrypt.AttrsFiles(repo)
	if ferr != nil {
		p.problem = fmt.Sprintf("cannot read the .gitattributes files (%v)", ferr)
		return
	}
	for _, f := range files {
		if !printableText(f.Path) {
			p.problem = fmt.Sprintf("unprintable text from the remote (in a .gitattributes path: %q)", f.Path)
			return
		}
	}
	for _, r := range list {
		if !printableText(r.Desc) || !printableText(r.Label) {
			p.problem = fmt.Sprintf("unprintable text from the remote (in a recipient label: %q)", r.Desc+" "+r.Label)
			return
		}
	}
	for _, r := range gone {
		if !printableText(r.Label) {
			p.problem = fmt.Sprintf("unprintable text from the remote (in a pinned label: %q)", r.Label)
			return
		}
	}
	ch, changed := agecrypt.AttrsChanged(repo)
	if changed && ch.Uncommitted {
		p.problem = fmt.Sprintf("uncommitted .gitattributes change (review `git -C %s diff -- .gitattributes` and `git -C %s status`, commit or discard it, then run this again)", repo.Dir, repo.Dir)
		return
	}
	if !printableText(ch.Commit) {
		p.problem = fmt.Sprintf("unprintable text from the remote (in a commit name: %q)", ch.Commit)
		return
	}
	p.attrs, p.attrsNew, p.attrsAt = files, changed, ch.Commit
	p.relab = map[string]string{}
	goneBy := map[string]agecrypt.RemovedRecipient{}
	for _, g := range gone {
		goneBy[g.Key] = g
	}
	for _, r := range list {
		if g, ok := goneBy[r.Key]; ok && r.New {
			p.relab[r.Key] = goneLabel(g, p.cfg.RecoveryRecipients)
		}
	}
	p.pending, p.list, p.gone = true, list, gone
}

// printableText is false for text that must not reach a terminal: invalid
// UTF-8, and any control, format (bidi included), unassigned or private-use
// character, or a space other than ' '.
func printableText(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r != ' ' && !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// cleanText is s with every character printableText refuses shown as '?', for
// text that may carry something the remote wrote (a git error, say).
func cleanText(s string) string {
	return strings.Map(func(r rune) rune {
		if r == utf8.RuneError || (r != ' ' && !unicode.IsPrint(r)) {
			return '?'
		}
		return r
	}, s)
}

// joinFinish is `join finish --all [--confirm <digest>]`, run on the new host
// after a member accepted it. Without --confirm it pulls every routed repo
// (fast-forward only) and shows the pending recipient sets in one table with a
// digest; it pins nothing. With the digest of that table it accepts every set,
// each by the code of `recipients accept --yes`, but only if nothing at all is
// wrong and the set it finds after pulling again has the same digest. A repo
// with nothing pending is skipped and reported, as `join accept --all` skips a
// repo with no request; if no repo has anything pending there is nothing to
// finish. A repo this host is not admitted to yet is reported and fails the run.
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
	var cut bool       // an interrupt arrived before every repo was read
	err = withSyncLocksStopping(stderr, dirs, func() error {
		var causes []string
		for _, p := range cands {
			if syncInterrupted.Load() {
				cut = true
				return nil
			}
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
		// interrupted or one fails.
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
			repo := gitwt.New(p.cfg.SyncDir)
			if err := recipientsAcceptor(p.cfg)(repo); err != nil {
				stopped, p.failed = p.name, true
				// Say what the pin really is now: PinCurrent writes the recipients
				// pin, then the attributes pin, and the re-encryption comes last.
				left, removed, perr := agecrypt.PendingRecipients(repo)
				recipientsMoved := perr == nil && removed == 0
				for _, r := range left {
					recipientsMoved = recipientsMoved && !r.New
				}
				u, _ := agecrypt.Unreviewed(repo)
				switch {
				case recipientsMoved && !u:
					p.pinMoved = true
					p.status = fmt.Sprintf("pinned, but the re-encryption failed (%v): the pin moved and HEAD is still encrypted to the old set; check `claude-memsync status` before syncing", err)
				case recipientsMoved:
					p.pinMoved = true
					p.status = fmt.Sprintf("the recipients pin moved but the attributes pin was not written (%v); review this repo, then run `claude-memsync recipients accept --yes --repo %s`", err, p.name)
				default:
					p.status = fmt.Sprintf("refused (%v)", err)
				}
				continue
			}
			p.accepted, p.pinMoved = true, true
			switch {
			case p.cfg.ReadOnly:
				p.status = "accepted (pinned only: this host is read-only and never commits)"
			case agecrypt.CheckKeyed(repo) != nil:
				p.status = "accepted (pinned only: this host cannot read the repo yet; a member host re-encrypts it)"
			default:
				p.status = "accepted (pinned and re-encrypted; syncing resumes on the next cycle)"
			}
		}
		return nil
	})
	for _, p := range cands {
		if p.notIn {
			p.status = "not admitted yet (this host's key is not a recipient here; ask a member host to run `join accept` for it, then run this again)"
		}
	}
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
		fmt.Fprintf(stderr, "join finish --all: %s\n", cleanText(err.Error()))
		if errors.Is(err, lock.ErrHeld) {
			fmt.Fprintln(stderr, "the daemon is running on a sync dir; run `claude-memsync stop`, then this command, then `claude-memsync start`")
		}
		return 1
	}

	switch {
	case cut:
		printFinishLines(stdout, plans)
		fmt.Fprintln(stderr, "join finish --all: interrupted before every repo was read; nothing was accepted")
		return 1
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
		fmt.Fprintf(stderr, "join finish --all: refusing every repo, blocked by %s; nothing was accepted. Fix that, then run this again.\n", blocked)
		return 1
	case !anyPending(cands):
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
		if anyNotIn(cands) {
			fmt.Fprintln(stdout, "some repo does not admit this host yet (see above); the exit code is 1 until it does")
		}
		fmt.Fprintf(stdout, "compare these keys with `claude-memsync join list` and `recipients list` on a member host; if every key and .gitattributes file is expected, accept them all with:\n  claude-memsync join finish --all --confirm %s\n", digest)
		if anyNotIn(cands) {
			return 1
		}
		return 0
	}
	// --confirm with the right digest: report what was accepted.
	printFinishLines(stdout, plans)
	code := 0
	if anyNotIn(cands) {
		code = 1
	}
	var moved, left []string
	for _, p := range cands {
		if p.pinMoved {
			moved = append(moved, p.name)
		}
		if p.pending && !p.accepted {
			left = append(left, p.name+" ("+causeOf(p.status)+")")
			code = 1
		}
	}
	if len(left) > 0 {
		m := "none"
		if len(moved) > 0 {
			m = strings.Join(moved, ", ")
		}
		fmt.Fprintf(stderr, "join finish --all: stopped: pins moved: %s; not accepted: %s. Run the preview again to see what is left.\n", m, strings.Join(left, ", "))
	}
	return code
}

func anyPending(plans []*finishPlan) bool {
	for _, p := range plans {
		if p.pending {
			return true
		}
	}
	return false
}

func anyNotIn(plans []*finishPlan) bool {
	for _, p := range plans {
		if p.notIn {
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
		fmt.Fprintf(w, "%s: %s\n", p.name, cleanText(st))
	}
}

// printFinishTable is the preview: one table across repos (the pending keys,
// then the pinned keys that are gone), the .gitattributes state where it
// differs from the pinned one, then a line for each repo with nothing pending.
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
			if old, ok := p.relab[r.Key]; ok {
				tags = append(tags, "relabelled (was "+old+")")
			} else if r.New {
				tags = append(tags, "new")
			}
			if r.Own {
				tags = append(tags, "this host")
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", p.name, agecrypt.GroupFingerprint(r.Fingerprint), finishLabel(r, p.cfg.RecoveryRecipients), strings.Join(tags, ", "))
		}
		for _, r := range p.gone {
			if _, ok := p.relab[r.Key]; ok {
				continue // shown once, on the key's own row
			}
			fmt.Fprintf(w, "%s\t%s\t%s\tremoved (pinned, gone upstream)\n", p.name, agecrypt.GroupFingerprint(r.Fingerprint), goneLabel(r, p.cfg.RecoveryRecipients))
		}
	}
	for _, p := range plans {
		if !p.pending || !p.attrsNew {
			continue
		}
		at := ""
		if p.attrsAt != "" {
			at = ", last changed in " + p.attrsAt
		}
		fmt.Fprintf(w, "%s: .gitattributes differs from the state pinned with the recipients (committed%s); review it with `git -C %s log -p -- .gitattributes`. It is expected on a first join (the repo's own filter lines arrive with the first pull); anywhere else find out who changed it\n", p.name, at, p.cfg.SyncDir)
		if len(p.attrs) == 0 {
			fmt.Fprintf(w, "%s: no .gitattributes files\n", p.name)
		}
		for _, f := range p.attrs {
			fmt.Fprintf(w, "%s: %s sha256 %s\n", p.name, f.Path, f.Hash[:16])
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
		fmt.Fprintf(w, "%s: %s\n", p.name, cleanText(st))
	}
}
