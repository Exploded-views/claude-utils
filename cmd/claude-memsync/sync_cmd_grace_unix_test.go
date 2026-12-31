//go:build !windows

package main

import (
	"os"
	"syscall"
	"testing"
	"time"
)

// After the first signal the repo being synced has syncGrace at most.
func TestSync_InterruptGivesTheRepoLimitedTime(t *testing.T) {
	_, cfgs, bares := routedSyncHost(t)
	reached, _ := slowPushHook(t, bares["a"])

	oldGrace, oldNotify, oldExit := syncGrace, notifySignals, exitFn
	t.Cleanup(func() { syncGrace, notifySignals, exitFn = oldGrace, oldNotify, oldExit })
	syncGrace = 500 * time.Millisecond
	sig := make(chan os.Signal, 2)
	notifySignals = func() (<-chan os.Signal, func()) { return sig, func() {} }
	exitFn = func(int) { t.Error("one signal must not exit") }

	stop, sent := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(sent)
		for i := 0; i < 2000; i++ {
			if pid, _ := readHook(reached); pid > 0 {
				sig <- syscall.SIGINT
				return
			}
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()

	began := time.Now()
	code, out := syncOnce(t, "--once")
	close(stop)
	<-sent
	if took := time.Since(began); took > 15*time.Second {
		t.Errorf("took %v", took)
	}
	if code != 1 || out != "a: failed: interrupted\nb: failed: interrupted\n" {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	hookGone(t, reached)
	lockIsFree(t, cfgs["a"].SyncDir)
	lockIsFree(t, cfgs["b"].SyncDir)
}
