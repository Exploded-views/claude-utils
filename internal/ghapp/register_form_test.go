package ghapp

import (
	"encoding/json"
	"html"
	"regexp"
	"strings"
	"testing"
)

// A quote or a tag in the name, the address or the state stays inside its
// attribute in the form page, and comes back unchanged when the browser reads it.
func TestRegisterFormKeepsQuotesInside(t *testing.T) {
	evil := `x" onfocus="alert(1)' ><script>alert(2)</script>&quot;`
	manifest, err := json.Marshal(BuildManifest(evil, "https://example.com/?a="+evil, "http://127.0.0.1:1/cb", nil))
	if err != nil {
		t.Fatal(err)
	}
	action := "https://example.com/?state=" + evil
	page := formPage(action, manifest, evil)
	if n := strings.Count(page, "<script>"); n != 1 {
		t.Errorf("%d script elements, want only the template's own", n)
	}
	for name, c := range map[string]struct{ re, want string }{
		"action":   {`action="([^"]*)" method="post">\n`, action},
		"manifest": {`name="manifest" value="([^"]*)">\n`, string(manifest)},
		"state":    {`name="state" value="([^"]*)">\n`, evil},
	} {
		m := regexp.MustCompile(c.re).FindStringSubmatch(page)
		if m == nil {
			t.Errorf("%s: its attribute doesn't end where it should", name)
		} else if got := html.UnescapeString(m[1]); got != c.want {
			t.Errorf("%s = %q, want %q", name, got, c.want)
		}
	}
}
