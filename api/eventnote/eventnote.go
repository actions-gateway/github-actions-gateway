// Package eventnote keeps an Event's note within what the API server accepts.
package eventnote

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/runtime"
)

const (
	// Limit is the longest note, in bytes, the API server takes on an
	// events.k8s.io/v1 create; a longer one loses the whole Event.
	Limit = 1024
	// Marker ends a note that Cap cut.
	Marker = "…(truncated)"
)

// Cap returns note as valid UTF-8 of at most Limit bytes, cut at a rune
// boundary and ending in Marker when it was longer.
func Cap(note string) string {
	// An invalid byte grows to a three-byte U+FFFD when encoded as JSON.
	note = strings.ToValidUTF8(note, string(utf8.RuneError))
	if len(note) <= Limit {
		return note
	}
	end := Limit - len(Marker)
	for !utf8.RuneStart(note[end]) {
		end--
	}
	return note[:end] + Marker
}

// Recorder is the method set of client-go's events.EventRecorder.
type Recorder interface {
	Eventf(regarding, related runtime.Object, eventtype, reason, action, note string, args ...any)
}

// Wrap returns r with every note passed through Cap. Wrap each recorder where a
// binary obtains it, so no reporter has to bound the text it is handed.
func Wrap(r Recorder) Recorder {
	return capped{r}
}

type capped struct{ next Recorder }

func (c capped) Eventf(regarding, related runtime.Object, eventtype, reason, action, note string, args ...any) {
	c.next.Eventf(regarding, related, eventtype, reason, action, "%s", Cap(fmt.Sprintf(note, args...)))
}
