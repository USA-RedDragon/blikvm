package web

import (
	"net"
	"net/http"
	"strings"
)

// Redirect answers every plain HTTP request with a 308 to the same path on
// HTTPS. It serves nothing else. httpsPort is the HTTPS port; 443 is left
// out of the URL. fallbackHost names the box when the request's Host
// header is missing or not a plain host name or IP address.
func Redirect(httpsPort string, fallbackHost func() string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := redirectHost(r.Host)
		if host == "" && fallbackHost != nil {
			host = redirectHost(fallbackHost())
		}
		if host == "" {
			http.Error(w, "use https", http.StatusBadRequest)
			return
		}
		if httpsPort != "" && httpsPort != "443" {
			host = net.JoinHostPort(strings.Trim(host, "[]"), httpsPort)
		}
		path := r.URL.EscapedPath()
		if !strings.HasPrefix(path, "/") {
			path = "/"
		}
		target := "https://" + host + path
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		w.Header().Set("Location", target)
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusPermanentRedirect)
	})
}

// redirectHost returns the host part of hostport if it is an IP address or
// a DNS name, with IPv6 in brackets, and "" otherwise.
func redirectHost(hostport string) string {
	host := hostport
	if h, port, err := net.SplitHostPort(hostport); err == nil {
		if port == "" || strings.Trim(port, "0123456789") != "" {
			return ""
		}
		host = h
	}
	host = strings.Trim(host, "[]")
	if ip := net.ParseIP(host); ip != nil {
		if ip.To4() == nil {
			return "[" + ip.String() + "]"
		}
		return ip.String()
	}
	if host == "" || len(host) > 253 || strings.HasPrefix(host, ".") || strings.HasPrefix(host, "-") {
		return ""
	}
	for _, c := range host {
		if !isHostChar(c) {
			return ""
		}
	}
	return host
}

func isHostChar(c rune) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-'
}
