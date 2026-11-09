package ve

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unsafe"
)

type field struct {
	name string
	off  uintptr
}

func layout(v any) (uintptr, []field) {
	t := reflect.TypeOf(v)
	var fs []field
	for i := 0; i < t.NumField(); i++ {
		fs = append(fs, field{t.Field(i).Name, t.Field(i).Offset})
	}
	return t.Size(), fs
}

func abiStructs() map[string]any {
	return map[string]any{
		"sun50i_ve_info": abiInfo{}, "sun50i_ve_config": abiConfig{}, "sun50i_ve_decode": abiDecode{},
		"sun50i_ve_encode": abiEncode{}, "sun50i_ve_surface_io": abiSurfaceIO{},
	}
}

// TestLayoutSizes checks the sizes and selected offsets that the header
// states.
func TestLayoutSizes(t *testing.T) {
	want := map[string]uintptr{"sun50i_ve_info": 128, "sun50i_ve_config": 96, "sun50i_ve_decode": 80,
		"sun50i_ve_encode": 152, "sun50i_ve_surface_io": 40}
	for name, v := range abiStructs() {
		if size, _ := layout(v); size != want[name] {
			t.Errorf("%s: %d bytes, want %d", name, size, want[name])
		}
	}
	var e abiEncode
	if unsafe.Offsetof(e.Headers) != 56 || unsafe.Offsetof(e.Stream) != 64 || unsafe.Offsetof(e.HWTimeNs) != 112 {
		t.Error("encode offsets")
	}
	var d abiDecode
	if unsafe.Offsetof(d.HWTimeNs) != 40 {
		t.Error("decode offsets")
	}
	if iocEncode != 0xc098bb03 || iocInfo != 0x8080bb00 {
		t.Errorf("ioctl numbers %#x %#x", iocEncode, iocInfo)
	}
}

