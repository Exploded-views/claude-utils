package merge

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

func TestParse_NoHeadings(t *testing.T) {
	in := "# Title\nsome intro text\n"
	got := Parse(in)
	if len(got) != 1 {
		t.Fatalf("want 1 block, got %d", len(got))
	}
	if got[0].Key != PreambleKey {
		t.Errorf("expected preamble key, got %q", got[0].Key)
	}
	if got[0].Body != in {
		t.Errorf("preamble body should be entire input, got %q", got[0].Body)
	}
}

func TestParse_PreambleAndSections(t *testing.T) {
	in := "# RockBot\n\nIntro paragraph.\n\n## Deploy\nbody1\n\n## Build\nbody2\n"
	got := Parse(in)
	if len(got) != 3 {
		t.Fatalf("want 3 blocks, got %d: %#v", len(got), got)
	}
	if got[0].Key != PreambleKey {
		t.Errorf("first block should be preamble, got %q", got[0].Key)
	}
	if got[1].Key != "deploy" {
		t.Errorf("second block key=%q, want deploy", got[1].Key)
	}
	if got[2].Key != "build" {
		t.Errorf("third block key=%q, want build", got[2].Key)
	}
	if !strings.Contains(got[1].Heading, "## Deploy") {
		t.Errorf("heading missing: %q", got[1].Heading)
	}
}

func TestParse_DuplicateHeadingsGetDistinctKeys(t *testing.T) {
	in := "# T\n\n## Notes\nfirst\n\n## Notes\nsecond\n"
	got := Parse(in)
	if len(got) != 3 {
		t.Fatalf("want 3 blocks (preamble + 2 sections), got %d: %#v", len(got), got)
	}
	if got[1].Key == got[2].Key {
		t.Fatalf("repeated headings must get distinct keys; both are %q", got[1].Key)
	}
	if got[1].Key != "notes" {
		t.Errorf("first occurrence should keep the plain key, got %q", got[1].Key)
	}
	if !strings.Contains(got[1].Body, "first") || !strings.Contains(got[2].Body, "second") {
		t.Errorf("bodies mismatched: %q / %q", got[1].Body, got[2].Body)
	}
}

// A MEMORY.md that repeats an H2 must survive a merge intact. Before the
// occurrence-numbering fix, blocksByKey collapsed both sections into one map
// entry and the first one's body was dropped — even here, where all three
// inputs are byte-identical and the merge should be a no-op.
func TestMerge_DuplicateHeadingsPreserved(t *testing.T) {
	doc := "# T\n\n## Notes\nfirst\n\n## Notes\nsecond\n"

	got, conflict := Merge(doc, doc, doc)
	if conflict {
		t.Fatalf("identical inputs must not conflict; got=%q", got)
	}
	if n := strings.Count(got, "## Notes"); n != 2 {
		t.Errorf("expected both Notes headings preserved, got %d in %q", n, got)
	}
	for _, want := range []string{"first", "second"} {
		if !strings.Contains(got, want) {
			t.Errorf("lost body %q: %q", want, got)
		}
	}
}

// Keys are lowercased so "## Deploy" on one PC matches "## deploy" on another.
// That must not make two case-variant headings in the *same* file collapse.
func TestMerge_CaseVariantHeadingsBothKept(t *testing.T) {
	doc := "# T\n\n## Notes\nupper\n\n## notes\nlower\n"

	got, conflict := Merge(doc, doc, doc)
	if conflict {
		t.Fatalf("identical inputs must not conflict; got=%q", got)
	}
	for _, want := range []string{"upper", "lower"} {
		if !strings.Contains(got, want) {
			t.Errorf("lost body %q: %q", want, got)
		}
	}
}

// Each occurrence is merged against its own counterpart, so edits to different
// repeats of the same heading combine cleanly instead of fighting.
func TestMerge_DuplicateHeadingsMatchByOccurrence(t *testing.T) {
	base := "## Notes\nfirst\n\n## Notes\nsecond\n"
	ours := "## Notes\nfirst edited by us\n\n## Notes\nsecond\n"
	theirs := "## Notes\nfirst\n\n## Notes\nsecond edited by them\n"

	got, conflict := Merge(base, ours, theirs)
	if conflict {
		t.Fatalf("edits to different occurrences should merge cleanly; got=%q", got)
	}
	if !strings.Contains(got, "first edited by us") {
		t.Errorf("lost our edit to the first occurrence: %q", got)
	}
	if !strings.Contains(got, "second edited by them") {
		t.Errorf("lost their edit to the second occurrence: %q", got)
	}
}

// Deleting an earlier copy must not shift the later copies onto the wrong
// counterpart. Matching by position alone paired ours' surviving "second" with
// base's "first", so theirs' edit to "second" came back next to the stale
// original, with no conflict reported.
func TestMerge_DuplicateDeletedOnOneSideEditedOnOther(t *testing.T) {
	base := "## Notes\nfirst\n\n## Notes\nsecond\n"
	ours := "## Notes\nsecond\n"
	theirs := "## Notes\nfirst\n\n## Notes\nsecond edited by them\n"

	got, conflict := Merge(base, ours, theirs)
	want := "## Notes\nsecond edited by them\n"
	if conflict || got != want {
		t.Fatalf("got (%v) %q, want %q", conflict, got, want)
	}
}

func TestMerge_DuplicateDeletedOnOneSideUntouchedOnOther(t *testing.T) {
	base := "## Notes\nfirst\n\n## Notes\nsecond\n"
	ours := "## Notes\nsecond\n"

	got, conflict := Merge(base, ours, base)
	if conflict || got != ours {
		t.Fatalf("got (%v) %q, want %q", conflict, got, ours)
	}
}

// Inserting a new copy above an existing one must not pair the new copy with
// the old one. Matching by position alone reported a conflict between "new"
// and theirs' edit and kept a stale copy of "first" as well.
func TestMerge_DuplicateInsertedAboveEditedCopy(t *testing.T) {
	base := "## Notes\nfirst\n"
	ours := "## Notes\nnew\n\n## Notes\nfirst\n"
	theirs := "## Notes\nfirst edited by them\n"

	got, conflict := Merge(base, ours, theirs)
	want := "## Notes\nnew\n\n## Notes\nfirst edited by them\n"
	if conflict || got != want {
		t.Fatalf("got (%v) %q, want %q", conflict, got, want)
	}
}

