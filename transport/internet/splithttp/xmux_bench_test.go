package splithttp_test

import (
	"context"
	"strconv"
	"sync/atomic"
	"testing"

	. "github.com/xtls/xray-core/transport/internet/splithttp"
)

type benchmarkXmuxConn struct {
	closed atomic.Bool
}

func (c *benchmarkXmuxConn) IsClosed() bool { return c.closed.Load() }

func newBenchmarkXmuxManager(connections, concurrency int32) *XmuxManager {
	config := XmuxConfig{
		MaxConnections: &RangeConfig{From: connections, To: connections},
	}
	if concurrency > 0 {
		config.MaxConcurrency = &RangeConfig{From: concurrency, To: concurrency}
	}
	return NewXmuxManager(config, func() XmuxConn { return &benchmarkXmuxConn{} })
}

// A single default XMUX client: the common no-pool configuration.
func BenchmarkXmuxGetClientDefault(b *testing.B) {
	manager := newBenchmarkXmuxManager(0, 0)
	manager.GetXmuxClient(context.Background())
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = manager.GetXmuxClient(context.Background())
	}
}

// A full 1024-client pool with maxConcurrency unset: every acquisition walks
// and validates the entire pool before choosing one.
func BenchmarkXmuxGetClientPool1024(b *testing.B) {
	manager := newBenchmarkXmuxManager(1024, 0)
	for i := 0; i < 1024; i++ {
		manager.GetXmuxClient(context.Background())
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = manager.GetXmuxClient(context.Background())
	}
}

// A full 1024-client pool with maxConcurrency=1: every acquisition also
// allocates and fills the candidate slice.
func BenchmarkXmuxGetClientPool1024Concurrency1(b *testing.B) {
	manager := newBenchmarkXmuxManager(1024, 1)
	for i := 0; i < 1024; i++ {
		manager.GetXmuxClient(context.Background())
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = manager.GetXmuxClient(context.Background())
	}
}

func BenchmarkXmuxGetClientPoolSize(b *testing.B) {
	for _, size := range []int{16, 64, 256, 1024} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			manager := newBenchmarkXmuxManager(int32(size), 0)
			for i := 0; i < size; i++ {
				manager.GetXmuxClient(context.Background())
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_ = manager.GetXmuxClient(context.Background())
			}
		})
	}
}

// The normal acquisition lifecycle: hand a client out, account for its in-flight
// use, then release it. This includes the atomic counter changes that callers
// perform around GetXmuxClient.
func BenchmarkXmuxGetClientPool1024Lifecycle(b *testing.B) {
	manager := newBenchmarkXmuxManager(1024, 1)
	for i := 0; i < 1024; i++ {
		manager.GetXmuxClient(context.Background())
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		client := manager.GetXmuxClient(context.Background())
		client.AddRunning()
		client.DoneRunning()
	}
}
