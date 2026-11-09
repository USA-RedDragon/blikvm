package web

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	stdnet "net"
	"net/http"
	"net/http/cookiejar"
	"path/filepath"
	"testing"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/helper"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/tlscert"
)

func TestSettingsNeedLoginAndCSRF(t *testing.T) {
	e := newEnv(t, true)
	if resp, _ := e.do(t, "GET", "/api/settings", "", nil, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no login: %d", resp.StatusCode)
	}
	csrf := e.login(t)
	for _, p := range []string{"/api/settings/region", "/api/settings/ssh", "/api/settings/device", "/api/settings/advanced", "/api/settings/wifi"} {
		if resp, _ := e.do(t, "PUT", p, "", map[string]any{}, nil); resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s without CSRF: %d", p, resp.StatusCode)
		}
	}
	for _, p := range []string{"/api/system/reboot", "/api/system/factory-reset", "/api/settings/ssh/keys", "/api/settings/password"} {
		if resp, _ := e.do(t, "POST", p, csrf, map[string]any{}, map[string]string{"Origin": "https://evil.example"}); resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s cross-origin: %d", p, resp.StatusCode)
		}
	}
	resp, m := e.do(t, "GET", "/api/settings", "", nil, nil)
	regions, ok := m["regions"].([]any)
	if resp.StatusCode != http.StatusOK || m["admin_user"] != "admin" || !ok || len(regions) != 250 {
		t.Fatalf("%d %v", resp.StatusCode, m)
	}
	if resp, _ := e.do(t, "PUT", "/api/settings/region", csrf, map[string]any{"region": "DE", "x": 1}, nil); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown field: %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "PUT", "/api/settings/region", csrf, map[string]any{"region": "DE"}, nil); resp.StatusCode != http.StatusOK || string(e.h.args[helper.OpSetRegion]) != `{"region":"DE"}` {
		t.Errorf("region: %d %s", resp.StatusCode, e.h.args[helper.OpSetRegion])
	}
	if resp, _ := e.do(t, "PUT", "/api/settings/advanced", csrf, map[string]any{"advanced": map[string]any{"https_port": 8443}}, nil); resp.StatusCode != http.StatusOK ||
		string(e.h.args[helper.OpSetAdvanced]) != `{"advanced":{"https_port":8443}}` {
		t.Errorf("advanced: %d %s", resp.StatusCode, e.h.args[helper.OpSetAdvanced])
	}
	if resp, _ := e.do(t, "PUT", "/api/settings/advanced", csrf, map[string]any{"advanced": map[string]any{"https_prot": 8443}}, nil); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("advanced with an unknown field: %d", resp.StatusCode)
	}
	e.h.failNext = &helper.Error{Code: helper.CodeInvalid, Msg: "unknown region"}
	if resp, m := e.do(t, "PUT", "/api/settings/region", csrf, map[string]any{"region": "ZZ"}, nil); resp.StatusCode != http.StatusBadRequest || m["error"] != "unknown region" {
		t.Errorf("helper error: %d %v", resp.StatusCode, m)
	}
	e.h.failNext = &helper.Error{Code: helper.CodeLimited, Msg: "slow down", Retry: 7}
	if resp, _ := e.do(t, "PUT", "/api/settings/region", csrf, map[string]any{"region": "DE"}, nil); resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "7" {
		t.Errorf("limited: %d %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
}

func TestSensitiveNeedsPassword(t *testing.T) {
	e := newEnv(t, true)
	csrf := e.login(t)
	if resp, _ := e.do(t, "PUT", "/api/settings/ssh", csrf, map[string]any{"ssh": map[string]any{"password_login": true}, "current_password": "nope"}, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong password: %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "PUT", "/api/settings/ssh", csrf, map[string]any{"ssh": map[string]any{"password_login": true}, "current_password": "hunter22"}, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("right password: %d", resp.StatusCode)
	}
	for i := 0; i < 3; i++ {
		e.do(t, "POST", "/api/settings/ssh/keys", csrf, map[string]any{"key": "x", "current_password": "nope"}, nil)
	}
	if resp, _ := e.do(t, "POST", "/api/settings/ssh/keys", csrf, map[string]any{"key": "x", "current_password": "hunter22"}, nil); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("wrong current passwords are not rate limited: %d", resp.StatusCode)
	}
}

func TestPasswordChange(t *testing.T) {
	e := newEnv(t, true)
	csrf := e.login(t)
	body := map[string]any{"current_password": "hunter22", "new_password": "a new password", "confirm": "a new passwordX"}
	if resp, _ := e.do(t, "POST", "/api/settings/password", csrf, body, nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("mismatch: %d", resp.StatusCode)
	}
	body["confirm"] = "a new password"
	resp, m := e.do(t, "POST", "/api/settings/password", csrf, body, nil)
	if resp.StatusCode != http.StatusOK || m["csrf"] == "" || m["csrf"] == csrf {
		t.Fatalf("change: %d %v", resp.StatusCode, m)
	}
	if e.h.pw != "a new password" {
		t.Fatal("not changed")
	}
	if resp, _ := e.do(t, "GET", "/api/status", "", nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("the session that changed the password was logged out: %d", resp.StatusCode)
	}
}

