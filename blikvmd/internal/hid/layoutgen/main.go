// Command layoutgen generates layouts_gen.go, the tables that map
// characters to keystrokes for each target keyboard layout.
//
// The data comes from pinned upstream releases: the keyboard layouts from
// xkeyboard-config and the dead key sequences from the en_US.UTF-8 Compose
// file of libX11. Both are read from the Arch Linux packages of those
// releases, because the packages contain the built data files (the
// xkeyboard-config source tree builds some of its symbols and rules files
// at install time). The generator downloads them into -cache, checks their
// SHA-256, extracts them with tar, compiles each layout with
// "xkbcli compile-keymap" and asks "xkbcli how-to-type" (libxkbcommon 1.10
// or newer) how to type each candidate character.
//
// Run it from the hid package directory:
//
//	go generate
//
// which runs "go run ./layoutgen". The downloads go to -cache, by default
// blikvm-layoutgen in the user cache directory.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"go/format"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
)

type pkg struct {
	name, url, sha256 string
	member            string
}

//nolint:gochecknoglobals // pinned source packages
var (
	xkbPkg = pkg{
		name:   "xkeyboard-config 2.48 (Arch package xkeyboard-config-2.48-1)",
		url:    "https://archive.archlinux.org/packages/x/xkeyboard-config/xkeyboard-config-2.48-1-any.pkg.tar.zst",
		sha256: "7f7f8656dbd0b37e36d3a97f6e188fc5c6cbccc4c1e5d34ff35f1d7a79b1cc73",
		member: "usr/share/X11/xkb",
	}
	x11Pkg = pkg{
		name:   "libX11 1.8.13 en_US.UTF-8 Compose (Arch package libx11-1.8.13-2)",
		url:    "https://archive.archlinux.org/packages/l/libx11/libx11-1.8.13-2-x86_64.pkg.tar.zst",
		sha256: "736f65f50b44011b25a8bee51d7f333662fb3b80480b4ae5f617f71d734fbb2f",
		member: "usr/share/X11/locale/en_US.UTF-8/Compose",
	}
)

type layout struct {
	id, name, model, layout, variant string
	// ansi layouts are used on keyboards without the key left of Z
	// (LSGT, IntlBackslash), so that key is the last choice.
	ansi bool
}

// modelPC105 is the XKB model of the generic 105-key PC keyboard.
const modelPC105 = "pc105"

var layouts = []layout{ //nolint:gochecknoglobals // layout table
	{"us", "English (US)", modelPC105, "us", "", true},
	{"us-intl", "English (US, international with dead keys)", modelPC105, "us", "intl", true},
	{"uk", "English (UK)", modelPC105, "gb", "", false},
	{"de", "German", modelPC105, "de", "", false},
	{"de-ch", "German (Switzerland)", modelPC105, "ch", "", false},
	{"fr", "French", modelPC105, "fr", "", false},
	{"fr-ch", "French (Switzerland)", modelPC105, "ch", "fr", false},
	{"be", "Belgian", modelPC105, "be", "", false},
	{"it", "Italian", modelPC105, "it", "", false},
	{"es", "Spanish", modelPC105, "es", "", false},
	{"pt", "Portuguese", modelPC105, "pt", "", false},
	{"br", "Portuguese (Brazil, ABNT2)", "abnt2", "br", "", false},
	{"se", "Swedish", modelPC105, "se", "", false},
	{"no", "Norwegian", modelPC105, "no", "", false},
	{"dk", "Danish", modelPC105, "dk", "", false},
	{"fi", "Finnish", modelPC105, "fi", "", false},
	{"nl", "Dutch", modelPC105, "nl", "", false},
	{"pl", "Polish", modelPC105, "pl", "", false},
	{"cz", "Czech", modelPC105, "cz", "", false},
	{"hu", "Hungarian", modelPC105, "hu", "", false},
	{"ru", "Russian", modelPC105, "ru", "", false},
	{"jp", "Japanese (106 keys)", "jp106", "jp", "", false},
	{"dvorak", "English (Dvorak)", modelPC105, "us", "dvorak", true},
	{"colemak", "English (Colemak)", modelPC105, "us", "colemak", true},
}

