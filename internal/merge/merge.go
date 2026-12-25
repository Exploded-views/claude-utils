// Package merge implements semantic 3-way merge for Claude Code MEMORY.md files.
//
// MEMORY.md content typically takes one of two shapes:
//   - Strict-index: a flat list of "- [Title](file.md) — hook" entries (per
//     Claude Code's auto-memory system prompt).
//   - Free-form sectioned: H2-headed sections with arbitrary markdown bodies
//     (a common organic style for project knowledge).
//
// Both shapes split cleanly on H2 (^##\s) headings. We parse a file into
// blocks (a leading preamble plus zero or more sections), then merge by
// section key. Within a section, lists are merged entry by entry, apart from
// the text above them (see mergeBodies). What cannot be merged that way is
// left to `git merge-file` for a standard 3-way text merge of the body.
package merge

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/MarimerLLC/claude-utils/internal/gitwt"
)

// PreambleKey is the synthetic key used for content before the first H2 heading.
const PreambleKey = "__preamble__"

// Block represents one parsed section (or the preamble) of a MEMORY.md file.
type Block struct {
	Heading string // full heading line including trailing newline; "" for preamble
	Key     string // normalized key used to match blocks across versions
	Body    string // raw body content from after heading line up to next heading
}

// dupKeySep separates a heading key from its occurrence number when one
// document repeats the same H2 (or two headings that differ only in case,
// since keys are lowercased). Without this, blocksByKey would collapse them
// into a single map entry and every section but the last would be dropped —
// silent data loss, even on a merge where nothing actually changed.
//
// The separator is a NUL byte because it cannot occur in real markdown, so a
// disambiguated key can never collide with a genuine heading's key. Keys are
// internal to the merge algorithm and never appear in the output; only
// Block.Heading is written.
const dupKeySep = "\x00#"

var headingRe = regexp.MustCompile(`(?m)^##[ \t]+.*$`)

// Parse splits MEMORY.md content into blocks keyed by H2 heading. Repeated
// headings within one document are disambiguated by occurrence, so no block
// is lost when blocks are mapped by key. Cross-document matching stays
// case-insensitive; only same-document repeats are separated. Merge then
// re-keys repeats with alignRepeats, so a copy is matched to the copy it came
// from rather than to whichever copy sits at the same position.
func Parse(content string) []Block {
	indices := headingRe.FindAllStringIndex(content, -1)
	if len(indices) == 0 {
		return []Block{{Heading: "", Key: PreambleKey, Body: content}}
	}
	var blocks []Block
	if indices[0][0] > 0 {
		blocks = append(blocks, Block{Heading: "", Key: PreambleKey, Body: content[:indices[0][0]]})
	}
	occurrences := map[string]int{}
	for i, idx := range indices {
		start := idx[0]
		end := len(content)
		if i+1 < len(indices) {
			end = indices[i+1][0]
		}
		// Heading line is from start through the newline (inclusive if present).
		hdrEnd := strings.Index(content[start:end], "\n")
		var heading, body string
		if hdrEnd < 0 {
			heading = content[start:end]
		} else {
			heading = content[start : start+hdrEnd+1]
			body = content[start+hdrEnd+1 : end]
		}
		key := normalizeKey(strings.TrimSpace(strings.TrimLeft(strings.TrimRight(heading, "\r\n"), "#")))
		occurrences[key]++
		// First occurrence keeps the plain key so cross-document matching is
		// unaffected; repeats get an occurrence-numbered variant.
		if n := occurrences[key]; n > 1 {
			key = fmt.Sprintf("%s%s%d", key, dupKeySep, n)
		}
		blocks = append(blocks, Block{Heading: heading, Key: key, Body: body})
	}
	return blocks
}

