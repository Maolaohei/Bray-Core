package xdp

import (
	"reflect"
	"testing"
)

func boolPtr(v bool) *bool { return &v }

func TestValidateConfig(t *testing.T) {
	valid := &Config{
		Enabled:      true,
		Interfaces:   []string{"eth0"},
		AllowedPorts: []uint16{443},
		UDPPorts:     []uint16{8443},
		SynRateLimit: &SynRateLimit{PerSecond: 200, Burst: 400},
		ExemptCIDRs:  []string{"127.0.0.0/8", "::1/128"},
	}
	cases := []struct {
		name    string
		cfg     *Config
		wantErr bool
	}{
		{"nil disabled", nil, false},
		{"disabled needs nothing", &Config{}, false},
		{"valid", valid, false},
		{"missing interfaces", &Config{Enabled: true, AllowedPorts: []uint16{443}}, true},
		{"blank interface", &Config{Enabled: true, Interfaces: []string{" "}}, true},
		{"zero allowed port", &Config{Enabled: true, Interfaces: []string{"eth0"}, AllowedPorts: []uint16{0}}, true},
		{"zero udp port", &Config{Enabled: true, Interfaces: []string{"eth0"}, UDPPorts: []uint16{0}}, true},
		{"bad cidr", &Config{Enabled: true, Interfaces: []string{"eth0"}, ExemptCIDRs: []string{"not-a-cidr"}}, true},
		{"burst without rate", &Config{Enabled: true, Interfaces: []string{"eth0"}, SynRateLimit: &SynRateLimit{Burst: 10}}, true},
		{"small burst is valid", &Config{Enabled: true, Interfaces: []string{"eth0"}, SynRateLimit: &SynRateLimit{PerSecond: 100, Burst: 10}}, false},
		{"rate only ok", &Config{Enabled: true, Interfaces: []string{"eth0"}, SynRateLimit: &SynRateLimit{PerSecond: 100}}, false},
		{"syn limit port must be allowed", &Config{Enabled: true, Interfaces: []string{"eth0"}, AllowedPorts: []uint16{443}, SynRateLimit: &SynRateLimit{PerSecond: 100, Burst: 10, Ports: []uint16{8443}}}, true},
		{"syn limit per port valid", &Config{Enabled: true, Interfaces: []string{"eth0"}, AllowedPorts: []uint16{443, 8443}, SynRateLimit: &SynRateLimit{PerSecond: 100, Burst: 10, Ports: []uint16{8443}}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if (err != nil) != tc.wantErr {
				t.Fatalf("Validate() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestNormalizedDefaults(t *testing.T) {
	orig := &Config{
		Enabled:      true,
		Interfaces:   []string{"eth0"},
		SynRateLimit: &SynRateLimit{PerSecond: 300},
	}
	n := orig.Normalized()
	if n.StatsInterval != 10 {
		t.Fatalf("StatsInterval = %d, want 10", n.StatsInterval)
	}
	if n.SynRateLimit == nil || n.SynRateLimit.Burst != 300 {
		t.Fatalf("normalized rate limit = %+v, want burst 300", n.SynRateLimit)
	}
	if orig.SynRateLimit.Burst != 0 {
		t.Fatalf("Normalized mutated the original: %+v", orig.SynRateLimit)
	}
	if !n.DropInvalidTCPFlagsEnabled() || !n.UDPFilterEnabled() {
		t.Fatal("filters should default to enabled")
	}
	n.DropInvalidTCPFlags = boolPtr(false)
	n.UDPFilter = boolPtr(false)
	if n.DropInvalidTCPFlagsEnabled() || n.UDPFilterEnabled() {
		t.Fatal("explicit false should disable the filters")
	}
}

func TestConfigFieldsSurviveNormalize(t *testing.T) {
	orig := &Config{
		Enabled:             true,
		Interfaces:          []string{"eth0", "eth1"},
		AllowedPorts:        []uint16{443, 8443},
		UDPPorts:            []uint16{8443},
		DropInvalidTCPFlags: boolPtr(true),
		UDPFilter:           boolPtr(true),
		ExemptCIDRs:         []string{"10.0.0.0/8"},
		StatsInterval:       5,
		Strict:              true,
	}
	n := orig.Normalized()
	if !reflect.DeepEqual(n.Interfaces, orig.Interfaces) || !reflect.DeepEqual(n.AllowedPorts, orig.AllowedPorts) ||
		!reflect.DeepEqual(n.UDPPorts, orig.UDPPorts) || !reflect.DeepEqual(n.ExemptCIDRs, orig.ExemptCIDRs) {
		t.Fatal("Normalized lost slice fields")
	}
	if n.StatsInterval != 5 || !n.Strict {
		t.Fatal("Normalized lost scalar fields")
	}
}
