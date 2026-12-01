package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MarimerLLC/claude-utils/internal/config"
	"github.com/MarimerLLC/claude-utils/internal/related"
	"github.com/MarimerLLC/claude-utils/internal/route"
	"github.com/MarimerLLC/claude-utils/internal/scrub"
	"github.com/MarimerLLC/claude-utils/internal/secretcmd"
)

// relatedOpener reads the related clones: plaintext as it is, an age-encrypted
// clone decrypted with this host's identity when it is one of its recipients;
// otherwise the clone is "not readable on this host".
var relatedOpener related.Opener = ageOpener{}

// relCtx is routes.json plus its registry.
type relCtx struct {
	set     *routedSet
	reg     *related.Registry
	acc     *related.Accepted
	checker related.Checker
	vis     *ghVisibility
	root    string
	timeout time.Duration
	maxMB   int
	stderr  io.Writer
}

// acceptedPath is this host's pin of the registry edges it trusts.
func acceptedPath(routesPath string) string {
	return filepath.Join(filepath.Dir(routesPath), "related-accepted.json")
}

// active splits the registry: the edges the policy allows and this host has
// accepted, the allowed ones still waiting for an accept, and the refused ones.
func (rc *relCtx) active() (ok, pending []related.Edge, refused []related.Refusal) {
	allowed, refused := rc.reg.Active(rc.checker)
	ok, pending = rc.acc.Split(allowed)
	return ok, pending, refused
}

// remoteName is the repo name relations use for the routes.json entry key:
// its "remote" field, else the basename of its config's remote URL, else the key.
func (s *routedSet) remoteName(key string) string {
	if r := s.File.Repos[key].Remote; r != "" {
		return r
	}
	if cfg, ok := s.Cfgs[key]; ok && cfg.RemoteURL != "" {
		base := strings.TrimSuffix(strings.TrimRight(cfg.RemoteURL, "/"), ".git")
		if i := strings.LastIndexAny(base, "/:\\"); i >= 0 {
			base = base[i+1:]
		}
		if base != "" {
			return strings.ToLower(base)
		}
	}
	return key
}

// localKey finds the routes.json key of the repo with this remote name.
func (s *routedSet) localKey(remote string) (string, bool) {
	for _, k := range s.File.RepoNames() {
		if s.remoteName(k) == remote {
			return k, true
		}
	}
	return "", false
}

// lookupNode feeds the policy the kind and client routes.json declares.
func (s *routedSet) lookupNode(remote string) (related.Node, bool) {
	k, ok := s.localKey(remote)
	if !ok {
		return related.Node{}, false
	}
	r := s.File.Repos[k]
	return related.Node{Name: remote, Kind: r.Kind, Client: r.Client}, true
}

func loadRelCtx(routesFlag string) (*relCtx, error) {
	path, ok, err := resolveRoutesPath(routesFlag)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("related projects need a routes file (--routes, $%s or ~/.config/claude-memsync/routes.json)", routesEnv)
	}
	set, err := loadRouted(path)
	if err != nil {
		return nil, err
	}
	return relCtxFromSet(path, set)
}

// relCtxFromSet is the rest of loadRelCtx, for a routes set already loaded.
func relCtxFromSet(path string, set *routedSet) (*relCtx, error) {
	if set.File.Registry == "" {
		return nil, fmt.Errorf("%s has no \"registry\" (the directory of the registry repo)", path)
	}
	regDir := route.ExpandHome(set.File.Registry)
	reg, err := related.LoadRegistry(regDir)
	if err != nil {
		return nil, err
	}
	acc, err := related.LoadAccepted(acceptedPath(path))
	if err != nil {
		return nil, fmt.Errorf("related-accepted.json: %w", err)
	}
	vis := newGHVisibility(set)
	rc := &relCtx{set: set, reg: reg, acc: acc, stderr: io.Discard, vis: vis,
		checker: related.Checker{Lookup: set.lookupNode, Visible: vis}}
	rc.maxMB = set.File.RelatedMaxMB
	if n := set.File.RelatedFetchTimeoutSec; n > 0 {
		rc.timeout = time.Duration(n) * time.Second
	}
	rc.root = set.relatedRoot()
	if err := rc.checkRoot(); err != nil {
		return nil, err
	}
	if h := set.File.RelatedMaxStaleHours; h > 0 {
		if h > 24 {
			h = 24 // the cap: an older verdict never serves
		}
		vis.maxStale = time.Duration(h) * time.Hour
	}
	vis.cachePath = filepath.Join(rc.root, ".state", "visibility.json")
	return rc, nil
}