func normalizeKey(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// bodyEqual compares two bodies ignoring trailing whitespace. This treats
// the blank-line separator that the parser attributes to whichever block
// precedes a new section as not-a-change.
func bodyEqual(a, b string) bool {
	return strings.TrimRight(a, " \t\r\n") == strings.TrimRight(b, " \t\r\n")
}

// Merge performs a 3-way semantic merge of MEMORY.md content.
// Returns the merged content and whether unresolved conflicts remain.
//
// A side with nothing but blank lines has deleted nothing: the other side is
// returned as it is, and two blank sides give an empty file.
func Merge(base, ours, theirs string) (string, bool) {
	switch oursBlank, theirsBlank := strings.TrimSpace(ours) == "", strings.TrimSpace(theirs) == ""; {
	case oursBlank && theirsBlank:
		return "", false
	case oursBlank:
		return theirs, false
	case theirsBlank:
		return ours, false
	}
	bb := Parse(base)
	ob := Parse(ours)
	tb := Parse(theirs)
	alignRepeats(bb, ob, tb)

	baseMap := blocksByKey(bb)
	oursMap := blocksByKey(ob)
	theirsMap := blocksByKey(tb)

	// Output order: keys in ours order first, then any theirs-only keys.
	seen := map[string]bool{}
	var order []string
	for _, b := range ob {
		if !seen[b.Key] {
			order = append(order, b.Key)
			seen[b.Key] = true
		}
	}
	for _, b := range tb {
		if !seen[b.Key] {
			order = append(order, b.Key)
			seen[b.Key] = true
		}
	}

	var out strings.Builder
	hadConflict := false
	first := true
	for _, key := range order {
		bO, inOurs := oursMap[key]
		bT, inTheirs := theirsMap[key]
		bB, inBase := baseMap[key]

		var result Block
		var keep bool
		var conflict bool

		switch {
		case inOurs && inTheirs:
			if bO.Heading == bT.Heading && bodyEqual(bO.Body, bT.Body) {
				result = bO
				keep = true
				break
			}
			// If one side is unchanged from base (modulo trailing whitespace),
			// the other side wins outright — no merge needed.
			if inBase && bO.Heading == bB.Heading && bodyEqual(bO.Body, bB.Body) {
				result = bT
				keep = true
				break
			}
			if inBase && bT.Heading == bB.Heading && bodyEqual(bT.Body, bB.Body) {
				result = bO
				keep = true
				break
			}
			heading := chooseHeading(bO, bT, bB, inBase)
			baseBody := ""
			if inBase {
				baseBody = bB.Body
			}
			merged, conf := mergeBodies(baseBody, bO.Body, bT.Body)
			result = Block{Heading: heading, Key: key, Body: merged}
			conflict = conf
			keep = true

		case inOurs && !inTheirs:
			// Theirs lacks the block. If base had it ~identical to ours, theirs deleted it — accept.
			if inBase && bO.Heading == bB.Heading && bodyEqual(bO.Body, bB.Body) {
				keep = false
			} else {
				result = bO
				keep = true
			}

		case !inOurs && inTheirs:
			if inBase && bT.Heading == bB.Heading && bodyEqual(bT.Body, bB.Body) {
				keep = false
			} else {
				result = bT
				keep = true
			}
		}

		if !keep {
			continue
		}
		body := strings.TrimRight(result.Body, "\r\n")
		if !first {
			out.WriteString("\n") // blank-line separator before each non-first block
		}
		out.WriteString(result.Heading)
		if body != "" {
			// A heading from a file that ended on it has no line end of its own.
			if result.Heading != "" && !strings.HasSuffix(result.Heading, "\n") {
				out.WriteString("\n")
			}
			out.WriteString(body)
			out.WriteString("\n")
		}
		first = false
		if conflict {
			hadConflict = true
		}
	}
	return out.String(), hadConflict
}

func chooseHeading(o, t, b Block, inBase bool) string {
	if !inBase {
		return o.Heading
	}
	// If ours unchanged from base, prefer theirs heading; if theirs unchanged, prefer ours.
	if o.Heading == b.Heading {
		return t.Heading
	}
	if t.Heading == b.Heading {
		return o.Heading
	}
	return o.Heading
}

// groupKey returns the heading key a block was parsed under, without the
// occurrence suffix Parse adds to a repeated heading.
func groupKey(key string) string {
	g, _, _ := strings.Cut(key, dupKeySep)
	return g
}

// alignRepeats re-keys the copies of each repeated heading so that every copy
// in ours and theirs is matched to the base copy it came from, not merely to
// the copy at the same position. Parse numbers repeats by position alone,
// which goes wrong as soon as one side adds or deletes an earlier copy: every
// later copy shifts onto the wrong counterpart, and the merge then brings back
// deleted text or reports a conflict between unrelated sections.
//
// Copies are aligned the way a line diff aligns lines. Copies whose body is
// unchanged from a base copy are anchors, found as a longest common
// subsequence so their order is respected. Between two anchors, the remaining
// copies pair with the remaining base copies in order. Copies that neither
// side matched to base are aligned between ours and theirs the same way, and
// any copy still unmatched gets a key of its own, so it is kept.
//
// Headings that appear at most once in every version are left alone, so their
// matching is exactly what it was before.
func alignRepeats(base, ours, theirs []Block) {
	type copies struct{ base, ours, theirs []int }
	groups := map[string]*copies{}
	collect := func(blocks []Block, pick func(*copies) *[]int) {
		for i, b := range blocks {
			if b.Heading == "" {
				continue // preamble
			}
			g := groupKey(b.Key)
			if groups[g] == nil {
				groups[g] = &copies{}
			}
			p := pick(groups[g])
			*p = append(*p, i)
		}
	}
	collect(base, func(c *copies) *[]int { return &c.base })
	collect(ours, func(c *copies) *[]int { return &c.ours })
	collect(theirs, func(c *copies) *[]int { return &c.theirs })

	bodies := func(blocks []Block, idx []int) []string {
		out := make([]string, len(idx))
		for i, j := range idx {
			out[i] = blocks[j].Body
		}
		return out
	}

	for g, c := range groups {
		if len(c.base) <= 1 && len(c.ours) <= 1 && len(c.theirs) <= 1 {
			continue
		}
		baseBodies := bodies(base, c.base)

		// Match each side against base; base copies keep their Parse keys.
		leftovers := func(blocks []Block, idx []int) []int {
			var rest []int
			for i, m := range alignCopies(bodies(blocks, idx), baseBodies) {
				if m >= 0 {
					blocks[idx[i]].Key = base[c.base[m]].Key
				} else {
					rest = append(rest, idx[i])
				}
			}
			return rest
		}
		restO := leftovers(ours, c.ours)
		restT := leftovers(theirs, c.theirs)

		// Copies with no base counterpart: pair ours with theirs, so the same
		// copy added (or kept, with an empty base) on both sides is merged
		// rather than duplicated.
		pairedT := make([]bool, len(restT))
		for i, m := range alignCopies(bodies(ours, restO), bodies(theirs, restT)) {
			if m >= 0 {
				k := fmt.Sprintf("%s%snew%d", g, dupKeySep, i)
				ours[restO[i]].Key = k
				theirs[restT[m]].Key = k
				pairedT[m] = true
			} else {
				ours[restO[i]].Key = fmt.Sprintf("%s%sours%d", g, dupKeySep, i)
			}
		}
		for j, paired := range pairedT {
			if !paired {
				theirs[restT[j]].Key = fmt.Sprintf("%s%stheirs%d", g, dupKeySep, j)
			}
		}
	}
}

// maxAlignCells caps alignCopies' table (about 8 MB of ints): a heading
// repeated hundreds of times in one MEMORY.md stays well under it.
const maxAlignCells = 1 << 20

// alignCopies matches the bodies in a to the bodies in b, preserving order,
// and returns for each element of a the index of its match in b, or -1.
// Equal bodies are matched first (a longest common subsequence); between two
// such anchors, unmatched elements of a and b pair up in order.
//
// Over maxAlignCells the table is not built: the copies pair up by position,
// the rule used between anchors, so memory stays linear in the copy count.
// That gives up the anchoring above the cap (over about 1000 copies of one
// heading a side): a side that inserts or deletes a copy can then pair later
// copies with the wrong counterpart, which shows as a conflict or, when
// neighbouring bodies are near-identical, an edit kept on the wrong copy.
// No copy is dropped.
func alignCopies(a, b []string) []int {
	n, m := len(a), len(b)
	if (n+1)*(m+1) > maxAlignCells {
		match := make([]int, n)
		for i := range match {
			match[i] = -1
			if i < m {
				match[i] = i
			}
		}
		return match
	}
	// lcs[i][j] is the length of the longest common subsequence of a[i:] and b[j:].
	lcs := make([][]int, n+1)
	for i := range lcs {
		lcs[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if bodyEqual(a[i], b[j]) {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}

	match := make([]int, n)
	for i := range match {
		match[i] = -1
	}
	var gapA, gapB []int
	flush := func() {
		for k := 0; k < len(gapA) && k < len(gapB); k++ {
			match[gapA[k]] = gapB[k]
		}
		gapA, gapB = gapA[:0], gapB[:0]
	}
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case bodyEqual(a[i], b[j]):
			flush()
			match[i] = j
			i++
			j++
		case lcs[i+1][j] >= lcs[i][j+1]:
			gapA = append(gapA, i)
			i++
		default:
			gapB = append(gapB, j)
			j++
		}
	}
	for ; i < n; i++ {
		gapA = append(gapA, i)
	}
	for ; j < m; j++ {
		gapB = append(gapB, j)
	}
	flush()
	return match
}

func blocksByKey(blocks []Block) map[string]Block {
	m := make(map[string]Block, len(blocks))
	for _, b := range blocks {
		m[b.Key] = b
	}
	return m
}

// mergeBodies merges three textual bodies. A body is its head (everything
// before the first list line, such as a "# Title") and its list (the rest).
// When the lists can be merged entry by entry (see listsMergeable), the heads
// are merged as text and the lists by mergeList, which also honours deletions.
// Otherwise two pure lists are unioned, and anything else is left to
// `git merge-file`.
func mergeBodies(base, ours, theirs string) (string, bool) {
	baseHead, baseList := splitList(base)
	oursHead, oursList := splitList(ours)
	theirsHead, theirsList := splitList(theirs)

	headed := strings.TrimSpace(oursHead) != "" || strings.TrimSpace(theirsHead) != ""
	noBase := strings.TrimSpace(base) == ""
	if listsMergeable(headed, noBase, baseList, oursList, theirsList) {
		head, conflict := mergeHead(baseHead, oursHead, theirsHead)
		if conflict {
			whole, _ := mergeDiff3(base, ours, theirs)
			return whole, true
		}
		// The blank lines between head and list come from a side that has a
		// list: the longer of the two, and of two equally long the one that
		// sorts last, whichever side it is. With no head there are none.
		gap := ""
		if oursList != "" {
			gap = trailingSpace(oursHead)
		}
		if theirsList != "" {
			if g := trailingSpace(theirsHead); len(g) > len(gap) || len(g) == len(gap) && g > gap {
				gap = g
			}
		}
		switch {
		case head == "":
			gap = ""
		case gap == "":
			gap = "\n"
		}
		return head + gap + mergeList(baseList, oursList, theirsList, true, !noBase), false
	}
	if isListy(ours) && isListy(theirs) {
		return mergeList(base, ours, theirs, false, false), false
	}
	return mergeDiff3(base, ours, theirs)
}

func isItem(line string) bool {
	t := strings.TrimSpace(line)
	return strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ")
}

// splitList cuts a body in front of its first list line.
func splitList(body string) (head, list string) {
	at := 0
	for _, l := range strings.SplitAfter(body, "\n") {
		if isItem(l) {
			break
		}
		at += len(l)
	}
	return body[:at], body[at:]
}

// listsMergeable reports whether the list parts of the three bodies can be
// merged entry by entry. At least one side must have a list, and each part must
// be empty or hold one entry per line, all indented alike: an entry over
// several lines, a nested list or text after the list is never guessed at.
//
// mergeList takes two lines with one link for one entry. In a body with a head
// it must not choose between two texts, so the body is merged as text instead
// where a version has two such lines that differ, where ours and theirs each
// have one that the other lacks and base did not have, or, with no base, where
// the two have two between them. With nothing above the list, such lines count
// as one entry only when ours and theirs both have a list.
func listsMergeable(headed, noBase bool, base, ours, theirs string) bool {
	if ours == "" && theirs == "" {
		return false
	}
	indents := map[string]bool{}
	for _, list := range []string{base, ours, theirs} {
		if list != "" && !isListy(list) {
			return false
		}
		for _, l := range strings.Split(list, "\n") {
			if isItem(l) {
				indents[l[:len(l)-len(strings.TrimLeft(l, " \t"))]] = true
			}
		}
	}
	if len(indents) > 1 {
		return false
	}
	if !headed {
		// The union of two lines with one link is the released rule for two
		// lists only.
		return ours != "" && theirs != "" || !twoLinesOneKey(ours+"\n"+theirs)
	}
	if noBase {
		// Two texts for one entry, one on each side, can't be told apart here.
		return !twoLinesOneKey(ours + "\n" + theirs)
	}
	// With two old lines for one key, neither says which of them a side edited.
	return !twoLinesOneKey(base) && !twoLinesOneKey(ours) && !twoLinesOneKey(theirs) &&
		!twoNewTexts(base, ours, theirs)
}

// twoNewTexts reports whether ours and theirs each wrote a line for one key
// anew, and not the same line. It takes each side to have one line per key.
func twoNewTexts(base, ours, theirs string) bool {
	old := map[string]bool{}
	for _, l := range strings.Split(base, "\n") {
		old[strings.TrimSpace(l)] = true
	}
	written := map[string]string{} // by key, the lines ours has and base had not
	for _, l := range strings.Split(ours, "\n") {
		if t := strings.TrimSpace(l); !old[t] {
			written[listKey(t)] = t
		}
	}
	for _, l := range strings.Split(theirs, "\n") {
		if t := strings.TrimSpace(l); !old[t] {
			if other, ok := written[listKey(t)]; ok && other != t {
				return true
			}
		}
	}
	return false
}

func twoLinesOneKey(list string) bool {
	seen := map[string]string{}
	for _, l := range strings.Split(list, "\n") {
		t := strings.TrimSpace(l)
		if t == "" {
			continue
		}
		k := listKey(t)
		if first, ok := seen[k]; ok && first != t {
			return true
		}
		seen[k] = t
	}
	return false
}

func trailingSpace(s string) string {
	return s[len(strings.TrimRight(s, " \t\r\n")):]
}

// mergeHead merges the heads of three bodies, without their trailing blank
// lines, which the caller puts back.
func mergeHead(base, ours, theirs string) (string, bool) {
	b := strings.TrimRight(base, " \t\r\n")
	o := strings.TrimRight(ours, " \t\r\n")
	t := strings.TrimRight(theirs, " \t\r\n")
	switch {
	case o == t || t == b:
		return o, false
	case o == b:
		return t, false
	}
	merged, conflict := mergeDiff3(b+"\n", o+"\n", t+"\n")
	return strings.TrimRight(merged, " \t\r\n"), conflict
}

func isListy(body string) bool {
	lines := strings.Split(body, "\n")
	nonEmpty := 0
	listLines := 0
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" {
			continue
		}
		nonEmpty++
		if strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ") {
			listLines++
		}
	}
	return nonEmpty > 0 && listLines == nonEmpty
}