// Reconcile merges with an empty base, so copies are matched between ours and
// theirs directly: a copy both sides have is kept once, extra copies are kept.
func TestMerge_DuplicatesWithEmptyBase(t *testing.T) {
	ours := "## Notes\nb\n"
	theirs := "## Notes\na\n\n## Notes\nb\n"

	got, conflict := Merge("", ours, theirs)
	if conflict {
		t.Fatalf("unexpected conflict: %q", got)
	}
	if strings.Count(got, "## Notes") != 2 || strings.Count(got, "b\n") != 1 || !strings.Contains(got, "a\n") {
		t.Fatalf("want one copy each of a and b, got %q", got)
	}
}

// Both sides adding the same new copy keeps it once, as for any other section.
func TestMerge_SameDuplicateAddedOnBothSides(t *testing.T) {
	base := "## Notes\na\n"
	both := "## Notes\na\n\n## Notes\nb\n"

	got, conflict := Merge(base, both, both)
	if conflict || got != both {
		t.Fatalf("got (%v) %q, want %q", conflict, got, both)
	}
}

// When both sides change the copies so no copy anchors the alignment, the
// overlap must surface as a conflict rather than disappear.
func TestMerge_DuplicatesBothChangedSurfaceConflict(t *testing.T) {
	base := "## Notes\na\n\n## Notes\nb\n"
	ours := "## Notes\na edited\n\n## Notes\nb\n"
	theirs := "## Notes\nb edited\n"

	got, conflict := Merge(base, ours, theirs)
	if !conflict {
		t.Fatalf("expected a conflict, got %q", got)
	}
	for _, want := range []string{"a edited", "b edited"} {
		if !strings.Contains(got, want) {
			t.Errorf("lost %q: %q", want, got)
		}
	}
}

func TestMerge_BothAddDisjointSections(t *testing.T) {
	base := "# Project\n"
	ours := "# Project\n\n## Deploy\nuse helm.\n"
	theirs := "# Project\n\n## Build\nuse docker.\n"

	got, conflict := Merge(base, ours, theirs)
	if conflict {
		t.Fatalf("unexpected conflict; got=%q", got)
	}
	if !strings.Contains(got, "## Deploy") {
		t.Errorf("missing Deploy section: %q", got)
	}
	if !strings.Contains(got, "## Build") {
		t.Errorf("missing Build section: %q", got)
	}
	if !strings.Contains(got, "use helm.") || !strings.Contains(got, "use docker.") {
		t.Errorf("bodies missing: %q", got)
	}
}

func TestMerge_IdenticalAdditionDeduped(t *testing.T) {
	base := "# Project\n"
	same := "# Project\n\n## Notes\nshared content.\n"
	got, conflict := Merge(base, same, same)
	if conflict {
		t.Fatalf("unexpected conflict; got=%q", got)
	}
	count := strings.Count(got, "## Notes")
	if count != 1 {
		t.Errorf("expected exactly one Notes heading, got %d in %q", count, got)
	}
}

func TestMerge_ListUnion(t *testing.T) {
	base := "## Memories\n- [A](a.md) — alpha\n"
	ours := "## Memories\n- [A](a.md) — alpha\n- [B](b.md) — beta from PC1\n"
	theirs := "## Memories\n- [A](a.md) — alpha\n- [C](c.md) — gamma from PC2\n"

	got, conflict := Merge(base, ours, theirs)
	if conflict {
		t.Fatalf("list union should not conflict; got=%q", got)
	}
	for _, want := range []string{"a.md", "b.md", "c.md"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in merged: %q", want, got)
		}
	}
}

func TestMerge_ListDedupSameLink(t *testing.T) {
	base := "## Memories\n"
	ours := "## Memories\n- [A](a.md) — first description\n"
	theirs := "## Memories\n- [A](a.md) — second description\n"

	got, _ := Merge(base, ours, theirs)
	count := strings.Count(got, "(a.md)")
	if count != 1 {
		t.Errorf("expected one entry for a.md (deduped by link), got %d in %q", count, got)
	}
}

func TestMerge_DeleteVsUnchanged(t *testing.T) {
	base := "# P\n\n## Old\nbody\n\n## Keep\nstable\n"
	ours := "# P\n\n## Keep\nstable\n"
	theirs := "# P\n\n## Old\nbody\n\n## Keep\nstable\n"

	got, conflict := Merge(base, ours, theirs)
	if conflict {
		t.Fatalf("clean delete-vs-unchanged should not conflict; got=%q", got)
	}
	if strings.Contains(got, "## Old") {
		t.Errorf("Old should have been deleted: %q", got)
	}
	if !strings.Contains(got, "## Keep") {
		t.Errorf("Keep should remain: %q", got)
	}
}

func TestMerge_DeleteVsModify(t *testing.T) {
	base := "# P\n\n## Old\nbody\n"
	ours := "# P\n"
	theirs := "# P\n\n## Old\nupdated body\n"

	got, conflict := Merge(base, ours, theirs)
	if conflict {
		t.Fatalf("delete-vs-modify keeps modified, no conflict expected: %v / %q", conflict, got)
	}
	if !strings.Contains(got, "updated body") {
		t.Errorf("expected modified body to win over delete: %q", got)
	}
}

func TestMerge_ConcurrentBodyEdits_NonOverlapping(t *testing.T) {
	base := "## Deploy\nstep1\nstep2\nstep3\n"
	ours := "## Deploy\nstep1-NEW-FROM-PC1\nstep2\nstep3\n"
	theirs := "## Deploy\nstep1\nstep2\nstep3-NEW-FROM-PC2\n"

	got, conflict := Merge(base, ours, theirs)
	if conflict {
		t.Fatalf("non-overlapping edits should merge cleanly; got=%q", got)
	}
	if !strings.Contains(got, "step1-NEW-FROM-PC1") || !strings.Contains(got, "step3-NEW-FROM-PC2") {
		t.Errorf("expected both edits present: %q", got)
	}
}

func TestMerge_ConcurrentBodyEdits_Conflicting(t *testing.T) {
	base := "## Deploy\nstep1\n"
	ours := "## Deploy\nstep1-PC1\n"
	theirs := "## Deploy\nstep1-PC2\n"

	got, conflict := Merge(base, ours, theirs)
	if !conflict {
		t.Errorf("expected conflict for overlapping line edits; got=%q", got)
	}
	if !strings.Contains(got, "<<<<<<<") {
		t.Errorf("expected conflict markers in output: %q", got)
	}
}

