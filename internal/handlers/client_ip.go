package handlers

import (
	"net"
	"net/http"
)

// clientIP returns the request's peer IP in a form a Postgres INET column
// accepts: the host part of r.RemoteAddr, or "" (stored as NULL) when it is
// not an IP. Proxy headers such as X-Forwarded-For are deliberately ignored
// because they are client-controlled.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if net.ParseIP(host) == nil {
		return ""
	}
	return host
}
