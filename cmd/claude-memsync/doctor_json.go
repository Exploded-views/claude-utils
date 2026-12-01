package main

import (
	"encoding/json"
	"io"
	"sort"

	"github.com/MarimerLLC/claude-utils/internal/hosts"
)

// doctorJSONSchema names the shape of `doctor --json`. A new check id or fix
// id adds to /1; anything else that changes is /2.
const doctorJSONSchema = "claude-memsync.doctor/1"

// Stable check ids and fix ids. Every string a consumer sees comes from the
// catalog below, never from a sync repo, a remote, a path or a host.
const (
	idServiceAutostart = "service-autostart"
	idUnitVersion      = "unit-version"
	idReposPrivate     = "repos-private"
	idHostsStale       = "hosts-stale"
	idCheckKeyCapacity = "check-key-capacity"

	fixReinstallService = "reinstall-service"
)

type doctorCheckDef struct {
	id      string
	bad     string // the result when the check finds a problem: warn or fail
	pass    string
	problem string
	fix     string
}

// doctorCatalog is the one place ids, severities, summaries and fixes live.
// Its order is the order of the output.
var doctorCatalog = []doctorCheckDef{
	{idServiceAutostart, "warn", "the installed service is set to start at boot",
		"the service unit is not confirmed to start at boot, or cannot be read", fixReinstallService},
	{idUnitVersion, "fail", "the unit, its ExecStart and the bin link name the same build",
		"the unit, its ExecStart and the bin link name different builds", fixReinstallService},
	{idReposPrivate, "fail", "every checked memory repo is private and allowed",
		"a memory repo is not private or not allowed, or the check could not be made", ""},
	{idHostsStale, "warn", "no host is stale or expired",
		"a host is stale or expired", ""},
	{idCheckKeyCapacity, "warn", "no check App is near the deploy-key limit",
		"a check App is near the deploy-key limit", ""},
}

// doctorCheckIDs is the sorted id catalog.
func doctorCheckIDs() []string {
	ids := make([]string, 0, len(doctorCatalog))
	for _, d := range doctorCatalog {
		ids = append(ids, d.id)
	}
	sort.Strings(ids)
	return ids
}

// doctorFacts collects what doctor found, as a bad flag per check id. A check
// that was not made is absent. A nil *doctorFacts ignores everything.
type doctorFacts struct {
	json bool
	bad  map[string]bool
}

func (f *doctorFacts) set(id string, bad bool) {
	if f == nil {
		return
	}
	if f.bad == nil {
		f.bad = map[string]bool{}
	}
	f.bad[id] = bad
}

// recordHostFacts records the host checks of a report. Only the yes/no of each
// is kept: the report's own text names hosts and check Apps.
func recordHostFacts(facts *doctorFacts, rep hosts.Report) {
	facts.set(idHostsStale, rep.Summary() != "")
	facts.set(idCheckKeyCapacity, len(rep.Warnings()) > 0)
}

type doctorJSONCheck struct {
	ID      string `json:"id"`
	Result  string `json:"result"`
	Summary string `json:"summary"`
	Fix     string `json:"fix,omitempty"`
}

type doctorJSONDoc struct {
	Schema string            `json:"schema"`
	Checks []doctorJSONCheck `json:"checks"`
}

// write prints the one document. It prints nothing when no check was made
// (doctor stopped before any, and said why on stderr).
func (f *doctorFacts) write(w io.Writer) {
	if f == nil || !f.json || len(f.bad) == 0 {
		return
	}
	doc := doctorJSONDoc{Schema: doctorJSONSchema, Checks: []doctorJSONCheck{}}
	for _, d := range doctorCatalog {
		bad, made := f.bad[d.id]
		if !made {
			continue
		}
		c := doctorJSONCheck{ID: d.id, Result: "pass", Summary: d.pass}
		if bad {
			c.Result, c.Summary, c.Fix = d.bad, d.problem, d.fix
		}
		doc.Checks = append(doc.Checks, c)
	}
	// The Encode error is ignored on purpose: a failed write to stdout must not
	// change the exit code, which is the same as text mode's.
	_ = json.NewEncoder(w).Encode(doc)
}
