package sync

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The last look is right before the rename: an edit made while the new file is
// being written is seen, and no temp file stays behind.
func TestReplaceNote_LooksOnceMoreBeforeTheChange(t *testing.T) {
	r := Roots{Claude: t.TempDir(), Mirror: t.TempDir()}
	writeMem(t, r.Claude, "p1", "n.md", "synced\n")
	p := filepath.Join(r.Claude, "p1", "memory", "n.md")
	for _, next := range []noteText{{true, []byte("incoming\n")}, {}} {
		edit := func() (noteText, error) { // asked between the first look and the change
			writeMem(t, r.Claude, "p1", "n.md", writtenHere)
			return noteText{true, []byte("synced\n")}, nil
		}
		if err := replaceNote(r, "p1", "n.md", edit, next); !errors.Is(err, errNoteChanged) {
			t.Errorf("next exists %v: %v, want errNoteChanged", next.exists, err)
		}
		if b, _ := os.ReadFile(p); string(b) != writtenHere {
			t.Errorf("next exists %v: the note is %q", next.exists, b)
		}
		writeMem(t, r.Claude, "p1", "n.md", "synced\n")
	}
	if ents, _ := os.ReadDir(filepath.Dir(p)); len(ents) != 1 {
		t.Errorf("%d files in the folder, want 1", len(ents))
	}
	// Line ends git changed at checkout are not an edit.
	writeMem(t, r.Claude, "p1", "n.md", "synced\r\n")
	known := func() (noteText, error) { return noteText{true, []byte("synced\n")}, nil }
	if err := replaceNote(r, "p1", "n.md", known, noteText{true, []byte("incoming\n")}); err != nil {
		t.Errorf("a note that differs in line ends only: %v", err)
	}
}
