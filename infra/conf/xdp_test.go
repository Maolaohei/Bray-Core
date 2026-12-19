package conf_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/xtls/xray-core/app/xdp"
	"github.com/xtls/xray-core/core/configpb"
	"github.com/xtls/xray-core/infra/conf"
	"github.com/xtls/xray-core/infra/conf/serial"
)

func TestDecodeXDPConfig(t *testing.T) {
	raw := `{
		"inbounds": [
			{"protocol": "vless", "port": "443,10000-10002", "settings": {"clients": []}},
			{"protocol": "dokodemo-door", "port": 8443, "settings": {}}
		],
		"xdp": {
			"enabled": true,
			"interfaces": ["eth0", "eth1"],
			"synRateLimit": {"perSecond": 200, "burst": 400},
			"udpPorts": [8443],
			"exemptCIDRs": ["127.0.0.0/8", "10.0.0.0/8"],
			"statsInterval": 15,
			"strict": true
		}
	}`
	jc, err := serial.DecodeJSONConfig(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("DecodeJSONConfig: %v", err)
	}
	if jc.XDP == nil || !jc.XDP.Enabled {
		t.Fatalf("xdp block not decoded: %+v", jc.XDP)
	}
	if !reflect.DeepEqual(jc.XDP.Interfaces, []string{"eth0", "eth1"}) {
		t.Errorf("interfaces = %v", jc.XDP.Interfaces)
	}
	if jc.XDP.SynRateLimit == nil || jc.XDP.SynRateLimit.PerSecond != 200 || jc.XDP.SynRateLimit.Burst != 400 {
		t.Errorf("synRateLimit = %+v", jc.XDP.SynRateLimit)
	}
	if !reflect.DeepEqual(jc.XDP.UDPPorts, []uint16{8443}) {
		t.Errorf("udpPorts = %v", jc.XDP.UDPPorts)
	}
	if jc.XDP.StatsInterval != 15 || !jc.XDP.Strict {
		t.Errorf("statsInterval/strict not decoded: %+v", jc.XDP)
	}
	if jc.XDP.AllowedPorts != nil {
		t.Errorf("allowedPorts should remain nil for auto collection, got %v", jc.XDP.AllowedPorts)
	}
	want := []uint16{443, 8443, 10000, 10001, 10002}
	if got := jc.InboundPorts(); !reflect.DeepEqual(got, want) {
		t.Errorf("InboundPorts() = %v, want %v", got, want)
	}
	if err := jc.XDP.Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}
}

func TestDecodeXDPExplicitPortsAndOverride(t *testing.T) {
	base, err := serial.DecodeJSONConfig(strings.NewReader(`{
		"inbounds": [{"protocol": "vless", "port": 443, "settings": {}}],
		"xdp": {"enabled": true, "interfaces": ["eth0"], "allowedPorts": [10443], "strict": false}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(base.XDP.AllowedPorts, []uint16{10443}) {
		t.Fatalf("explicit allowedPorts = %v", base.XDP.AllowedPorts)
	}
	override, err := serial.DecodeJSONConfig(strings.NewReader(`{
		"xdp": {"enabled": true, "interfaces": ["eth1"], "allowedPorts": [20443], "strict": true}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	base.Override(override, "override.json")
	if !reflect.DeepEqual(base.XDP.Interfaces, []string{"eth1"}) || !base.XDP.Strict ||
		!reflect.DeepEqual(base.XDP.AllowedPorts, []uint16{20443}) {
		t.Fatalf("Override did not replace XDP block: %+v", base.XDP)
	}
	// The old config without an xdp block remains valid and nil.
	plain, err := serial.DecodeJSONConfig(strings.NewReader(`{"inbounds": [{"protocol": "vless", "port": 443, "settings": {}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if plain.XDP != nil {
		t.Fatalf("plain config unexpectedly has XDP: %+v", plain.XDP)
	}
	var _ *xdp.Config = plain.XDP
	var _ conf.XDPConfig
}

// startXDP reads the same merged JSON that "xray -dump" prints. Make sure the
// custom conf.Config marshal/merge path does not drop the extension.
func TestXDPSurvivesMergedConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	raw := `{
		"inbounds": [{"protocol": "vless", "port": "443,10000-10001", "settings": {}}],
		"xdp": {"enabled": true, "interfaces": ["eth0"], "synRateLimit": {"perSecond": 5, "burst": 9}}
	}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	merged, err := serial.MergeConfigFromFiles([]*configpb.ConfigSource{{Name: path, Format: "json"}})
	if err != nil {
		t.Fatalf("MergeConfigFromFiles: %v", err)
	}
	if !strings.Contains(merged, `"xdp"`) {
		t.Fatalf("merged JSON dropped xdp block: %s", merged)
	}
	jc, err := serial.DecodeJSONConfig(strings.NewReader(merged))
	if err != nil {
		t.Fatalf("DecodeJSONConfig(merged): %v", err)
	}
	if jc.XDP == nil || !jc.XDP.Enabled || !reflect.DeepEqual(jc.XDP.Interfaces, []string{"eth0"}) {
		t.Fatalf("xdp block lost through merged config: %+v", jc.XDP)
	}
	if jc.XDP.SynRateLimit == nil || jc.XDP.SynRateLimit.PerSecond != 5 || jc.XDP.SynRateLimit.Burst != 9 {
		t.Fatalf("synRateLimit lost through merged config: %+v", jc.XDP.SynRateLimit)
	}
	if got, want := jc.InboundPorts(), []uint16{443, 10000, 10001}; !reflect.DeepEqual(got, want) {
		t.Fatalf("InboundPorts after merge = %v, want %v", got, want)
	}
}
