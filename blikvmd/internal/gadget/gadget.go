//go:build linux

// Package gadget creates the USB HID and mass storage gadget through configfs.
package gadget

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/hid"
	"golang.org/x/sys/unix"
)

// DefaultRoot is the configfs gadget directory.
const DefaultRoot = "/sys/kernel/config/usb_gadget"

// Options configures the gadget.
type Options struct {
	Root          string
	Name          string
	UDC           string
	VendorID      uint16
	ProductID     uint16
	Manufacturer  string
	Product       string
	Serial        string
	RelativeMouse bool
	MassStorage   bool
	Takeover      bool
	// RemoteWakeup declares remote wakeup in the configuration
	// descriptor and lets input wake a host that suspended the bus.
	RemoteWakeup bool
}

// Gadget is a bound configfs gadget.
type Gadget struct {
	opts Options
	dir  string
	udc  string
	log  *slog.Logger
	prev []string
	// attached is set when the gadget was created by someone else (Prepare
	// run as root) and Close must leave it in place.
	attached bool

	Keyboard *Endpoint
	AbsMouse *Endpoint
	RelMouse *Endpoint
	Lun      *Lun
	// Bus watches the UDC state and wakes a suspended host.
	Bus *Bus
}

type function struct {
	name  string
	attrs [][2]string
	desc  []byte
}

