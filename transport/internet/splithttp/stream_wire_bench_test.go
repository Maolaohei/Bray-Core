package splithttp_test

import (
	"context"
	"io"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/transport/internet"
	. "github.com/xtls/xray-core/transport/internet/splithttp"
	"github.com/xtls/xray-core/transport/internet/stat"
	"github.com/xtls/xray-core/transport/internet/tls"
)

func benchmarkWireClient(b *testing.B, port net.Port, mode, h2 string, sec *tls.Config) (stat.Connection, func()) {
	b.Helper()
	cfg := &internet.MemoryStreamConfig{
		ProtocolName:     "xhttp",
		ProtocolSettings: &Config{Path: "/sh", Mode: mode, H2Params: []byte(h2)},
		SecurityType:     "tls", SecuritySettings: sec,
	}
	for attempt := 1; attempt <= 3; attempt++ {
		d, err := NewDialer(context.Background(), cfg)
		if err != nil {
			b.Fatal(err)
		}
		conn, err := d.Dial(context.Background(), net.TCPDestination(net.LocalHostIP, port))
		if err == nil {
			cleanup := func() {
				_ = conn.Close()
				if closer, ok := d.(interface{ Close() error }); ok {
					_ = closer.Close()
				}
			}
			return conn, cleanup
		}
		if closer, ok := d.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
		if attempt == 3 || (!strings.Contains(err.Error(), "tls: first record") && !strings.Contains(err.Error(), "closed network connection")) {
			b.Fatal(err)
		}
	}
	b.Fatal("unreachable")
	return nil, nil
}

// benchmarkWireWarmClient establishes a connection and completes one untimed
// exchange before measurement. It retries only connection setup/warmup on the
// known local TLS loopback flake; benchmarked payload errors remain fatal.
func benchmarkWireWarmClient(b *testing.B, port net.Port, mode, h2 string, sec *tls.Config, warm func(stat.Connection) error) (stat.Connection, func()) {
	b.Helper()
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		conn, cleanup := benchmarkWireClient(b, port, mode, h2, sec)
		_ = conn.SetDeadline(time.Now().Add(2 * time.Minute))
		if err := warm(conn); err == nil {
			return conn, cleanup
		} else {
			lastErr = err
		}
		cleanup()
	}
	b.Fatalf("wire warmup failed on 3 connections: %v", lastErr)
	return nil, nil
}

func BenchmarkStreamWireThroughput(b *testing.B) {
	if runtime.GOARCH == "arm64" {
		b.Skip("TLS benchmarks are skipped on arm64 in this package")
	}
	// Exact multiple of 16,375 and an 8 KiB application write pattern. Bulk
	// cases therefore end on a full frame and do not measure tail latency.
	const size = 128 * 16375
	payload := wirePayload(size)
	const chunk = 8192
	enabled := `{"h2Browser":"chromium"}`
	chromium := `{"h2Browser":"chromium","streamChunkPolicy":"chromium"}`
	disabled := `{"h2Browser":"chromium","streamFlushDelayMicros":-1}`

	for _, mode := range []string{"stream-one", "stream-up"} {
		for _, tc := range []struct {
			name string
			h2   string
		}{{"coalesced", enabled}, {"chromium", chromium}, {"uncoalesced", disabled}} {
			b.Run("upload/"+mode+"/"+tc.name, func(b *testing.B) {
				// The upload case acknowledges with a single byte. Keep the
				// server profile Go so response coalescing does not enter the
				// acknowledgement latency and confound the upload comparison.
				port, sec, closeBackend := startWireBackendWithH2(b, mode, "", func(conn stat.Connection) {
					defer conn.Close()
					scratch := make([]byte, 32<<10)
					for {
						remaining := size
						for remaining > 0 {
							n := min(len(scratch), remaining)
							if _, err := io.ReadFull(conn, scratch[:n]); err != nil {
								return
							}
							remaining -= n
						}
						if _, err := conn.Write([]byte{1}); err != nil {
							return
						}
					}
				})
				defer closeBackend()
				conn, closeClient := benchmarkWireWarmClient(b, port, mode, tc.h2, sec, func(conn stat.Connection) error {
					for off := 0; off < len(payload); off += chunk {
						end := min(off+chunk, len(payload))
						if n, err := conn.Write(payload[off:end]); err != nil || n != end-off {
							if err != nil {
								return err
							}
							return io.ErrShortWrite
						}
					}
					ack := make([]byte, 1)
					_, err := io.ReadFull(conn, ack)
					return err
				})
				defer closeClient()
				ack := make([]byte, 1)
				b.ReportAllocs()
				b.SetBytes(size)
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					for off := 0; off < len(payload); off += chunk {
						end := min(off+chunk, len(payload))
						if n, err := conn.Write(payload[off:end]); err != nil || n != end-off {
							b.Fatalf("client write at %d: %d/%d: %v", off, n, end-off, err)
						}
					}
					if _, err := io.ReadFull(conn, ack); err != nil {
						b.Fatalf("read acknowledgement: %v", err)
					}
				}
				b.StopTimer()
			})
		}
		for _, tc := range []struct {
			name string
			h2   string
		}{{"coalesced", enabled}, {"uncoalesced", disabled}} {
			b.Run("download/"+mode+"/"+tc.name, func(b *testing.B) {
				port, sec, closeBackend := startWireBackendWithH2(b, mode, tc.h2, func(conn stat.Connection) {
					defer conn.Close()
					for {
						for off := 0; off < len(payload); off += chunk {
							end := min(off+chunk, len(payload))
							n, err := conn.Write(payload[off:end])
							if err != nil || n != end-off {
								return
							}
						}
					}
				})
				defer closeBackend()
				conn, closeClient := benchmarkWireWarmClient(b, port, mode, enabled, sec, func(conn stat.Connection) error {
					got := make([]byte, size)
					_, err := io.ReadFull(conn, got)
					return err
				})
				defer closeClient()
				got := make([]byte, size)
				b.ReportAllocs()
				b.SetBytes(size)
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if _, err := io.ReadFull(conn, got); err != nil {
						b.Fatalf("download read %d: %v", i, err)
					}
				}
				b.StopTimer()
			})
		}
	}
}

