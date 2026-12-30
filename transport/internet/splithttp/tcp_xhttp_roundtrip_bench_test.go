package splithttp_test

import (
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/xtls/xray-core/common/net"
	tcp "github.com/xtls/xray-core/testing/servers/tcp"
	"github.com/xtls/xray-core/transport/internet"
	. "github.com/xtls/xray-core/transport/internet/splithttp"
	"github.com/xtls/xray-core/transport/internet/stat"
)

func startTCPXHTTPEcho(b *testing.B) (net.Port, func()) {
	b.Helper()
	port := tcp.PickPort()
	cfg := &Config{Path: "/tcp", Mode: "packet-up", ScMinPostsIntervalMs: &RangeConfig{From: -1, To: -1}}
	ln, err := ListenXH(context.Background(), net.LocalHostIP, port, &internet.MemoryStreamConfig{ProtocolName: "xhttp", ProtocolSettings: cfg}, func(_ context.Context, conn stat.Connection) {
		go func() {
			defer conn.Close()
			buf := make([]byte, 64<<10)
			for {
				n, err := conn.Read(buf)
				if err != nil {
					return
				}
				if _, err := conn.Write(buf[:n]); err != nil {
					return
				}
			}
		}()
	})
	if err != nil {
		b.Fatal(err)
	}
	return port, func() { ln.Close() }
}

// BenchmarkTCPXHTTPPacketUpRoundTrip measures the full TCP XHTTP packet-up
// echo round trip over loopback (HTTP/1.1 upload + download stream).
func BenchmarkTCPXHTTPPacketUpRoundTrip(b *testing.B) {
	for _, size := range []int{64, 1024, 8192} {
		b.Run(fmt.Sprintf("%d", size), func(b *testing.B) {
			port, closeSrv := startTCPXHTTPEcho(b)
			defer closeSrv()
			d, err := NewDialer(context.Background(), &internet.MemoryStreamConfig{
				ProtocolName:     "xhttp",
				ProtocolSettings: &Config{Path: "/tcp", Mode: "packet-up", ScMinPostsIntervalMs: &RangeConfig{From: -1, To: -1}},
			})
			if err != nil {
				b.Fatal(err)
			}
			conn, err := d.Dial(context.Background(), net.TCPDestination(net.LocalHostIP, port))
			if err != nil {
				b.Fatal(err)
			}
			conn.SetDeadline(time.Now().Add(30 * time.Second))
			defer conn.Close()
			msg := make([]byte, size)
			got := make([]byte, size)
			if _, err := conn.Write(msg); err != nil {
				b.Fatal(err)
			}
			if _, err := io.ReadFull(conn, got); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.SetBytes(int64(size))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := conn.Write(msg); err != nil {
					b.Fatal(err)
				}
				if _, err := io.ReadFull(conn, got); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
		})
	}
}