var listLinkRe = regexp.MustCompile(`\[[^\]]*\]\(([^)]+)\)`)

func listKey(line string) string {
	if m := listLinkRe.FindStringSubmatch(line); m != nil {
		return m[1]
	}
	return strings.TrimSpace(line)
}

// mergeList unions two list bodies by entry, preserving the order from ours and
// appending any items only in theirs. An item both sides list keeps ours'
// line, unless ours left it as it was in base and theirs edited it: then
// theirs' edit is taken, so an updated description from the other PC isn't
// reverted just because this PC touched a different item in the section.
//
// With drop, deletions count line by line: where one side has no line at all for
// an entry, each line of the other side for it that was in base goes, and each
// line that side wrote anew stays. So an edited entry stays. An empty base drops
// nothing.
//
// A side deletes only while it still holds at least one entry that base had,
// edited or not. A list that was emptied, rewritten as text, replaced or cut
// off altogether has deleted nothing: lost notes are worse than entries that
// come back. So the only entry of a list comes back when it is deleted while
// the other side changes that list.
//
// With either, the order doesn't depend on which side is ours (see
// placeByBase); without it, or when a side moved entries, ours comes first.
func mergeList(base, ours, theirs string, drop, either bool) string {
	lines := func(s string) map[string]string {
		m := map[string]string{}
		for _, l := range strings.Split(s, "\n") {
			if t := strings.TrimSpace(l); t != "" {
				if k := listKey(l); m[k] == "" {
					m[k] = t
				}
			}
		}
		return m
	}
	baseLines, oursLines, theirsLines := lines(base), lines(ours), lines(theirs)
	inBase := map[string]bool{} // every line of base, trimmed
	for _, l := range strings.Split(base, "\n") {
		inBase[strings.TrimSpace(l)] = true
	}

	seen := map[string]bool{}
	chosen := map[string]string{}
	var out []string
	add := func(s string, fromOurs bool) {
		other := oursLines
		if fromOurs {
			other = theirsLines
		}
		// Whether the other side can have deleted anything: it has to hold
		// an entry of base still.
		deletes := false
		for k := range other {
			if drop && baseLines[k] != "" {
				deletes = true
			}
		}
		for _, l := range strings.Split(s, "\n") {
			t := strings.TrimSpace(l)
			if t == "" {
				continue
			}
			k := listKey(l)
			// The other side removed the entry: a line as in base goes too.
			if deletes && inBase[t] && other[k] == "" {
				continue
			}
			if seen[k] {
				continue
			}
			seen[k] = true
			if fromOurs {
				if b, inBase := baseLines[k]; inBase && b == t {
					if th, inTheirs := theirsLines[k]; inTheirs && th != t {
						l = strings.Replace(l, t, th, 1) // keep ours' indentation
					}
				}
			}
			out = append(out, l)
			chosen[k] = l
		}
	}
	add(ours, true)
	add(theirs, false)
	if either {
		if placed, ok := placeByBase(base, ours, theirs, chosen); ok {
			out = placed
		}
	}
	body := strings.Join(out, "\n")
	if len(out) > 0 && (strings.HasSuffix(ours, "\n") || strings.HasSuffix(theirs, "\n")) {
		body += "\n"
	}
	return body
}