func TestMerge_PreambleEdits(t *testing.T) {
	base := "# Project\nIntro v1.\n"
	ours := "# Project\nIntro v1 with extra ours.\n"
	theirs := "# Project\nIntro v1.\n\n## New\nadded by theirs.\n"

	got, conflict := Merge(base, ours, theirs)
	if conflict {
		t.Fatalf("non-overlapping preamble + new section should merge; got=%q", got)
	}
	if !strings.Contains(got, "extra ours") {
		t.Errorf("preamble edit lost: %q", got)
	}
	if !strings.Contains(got, "## New") {
		t.Errorf("new section lost: %q", got)
	}
}

// TestMerge_RealisticRockBotShape uses a sample shaped like the actual
// rockbot MEMORY.md from the user's machine — H1 title plus several H2
// sections containing rich markdown. Both sides add a new section and one
// side updates an existing section's body.
func TestMerge_RealisticRockBotShape(t *testing.T) {
	base := `# RockBot Project Memory

## Blazor Docker Build — Critical Rule
**Never use ` + "`--no-restore`" + ` on dotnet publish for Blazor projects.**

## Deploy Workflow
- Image: rockylhotka/rockbot-blazor:latest
- Helm: helm upgrade rockbot ...
`

	ours := `# RockBot Project Memory

## Blazor Docker Build — Critical Rule
**Never use ` + "`--no-restore`" + ` on dotnet publish for Blazor projects.**

## Deploy Workflow
- Image: rockylhotka/rockbot-blazor:latest
- Helm: helm upgrade rockbot ...
- Restart: kubectl rollout restart ...

## Agent Directives
PVC files survive image updates.
`

	theirs := `# RockBot Project Memory

## Blazor Docker Build — Critical Rule
**Never use ` + "`--no-restore`" + ` on dotnet publish for Blazor projects.**
The app builds but blazor.web.js 404s.

## Deploy Workflow
- Image: rockylhotka/rockbot-blazor:latest
- Helm: helm upgrade rockbot ...

## Cluster Auth
kubectl context: rockbot-prod.
`

	got, conflict := Merge(base, ours, theirs)
	if conflict {
		t.Fatalf("expected clean merge of disjoint changes, got=%q", got)
	}
	for _, want := range []string{
		"## Blazor Docker Build",
		"## Deploy Workflow",
		"## Agent Directives",     // ours-only
		"## Cluster Auth",         // theirs-only
		"blazor.web.js 404s",      // body edit from theirs
		"kubectl rollout restart", // list addition from ours
	} {
		if !strings.Contains(got, want) {
			t.Errorf("merged result missing %q\nGOT:\n%s", want, got)
		}
	}
}

// Both sides changed one list section: this PC added an item, the other PC
// updated an existing item's description. The update must survive — the list
// union used to keep this PC's (unchanged, stale) line for every shared item.
func TestMerge_ListItemEditedOnOneSideSurvives(t *testing.T) {
	base := "# P\n\n## Notes\n- [Loss](loss.md) — measured\n- [Patrol](patrol.md) — narrowed\n"
	ours := "# P\n\n## Notes\n- [Loss](loss.md) — measured\n- [Patrol](patrol.md) — narrowed\n- [New](new.md) — added here\n"
	theirs := "# P\n\n## Notes\n- [Loss](loss.md) — FIXED in 0.14.10\n- [Patrol](patrol.md) — narrowed\n"

	got, failed := Merge(base, ours, theirs)
	if failed {
		t.Fatal("merge failed")
	}
	if !strings.Contains(got, "FIXED in 0.14.10") || strings.Contains(got, "— measured") {
		t.Errorf("the other side's edit was reverted:\n%s", got)
	}
	if !strings.Contains(got, "[New](new.md)") {
		t.Errorf("this side's added item was lost:\n%s", got)
	}

	// Both sides edited the same item: this PC's line is kept (no base rule).
	ours2 := strings.Replace(ours, "— measured", "— measured again", 1)
	got2, _ := Merge(base, ours2, theirs)
	if !strings.Contains(got2, "measured again") || strings.Contains(got2, "FIXED") {
		t.Errorf("an item both sides edited should keep this PC's line:\n%s", got2)
	}
}

// A heading repeated very many times must not build a quadratic alignment
// table: over the cap, copies pair up by position instead (the same rule the
// alignment uses between anchors), and every copy is still kept.
func TestAlignCopies_OverCapPairsByPosition(t *testing.T) {
	const n = 1100 // (n+1)*(n+1) cells is over the cap
	a := make([]string, n)
	for i := range a {
		a[i] = fmt.Sprintf("body %d\n", i)
	}
	// b is a with one new copy in front: aligned, a[i] would match b[i+1].
	b := append([]string{"new\n"}, a[:n-1]...)
	got := alignCopies(a, b)
	for i, m := range got {
		if m != i {
			t.Fatalf("over the cap, copy %d should pair by position with %d, got %d", i, i, m)
		}
	}
}

func TestMerge_ManyRepeatedHeadingsAllKept(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("# T\n\n")
	for i := 0; i < 1100; i++ {
		fmt.Fprintf(&sb, "## Notes\nbody %d\n\n", i)
	}
	doc := sb.String()
	got, failed := Merge(doc, doc, doc)
	if failed {
		t.Fatal("merge failed")
	}
	if c := strings.Count(got, "## Notes\n"); c != 1100 {
		t.Fatalf("want 1100 Notes sections, got %d", c)
	}
}

// Over the cap, copies of a with no partner in b (a is longer) get -1, and a
// Merge where one side adds a copy keeps every copy without indexing past the
// shorter side.
func TestAlignCopies_OverCapLongerSideUnmatched(t *testing.T) {
	const n = 1100
	a := make([]string, n)
	for i := range a {
		a[i] = fmt.Sprintf("body %d\n", i)
	}
	b := a[:n-5]
	got := alignCopies(a, b)
	for i, m := range got {
		want := i
		if i >= len(b) {
			want = -1
		}
		if m != want {
			t.Fatalf("copy %d: got %d, want %d", i, m, want)
		}
	}
}

func TestMerge_OverCapOneSideAddsCopies(t *testing.T) {
	doc := func(n int) string {
		var sb strings.Builder
		sb.WriteString("# T\n\n")
		for i := 0; i < n; i++ {
			fmt.Fprintf(&sb, "## Notes\nbody %d\n\n", i)
		}
		return sb.String()
	}
	base, ours, theirs := doc(1100), doc(1103), doc(1100)
	got, _ := Merge(base, ours, theirs)
	if c := strings.Count(got, "## Notes\n"); c != 1103 {
		t.Fatalf("want 1103 Notes sections, got %d", c)
	}
	got, _ = Merge(base, theirs, ours)
	if c := strings.Count(got, "## Notes\n"); c != 1103 {
		t.Fatalf("swapped sides: want 1103 Notes sections, got %d", c)
	}
}