func TestNetworkConfirmNeedsNewConnection(t *testing.T) {
	e := newEnv(t, true)
	csrf := e.login(t)
	if resp, _ := e.do(t, "PUT", "/api/settings/network", csrf, map[string]any{"network": map[string]any{"mode": "dhcp"}}, nil); resp.StatusCode != http.StatusOK {
		t.Fatal(resp.StatusCode)
	}
	e.c.CloseIdleConnections()
	time.Sleep(5 * time.Millisecond)
	if resp, _ := e.do(t, "POST", "/api/settings/network/confirm", csrf, map[string]any{}, nil); resp.StatusCode != http.StatusConflict {
		t.Fatalf("confirm over loopback: %d", resp.StatusCode)
	}
	e.h.pending = nil
	e.s.confirmAddr = func(ip stdnet.IP) bool { return ip.IsLoopback() }
	net := map[string]any{"network": map[string]any{"mode": "static", "address": "10.0.0.5", "prefix": 24}, "timeout": 60}
	if resp, m := e.do(t, "PUT", "/api/settings/network", csrf, net, nil); resp.StatusCode != http.StatusOK || m["deadline"] == nil {
		t.Fatalf("set: %d %v", resp.StatusCode, m)
	}
	if resp, _ := e.do(t, "POST", "/api/settings/network/confirm", csrf, map[string]any{}, nil); resp.StatusCode != http.StatusConflict {
		t.Fatalf("confirm on the old connection: %d", resp.StatusCode)
	}
	time.Sleep(5 * time.Millisecond)
	e.c.CloseIdleConnections()
	if resp, _ := e.do(t, "POST", "/api/settings/network/confirm", csrf, map[string]any{}, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("confirm on a new connection: %d", resp.StatusCode)
	}
	if e.h.pending != nil {
		t.Fatal("still pending")
	}
	if resp, _ := e.do(t, "POST", "/api/settings/network/confirm", csrf, map[string]any{}, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("confirm with nothing pending: %d", resp.StatusCode)
	}
}

func TestUpdateUpload(t *testing.T) {
	e := newEnv(t, true)
	csrf := e.login(t)
	put := func(pw string, body []byte) int {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, e.srv.URL+"/api/system/update", bytesReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-CSRF-Token", csrf)
		if pw != "" {
			req.Header.Set("X-Current-Password", base64.StdEncoding.EncodeToString([]byte(pw)))
		}
		resp, err := e.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := put("", []byte("tar")); c != 400 {
		t.Errorf("no password: %d", c)
	}
	if c := put("wrong", []byte("tar")); c != 403 {
		t.Errorf("wrong password: %d", c)
	}
	if c := put("hunter22", []byte("bundle bytes")); c != 202 {
		t.Fatalf("upload: %d", c)
	}
	if string(e.h.upload) != "bundle bytes" {
		t.Fatalf("helper got %q", e.h.upload)
	}
	if m, _ := filepath.Glob(filepath.Join(e.s.d.DataDir, "update", "*")); len(m) != 0 {
		t.Errorf("staging file kept: %v", m)
	}
}

func TestTLSUpload(t *testing.T) {
	e := newEnv(t, true)
	store, _, err := tlscert.Open("", "", t.TempDir(), "kvm", nil)
	if err != nil {
		t.Fatal(err)
	}
	e.s.d.TLS = store
	csrf := e.login(t)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: "kvm"}, DNSNames: []string{"kvm"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(90 * 24 * time.Hour)}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	kb, _ := x509.MarshalPKCS8PrivateKey(key)
	cert := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}))
	if resp, _ := e.do(t, "PUT", "/api/settings/tls", csrf, map[string]any{"cert": "junk", "key": keyPEM, "current_password": "hunter22"}, nil); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("junk: %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "PUT", "/api/settings/tls", csrf, map[string]any{"cert": cert, "key": keyPEM, "current_password": "x"}, nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("wrong password: %d", resp.StatusCode)
	}
	resp, m := e.do(t, "PUT", "/api/settings/tls", csrf, map[string]any{"cert": cert, "key": keyPEM, "current_password": "hunter22"}, nil)
	if resp.StatusCode != http.StatusOK || m["source"] != "custom" || store.Info().Source != "custom" {
		t.Fatalf("%d %v", resp.StatusCode, m)
	}
	resp, m = e.do(t, "POST", "/api/settings/tls/reset", csrf, map[string]any{"current_password": "hunter22"}, nil)
	if resp.StatusCode != http.StatusOK || m["source"] != "self-signed" {
		t.Fatalf("%d %v", resp.StatusCode, m)
	}
}

func TestFactoryResetAndPower(t *testing.T) {
	e := newEnv(t, true)
	csrf := e.login(t)
	if resp, _ := e.do(t, "POST", "/api/system/factory-reset", csrf, map[string]any{"confirm": "RESET", "current_password": "bad"}, nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("wrong password: %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "POST", "/api/system/factory-reset", csrf, map[string]any{"confirm": "RESET", "current_password": "hunter22"}, nil); resp.StatusCode != http.StatusOK {
		t.Errorf("reset: %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "POST", "/api/system/reboot", csrf, map[string]any{"confirm": true}, nil); resp.StatusCode != http.StatusOK || !e.h.called(helper.OpReboot) {
		t.Errorf("reboot: %d", resp.StatusCode)
	}
	var a helper.ConfirmArgs
	_ = json.Unmarshal(e.h.args[helper.OpReboot], &a)
	if !a.Confirm {
		t.Error("confirm not passed")
	}
}

func TestHelperDown(t *testing.T) {
	e := newEnv(t, true)
	e.s.d.Helper = nil
	e.s.forgetAuth()
	jar, _ := cookiejar.New(nil)
	e.c.Jar = jar
	if resp, _ := e.do(t, "POST", "/api/login", "", map[string]string{"user": "admin", "password": "hunter22"}, nil); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("login without helper: %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "GET", "/", "", nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("UI without helper: %d", resp.StatusCode)
	}
}
