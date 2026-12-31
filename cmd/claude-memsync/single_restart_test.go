package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MarimerLLC/claude-utils/internal/config"
	"github.com/MarimerLLC/claude-utils/internal/lock"
	syncpkg "github.com/MarimerLLC/claude-utils/internal/sync"
)

// noWatcher is what a loop returns when every watcher instance of the user is
// in use. A test that used them up would starve the other tests on the host.
var noWatcher = errors.New("create watcher: too many open files")

// logBuffer collects what goroutines log while the test reads it.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// startFailing starts the service of a host with one repo, whose loop fails
// the first failures times and then runs. The repo is the default one, which
// `status` reports.
func startFailing(t *testing.T, failures int32, backoff time.Duration) (r *running, cfg config.Config, starts *atomic.Int32, logs *logBuffer) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv(routesEnv, "")
	cfg = config.Defaults()
	cfg.PrivateOnly = false

	logs = &logBuffer{}
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	starts = &atomic.Int32{}
	oldRun, oldMin := runLoop, loopBackoffMin
	t.Cleanup(func() { runLoop, loopBackoffMin = oldRun, oldMin })
	loopBackoffMin = backoff
	runLoop = func(ctx context.Context, l *syncpkg.Loop) error {
		if starts.Add(1) <= failures {
			return noWatcher
		}
		<-ctx.Done()
		return nil
	}
	r, err := startSingle(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Stop() }) // before the variables are put back
	return r, cfg, starts, logs
}

func TestSingle_LoopWithoutAWatcherIsStartedAgain(t *testing.T) {
	_, _, starts, _ := startFailing(t, 2, time.Millisecond)
	waitFor(t, "the third start of the loop", func() bool { return starts.Load() == 3 })
}

func TestSingle_StoppedLoopIsLogged(t *testing.T) {
	_, _, _, logs := startFailing(t, 1, time.Minute)
	waitFor(t, "the log line of the stopped loop", func() bool {
		return strings.Contains(logs.String(), " stopped: "+noWatcher.Error()+"; restarting in 1m0s\n")
	})
	if strings.Contains(logs.String(), "[]") {
		t.Errorf("one repo has no name to print:\n%s", logs)
	}
}

func TestSingle_StoppedLoopIsShownByStatus(t *testing.T) {
	_, cfg, _, _ := startFailing(t, 1, time.Minute)
	failed := loopFailedPath(cfg.SyncDir)
	waitFor(t, "the record of the stopped loop", func() bool { return fileExists(failed) })
	waitFor(t, "the error in the record", func() bool {
		b, _ := os.ReadFile(failed)
		return strings.HasSuffix(string(b), " "+noWatcher.Error()+"\n") && !isHeldRecord(b)
	})
	old := statusFn
	t.Cleanup(func() { statusFn = old })
	statusFn = func() (string, error) { return "running", nil }
	code, out := captureStdout(t, func() int { return runStatus(nil) })
	if code != 1 || !strings.Contains(out, "loop stopped, restarting with backoff: ") || !strings.Contains(out, noWatcher.Error()) {
		t.Errorf("status: exit %d\n%s", code, out)
	}
}

// A repo that was held by the private-only check, and whose loop then fails, is
// shown as a stopped loop and no longer as held.
func TestSingle_HeldRepoWhoseLoopThenFails(t *testing.T) {
	fastGuardRetry(t)
	oldCheck, oldRelease := guardCheck, guardRelease
	t.Cleanup(func() { guardCheck, guardRelease = oldCheck, oldRelease })
	noAnswer := errors.New("no answer from the API")
	var checks atomic.Int32
	guardCheck = func(config.Config, func(string, ...any)) error { return noAnswer }
	guardRelease = func(config.Config, func(string, ...any)) error {
		if checks.Add(1) < 3 {
			return noAnswer
		}
		return nil
	}
	_, cfg, starts, logs := startFailing(t, 1, time.Minute)
	waitFor(t, "the record of the stopped loop", func() bool {
		b, _ := os.ReadFile(loopFailedPath(cfg.SyncDir))
		return strings.HasSuffix(string(b), " "+noWatcher.Error()+"\n") && !isHeldRecord(b)
	})
	if n := checks.Load(); n != 3 {
		t.Errorf("the check was repeated %d times, want 3", n)
	}
	if n := starts.Load(); n != 1 {
		t.Errorf("the loop was started %d times, want 1", n)
	}
	if !strings.Contains(logs.String(), noAnswer.Error()+"; retrying in ") {
		t.Errorf("the log does not say that the repo was held:\n%s", logs)
	}
}

// The record is about a loop that is down: one that runs again takes it away.
func TestSingle_RecordGoesAwayOnceTheLoopRuns(t *testing.T) {
	old := loopHealthy
	t.Cleanup(func() { loopHealthy = old })
	loopHealthy = 500 * time.Millisecond
	_, cfg, starts, _ := startFailing(t, 1, time.Millisecond)
	failed := loopFailedPath(cfg.SyncDir)
	waitFor(t, "the record of the stopped loop", func() bool { return fileExists(failed) })
	waitFor(t, "the record to go", func() bool { return !fileExists(failed) })
	if n := starts.Load(); n != 2 {
		t.Errorf("the loop was started %d times, want 2", n)
	}
}

// A stop while the loop is down does not wait for the next start, gives the
// lock back, and is no failure of the service.
func TestSingle_StopWhileTheLoopIsDown(t *testing.T) {
	r, cfg, starts, _ := startFailing(t, 1, 5*time.Second)
	waitFor(t, "the first start", func() bool { return starts.Load() == 1 })
	time.Sleep(100 * time.Millisecond) // the loop has returned and the wait has begun
	begun := time.Now()
	if err := r.Stop(); err != nil {
		t.Errorf("Stop = %v, want nil", err)
	}
	if d := time.Since(begun); d > 2*time.Second {
		t.Errorf("Stop took %s", d)
	}
	l, err := lock.Acquire(cfg.SyncDir)
	if err != nil {
		t.Fatalf("the lock of %s after Stop: %v", filepath.Base(cfg.SyncDir), err)
	}
	l.Release()
}