// relatedRoot is where the read clones of related repos live: relatedRoot of
// routes.json, else a "related" dir beside the registry; "" with neither.
func (s *routedSet) relatedRoot() string {
	if root := route.ExpandHome(s.File.RelatedRoot); root != "" {
		return root
	}
	if s.File.Registry == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(filepath.Clean(route.ExpandHome(s.File.Registry))), "related")
}

// loadRelCtxHook is loadRelCtx for the hook paths: the visibility check is
// offline (cached verdicts only, no token command, no network), and a missing
// or stale verdict is reported once on warn.
func loadRelCtxHook(routesFlag string, warn func(string)) (*relCtx, error) {
	path, ok, err := resolveRoutesPath(routesFlag)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("related projects need a routes file (--routes, $%s or ~/.config/claude-memsync/routes.json)", routesEnv)
	}
	set, err := loadRoutedWith(path, loadConfigHook)
	if err != nil {
		return nil, err
	}
	return relCtxHookFromSet(path, set, warn)
}

// relCtxHookFromSet is the hook's related context for a routes set the hook
// loaded without the trust check. The offline visibility check looks at the
// primary repo's token source (is one named?) and API URL (which git host is
// allowed), so it is given that repo's config exactly as the file holds it
// (config.Load: no trust check, so no git, and nothing is stripped), and it has
// no way to build an API client (build is nil, and offline never asks for one):
// no token command, token file or app is ever run or read. A file nobody
// trusts can therefore only make this check stricter (a token source named: a
// cached verdict is required) or change the host it allows for a related
// repo's remote; it cannot run anything.
func relCtxHookFromSet(path string, set *routedSet, warn func(string)) (*relCtx, error) {
	var raw config.Config
	name, havePrimary := set.primaryName()
	if havePrimary {
		var err error
		if raw, err = config.Load(route.ExpandHome(set.File.Repos[name].Config)); err != nil {
			return nil, fmt.Errorf("repo %q: %w", name, err)
		}
	}
	rc, err := relCtxFromSet(path, set)
	if err != nil {
		return nil, err
	}
	if havePrimary {
		rc.vis.cfg, rc.vis.hasCfg = raw, true
	}
	rc.vis.build = nil // offline: structurally unable to build a client
	rc.vis.offline = true
	rc.vis.quick = true
	rc.vis.warn = warn
	return rc, nil
}

// checkRoot keeps the related root out of every tree the daemon mirrors or
// watches: it may neither lie inside a sync dir, the registry or ~/.claude, nor
// contain one. Both sides are resolved through symlinks first.
func (rc *relCtx) checkRoot() error {
	root, err := resolvePath(rc.root)
	if err != nil {
		return err
	}
	rc.root = root
	var guarded []string
	for _, cfg := range rc.set.Cfgs {
		guarded = append(guarded, cfg.SyncDir, cfg.ClaudeProjectsDir)
	}
	guarded = append(guarded, route.ExpandHome(rc.set.File.Registry))
	home, _ := os.UserHomeDir()
	if home != "" {
		guarded = append(guarded, filepath.Join(home, ".claude"))
	}
	for _, g := range guarded {
		if g == "" {
			continue
		}
		ga, err := resolvePath(g)
		if err != nil {
			continue
		}
		if inside(root, ga) || inside(ga, root) {
			return fmt.Errorf("relatedRoot %s overlaps %s, which is synced or read by Claude; read clones must live elsewhere", root, ga)
		}
	}
	return nil
}

// resolvePath makes p absolute and resolves symlinks in its longest existing
// prefix, so a path that does not exist yet still compares truthfully.
func resolvePath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	rest := ""
	cur := abs
	for {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(r, rest), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

// inside reports whether p is dir or below it.
func inside(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// parseInterspersed parses flags that may come after positional arguments.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) > 0 {
			pos = append(pos, args[0])
			args = args[1:]
		}
	}
	return pos, nil
}

func runRelate(args []string) int { return relateCmd(os.Stdout, os.Stderr, args) }

