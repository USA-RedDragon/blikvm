package web

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRedirect(t *testing.T) {
	fallback := func() string { return "192.0.2.7" }
	cases := []struct {
		port, host, target, want string
	}{
		{"443", "kvm.example", "/", "https://kvm.example/"},
		{"443", "kvm.example:80", "/api/status?x=1&y=2", "https://kvm.example/api/status?x=1&y=2"},
		{"8443", "192.0.2.10", "/a%20b", "https://192.0.2.10:8443/a%20b"},
		{"443", "[fe80::1]:80", "/", "https://[fe80::1]/"},
		{"8443", "[fe80::1]", "/", "https://[fe80::1]:8443/"},
		{"443", "", "/x", "https://192.0.2.7/x"},
		{"443", "evil.example/path", "/", "https://192.0.2.7/"},
		{"443", "user@evil.example", "/", "https://192.0.2.7/"},
		{"443", "javascript:alert(1)", "/", "https://192.0.2.7/"},
		{"443", "kvm.example", "//evil.example/x", "https://kvm.example//evil.example/x"},
	}
	for _, c := range cases {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://placeholder"+c.target, nil)
		req.Host = c.host
		rec := httptest.NewRecorder()
		Redirect(c.port, fallback).ServeHTTP(rec, req)
		if rec.Code != http.StatusPermanentRedirect || rec.Header().Get("Location") != c.want {
			t.Errorf("host %q path %q: %d %q, want %q", c.host, c.target, rec.Code, rec.Header().Get("Location"), c.want)
		}
		if rec.Body.Len() != 0 {
			t.Errorf("host %q: body %q", c.host, rec.Body.String())
		}
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://x/api/login", nil)
	req.Host = "bad host"
	rec := httptest.NewRecorder()
	Redirect("443", func() string { return "" }).ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("no usable host: %d", rec.Code)
	}
}