// placeByBase orders the chosen lines, keyed by entry, on base's order: an
// added entry follows the base entry it follows on its side. The runs that the
// two sides add at one place are ordered by their text. It reports false when
// a side's base entries are not in base's order, which means it moved some.
func placeByBase(base, ours, theirs string, chosen map[string]string) ([]string, bool) {
	entries := func(s string) []string {
		var out []string
		for _, l := range strings.Split(s, "\n") {
			if t := strings.TrimSpace(l); t != "" {
				out = append(out, t)
			}
		}
		return out
	}
	var baseKeys []string
	for _, t := range entries(base) {
		baseKeys = append(baseKeys, listKey(t))
	}
	// runs maps a position in baseKeys (-1: the start) to what a side adds after it.
	runs := func(side string) (map[int][]string, bool) {
		added := map[int][]string{}
		at := -1
		for _, t := range entries(side) {
			k := listKey(t)
			if !slices.Contains(baseKeys, k) {
				added[at] = append(added[at], t)
				continue
			}
			next := slices.Index(baseKeys[at+1:], k)
			if next < 0 {
				return nil, false
			}
			at += 1 + next
		}
		return added, true
	}
	o, oursInOrder := runs(ours)
	t, theirsInOrder := runs(theirs)
	if !oursInOrder || !theirsInOrder {
		return nil, false
	}

	var out []string
	seen := map[string]bool{}
	emit := func(k string) {
		if l, ok := chosen[k]; ok && !seen[k] {
			seen[k] = true
			out = append(out, l)
		}
	}
	addRuns := func(at int) {
		first, second := o[at], t[at]
		if slices.Compare(second, first) < 0 {
			first, second = second, first
		}
		for _, l := range slices.Concat(first, second) {
			emit(listKey(l))
		}
	}
	addRuns(-1)
	for i, k := range baseKeys {
		emit(k)
		addRuns(i)
	}
	return out, true
}

