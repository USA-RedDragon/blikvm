package helper

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/sysconf"
)

// Passwords are checked with unix_chkpwd from linux-pam and hashed with
// busybox cryptpw. The helper never hashes or compares a password itself;
// it only puts the hash that cryptpw prints into the shadow file. busybox
// chpasswd cannot be used: it also rewrites /etc/passwd, which is on the
// read-only root.
const (
	UnixChkpwd = "/usr/sbin/unix_chkpwd" //nolint:gosec // a program path, not a credential
	Cryptpw    = "/usr/bin/cryptpw"      //nolint:gosec // a program path, not a credential
)

// MinPassword and MaxPassword bound the admin password length in bytes.
// unix_chkpwd reads at most 512 bytes (PAM_MAX_RESP_SIZE), so a longer
// password could be set but never checked.
const (
	MinPassword = 8
	MaxPassword = 256
)

var sha512Crypt = regexp.MustCompile(`^\$6\$(rounds=[0-9]+\$)?[./A-Za-z0-9]{1,16}\$[./A-Za-z0-9]{43,86}$`)

// writeFile writes a file atomically. Ownership is set only in production;
// tests run under a temporary root as an ordinary user.
func (h *Helper) writeFile(path string, data []byte, mode os.FileMode, uid, gid int) error {
	if h.paths.Root != "" {
		uid, gid = -1, -1
	}
	return sysconf.WriteFile(path, data, mode, uid, gid)
}

// errWrongPassword is returned when unix_chkpwd refuses the password.
var errWrongPassword = errors.New("wrong password")

// validUser matches the user names the image can have.
func validUser(name string) bool {
	if name == "" || len(name) > 32 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' && c != '-' {
			return false
		}
	}
	return name[0] != '-'
}

// CheckPasswordText checks a new password: MinPassword to MaxPassword bytes,
// no NUL (unix_chkpwd ends input at NUL) and no line break (cryptpw reads
// one line).
func CheckPasswordText(pw string) error {
	if len(pw) < MinPassword {
		return fmt.Errorf("the password must have at least %d characters", MinPassword)
	}
	if len(pw) > MaxPassword {
		return errors.New("the password is too long")
	}
	if strings.ContainsAny(pw, "\x00\r\n") {
		return errors.New("the password must not contain line breaks or NUL characters")
	}
	return nil
}

// backoff limits wrong passwords for all callers together with a token
// bucket: each wrong password takes a token, the bucket holds failBurst and
// gets one back every failRefill. With no token left, checks wait. It never
// locks the account: an attacker who wants to keep the owner out must
// keep guessing faster than one guess every failRefill.
type backoff struct {
	mu     sync.Mutex
	tokens float64
	at     time.Time
	now    func() time.Time
}

const (
	failBurst  = 5
	failRefill = 12 * time.Second
)

func (b *backoff) refill() {
	now := b.now()
	if b.at.IsZero() {
		b.tokens, b.at = failBurst, now
		return
	}
	b.tokens = min(failBurst, b.tokens+float64(now.Sub(b.at))/float64(failRefill))
	b.at = now
}

func (b *backoff) allow() (time.Duration, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refill()
	if b.tokens >= 1 {
		return 0, true
	}
	return time.Duration((1 - b.tokens) * float64(failRefill)), false
}

func (b *backoff) record(ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refill()
	if !ok {
		b.tokens = max(0, b.tokens-1)
	}
}

// limitedError carries the time to wait.
type limitedError struct{ wait time.Duration }

func (e limitedError) Error() string {
	return fmt.Sprintf("too many wrong passwords; try again in %d s", int(e.wait.Seconds())+1)
}

func (h *Helper) adminUser() (string, error) {
	b, err := os.ReadFile(h.paths.P(AdminUserFile))
	if err != nil {
		return "", err
	}
	u := strings.TrimSpace(string(b))
	if !validUser(u) {
		return "", fmt.Errorf("%s: invalid user name", AdminUserFile)
	}
	return u, nil
}

// shadowHash returns the password field of user in /etc/shadow.
func (h *Helper) shadowHash(user string) (string, error) {
	b, err := os.ReadFile(h.paths.P(EtcShadow))
	if err != nil {
		return "", err
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		f := strings.Split(sc.Text(), ":")
		if len(f) >= 2 && f[0] == user {
			return f[1], nil
		}
	}
	return "", fmt.Errorf("user %s is not in %s", user, EtcShadow)
}

// usableHash reports whether a shadow password field holds a crypt hash
// (not empty, "*" or a "!" lock).
func usableHash(f string) bool { return strings.HasPrefix(f, "$") && len(f) > 3 }

func credOf(hash string) string {
	s := sha256.Sum256([]byte(hash))
	return hex.EncodeToString(s[:])
}

func (h *Helper) authState() (AuthState, error) {
	u, err := h.adminUser()
	if err != nil {
		return AuthState{}, err
	}
	hash, err := h.shadowHash(u)
	if err != nil {
		return AuthState{User: u}, err
	}
	st := AuthState{User: u, HasPassword: usableHash(hash)}
	if st.HasPassword {
		st.Cred = credOf(hash)
	}
	return st, nil
}

