//go:build linux

package gadget

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/hid"
	"golang.org/x/sys/unix"
)

// WakeTimeout is how long Bus waits for the host to resume the bus after
// it signaled remote wakeup. A host in system sleep (S3) resumes the bus
// only after its firmware and operating system are back, which takes
// several seconds.
const WakeTimeout = 15 * time.Second

// wakeRetry is the shortest time between two wakeup attempts.
const wakeRetry = time.Second

// resumeSettle is how long the bus must stay out of suspend before the
// host counts as awake and held reports are written. A report written to
// a host that only blinked out of suspend would wait in the controller,
// and could not be taken back if the host stays asleep.
const resumeSettle = 50 * time.Millisecond

// UDC states that Bus acts on, as read from the UDC state attribute.
const (
	stateConfigured = "configured"
	stateSuspended  = "suspended"
)

// Bus watches the UDC state and wakes a host that suspended the bus.
type Bus struct {
	udcDir string
	wakeup bool
	log    *slog.Logger
	// trigger signals remote wakeup; it writes "1" to the UDC srp
	// attribute, which calls usb_gadget_wakeup().
	trigger func() error
	timeout time.Duration
	now     func() time.Time

	mu        sync.Mutex
	state     string
	settling  bool
	settleGen int
	timer     *time.Timer
	delivered bool
	stalled   bool
	wake      string
	wakeErr   string
	wakeAt    time.Time
	wakeGen   int
	wantAt    time.Time
	sleepGen  int
	changed   chan struct{}
	onResume  []func()
	onFailed  []func()
	done      chan struct{}
	stopEvent int
	wg        sync.WaitGroup
}

func newBus(udc string, wakeup bool, log *slog.Logger) *Bus {
	dir := filepath.Join("/sys/class/udc", udc)
	b := &Bus{udcDir: dir, wakeup: wakeup, log: log, timeout: WakeTimeout, now: time.Now,
		changed: make(chan struct{}), done: make(chan struct{}), stopEvent: -1}
	b.trigger = func() error { return writeAttr(filepath.Join(dir, "srp"), "1") }
	return b
}

// start watches the state attribute. sysfs notifies a poll on it with
// POLLPRI when the state changes; the 2 second timeout is a fallback.
func (b *Bus) start() {
	b.setState(readAttr(filepath.Join(b.udcDir, "state")))
	f, err := os.Open(filepath.Join(b.udcDir, "state"))
	if err != nil {
		b.log.Warn("cannot watch the UDC state", "err", err)
		return
	}
	ev, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil {
		f.Close()
		b.log.Warn("cannot watch the UDC state", "err", err)
		return
	}
	b.stopEvent = ev
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		defer f.Close()
		buf := make([]byte, 64)
		fd := int(f.Fd())
		for {
			n, err := unix.Pread(fd, buf, 0)
			if err == nil {
				b.setState(strings.TrimSpace(string(buf[:n])))
			}
			fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLPRI | unix.POLLERR}, {Fd: int32(ev), Events: unix.POLLIN}} //nolint:gosec // file descriptors fit in int32
			if _, err := unix.Poll(fds, 2000); err != nil && !errors.Is(err, unix.EINTR) {
				time.Sleep(time.Second)
			}
			if fds[1].Revents != 0 {
				return
			}
		}
	}()
}

func (b *Bus) stop() {
	b.mu.Lock()
	if b.timer != nil {
		b.timer.Stop()
	}
	b.mu.Unlock()
	if b.stopEvent < 0 {
		return
	}
	var one = [8]byte{1}
	_, _ = unix.Write(b.stopEvent, one[:])
	b.wg.Wait()
	unix.Close(b.stopEvent)
	b.stopEvent = -1
}

// notify wakes everyone waiting on Changed. Call with b.mu held.
func (b *Bus) notify() {
	close(b.changed)
	b.changed = make(chan struct{})
}

// Changed returns a channel that is closed at the next state change.
func (b *Bus) Changed() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.changed
}

func (b *Bus) asleepLocked() bool {
	return (b.state == stateSuspended && !b.delivered) || b.stalled
}

func (b *Bus) setState(s string) {
	b.mu.Lock()
	if s == b.state {
		b.mu.Unlock()
		return
	}
	was := b.asleepLocked() || b.settling
	prev := b.state
	b.state = s
	b.settling = false
	b.settleGen++
	if s == stateSuspended {
		b.delivered = false
		b.sleepGen++
	}
	if s != stateConfigured {
		b.stalled = false
	}
	b.log.Info("usb state", "from", prev, "to", s)
	if was && prev == stateSuspended && s == stateConfigured {
		b.settling = true
		gen := b.settleGen
		time.AfterFunc(resumeSettle, func() { b.settled(gen) })
		b.notify()
		b.mu.Unlock()
		return
	}
	resumed := b.resumeLocked(was)
	b.notify()
	b.mu.Unlock()
	run(resumed)
}

func (b *Bus) settled(gen int) {
	b.mu.Lock()
	if gen != b.settleGen || !b.settling {
		b.mu.Unlock()
		return
	}
	b.settling = false
	resumed := b.resumeLocked(true)
	b.notify()
	b.mu.Unlock()
	run(resumed)
}

