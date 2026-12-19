//go:build !linux

package xdp

import "errors"

// ErrUnsupported is returned by Attach on platforms without Linux XDP.
var ErrUnsupported = errors.New("xdp: eBPF/XDP is supported on Linux only")

// Attach always fails on non-Linux platforms. The rest of Bray-Core stays
// fully functional; the xdp config block is simply a no-op there.
func Attach(c *Config) (Handle, error) {
	return nil, ErrUnsupported
}
