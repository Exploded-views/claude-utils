package ghguard

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// clocks are a wall clock and an up clock that a test moves apart: asleep, only
// the wall clock runs.
type clocks struct {
	wall time.Time
	up   time.Duration
}

func (c *clocks) pass(wall, up time.Duration) {
	c.wall = c.wall.Add(wall)
	c.up += up
}

// clockedWatch is a Watch on made-up clocks. The API answers what *code says:
// 200 is "private". *calls counts the questions.
func clockedWatch(t *testing.T) (w *Watch, clk *clocks, code, calls *int) {
	t.Helper()
	code, calls = new(int), new(int)
	*code = 200
	c := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		*calls++
		if *code != 200 {
			writeJSON(w, *code, map[string]string{})
			return
		}
		writeJSON(w, 200, privRepo("Org/mem-personal", "mem-personal", "Org"))
	})
	clk = &clocks{wall: time.Unix(1000000, 0), up: time.Hour}
	w = &Watch{C: c, Owner: "Org", Name: "mem-personal", StateDir: t.TempDir(),
		Now: func() time.Time { return clk.wall }, Up: func() time.Duration { return clk.up }}
	return w, clk, code, calls
}

// The hour between two checks runs on while the machine sleeps.
func TestWatch_HoursAsleepBringTheNextCheck(t *testing.T) {
	w, clk, _, calls := clockedWatch(t)
	if !w.Allowed() || *calls != 1 {
		t.Fatalf("first question: %d calls", *calls)
	}
	clk.pass(72*time.Hour, time.Minute)
	if !w.Allowed() {
		t.Error("a private repo was refused after a sleep")
	}
	if *calls != 2 {
		t.Errorf("after three days asleep the API was asked %d times in all, want 2", *calls)
	}
	clk.pass(time.Minute, time.Minute)
	w.Allowed()
	if *calls > 2 {
		t.Errorf("a minute later the API was asked again (%d times in all)", *calls)
	}
}

// So does the age of the last success.
func TestWatch_HoursAsleepCountForTheAge(t *testing.T) {
	w, clk, code, _ := clockedWatch(t)
	w.MarkVerified()
	*code = 500
	clk.pass(72*time.Hour, time.Minute)
	if w.Allowed() {
		t.Error("a push was allowed three days after the last success, with no answer from the API")
	}
	*code = 200
	clk.pass(time.Hour, time.Hour)
	if !w.Allowed() {
		t.Error("pushing did not begin again after the next good check")
	}
}

// A wall clock set back does not put off the next check.
func TestWatch_WallClockSetBackKeepsTheHour(t *testing.T) {
	w, clk, _, calls := clockedWatch(t)
	w.Allowed()
	clk.pass(-48*time.Hour, 61*time.Minute)
	w.Allowed()
	if *calls != 2 {
		t.Errorf("61 minutes after the first check the API was asked %d times in all, want 2", *calls)
	}
}

// Nor does it make the last success younger.
func TestWatch_WallClockSetBackKeepsTheAge(t *testing.T) {
	w, clk, code, _ := clockedWatch(t)
	w.MarkVerified()
	*code = 500
	clk.pass(-48*time.Hour, 25*time.Hour)
	if w.Allowed() {
		t.Error("a push was allowed 25 hours after the last success because the wall clock was set back")
	}
}

// Without made-up clocks both run: the wall clock on its own, without the up
// clock that time.Now carries, and an up clock that moves.
func TestWatch_RealClocksAreTwoClocks(t *testing.T) {
	w := &Watch{}
	a := w.instant()
	time.Sleep(5 * time.Millisecond)
	b := w.instant()
	if strings.Contains(a.wall.String(), "m=") {
		t.Errorf("the wall clock still carries the up clock: %v", a.wall)
	}
	if b.up <= a.up {
		t.Errorf("the up clock stands still: %v, then %v", a.up, b.up)
	}
}
