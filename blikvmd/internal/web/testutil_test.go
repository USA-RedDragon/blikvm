package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/helper"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/sysconf"
)

// fakeHelper stands in for the root helper: one admin account with a
// plain-text password, and settings ops that are recorded.
type fakeHelper struct {
	mu       sync.Mutex
	user     string
	pw       string
	gen      int
	ops      []string
	args     map[string]json.RawMessage
	pending  *helper.Pending
	upload   []byte
	failNext error
}

func newFakeHelper(pw string) *fakeHelper {
	return &fakeHelper{user: "admin", pw: pw, args: map[string]json.RawMessage{}}
}

func (f *fakeHelper) state() helper.AuthState {
	st := helper.AuthState{User: f.user, HasPassword: f.pw != ""}
	if st.HasPassword {
		st.Cred = fmt.Sprintf("cred-%d-%s", f.gen, f.pw)
	}
	return st
}

func (f *fakeHelper) setPassword(pw string) {
	f.mu.Lock()
	f.pw, f.gen = pw, f.gen+1
	f.mu.Unlock()
}

func (f *fakeHelper) called(op string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, o := range f.ops {
		if o == op {
			return true
		}
	}
	return false
}

func denied() error { return &helper.Error{Code: helper.CodeDenied, Msg: "wrong password"} }

func (f *fakeHelper) Call(_ context.Context, op string, args any, file *os.File, out any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, _ := json.Marshal(args)
	f.ops = append(f.ops, op)
	f.args[op] = raw
	if err := f.failNext; err != nil {
		f.failNext = nil
		return err
	}
	set := func(v any) error {
		if out == nil {
			return nil
		}
		b, _ := json.Marshal(v)
		return json.Unmarshal(b, out)
	}
	var pw helper.Password
	_ = json.Unmarshal(raw, &pw)
	switch op {
	case helper.OpAuthState:
		return set(f.state())
	case helper.OpVerify:
		var a helper.VerifyArgs
		_ = json.Unmarshal(raw, &a)
		if a.User != f.user || a.Password != f.pw || f.pw == "" {
			return denied()
		}
		return set(f.state())
	case helper.OpSetInitial:
		if f.pw != "" {
			return &helper.Error{Code: helper.CodeDenied, Msg: "a password is already set"}
		}
		var a helper.SetInitialArgs
		_ = json.Unmarshal(raw, &a)
		f.pw, f.gen = a.Password, f.gen+1
		return set(f.state())
	case helper.OpChangePassword:
		var a helper.ChangePasswordArgs
		_ = json.Unmarshal(raw, &a)
		if a.Current != f.pw {
			return denied()
		}
		f.pw, f.gen = a.New, f.gen+1
		return set(f.state())
	case helper.OpSetSSH, helper.OpAddKey, helper.OpRemoveKey, helper.OpFactoryReset:
		if pw.Current != f.pw {
			return denied()
		}
	case helper.OpUpdateInstall:
		if pw.Current != f.pw {
			return denied()
		}
		if file == nil {
			return &helper.Error{Code: helper.CodeInvalid, Msg: "no file"}
		}
		f.upload, _ = io.ReadAll(file)
	case helper.OpGet:
		return set(helper.GetResult{Settings: sysconf.Default(), Admin: f.user, Pending: f.pending})
	case helper.OpSetNetwork:
		var a helper.SetNetworkArgs
		_ = json.Unmarshal(raw, &a)
		now := time.Now()
		f.pending = &helper.Pending{Next: a.Network, Applied: now, Deadline: now.Add(time.Minute)}
		return set(f.pending)
	case helper.OpConfirmNetwork:
		f.pending = nil
	case helper.OpUpdateStatus:
		return set(helper.UpdateStatus{State: helper.UpdIdle})
	}
	return nil
}

func writeFile(p, s string) error { return os.WriteFile(p, []byte(s), 0o600) }

func bytesReader(b []byte) io.Reader { return bytes.NewReader(b) }