func lines(l ...string) string { return strings.Join(l, "\n") + "\n" }

const (
	title   = "# Memory index"
	entryA  = "- [Alpha](alpha.md) — first"
	entryA2 = "- [Alpha](alpha.md) — first, edited"
	entryB  = "- [Bravo](bravo.md) — second"
	entryC  = "- [Charlie](charlie.md) — third"
	entryD  = "- [Delta](delta.md) — fourth"
	entryE  = "- [Echo](echo.md) — fifth"
)

// sameEitherWay merges a and b over base in both orders and wants the same
// clean text, which a further merge with either side leaves as it is.
func sameEitherWay(t *testing.T, base, a, b, want string) {
	t.Helper()
	for _, c := range []struct{ name, base, ours, theirs string }{
		{"a,b", base, a, b},
		{"b,a", base, b, a},
		{"again with a", base, want, a},
		{"again with b", base, want, b},
	} {
		got, conflict := Merge(c.base, c.ours, c.theirs)
		if conflict || got != want {
			t.Errorf("%s: got (conflict=%v) %q, want %q", c.name, conflict, got, want)
		}
	}
}

func TestMerge_TitleAndListBothAdd(t *testing.T) {
	sameEitherWay(t,
		lines(title, "", entryA),
		lines(title, "", entryA, entryB),
		lines(title, "", entryA, entryC),
		lines(title, "", entryA, entryB, entryC))
}

func TestMerge_TitleOnlyBaseBothAddFirstEntries(t *testing.T) {
	sameEitherWay(t,
		lines(title),
		lines(title, "", entryC),
		lines(title, "", entryB),
		lines(title, "", entryB, entryC))
}

func TestMerge_TitleTextAndListBothAdd(t *testing.T) {
	head := []string{title, "", "One line per note.", ""}
	doc := func(e ...string) string { return lines(append(head[:4:4], e...)...) }
	sameEitherWay(t, doc(entryA), doc(entryA, entryC), doc(entryA, entryB), doc(entryA, entryB, entryC))
}

// The runs two sides add at one place are ordered by their text, whichever
// side they are on, and each run keeps its own order.
func TestMerge_AddedRunsHaveOneOrder(t *testing.T) {
	sameEitherWay(t,
		lines(title, "", entryA, entryE),
		lines(title, "", entryA, entryD, entryB, entryE),
		lines(title, "", entryA, entryC, entryE),
		lines(title, "", entryA, entryC, entryD, entryB, entryE))
}

func TestMerge_AddsStayAtTheirPlace(t *testing.T) {
	sameEitherWay(t,
		lines(title, "", entryC, entryD),
		lines(title, "", entryE, entryC, entryD),
		lines(title, "", entryC, entryD, entryA),
		lines(title, "", entryE, entryC, entryD, entryA))
}

func TestMerge_TitleChangedDifferentlyConflicts(t *testing.T) {
	got, conflict := Merge(
		lines(title, "", entryA),
		lines("# Notes of one", "", entryA, entryB),
		lines("# Notes of two", "", entryA, entryC))
	if !conflict || !strings.Contains(got, "<<<<<<<") {
		t.Fatalf("want a conflict with markers, got (%v) %q", conflict, got)
	}
	for _, want := range []string{"# Notes of one", "# Notes of two", "bravo.md", "charlie.md"} {
		if !strings.Contains(got, want) {
			t.Errorf("lost %q: %q", want, got)
		}
	}
}

func TestMerge_TitleChangedTheSameOnBoth(t *testing.T) {
	sameEitherWay(t,
		lines(title, "", entryA),
		lines("# Notes", "", entryA, entryB),
		lines("# Notes", "", entryA, entryC),
		lines("# Notes", "", entryA, entryB, entryC))
}

func TestMerge_TitleChangedOnOneSideEntryAddedOnOther(t *testing.T) {
	sameEitherWay(t,
		lines(title, "", entryA),
		lines("# Notes", "", entryA),
		lines(title, "", entryA, entryB),
		lines("# Notes", "", entryA, entryB))
}

// The title and a line under it change on different sides: the head is merged
// as text, the list as a list.
func TestMerge_TwoHeadEditsAndTwoAdds(t *testing.T) {
	sameEitherWay(t,
		lines(title, "", "keep", "", "One line per note.", "", entryA),
		lines("# Notes", "", "keep", "", "One line per note.", "", entryA, entryB),
		lines(title, "", "keep", "", "Each note once.", "", entryA, entryC),
		lines("# Notes", "", "keep", "", "Each note once.", "", entryA, entryB, entryC))
}

func TestMerge_DeletedEntryStaysDeleted(t *testing.T) {
	sameEitherWay(t,
		lines(title, "", entryA, entryB),
		lines(title, "", entryB),
		lines(title, "", entryA, entryB, entryC),
		lines(title, "", entryB, entryC))
	sameEitherWay(t,
		lines(entryA, entryB),
		lines(entryB),
		lines(entryA, entryB, entryC),
		lines(entryB, entryC))
}

// A side with no entry of the older list left has deleted nothing, so the only
// entry of a list comes back when it is deleted while the other side adds one.
// That is the known limit of the rule.
func TestMerge_OnlyEntryDeletedWhileOtherAdds(t *testing.T) {
	sameEitherWay(t,
		lines(title, "", entryA),
		lines(title),
		lines(title, "", entryA, entryB),
		lines(title, "", entryA, entryB))
	sameEitherWay(t,
		lines(entryA),
		"",
		lines(entryA, entryB),
		lines(entryA, entryB))
}

func TestMerge_DeletedButEditedEntryStays(t *testing.T) {
	sameEitherWay(t,
		lines(title, "", entryA, entryB),
		lines(title, "", entryB),
		lines(title, "", entryA2, entryB),
		lines(title, "", entryA2, entryB))
}

// An entry with no link is known by its whole line, so an edit of it is one
// line gone and one added, at the same place.
func TestMerge_EditedPlainEntryIsNotDoubled(t *testing.T) {
	sameEitherWay(t,
		lines("- one", "- two"),
		lines("- one", "- two, edited"),
		lines("- one", "- two", "- three"),
		lines("- one", "- two, edited", "- three"))
}