// keyUsages maps XKB key names of the main key block to HID usages.
var keyUsages = map[string]byte{ //nolint:gochecknoglobals // lookup table
	"TLDE": 0x35, "AE01": 0x1e, "AE02": 0x1f, "AE03": 0x20, "AE04": 0x21, "AE05": 0x22,
	"AE06": 0x23, "AE07": 0x24, "AE08": 0x25, "AE09": 0x26, "AE10": 0x27, "AE11": 0x2d,
	"AE12": 0x2e, "AE13": 0x89,
	"AD01": 0x14, "AD02": 0x1a, "AD03": 0x08, "AD04": 0x15, "AD05": 0x17, "AD06": 0x1c,
	"AD07": 0x18, "AD08": 0x0c, "AD09": 0x12, "AD10": 0x13, "AD11": 0x2f, "AD12": 0x30,
	"BKSL": 0x31,
	"AC01": 0x04, "AC02": 0x16, "AC03": 0x07, "AC04": 0x09, "AC05": 0x0a, "AC06": 0x0b,
	"AC07": 0x0d, "AC08": 0x0e, "AC09": 0x0f, "AC10": 0x33, "AC11": 0x34,
	"LSGT": 0x64,
	"AB01": 0x1d, "AB02": 0x1b, "AB03": 0x06, "AB04": 0x19, "AB05": 0x05, "AB06": 0x11,
	"AB07": 0x10, "AB08": 0x36, "AB09": 0x37, "AB10": 0x38, "AB11": 0x87,
	"SPCE": 0x2c,
}

// candidates are the code points the generator asks about.
var candidates = [][2]rune{ //nolint:gochecknoglobals // code point ranges
	{0x0020, 0x007e},
	{0x00a0, 0x036f},
	{0x0370, 0x052f},
	{0x1e00, 0x1eff},
	{0x2000, 0x22ff},
}

const (
	flagShift = 1 << 8
	flagAltGr = 1 << 9
)

type step struct {
	keysym  string
	keycode int
	key     string
	layout  int
	level   int
	mods    []string
}

type way struct {
	steps []step
}

func main() {
	cache := flag.String("cache", "", "directory for the downloaded and extracted packages (default: blikvm-layoutgen in the user cache directory)")
	out := flag.String("out", "layouts_gen.go", "output file")
	jobs := flag.Int("j", runtime.NumCPU(), "parallel xkbcli runs")
	flag.Parse()
	ctx := context.Background()
	if *cache == "" {
		dir, err := os.UserCacheDir()
		if err != nil {
			log.Fatal(err)
		}
		*cache = filepath.Join(dir, "blikvm-layoutgen")
	}
	ver, err := exec.CommandContext(ctx, "xkbcli", "--version").Output()
	if err != nil {
		log.Fatalf("xkbcli: %v", err)
	}
	xkbDir, err := fetch(ctx, *cache, xkbPkg)
	if err != nil {
		log.Fatal(err)
	}
	compose, err := fetch(ctx, *cache, x11Pkg)
	if err != nil {
		log.Fatal(err)
	}
	work := filepath.Join(*cache, "keymaps")
	if err := os.MkdirAll(work, 0o755); err != nil {
		log.Fatal(err)
	}
	latin, err := latinKeys(ctx, xkbDir, work)
	if err != nil {
		log.Fatal(err)
	}
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "// Code generated by layoutgen; DO NOT EDIT.\n\n")
	fmt.Fprintf(&buf, "// Sources:\n//   %s\n//     %s\n//     sha256 %s\n", xkbPkg.name, xkbPkg.url, xkbPkg.sha256)
	fmt.Fprintf(&buf, "//   %s\n//     %s\n//     sha256 %s\n", x11Pkg.name, x11Pkg.url, x11Pkg.sha256)
	fmt.Fprintf(&buf, "//   compiled with xkbcli (libxkbcommon) %s\n\n", strings.TrimSpace(string(ver)))
	fmt.Fprintf(&buf, "package hid\n\n")
	fmt.Fprintf(&buf, "var layoutTables = []layoutTable{\n")
	for _, l := range layouts {
		km := filepath.Join(work, l.id+".xkb")
		args := []string{"compile-keymap", "--include", xkbDir, "--rules", "evdev", "--model", l.model, "--layout", l.layout}
		if l.variant != "" {
			args = append(args, "--variant", l.variant)
		}
		kc, err := exec.CommandContext(ctx, "xkbcli", append(args, "--kccgst")...).Output() //nolint:gosec // arguments come from the layout table and generator paths
		if err != nil {
			log.Fatalf("%s: kccgst: %v", l.id, err)
		}
		full, err := exec.CommandContext(ctx, "xkbcli", args...).Output()
		if err != nil {
			log.Fatalf("%s: compile: %v", l.id, err)
		}
		if err := os.WriteFile(km, full, 0o600); err != nil {
			log.Fatal(err)
		}
		entries, err := generate(ctx, l, km, compose, latin, *jobs)
		if err != nil {
			log.Fatalf("%s: %v", l.id, err)
		}
		var symbols string
		for _, line := range strings.Split(string(kc), "\n") {
			if s, ok := strings.CutPrefix(strings.TrimSpace(line), "xkb_symbols { include "); ok {
				symbols = strings.TrimSuffix(strings.TrimSpace(s), " };")
			}
		}
		fmt.Fprintf(&buf, "\t{\n\t\tid: %q,\n\t\tname: %q,\n\t\txkb: %q,\n\t\tentries: []layoutEntry{\n", l.id, l.name, fmt.Sprintf("model %s, symbols %s", l.model, strings.Trim(symbols, `"`)))
		for _, e := range entries {
			fmt.Fprintf(&buf, "\t\t\t{0x%04x, 0x%03x, 0x%03x}, // %s\n", e.r, e.a, e.b, describe(e))
		}
		fmt.Fprintf(&buf, "\t\t},\n\t},\n")
		log.Printf("%s: %d characters", l.id, len(entries))
	}
	fmt.Fprintf(&buf, "}\n")
	src, err := format.Source(buf.Bytes())
	if err != nil {
		log.Fatalf("format: %v", err)
	}
	if err := os.WriteFile(*out, src, 0o644); err != nil { //nolint:gosec // generated source file, readable like the other sources
		log.Fatal(err)
	}
}