func benchmarkWriteFull(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, err := w.Write(p)
		if err != nil {
			return err
		}
		if n <= 0 || n > len(p) {
			return io.ErrShortWrite
		}
		p = p[n:]
	}
	return nil
}

// BenchmarkStreamWireUploadWriteSize compares application write boundaries at
// the normal 8 KiB cadence and the 64 KiB cadence exercised by the Chrome lab.
// The backend only acknowledges each complete payload, so this is bulk upload
// throughput rather than per-write latency.
func BenchmarkStreamWireUploadWriteSize(b *testing.B) {
	if runtime.GOARCH == "arm64" {
		b.Skip("TLS benchmarks are skipped on arm64 in this package")
	}
	const size = 128 * 16375
	payload := wirePayload(size)
	enabled := `{"h2Browser":"chromium"}`
	chromium := `{"h2Browser":"chromium","streamChunkPolicy":"chromium"}`
	disabled := `{"h2Browser":"chromium","streamFlushDelayMicros":-1}`
	for _, mode := range []string{"stream-one", "stream-up"} {
		for _, chunk := range []int{8192, 65536} {
			for _, tc := range []struct {
				name string
				h2   string
			}{{"full", enabled}, {"chromium", chromium}, {"uncoalesced", disabled}} {
				b.Run(mode+"/"+tc.name+"/"+strconv.Itoa(chunk), func(b *testing.B) {
					port, sec, closeBackend := startWireBackendWithH2(b, mode, "", func(conn stat.Connection) {
						defer conn.Close()
						scratch := make([]byte, 32<<10)
						for {
							remaining := size
							for remaining > 0 {
								n := min(len(scratch), remaining)
								if _, err := io.ReadFull(conn, scratch[:n]); err != nil {
									return
								}
								remaining -= n
							}
							if _, err := conn.Write([]byte{1}); err != nil {
								return
							}
						}
					})
					defer closeBackend()
					exchange := func(conn stat.Connection) error {
						for off := 0; off < len(payload); off += chunk {
							end := min(off+chunk, len(payload))
							if err := benchmarkWriteFull(conn, payload[off:end]); err != nil {
								return err
							}
						}
						ack := make([]byte, 1)
						_, err := io.ReadFull(conn, ack)
						return err
					}
					conn, closeClient := benchmarkWireWarmClient(b, port, mode, tc.h2, sec, exchange)
					defer closeClient()
					ack := make([]byte, 1)
					b.ReportAllocs()
					b.SetBytes(size)
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						for off := 0; off < len(payload); off += chunk {
							end := min(off+chunk, len(payload))
							if err := benchmarkWriteFull(conn, payload[off:end]); err != nil {
								b.Fatalf("client write at %d: %v", off, err)
							}
						}
						if _, err := io.ReadFull(conn, ack); err != nil {
							b.Fatalf("read acknowledgement: %v", err)
						}
					}
					b.StopTimer()
				})
			}
		}
	}
}

// BenchmarkStreamWireSmallRoundTrip measures one request/echo cycle through the
// actual loopback TLS/H2 stack. Full batching may wait for a quiet 500 µs
// window on a short upload read; chromium returns as soon as data is available.
// This measures mean per-cycle time, not tail latency under a proxy workload.
func BenchmarkStreamWireSmallRoundTrip(b *testing.B) {
	if runtime.GOARCH == "arm64" {
		b.Skip("TLS benchmarks are skipped on arm64 in this package")
	}
	enabled := `{"h2Browser":"chromium"}`
	chromium := `{"h2Browser":"chromium","streamChunkPolicy":"chromium"}`
	disabled := `{"h2Browser":"chromium","streamFlushDelayMicros":-1}`
	for _, mode := range []string{"stream-one", "stream-up"} {
		for _, size := range []int{64, 1024, 8192} {
			for _, tc := range []struct {
				name string
				h2   string
			}{{"full", enabled}, {"chromium", chromium}, {"uncoalesced", disabled}} {
				b.Run(mode+"/"+tc.name+"/"+strconv.Itoa(size)+"B", func(b *testing.B) {
					port, sec, closeBackend := startWireBackendWithH2(b, mode, "", func(conn stat.Connection) {
						defer conn.Close()
						buf := make([]byte, size)
						for {
							if _, err := io.ReadFull(conn, buf); err != nil {
								return
							}
							if err := benchmarkWriteFull(conn, buf); err != nil {
								return
							}
						}
					})
					defer closeBackend()
					msg := wirePayload(size)
					got := make([]byte, size)
					exchange := func(conn stat.Connection) error {
						if err := benchmarkWriteFull(conn, msg); err != nil {
							return err
						}
						_, err := io.ReadFull(conn, got)
						return err
					}
					conn, closeClient := benchmarkWireWarmClient(b, port, mode, tc.h2, sec, exchange)
					defer closeClient()
					b.ReportAllocs()
					b.SetBytes(int64(size))
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						if err := benchmarkWriteFull(conn, msg); err != nil {
							b.Fatalf("write message: %v", err)
						}
						if _, err := io.ReadFull(conn, got); err != nil {
							b.Fatalf("read echo: %v", err)
						}
					}
					b.StopTimer()
				})
			}
		}
	}
}
