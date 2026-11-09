package hid

import "time"

// Wake results in BusStatus.Wake.
const (
	WakeIdle   = ""
	WakeActive = "waking"
	WakeDone   = "woke"
	WakeFailed = "failed"
)

// BusStatus is the USB bus state as seen from the device.
type BusStatus struct {
	// State is the UDC state, such as "configured" or "suspended".
	State string `json:"state"`
	// HostAsleep is true while the host has suspended the bus and no
	// report has reached it since.
	HostAsleep bool `json:"host_asleep"`
	// Stalled is true while reports do not reach the host although the
	// UDC state does not say suspended (a kernel that does not report the
	// suspended state, or a host that does not read the keyboard).
	Stalled bool `json:"stalled"`
	// RemoteWakeup is true when the configuration declares remote wakeup.
	RemoteWakeup bool `json:"remote_wakeup"`
	// Wake is the last wakeup attempt: "", "waking", "woke" or "failed".
	Wake      string    `json:"wake"`
	WakeError string    `json:"wake_error,omitempty"`
	WakeAt    time.Time `json:"wake_at,omitzero"`
}
