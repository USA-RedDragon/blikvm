// Package msd stores disk images and attaches them to the USB mass storage function.
package msd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Lun is the mass storage logical unit.
type Lun interface {
	Attach(path string, cdrom, readOnly bool) error
	Eject() error
}

// Image is one stored image.
type Image struct {
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
}

// Mode is how an image is presented to the host.
type Mode string

// Modes.
const (
	CDROM Mode = "cdrom"
	Disk  Mode = "disk"
)

// Attached describes the current medium.
type Attached struct {
	Name     string `json:"name"`
	Mode     Mode   `json:"mode"`
	ReadOnly bool   `json:"read_only"`
}

// State is the store state.
type State struct {
	Available bool      `json:"available"`
	Images    []Image   `json:"images"`
	Attached  *Attached `json:"attached"`
	Free      uint64    `json:"free"`
	Uploading []string  `json:"uploading"`
}

// Errors returned by the store.
var (
	ErrBadName   = errors.New("msd: invalid image name")
	ErrExists    = errors.New("msd: image already exists")
	ErrNotFound  = errors.New("msd: image not found")
	ErrInUse     = errors.New("msd: image is attached")
	ErrNoLun     = errors.New("msd: mass storage is not available")
	ErrNoSpace   = errors.New("msd: not enough free space")
	ErrBadMode   = errors.New("msd: mode must be cdrom or disk")
	ErrUploading = errors.New("msd: image is being uploaded")
	ErrNoLength  = errors.New("msd: upload size must be given")
)

var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,199}$`)

const tmpPrefix = ".upload-"

// ValidName reports whether name can be used as an image file name.
func ValidName(name string) bool {
	return nameRE.MatchString(name) && !strings.HasPrefix(name, tmpPrefix)
}

// Store manages the image directory.
type Store struct {
	dir string
	lun Lun

	mu        sync.Mutex
	attached  *Attached
	uploading map[string]bool
	reserved  uint64
}

// Headroom is the space an upload must leave free on the filesystem.
const Headroom = 64 << 20

// New opens dir, creating it, and removes leftover partial uploads.
// lun may be nil when mass storage is disabled.
func New(dir string, lun Lun) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	old, _ := filepath.Glob(filepath.Join(dir, tmpPrefix+"*"))
	for _, p := range old {
		_ = os.Remove(p)
	}
	s := &Store{dir: dir, lun: lun, uploading: map[string]bool{}}
	if lun != nil {
		if err := lun.Eject(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// Dir returns the image directory.
func (s *Store) Dir() string { return s.dir }

// List returns the stored images sorted by name.
func (s *Store) List() ([]Image, error) {
	ents, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	out := []Image{}
	for _, e := range ents {
		if !e.Type().IsRegular() || !ValidName(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, Image{Name: e.Name(), Size: info.Size(), Modified: info.ModTime().UTC()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Free returns the free bytes in the image directory.
func (s *Store) Free() uint64 {
	var st unix.Statfs_t
	if unix.Statfs(s.dir, &st) != nil {
		return 0
	}
	return st.Bavail * uint64(st.Bsize) //nolint:gosec // the block size of a real file system is positive
}

// State returns the full state.
func (s *Store) State() State {
	imgs, _ := s.List()
	s.mu.Lock()
	defer s.mu.Unlock()
	st := State{Available: s.lun != nil, Images: imgs, Free: s.Free(), Uploading: []string{}}
	if s.attached != nil {
		a := *s.attached
		st.Attached = &a
	}
	for n := range s.uploading {
		st.Uploading = append(st.Uploading, n)
	}
	sort.Strings(st.Uploading)
	return st
}

// Reserve sets aside n bytes of free space for another writer on the same
// filesystem, such as an update upload, so that it and image uploads
// cannot together fill the disk. Call release when the space is used or
// no longer needed.
func (s *Store) Reserve(n uint64) (release func(), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if free := s.Free(); free < s.reserved || n > free-s.reserved {
		return nil, ErrNoSpace
	}
	s.reserved += n
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			s.reserved -= n
			s.mu.Unlock()
		})
	}, nil
}

// Upload writes exactly size bytes from r to a new image.
func (s *Store) Upload(name string, r io.Reader, size int64) (int64, error) {
	if !ValidName(name) {
		return 0, ErrBadName
	}
	if size < 0 {
		return 0, ErrNoLength
	}
	usize := uint64(size) //nolint:gosec // size >= 0, checked above
	final := filepath.Join(s.dir, name)
	s.mu.Lock()
	if s.uploading[name] {
		s.mu.Unlock()
		return 0, ErrUploading
	}
	if _, err := os.Lstat(final); err == nil {
		s.mu.Unlock()
		return 0, ErrExists
	}
	if free := s.Free(); free < s.reserved || usize+Headroom > free-s.reserved {
		s.mu.Unlock()
		return 0, ErrNoSpace
	}
	s.uploading[name] = true
	s.reserved += usize
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.uploading, name)
		s.reserved -= usize
		s.mu.Unlock()
	}()

	f, err := os.CreateTemp(s.dir, tmpPrefix+"*")
	if err != nil {
		return 0, err
	}
	tmp := f.Name()
	n, err := io.Copy(f, io.LimitReader(r, size+1))
	if err == nil && n != size {
		err = fmt.Errorf("msd: upload ended after %d of %d bytes", n, size)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, 0o600)
	}
	if err == nil {
		s.mu.Lock()
		if _, serr := os.Lstat(final); serr == nil {
			err = ErrExists
		} else {
			err = os.Rename(tmp, final)
		}
		s.mu.Unlock()
	}
	if err != nil {
		_ = os.Remove(tmp)
		return n, err
	}
	return n, nil
}

// Delete removes an image that is not attached.
func (s *Store) Delete(name string) error {
	if !ValidName(name) {
		return ErrBadName
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.attached != nil && s.attached.Name == name {
		return ErrInUse
	}
	if err := os.Remove(filepath.Join(s.dir, name)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrNotFound
		}
		return err
	}
	return nil
}

// Attach presents an image to the host. CD-ROM mode is always read-only.
func (s *Store) Attach(name string, mode Mode, readOnly bool) error {
	if s.lun == nil {
		return ErrNoLun
	}
	if !ValidName(name) {
		return ErrBadName
	}
	if mode != CDROM && mode != Disk {
		return ErrBadMode
	}
	p := filepath.Join(s.dir, name)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.uploading[name] {
		return ErrUploading
	}
	if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
		return ErrNotFound
	}
	ro := readOnly || mode == CDROM
	s.attached = nil
	if err := s.lun.Attach(p, mode == CDROM, ro); err != nil {
		return err
	}
	s.attached = &Attached{Name: name, Mode: mode, ReadOnly: ro}
	return nil
}

// Eject removes the medium.
func (s *Store) Eject() error {
	if s.lun == nil {
		return ErrNoLun
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.lun.Eject(); err != nil {
		return err
	}
	s.attached = nil
	return nil
}
