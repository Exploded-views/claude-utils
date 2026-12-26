//go:build !windows

package secretcmd

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MarimerLLC/claude-utils/internal/proc"
)

// Where nobody answers a prompt, a command belongs to the run: it has a process
// group of its own, which the terminal's Ctrl-C does not reach, and it ends
// with the run's other children.
func TestCommandsOfARunEndWithIt(t *testing.T) {
	for name, call := range map[string]func(argv []string) error{
		"Run":  func(argv []string) error { _, err := Run(bg(), argv, 20*time.Second); return err },
		"Feed": func(argv []string) error { return Feed(bg(), argv, []byte("x"), 20*time.Second) },
	} {
		t.Run(name, func(t *testing.T) {
			resetMode(t)
			SetDaemon(true)
			gen := proc.GroupGen()
			defer proc.ReleaseGen(gen)

			started := filepath.Join(t.TempDir(), "started")
			done := make(chan error, 1)
			go func() { done <- call([]string{"sh", "-c", `: > "$1"; exec sleep 10`, "sh", started}) }()
			for i := 0; ; i++ {
				if _, err := os.Stat(started); err == nil {
					break
				}
				if i == 1000 {
					t.Fatal("the command did not start")
				}
				time.Sleep(10 * time.Millisecond)
			}
			proc.KillAll()
			select {
			case err := <-done:
				if err == nil {
					t.Error("a killed command is no success")
				}
			case <-time.After(5 * time.Second):
				t.Error("the command outlived the run")
				<-done
			}
		})
	}
}