func TestMerge_EntryTwiceInBase(t *testing.T) {
	base := lines(title, "", entryA, entryA, entryB)
	one := lines(title, "", entryA, entryB)
	none := lines(title, "", entryB)
	added := lines(title, "", entryA, entryA, entryB, entryC)
	// One of the two removed: the entry is still there.
	sameEitherWay(t, base, one, added, lines(title, "", entryA, entryB, entryC))
	// Both removed: it goes.
	sameEitherWay(t, base, none, added, lines(title, "", entryB, entryC))
	// Both removed on one side, one on the other: what is left there is as in base.
	sameEitherWay(t, base, none, lines(title, "", entryA, entryB, entryC), lines(title, "", entryB, entryC))
}

// Removing the first of two copies moves nothing.
func TestMerge_FirstOfTwoCopiesRemoved(t *testing.T) {
	sameEitherWay(t,
		lines(entryA, entryB, entryA),
		lines(entryB, entryA, entryD),
		lines(entryA, entryB, entryA, entryC),
		lines(entryA, entryB, entryC, entryD))
}

// Reconcile merges with an empty base: there is nothing to have been deleted.
func TestMerge_EmptyBaseDropsNothing(t *testing.T) {
	a := lines(title, "", entryA, entryB)
	b := lines(title, "", entryC, entryB)
	for _, c := range []struct{ ours, theirs, want string }{
		{a, b, lines(title, "", entryA, entryB, entryC)},
		{b, a, lines(title, "", entryC, entryB, entryA)},
		{lines(title), a, a},
		{a, lines(title), a},
		{lines(entryC), lines(entryB), lines(entryC, entryB)},
	} {
		got, conflict := Merge("", c.ours, c.theirs)
		if conflict || got != c.want {
			t.Errorf("Merge(\"\", %q, %q) = (%v) %q, want %q", c.ours, c.theirs, conflict, got, c.want)
		}
	}
}

// A side that moved entries keeps the order as before: this side's first.
func TestMerge_MovedEntriesKeepOursOrder(t *testing.T) {
	base := lines(title, "", entryA, entryB, entryC)
	moved := lines(title, "", entryC, entryA, entryB)
	added := lines(title, "", entryA, entryD, entryB, entryC)
	for _, c := range []struct{ ours, theirs, want string }{
		{moved, added, lines(title, "", entryC, entryA, entryB, entryD)},
		{added, moved, lines(title, "", entryA, entryD, entryB, entryC)},
	} {
		got, conflict := Merge(base, c.ours, c.theirs)
		if conflict || got != c.want {
			t.Errorf("got (%v) %q, want %q", conflict, got, c.want)
		}
	}
}

func TestMerge_TextAfterListChangedOnBothConflicts(t *testing.T) {
	doc := func(tail string) string { return lines(title, "", entryA, "", tail) }
	got, conflict := Merge(doc("the end"), doc("the end, by one"), doc("the end, by two"))
	if !conflict {
		t.Fatalf("want a conflict, got %q", got)
	}
}

func TestMerge_ListUnderHeadingWithTextFirst(t *testing.T) {
	doc := func(e ...string) string {
		return lines(append([]string{title, "", "## Tools", "", "Use these.", ""}, e...)...)
	}
	sameEitherWay(t, doc(entryA), doc(entryA, entryB), doc(entryA, entryC), doc(entryA, entryB, entryC))
}

// Entries over several lines are not merged as a list: a line of one could
// land under another.
func TestMerge_EntriesOverSeveralLinesStillStop(t *testing.T) {
	for _, more := range []string{"  and more of it", "  - and a part of it"} {
		base := lines(title, "", entryA, more)
		got, conflict := Merge(base, lines(title, "", entryA, more, entryB), lines(title, "", entryA, more, entryC))
		if !conflict {
			t.Errorf("%q: want a conflict, got %q", more, got)
		}
	}
}

// Two different lines with one link count as one entry in a union. Under a
// title such a file is merged as text, so neither line is lost.
func TestMerge_TwoLinesOneLinkUnderTitleBothKept(t *testing.T) {
	see := "- see also [Alpha](alpha.md)"
	base := lines(title, "", entryA, see, entryB, entryC)
	got, conflict := Merge(base,
		lines(title, "", entryD, entryA, see, entryB, entryC),
		lines(title, "", entryA, see, entryB, entryC, entryE))
	want := lines(title, "", entryD, entryA, see, entryB, entryC, entryE)
	if conflict || got != want {
		t.Fatalf("got (%v) %q, want %q", conflict, got, want)
	}
}

// With an empty base, two texts for one entry under a title stop the merge, so
// Reconcile keeps both files: a union would drop one of the two lines.
func TestMerge_EmptyBaseTwoTextsForOneEntryUnderTitleStops(t *testing.T) {
	a := lines(title, "", entryA)
	b := lines(title, "", entryA2)
	for _, c := range [][2]string{{a, b}, {b, a}} {
		got, conflict := Merge("", c[0], c[1])
		if !conflict || !strings.Contains(got, entryA+"\n") || !strings.Contains(got, entryA2+"\n") {
			t.Errorf("want a conflict with both lines, got (%v) %q", conflict, got)
		}
	}
}

// The blank line under a title is kept when only one side has one, whichever
// side that is.
func TestMerge_BlankLineBeforeListSameEitherWay(t *testing.T) {
	sameEitherWay(t,
		lines(title, entryA),
		lines(title, entryA, entryB),
		lines(title, "", entryA, entryC),
		lines(title, "", entryA, entryB, entryC))
}

// A side whose list is gone may leave only text. The text and the other side's
// new entry stay on lines of their own.
func TestMerge_TextOnOneSideListOnOther(t *testing.T) {
	text := lines("Moved elsewhere.")
	list := lines(entryA)
	for _, c := range [][2]string{{text, list}, {list, text}} {
		got, conflict := Merge("", c[0], c[1])
		if want := lines("Moved elsewhere.", entryA); conflict || got != want {
			t.Errorf("got (%v) %q, want %q", conflict, got, want)
		}
	}
}

// A nested list is unioned as before, with nothing counted as deleted: a part
// could otherwise lose the entry it belongs to.
func TestMerge_NestedListKeepsTheUnion(t *testing.T) {
	part := "  - a part of it"
	got, conflict := Merge(
		lines(entryA, part, entryB),
		lines(entryA, part),
		lines(entryA, part, entryB, entryC))
	if want := lines(entryA, part, entryB, entryC); conflict || got != want {
		t.Fatalf("got (%v) %q, want %q", conflict, got, want)
	}
}