func relateCmd(stdout, stderr io.Writer, args []string) int {
	fs := flag.NewFlagSet("relate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	routesFlag := fs.String("routes", "", "path to routes.json")
	read := fs.Bool("read", false, "read-only fetch clone")
	join := fs.Bool("join", false, "this host must join the related repo fully")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) != 2 || *read == *join {
		fmt.Fprintln(stderr, "usage: claude-memsync relate <repo> <related-repo> --read|--join [--routes FILE]")
		return 2
	}
	mode := related.ModeRead
	if *join {
		mode = related.ModeJoin
	}
	rc, err := loadRelCtx(*routesFlag)
	if err != nil {
		fmt.Fprintln(stderr, "relate:", err)
		return 1
	}
	if syncDirReadOnly(rc.reg.Dir) {
		fmt.Fprintln(stderr, "relate: this host is a read-only member of the registry and never commits; run it on a writable host")
		return 1
	}
	if err := rc.reg.Relate(rc.checker, pos[0], pos[1], mode); err != nil {
		fmt.Fprintln(stderr, "relate: refused:", err)
		return 1
	}
	if err := rc.reg.Save(fmt.Sprintf("relate: %s -> %s (%s)", pos[0], pos[1], mode)); err != nil {
		fmt.Fprintln(stderr, "relate:", err)
		return 1
	}
	rc.acc.Add(related.Edge{From: pos[0], To: pos[1], Mode: mode})
	if err := rc.acc.Save(); err != nil {
		fmt.Fprintln(stderr, "relate:", err)
		return 1
	}
	fmt.Fprintf(stdout, "%s -> %s (%s) recorded in the registry and accepted on this host\n", pos[0], pos[1], mode)
	return 0
}

func runUnrelate(args []string) int { return unrelateCmd(os.Stdout, os.Stderr, args) }

func unrelateCmd(stdout, stderr io.Writer, args []string) int {
	fs := flag.NewFlagSet("unrelate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	routesFlag := fs.String("routes", "", "path to routes.json")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) != 2 {
		fmt.Fprintln(stderr, "usage: claude-memsync unrelate <repo> <related-repo> [--routes FILE]")
		return 2
	}
	rc, err := loadRelCtx(*routesFlag)
	if err != nil {
		fmt.Fprintln(stderr, "unrelate:", err)
		return 1
	}
	if syncDirReadOnly(rc.reg.Dir) {
		fmt.Fprintln(stderr, "unrelate: this host is a read-only member of the registry and never commits; run it on a writable host")
		return 1
	}
	if !rc.reg.Unrelate(pos[0], pos[1]) {
		fmt.Fprintf(stderr, "unrelate: no relation %s -> %s\n", pos[0], pos[1])
		return 1
	}
	if err := rc.reg.Save(fmt.Sprintf("unrelate: %s -> %s", pos[0], pos[1])); err != nil {
		fmt.Fprintln(stderr, "unrelate:", err)
		return 1
	}
	rc.acc.Remove(pos[0], pos[1])
	_ = rc.acc.Save()
	fmt.Fprintf(stdout, "%s -> %s removed from the registry (a fetched clone stays until you delete it)\n", pos[0], pos[1])
	return 0
}

func runRelated(args []string) int { return relatedCmd(os.Stdout, os.Stderr, args) }