// checkPassword runs unix_chkpwd for the admin user, with the global backoff.
func (h *Helper) checkPassword(ctx context.Context, user, pw string) error {
	admin, err := h.adminUser()
	if err != nil {
		return err
	}
	h.chkMu.Lock()
	defer h.chkMu.Unlock()
	if wait, ok := h.limit.allow(); !ok {
		return limitedError{wait}
	}
	if user != admin || len(pw) == 0 || len(pw) > MaxPassword || strings.ContainsRune(pw, 0) {
		h.limit.record(false)
		return errWrongPassword
	}
	_, err = h.os.Run(ctx, append([]byte(pw), 0), UnixChkpwd, admin, "nonull")
	if err == nil {
		h.limit.record(true)
		return nil
	}
	h.limit.record(false)
	if c := ExitCode(err); c > 0 {
		h.log.Warn("password check failed", "user", user, "unix_chkpwd_exit", c)
		return errWrongPassword
	}
	return fmt.Errorf("password check: %w", err)
}

// requirePassword checks the current admin password for a sensitive op.
func (h *Helper) requirePassword(ctx context.Context, pw string) error {
	u, err := h.adminUser()
	if err != nil {
		return err
	}
	return h.checkPassword(ctx, u, pw)
}

func (h *Helper) setPassword(ctx context.Context, pw string) error {
	if err := CheckPasswordText(pw); err != nil {
		return invalid(err)
	}
	u, err := h.adminUser()
	if err != nil {
		return err
	}
	out, err := h.os.Run(ctx, []byte(pw), Cryptpw, "-m", "sha512")
	if err != nil {
		return errors.New("cryptpw failed")
	}
	hash := strings.TrimSpace(string(out))
	if !sha512Crypt.MatchString(hash) {
		return errors.New("cryptpw printed something that is not a SHA-512 crypt hash")
	}
	if err := h.setShadowHash(u, hash); err != nil {
		return err
	}
	return h.writeSudoers()
}

// setShadowHash puts hash into the password field of user in the shadow
// file and sets the last-change day, keeping every other line as it is.
func (h *Helper) setShadowHash(user, hash string) error {
	target := h.paths.P(ShadowFile)
	b, err := os.ReadFile(target)
	if err != nil {
		return err
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	found := false
	for i, l := range lines {
		f := strings.Split(l, ":")
		if len(f) == 9 && f[0] == user {
			f[1] = hash
			f[2] = strconv.FormatInt(h.now().Unix()/86400, 10)
			lines[i] = strings.Join(f, ":")
			found = true
		}
	}
	if !found {
		return fmt.Errorf("user %s is not in %s", user, ShadowFile)
	}
	return h.writeFile(target, []byte(strings.Join(lines, "\n")+"\n"), 0o640, 0, lookupGroup(h.paths.P(EtcGroup), "shadow"))
}

// writeSudoers allows sudo without a password only while the admin
// password is locked, so that the box stays manageable before setup.
func (h *Helper) writeSudoers() error {
	st, err := h.authState()
	if err != nil {
		return err
	}
	p := h.paths.P(RunNoPasswd)
	if st.HasPassword {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(h.paths.P(RunDir), 0o755); err != nil {
		return err
	}
	if err := os.Mkdir(h.paths.P(RunSudoersDir), 0o750); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return h.writeFile(p, []byte(st.User+" ALL=(ALL:ALL) NOPASSWD: ALL\n"), 0o440, -1, -1)
}

// EnsureShadow makes sure /data/system/shadow exists and has an entry for
// every account in /etc/passwd, taking missing entries from the image's
// shadow file. It parses fields only.
func (h *Helper) EnsureShadow() error {
	img, err := os.ReadFile(h.paths.P(ShadowImage))
	if err != nil {
		return err
	}
	target := h.paths.P(ShadowFile)
	cur, err := os.ReadFile(target)
	if errors.Is(err, os.ErrNotExist) {
		cur, err = nil, nil
	}
	if err != nil {
		return err
	}
	passwd, err := os.ReadFile(h.paths.P(EtcPasswd))
	if err != nil {
		return err
	}
	have := map[string]bool{}
	var out bytes.Buffer
	for _, l := range strings.Split(string(cur), "\n") {
		f := strings.Split(l, ":")
		if len(f) != 9 || !validUser(f[0]) && f[0] != "root" {
			continue
		}
		if have[f[0]] {
			continue
		}
		have[f[0]] = true
		out.WriteString(l + "\n")
	}
	fromImage := map[string]string{}
	for _, l := range strings.Split(string(img), "\n") {
		if f := strings.Split(l, ":"); len(f) == 9 {
			fromImage[f[0]] = l
		}
	}
	added := 0
	for _, l := range strings.Split(string(passwd), "\n") {
		name, _, _ := strings.Cut(l, ":")
		if name == "" || have[name] {
			continue
		}
		if il, ok := fromImage[name]; ok {
			out.WriteString(il + "\n")
			have[name] = true
			added++
		}
	}
	if cur != nil && added == 0 && bytes.Equal(out.Bytes(), cur) {
		return nil
	}
	gid := lookupGroup(h.paths.P(EtcGroup), "shadow")
	h.log.Info("shadow file updated", "path", ShadowFile, "entries_from_image", added)
	return h.writeFile(target, out.Bytes(), 0o640, 0, gid)
}

func lookupGroup(path, name string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return -1
	}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Split(l, ":")
		if len(f) >= 3 && f[0] == name {
			if g, err := strconv.Atoi(f[2]); err == nil {
				return g
			}
		}
	}
	return -1
}
