// Package netguard protects the HTTP endpoints: local ones without a login, and hosted ones behind
// Identity-Aware Proxy.
package netguard

import (
	"net"
	"net/http"
	"strings"
)

// IsLoopback reports whether a listen address accepts connections from this machine only.
func IsLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	return err == nil && isLoopbackHost(host)
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// Protect rejects cross-origin browser writes. On a loopback address it also rejects foreign Host
// headers, so a web page cannot reach the server through DNS rebinding.
func Protect(addr string, next http.Handler) http.Handler {
	h := http.NewCrossOriginProtection().Handler(next)
	if !IsLoopback(addr) {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if hostOnly, _, err := net.SplitHostPort(host); err == nil {
			host = hostOnly
		}
		if !isLoopbackHost(host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}
