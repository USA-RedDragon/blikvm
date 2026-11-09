package helper

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// BlikvmSlot is the A/B slot tool.
const BlikvmSlot = "/usr/sbin/blikvm-slot"

// bundleFiles are the files of an update bundle and their size limits.
var bundleFiles = map[string]int64{ //nolint:gochecknoglobals // read-only lookup table
	"root.sqfs":  512 << 20,
	"Image":      64 << 20,
	"board.dtb":  1 << 20,
	"SHA256SUMS": 4 << 10,
}

func (h *Helper) updateStatus() UpdateStatus {
	h.updMu.Lock()
	defer h.updMu.Unlock()
	return h.update
}

func (h *Helper) setUpdate(state, msg, log string) {
	h.updMu.Lock()
	h.update.State, h.update.Message = state, msg
	if log != "" {
		h.update.Log = log
	}
	h.updMu.Unlock()
	if state == UpdFailed {
		h.log.Error("update failed", "msg", msg)
	} else {
		h.log.Info("update", "state", state, "msg", msg)
	}
}

func (h *Helper) startUpdate(ctx context.Context, a Password, file *os.File) error {
	if file == nil {
		return invalidf("no update file was passed")
	}
	if err := h.requirePassword(ctx, a.Current); err != nil {
		file.Close()
		return err
	}
	fi, err := file.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		file.Close()
		return invalidf("the update must be a regular file")
	}
	h.updMu.Lock()
	switch h.update.State {
	case UpdExtracting, UpdInstalling, UpdRebooting:
		h.updMu.Unlock()
		file.Close()
		return busyf("an update is already running")
	}
	h.update = UpdateStatus{State: UpdExtracting, Message: "checking the bundle", Started: h.now()}
	h.updMu.Unlock()
	h.log.Warn("update upload received; installing into the spare slot", "bytes", fi.Size())
	go h.runUpdate(context.WithoutCancel(ctx), file)
	return nil
}

// runUpdate installs the bundle in file and reboots. ctx must not end with
// the request that started the update.
func (h *Helper) runUpdate(ctx context.Context, file *os.File) {
	defer file.Close()
	dir := h.paths.P(UpdateDir)
	if err := ExtractBundle(file, dir, h.freeBytes); err != nil {
		os.RemoveAll(dir)
		h.setUpdate(UpdFailed, err.Error(), "")
		return
	}
	h.setUpdate(UpdInstalling, "writing the spare slot", "")
	out, err := h.os.Run(ctx, nil, BlikvmSlot, "install", dir)
	os.RemoveAll(dir)
	if err != nil {
		h.setUpdate(UpdFailed, "blikvm-slot install failed", tail(string(out)+"\n"+err.Error(), 4000))
		return
	}
	h.setUpdate(UpdRebooting, "installed; rebooting into the new slot", tail(string(out), 4000))
	time.Sleep(2 * time.Second)
	if _, err := h.os.Run(ctx, nil, "/sbin/reboot"); err != nil {
		h.setUpdate(UpdFailed, "installed, but the reboot failed: "+err.Error(), "")
	}
}

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

func (h *Helper) freeBytes() int64 {
	if h.freeBytesFn != nil {
		return h.freeBytesFn()
	}
	var st unix.Statfs_t
	if err := unix.Statfs(h.paths.P(DataDir), &st); err != nil {
		return -1
	}
	if st.Bsize <= 0 {
		return -1
	}
	if st.Bavail > uint64(math.MaxInt64/st.Bsize) { //nolint:gosec // Bsize > 0, so the quotient is positive
		return math.MaxInt64
	}
	return int64(st.Bavail) * st.Bsize //nolint:gosec // Bavail*Bsize fits in int64, checked above
}

var sumLine = regexp.MustCompile(`^([0-9a-f]{64})  \*?(root\.sqfs|Image|board\.dtb)$`)

