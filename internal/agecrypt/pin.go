package agecrypt

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/MarimerLLC/claude-utils/internal/gitwt"
)

// ErrRecipientsUnreviewed means the work-tree's .age-recipients differs from
// the set this host pinned. Anyone with write access to the remote can change
// that file, so until a person accepts the change nothing is committed or
// pushed, and nothing is ever encrypted to the new keys.
var ErrRecipientsUnreviewed = errors.New("the recipients or a .gitattributes changed upstream and are not reviewed: nothing is committed or pushed (review with `claude-memsync recipients list`, then `recipients accept --yes`)")

const (
	pinFile      = "memage-pinned"
	pinAttrsFile = "memage-pinned-attrs"
)

// attrsPaths lists, sorted, every .gitattributes of the work-tree (tracked or
// not). attrsDigest and AttrsFiles both build on it, so what a review shows
// and binds is always what a pin covers.
func attrsPaths(repo *gitwt.Repo) ([]string, error) {
	out, err := repo.RunClean("ls-files", "-z", "-c", "-o", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, p := range strings.Split(out, "\x00") {
		if p == ".gitattributes" || strings.HasSuffix(p, "/.gitattributes") {
			names = append(names, p)
		}
	}
	sort.Strings(names)
	return names, nil
}

// attrsDigest hashes every .gitattributes in the work-tree (tracked or not):
// a change to any of them is reviewed like a recipients change.
func attrsDigest(repo *gitwt.Repo) (string, error) {
	names, err := attrsPaths(repo)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, p := range names {
		b, err := os.ReadFile(filepath.Join(repo.Dir, filepath.FromSlash(p)))
		if err != nil {
			continue
		}
		fmt.Fprintf(h, "%s\x00%d\x00", p, len(b))
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// AttrsFile is one .gitattributes file of the work-tree (tracked or not) and
// the sha256 of its content, hex.
type AttrsFile struct {
	Path string
	Hash string
}

// AttrsFiles lists every .gitattributes of the work-tree, sorted by path, as
// attrsDigest sees them, so a review can show and bind exactly what a pin of
// the attributes would cover. A file that cannot be read is left out, as there.
func AttrsFiles(repo *gitwt.Repo) ([]AttrsFile, error) {
	names, err := attrsPaths(repo)
	if err != nil {
		return nil, err
	}
	var files []AttrsFile
	for _, p := range names {
		b, err := os.ReadFile(filepath.Join(repo.Dir, filepath.FromSlash(p)))
		if err != nil {
			continue
		}
		sum := sha256.Sum256(b)
		files = append(files, AttrsFile{Path: p, Hash: hex.EncodeToString(sum[:])})
	}
	return files, nil
}

// pinPathFor is the pinned set's file, in the git dir (never committed).
func pinPathFor(gitCommonDir string) string { return filepath.Join(gitCommonDir, pinFile) }

func gitCommonDir(repo *gitwt.Repo) (string, error) {
	out, err := repo.Run("rev-parse", "--git-common-dir")
	if err != nil {
		return "", err
	}
	d := strings.TrimSpace(out)
	if !filepath.IsAbs(d) {
		d = filepath.Join(repo.Dir, d)
	}
	return d, nil
}

func (r *Recipients) canonText() string {
	c := append([]string(nil), r.canon...)
	sort.Strings(c)
	return strings.Join(c, "\n") + "\n"
}

// PinCurrent pins the recipient set in the work-tree's .age-recipients. Init
// calls it, and so do `recipients add|remove|accept`: the pin changes only by a
// decision on this host.
func PinCurrent(repo *gitwt.Repo) error {
	data, err := os.ReadFile(filepath.Join(repo.Dir, RecipientsFile))
	if err != nil {
		return err
	}
	r, err := ParseRecipients(data)
	if err != nil {
		return err
	}
	if r.Len() == 0 {
		return errors.New("refusing to pin an empty recipient set")
	}
	d, err := gitCommonDir(repo)
	if err != nil {
		return err
	}
	tmp := pinPathFor(d) + ".tmp"
	if err := os.WriteFile(tmp, []byte(r.canonText()), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, pinPathFor(d)); err != nil {
		return err
	}
	dg, err := attrsDigest(repo)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(d, pinAttrsFile), []byte(dg+"\n"), 0o600)
}

func readPin(repo *gitwt.Repo) (*Recipients, error) {
	d, err := gitCommonDir(repo)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(pinPathFor(d))
	if err != nil {
		return nil, err
	}
	return ParseRecipients(data)
}

// Unreviewed reports whether encryption is on and the work-tree's recipients
// differ from the pinned set (or no set is pinned). It returns the fingerprint
// of the work-tree set for logging.
func Unreviewed(repo *gitwt.Repo) (bool, string) {
	if !Enabled(repo) {
		return false, ""
	}
	pin, err := readPin(repo)
	if err != nil {
		return true, "unpinned"
	}
	data, err := os.ReadFile(filepath.Join(repo.Dir, RecipientsFile))
	if err != nil {
		return true, "missing"
	}
	cur, err := ParseRecipients(data)
	if err != nil {
		return true, "invalid"
	}
	d, derr := gitCommonDir(repo)
	if derr != nil {
		return true, "nogitdir"
	}
	want, err := os.ReadFile(filepath.Join(d, pinAttrsFile))
	have, herr := attrsDigest(repo)
	if err != nil || herr != nil || strings.TrimSpace(string(want)) != have {
		return true, cur.Fingerprint() + "+attrs:" + have
	}
	return cur.Fingerprint() != pin.Fingerprint(), cur.Fingerprint() + "+attrs:" + have
}

func keyPrint(canon string) string {
	sum := sha256.Sum256([]byte(canon))
	return hex.EncodeToString(sum[:6])
}

// RecipientsDiff lists, as short fingerprints only, the keys in the work-tree
// that are not pinned and the pinned keys that are gone from it.
func RecipientsDiff(repo *gitwt.Repo) (added, removed []string, err error) {
	pin, err := readPin(repo)
	if err != nil {
		return nil, nil, fmt.Errorf("no pinned recipients: %w", err)
	}
	data, err := os.ReadFile(filepath.Join(repo.Dir, RecipientsFile))
	if err != nil {
		return nil, nil, err
	}
	cur, err := ParseRecipients(data)
	if err != nil {
		return nil, nil, err
	}
	in := func(l []string, s string) bool {
		for _, x := range l {
			if x == s {
				return true
			}
		}
		return false
	}
	for _, c := range cur.canon {
		if !in(pin.canon, c) {
			added = append(added, printWithLabel(c))
		}
	}
	for _, c := range pin.canon {
		if !in(cur.canon, c) {
			removed = append(removed, printWithLabel(c))
		}
	}
	return added, removed, nil
}

// AttrsChange describes a .gitattributes in the work-tree that differs from the
// one seen when the recipients were pinned.
type AttrsChange struct {
	// Commit is the short hash of the last commit that touched a .gitattributes
	// ("" when there is none).
	Commit string
	// Uncommitted is set when a .gitattributes has changes (or is new) in the
	// work-tree that no commit holds.
	Uncommitted bool
}

var attrsPathspecs = []string{"--", ".gitattributes", ":(glob)**/.gitattributes"}

// AttrsChanged reports whether any .gitattributes differs from the pinned
// digest, and where the change came from. It is part of the review: a changed
// .gitattributes can route files through a different filter. It is not a key,
// so RecipientsDiff does not list it.
func AttrsChanged(repo *gitwt.Repo) (AttrsChange, bool) {
	d, err := gitCommonDir(repo)
	if err != nil {
		return AttrsChange{}, false
	}
	want, _ := os.ReadFile(filepath.Join(d, pinAttrsFile))
	have, _ := attrsDigest(repo)
	if strings.TrimSpace(string(want)) == have {
		return AttrsChange{}, false
	}
	var ch AttrsChange
	if out, err := repo.Run(append([]string{"status", "--porcelain"}, attrsPathspecs...)...); err == nil && strings.TrimSpace(out) != "" {
		ch.Uncommitted = true
	}
	if out, err := repo.Run(append([]string{"log", "-1", "--format=%h"}, attrsPathspecs...)...); err == nil {
		ch.Commit = strings.TrimSpace(out)
	}
	return ch, true
}

// printWithLabel is the short fingerprint of a reviewed entry's key, with its
// host label when it has one, so a swapped label is visible in the review.
func printWithLabel(c string) string {
	k, l := splitCanon(c)
	if l == "" {
		return keyPrint(k)
	}
	return keyPrint(k) + " (host:" + l + ")"
}

// PinnedFingerprints lists the short fingerprint of each pinned key.
func PinnedFingerprints(repo *gitwt.Repo) []string {
	pin, err := readPin(repo)
	if err != nil {
		return nil
	}
	var out []string
	for _, c := range pin.canon {
		out = append(out, keyPrint(c))
	}
	return out
}
