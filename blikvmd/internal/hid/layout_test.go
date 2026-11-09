package hid

import (
	"strings"
	"testing"
)

// layoutCases are tricky characters per layout. The expected keys come
// from the key rows of xkeyboard-config 2.48 (the compiled keymaps,
// levels 1 to 4 being none, Shift, AltGr and Shift+AltGr), written as
// KeyboardEvent codes: "AltGr+KeyQ", or a dead key and the base key
// separated by a space. Where a character is on several keys the choice
// follows the order of the generator (plain or shifted, dead key, AltGr,
// own key over one inherited from "latin", fewer modifiers, lower key
// code). An empty string means the layout cannot type the character.
var layoutCases = map[string]map[rune]string{ //nolint:gochecknoglobals // test table
	"us": {
		'@': "Shift+Digit2", '|': "Shift+Backslash", '~': "Shift+Backquote", '"': "Shift+Quote",
		'\\': "Backslash", '`': "Backquote", 'é': "", '€': "",
	},
	"us-intl": {
		'\'': "Quote Space", '"': "Shift+Quote Space", 'é': "Quote KeyE", '€': "AltGr+Digit5",
		'ñ': "Shift+Backquote KeyN", '^': "Shift+Digit6 Space", '`': "Backquote Space",
		'\\': "Backslash", '@': "Shift+Digit2", 'Ñ': "Shift+Backquote Shift+KeyN",
	},
	"uk": {
		'"': "Shift+Digit2", '@': "Shift+Quote", '#': "Backslash", '~': "Shift+Backslash",
		'\\': "IntlBackslash", '£': "Shift+Digit3", '|': "Shift+IntlBackslash", '€': "AltGr+Digit4",
	},
	"de": {
		'@': "AltGr+KeyQ", '"': "Shift+Digit2", '{': "AltGr+Digit7", '\\': "AltGr+Minus",
		'|': "AltGr+IntlBackslash", '~': "AltGr+BracketRight", '€': "AltGr+KeyE", 'z': "KeyY",
		'y': "KeyZ", '#': "Backslash", '\'': "Shift+Backslash", 'ö': "Semicolon", 'ß': "Minus",
		'^': "Backquote Space", 'é': "Equal KeyE", '`': "Shift+Equal Space", 'â': "Backquote KeyA",
	},
	"de-ch": {
		'@': "AltGr+Digit2", '#': "AltGr+Digit3", 'é': "Shift+Semicolon", 'è': "Shift+BracketLeft",
		'{': "AltGr+Quote", '\\': "AltGr+IntlBackslash", '$': "Backslash", 'z': "KeyY",
		'^': "Equal Space", '~': "AltGr+Equal Space", '|': "AltGr+Digit1", 'ç': "Shift+Digit4",
		'ü': "BracketLeft",
	},
	"fr": {
		'a': "KeyQ", 'q': "KeyA", 'z': "KeyW", 'w': "KeyZ", 'm': "Semicolon", '1': "Shift+Digit1",
		'é': "Digit2", '"': "Digit3", '\'': "Digit4", '@': "AltGr+Digit0", '\\': "AltGr+Digit8",
		'~': "Shift+Backquote", '€': "AltGr+KeyE", '^': "BracketLeft Space", 'ê': "BracketLeft KeyE",
		'$': "BracketRight", '/': "Shift+Period", 'ç': "Digit9", 'à': "Digit0",
	},
	"fr-ch": {
		'é': "Semicolon", 'à': "Quote", 'è': "BracketLeft", 'ö': "Shift+Semicolon",
		'@': "AltGr+Digit2", '$': "Backslash", 'ä': "Shift+Quote", 'z': "KeyY",
	},
	"be": {
		'a': "KeyQ", '@': "AltGr+Digit2", 'é': "Digit2", '"': "Digit3", '\\': "AltGr+IntlBackslash",
		'~': "AltGr+Slash Space", '^': "BracketLeft Space", '|': "AltGr+Digit1", 'm': "Semicolon",
		'€': "AltGr+KeyE", '{': "AltGr+Digit9",
	},
	"it": {
		'@': "AltGr+Semicolon", '#': "AltGr+Quote", '\\': "Backquote", '|': "Shift+Backquote",
		'è': "BracketLeft", 'é': "Shift+BracketLeft", 'ò': "Semicolon", 'ç': "Shift+Semicolon",
		'{': "Shift+AltGr+BracketLeft", '[': "AltGr+BracketLeft",
	},
	"es": {
		'ñ': "Semicolon", '@': "AltGr+Digit2", '|': "AltGr+Digit1", 'á': "Quote KeyA",
		'ü': "Shift+Quote KeyU", '{': "AltGr+Quote", '[': "AltGr+BracketLeft", 'ç': "Backslash",
		'à': "BracketLeft KeyA", '^': "Shift+BracketLeft Space",
	},
	"pt": {
		'ç': "Semicolon", '@': "AltGr+Digit2", '~': "Backslash Space", 'ã': "Backslash KeyA",
		'ô': "Shift+Backslash KeyO", '\\': "Backquote", '|': "Shift+Backquote", 'á': "BracketRight KeyA",
	},
	"br": {
		'ç': "Semicolon", '/': "IntlRo", '?': "Shift+IntlRo", '\\': "IntlBackslash",
		'ã': "Quote KeyA", 'á': "BracketLeft KeyA", '\'': "Backquote", '"': "Shift+Backquote",
		'@': "Shift+Digit2",
	},
	"se": {
		'å': "BracketLeft", 'ä': "Quote", 'ö': "Semicolon", '@': "AltGr+Digit2", '\'': "Backslash",
		'é': "Equal KeyE", 'ü': "BracketRight KeyU", '$': "AltGr+Digit4", '{': "AltGr+Digit7",
	},
	"no": {
		'ø': "Semicolon", 'æ': "Quote", 'å': "BracketLeft", '\\': "Equal", '|': "Backquote",
		'@': "AltGr+Digit2", 'è': "Shift+Equal KeyE",
	},
	"dk": {
		'æ': "Semicolon", 'ø': "Quote", 'å': "BracketLeft", '|': "AltGr+Equal", 'é': "Equal KeyE",
		'@': "AltGr+Digit2", '\\': "AltGr+IntlBackslash",
	},
	"fi": {
		'ä': "Quote", 'ö': "Semicolon", 'å': "BracketLeft", '@': "AltGr+Digit2",
		'ê': "Shift+BracketRight KeyE", '~': "AltGr+BracketRight Space", '\\': "AltGr+Minus",
	},
	"nl": {
		'@': "Backquote", '/': "Minus", '\\': "AltGr+Minus", 'ë': "BracketLeft KeyE",
		'~': "Shift+Equal Space", 'é': "Quote KeyE",
	},
	"pl": {
		'ą': "AltGr+KeyA", 'ę': "AltGr+KeyE", '@': "Shift+Digit2", 'ó': "AltGr+KeyO",
		'\\': "Backslash", '~': "Shift+Backquote",
	},
	"cz": {
		'ě': "Digit2", 'š': "Digit3", 'ž': "Digit6", 'é': "Digit0", '2': "Shift+Digit2",
		'@': "AltGr+Digit2", '#': "AltGr+Digit3", 'z': "KeyY", 'y': "KeyZ", '\\': "IntlBackslash",
	},
	"hu": {
		'ö': "Digit0", 'ő': "BracketLeft", 'é': "Semicolon", 'z': "KeyY", '@': "AltGr+KeyV",
		'\\': "AltGr+KeyQ", 'Ö': "Shift+Digit0",
	},
	"ru": {
		'й': "KeyQ", 'я': "KeyZ", 'Я': "Shift+KeyZ", '№': "Shift+Digit3", 'ё': "Backquote",
		'"': "Shift+Digit2", 'a': "", '@': "",
	},
	"jp": {
		'@': "BracketLeft", '`': "Shift+BracketLeft", '\\': "IntlRo", '|': "Shift+IntlYen",
		'_': "Shift+IntlRo", '^': "Equal", '"': "Shift+Digit2", '\'': "Shift+Digit7", 'é': "",
	},
	"dvorak": {
		'\'': "KeyQ", '"': "Shift+KeyQ", '/': "BracketLeft", 'a': "KeyA", 'o': "KeyS", 'q': "KeyX",
		'z': "Slash", 'w': "Comma",
	},
	"colemak": {
		'f': "KeyE", 's': "KeyD", 'o': "Semicolon", ';': "KeyP", 'ß': "AltGr+KeyD",
		'ã': "AltGr+KeyE", 'q': "KeyQ",
	},
}

