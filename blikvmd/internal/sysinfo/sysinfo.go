// Package sysinfo reads host status for the UI and the front screen.
package sysinfo

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Info is a status snapshot.
type Info struct {
	Hostname string        `json:"hostname"`
	IPs      []string      `json:"ips"`
	TempC    float64       `json:"temp_c"`
	HasTemp  bool          `json:"has_temp"`
	Uptime   time.Duration `json:"uptime_ns"`
	Load1    float64       `json:"load1"`
	MemTotal uint64        `json:"mem_total"`
	MemAvail uint64        `json:"mem_available"`
}

// Reader reads status from a root directory, "/" on the device.
type Reader struct {
	Root string
}

func (r Reader) path(p string) string { return filepath.Join(r.Root, p) }

// Read collects the snapshot. Missing sources leave fields empty.
func (r Reader) Read() Info {
	var in Info
	in.Hostname, _ = os.Hostname()
	if b, err := os.ReadFile(r.path("/proc/sys/kernel/hostname")); err == nil {
		in.Hostname = strings.TrimSpace(string(b))
	}
	in.IPs = IPv4s()
	in.TempC, in.HasTemp = r.cpuTemp()
	if b, err := os.ReadFile(r.path("/proc/uptime")); err == nil {
		if f := strings.Fields(string(b)); len(f) > 0 {
			if v, err := strconv.ParseFloat(f[0], 64); err == nil {
				in.Uptime = time.Duration(v * float64(time.Second))
			}
		}
	}
	if b, err := os.ReadFile(r.path("/proc/loadavg")); err == nil {
		if f := strings.Fields(string(b)); len(f) > 0 {
			in.Load1, _ = strconv.ParseFloat(f[0], 64)
		}
	}
	if b, err := os.ReadFile(r.path("/proc/meminfo")); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			f := strings.Fields(l)
			if len(f) < 2 {
				continue
			}
			v, _ := strconv.ParseUint(f[1], 10, 64)
			switch f[0] {
			case "MemTotal:":
				in.MemTotal = v * 1024
			case "MemAvailable:":
				in.MemAvail = v * 1024
			}
		}
	}
	return in
}

func (r Reader) cpuTemp() (float64, bool) {
	zones, _ := filepath.Glob(r.path("/sys/class/thermal/thermal_zone*"))
	var fallback string
	for _, z := range zones {
		t, err := os.ReadFile(filepath.Join(z, "type"))
		if err != nil {
			continue
		}
		name := strings.TrimSpace(string(t))
		if name == "cpu-thermal" || name == "cpu_thermal" {
			fallback = z
			break
		}
		if fallback == "" {
			fallback = z
		}
	}
	if fallback == "" {
		return 0, false
	}
	b, err := os.ReadFile(filepath.Join(fallback, "temp"))
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(string(b)), 64)
	if err != nil {
		return 0, false
	}
	return v / 1000, true
}

// IPv4s returns the global IPv4 addresses of interfaces that are up.
func IPv4s() []string {
	var out []string
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			if ip4 := n.IP.To4(); ip4 != nil && !ip4.IsLinkLocalUnicast() {
				out = append(out, ip4.String())
			}
		}
	}
	return out
}

// FormatUptime renders d as "3d 4h 5m" or "4h 5m".
func FormatUptime(d time.Duration) string {
	m := int(d.Minutes())
	days, hours, mins := m/1440, m/60%24, m%60
	if days > 0 {
		return strconv.Itoa(days) + "d " + strconv.Itoa(hours) + "h " + strconv.Itoa(mins) + "m"
	}
	return strconv.Itoa(hours) + "h " + strconv.Itoa(mins) + "m"
}
