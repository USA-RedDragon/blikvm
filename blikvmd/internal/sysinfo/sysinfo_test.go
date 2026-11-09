package sysinfo

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func write(t *testing.T, root, p, v string) {
	t.Helper()
	full := filepath.Join(root, p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(v), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRead(t *testing.T) {
	root := t.TempDir()
	write(t, root, "proc/sys/kernel/hostname", "blikvm\n")
	write(t, root, "proc/uptime", "93784.12 1000.0\n")
	write(t, root, "proc/loadavg", "0.42 0.30 0.20 1/100 1234\n")
	write(t, root, "proc/meminfo", "MemTotal:        1000 kB\nMemFree: 5 kB\nMemAvailable:     600 kB\n")
	write(t, root, "sys/class/thermal/thermal_zone0/type", "gpu-thermal\n")
	write(t, root, "sys/class/thermal/thermal_zone0/temp", "30000\n")
	write(t, root, "sys/class/thermal/thermal_zone1/type", "cpu-thermal\n")
	write(t, root, "sys/class/thermal/thermal_zone1/temp", "45250\n")
	in := Reader{Root: root}.Read()
	if in.Hostname != "blikvm" || in.Load1 != 0.42 || in.MemTotal != 1000*1024 || in.MemAvail != 600*1024 {
		t.Fatalf("%+v", in)
	}
	if !in.HasTemp || in.TempC != 45.25 {
		t.Fatalf("temp %v %v", in.TempC, in.HasTemp)
	}
	if FormatUptime(in.Uptime) != "1d 2h 3m" {
		t.Fatalf("uptime %q", FormatUptime(in.Uptime))
	}
	if FormatUptime(5*time.Minute) != "0h 5m" {
		t.Fatal(FormatUptime(5 * time.Minute))
	}
}
