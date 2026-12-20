package net

import (
	"net/netip"
	"testing"
)

func TestIPAddressFromAddr(t *testing.T) {
	for _, tt := range []struct {
		in   string
		want Address
	}{
		{"192.0.2.1", IPAddress([]byte{192, 0, 2, 1})},
		{"2001:db8::1", IPAddress([]byte{0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1})},
		{"::ffff:192.0.2.1", IPAddress([]byte{192, 0, 2, 1})},
	} {
		got := IPAddressFromAddr(netip.MustParseAddr(tt.in))
		if got != tt.want || got.Family() != tt.want.Family() {
			t.Errorf("IPAddressFromAddr(%q) = %v (%v), want %v (%v)", tt.in, got, got.Family(), tt.want, tt.want.Family())
		}
	}
	if IPAddressFromAddr(netip.Addr{}) != nil {
		t.Error("IPAddressFromAddr(invalid) is not nil")
	}
}

func TestAddrFromAddress(t *testing.T) {
	for _, tt := range []struct {
		in   Address
		want string
	}{
		{IPAddress([]byte{192, 0, 2, 1}), "192.0.2.1"},
		{IPAddress([]byte{0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}), "2001:db8::1"},
	} {
		got, ok := AddrFromAddress(tt.in)
		if !ok || got.String() != tt.want {
			t.Errorf("AddrFromAddress(%v) = %v, %v, want %q", tt.in, got, ok, tt.want)
		}
	}
	if _, ok := AddrFromAddress(DomainAddress("example.com")); ok {
		t.Error("AddrFromAddress(domain) reported ok")
	}
}
