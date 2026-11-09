package hid

import (
	"sort"
)

//go:generate go run ./layoutgen

// DefaultLayout is the target keyboard layout when none is configured.
const DefaultLayout = "us"

// Stroke is one key with the modifiers that select its level. AltGr is
// the right Alt key, which the layouts use as ISO_Level3_Shift.
type Stroke struct {
	Usage byte
	Shift bool
	AltGr bool
}

const (
	strokeShift = 1 << 8
	strokeAltGr = 1 << 9
)

func decodeStroke(v uint16) Stroke {
	return Stroke{Usage: byte(v & 0xff), Shift: v&strokeShift != 0, AltGr: v&strokeAltGr != 0}
}

// layoutEntry types r with stroke a, then stroke b if b is not 0. Two
// strokes are a dead key followed by the base character.
type layoutEntry struct {
	r    rune
	a, b uint16
}

type layoutTable struct {
	id, name, xkb string
	entries       []layoutEntry
}

// Layout maps characters to keystrokes for one target keyboard layout,
// the layout that the host has set for the keyboard.
type Layout struct {
	t *layoutTable
}

// LayoutInfo names a layout for the UI.
type LayoutInfo struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Layouts lists the supported target layouts.
func Layouts() []LayoutInfo {
	out := make([]LayoutInfo, len(layoutTables))
	for i, t := range layoutTables {
		out[i] = LayoutInfo{ID: t.id, Name: t.name}
	}
	return out
}

// LayoutByID returns the layout with the given ID.
func LayoutByID(id string) (*Layout, bool) {
	for i := range layoutTables {
		if layoutTables[i].id == id {
			return &Layout{t: &layoutTables[i]}, true
		}
	}
	return nil, false
}

// ID returns the layout ID, such as "de".
func (l *Layout) ID() string { return l.t.id }

// Name returns the layout name, such as "German".
func (l *Layout) Name() string { return l.t.name }

// Strokes returns the keystrokes that type r: one stroke, or a dead key
// and the base character. ok is false when the layout cannot type r.
func (l *Layout) Strokes(r rune) ([]Stroke, bool) {
	switch r {
	case '\n':
		return []Stroke{{Usage: 0x28}}, true
	case '\t':
		return []Stroke{{Usage: 0x2b}}, true
	}
	e := l.t.entries
	i := sort.Search(len(e), func(i int) bool { return e[i].r >= r })
	if i == len(e) || e[i].r != r {
		return nil, false
	}
	if e[i].b == 0 {
		return []Stroke{decodeStroke(e[i].a)}, true
	}
	return []Stroke{decodeStroke(e[i].a), decodeStroke(e[i].b)}, true
}

// Unsupported returns the distinct characters of text that the layout
// cannot type, in the order they first appear. Carriage returns are
// ignored because Paste folds them into newlines.
func (l *Layout) Unsupported(text string) []string {
	var out []string
	seen := map[rune]bool{}
	for _, r := range text {
		if r == '\r' || seen[r] {
			continue
		}
		if _, ok := l.Strokes(r); !ok {
			seen[r] = true
			out = append(out, string(r))
		}
	}
	return out
}