func parseStrokes(t *testing.T, s string) []Stroke {
	t.Helper()
	toks := strings.Fields(s)
	out := make([]Stroke, 0, len(toks))
	for _, tok := range toks {
		var st Stroke
		parts := strings.Split(tok, "+")
		for _, m := range parts[:len(parts)-1] {
			switch m {
			case "Shift":
				st.Shift = true
			case "AltGr":
				st.AltGr = true
			default:
				t.Fatalf("bad modifier %q in %q", m, s)
			}
		}
		u, ok := Usage(parts[len(parts)-1])
		if !ok {
			t.Fatalf("bad key %q in %q", parts[len(parts)-1], s)
		}
		st.Usage = u
		out = append(out, st)
	}
	return out
}

func TestLayoutsTrickyCharacters(t *testing.T) {
	if len(layoutCases) != len(layoutTables) {
		t.Errorf("%d layouts with cases, %d tables", len(layoutCases), len(layoutTables))
	}
	for id, cases := range layoutCases {
		l, ok := LayoutByID(id)
		if !ok {
			t.Errorf("layout %q missing", id)
			continue
		}
		for r, want := range cases {
			got, ok := l.Strokes(r)
			if want == "" {
				if ok {
					t.Errorf("%s: %q typed as %+v, want unsupported", id, r, got)
				}
				continue
			}
			w := parseStrokes(t, want)
			if !ok || len(got) != len(w) {
				t.Errorf("%s: %q = %+v %v, want %s", id, r, got, ok, want)
				continue
			}
			for i := range w {
				if got[i] != w[i] {
					t.Errorf("%s: %q = %+v, want %s", id, r, got, want)
					break
				}
			}
		}
	}
}