func writeAttr(path, value string) error {
	if err := os.WriteFile(path, []byte(value), 0); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

func readAttr(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// FindUDC returns the first USB device controller.
func FindUDC() (string, error) {
	ents, err := os.ReadDir("/sys/class/udc")
	if err != nil {
		return "", err
	}
	if len(ents) == 0 {
		return "", errors.New("no USB device controller in /sys/class/udc")
	}
	return ents[0].Name(), nil
}

// DeriveSerial builds a stable serial number from the SoC ID, the machine
// ID, or the hostname, in that order.
func DeriveSerial() string {
	var seed []byte
	for _, p := range []string{"/sys/bus/nvmem/devices/sunxi-sid0/nvmem", "/etc/machine-id"} {
		b, err := os.ReadFile(p)
		if err == nil && len(b) >= 8 {
			if len(b) > 16 && strings.Contains(p, "nvmem") {
				b = b[:16]
			}
			seed = b
			break
		}
	}
	if seed == nil {
		h, _ := os.Hostname()
		seed = []byte(h)
	}
	return SerialFromSeed(seed)
}

// SerialFromSeed hashes seed into a 16 character serial number.
func SerialFromSeed(seed []byte) string {
	sum := sha256.Sum256(append([]byte("blikvmd-usb-serial:"), seed...))
	return strings.ToUpper(hex.EncodeToString(sum[:8]))
}

// Setup creates and binds the gadget and opens its endpoints.
func Setup(o Options, log *slog.Logger) (*Gadget, error) {
	g, err := bind(o, log, nil)
	if err != nil {
		return nil, err
	}
	if err := g.openEndpoints(); err != nil {
		g.Close()
		return nil, err
	}
	log.Info("usb gadget bound", "udc", g.udc, "serial", g.opts.Serial, "relative_mouse", o.RelativeMouse, "mass_storage", o.MassStorage)
	return g, nil
}

// Prepare creates and binds the gadget, then gives uid and gid the HID
// device nodes and the mass storage attributes that the daemon writes, so
// that a daemon without root can Attach to it.
func Prepare(o Options, uid, gid int, log *slog.Logger) error {
	give := func(p string) error {
		if err := os.Chown(p, uid, gid); err != nil {
			return fmt.Errorf("chown %s: %w", p, err)
		}
		if err := os.Chmod(p, 0o660); err != nil {
			return fmt.Errorf("chmod %s: %w", p, err)
		}
		return nil
	}
	// The mass storage attributes and srp are handed over before the UDC
	// is bound: a daemon that waits for the gadget can attach as soon as
	// it is bound and must then find them writable.
	g, err := bind(o, log, func(g *Gadget) error {
		if o.MassStorage {
			lun := filepath.Join(g.dir, "functions", "mass_storage.disk", "lun.0")
			for _, a := range []string{"file", "cdrom", "ro", "forced_eject"} {
				if err := give(filepath.Join(lun, a)); err != nil {
					return err
				}
			}
		}
		if o.RemoteWakeup {
			// Writing 1 to srp signals remote wakeup. It is write-only for
			// its owner; the UDC device and its owner stay until reboot.
			srp := filepath.Join("/sys/class/udc", g.udc, "srp")
			if err := os.Chown(srp, uid, gid); err != nil {
				log.Warn("remote wakeup will not work", "err", err)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, fn := range g.hidFunctions() {
		p, err := g.devNode(fn)
		if err != nil {
			return err
		}
		if err := give(p); err != nil {
			return err
		}
	}
	log.Info("usb gadget prepared", "udc", g.udc, "serial", g.opts.Serial, "uid", uid, "gid", gid)
	return nil
}

// Attach opens the endpoints of a gadget that Prepare already created and
// bound. Close leaves the gadget in place.
func Attach(o Options, log *slog.Logger) (*Gadget, error) {
	if o.Root == "" {
		o.Root = DefaultRoot
	}
	g := &Gadget{opts: o, dir: filepath.Join(o.Root, o.Name), log: log, attached: true}
	g.udc = readAttr(filepath.Join(g.dir, "UDC"))
	if g.udc == "" {
		return nil, fmt.Errorf("gadget %s is not set up or not bound; run \"blikvmd gadget-up\" as root first", g.dir)
	}
	if err := g.openEndpoints(); err != nil {
		g.Close()
		if errors.Is(err, os.ErrPermission) {
			return nil, fmt.Errorf("%w (run \"blikvmd gadget-up -owner <user>\" as root to hand the devices over)", err)
		}
		return nil, err
	}
	log.Info("usb gadget attached", "udc", g.udc, "relative_mouse", o.RelativeMouse, "mass_storage", o.MassStorage)
	return g, nil
}

// Remove unbinds and removes the gadget.
func Remove(o Options, log *slog.Logger) {
	if o.Root == "" {
		o.Root = DefaultRoot
	}
	g := &Gadget{opts: o, dir: filepath.Join(o.Root, o.Name), log: log}
	if _, err := os.Stat(g.dir); err == nil {
		g.teardown()
		log.Info("usb gadget removed")
	}
}

// bind creates the gadget and binds it to the UDC. beforeBind, if set,
// runs after the gadget is created and before it is bound.
func bind(o Options, log *slog.Logger, beforeBind func(*Gadget) error) (*Gadget, error) {
	if o.Root == "" {
		o.Root = DefaultRoot
	}
	if _, err := os.Stat(o.Root); err != nil {
		if err := unix.Mount("none", "/sys/kernel/config", "configfs", 0, ""); err != nil && !errors.Is(err, unix.EBUSY) {
			return nil, fmt.Errorf("configfs not available: %w", err)
		}
		if _, err := os.Stat(o.Root); err != nil {
			return nil, fmt.Errorf("configfs usb_gadget not available (is libcomposite built in?): %w", err)
		}
	}
	udc := o.UDC
	if udc == "" {
		var err error
		if udc, err = FindUDC(); err != nil {
			return nil, err
		}
	}
	if o.Serial == "" {
		o.Serial = DeriveSerial()
	}
	g := &Gadget{opts: o, dir: filepath.Join(o.Root, o.Name), udc: udc, log: log}
	if _, err := os.Stat(g.dir); err == nil {
		log.Warn("removing stale gadget", "dir", g.dir)
		g.teardown()
	}
	if err := g.claimUDC(); err != nil {
		return nil, err
	}
	if err := g.create(); err != nil {
		g.teardown()
		g.restore()
		return nil, err
	}
	if beforeBind != nil {
		if err := beforeBind(g); err != nil {
			g.teardown()
			g.restore()
			return nil, err
		}
	}
	if err := writeAttr(filepath.Join(g.dir, "UDC"), udc); err != nil {
		g.teardown()
		g.restore()
		return nil, err
	}
	return g, nil
}

func (g *Gadget) hidFunctions() []string {
	fns := []string{"hid.keyboard", "hid.mouse"}
	if g.opts.RelativeMouse {
		fns = append(fns, "hid.mouse_rel")
	}
	return fns
}

func (g *Gadget) claimUDC() error {
	ents, _ := os.ReadDir(g.opts.Root)
	for _, e := range ents {
		if e.Name() == g.opts.Name {
			continue
		}
		p := filepath.Join(g.opts.Root, e.Name(), "UDC")
		if readAttr(p) != g.udc {
			continue
		}
		if !g.opts.Takeover {
			return fmt.Errorf("UDC %s is used by gadget %q; set hid.takeover = true to unbind it", g.udc, e.Name())
		}
		g.log.Warn("unbinding existing gadget", "gadget", e.Name(), "udc", g.udc)
		if err := writeAttr(p, "\n"); err != nil {
			return err
		}
		g.prev = append(g.prev, e.Name())
	}
	return nil
}

func (g *Gadget) restore() {
	for _, name := range g.prev {
		p := filepath.Join(g.opts.Root, name, "UDC")
		if _, err := os.Stat(p); err != nil {
			continue
		}
		if err := writeAttr(p, g.udc); err != nil {
			g.log.Warn("could not rebind previous gadget", "gadget", name, "err", err)
		} else {
			g.log.Info("rebound previous gadget", "gadget", name)
		}
	}
	g.prev = nil
}

// Attributes of the HID functions in configfs.
const (
	attrProtocol      = "protocol"
	attrSubclass      = "subclass"
	attrReportLength  = "report_length"
	attrNoOutEndpoint = "no_out_endpoint"
)

func (g *Gadget) functions() []function {
	fs := []function{
		{name: "hid.keyboard", desc: hid.KeyboardDescriptor, attrs: [][2]string{
			{attrProtocol, "1"}, {attrSubclass, "1"}, {attrReportLength, "8"}, {attrNoOutEndpoint, "1"},
		}},
		{name: "hid.mouse", desc: hid.AbsMouseDescriptor, attrs: [][2]string{
			{attrProtocol, "0"}, {attrSubclass, "0"}, {attrReportLength, "7"}, {attrNoOutEndpoint, "1"},
		}},
	}
	if g.opts.RelativeMouse {
		fs = append(fs, function{name: "hid.mouse_rel", desc: hid.RelMouseDescriptor, attrs: [][2]string{
			{attrProtocol, "2"}, {attrSubclass, "1"}, {attrReportLength, "5"}, {attrNoOutEndpoint, "1"},
		}})
	}
	if g.opts.MassStorage {
		fs = append(fs, function{name: "mass_storage.disk", attrs: [][2]string{
			{"stall", "0"},
			{"lun.0/removable", "1"}, {"lun.0/cdrom", "0"}, {"lun.0/ro", "0"}, {"lun.0/nofua", "0"},
			{"lun.0/inquiry_string", "blikvmd Virtual Media 0001"},
		}})
	}
	return fs
}

func (g *Gadget) create() error {
	o := g.opts
	mk := func(p string) error {
		if err := os.Mkdir(p, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		return nil
	}
	steps := []struct{ path, value string }{
		{"idVendor", fmt.Sprintf("0x%04x", o.VendorID)},
		{"idProduct", fmt.Sprintf("0x%04x", o.ProductID)},
		{"bcdDevice", "0x0100"},
		{"bcdUSB", "0x0200"},
		{"bDeviceClass", "0x00"},
		{"bDeviceSubClass", "0x00"},
		{"bDeviceProtocol", "0x00"},
	}
	if err := mk(g.dir); err != nil {
		return err
	}
	for _, s := range steps {
		if err := writeAttr(filepath.Join(g.dir, s.path), s.value); err != nil {
			return err
		}
	}
	str := filepath.Join(g.dir, "strings", "0x409")
	if err := mk(str); err != nil {
		return err
	}
	for k, v := range map[string]string{"manufacturer": o.Manufacturer, "product": o.Product, "serialnumber": o.Serial} {
		if err := writeAttr(filepath.Join(str, k), v); err != nil {
			return err
		}
	}
	cfg := filepath.Join(g.dir, "configs", "c.1")
	if err := mk(cfg); err != nil {
		return err
	}
	if err := mk(filepath.Join(cfg, "strings", "0x409")); err != nil {
		return err
	}
	if err := writeAttr(filepath.Join(cfg, "strings", "0x409", "configuration"), "blikvmd"); err != nil {
		return err
	}
	if err := writeAttr(filepath.Join(cfg, "MaxPower"), "100"); err != nil {
		return err
	}
	attrs := "0x80"
	if o.RemoteWakeup {
		attrs = "0xa0"
	}
	if err := writeAttr(filepath.Join(cfg, "bmAttributes"), attrs); err != nil {
		return err
	}
	for _, f := range g.functions() {
		fd := filepath.Join(g.dir, "functions", f.name)
		if err := mk(fd); err != nil {
			return fmt.Errorf("create function %s: %w", f.name, err)
		}
		for _, a := range f.attrs {
			if err := writeAttr(filepath.Join(fd, a[0]), a[1]); err != nil {
				return err
			}
		}
		if f.desc != nil {
			if err := os.WriteFile(filepath.Join(fd, "report_desc"), f.desc, 0); err != nil {
				return fmt.Errorf("write %s report_desc: %w", f.name, err)
			}
		}
		if err := os.Symlink(fd, filepath.Join(cfg, f.name)); err != nil {
			return fmt.Errorf("link %s: %w", f.name, err)
		}
	}
	return nil
}

func (g *Gadget) devNode(fn string) (string, error) {
	majmin := readAttr(filepath.Join(g.dir, "functions", fn, "dev"))
	if majmin == "" {
		return "", fmt.Errorf("%s: no dev attribute", fn)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		ue, err := os.ReadFile(filepath.Join("/sys/dev/char", majmin, "uevent"))
		if err == nil {
			for _, l := range strings.Split(string(ue), "\n") {
				if name, ok := strings.CutPrefix(l, "DEVNAME="); ok {
					p := filepath.Join("/dev", name)
					if _, err := os.Stat(p); err == nil { //nolint:gosec // DEVNAME comes from the kernel uevent in sysfs
						return p, nil
					}
				}
			}
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("%s: device node for %s did not appear", fn, majmin)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (g *Gadget) openEndpoints() error {
	g.Bus = newBus(g.udc, g.opts.RemoteWakeup, g.log)
	g.Bus.start()
	open := func(fn string, readLEDs bool, deltas []int) (*Endpoint, error) {
		p, err := g.devNode(fn)
		if err != nil {
			return nil, err
		}
		return openEndpoint(p, readLEDs, deltas, g.Bus, g.log.With("hid", fn))
	}
	var err error
	if g.Keyboard, err = open("hid.keyboard", true, nil); err != nil {
		return err
	}
	if g.AbsMouse, err = open("hid.mouse", false, hid.AbsMouseDeltas); err != nil {
		return err
	}
	if g.opts.RelativeMouse {
		if g.RelMouse, err = open("hid.mouse_rel", false, hid.RelMouseDeltas); err != nil {
			return err
		}
	}
	if g.opts.MassStorage {
		g.Lun = &Lun{dir: filepath.Join(g.dir, "functions", "mass_storage.disk", "lun.0")}
	}
	return nil
}

// UDC returns the controller name.
func (g *Gadget) UDC() string { return g.udc }

// State returns the UDC state, such as "configured" or "not attached".
func (g *Gadget) State() string {
	return readAttr(filepath.Join("/sys/class/udc", g.udc, "state"))
}

func (g *Gadget) teardown() {
	_ = os.WriteFile(filepath.Join(g.dir, "UDC"), []byte("\n"), 0)
	cfgs, _ := filepath.Glob(filepath.Join(g.dir, "configs", "*"))
	for _, c := range cfgs {
		ents, _ := os.ReadDir(c)
		for _, e := range ents {
			if e.Type()&os.ModeSymlink != 0 {
				_ = os.Remove(filepath.Join(c, e.Name()))
			}
		}
		langs, _ := filepath.Glob(filepath.Join(c, "strings", "*"))
		for _, l := range langs {
			_ = unix.Rmdir(l)
		}
		_ = unix.Rmdir(c)
	}
	fns, _ := filepath.Glob(filepath.Join(g.dir, "functions", "*"))
	sort.Strings(fns)
	for _, f := range fns {
		_ = unix.Rmdir(f)
	}
	langs, _ := filepath.Glob(filepath.Join(g.dir, "strings", "*"))
	for _, l := range langs {
		_ = unix.Rmdir(l)
	}
	if err := unix.Rmdir(g.dir); err != nil && !errors.Is(err, unix.ENOENT) {
		g.log.Warn("could not remove gadget", "dir", g.dir, "err", err)
	}
}

// Close unbinds and removes the gadget and rebinds any gadget it displaced.
func (g *Gadget) Close() error {
	for _, e := range []*Endpoint{g.Keyboard, g.AbsMouse, g.RelMouse} {
		if e != nil {
			e.Close()
		}
	}
	if g.Bus != nil {
		g.Bus.stop()
	}
	if g.Lun != nil {
		_ = g.Lun.Eject()
	}
	if g.attached {
		g.log.Info("usb gadget detached")
		return nil
	}
	g.teardown()
	g.restore()
	g.log.Info("usb gadget removed")
	return nil
}