// TestLayoutAgainstHeader compiles a C program against the uapi header
// named by BLIKVMD_VE_HEADER and compares every size, offset, ioctl number
// and constant with the Go definitions.
func TestLayoutAgainstHeader(t *testing.T) {
	hdr := os.Getenv("BLIKVMD_VE_HEADER")
	if hdr == "" {
		t.Skip("BLIKVMD_VE_HEADER not set")
	}
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("no C compiler")
	}
	// cNames maps the Go field names to the C member names of the header.
	cNames := map[string]map[string]string{
		"sun50i_ve_info": {"ABIVersion": "abi_version", "Caps": "caps", "HWVersion": "hw_version", "HWID": "hw_id",
			"ModClockHz": "mod_clock_hz", "MinWidth": "min_width", "MinHeight": "min_height", "MaxWidth": "max_width",
			"MaxHeight": "max_height", "MaxSurfaces": "max_surfaces", "MaxUnits": "max_units", "MaxUnitBytes": "max_unit_bytes",
			"MaxJPEGBytes": "max_jpeg_bytes", "MaxSessions": "max_sessions", "MinEncWidth": "min_enc_width",
			"MinEncHeight": "min_enc_height", "MaxPasses": "max_passes", "Reserved": "reserved"},
		"sun50i_ve_config": {"Width": "width", "Height": "height", "Flags": "flags", "NumSurfaces": "num_surfaces",
			"Status": "status", "LumaStride": "luma_stride", "LumaRows": "luma_rows", "ChromaStride": "chroma_stride",
			"ChromaOffset": "chroma_offset", "SurfaceBytes": "surface_bytes", "StreamBytes": "stream_bytes", "Reserved": "reserved"},
		"sun50i_ve_decode": {"JPEG": "jpeg", "JPEGBytes": "jpeg_bytes", "Surface": "surface", "Flags": "flags", "Status": "status",
			"Width": "width", "Height": "height", "Subsampling": "subsampling", "HWStatus": "hw_status", "HWTimeNs": "hw_time_ns",
			"Reserved": "reserved"},
		"sun50i_ve_encode": {"Flags": "flags", "Surface": "surface", "ReferencePass": "reference_pass", "QP": "qp",
			"CABACInitIDC": "cabac_init_idc", "DeblockIDC": "deblocking_filter_idc", "AlphaOffset": "alpha_offset_div2",
			"BetaOffset": "beta_offset_div2", "NumUnits": "num_units", "UnitBits": "unit_bits", "Reserved0": "reserved0",
			"Headers": "headers", "Stream": "stream", "StreamCapacity": "stream_capacity", "Status": "status", "PassID": "pass_id",
			"BytesUsed": "bytes_used", "HWStatus": "hw_status", "Stat": "stat", "Reserved1": "reserved1", "HWTimeNs": "hw_time_ns",
			"Reserved": "reserved"},
		"sun50i_ve_surface_io": {"Data": "data", "Bytes": "bytes", "Surface": "surface", "Flags": "flags", "Status": "status",
			"Reserved": "reserved"},
	}
	var src strings.Builder
	fmt.Fprintf(&src, "#include <stdio.h>\n#include <stddef.h>\n#include %q\nint main(void){\n", hdr)
	var want []string
	for name, v := range abiStructs() {
		size, fs := layout(v)
		fmt.Fprintf(&src, "printf(\"%s %%zu\\n\", sizeof(struct %s));\n", name, name)
		want = append(want, fmt.Sprintf("%s %d", name, size))
		for _, f := range fs {
			c := cNames[name][f.name]
			fmt.Fprintf(&src, "printf(\"%s.%s %%zu\\n\", offsetof(struct %s, %s));\n", name, c, name, c)
			want = append(want, fmt.Sprintf("%s.%s %d", name, c, f.off))
		}
	}
	consts := map[string]uint64{
		"SUN50I_VE_IOC_INFO": uint64(iocInfo), "SUN50I_VE_IOC_CONFIGURE": uint64(iocConfigure),
		"SUN50I_VE_IOC_DECODE": uint64(iocDecode), "SUN50I_VE_IOC_ENCODE": uint64(iocEncode),
		"SUN50I_VE_IOC_SURFACE_WRITE": uint64(iocSurfaceWrite), "SUN50I_VE_IOC_SURFACE_READ": uint64(iocSurfaceRead),
		"SUN50I_VE_ABI_VERSION": abiVersion, "SUN50I_VE_MAX_SURFACES": MaxSurfaces, "SUN50I_VE_MAX_UNITS": MaxUnits,
		"SUN50I_VE_MAX_UNIT_BYTES": MaxUnitBytes, "SUN50I_VE_CAP_JPEG_DECODE": capJPEGDecode,
		"SUN50I_VE_CAP_H264_ENCODE": capH264Encode, "SUN50I_VE_CAP_H264_CABAC": capH264CABAC,
		"SUN50I_VE_CONFIG_ENCODE": configEncode, "SUN50I_VE_CONFIG_CABAC": configCABAC,
		"SUN50I_VE_ENC_KEY": encKey, "SUN50I_VE_ENC_WIDE_SEARCH": encWideSearch,
		"SUN50I_VE_ST_JPEG_SIZE": uint64(ErrJPEGSize), "SUN50I_VE_ST_STREAM_FULL": uint64(ErrStreamFull),
		"SUN50I_VE_ST_NO_PASS": uint64(ErrNoPass), "SUN50I_VE_ST_UNAVAILABLE": uint64(ErrUnavailable),
	}
	for name, v := range consts {
		fmt.Fprintf(&src, "printf(\"%s %%llu\\n\", (unsigned long long)(%s));\n", name, name)
		want = append(want, fmt.Sprintf("%s %d", name, v))
	}
	src.WriteString("return 0;}\n")
	dir := t.TempDir()
	c := filepath.Join(dir, "layout.c")
	bin := filepath.Join(dir, "layout")
	if err := os.WriteFile(c, []byte(src.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(t.Context(), cc, "-std=c11", "-Wall", "-Werror", "-o", bin, c).CombinedOutput(); err != nil {
		t.Fatalf("cc: %v\n%s", err, out)
	}
	out, err := exec.CommandContext(t.Context(), bin).Output()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		got[l] = true
	}
	for _, w := range want {
		if !got[w] {
			t.Errorf("Go has %q; the header disagrees", w)
		}
	}
}
