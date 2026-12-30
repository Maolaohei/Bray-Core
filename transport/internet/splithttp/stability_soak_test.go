package splithttp_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/transport/internet"
	. "github.com/xtls/xray-core/transport/internet/splithttp"
	"github.com/xtls/xray-core/transport/internet/stat"
	"github.com/xtls/xray-core/transport/internet/tls"
)

// XHTTP_SOAK_SECONDS overrides the default 5s soak window for long-run
// stability campaigns (e.g. XHTTP_SOAK_SECONDS=120 go test -run TestStability...).
func stabilitySoakDuration() time.Duration {
	if v := os.Getenv("XHTTP_SOAK_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return 5 * time.Second
}

func stabilityFrame(id, seq uint32) []byte {
	frame := make([]byte, 64)
	binary.BigEndian.PutUint32(frame[0:4], id)
	binary.BigEndian.PutUint32(frame[4:8], seq)
	for i := 8; i < len(frame); i++ {
		frame[i] = byte((i*7 + int(id)) & 0xff)
	}
	return frame
}

func stabilityCheckFrame(frame []byte, id, seq uint32) error {
	want := stabilityFrame(id, seq)
	if !bytes.Equal(frame, want) {
		return fmt.Errorf("echo corruption id=%d seq=%d: got %x want %x", id, seq, frame, want)
	}
	return nil
}

func stabilityEchoHandler(conn stat.Connection) {
	defer conn.Close()
	frame := make([]byte, 64)
	for {
		if _, err := io.ReadFull(conn, frame); err != nil {
			return
		}
		if _, err := conn.Write(frame); err != nil {
			return
		}
	}
}

func stabilityEchoWorker(t *testing.T, conn stat.Connection, id uint32, deadline time.Time, errCh chan<- error) {
	defer conn.Close()
	if err := conn.SetDeadline(deadline); err != nil {
		errCh <- err
		return
	}
	var seq uint32
	frame := make([]byte, 64)
	start := time.Now()
	for time.Now().Before(deadline.Add(-2 * time.Second)) {
		want := stabilityFrame(id, seq)
		if _, err := conn.Write(want); err != nil {
			errCh <- fmt.Errorf("id=%d seq=%d write: %w", id, seq, err)
			return
		}
		if _, err := io.ReadFull(conn, frame); err != nil {
			errCh <- fmt.Errorf("id=%d seq=%d read: %w", id, seq, err)
			return
		}
		if err := stabilityCheckFrame(frame, id, seq); err != nil {
			errCh <- err
			return
		}
		seq++
		if seq%64 == 0 {
			time.Sleep(time.Millisecond)
		}
	}
	if seq == 0 || time.Since(start) < time.Second {
		errCh <- fmt.Errorf("id=%d completed too few exchanges: %d", id, seq)
	}
}

func stabilityMonitor(t *testing.T, duration time.Duration, errCh <-chan error) {
	t.Helper()
	debug.FreeOSMemory()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	baseGoroutines := runtime.NumGoroutine()
	baseHeap := ms.HeapAlloc
	stopAt := time.Now().Add(duration)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	timeout := time.After(duration + 45*time.Second)
	for {
		select {
		case err := <-errCh:
			t.Fatal(err)
		case <-timeout:
			t.Fatal("stability soak timed out (possible deadlock)")
		case <-ticker.C:
			if time.Now().After(stopAt) {
				return
			}
			runtime.ReadMemStats(&ms)
			goroutines := runtime.NumGoroutine()
			if goroutines > baseGoroutines+250 {
				t.Fatalf("goroutine leak: %d -> %d", baseGoroutines, goroutines)
			}
			if ms.HeapAlloc > baseHeap+96<<20 {
				t.Fatalf("heap growth: %d MiB -> %d MiB", baseHeap>>20, ms.HeapAlloc>>20)
			}
		}
	}
}

func stabilityPacketUpServer(t *testing.T) net.Port {
	t.Helper()
	port := tcpPickPortForWire(t)
	cfg := &Config{
		Path:                 "/st",
		Mode:                 "packet-up",
		ScMinPostsIntervalMs: &RangeConfig{From: -1, To: -1},
	}
	listen, err := ListenXH(context.Background(), net.LocalHostIP, port, &internet.MemoryStreamConfig{
		ProtocolName: "xhttp", ProtocolSettings: cfg,
	}, func(_ context.Context, conn stat.Connection) {
		go stabilityEchoHandler(conn)
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listen.Close() })
	return port
}

func stabilityPacketUpClient(t *testing.T, port net.Port) (stat.Connection, func()) {
	t.Helper()
	cfg := &internet.MemoryStreamConfig{
		ProtocolName: "xhttp",
		ProtocolSettings: &Config{
			Path:                 "/st",
			Mode:                 "packet-up",
			ScMinPostsIntervalMs: &RangeConfig{From: -1, To: -1},
		},
	}
	d, err := NewDialer(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := d.Dial(context.Background(), net.TCPDestination(net.LocalHostIP, port))
	if err != nil {
		_ = d.(interface{ Close() error }).Close()
		t.Fatal(err)
	}
	return conn, func() {
		_ = conn.Close()
		_ = d.(interface{ Close() error }).Close()
	}
}

func stabilityStreamClient(t *testing.T, port net.Port, mode, h2 string, sec *tls.Config) (stat.Connection, func()) {
	t.Helper()
	cfg := &internet.MemoryStreamConfig{
		ProtocolName:     "xhttp",
		ProtocolSettings: &Config{Path: "/sh", Mode: mode, H2Params: []byte(h2)},
		SecurityType:     "tls", SecuritySettings: sec,
	}
	for attempt := 1; attempt <= 3; attempt++ {
		d, err := NewDialer(context.Background(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		conn, err := d.Dial(context.Background(), net.TCPDestination(net.LocalHostIP, port))
		if err == nil {
			return conn, func() {
				_ = conn.Close()
				_ = d.(interface{ Close() error }).Close()
			}
		}
		_ = d.(interface{ Close() error }).Close()
		if attempt == 3 || (!strings.Contains(err.Error(), "tls: first record") && !strings.Contains(err.Error(), "closed network connection")) {
			t.Fatal(err)
		}
	}
	t.Fatal("unreachable")
	return nil, nil
}

func TestStabilityPacketUpSoak(t *testing.T) {
	duration := stabilitySoakDuration()
	port := stabilityPacketUpServer(t)
	const conns = 3
	errCh := make(chan error, conns*2)
	deadline := time.Now().Add(duration)
	var wg sync.WaitGroup
	var cleanups []func()
	for i := 0; i < conns; i++ {
		conn, cleanup := stabilityPacketUpClient(t, port)
		cleanups = append(cleanups, cleanup)
		wg.Add(1)
		go func(id uint32, c stat.Connection) {
			defer wg.Done()
			stabilityEchoWorker(t, c, id, deadline, errCh)
		}(uint32(i+1), conn)
	}
	stabilityMonitor(t, duration, errCh)
	wg.Wait()
	for _, cleanup := range cleanups {
		cleanup()
	}
	select {
	case err := <-errCh:
		t.Fatal(err)
	default:
	}
}

func TestStabilityStreamWireSoak(t *testing.T) {
	if runtime.GOARCH == "arm64" {
		t.Skip("TLS tests are skipped on arm64 in this package")
	}
	duration := stabilitySoakDuration()
	deadline := time.Now().Add(duration)
	errCh := make(chan error, 16)
	var wg sync.WaitGroup
	var cleanups []func()
	for _, mode := range []string{"stream-one", "stream-up"} {
		port, sec, stop := startWireBackendWithH2(t, mode, `{"h2Browser":"chromium"}`, stabilityEchoHandler)
		t.Cleanup(stop)
		for i := 0; i < 2; i++ {
			conn, cleanup := stabilityStreamClient(t, port, mode, `{"h2Browser":"chromium"}`, sec)
			cleanups = append(cleanups, cleanup)
			wg.Add(1)
			go func(id uint32, c stat.Connection) {
				defer wg.Done()
				stabilityEchoWorker(t, c, id, deadline, errCh)
			}(uint32(len(cleanups)), conn)
		}
	}
	// stream-down: server streams framed records continuously; client verifies.
	port, sec, stop := startWireBackendWithH2(t, "stream-down", `{"h2Browser":"chromium"}`, func(conn stat.Connection) {
		defer conn.Close()
		var seq uint32
		frame := make([]byte, 64)
		for {
			copy(frame, stabilityFrame(99, seq))
			if _, err := conn.Write(frame); err != nil {
				return
			}
			seq++
		}
	})
	t.Cleanup(stop)
	conn, cleanup := stabilityStreamClient(t, port, "stream-down", `{"h2Browser":"chromium"}`, sec)
	cleanups = append(cleanups, cleanup)
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer conn.Close()
		if err := conn.SetDeadline(deadline); err != nil {
			errCh <- err
			return
		}
		frame := make([]byte, 64)
		var seq uint32
		for time.Now().Before(deadline.Add(-2 * time.Second)) {
			if _, err := io.ReadFull(conn, frame); err != nil {
				errCh <- fmt.Errorf("stream-down seq=%d read: %w", seq, err)
				return
			}
			if err := stabilityCheckFrame(frame, 99, seq); err != nil {
				errCh <- err
				return
			}
			seq++
		}
		if seq == 0 {
			errCh <- fmt.Errorf("stream-down received no frames")
		}
	}()
	stabilityMonitor(t, duration, errCh)
	wg.Wait()
	for _, cleanup := range cleanups {
		cleanup()
	}
	select {
	case err := <-errCh:
		t.Fatal(err)
	default:
	}
}