func TestLayoutsCoverBasics(t *testing.T) {
	for _, info := range Layouts() {
		l, _ := LayoutByID(info.ID)
		for _, r := range "\n\t 0123456789" {
			if _, ok := l.Strokes(r); !ok {
				t.Errorf("%s: %q missing", info.ID, r)
			}
		}
		if info.ID == "ru" {
			continue
		}
		for r := 'a'; r <= 'z'; r++ {
			lo, ok1 := l.Strokes(r)
			up, ok2 := l.Strokes(r - 'a' + 'A')
			if !ok1 || !ok2 || len(lo) != 1 || len(up) != 1 || lo[0].Usage != up[0].Usage || lo[0].Shift || !up[0].Shift {
				t.Errorf("%s: %q = %+v, %q = %+v", info.ID, r, lo, r-'a'+'A', up)
			}
		}
	}
	us, _ := LayoutByID("us")
	for r := rune(0x20); r < 0x7f; r++ {
		if _, ok := us.Strokes(r); !ok {
			t.Errorf("us: printable ASCII %q has no stroke", r)
		}
	}
}

func TestLayoutEntriesSorted(t *testing.T) {
	ids := map[string]bool{}
	for _, tb := range layoutTables {
		if ids[tb.id] {
			t.Errorf("duplicate layout %q", tb.id)
		}
		ids[tb.id] = true
		for i := 1; i < len(tb.entries); i++ {
			if tb.entries[i-1].r >= tb.entries[i].r {
				t.Fatalf("%s: entries not sorted at %d", tb.id, i)
			}
		}
	}
	if _, ok := LayoutByID(DefaultLayout); !ok {
		t.Fatal("default layout missing")
	}
}

func TestUnsupported(t *testing.T) {
	us, _ := LayoutByID("us")
	got := us.Unsupported("héllo\r\nwörld é€")
	want := []string{"é", "ö", "€"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %q, want %q", got, want)
	}
	de, _ := LayoutByID("de")
	if bad := de.Unsupported("héllo wörld é€ @{}"); len(bad) != 0 {
		t.Fatalf("de: %q", bad)
	}
}