// A section with no list is merged as text, as before: two spaces at its end,
// a line break in markdown, stay.
func TestMerge_TextWithoutAListIsLeftAlone(t *testing.T) {
	got, conflict := Merge(
		lines("## S", "one", "two", "three"),
		lines("## S", "ONE", "two", "three"),
		lines("## S", "one", "two", "THREE  "))
	if want := lines("## S", "ONE", "two", "THREE  "); conflict || got != want {
		t.Fatalf("got (%v) %q, want %q", conflict, got, want)
	}
}

// withTitle is a list under the title, without it the list alone.
func withTitle(titled bool, entries ...string) string {
	if titled {
		entries = append([]string{title, ""}, entries...)
	}
	if len(entries) == 0 {
		return ""
	}
	return lines(entries...)
}

func TestMerge_EmptiedListDeletesNothing(t *testing.T) {
	for _, titled := range []bool{true, false} {
		doc := func(e ...string) string { return withTitle(titled, e...) }
		sameEitherWay(t, doc(entryA, entryB), doc(), doc(entryA, entryB, entryC), doc(entryA, entryB, entryC))
	}
}

func TestMerge_ListRewrittenAsTextDeletesNothing(t *testing.T) {
	text := "Both are in one note now."
	sameEitherWay(t,
		lines(title, "", entryA, entryB),
		lines(title, "", text),
		lines(title, "", entryA, entryB, entryC),
		lines(title, "", text, "", entryA, entryB, entryC))
	sameEitherWay(t,
		lines(entryA, entryB),
		lines(text),
		lines(entryA, entryB, entryC),
		lines(text, entryA, entryB, entryC))
}

// The new entries of a side that kept none of the old ones have no old entry to
// follow, so they stand first.
func TestMerge_ReplacedListDeletesNothing(t *testing.T) {
	for _, titled := range []bool{true, false} {
		doc := func(e ...string) string { return withTitle(titled, e...) }
		sameEitherWay(t,
			doc(entryA, entryB),
			doc(entryD, entryE),
			doc(entryA, entryB, entryC),
			doc(entryD, entryE, entryA, entryB, entryC))
	}
}

func TestMerge_OneEntryLeftDeletesTheOthers(t *testing.T) {
	for _, titled := range []bool{true, false} {
		doc := func(e ...string) string { return withTitle(titled, e...) }
		sameEitherWay(t,
			doc(entryA, entryB, entryC),
			doc(entryA),
			doc(entryA, entryB, entryC, entryD),
			doc(entryA, entryD))
	}
}

func TestMerge_OneEditedEntryLeftDeletesTheOthers(t *testing.T) {
	for _, titled := range []bool{true, false} {
		doc := func(e ...string) string { return withTitle(titled, e...) }
		sameEitherWay(t,
			doc(entryA, entryB, entryC),
			doc(entryA2),
			doc(entryA, entryB, entryC, entryD),
			doc(entryA2, entryD))
	}
}

// eachOrder pins what each order of a and b gives, without a conflict.
func eachOrder(t *testing.T, base, a, b, ab, ba string) {
	t.Helper()
	for _, c := range []struct{ name, ours, theirs, want string }{
		{"a,b", a, b, ab},
		{"b,a", b, a, ba},
	} {
		got, conflict := Merge(base, c.ours, c.theirs)
		if conflict || got != c.want {
			t.Errorf("%s: got (conflict=%v) %q, want %q", c.name, conflict, got, c.want)
		}
	}
}

// A file with nothing but blank lines has deleted nothing: the other side's
// file is the result, as it is.
func TestMerge_EmptyFileTakesTheOtherSide(t *testing.T) {
	one := lines("## One", entryA, entryB, "")
	for _, c := range []struct{ name, base, other string }{
		{"list", lines(entryA, entryB), lines(entryA, entryB, entryC)},
		{"title and list", lines(title, "", entryA, entryB), lines(title, "", entryA, entryB, entryC)},
		{"two sections, one changed", one + lines("## Two", entryC), one + lines("## Two", entryC, entryD)},
	} {
		for _, empty := range []string{"", "\n", "\n  \n\t\n"} {
			t.Run(c.name, func(t *testing.T) { sameEitherWay(t, c.base, empty, c.other, c.other) })
		}
	}
}

func TestMerge_BothFilesBlankStayBlank(t *testing.T) {
	sameEitherWay(t, lines(title, "", entryA), "\n", "\n\n", "")
}

func TestMerge_CutFileAfterAWholeEntry(t *testing.T) {
	for _, titled := range []bool{true, false} {
		doc := func(e ...string) string { return withTitle(titled, e...) }
		// Charlie is gone: the cut file still holds entries of the old list.
		sameEitherWay(t,
			doc(entryA, entryB, entryC),
			doc(entryA, entryB),
			doc(entryA, entryB, entryC, entryD),
			doc(entryA, entryB, entryD))
	}
}

func TestMerge_CutFileInTheMiddleOfALine(t *testing.T) {
	base := lines(entryA, entryB, entryC)
	added := lines(entryA, entryB, entryC, entryD)
	// Cut before the link is whole: the stub is a new entry, Charlie is gone.
	stub := "- [Charlie](char"
	cut := lines(entryA, entryB) + stub
	want := lines(entryA, entryB, stub, entryD)
	eachOrder(t, base, cut, added, want, want)
	// Cut after the link: the cut line is taken for an edit of Charlie.
	short := "- [Charlie](charlie.md) — th"
	cut = lines(entryA, entryB) + short
	want = lines(entryA, entryB, short, entryD)
	eachOrder(t, base, cut, added, want, want)
}

func TestMerge_CutFileInTheFirstOfTwoSections(t *testing.T) {
	one := lines("## One", entryA, entryB, entryC, "")
	two := lines("## Two", entryD)
	cut := lines("## One", entryA)

	// The other side adds to the first: its other old entries are gone, and so
	// is the second section.
	want := lines("## One", entryA, entryE)
	eachOrder(t, one+two, cut, lines("## One", entryA, entryB, entryC, entryE, "")+two, want, want)

	// The other side adds to the second: the first is taken as cut, the second
	// is there whole.
	want = cut + "\n" + lines("## Two", entryD, entryE)
	eachOrder(t, one+two, cut, one+lines("## Two", entryD, entryE), want, want)
}

