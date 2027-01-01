package ghguard

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// RecheckEvery is the most often a Watch calls the API while the last
	// success is younger than MaxAge.
	RecheckEvery = time.Hour
	// retryAfter is the shortest time between two calls past MaxAge.
	retryAfter = time.Minute
	stateFile  = "visibility"
)

// Watch re-checks a repo's visibility at most once an hour while the last success
// is younger than MaxAge, with an ETag so an unchanged repo costs a 304. Allowed
// reports whether pushing may continue.
// A repo that is no longer private stops pushing (commits stay local). A single
// API failure keeps the last known state, but pushing also stops (fail closed)
// after MaxFailures consecutive failures or MaxAge without a successful check.
// Past MaxAge only a new success lets a push through, so the hour is not waited
// for: the next calls come after a minute, then two, four and so on up to an
// hour. An API that says "slow down" (403, 429) is left alone for the hour.
type Watch struct {
	C        *Client
	Owner    string
	Name     string
	Now      func() time.Time     // the wall clock, defaults to time.Now
	Up       func() time.Duration // a clock nobody can set, defaults to the process's own
	StateDir string               // where the status file goes (e.g. <sync>/.state)
	Logf     func(format string, args ...any)

	// Precheck, when set, runs on every Allowed call (not rate limited); an
	// error blocks pushing until it passes again (e.g. the push URL changed).
	Precheck func() error

	MaxFailures int           // default 24
	MaxAge      time.Duration // default 24h

	mu         sync.Mutex
	last       instant       // the last call of the API
	lastOK     instant       // the last success
	retry      time.Duration // the time to the next call past MaxAge, if over retryAfter
	etag       string
	notPrivate bool
	moved      string // identity verdict of the last non-304 answer ("" = ok)
	warned     string // last rename warning given
	stale      bool
	fails      int
	failLogged bool
	wrote      bool
	preBad     bool
}

func (w *Watch) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

// started is where the default Up clock begins.
var started = time.Now()

// instant is one moment on both clocks: the wall clock runs on while the
// machine sleeps but can be set, the up clock cannot be set but may stand
// still in sleep.
type instant struct {
	wall time.Time
	up   time.Duration
}

func (w *Watch) instant() instant {
	up := w.Up
	if up == nil {
		up = func() time.Duration { return time.Since(started) }
	}
	// Round(0) drops the up clock that time.Now carries: Sub would use it and
	// leave the wall clock out.
	return instant{wall: w.now().Round(0), up: up()}
}

// between is the time from a to b, the larger of what the two clocks say, so
// that hours asleep count and a wall clock set back gains nothing. A wall
// clock that jumps ahead brings the next check forward; pushing stops only if
// that check fails too.
func between(a, b instant) time.Duration {
	return max(b.wall.Sub(a.wall), b.up-a.up)
}

// MarkVerified says that the repo was verified private just now, by a check
// outside the Watch: MaxAge counts from here until a check of the Watch
// succeeds. Without it, it counts from the first Allowed call.
func (w *Watch) MarkVerified() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lastOK = w.instant()
}

func (w *Watch) logf(f string, a ...any) {
	if w.Logf != nil {
		w.Logf(f, a...)
	}
}

func (w *Watch) ok() bool { return !w.notPrivate && w.moved == "" && !w.stale && !w.preBad }

