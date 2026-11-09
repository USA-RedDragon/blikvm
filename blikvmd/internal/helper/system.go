package helper

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Absolute paths. Paths.P puts them under a test root.
const (
	SystemDir     = "/data/system"
	SettingsFile  = SystemDir + "/settings.yaml"
	SecretsFile   = SystemDir + "/secrets.yaml"
	PendingFile   = SystemDir + "/network-pending.yaml"
	UpdateDir     = SystemDir + "/update"
	ShadowFile    = SystemDir + "/shadow"
	ShadowImage   = "/etc/shadow.image"
	EtcShadow     = "/etc/shadow"
	EtcPasswd     = "/etc/passwd"
	EtcGroup      = "/etc/group"
	AdminUserFile = "/etc/blikvm/admin-user"
	KeysDir       = "/data/ssh/authorized_keys"
	WPATemplate   = "/etc/blikvm/wpa_supplicant.conf.tmpl"
	WPAOverride   = "/data/wifi/wpa_supplicant.conf.tmpl"
	DataDir       = "/data"
	FactoryMarker = "/data/.factory-reset"
	RunDir        = "/run/blikvm"
	RunInterfaces = RunDir + "/interfaces"
	RunUdhcpc     = RunDir + "/udhcpc.conf"
	RunNTPD       = RunDir + "/ntpd.conf"
	RunSSHD       = RunDir + "/sshd.conf"
	RunWPA        = RunDir + "/wpa_supplicant.conf"
	RunWiFiOff    = RunDir + "/wifi-off"
	RunSudoersDir = RunDir + "/sudoers.d"
	RunNoPasswd   = RunSudoersDir + "/nopasswd"
	RunResolv     = "/run/resolv.conf"
)

// The JSON files of earlier builds, converted to YAML once at boot.
const (
	LegacySettingsFile = SystemDir + "/settings.json"
	LegacySecretsFile  = SystemDir + "/secrets.json"
	LegacyPendingFile  = SystemDir + "/network-pending.json"
)

// Paths maps the absolute paths above into Root, which is "" in production.
type Paths struct{ Root string }

// P returns abs under the root.
func (p Paths) P(abs string) string {
	if p.Root == "" {
		return abs
	}
	return filepath.Join(p.Root, abs)
}

// OS is what the helper does to the system besides writing files.
type OS interface {
	// Run runs a program with fixed arguments and returns its combined output.
	Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error)
	Sethostname(name string) error
}

// ExitCode returns the exit status of a failed Run, or -1.
func ExitCode(err error) int {
	var ee interface{ ExitCode() int }
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// RealOS runs the real tools.
type RealOS struct{}

// Run implements OS.
func (RealOS) Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}
	cmd.Dir = "/"
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// Sethostname implements OS.
func (RealOS) Sethostname(name string) error { return unix.Sethostname([]byte(name)) }

// writeRun writes a root-owned runtime file, or removes it when data is empty.
func (h *Helper) writeRun(abs string, data string, mode os.FileMode) error {
	p := h.paths.P(abs)
	if data == "" {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return h.writeFile(p, []byte(data), mode, -1, -1)
}
