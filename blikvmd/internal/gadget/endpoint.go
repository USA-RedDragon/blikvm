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
	f    *os.File
	ch   chan []byte
	done chan struct{}
	log  *slog.Logger
	bus  *Bus
	// stalls is set on the keyboard: a host with a driver always polls
	// it, while a mouse may not be polled at all (Linux opens a mouse
	// only when something reads it), so only keyboard stalls count.
	stalls bool
	once   sync.Once
	wg     sync.WaitGroup
	drops  atomic.Uint64
	onLEDs func(byte)
	ledMu  sync.Mutex
}

func openEndpoint(path string, readLEDs bool, bus *Bus, log *slog.Logger) (*Endpoint, error) {
	f, err := os.OpenFile(path, os.O_RDWR|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	e := &Endpoint{f: f, ch: make(chan []byte, 16), done: make(chan struct{}), log: log, bus: bus, stalls: readLEDs}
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

// writeTimeout is how long one report may wait for the host. f_hid keeps
// one report in flight, so a write waits until the host has read the
// previous one.
const writeTimeout = 200 * time.Millisecond

// writer sends the queued reports in order. A report that does not reach
// the host stays pending, and a newer report replaces it, because every
// report carries the full state. While the bus is asleep (see Bus.Hold)
// reports are held back instead of written; Bus.Wake lets them through.
// During a wakeup reports keep their order and wait in the queue, so the
// keys typed while the host wakes up arrive (up to the queue length).
func (e *Endpoint) writer() {
	defer e.wg.Done()
	warned := false
	var pending []byte
	okRun, gen := 0, -1
	var changed <-chan struct{}
	for {
		if e.bus != nil {
			changed = e.bus.Changed()
			if g := e.bus.sleepGeneration(); g != gen {
				gen, okRun = g, 0
			}
		}
		if pending == nil {
			select {
			case pending = <-e.ch:
			case <-e.done:
				return
			}
			continue
		}
		if e.bus != nil && e.bus.Hold() {
			select {
			case b := <-e.ch:
				pending = b
				e.drops.Add(1)
			case <-changed:
			case <-e.done:
				return
			}
			continue
		}
		_ = e.f.SetWriteDeadline(time.Now().Add(writeTimeout))
		_, err := e.f.Write(pending)
		if err == nil {
			pending = nil
			warned = false
			okRun++
			if okRun >= 2 && e.bus != nil {
				e.bus.deliveredReport()
			}
			continue
		}
		okRun = 0
		if errors.Is(err, os.ErrDeadlineExceeded) && e.bus != nil && e.stalls {
			e.bus.stalledReport()
		}
		if !warned {
			e.log.Debug("hid write failed; is a host attached?", "err", err)
			warned = true
		}
		var newer <-chan []byte
		if e.bus == nil || !e.bus.waking() {
			newer = e.ch
		}
		retry := time.NewTimer(writeTimeout)
		select {
		case b := <-newer:
			pending = b
			e.drops.Add(1)
		case <-changed:
		case <-retry.C:
		case <-e.done:
			retry.Stop()
			return
		}
		retry.Stop()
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
