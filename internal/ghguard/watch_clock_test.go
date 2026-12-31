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
	clk.pass(20*time.Hour, time.Minute)
	if !w.Allowed() {
		t.Error("a private repo was refused after a sleep")
	}
	if *calls != 2 {
		t.Errorf("after 20 hours asleep the API was asked %d times in all, want 2", *calls)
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

// Past the limit a failure within the last hour is no reason not to ask.
func TestWatch_PastTheLimitTheHourDoesNotCount(t *testing.T) {
	w, clk, code, calls := clockedWatch(t)
	w.MarkVerified()
	*code = 500
	clk.pass(23*time.Hour+50*time.Minute, 23*time.Hour+50*time.Minute)
	if !w.Allowed() {
		t.Error("a push was refused within the limit because of one failure")
	}
	clk.pass(50*time.Minute, 50*time.Minute)
	if w.Allowed() {
		t.Error("a push was allowed 24 hours and 40 minutes after the last success")
	}
	if *calls != 2 {
		t.Errorf("the API was asked %d times in all, want 2", *calls)
	}
}

// Awake before the network is: a minute later the API is asked again, not
// earlier, and only its good answer lets a push through.
func TestWatch_PastTheLimitTheNextCheckComesAfterAMinute(t *testing.T) {
	w, clk, code, calls := clockedWatch(t)
	w.Allowed()
	*code = 500
	clk.pass(72*time.Hour, time.Minute)
	if w.Allowed() {
		t.Error("a push was allowed three days after the last success, with no answer from the API")
	}
	*code = 200
	clk.pass(59*time.Second, 59*time.Second)
	if w.Allowed() {
		t.Error("a push was allowed past the limit without a new check")
	}
	if *calls != 2 {
		t.Errorf("59 seconds later the API was asked %d times in all, want 2", *calls)
	}
	clk.pass(time.Second, time.Second)
	if !w.Allowed() {
		t.Error("a push was refused a minute later although the API says private")
	}
	if *calls != 3 {
		t.Errorf("a minute later the API was asked %d times in all, want 3", *calls)
	}
}

// While the failures go on, the time between two checks doubles from a minute
// up to an hour. A success ends that.
func TestWatch_PastTheLimitTheChecksGrowApart(t *testing.T) {
	w, clk, code, calls := clockedWatch(t)
	w.MarkVerified()
	*code = 500
	clk.pass(72*time.Hour, 72*time.Hour)
	for m := 0; m <= 360; m++ {
		if w.Allowed() {
			t.Fatalf("a push was allowed past the limit, minute %d", m)
		}
		clk.pass(time.Minute, time.Minute)
	}
	// minutes 0, 1, 3, 7, 15, 31, 63, 123, 183, 243, 303
	if *calls != 11 {
		t.Errorf("in six hours the API was asked %d times, want 11", *calls)
	}
	*code = 200
	clk.pass(time.Hour, time.Hour)
	if !w.Allowed() {
		t.Fatal("pushing did not begin again after a good check")
	}
	*code = 500
	clk.pass(72*time.Hour, 72*time.Hour)
	w.Allowed()
	*code = 200
	clk.pass(time.Minute, time.Minute)
	if !w.Allowed() {
		t.Error("after a success the checks do not begin at a minute again")
	}
}

// An API that says "slow down" is left alone for the hour, also past the limit.
func TestWatch_SlowDownKeepsTheHour(t *testing.T) {
	for _, slow := range []int{403, 429} {
		w, clk, code, calls := clockedWatch(t)
		w.MarkVerified()
		*code = slow
		clk.pass(72*time.Hour, 72*time.Hour)
		if w.Allowed() {
			t.Errorf("HTTP %d: a push was allowed past the limit", slow)
		}
		*code = 200
		clk.pass(59*time.Minute, 59*time.Minute)
		if w.Allowed() {
			t.Errorf("HTTP %d: a push was allowed past the limit without a new check", slow)
		}
		if *calls != 1 {
			t.Errorf("HTTP %d: within the hour the API was asked %d times in all, want 1", slow, *calls)
		}
		clk.pass(time.Minute, time.Minute)
		if !w.Allowed() {
			t.Errorf("HTTP %d: a push was refused after the hour although the API says private", slow)
		}
	}
}

// When the limit passes within that hour, pushing stops without a question.
func TestWatch_SlowDownDoesNotStretchTheLimit(t *testing.T) {
	w, clk, code, calls := clockedWatch(t)
	w.MarkVerified()
	*code = 429
	clk.pass(23*time.Hour+50*time.Minute, 23*time.Hour+50*time.Minute)
	if !w.Allowed() {
		t.Error("a push was refused within the limit because of one failure")
	}
	clk.pass(50*time.Minute, 50*time.Minute)
	if w.Allowed() {
		t.Error("a push was allowed past the limit because the API said slow down")
	}
	if *calls != 1 {
		t.Errorf("within the hour the API was asked %d times in all, want 1", *calls)
	}
	if s := ReadState(w.StateDir); !strings.HasPrefix(s, "unverifiable since ") {
		t.Errorf("the state does not say why pushing stopped: %q", s)
	}
}

// The limit can pass while the question is on its way: the age is looked at again
// when the call has failed.
func TestWatch_TheLimitPassesDuringTheCall(t *testing.T) {
	clk := &clocks{wall: time.Unix(1000000, 0), up: time.Hour}
	calls := 0
	c := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		clk.pass(8*time.Hour, time.Second) // asleep in the middle of the call
		writeJSON(w, 500, map[string]string{})
	})
	w := &Watch{C: c, Owner: "Org", Name: "mem-personal", StateDir: t.TempDir(),
		Now: func() time.Time { return clk.wall }, Up: func() time.Duration { return clk.up }}
	w.MarkVerified()
	clk.pass(20*time.Hour, 20*time.Hour)
	if w.Allowed() {
		t.Error("a push was allowed 28 hours after the last success, because the question began within the limit")
	}
	if calls != 1 {
		t.Errorf("the API was asked %d times, want 1", calls)
	}
	if s := ReadState(w.StateDir); !strings.HasPrefix(s, "unverifiable since ") {
		t.Errorf("the state does not say why pushing stopped: %q", s)
	}
}

// A wall clock that runs ahead and is put right again holds pushing up until
// the next good check, no longer.
func TestWatch_WallClockAheadAndBack(t *testing.T) {
	w, clk, code, _ := clockedWatch(t)
	w.Allowed()
	*code = 500
	clk.pass(48*time.Hour, time.Minute)
	if w.Allowed() {
		t.Error("a push was allowed two days by the clock after the last success, with no answer from the API")
	}
	*code = 200
	clk.pass(-48*time.Hour, 61*time.Minute)
	if !w.Allowed() {
		t.Error("pushing did not begin again after the clock was put right and a good check")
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