func relatedCmd(stdout, stderr io.Writer, args []string) int {
	if len(args) > 0 {
		switch args[0] {
		case "sync":
			return relatedSyncCmd(stdout, stderr, args[1:])
		case "context":
			return relatedContextCmd(stdout, stderr, args[1:])
		case "accept":
			return relatedAcceptCmd(stdout, stderr, args[1:])
		case "suggest":
			return relatedSuggestCmd(stdout, stderr, args[1:])
		case "dismiss":
			return relatedDismissCmd(stdout, stderr, args[1:])
		}
	}
	fs := flag.NewFlagSet("related", flag.ContinueOnError)
	fs.SetOutput(stderr)
	routesFlag := fs.String("routes", "", "path to routes.json")
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) > 1 {
		fmt.Fprintln(stderr, "usage: claude-memsync related [<repo>] | related sync | related context --project DIR | related suggest | related accept | related dismiss")
		return 2
	}
	rc, err := loadRelCtx(*routesFlag)
	if err != nil {
		fmt.Fprintln(stderr, "related:", err)
		return 1
	}
	edges, pending, refused := rc.active()
	n := 0
	for _, e := range pending {
		if len(pos) == 1 && e.From != pos[0] {
			continue
		}
		n++
		fmt.Fprintf(stdout, "%s -> %s (%s): %s\n", e.From, e.To, e.Mode, pendingNote)
	}
	for _, e := range edges {
		if len(pos) == 1 && e.From != pos[0] {
			continue
		}
		n++
		fmt.Fprintf(stdout, "%s -> %s (%s)%s\n", e.From, e.To, e.Mode, rc.stateNote(e))
	}
	for _, r := range refused {
		if len(pos) == 1 && r.Edge.From != pos[0] {
			continue
		}
		fmt.Fprintf(stdout, "%s -> %s (%s): refused, ignored: %v\n", r.Edge.From, r.Edge.To, r.Edge.Mode, r.Err)
	}
	if n == 0 && len(refused) == 0 && len(pending) == 0 {
		fmt.Fprintln(stdout, "no relations")
	}
	return 0
}

// stateNote says what this host has of an edge.
func (rc *relCtx) stateNote(e related.Edge) string {
	if _, ok := rc.set.localKey(e.To); ok {
		return ": joined on this host"
	}
	if e.Mode == related.ModeJoin {
		return ": join needed"
	}
	c, err := related.NewReadClone(rc.root, e.To, "")
	switch {
	case err != nil || !c.Exists():
		return ": not fetched"
	case !rc.opener().Readable(c.Dir()):
		return ": not readable on this host"
	}
	if since, stale := c.Stale(); stale {
		return ": read-only clone at " + c.Dir() + ", stale since " + since
	}
	return ": read-only clone at " + c.Dir()
}

// joinSteps is what a join relation needs; nothing is automated.
func joinSteps(e related.Edge) string {
	return fmt.Sprintf("%s -> %s is a join relation: this host must become a full member of %s. Steps: (1) claude-memsync init against %s with a write deploy key and its own sync dir, (2) add it to \"repos\" in routes.json with its kind, (3) add a route for the project folder it carries.",
		e.From, e.To, e.To, e.To)
}

const pendingNote = "in the registry but not accepted on this host, ignored (see: claude-memsync related accept)"

// localEdges are the accepted edges whose owner this host has; the pending
// and refused ones are returned for the status lines.
func (rc *relCtx) localEdges() (edges []related.Edge, pending []related.Edge, refused []related.Refusal) {
	ok, pending, refused := rc.active()
	for _, e := range ok {
		if _, mine := rc.set.localKey(e.From); mine {
			edges = append(edges, e)
		}
	}
	return edges, pending, refused
}

// syncRelated fetches the read clones of every read relation of a repo this
// host has, and reports the state of each line.
func (rc *relCtx) syncRelated() []string {
	edges, pending, refused := rc.localEdges()
	var lines []string
	for _, e := range pending {
		if _, mine := rc.set.localKey(e.From); mine {
			lines = append(lines, fmt.Sprintf("%s -> %s (%s): %s", e.From, e.To, e.Mode, pendingNote))
		}
	}
	for _, r := range refused {
		lines = append(lines, fmt.Sprintf("%s -> %s: refused, ignored: %v", r.Edge.From, r.Edge.To, r.Err))
	}
	done := map[string]bool{}
	for _, e := range edges {
		switch {
		case e.Mode == related.ModeJoin:
			if _, joined := rc.set.localKey(e.To); !joined {
				lines = append(lines, joinSteps(e))
			}
			continue
		case done[e.To]:
			continue
		}
		if _, joined := rc.set.localKey(e.To); joined {
			lines = append(lines, fmt.Sprintf("%s: already joined on this host, no read clone", e.To))
			continue
		}
		done[e.To] = true
		url := rc.set.File.RelatedRemotes[e.To]
		if url == "" {
			lines = append(lines, fmt.Sprintf("%s: no URL in relatedRemotes, not fetched", e.To))
			continue
		}
		c, err := related.NewReadClone(rc.root, e.To, url)
		if err != nil {
			lines = append(lines, fmt.Sprintf("%s: refused: %v", e.To, err))
			continue
		}
		if err := rc.vis.CheckCloneURL(e.To, url, rc.set.File.RelatedOwners); err != nil {
			lines = append(lines, fmt.Sprintf("%s: refused: %v", e.To, err))
			continue
		}
		c.Timeout = rc.timeout
		c.MaxBytes = int64(rc.maxMB) << 20
		err = c.Fetch()
		switch {
		case err != nil:
			since, _ := c.Stale()
			lines = append(lines, fmt.Sprintf("%s: fetch failed: %v; stale since %s", e.To, err, since))
		case !rc.opener().Readable(c.Dir()):
			lines = append(lines, fmt.Sprintf("%s: not readable on this host (encrypted, this host cannot decrypt it)", e.To))
		default:
			lines = append(lines, fmt.Sprintf("%s: fetched, read-only at %s", e.To, c.Dir()))
		}
	}
	sort.Strings(lines)
	return lines
}

