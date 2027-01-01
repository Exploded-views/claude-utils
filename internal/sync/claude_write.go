package sync

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"

	"github.com/MarimerLLC/claude-utils/internal/agecrypt"
	"github.com/MarimerLLC/claude-utils/internal/merge"
)

// The one rule for the Claude tree: a note there is replaced or deleted only if
// its text is known, that is, equal to what comes in or to the version last
// synced. Anything else was written here and is nowhere else yet; it stays. All
// writes go through replaceNote (TestClaudeTree_OnlyReplaceNoteWrites).

// errNoteChanged is replaceNote's refusal.
var errNoteChanged = errors.New("the note in the Claude tree is not the version last synced")

// noteText is the text of a note, or that there is none.
type noteText struct {
	exists bool
	text   []byte
}

// same compares texts without regard to CRLF: git may check a file out with
// other line ends than its blob has.
func (n noteText) same(o noteText) bool {
	return n.exists == o.exists && (bytes.Equal(n.text, o.text) || bytes.Equal(lf(n.text), lf(o.text)))
}

func lf(b []byte) []byte { return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")) }

// readNote is the note as it is now. A file that is there but cannot be read as
// a note is an error, not "no note".
func readNote(p string) (noteText, error) {
	b, err := readRegular(p)
	if errors.Is(err, fs.ErrNotExist) {
		return noteText{}, nil
	}
	if err != nil {
		return noteText{}, err
	}
	return noteText{true, b}, nil
}

// replaceNote makes the Claude copy of a note be next (a next that does not
// exist deletes it) if it is what known says; known is only asked when the copy
// is not next already, and its error ends the change. The copy is looked at once more right before the change,
// so an edit made while the new file was being written is seen.
func replaceNote(r Roots, hash, name string, known func() (noteText, error), next noteText) error {
	dst := filepath.Join(r.Claude, hash, "memory", name)
	cur, err := readNote(dst)
	if err != nil {
		return err
	}
	if cur.exists == next.exists && bytes.Equal(cur.text, next.text) {
		return nil
	}
	if old, err := known(); err != nil {
		return err
	} else if !cur.same(old) {
		return errNoteChanged
	}
	unchanged := func() error {
		now, err := readNote(dst)
		if err == nil && (now.exists != cur.exists || !bytes.Equal(now.text, cur.text)) {
			err = errNoteChanged
		}
		return err
	}
	if !next.exists {
		if err := unchanged(); err != nil {
			return err
		}
		return os.Remove(dst)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return err
	}
	return writeAtomicIf(dst, next.text, unchanged)
}

// incomingNote is the mirror's copy of a note, on its way to the Claude tree.
func incomingNote(r Roots, hash, name string) (noteText, error) {
	b, err := readRegular(filepath.Join(r.Mirror, hash, "memory", name))
	if err != nil {
		return noteText{}, err
	}
	if agecrypt.IsCiphertext(b) {
		return noteText{}, ErrCiphertext
	}
	return noteText{true, b}, nil
}

// takeIncoming copies a pulled note from the mirror into the Claude tree. A
// Claude copy that is not the version known from before the pull was changed
// here meanwhile: a MEMORY.md is merged if it can be, any other stays and the
// incoming version is kept beside the mirror file as .from-remote-*. It reports
// whether the Claude copy was left alone. On a read-only host, which could not
// commit a merge, the sync repo wins (see CopyToClaude).
func takeIncoming(r Roots, hash, name string, known func() (noteText, error)) (kept bool, err error) {
	if skipIfLinked(r, hash, name) {
		return false, nil
	}
	in, err := incomingNote(r, hash, name)
	if err != nil {
		return false, err
	}
	if err := replaceNote(r, hash, name, known, in); !errors.Is(err, errNoteChanged) {
		return false, err
	}
	if r.readOnly {
		return false, CopyToClaude(r, hash, name)
	}
	mirror := filepath.Join(r.Mirror, hash, "memory", name)
	if name == "MEMORY.md" {
		base, err := known()
		if err != nil {
			return false, err
		}
		cur, err := readNote(filepath.Join(r.Claude, hash, "memory", name))
		if err == nil && cur.exists && base.exists {
			merged, conflict := merge.Merge(string(base.text), string(cur.text), string(in.text))
			if !conflict && replaceMerged(r, hash, name, cur.text, base.text, []byte(merged)) == nil {
				return false, writeAtomic(mirror, []byte(merged))
			}
		}
	}
	return true, writeBackup(mirror, in.text)
}

// replaceMerged replaces the Claude copy cur of a MEMORY.md by its merge with an
// incoming version. The merge keeps one line per link and may drop a second one
// without a conflict; a line that is then neither in the merge nor in base is
// nowhere else, so cur is kept first.
func replaceMerged(r Roots, hash, name string, cur, base, merged []byte) error {
	held := map[string]bool{"": true}
	for _, b := range [][]byte{base, merged} {
		for _, l := range bytes.Split(b, []byte("\n")) {
			held[string(bytes.TrimSpace(l))] = true
		}
	}
	for _, l := range bytes.Split(cur, []byte("\n")) {
		if !held[string(bytes.TrimSpace(l))] {
			if err := keepReplaced(r, hash, name, cur); err != nil {
				return err
			}
			break
		}
	}
	return replaceNote(r, hash, name, func() (noteText, error) { return noteText{true, cur}, nil }, noteText{true, merged})
}

// CopyToClaude makes the Claude copy of a note the mirror's, whatever it holds:
// on a read-only host the sync repo wins. A text that is replaced is first kept
// in .state/replaced of the sync repo, once per text.
func CopyToClaude(r Roots, hash, name string) error {
	if _, err := os.Lstat(filepath.Join(r.Mirror, hash, "memory", name)); errors.Is(err, fs.ErrNotExist) {
		return err // the caller treats a vanished source as a delete (but see RemoveFromMirror)
	}
	if skipIfLinked(r, hash, name) {
		return nil
	}
	in, err := incomingNote(r, hash, name)
	if err != nil {
		return err
	}
	cur, err := readNote(filepath.Join(r.Claude, hash, "memory", name))
	if err != nil {
		return err
	}
	if cur.exists && !cur.same(in) {
		if err := keepReplaced(r, hash, name, cur.text); err != nil {
			return err
		}
	}
	return replaceNote(r, hash, name, func() (noteText, error) { return cur, nil }, in)
}

// keepReplaced keeps a text from the Claude tree in .state/replaced of the sync
// repo, once per text.
func keepReplaced(r Roots, hash, name string, text []byte) error {
	sum := sha256.Sum256(text)
	dir := filepath.Join(filepath.Dir(r.Mirror), manifestStateDir, "replaced", hash)
	p := filepath.Join(dir, name+"."+hex.EncodeToString(sum[:8]))
	if _, err := os.Lstat(p); err == nil {
		return nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if err := writeSynced(p, text); err != nil {
		return err
	}
	// Names stay out of the log: a path may match the denylist.
	log.Println("a note changed here is replaced; its text is kept in .state/replaced of the sync repo")
	return nil
}