type entry struct {
	r    rune
	a, b uint16
	ways [2]step
}

func describe(e entry) string {
	q := strconv.QuoteRune(e.r)
	if e.b == 0 {
		return q
	}
	return q + " " + e.ways[0].keysym + " " + e.ways[1].keysym
}

// fetch downloads p into cache unless it is there, checks its hash and
// extracts its member. It returns the path of the extracted member.
func fetch(ctx context.Context, cache string, p pkg) (string, error) {
	dl := filepath.Join(cache, "download")
	if err := os.MkdirAll(dl, 0o755); err != nil {
		return "", err
	}
	file := filepath.Join(dl, filepath.Base(p.url))
	if sum, err := fileSHA(file); err != nil || sum != p.sha256 {
		if err := download(ctx, p.url, file); err != nil {
			return "", err
		}
	}
	sum, err := fileSHA(file)
	if err != nil {
		return "", err
	}
	if sum != p.sha256 {
		return "", fmt.Errorf("%s: sha256 %s, want %s", file, sum, p.sha256)
	}
	ex := filepath.Join(cache, "extract", strings.TrimSuffix(filepath.Base(p.url), ".pkg.tar.zst"))
	target := filepath.Join(ex, p.member)
	if _, err := os.Stat(target); err == nil {
		return target, nil
	}
	if err := os.MkdirAll(ex, 0o755); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "tar", "--zstd", "-xf", file, "-C", ex, p.member)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("extract %s: %w", file, err)
	}
	return target, nil
}

func fileSHA(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func download(ctx context.Context, url, file string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, resp.Status)
	}
	tmp := file + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}

func generate(ctx context.Context, l layout, keymap, compose string, latin map[string][]string, jobs int) ([]entry, error) {
	lvl3, err := howToType(ctx, keymap, compose, "--keysym", "ISO_Level3_Shift")
	if err != nil {
		return nil, err
	}
	ralt := false
	for _, w := range lvl3 {
		if len(w.steps) == 1 && w.steps[0].key == "RALT" && len(w.steps[0].mods) == 0 {
			ralt = true
		}
	}
	var cps []rune
	for _, c := range candidates {
		for r := c[0]; r <= c[1]; r++ {
			cps = append(cps, r)
		}
	}
	res := make([]*entry, len(cps))
	errs := make([]error, len(cps))
	var wg sync.WaitGroup
	next := make(chan int)
	for range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				ways, err := howToType(ctx, keymap, compose, fmt.Sprintf("0x%x", cps[i]))
				if err != nil {
					errs[i] = err
					continue
				}
				res[i] = pick(cps[i], ways, ralt, latin, l.ansi)
			}
		}()
	}
	for i := range cps {
		next <- i
	}
	close(next)
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	var out []entry
	for _, e := range res {
		if e != nil {
			out = append(out, *e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].r < out[j].r })
	return out, nil
}

