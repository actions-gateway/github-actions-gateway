package eventnote_test

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/actions-gateway/github-actions-gateway/api/eventnote"
	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestCap(t *testing.T) {
	// cut is the longest prefix a cut note keeps beside the marker.
	cut := 1024 - len(eventnote.Marker)
	a := func(n int) string { return strings.Repeat("a", n) }

	for name, tc := range map[string]struct{ in, want string }{
		"short":            {"pod refused", "pod refused"},
		"exactly 1024":     {a(1024), a(1024)},
		"1025":             {a(1025), a(cut) + eventnote.Marker},
		"far over":         {a(9000), a(cut) + eventnote.Marker},
		"rune ends on cut": {a(cut-2) + "é" + a(100), a(cut-2) + "é" + eventnote.Marker},
		"cut in 2-byte":    {a(cut-1) + "é" + a(100), a(cut-1) + eventnote.Marker},
		"cut in 3-byte":    {a(cut-2) + "€" + a(100), a(cut-2) + eventnote.Marker},
		"cut in 4-byte":    {a(cut-3) + "😀" + a(100), a(cut-3) + eventnote.Marker},
		"multi-byte fits":  {strings.Repeat("é", 512), strings.Repeat("é", 512)},
		"invalid UTF-8":    {"a\xffb", "a\uFFFDb"},
	} {
		t.Run(name, func(t *testing.T) {
			got := eventnote.Cap(tc.in)
			assert.Equal(t, tc.want, got)
			assert.LessOrEqual(t, len(got), 1024)
			assert.True(t, utf8.ValidString(got))
		})
	}
}

type recorded struct{ note string }

func (r *recorded) Eventf(_, _ runtime.Object, _, _, _, note string, args ...any) {
	r.note = fmt.Sprintf(note, args...)
}

// TestWrap: the cap applies to the formatted note, and a % in an argument or in
// the capped text is not read as a verb again.
func TestWrap(t *testing.T) {
	var r recorded
	w := eventnote.Wrap(&r)

	w.Eventf(nil, nil, "Warning", "R", "A", "pod %s: %v", "p", "100% refused")
	assert.Equal(t, "pod p: 100% refused", r.note)

	w.Eventf(nil, nil, "Warning", "R", "A", "denied: %s", strings.Repeat("%", 2000))
	assert.Len(t, r.note, 1024)
	assert.True(t, strings.HasSuffix(r.note, eventnote.Marker))
	assert.NotContains(t, r.note, "%!")
}
