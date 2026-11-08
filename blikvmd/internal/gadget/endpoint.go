//go:build linux

package gadget

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// Endpoint writes reports to a /dev/hidgN node from a single goroutine.
type Endpoint struct {
	f      *os.File
	ch     chan []byte
	done   chan struct{}
	log    *slog.Logger
	once   sync.Once
	wg     sync.WaitGroup
	drops  atomic.Uint64
	onLEDs func(byte)
	ledMu  sync.Mutex
}

func openEndpoint(path string, readLEDs bool, log *slog.Logger) (*Endpoint, error) {
	f, err := os.OpenFile(path, os.O_RDWR|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	e := &Endpoint{f: f, ch: make(chan []byte, 16), done: make(chan struct{}), log: log}
	e.wg.Add(1)
	go e.writer()
	if readLEDs {
		e.wg.Add(1)
		go e.reader()
	}
	return e, nil
}

// OnOutput sets the callback for output reports (keyboard LEDs).
func (e *Endpoint) OnOutput(fn func(byte)) {
	e.ledMu.Lock()
	e.onLEDs = fn
	e.ledMu.Unlock()
}

// WriteReport queues one report. When the queue is full the oldest report
// is dropped, so the newest state (for example a key release) always
// reaches the host.
func (e *Endpoint) WriteReport(r []byte) error {
	b := append([]byte(nil), r...)
	for {
		select {
		case e.ch <- b:
			return nil
		default:
		}
		select {
		case <-e.ch:
			e.drops.Add(1)
		default:
		}
	}
}

// Drops returns how many reports could not be delivered.
func (e *Endpoint) Drops() uint64 { return e.drops.Load() }

func (e *Endpoint) writer() {
	defer e.wg.Done()
	warned := false
	for {
		var b []byte
		select {
		case b = <-e.ch:
		case <-e.done:
			return
		}
		_ = e.f.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
		_, err := e.f.Write(b)
		if err != nil {
			e.drops.Add(1)
			if !warned {
				e.log.Debug("hid write failed; is a host attached?", "err", err)
				warned = true
			}
			continue
		}
		warned = false
	}
}

func (e *Endpoint) reader() {
	defer e.wg.Done()
	buf := make([]byte, 64)
	for {
		n, err := e.f.Read(buf)
		if err != nil {
			if errors.Is(err, os.ErrClosed) {
				return
			}
			if errors.Is(err, unix.EAGAIN) {
				time.Sleep(100 * time.Millisecond)
				continue
			}
			if errors.Is(err, unix.ESHUTDOWN) || errors.Is(err, unix.EIO) {
				time.Sleep(500 * time.Millisecond)
				continue
			}
			e.log.Debug("hid read failed", "err", err)
			time.Sleep(500 * time.Millisecond)
			continue
		}
		if n > 0 {
			e.ledMu.Lock()
			fn := e.onLEDs
			e.ledMu.Unlock()
			if fn != nil {
				fn(buf[n-1])
			}
		}
	}
}

// Close stops the goroutines and closes the node.
func (e *Endpoint) Close() {
	e.once.Do(func() {
		close(e.done)
		_ = e.f.Close()
		e.wg.Wait()
	})
}

// Lun controls the mass storage logical unit through configfs.
type Lun struct {
	dir string
	mu  sync.Mutex
}

// File returns the attached backing file, or "".
func (l *Lun) File() string { return readAttr(filepath.Join(l.dir, "file")) }

// Eject detaches the backing file, forcing it even if the host locked the medium.
func (l *Lun) Eject() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.eject()
}

func (l *Lun) eject() error {
	if l.File() == "" {
		return nil
	}
	if err := writeAttr(filepath.Join(l.dir, "forced_eject"), "1"); err != nil {
		if err2 := writeAttr(filepath.Join(l.dir, "file"), "\n"); err2 != nil {
			return errors.Join(err, err2)
		}
	}
	if l.File() != "" {
		return errors.New("medium still attached after eject")
	}
	return nil
}

// Attach ejects any medium and attaches path.
func (l *Lun) Attach(path string, cdrom, readOnly bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.eject(); err != nil {
		return err
	}
	b := func(v bool) string {
		if v {
			return "1"
		}
		return "0"
	}
	if err := writeAttr(filepath.Join(l.dir, "cdrom"), b(cdrom)); err != nil {
		return err
	}
	if err := writeAttr(filepath.Join(l.dir, "ro"), b(cdrom || readOnly)); err != nil {
		return err
	}
	if err := writeAttr(filepath.Join(l.dir, "file"), path); err != nil {
		return fmt.Errorf("attach %s: %w", path, err)
	}
	return nil
}
