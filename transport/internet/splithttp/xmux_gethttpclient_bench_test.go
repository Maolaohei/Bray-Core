package splithttp

import (
	"context"
	"testing"

	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/transport/internet"
)

func newXmuxBenchDialer(connections, concurrency int32) (*dialer, *internet.MemoryStreamConfig, net.Destination) {
	config := &Config{Path: "/xmux-bench"}
	if connections > 0 {
		config.Xmux = &XmuxConfig{MaxConnections: &RangeConfig{From: connections, To: connections}}
		if concurrency > 0 {
			config.Xmux.MaxConcurrency = &RangeConfig{From: concurrency, To: concurrency}
		}
	}
	settings := &internet.MemoryStreamConfig{ProtocolName: "xhttp", ProtocolSettings: config}
	d := &dialer{
		ctx:      context.Background(),
		settings: settings,
		xmux:     make(map[dialerConf]*XmuxManager),
	}
	return d, settings, net.TCPDestination(net.LocalHostIP, 443)
}

// BenchmarkXmuxGetHTTPClientWarm1 measures the whole getHTTPClient path:
// dialer.mu lock, map lookup by dialerConf, and XmuxManager selection.
func BenchmarkXmuxGetHTTPClientWarm1(b *testing.B) {
	d, settings, dest := newXmuxBenchDialer(0, 0)
	if _, _, err := d.getHTTPClient(context.Background(), dest, settings); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := d.getHTTPClient(context.Background(), dest, settings); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	_ = d.Close()
}

// BenchmarkXmuxGetHTTPClientWarm1024Concurrency1 is the full getHTTPClient path
// over a warm 1024-connection pool. The old XmuxManager scanned all 1024
// clients and allocated a candidate slice inside d.mu on every call.
func BenchmarkXmuxGetHTTPClientWarm1024Concurrency1(b *testing.B) {
	d, settings, dest := newXmuxBenchDialer(1024, 1)
	for i := 0; i < 1024; i++ {
		if _, _, err := d.getHTTPClient(context.Background(), dest, settings); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := d.getHTTPClient(context.Background(), dest, settings); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	_ = d.Close()
}
