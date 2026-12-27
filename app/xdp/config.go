// Package xdp implements Bray-Core's optional Linux-only eBPF/XDP kernel
// defense layer: packets to protected listening ports are filtered in the
// NIC driver before they reach the kernel network stack.
package xdp

import (
	"fmt"
	"io"
	"net/netip"
	"strings"
)

// SynRateLimit is a per-source-IP, per-destination-port token bucket for new
// TCP connections. Ports filters which destination ports it applies to.
type SynRateLimit struct {
	PerSecond uint32 `json:"perSecond"`
	Burst     uint32 `json:"burst"`
	// Ports limits the bucket to these destination ports. Empty means all
	// allowedPorts (the historical behaviour).
	Ports []uint16 `json:"ports,omitempty"`
}

// Config is the top-level "xdp" block of the JSON configuration. It is
// intentionally not part of Xray's protobuf config: it only extends the JSON
// loader and is ignored by stock Xray.
type Config struct {
	// Enabled turns the XDP program on. Default false: nothing is attached.
	Enabled bool `json:"enabled"`
	// Interfaces is the list of NIC names to attach to, e.g. ["eth0"].
	Interfaces []string `json:"interfaces"`
	// AllowedPorts is the set of destination ports the filter protects.
	// When omitted (nil), main fills it from inbounds[].port.
	AllowedPorts []uint16 `json:"allowedPorts"`
	// UDPPorts lists protected ports that may also receive UDP (e.g. QUIC).
	// Any other UDP packet to an allowed port is dropped when UDPFilter is on.
	UDPPorts []uint16 `json:"udpPorts"`
	// SynRateLimit enables the per-source-IP SYN token bucket when non-nil.
	// When Ports is empty, it applies to every allowedPort.
	SynRateLimit *SynRateLimit `json:"synRateLimit"`
	// DropInvalidTCPFlags drops NULL/Xmas/SYN+FIN/SYN+RST/FIN+RST packets.
	// It defaults to true and can be turned off with an explicit false.
	DropInvalidTCPFlags *bool `json:"dropInvalidTCPFlags"`
	// UDPFilter drops UDP to a protected port unless that port is in UDPPorts.
	// It defaults to true.
	UDPFilter *bool `json:"udpFilter"`
	// ExemptCIDRs are source address ranges that always pass.
	ExemptCIDRs []string `json:"exemptCIDRs"`
	// StatsInterval is the interval in seconds for logging XDP counters.
	// Defaults to 10 when zero.
	StatsInterval int `json:"statsInterval"`
	// Strict makes an attach failure abort startup instead of logging a
	// warning and continuing without the kernel filter.
	Strict bool `json:"strict"`
}

// StatsSnapshot is a host-order sum of the per-CPU XDP counters.
type StatsSnapshot struct {
	Total            uint64
	DropInvalidFlags uint64
	DropSYNRate      uint64
	DropUDP          uint64
	ProtectedHits    uint64
}

// Handle is a live XDP attachment. Close detaches the programs.
type Handle interface {
	io.Closer
	Stats() (StatsSnapshot, error)
}

// DropInvalidTCPFlagsEnabled reports whether the invalid-flags filter is on
// (the default when the field is omitted).
func (c *Config) DropInvalidTCPFlagsEnabled() bool {
	return c.DropInvalidTCPFlags == nil || *c.DropInvalidTCPFlags
}

// UDPFilterEnabled reports whether the UDP filter is on (the default when
// the field is omitted).
func (c *Config) UDPFilterEnabled() bool {
	return c.UDPFilter == nil || *c.UDPFilter
}

// Normalized returns a copy with zero-value defaults filled in.
func (c *Config) Normalized() *Config {
	n := *c
	if n.StatsInterval <= 0 {
		n.StatsInterval = 10
	}
	if n.SynRateLimit != nil {
		r := *n.SynRateLimit
		if r.Burst == 0 && r.PerSecond > 0 {
			r.Burst = r.PerSecond
		}
		n.SynRateLimit = &r
	}
	return &n
}

// Validate checks the XDP block for obviously invalid values. A disabled or
// nil config is valid.
func (c *Config) Validate() error {
	if c == nil || !c.Enabled {
		return nil
	}
	if len(c.Interfaces) == 0 {
		return fmt.Errorf("xdp: interfaces is required when xdp.enabled is true")
	}
	for _, name := range c.Interfaces {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("xdp: interface name is empty")
		}
	}
	for _, p := range c.AllowedPorts {
		if p == 0 {
			return fmt.Errorf("xdp: allowedPorts contains port 0")
		}
	}
	for _, p := range c.UDPPorts {
		if p == 0 {
			return fmt.Errorf("xdp: udpPorts contains port 0")
		}
	}
	if c.SynRateLimit != nil {
		if c.SynRateLimit.PerSecond == 0 && c.SynRateLimit.Burst != 0 {
			return fmt.Errorf("xdp: synRateLimit.perSecond must be > 0 when burst is set")
		}
		allowed := make(map[uint16]bool, len(c.AllowedPorts))
		for _, p := range c.AllowedPorts {
			allowed[p] = true
		}
		for _, p := range c.SynRateLimit.Ports {
			if p == 0 {
				return fmt.Errorf("xdp: synRateLimit.ports contains port 0")
			}
			if !allowed[p] {
				return fmt.Errorf("xdp: synRateLimit.ports contains %d which is not in allowedPorts", p)
			}
		}
	}
	for _, cidr := range c.ExemptCIDRs {
		if _, err := netip.ParsePrefix(strings.TrimSpace(cidr)); err != nil {
			return fmt.Errorf("xdp: invalid exemptCIDRs entry %q: %w", cidr, err)
		}
	}
	return nil
}
