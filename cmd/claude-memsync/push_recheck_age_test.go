package main

import (
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// pushClock gives the push guards built in this test a clock that the test moves.
func pushClock(t *testing.T) *time.Time {
	t.Helper()
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	old := pushNow
	pushNow = func() time.Time { return at }
	t.Cleanup(func() { pushNow = old })
	return &at
}

// apiUntil answers "private" while up says so, and 500 afterwards.
func apiUntil(up func(call int32) bool, calls *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !up(calls.Add(1)) {
			w.WriteHeader(500)
			return
		}
		privateH()(w, r)
	}
}

// The guard is built right after the start check. When the first push comes 25
// hours later and the API does not answer, the last success is 25 hours old.
func TestPushWatch_AgeCountsFromTheStartCheck(t *testing.T) {
	at := pushClock(t)
	var calls atomic.Int32
	allowed := pushWatch(guardCfg(t, apiUntil(func(int32) bool { return false }, &calls), true), func(string, ...any) {})
	*at = at.Add(25 * time.Hour)
	if allowed() {
		t.Error("a push was allowed 25 hours after the last success, with no answer from the API")
	}
	if calls.Load() != 1 {
		t.Errorf("API asked %d times, want 1", calls.Load())
	}
}

// One failure soon after the start check changes nothing.
func TestPushWatch_OneFailureSoonAfterTheStartCheckIsAllowed(t *testing.T) {
	at := pushClock(t)
	var calls atomic.Int32
	allowed := pushWatch(guardCfg(t, apiUntil(func(int32) bool { return false }, &calls), true), func(string, ...any) {})
	*at = at.Add(5 * time.Minute)
	if !allowed() {
		t.Error("a push was refused 5 minutes after the start check because of one failure")
	}
	if calls.Load() != 1 {
		t.Errorf("API asked %d times, want 1", calls.Load())
	}
}

// A later success takes the place of the start check.
func TestPushWatch_ALaterSuccessCountsInsteadOfTheStartCheck(t *testing.T) {
	at := pushClock(t)
	var calls atomic.Int32
	allowed := pushWatch(guardCfg(t, apiUntil(func(call int32) bool { return call == 1 }, &calls), true), func(string, ...any) {})
	*at = at.Add(20 * time.Hour)
	if !allowed() {
		t.Fatal("a push was refused although the API says private")
	}
	*at = at.Add(10 * time.Hour)
	if !allowed() {
		t.Error("a push was refused 10 hours after the last success because of one failure")
	}
	if calls.Load() != 2 {
		t.Errorf("API asked %d times, want 2", calls.Load())
	}
}

// With a token source that works only later, the check that ends the wait is
// the success the age counts from, not the day the guard was built.
func TestPushWatch_AgeCountsFromTheCheckThatEndedTheWait(t *testing.T) {
	at := pushClock(t)
	var calls atomic.Int32
	cfg := guardCfg(t, apiUntil(func(call int32) bool { return call == 1 }, &calls), false)
	works := filepath.Join(t.TempDir(), "token-works")
	cfg.GitHubTokenCmd = []string{tokScript(t, "[ -e "+works+" ] || exit 1; echo "+cmdTok)}
	allowed := pushWatch(cfg, func(string, ...any) {})
	if allowed() {
		t.Fatal("a push was allowed while the token source gives no token")
	}
	if err := os.WriteFile(works, nil, 0600); err != nil {
		t.Fatal(err)
	}
	*at = at.Add(30 * time.Hour)
	if !allowed() {
		t.Error("a push was refused right after the check that ended the wait")
	}
	if calls.Load() != 2 {
		t.Errorf("API asked %d times, want 2", calls.Load())
	}
}