// Under a title or text, two new texts for one entry, one on each side, are
// merged as text: both stay, inside a conflict.
func TestMerge_TwoNewTextsForOneEntryUnderTitleStop(t *testing.T) {
	head := func(e ...string) string { return lines(append([]string{title, ""}, e...)...) }
	tools := func(e ...string) string {
		return lines(append([]string{title, "", "## Tools", "", "Use these.", ""}, e...)...)
	}
	mine, yours := "- [Alpha](alpha.md) — mine", "- [Alpha](alpha.md) — yours"
	forX, forY := "- see [Romeo](r.md) for X", "- see [Romeo](r.md) for Y"
	bracket1, bracket2 := "- [X](a_(b)_1.md) x", "- [Y](a_(b)_2.md) y"
	one, two, three := "- [One [x](x.md)](one.md) 1", "- [Two [z](z.md)](two.md) 2", "- [Three [z](z.md)](three.md) 3"
	for _, c := range []struct{ name, base, a, b, newA, newB string }{
		{"both edit one entry", head(entryA, entryB), head(mine, entryB), head(yours, entryB), mine, yours},
		{"two notes with one link", head(entryA), head(entryA, forX), head(entryA, forY), forX, forY},
		{"title only before", lines(title), head(mine), head(yours), mine, yours},
		{"brackets in the target", head(entryA), head(entryA, bracket1), head(entryA, bracket2), bracket1, bracket2},
		{"a link in the title", head(one), head(one, two), head(one, three), two, three},
		{"under a heading with text", tools(entryA), tools(mine), tools(yours), mine, yours},
	} {
		for _, o := range [][2]string{{c.a, c.b}, {c.b, c.a}} {
			got, conflict := Merge(c.base, o[0], o[1])
			if !conflict || !strings.Contains(got, c.newA+"\n") || !strings.Contains(got, c.newB+"\n") {
				t.Errorf("%s: want a conflict with both lines, got (%v) %q", c.name, conflict, got)
			}
		}
	}
}

// With two lines for one link in the older version, a side may keep one and
// the other edit the other. Under a title that stops too: the edit would
// otherwise give way to the line that was kept.
func TestMerge_EditOfOneOfTwoOldLinesStaysUnderTitle(t *testing.T) {
	see, edited := "- see [Alpha](alpha.md)", "- [Alpha](alpha.md) — first, edited"
	base := lines(title, "", entryA, see, entryB)
	kept := lines(title, "", see, entryB)
	other := lines(title, "", edited, entryB)
	for _, o := range [][2]string{{kept, other}, {other, kept}} {
		got, conflict := Merge(base, o[0], o[1])
		if !conflict || !strings.Contains(got, edited+"\n") {
			t.Errorf("want a conflict with the edit in it, got (%v) %q", conflict, got)
		}
	}
}

// An entry that only one side edited is no reason to merge as text, though the
// other side changed the line next to it.
func TestMerge_OneSideEditsStillMergeByEntry(t *testing.T) {
	bravo2 := "- [Bravo](bravo.md) — second, edited"
	sameEitherWay(t,
		lines(title, "", entryA, entryB),
		lines(title, "", entryA2, entryB),
		lines(title, "", entryA, bravo2),
		lines(title, "", entryA2, bravo2))
}

// An entry never lands on its heading's line, when a side's last section ends
// without a line end.
func TestMerge_EntryNeverJoinsItsHeading(t *testing.T) {
	// The list was emptied and the line end went with it.
	base := lines(title, "", "## S", entryA, entryB)
	cut := lines(title, "") + "## S"
	want := lines(title, "", "## S", entryA, entryB, entryC)
	eachOrder(t, base, cut, base+lines(entryC), want, want)
	// An empty last section, and a first entry added.
	base = lines(title, "", "## S")
	want = lines(title, "", "## S", entryA)
	eachOrder(t, base, cut, base+lines(entryA), want, want)
}

// The side whose head is blank still counts: a head on either side keeps the
// line that shares a link with an entry.
func TestMerge_SecondLineForALinkStaysWhenOneSideRemovedTheTitle(t *testing.T) {
	see := "- see [Alpha](alpha.md)"
	base := lines(title, "", entryA, entryB)
	for _, o := range [][2]string{
		{lines(entryA, entryB, entryC), lines(title, "", entryA, see, entryB)},
		{lines(title, "", entryA, see, entryB), lines(entryA, entryB, entryC)},
	} {
		got, _ := Merge(base, o[0], o[1])
		for _, want := range []string{see, entryC} {
			if !strings.Contains(got, want+"\n") {
				t.Errorf("lost %q: %q", want, got)
			}
		}
	}
}

func TestMerge_SecondLineForALinkOnOneSideStays(t *testing.T) {
	see := "- see [Alpha](alpha.md)"
	base := lines(title, "", entryA, entryB, entryC)
	want := lines(title, "", entryD, entryA, entryB, entryC, see)
	eachOrder(t, base,
		lines(title, "", entryD, entryA, entryB, entryC),
		lines(title, "", entryA, entryB, entryC, see),
		want, want)
}

// Every line of base counts as old, not only the first for a link.
func TestMerge_DeletedSecondLineForALinkStaysDeleted(t *testing.T) {
	see := "- see [Alpha](alpha.md)"
	sameEitherWay(t,
		lines(entryA, see, entryB),
		lines(entryB),
		lines(entryA, see, entryB, entryC),
		lines(entryB, entryC))
}

func TestMerge_NoBlankLinesWhenTheTitleWentAway(t *testing.T) {
	sameEitherWay(t,
		lines(title, "", entryA),
		lines(entryA, entryB),
		lines(title, "", entryA, entryC),
		lines(entryA, entryB, entryC))
}

// The longer of two gaps under a title is the one with more in it, not the one
// that sorts last.
func TestMerge_LongerGapByLength(t *testing.T) {
	long := lines(title, "", "", "", "", entryA)
	sameEitherWay(t,
		lines(title, entryA),
		long+lines(entryB),
		lines(title, "  ", entryA, entryC),
		long+lines(entryB, entryC))
}

// With nothing above the list, two lines with one link count as one entry only
// when both sides have a list. Against an emptied list both lines stay.
func TestMerge_TwoLinesOneLinkAgainstAnEmptiedList(t *testing.T) {
	see := "- see [Alpha](alpha.md)"
	emptied := lines("## S")
	added := lines("## S", entryA, see, entryB)
	for _, c := range []struct {
		name, base string
		conflict   bool
	}{
		{"both changed the older list", lines("## S", entryA, entryB), true},
		{"no older version", "", false},
	} {
		for _, o := range [][2]string{{emptied, added}, {added, emptied}} {
			got, conflict := Merge(c.base, o[0], o[1])
			if conflict != c.conflict || !strings.Contains(got, entryA+"\n") || !strings.Contains(got, see+"\n") {
				t.Errorf("%s: got (conflict=%v) %q, want conflict=%v with both lines", c.name, conflict, got, c.conflict)
			}
		}
	}
}