func relatedSyncCmd(stdout, stderr io.Writer, args []string) int {
	fs := flag.NewFlagSet("related sync", flag.ContinueOnError)
	fs.SetOutput(stderr)
	routesFlag := fs.String("routes", "", "path to routes.json")
	if fs.Parse(args) != nil {
		return 2
	}
	rc, err := loadRelCtx(*routesFlag)
	if err != nil {
		fmt.Fprintln(stderr, "related sync:", err)
		return 1
	}
	for _, l := range rc.syncRelated() {
		fmt.Fprintln(stdout, l)
	}
	return 0
}

// relatedSyncing guards the daemon's background fetch against overlap.
var relatedSyncing atomic.Bool

// syncRelatedInBackground is the daemon's pull-interval fetch. It runs apart
// from the loops: a slow remote must not stall them or Stop.
func (s *routedSet) syncRelatedInBackground() {
	if s.File.Registry == "" || !relatedSyncing.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer relatedSyncing.Store(false)
		rc, err := loadRelCtx(s.Path)
		if err != nil {
			log.Printf("related: %v", err)
			return
		}
		for _, l := range rc.syncRelated() {
			log.Printf("related: %s", l)
		}
	}()
}

// projectFolder is Claude's folder name for project, which is a directory or
// already such a folder name.
func projectFolder(project string) string {
	if abs, err := filepath.Abs(project); err == nil && strings.ContainsAny(project, `/\`) {
		return route.Escape(abs)
	}
	return project
}

// owningRepoRemote names (by remote name) the repo that owns project, which is
// a directory or Claude's folder name for one.
func (rc *relCtx) owningRepoRemote(project string) (string, bool) {
	d := rc.set.Router.Decide(projectFolder(project))
	if d.Repo == "" {
		return "", false
	}
	return rc.set.remoteName(d.Repo), true
}

// activeFor is active() for the edges that have owner as an end: a hook checks
// the visibility of those repos only.
func (rc *relCtx) activeFor(owner string) (ok []related.Edge, refused []related.Refusal) {
	var allowed []related.Edge
	for _, e := range rc.reg.Edges() {
		if e.From != owner && e.To != owner {
			continue
		}
		if err := rc.checker.Check(e.From, e.To, e.Mode); err != nil {
			refused = append(refused, related.Refusal{Edge: e, Err: err})
			continue
		}
		allowed = append(allowed, e)
	}
	ok, _ = rc.acc.Split(allowed)
	return ok, refused
}

// readBlocks gives the read clones of the active read relations of owner.
// Relations that cannot be shown carry a Skipped reason.
func (rc *relCtx) readBlocks(owner string) []related.Block {
	ok, refused := rc.activeFor(owner)
	hide := rc.hider(owner)
	var out []related.Block
	for _, r := range refused {
		if r.Edge.From == owner && r.Edge.Mode == related.ModeRead && errors.Is(r.Err, errUnverified) {
			why := "visibility unverified (GitHub could not be asked); not shown"
			if rc.vis.offline {
				why = "visibility unverified: not checked this time (hooks never ask GitHub; the daemon refreshes verdicts in the background); not shown"
			}
			out = append(out, related.Block{Repo: r.Edge.To, Skipped: why})
		}
	}
	for _, e := range ok {
		if e.From != owner || e.Mode != related.ModeRead {
			continue
		}
		if _, joined := rc.set.localKey(e.To); joined {
			continue // already a full member; its notes are in ~/.claude
		}
		c, err := related.NewReadClone(rc.root, e.To, "")
		bl := related.Block{Repo: e.To}
		switch {
		case err != nil || !c.Exists():
			bl.Skipped = "not fetched on this host yet"
		case !rc.opener().Readable(c.Dir()):
			bl.Skipped = "not readable on this host"
		default:
			bl.Path = c.Dir()
			if ix, err := related.BuildIndex(c.Dir(), rc.opener()); err != nil {
				bl.Skipped = "not readable on this host"
			} else {
				kept := ix.Headings[:0:0]
				for _, h := range ix.Headings {
					if hide(h) {
						ix.Hidden++
					} else {
						kept = append(kept, h)
					}
				}
				ix.Headings = kept
				bl.Index = ix
			}
			bl.Stale, _ = c.Stale()
		}
		out = append(out, bl)
	}
	return out
}

func relatedContextCmd(stdout, stderr io.Writer, args []string) int {
	fs := flag.NewFlagSet("related context", flag.ContinueOnError)
	fs.SetOutput(stderr)
	routesFlag := fs.String("routes", "", "path to routes.json")
	project := fs.String("project", "", "the project directory (default $CLAUDE_PROJECT_DIR)")
	per := fs.Int("per-relation", related.DefaultBudgets.PerRelation, "character budget for each related repo")
	total := fs.Int("total", related.DefaultBudgets.Total, "character budget for all of them")
	if fs.Parse(args) != nil {
		return 2
	}
	// A SessionStart hook must never block a session: every failure is quiet.
	quiet := func(err error) int {
		fmt.Fprintln(stderr, "related context:", err)
		return 0
	}
	if *per <= 0 || *total <= 0 {
		return quiet(fmt.Errorf("budgets must be positive"))
	}
	if *project == "" {
		*project = os.Getenv("CLAUDE_PROJECT_DIR")
	}
	if *project == "" {
		return quiet(fmt.Errorf("--project is required"))
	}
	// A session hook: never a token command, never the network, never a wait.
	secretcmd.SetDaemon(true)
	rc, err := loadRelCtxHook(*routesFlag, func(s string) { fmt.Fprintln(stderr, "related context:", s) })
	if err != nil {
		return quiet(err)
	}
	rc.stderr = stderr
	owner, ok := rc.owningRepoRemote(*project)
	if !ok {
		return 0
	}
	fmt.Fprint(stdout, related.Render(rc.readBlocks(owner), related.Budgets{PerRelation: *per, Total: *total}))
	if line := rc.suggestionLine(owner); line != "" {
		fmt.Fprintln(stdout, line)
	}
	return 0
}

// relatedHookLines reports the files that changed in the read clones of the
// project's relations since this session last looked: paths only. It also moves
// the session's markers, which the caller commits to only after output went out.
func relatedHookLines(set *routedSet, project, session string, limit int, stderr io.Writer) (lines []string, commit func(), err error) {
	rc, err := relCtxHookFromSet(set.Path, set, func(s string) { fmt.Fprintln(stderr, "changes: related:", s) })
	if err != nil || rc.set.File.Registry == "" {
		return nil, nil, err
	}
	owner, ok := rc.owningRepoRemote(project)
	if !ok {
		return nil, nil, nil
	}
	type pending struct{ marker, head string }
	var moves []pending
	shown, hidden := 0, 0
	hide := rc.hider(owner)
	for _, bl := range rc.readBlocks(owner) {
		if bl.Skipped != "" {
			continue
		}
		c, err := related.NewReadClone(rc.root, bl.Repo, "")
		if err != nil || c.Head() == "" {
			continue
		}
		marker := filepath.Join(rc.root, ".state", "hook-markers", bl.Repo, session)
		head := c.Head()
		prev, _ := os.ReadFile(marker)
		since := strings.TrimSpace(string(prev))
		moves = append(moves, pending{marker, head})
		if since == "" || since == head {
			continue // first look sets the baseline
		}
		changed, ok := c.ChangedSince(since)
		if !ok {
			continue
		}
		for _, f := range changed {
			if hide(f.Path) {
				hidden++
				continue
			}
			if limit > 0 && shown >= limit {
				lines = append(lines, "… more changes in related repos not listed")
				goto done
			}
			shown++
			lines = append(lines, fmt.Sprintf("%s %s (related %s, read-only)", f.Status, quoteIfUnprintable(filepath.Join(c.Dir(), filepath.FromSlash(f.Path))), bl.Repo))
		}
	}
done:
	if hidden > 0 {
		lines = append(lines, fmt.Sprintf("%d changed file(s) in related repos whose name matches your denylist are not listed", hidden))
	}
	return lines, func() {
		for _, m := range moves {
			if os.MkdirAll(filepath.Dir(m.marker), 0700) == nil {
				_ = os.WriteFile(m.marker, []byte(m.head+"\n"), 0600)
			}
		}
	}, nil
}

func quoteIfUnprintable(s string) string {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return fmt.Sprintf("%q", s)
		}
	}
	return s
}

// hider is the owning repo's denylist applied to a piece of text (a heading
// or a path): true means "count it, never print it". A denylist that cannot be
// read hides everything.
func (rc *relCtx) hider(owner string) func(string) bool {
	key, ok := rc.set.localKey(owner)
	if !ok {
		return func(string) bool { return false }
	}
	sc, hideAll := denylistScanner(rc.set.Cfgs[key], rc.stderr)
	switch {
	case hideAll:
		return func(string) bool { return true }
	case sc == nil:
		sc = scrub.New(nil) // no denylist: the built-in secret rules still apply
	}
	return func(text string) bool { return sc.MatchesPath(text) || len(sc.Scan([]byte(text))) > 0 }
}

func relatedAcceptCmd(stdout, stderr io.Writer, args []string) int {
	fs := flag.NewFlagSet("related accept", flag.ContinueOnError)
	fs.SetOutput(stderr)
	routesFlag := fs.String("routes", "", "path to routes.json")
	yes := fs.Bool("yes", false, "pin the changes shown")
	share := fs.Bool("share", false, "with <from> <to>: also record the edge in the registry (committed locally)")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) != 0 && len(pos) != 2 || len(pos) == 0 && *share || len(pos) == 2 && *yes {
		fmt.Fprintln(stderr, "usage: claude-memsync related accept [--yes] | related accept <from> <to> [--share]")
		return 2
	}
	rc, err := loadRelCtx(*routesFlag)
	if err != nil {
		fmt.Fprintln(stderr, "related accept:", err)
		return 1
	}
	if len(pos) == 2 {
		return acceptOne(stdout, stderr, rc, pos[0], pos[1], *share)
	}
	allowed, _ := rc.reg.Active(rc.checker)
	_, pending := rc.acc.Split(allowed)
	gone := rc.acc.Gone(allowed)
	if len(pending) == 0 && len(gone) == 0 {
		fmt.Fprintln(stdout, "nothing to accept: the registry matches what this host has accepted")
		return 0
	}
	for _, e := range pending {
		old := ""
		for _, p := range rc.acc.Edges {
			if p.From == e.From && p.To == e.To {
				old = fmt.Sprintf(" (was %s)", p.Mode)
			}
		}
		fmt.Fprintf(stdout, "+ %s -> %s (%s)%s\n", e.From, e.To, e.Mode, old)
	}
	for _, e := range gone {
		fmt.Fprintf(stdout, "- %s -> %s (%s) no longer in the registry\n", e.From, e.To, e.Mode)
	}
	if !*yes {
		fmt.Fprintln(stdout, "nothing changed; run again with --yes to accept these on this host")
		return 0
	}
	for _, e := range pending {
		rc.acc.Add(e)
	}
	for _, e := range gone {
		rc.acc.Remove(e.From, e.To)
	}
	if err := rc.acc.Save(); err != nil {
		fmt.Fprintln(stderr, "related accept:", err)
		return 1
	}
	fmt.Fprintln(stdout, "accepted")
	return 0
}

// syncDirReadOnly reports whether dir is the sync dir of a repo this host is a
// read-only member of: nothing may be committed into it.
func syncDirReadOnly(dir string) bool {
	cfgs, err := allConfigs()
	if err != nil {
		return false
	}
	for _, c := range cfgs {
		if c.ReadOnly && sameDir(c.SyncDir, dir) {
			return true
		}
	}
	return false
}