// stroke converts one step to the table encoding. ok is false when the
// step needs a key outside the main block or modifiers other than Shift
// and AltGr (right Alt as ISO_Level3_Shift).
func stroke(s step, ralt bool) (uint16, int, bool) {
	if s.layout != 1 {
		return 0, 0, false
	}
	u, ok := keyUsages[s.key]
	if !ok {
		return 0, 0, false
	}
	v := uint16(u)
	n := 0
	lvl3 := 0
	for _, m := range s.mods {
		switch m {
		case "Shift":
			v |= flagShift
			n++
		case "Mod5", "LevelThree":
			lvl3++
		default:
			return 0, 0, false
		}
	}
	if lvl3 > 0 {
		if !ralt {
			return 0, 0, false
		}
		v |= flagAltGr
		n += 2
	}
	return v, n, true
}

// cost orders the ways to type a character: plain or shifted keys first,
// then a dead key and a plain or shifted key, then AltGr keys, then dead
// keys with AltGr. Within each class a base key that is not a dead key
// wins, then keys that the layout defines itself over keys it inherits
// unchanged from the generic "latin" symbols (some of those, such as
// AltGr+Q for @, exist only in the XKB version of a layout and not on
// other systems), then fewer modifiers, then the lower XKB key codes. On
// layouts for ANSI keyboards the key left of Z comes last.
func pick(r rune, ways []way, ralt bool, latin map[string][]string, ansi bool) *entry {
	var best *entry
	bestCost := 0
	for _, w := range ways {
		if len(w.steps) == 0 || len(w.steps) > 2 {
			continue
		}
		if len(w.steps) == 2 && !strings.HasPrefix(w.steps[0].keysym, "dead_") {
			continue
		}
		var e entry
		e.r = r
		cost := 0
		mods := 0
		inherited := 0
		ok := true
		altgr := false
		for i, s := range w.steps {
			v, n, good := stroke(s, ralt)
			if !good {
				ok = false
				break
			}
			mods += n
			if l := latin[s.key]; s.level >= 1 && s.level <= len(l) && l[s.level-1] == s.keysym {
				inherited++
			}
			if ansi && s.key == "LSGT" {
				inherited += 2
			}
			if n >= 2 {
				altgr = true
			}
			if i == 0 {
				e.a = v
			} else {
				e.b = v
				if strings.HasPrefix(s.keysym, "dead_") {
					cost += 1
				}
			}
			e.ways[i] = s
		}
		if !ok {
			continue
		}
		switch {
		case len(w.steps) == 1 && !altgr:
			cost += 100
		case !altgr:
			cost += 200
		case len(w.steps) == 1:
			cost += 300
		default:
			cost += 400
		}
		cost = ((cost*10+inherited)*10+mods)*1000 + e.ways[0].keycode
		if e.b != 0 {
			cost = cost*1000 + e.ways[1].keycode
		} else {
			cost *= 1000
		}
		if best == nil || cost < bestCost {
			ec := e
			best, bestCost = &ec, cost
		}
	}
	return best
}

func howToType(ctx context.Context, keymap, compose string, args ...string) ([]way, error) {
	cmd := exec.CommandContext(ctx, "xkbcli", append([]string{"how-to-type", "--keymap=" + keymap}, args...)...) //nolint:gosec // arguments come from the generator
	cmd.Env = append(os.Environ(), "XCOMPOSEFILE="+compose, "LC_ALL=C.UTF-8", "HOME=/nonexistent")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("how-to-type %v: %w: %s", args, err, stderr.String())
	}
	return parse(out)
}

