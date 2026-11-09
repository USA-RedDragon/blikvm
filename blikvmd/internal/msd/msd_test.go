package msd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fakeLun struct {
	file       string
	cdrom, ro  bool
	ejects     int
	failAttach bool
}

func (f *fakeLun) Attach(p string, cdrom, ro bool) error {
	if f.failAttach {
		return errors.New("busy")
	}
	f.file, f.cdrom, f.ro = p, cdrom, ro
	return nil
}
func (f *fakeLun) Eject() error { f.file = ""; f.ejects++; return nil }

func TestStore(t *testing.T) {
	s, lun, dir := newStore(t)
	checkUploads(t, s, dir)
	checkAttach(t, s, lun, dir)
}

// newStore returns a store on a new directory that held a stale upload.
func newStore(t *testing.T) (*Store, *fakeLun, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".upload-stale"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	lun := &fakeLun{file: "/old"}
	s, err := New(dir, lun)
	if err != nil {
		t.Fatal(err)
	}
	if lun.file != "" {
		t.Fatal("not ejected at start")
	}
	if _, err := os.Stat(filepath.Join(dir, ".upload-stale")); err == nil {
		t.Fatal("stale upload kept")
	}
	return s, lun, dir
}

func checkUploads(t *testing.T, s *Store, dir string) {
	t.Helper()
	if n, err := s.Upload("debian.iso", strings.NewReader("isodata"), 7); err != nil || n != 7 {
		t.Fatal(n, err)
	}
	if _, err := s.Upload("debian.iso", strings.NewReader("x"), 1); !errors.Is(err, ErrExists) {
		t.Fatal(err)
	}
	if _, err := s.Upload("short.img", strings.NewReader("abc"), 10); err == nil {
		t.Fatal("short upload accepted")
	}
	if _, err := os.Stat(filepath.Join(dir, "short.img")); err == nil {
		t.Fatal("short upload kept")
	}
	for _, bad := range []string{"", "../x", ".hidden", "a/b", ".upload-x", "x y", strings.Repeat("a", 300)} {
		if _, err := s.Upload(bad, strings.NewReader(""), 0); !errors.Is(err, ErrBadName) {
			t.Errorf("Upload(%q): %v", bad, err)
		}
	}
	if _, err := s.Upload("chunked.img", strings.NewReader("abc"), -1); !errors.Is(err, ErrNoLength) {
		t.Fatal(err)
	}
	if _, err := s.Upload("long.img", strings.NewReader("abcdef"), 3); err == nil {
		t.Fatal("body longer than size accepted")
	}
	if _, err := s.Upload("huge.img", strings.NewReader(""), 1<<62); !errors.Is(err, ErrNoSpace) {
		t.Fatal(err)
	}
	imgs, _ := s.List()
	if len(imgs) != 1 || imgs[0].Name != "debian.iso" || imgs[0].Size != 7 {
		t.Fatalf("list %+v", imgs)
	}
}

func checkAttach(t *testing.T, s *Store, lun *fakeLun, dir string) {
	t.Helper()
	if err := s.Attach("debian.iso", CDROM, false); err != nil {
		t.Fatal(err)
	}
	if lun.file != filepath.Join(dir, "debian.iso") || !lun.cdrom || !lun.ro {
		t.Fatalf("lun %+v", lun)
	}
	if err := s.Delete("debian.iso"); !errors.Is(err, ErrInUse) {
		t.Fatal(err)
	}
	st := s.State()
	if st.Attached == nil || st.Attached.Name != "debian.iso" || !st.Attached.ReadOnly || !st.Available {
		t.Fatalf("state %+v", st)
	}
	if err := s.Attach("debian.iso", Disk, false); err != nil || lun.cdrom || lun.ro {
		t.Fatalf("disk rw attach: %v %+v", err, lun)
	}
	if err := s.Attach("debian.iso", "floppy", false); !errors.Is(err, ErrBadMode) {
		t.Fatal(err)
	}
	if err := s.Attach("missing.iso", CDROM, false); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := s.Eject(); err != nil || lun.file != "" || s.State().Attached != nil {
		t.Fatal("eject")
	}
	lun.failAttach = true
	if err := s.Attach("debian.iso", CDROM, false); err == nil || s.State().Attached != nil {
		t.Fatal("failed attach recorded as attached")
	}
	if err := s.Delete("debian.iso"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete("debian.iso"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestNoLun(t *testing.T) {
	s, err := New(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Attach("x.iso", CDROM, true); !errors.Is(err, ErrNoLun) {
		t.Fatal(err)
	}
	if s.State().Available {
		t.Fatal("available without lun")
	}
}

func TestReserveSharesFreeSpace(t *testing.T) {
	s, err := New(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	free := s.Free()
	if free < 2*Headroom {
		t.Skip("not enough free space for the test")
	}
	release, err := s.Reserve(free - Headroom)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Upload("a.img", strings.NewReader("x"), 1<<20); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("upload while the space is reserved: %v, want ErrNoSpace", err)
	}
	if _, err := s.Reserve(2 * Headroom); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("second reservation: %v, want ErrNoSpace", err)
	}
	release()
	release()
	if _, err := s.Reserve(Headroom); err != nil {
		t.Fatalf("after release: %v", err)
	}
}
