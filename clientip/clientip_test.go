package clientip

import (
	"net/http/httptest"
	"testing"
)

func TestFrom(t *testing.T) {
	tests := []struct {
		name, remote, realIP, want string
	}{
		{"nginx on the same host", "127.0.0.1:50000", "1.2.3.4", "1.2.3.4"},
		{"nginx on the same host, IPv6", "[::1]:50000", "2001:db8::1", "2001:db8::1"},
		{"gateway in the VPC", "10.140.0.5:50000", "1.2.3.4", "1.2.3.4"},
		{"nginx in docker", "172.18.0.2:50000", "1.2.3.4", "1.2.3.4"},
		{"192.168 network", "192.168.1.10:50000", "1.2.3.4", "1.2.3.4"},
		{"header is trimmed", "127.0.0.1:50000", " 1.2.3.4 ", "1.2.3.4"},
		{"mapped IPv4 header", "127.0.0.1:50000", "::ffff:1.2.3.4", "1.2.3.4"},
		{"mapped IPv4 peer", "[::ffff:127.0.0.1]:50000", "1.2.3.4", "1.2.3.4"},

		{"trusted peer without header", "127.0.0.1:50000", "", ""},
		{"trusted peer with a list", "127.0.0.1:50000", "1.2.3.4, 5.6.7.8", ""},
		{"trusted peer with garbage", "10.0.0.1:50000", "evil", ""},

		{"public peer forging header", "203.0.113.9:50000", "1.2.3.4", "203.0.113.9"},
		{"public peer without header", "203.0.113.9:50000", "", "203.0.113.9"},
		{"public IPv6 peer", "[2001:db8::9]:443", "1.2.3.4", "2001:db8::9"},
		{"100.64 is not private", "100.64.0.1:50000", "1.2.3.4", "100.64.0.1"},
		{"172.32 is not private", "172.32.0.1:50000", "1.2.3.4", "172.32.0.1"},

		{"peer without port", "203.0.113.9", "", "203.0.113.9"},
		{"peer not an IP", "@", "1.2.3.4", ""},
		{"no peer", "", "1.2.3.4", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/", nil)
			r.RemoteAddr = tt.remote
			if tt.realIP != "" {
				r.Header.Set(Header, tt.realIP)
			}
			if got := From(r); got != tt.want {
				t.Errorf("From(remote=%q, X-Real-IP=%q) = %q, want %q", tt.remote, tt.realIP, got, tt.want)
			}
		})
	}
}

func TestResolver(t *testing.T) {
	res, err := New("10.140.0.5", "192.168.0.0/24", "::ffff:10.0.0.9")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		remote, want string
	}{
		{"10.140.0.5:1", "1.2.3.4"},
		{"192.168.0.77:1", "1.2.3.4"},
		{"10.0.0.9:1", "1.2.3.4"},
		{"10.140.0.6:1", "10.140.0.6"}, // another VM in the VPC
		{"127.0.0.1:1", "127.0.0.1"},   // loopback is not in the list
	}
	for _, tt := range tests {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = tt.remote
		r.Header.Set(Header, "1.2.3.4")
		if got := res.From(r); got != tt.want {
			t.Errorf("remote %s: got %q, want %q", tt.remote, got, tt.want)
		}
	}

	if _, err := New("not-an-ip"); err == nil {
		t.Error("New(not-an-ip) should fail")
	}
}