// Where each link has one line, an emptied list still merges.
func TestMerge_EmptiedListAgainstOneLinePerLinkMerges(t *testing.T) {
	sameEitherWay(t,
		lines("## S", entryA, entryB),
		lines("## S"),
		lines("## S", entryA, entryB, entryC),
		lines("## S", entryA, entryB, entryC))
}

// Many small made-up files, a fixed seed: whatever either side wrote anew is in
// the result on a line of its own, or the merge reports a conflict. The one
// exception is the released rule for a list with nothing above it: of two new
// texts for one key, one of them is there. It holds only where both files have a
// list.
func TestMerge_RandomKeepsEveryNewLine(t *testing.T) {
	const rounds = 1000
	rng := rand.New(rand.NewPCG(20, 26))
	serial := 0
	keys := []string{"a", "b", "c", "d", "e"}
	entry := func(key string) string {
		serial++
		if key == "" {
			return fmt.Sprintf("- plain note %d", serial)
		}
		return fmt.Sprintf("- [%s](%s.md) v%d", strings.ToUpper(key), key, serial)
	}
	newEntry := func() string {
		if rng.IntN(8) == 0 {
			return entry("")
		}
		return entry(keys[rng.IntN(len(keys))])
	}
	type file struct {
		title, text      string
		section, finalNL bool
		entries          []string
	}
	render := func(f file) string {
		var l []string
		if f.title != "" {
			l = append(l, f.title, "")
		}
		if f.section {
			l = append(l, "## S")
		}
		if f.text != "" {
			l = append(l, f.text, "")
		}
		s := strings.Join(append(l, f.entries...), "\n")
		if f.finalNL && s != "" {
			s += "\n"
		}
		return s
	}
	// headed reports whether there is something above the list, in its block.
	headed := func(f file) bool { return f.text != "" || (f.title != "" && !f.section) }
	change := func(f file) file {
		out := f
		out.finalNL = rng.IntN(5) != 0
		out.entries = nil
		if rng.IntN(10) != 0 { // else the list is emptied
			for _, e := range f.entries {
				switch r := rng.IntN(20); {
				case r < 3:
				case r < 8:
					edited := newEntry()
					if k := listKey(e); strings.HasSuffix(k, ".md") {
						edited = entry(strings.TrimSuffix(k, ".md"))
					}
					out.entries = append(out.entries, edited)
				default:
					out.entries = append(out.entries, e)
				}
			}
		}
		for range rng.IntN(3) {
			out.entries = slices.Insert(out.entries, rng.IntN(len(out.entries)+1), newEntry())
		}
		if out.title != "" && rng.IntN(8) == 0 {
			serial++
			out.title = fmt.Sprintf("# Title %d", serial)
			if rng.IntN(4) == 0 {
				out.title = ""
			}
		}
		return out
	}
	lineSet := func(s string) map[string]bool {
		m := map[string]bool{}
		for _, l := range strings.Split(s, "\n") {
			if l = strings.TrimRight(l, " \r"); l != "" {
				m[l] = true
			}
		}
		return m
	}

	// twoTexts reports the case the released rule covers: one file has two
	// lines for the key, or each of the two files wrote its own.
	twoTexts := func(a, b file, written []string, key string) bool {
		of := func(f file) []string {
			var out []string
			for _, e := range f.entries {
				if listKey(e) == key && !slices.Contains(out, e) {
					out = append(out, e)
				}
			}
			return out
		}
		ofA, ofB := of(a), of(b)
		if len(ofA) > 1 || len(ofB) > 1 {
			return true
		}
		return len(ofA) == 1 && len(ofB) == 1 && ofA[0] != ofB[0] &&
			slices.Contains(written, ofA[0]) && slices.Contains(written, ofB[0])
	}

	stopped, excepted, failed := 0, 0, 0
	var lost []int // rounds with a line gone
	for round := range rounds {
		base := file{section: rng.IntN(2) == 0, finalNL: rng.IntN(5) != 0}
		if rng.IntN(2) == 0 {
			base.title = "# T"
		}
		if rng.IntN(4) == 0 {
			base.text = "Text."
		}
		for _, i := range rng.Perm(len(keys))[:rng.IntN(5)] {
			base.entries = append(base.entries, entry(keys[i]))
		}
		if len(base.entries) > 0 && rng.IntN(5) == 0 { // a second line for one key
			base.entries = append(base.entries, entry(strings.TrimSuffix(listKey(base.entries[0]), ".md")))
		}
		a, b := change(base), change(base)
		old := lineSet(render(base))
		var written []string // lines a or b wrote anew, in order
		for _, v := range []file{a, b} {
			for _, l := range strings.Split(render(v), "\n") {
				if l != "" && !old[l] && !slices.Contains(written, l) {
					written = append(written, l)
				}
			}
		}
		stop, used := false, false
		for _, o := range [][2]file{{a, b}, {b, a}} {
			got, conflict := Merge(render(base), render(o[0]), render(o[1]))
			if conflict {
				stop = true
				continue
			}
			have := lineSet(got)
			for _, l := range written {
				if have[l] {
					continue
				}
				if !headed(a) && !headed(b) && len(a.entries) > 0 && len(b.entries) > 0 &&
					twoTexts(a, b, written, listKey(l)) &&
					slices.ContainsFunc(append(slices.Clone(a.entries), b.entries...), func(e string) bool {
						return listKey(e) == listKey(l) && have[e]
					}) {
					used = true
					continue
				}
				if !slices.Contains(lost, round) {
					lost = append(lost, round)
				}
				if failed++; failed <= 3 {
					t.Errorf("round %d: %q is gone without a conflict\nbase %q\nours %q\ntheirs %q\ngot %q",
						round, l, render(base), render(o[0]), render(o[1]), got)
				}
			}
		}
		if stop {
			stopped++
		}
		if used {
			excepted++
		}
	}
	if failed > 0 {
		t.Errorf("%d lines gone without a conflict, in rounds %v", failed, lost)
	}
	t.Logf("%d rounds, %d stopped, %d used the exception", rounds, stopped, excepted)
}