// run calls the callbacks in their own goroutine, so that they may call
// back into the controller and the bus.
func run(fns []func()) {
	if len(fns) == 0 {
		return
	}
	go func() {
		for _, fn := range fns {
			fn()
		}
	}()
}

// resumeLocked finishes a wakeup when the host is awake again and returns
// the resume callbacks to run without the lock.
func (b *Bus) resumeLocked(was bool) []func() {
	if !was || b.asleepLocked() || (b.state != stateConfigured && b.state != stateSuspended) {
		return nil
	}
	if b.wake == hid.WakeActive {
		b.wake = hid.WakeDone
		b.log.Info("host woke up", "after", b.now().Sub(b.wakeAt).Round(time.Millisecond))
	}
	return b.onResume
}

// OnResume registers fn to run when the host resumes the bus after it was
// asleep.
func (b *Bus) OnResume(fn func()) {
	b.mu.Lock()
	b.onResume = append(b.onResume, fn)
	b.mu.Unlock()
}

// OnWakeFailed registers fn to run when a wakeup attempt times out.
func (b *Bus) OnWakeFailed(fn func()) {
	b.mu.Lock()
	b.onFailed = append(b.onFailed, fn)
	b.mu.Unlock()
}

// Hold reports whether endpoints should keep reports back: the host is
// asleep and no wakeup is running. A report written now would wait in the
// controller until the host resumes, and could not be taken back if the
// wakeup fails.
func (b *Bus) Hold() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.settling || (b.state == stateSuspended && !b.delivered && b.wake != hid.WakeActive)
}

func (b *Bus) waking() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.wake == hid.WakeActive
}

// Wake signals remote wakeup if the host is asleep. It returns at once;
// the result shows in Status. Endpoints deliver the reports once the host
// resumes. Repeated calls during a wakeup do nothing.
func (b *Bus) Wake() {
	b.mu.Lock()
	if !b.asleepLocked() {
		b.wantAt = b.now()
		b.mu.Unlock()
		return
	}
	if b.wake == hid.WakeActive || b.now().Sub(b.wakeAt) < wakeRetry {
		b.mu.Unlock()
		return
	}
	if !b.wakeup {
		if b.wake != hid.WakeFailed {
			b.wake, b.wakeErr, b.wakeAt = hid.WakeFailed, "remote wakeup is turned off (hid.remote_wakeup)", b.now()
			b.notify()
		}
		b.mu.Unlock()
		return
	}
	b.wake, b.wakeErr, b.wakeAt = hid.WakeActive, "", b.now()
	b.wakeGen++
	gen := b.wakeGen
	b.notify()
	b.mu.Unlock()
	b.log.Info("host is asleep; signaling remote wakeup")
	if err := b.trigger(); err != nil {
		b.fail(gen, fmt.Sprintf("cannot signal remote wakeup: %v", err))
		return
	}
	t := time.AfterFunc(b.timeout, func() {
		b.fail(gen, fmt.Sprintf("the host did not resume within %s; check that it allows this device to wake it", b.timeout))
	})
	b.mu.Lock()
	if b.timer != nil {
		b.timer.Stop()
	}
	b.timer = t
	b.mu.Unlock()
}

func (b *Bus) fail(gen int, msg string) {
	b.mu.Lock()
	if gen != b.wakeGen || b.wake != hid.WakeActive {
		b.mu.Unlock()
		return
	}
	b.wake, b.wakeErr = hid.WakeFailed, msg
	b.notify()
	fns := b.onFailed
	b.mu.Unlock()
	b.log.Warn("remote wakeup failed; input discarded", "reason", msg)
	run(fns)
}

// delivered records that the host read a report, so it is awake whatever
// the UDC state says.
func (b *Bus) deliveredReport() {
	b.mu.Lock()
	was := b.asleepLocked()
	if b.delivered && !b.stalled {
		b.mu.Unlock()
		return
	}
	b.delivered = true
	b.stalled = false
	resumed := b.resumeLocked(was)
	b.notify()
	b.mu.Unlock()
	run(resumed)
}

// stalledReport records that a report did not reach the host in time
// while the UDC state is "configured". With a kernel that does not report
// the suspended state this is the only sign of a sleeping host, so a
// stall soon after a key press or click starts a wakeup. Signaling wakeup
// on an active bus does nothing: musb signals it only when the controller
// saw the bus suspend and the host enabled remote wakeup.
func (b *Bus) stalledReport() {
	b.mu.Lock()
	if b.stalled || b.state != stateConfigured {
		b.mu.Unlock()
		return
	}
	b.stalled = true
	want := b.now().Sub(b.wantAt) < 2*time.Second
	b.notify()
	b.mu.Unlock()
	if want {
		b.Wake()
	}
}

// sleepGeneration counts the times the bus went to "suspended", so that
// endpoints can tell which successful writes happened during this sleep.
func (b *Bus) sleepGeneration() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sleepGen
}

// Status returns the bus state.
func (b *Bus) Status() hid.BusStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	return hid.BusStatus{State: b.state, HostAsleep: b.state == stateSuspended && !b.delivered, Stalled: b.stalled,
		RemoteWakeup: b.wakeup, Wake: b.wake, WakeError: b.wakeErr, WakeAt: b.wakeAt}
}