// ExtractBundle reads an update tar from r into dir (which it creates new,
// root only), accepting exactly root.sqfs, Image, board.dtb and SHA256SUMS
// as regular files within their size limits, and checks the checksums and
// the file magic numbers. free returns the free bytes on the target, or -1.
func ExtractBundle(r io.Reader, dir string, free func() int64) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	tr := tar.NewReader(bufio.NewReaderSize(r, 1<<20))
	sums := map[string]string{}
	heads := map[string][]byte{}
	for {
		hd, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("not a valid tar file: %w", err)
		}
		name := strings.TrimPrefix(hd.Name, "./")
		if hd.Typeflag == tar.TypeDir && (name == "" || name == ".") {
			continue
		}
		if err := checkEntry(hd, name, free); err != nil {
			return err
		}
		if _, dup := heads[name]; dup {
			return fmt.Errorf("%s appears twice", name)
		}
		head, sum, err := extractEntry(tr, filepath.Join(dir, name), hd.Size)
		if err != nil {
			return fmt.Errorf("writing %s: %w", name, err)
		}
		heads[name] = head
		sums[name] = sum
	}
	for name := range bundleFiles {
		if _, ok := heads[name]; !ok {
			return fmt.Errorf("the bundle has no %s", name)
		}
	}
	sumsText, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS"))
	if err != nil {
		return err
	}
	if err := checkSums(sumsText, sums); err != nil {
		return err
	}
	return checkMagic(heads)
}

// checkEntry checks the name, type and size of one bundle entry.
func checkEntry(hd *tar.Header, name string, free func() int64) error {
	limit, ok := bundleFiles[name]
	if !ok {
		return fmt.Errorf("unexpected entry %q in the bundle; it must hold only root.sqfs, Image, board.dtb and SHA256SUMS", hd.Name)
	}
	if hd.Typeflag != tar.TypeReg {
		return fmt.Errorf("%s is not a regular file", name)
	}
	if hd.Size < 0 || hd.Size > limit {
		return fmt.Errorf("%s is %d bytes, more than the %d allowed", name, hd.Size, limit)
	}
	if f := free(); f >= 0 && hd.Size+16<<20 > f {
		return fmt.Errorf("not enough free space on /data for %s", name)
	}
	return nil
}

// extractEntry writes size bytes from r to a new file at path and returns
// the first bytes and the SHA-256 of the content.
func extractEntry(r io.Reader, path string, size int64) (head []byte, sum string, err error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, "", err
	}
	hash := sha256.New()
	hb := &limitedBuf{n: 64}
	n, err := io.Copy(io.MultiWriter(f, hash, hb), io.LimitReader(r, size))
	if err == nil && n != size {
		err = io.ErrUnexpectedEOF
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, "", err
	}
	return hb.b, hex.EncodeToString(hash.Sum(nil)), nil
}

// checkSums checks the SHA256SUMS text against the checksums of the files.
func checkSums(sumsText []byte, sums map[string]string) error {
	want := map[string]string{}
	for _, l := range strings.Split(strings.TrimRight(string(sumsText), "\n"), "\n") {
		m := sumLine.FindStringSubmatch(strings.TrimRight(l, "\r"))
		if m == nil {
			return fmt.Errorf("SHA256SUMS has an unexpected line %q", l)
		}
		if _, dup := want[m[2]]; dup {
			return fmt.Errorf("SHA256SUMS lists %s twice", m[2])
		}
		want[m[2]] = m[1]
	}
	for _, name := range []string{"root.sqfs", "Image", "board.dtb"} {
		if want[name] == "" {
			return fmt.Errorf("SHA256SUMS does not list %s", name)
		}
		if want[name] != sums[name] {
			return fmt.Errorf("checksum mismatch for %s", name)
		}
	}
	return nil
}

// checkMagic checks the magic numbers at the start of the files.
func checkMagic(heads map[string][]byte) error {
	if !bytes.HasPrefix(heads["root.sqfs"], []byte("hsqs")) {
		return errors.New("root.sqfs is not a squashfs image")
	}
	if img := heads["Image"]; len(img) < 60 || string(img[56:60]) != "ARM\x64" {
		return errors.New("the kernel Image is not an arm64 Linux kernel")
	}
	if dtb := heads["board.dtb"]; len(dtb) < 4 || binary.BigEndian.Uint32(dtb) != 0xd00dfeed {
		return errors.New("board.dtb is not a device tree blob")
	}
	return nil
}

type limitedBuf struct {
	b []byte
	n int
}

func (l *limitedBuf) Write(p []byte) (int, error) {
	if room := l.n - len(l.b); room > 0 {
		l.b = append(l.b, p[:min(room, len(p))]...)
	}
	return len(p), nil
}