// parse reads the output of xkbcli how-to-type. Direct rows have the form
// "KEYCODE KEYNAME LAYOUT LAYOUTNAME... LEVEL [ MODS ]"; Compose sequences
// are numbered rows "NN KEYSYM KEYCODE ..." with continuation rows
// "KEYSYM KEYCODE ..." and "---" between sequences.
func parse(out []byte) ([]way, error) {
	var ways []way
	section := ""
	target := ""
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		t := strings.TrimSpace(line)
		if k, ok := strings.CutPrefix(t, "keysym: "); ok {
			target, _, _ = strings.Cut(k, " ")
			continue
		}
		switch {
		case t == "=== Direct access ===":
			section = "direct"
			continue
		case t == "=== Access via Compose sequences ===":
			section = "compose"
			continue
		case t == "" || t == "---" || strings.HasPrefix(t, "keysym:") || strings.HasPrefix(t, "KEYCODE") || strings.HasPrefix(t, "#"):
			continue
		}
		open := strings.LastIndex(t, "[")
		if open < 0 || !strings.HasSuffix(t, "]") {
			return nil, fmt.Errorf("unexpected line %q", line)
		}
		mods := strings.Fields(t[open+1 : len(t)-1])
		f := strings.Fields(t[:open])
		if len(f) == 0 {
			return nil, fmt.Errorf("unexpected line %q", line)
		}
		level, err := strconv.Atoi(f[len(f)-1])
		if err != nil {
			return nil, fmt.Errorf("unexpected line %q", line)
		}
		switch section {
		case "direct":
			if len(f) < 5 {
				return nil, fmt.Errorf("unexpected line %q", line)
			}
			kc, err1 := strconv.Atoi(f[0])
			lay, err2 := strconv.Atoi(f[2])
			if err1 != nil || err2 != nil {
				return nil, fmt.Errorf("unexpected line %q", line)
			}
			ways = append(ways, way{steps: []step{{keysym: target, keycode: kc, key: f[1], layout: lay, level: level, mods: mods}}})
		case "compose":
			numbered := !strings.HasPrefix(line, " ")
			if numbered {
				f = f[1:]
			}
			if len(f) < 6 {
				return nil, fmt.Errorf("unexpected line %q", line)
			}
			kc, err1 := strconv.Atoi(f[1])
			lay, err2 := strconv.Atoi(f[3])
			if err1 != nil || err2 != nil {
				return nil, fmt.Errorf("unexpected line %q", line)
			}
			s := step{keysym: f[0], keycode: kc, key: f[2], layout: lay, level: level, mods: mods}
			if numbered {
				ways = append(ways, way{})
			}
			if len(ways) == 0 {
				return nil, fmt.Errorf("continuation without sequence: %q", line)
			}
			w := &ways[len(ways)-1]
			w.steps = append(w.steps, s)
		default:
			return nil, fmt.Errorf("line outside a section: %q", line)
		}
	}
	return ways, sc.Err()
}

// latinKeys compiles the generic "latin" symbols that most layouts
// include and returns the keysyms of group 1 by key name.
func latinKeys(ctx context.Context, xkbDir, work string) (map[string][]string, error) {
	src := filepath.Join(work, "latin.src.xkb")
	def := `xkb_keymap {
	xkb_keycodes { include "evdev+aliases(qwerty)" };
	xkb_types { include "complete" };
	xkb_compat { include "complete" };
	xkb_symbols { include "pc+latin+level3(ralt_switch)" };
};
`
	if err := os.WriteFile(src, []byte(def), 0o600); err != nil {
		return nil, err
	}
	out, err := exec.CommandContext(ctx, "xkbcli", "compile-keymap", "--include", xkbDir, "--keymap", src).Output()
	if err != nil {
		return nil, fmt.Errorf("compile latin: %w", err)
	}
	keys := map[string][]string{}
	for _, line := range strings.Split(string(out), "\n") {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, "key <") {
			continue
		}
		name := t[len("key <"):]
		end := strings.IndexByte(name, '>')
		open := strings.IndexByte(t, '[')
		cl := strings.IndexByte(t, ']')
		if end < 0 || open < 0 || cl < open {
			continue
		}
		var syms []string
		for _, f := range strings.Split(t[open+1:cl], ",") {
			syms = append(syms, strings.TrimSpace(f))
		}
		keys[name[:end]] = syms
	}
	if len(keys["AD01"]) < 3 {
		return nil, fmt.Errorf("latin keymap has no AD01: %v", keys["AD01"])
	}
	return keys, nil
}