// Allowed returns true while pushing is permitted.
func (w *Watch) Allowed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	at := w.instant()
	now := at.wall
	if w.Precheck != nil {
		if err := w.Precheck(); err != nil {
			if !w.preBad {
				w.preBad = true
				w.logf("pushing stopped: %v", err)
				w.writeState("unverifiable since " + now.UTC().Format(time.RFC3339) + " (push target changed)")
				w.wrote = true
			}
			return false
		}
		if w.preBad {
			w.preBad = false
			w.logf("push target check passes again")
			w.writeState(w.stateText(now))
		}
	}
	if w.lastOK.wall.IsZero() {
		w.lastOK = at
	}
	maxF, maxAge := w.MaxFailures, w.MaxAge
	if maxF <= 0 {
		maxF = 24
	}
	if maxAge <= 0 {
		maxAge = 24 * time.Hour
	}
	over := between(w.lastOK, at) >= maxAge
	wait := RecheckEvery
	if over {
		wait = max(w.retry, retryAfter)
	}
	if !w.last.wall.IsZero() && between(w.last, at) < wait {
		if over {
			w.stop(now)
		}
		return w.ok()
	}
	w.last = at

	repo, etag, unchanged, err := w.C.getRepoCond(w.Owner, w.Name, w.etag)
	if err != nil {
		// The limit may have passed during the call.
		over = over || between(w.lastOK, w.instant()) >= maxAge
		w.fails++
		if !w.failLogged {
			w.failLogged = true
			w.logf("private-only recheck failed (keeping last known state): %v", err)
		}
		var status *StatusError
		if errors.As(err, &status) && (status.Code == http.StatusForbidden || status.Code == http.StatusTooManyRequests) {
			// Stays so until a success, also when a later call fails in another way.
			w.retry = RecheckEvery
		} else if over {
			w.retry = min(max(2*w.retry, retryAfter), RecheckEvery)
		}
		if over || w.fails >= maxF {
			w.stop(now)
		}
		return w.ok()
	}
	w.failLogged = false
	w.fails = 0
	w.retry = 0
	w.lastOK = at
	wasStale := w.stale
	w.stale = false
	changed := false
	if !unchanged {
		w.etag = etag
		bad := repo.verifyPrivate() != nil
		if bad != w.notPrivate {
			changed = true
			w.notPrivate = bad
			if bad {
				w.logf("repo %s/%s is no longer private: pushing stopped, commits stay local", w.Owner, w.Name)
			} else {
				w.logf("repo %s/%s is private again: pushing resumed", w.Owner, w.Name)
			}
		}
		// Identity: a transferred repo is answered through a redirect and stays
		// private, so only the owner in the body shows it. A 304 keeps this verdict.
		warn, ierr := VerifyIdentity(w.Owner, w.Name, repo)
		moved := ""
		if ierr != nil {
			moved = ierr.Error()
		}
		if moved != w.moved {
			changed = true
			w.moved = moved
			if moved != "" {
				w.logf("repo %s/%s: %s: pushing stopped, commits stay local", w.Owner, w.Name, moved)
			} else {
				w.logf("repo %s/%s identity matches again: pushing resumed", w.Owner, w.Name)
			}
		}
		if warn != "" && warn != w.warned {
			w.warned = warn
			if w.C.Warn != nil {
				w.C.Warn(warn)
			}
			w.logf("%s", warn)
		}
	}
	if changed || wasStale || !w.wrote {
		w.writeState(w.stateText(now))
		w.wrote = true
	}
	return w.ok()
}

// stop ends pushing until the next success.
func (w *Watch) stop(now time.Time) {
	if w.stale {
		return
	}
	w.stale = true
	w.logf("repo %s/%s could not be verified private for too long: pushing stopped, commits stay local", w.Owner, w.Name)
	w.writeState("unverifiable since " + now.UTC().Format(time.RFC3339))
	w.wrote = true
}

func (w *Watch) stateText(now time.Time) string {
	switch {
	case w.notPrivate:
		return "not private since " + now.UTC().Format(time.RFC3339)
	case w.moved != "":
		return "held since " + now.UTC().Format(time.RFC3339) + ": " + w.moved
	case w.stale:
		return "unverifiable since " + now.UTC().Format(time.RFC3339)
	}
	return "private"
}

func (w *Watch) writeState(s string) {
	if w.StateDir == "" {
		return
	}
	_ = os.MkdirAll(w.StateDir, 0700)
	_ = os.WriteFile(filepath.Join(w.StateDir, stateFile), []byte(s+"\n"), 0600)
}

// ReadState returns the status text a Watch wrote in dir, or "".
func ReadState(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, stateFile))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// getRepoCond is GetRepo with If-None-Match; unchanged is true on a 304.
func (c *Client) getRepoCond(owner, name, etag string) (Repo, string, bool, error) {
	target := c.base() + "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name)
	code, b, h, err := c.doH("GET", target, nil, etag)
	if err != nil {
		return Repo{}, "", false, err
	}
	if code == http.StatusNotModified {
		return Repo{}, etag, true, nil
	}
	if code != http.StatusOK {
		return Repo{}, "", false, &StatusError{Code: code, What: "for " + owner + "/" + name}
	}
	var r Repo
	if err := json.Unmarshal(b, &r); err != nil {
		return Repo{}, "", false, fmt.Errorf("unreadable API response for %s/%s", owner, name)
	}
	return r, h.Get("ETag"), false, nil
}
