package sync

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
)

// ErrReadOnly is the refusal of every commit and push path on a read-only host.
var ErrReadOnly = errors.New("this host is read-only: it pulls notes but never commits or pushes")

// PopulateClaude copies every note of the mirror into the Claude tree where the
// Claude copy is missing or differs, and returns how many it wrote. A read-only
// host uses it in place of Reconcile, which would also send Claude-side notes
// the other way. Ciphertext this host cannot read is left pending, as in
// propagateChanges. A note that fails is counted in the log and does not stop
// the others; the next cycle tries it again.
func PopulateClaude(r Roots) (int, error) {
	hashes, err := r.MemoryDirs()
	if err != nil {
		return 0, err
	}
	n, failed, pending := 0, 0, 0
	for _, hash := range hashes {
		dir := filepath.Join(r.Mirror, hash, "memory")
		if !realDirOrMissing(filepath.Join(r.Mirror, hash)) || !realDirOrMissing(dir) {
			warnSkipped(dir)
			continue
		}
		ents, err := os.ReadDir(dir)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				r.note(errors.New("a memory folder of the sync repo cannot be read"))
			}
			continue
		}
		for _, e := range ents {
			if e.IsDir() || shouldIgnoreFile(e.Name()) || strings.Contains(e.Name(), ".from-remote-") || skipIfLinked(r, hash, e.Name()) {
				continue
			}
			src, err := readRegular(filepath.Join(dir, e.Name()))
			if err != nil {
				failed++
				continue
			}
			if cur, err := readRegular(filepath.Join(r.Claude, hash, "memory", e.Name())); err == nil && string(cur) == string(src) {
				continue
			}
			switch err := CopyToClaude(r, hash, e.Name()); {
			case errors.Is(err, ErrCiphertext):
				pending++
				continue
			case err != nil:
				failed++
				continue
			}
			n++
		}
	}
	if failed > 0 {
		log.Printf("%d note(s) could not be copied from the sync repo into the Claude tree; the next cycle tries again", failed)
		r.note(fmt.Errorf("%d note(s) could not be copied into the Claude tree", failed))
	}
	if pending > 0 {
		r.note(fmt.Errorf("%d file(s) left pending: %w", pending, errPendingCiphertext))
	}
	return n, nil
}
