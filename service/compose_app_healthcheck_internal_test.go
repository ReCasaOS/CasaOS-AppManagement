package service

import "testing"

func TestHealthCheckURL(t *testing.T) {
	for _, tc := range []struct{ name, hostname, index, want string }{
		{"IPv4", "192.168.1.5", "/", "http://192.168.1.5:8080/"},
		{"name", "nas.local", "/admin", "http://nas.local:8080/admin"},
		{"bare IPv6", "fd00::5", "/", "http://[fd00::5]:8080/"},
		{"loopback IPv6", "::1", "ui", "http://[::1]:8080/ui"},
		{"bracketed IPv6", "[fd00::5]", "/", "http://[fd00::5]:8080/"},
		{"link-local zone", "fe80::1%eth0", "/", "http://[fe80::1%25eth0]:8080/"},
		{"encoded zone", "[fe80::1%25eth0]", "/", "http://[fe80::1%25eth0]:8080/"},
		{"zone named 25", "fe80::1%25", "/", "http://[fe80::1%2525]:8080/"},
		{"escaped name", "caf%C3%A9.local", "/", "http://caf%C3%A9.local:8080/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := healthCheckURL("http", tc.hostname, "8080", tc.index); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
