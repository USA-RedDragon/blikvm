// Package helper is the root side of the settings: a small server on a Unix
// socket that only the blikvmd user can reach. It validates every request
// itself, writes the root-owned files under /data/system, and runs a fixed
// set of system tools with fixed arguments. It also holds the boot-time
// code that renders the runtime configuration from the saved settings.
package helper

import (
	"encoding/json"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/sshkeys"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/sysconf"
)

// SocketPath is where the helper listens.
const SocketPath = "/run/blikvm/helper.sock"

// MaxRequest is the longest request line the helper reads.
const MaxRequest = 64 << 10

// Request is one call. Args is the op-specific JSON object.
type Request struct {
	Op   string          `json:"op"`
	Args json.RawMessage `json:"args,omitempty"`
}

// Response is the answer to a Request.
type Response struct {
	OK     bool            `json:"ok"`
	Error  string          `json:"error,omitempty"`
	Code   string          `json:"code,omitempty"`
	Retry  int             `json:"retry_after,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

// Error codes in Response.Code.
const (
	CodeInvalid  = "invalid"
	CodeDenied   = "denied"
	CodeLimited  = "limited"
	CodeBusy     = "busy"
	CodeNotFound = "not_found"
	CodeInternal = "internal"
)

// Ops.
const (
	OpGet            = "get"
	OpAuthState      = "auth-state"
	OpVerify         = "verify"
	OpSetInitial     = "set-initial-password"
	OpChangePassword = "change-password"
	OpSetWiFi        = "set-wifi"
	OpSetRegion      = "set-region"
	OpSetNetwork     = "set-network"
	OpConfirmNetwork = "confirm-network"
	OpRevertNetwork  = "revert-network"
	OpSetSSH         = "set-ssh"
	OpAddKey         = "add-key"
	OpRemoveKey      = "remove-key"
	OpSetDevice      = "set-device"
	OpSetAdvanced    = "set-advanced"
	OpUpdateInstall  = "update-install"
	OpUpdateStatus   = "update-status"
	OpReboot         = "reboot"
	OpPoweroff       = "poweroff"
	OpFactoryReset   = "factory-reset"
	OpJPEGTables     = "jpeg-tables"
)

// Password carries the current password for sensitive ops.
type Password struct {
	Current string `json:"current_password"`
}

// GetResult is the answer to OpGet.
type GetResult struct {
	Settings      sysconf.Settings `json:"settings"`
	WiFiHasSecret bool             `json:"wifi_has_passphrase"`
	Pending       *Pending         `json:"pending,omitempty"`
	Keys          []sshkeys.Key    `json:"ssh_keys"`
	BadKeyLines   int              `json:"ssh_bad_key_lines,omitempty"`
	Admin         string           `json:"admin_user"`
	WiFiTemplate  string           `json:"wifi_template"`
	Errors        []string         `json:"errors,omitempty"`
}

// Pending is a network change that waits for confirmation.
type Pending struct {
	Previous sysconf.Network `json:"previous" yaml:"previous"`
	Next     sysconf.Network `json:"next" yaml:"next"`
	Deadline time.Time       `json:"deadline" yaml:"deadline"`
	Applied  time.Time       `json:"applied" yaml:"applied"`
}

// AuthState is the answer to OpAuthState.
type AuthState struct {
	User        string `json:"user"`
	HasPassword bool   `json:"has_password"`
	// Cred is the SHA-256 of the password hash. It changes when the
	// password changes and reveals nothing about the password.
	Cred string `json:"cred,omitempty"`
}

// VerifyArgs are the arguments of OpVerify.
type VerifyArgs struct {
	User     string `json:"user"`
	Password string `json:"password"`
}

// SetInitialArgs are the arguments of OpSetInitial.
type SetInitialArgs struct {
	Password string `json:"password"`
}

// ChangePasswordArgs are the arguments of OpChangePassword.
type ChangePasswordArgs struct {
	Password
	New string `json:"new_password"`
}

// SetWiFiArgs are the arguments of OpSetWiFi. A nil Passphrase keeps the saved one.
type SetWiFiArgs struct {
	WiFi       sysconf.WiFi `json:"wifi"`
	Passphrase *string      `json:"passphrase,omitempty"`
}

// SetRegionArgs are the arguments of OpSetRegion.
type SetRegionArgs struct {
	Region string `json:"region"`
}

// SetNetworkArgs are the arguments of OpSetNetwork.
type SetNetworkArgs struct {
	Network sysconf.Network `json:"network"`
	// Timeout is the confirm window in seconds (30 to 300).
	Timeout int `json:"timeout"`
}

// SetSSHArgs are the arguments of OpSetSSH.
type SetSSHArgs struct {
	Password
	SSH sysconf.SSH `json:"ssh"`
}

// AddKeyArgs are the arguments of OpAddKey.
type AddKeyArgs struct {
	Password
	Key string `json:"key"`
}

// RemoveKeyArgs are the arguments of OpRemoveKey.
type RemoveKeyArgs struct {
	Password
	Fingerprint string `json:"fingerprint"`
}

// SetDeviceArgs are the arguments of OpSetDevice.
type SetDeviceArgs struct {
	Device sysconf.Device `json:"device"`
}

// SetAdvancedArgs are the arguments of OpSetAdvanced.
type SetAdvancedArgs struct {
	Advanced sysconf.Advanced `json:"advanced"`
}

// SetDeviceResult tells blikvmd what the helper will restart.
type SetDeviceResult struct {
	Restart bool `json:"restart"`
	Gadget  bool `json:"gadget"`
}

// ConfirmArgs are the arguments of OpReboot, OpPoweroff.
type ConfirmArgs struct {
	Confirm bool `json:"confirm"`
}

// FactoryResetArgs are the arguments of OpFactoryReset.
type FactoryResetArgs struct {
	Password
	Confirm string `json:"confirm"`
}

// FactoryResetWord must be sent in FactoryResetArgs.Confirm.
const FactoryResetWord = "RESET"

// UpdateStatus is the state of the last update install.
type UpdateStatus struct {
	State   string    `json:"state"`
	Message string    `json:"message,omitempty"`
	Log     string    `json:"log,omitempty"`
	Started time.Time `json:"started,omitzero"`
}

// Update states.
const (
	UpdIdle       = "idle"
	UpdExtracting = "extracting"
	UpdInstalling = "installing"
	UpdRebooting  = "rebooting"
	UpdFailed     = "failed"
)