// mergeDiff3 shells out to `git merge-file -p` for a 3-way text merge.
// Returns the merged content (which may contain conflict markers) and whether
// any conflicts occurred.
func mergeDiff3(base, ours, theirs string) (string, bool) {
	dir, err := os.MkdirTemp("", "memmerge-*")
	if err != nil {
		return ours, true
	}
	defer os.RemoveAll(dir)

	bp := filepath.Join(dir, "base")
	op := filepath.Join(dir, "ours")
	tp := filepath.Join(dir, "theirs")
	for _, w := range []struct {
		path, content string
	}{{bp, base}, {op, ours}, {tp, theirs}} {
		if err := os.WriteFile(w.path, []byte(w.content), 0600); err != nil {
			return ours, true
		}
	}

	cmd := gitwt.Command(gitwt.Opts{}, "merge-file", "-p", op, bp, tp)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	result := stdout.String()

	if err == nil {
		return result, false
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		// Positive exit code = number of conflicts; negative = error.
		if exitErr.ExitCode() > 0 {
			return result, true
		}
	}
	// Hard error invoking git — fall back to ours with conflict marker block.
	return ours + fmt.Sprintf("\n<!-- claude-memmerge: git merge-file failed: %s -->\n", strings.TrimSpace(stderr.String())), true
}
