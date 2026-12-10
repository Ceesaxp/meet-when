package handlers

import (
	"net/http/httptest"
	"testing"
)

func TestClientIP_shouldReturnINETCompatibleHostFromRemoteAddr(t *testing.T) {
	tests := []struct {
		name       string
		remoteAddr string
		want       string
	}{
		{"ipv4 with port", "1.2.3.4:5678", "1.2.3.4"},
		{"ipv6 with port", "[::1]:80", "::1"},
		{"bare ipv4", "1.2.3.4", "1.2.3.4"},
		{"bare ipv6", "::1", "::1"},
		{"garbage", "garbage", ""},
		{"non-ip host with port", "example.com:80", ""},
		{"empty", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/", nil)
			r.RemoteAddr = tt.remoteAddr
			r.Header.Set("X-Forwarded-For", "9.9.9.9") // must be ignored
			if got := clientIP(r); got != tt.want {
				t.Errorf("clientIP(RemoteAddr=%q) = %q, want %q", tt.remoteAddr, got, tt.want)
			}
		})
	}
}
