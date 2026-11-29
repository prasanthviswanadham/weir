package diff

import (
	"strings"
	"testing"
)

func TestUnified(t *testing.T) {
	a := "a\nb\nc\nd\ne\nf\ng\nh\n"
	b := "a\nb\nc\nD\ne\nf\ng\nh\ni\n"
	out := Unified("x.yaml", a, b, true)
	for _, want := range []string{"--- a/x.yaml", "+++ b/x.yaml", "-d", "+D", "+i"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if Unified("x", a, a, true) != "" {
		t.Error("equal files must give empty diff")
	}
	if !strings.Contains(Unified("n", "", "new\n", false), "--- /dev/null") {
		t.Error("new file header")
	}
}
