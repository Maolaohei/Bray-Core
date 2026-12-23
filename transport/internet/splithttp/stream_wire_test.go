package splithttp_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	stdnet "net"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol/tls/cert"
	"github.com/xtls/xray-core/transport/internet"
	. "github.com/xtls/xray-core/transport/internet/splithttp"
	"github.com/xtls/xray-core/transport/internet/stat"
	"github.com/xtls/xray-core/transport/internet/tls"
)

// recordCounts observes the unencrypted TLS record headers. It needs no
// traffic keys and never changes bytes; these are record sizes, not a claim
// about decrypted HTTP/2 frames or a real Chrome capture.
type recordCounts struct {
	mu      sync.Mutex
	records map[int]int
	bytes   int
}

func newRecordCounts() *recordCounts {
	return &recordCounts{records: make(map[int]int)}
}

func (c *recordCounts) add(payload int) {
	c.mu.Lock()
	c.records[payload]++
	c.bytes += payload + 5
	c.mu.Unlock()
}

func (c *recordCounts) snapshot() (map[int]int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[int]int, len(c.records))
	for size, count := range c.records {
		out[size] = count
	}
	return out, c.bytes
}

func (c *recordCounts) count(payload int) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.records[payload]
}

func (c *recordCounts) summary() string {
	records, total := c.snapshot()
	return fmt.Sprintf("%v total=%d", records, total)
}

type wireProxy struct {
	listener *stdnet.TCPListener
	target   string
	up       *recordCounts
	down     *recordCounts

	acceptDone chan struct{}
	mu         sync.Mutex
	active     map[stdnet.Conn]struct{}
	copies     sync.WaitGroup
	closeOnce  sync.Once
}

func copyAndSniff(dst, src stdnet.Conn, counts *recordCounts) {
	defer dst.Close()
	defer src.Close()
	buffer := make([]byte, 64<<10)
	var header [5]byte
	headerRead, remaining, recordLength := 0, 0, 0
	for {
		n, readErr := src.Read(buffer)
		if n > 0 {
			if _, writeErr := dst.Write(buffer[:n]); writeErr != nil {
				return
			}
			data := buffer[:n]
			for len(data) > 0 {
				if headerRead < len(header) {
					take := min(len(header)-headerRead, len(data))
					copy(header[headerRead:], data[:take])
					headerRead += take
					data = data[take:]
					if headerRead < len(header) {
						continue
					}
					recordLength = int(binary.BigEndian.Uint16(header[3:5]))
					remaining = recordLength
					if remaining == 0 {
						counts.add(0)
						headerRead = 0
					}
					continue
				}
				take := min(remaining, len(data))
				remaining -= take
				data = data[take:]
				if remaining == 0 {
					counts.add(recordLength)
					headerRead = 0
				}
			}
		}
		if readErr != nil {
			return
		}
	}
}

func newWireProxy(t *testing.T, target string) *wireProxy {
	t.Helper()
	listener, err := stdnet.ListenTCP("tcp", &stdnet.TCPAddr{IP: stdnet.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	p := &wireProxy{
		listener:   listener,
		target:     target,
		up:         newRecordCounts(),
		down:       newRecordCounts(),
		acceptDone: make(chan struct{}),
		active:     make(map[stdnet.Conn]struct{}),
	}
	go func() {
		defer close(p.acceptDone)
		for {
			client, err := listener.AcceptTCP()
			if err != nil {
				return
			}
			p.copies.Add(1)
			go func() {
				defer p.copies.Done()
				server, err := stdnet.Dial("tcp", p.target)
				if err != nil {
					client.Close()
					return
				}
				p.mu.Lock()
				p.active[client] = struct{}{}
				p.active[server] = struct{}{}
				p.mu.Unlock()
				var pair sync.WaitGroup
				pair.Add(2)
				go func() { defer pair.Done(); copyAndSniff(server, client, p.up) }()
				go func() { defer pair.Done(); copyAndSniff(client, server, p.down) }()
				pair.Wait()
				p.mu.Lock()
				delete(p.active, client)
				delete(p.active, server)
				p.mu.Unlock()
			}()
		}
	}()
	return p
}

func (p *wireProxy) close() {
	p.closeOnce.Do(func() {
		_ = p.listener.Close()
		<-p.acceptDone
		p.mu.Lock()
		for conn := range p.active {
			_ = conn.Close()
		}
		p.mu.Unlock()
		p.copies.Wait()
	})
}

func wirePayload(n int) []byte {
	p := make([]byte, n)
	for i := range p {
		p[i] = byte(i*29 + i/8192)
	}
	return p
}

func startWireBackend(t testing.TB, mode string, chromium bool, handler func(stat.Connection)) (net.Port, *tls.Config, func()) {
	h2 := ""
	if chromium {
		h2 = `{"h2Browser":"chromium"}`
	}
	return startWireBackendWithH2(t, mode, h2, handler)
}

func startWireBackendWithH2(t testing.TB, mode string, h2 string, handler func(stat.Connection)) (net.Port, *tls.Config, func()) {
	t.Helper()
	port := tcpPickPortForWire(t)
	ct, ctHash := cert.MustGenerate(nil, cert.CommonName("localhost"))
	certEntry := tls.ParseCertificate(ct)
	// This test keeps the certificate in memory and never reloads it. The
	// one-time path also avoids the unrelated OCSP reload goroutine's
	// existing write to the certificate slice during server handshakes.
	certEntry.OneTimeLoading = true
	sec := &tls.Config{
		Certificate:          []*tls.Certificate{certEntry},
		PinnedPeerCertSha256: [][]byte{ctHash[:]},
		NextProtocol:         []string{"h2"},
	}
	serverConfig := &Config{Path: "/sh", Mode: mode}
	if h2 != "" {
		serverConfig.H2Params = []byte(h2)
	}
	listen, err := ListenXH(context.Background(), net.LocalHostIP, port, &internet.MemoryStreamConfig{
		ProtocolName: "xhttp", ProtocolSettings: serverConfig, SecurityType: "tls", SecuritySettings: sec,
	}, func(_ context.Context, conn stat.Connection) {
		go handler(conn)
	})
	if err != nil {
		t.Fatal(err)
	}
	return port, sec, func() { _ = listen.Close() }
}

func tcpPickPortForWire(t testing.TB) net.Port {
	t.Helper()
	return net.Port(pickFreeTCPPortForWire(t))
}

func pickFreeTCPPortForWire(t testing.TB) int {
	t.Helper()
	ln, err := stdnet.ListenTCP("tcp", &stdnet.TCPAddr{IP: stdnet.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*stdnet.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestChromiumStreamWirePrototype(t *testing.T) {
	if runtime.GOARCH == "arm64" {
		t.Skip("TLS tests are skipped on arm64 in this package")
	}
	payload := wirePayload(2 << 20)
	sum := sha256.Sum256(payload)
	for _, mode := range []string{"stream-one", "stream-up"} {
		for _, serverChromium := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/server-chromium-%v/upload", mode, serverChromium), func(t *testing.T) {
				retryWireAttempt(t, func() error {
					return runWireUploadAttempt(t, mode, serverChromium, payload, sum[:])
				})
			})
			t.Run(fmt.Sprintf("%s/server-chromium-%v/download", mode, serverChromium), func(t *testing.T) {
				retryWireAttempt(t, func() error {
					return runWireDownloadAttempt(t, mode, serverChromium, payload)
				})
			})
		}
	}
}

func TestChromiumStreamPolicyWire(t *testing.T) {
	if runtime.GOARCH == "arm64" {
		t.Skip("TLS tests are skipped on arm64 in this package")
	}
	payload := wirePayload(2 << 20)
	sum := sha256.Sum256(payload)
	for _, policy := range []string{"chromium", "source"} {
		for _, mode := range []string{"stream-one", "stream-up"} {
			for _, serverChromium := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/server-chromium-%v/upload", policy, mode, serverChromium), func(t *testing.T) {
					retryWireAttempt(t, func() error {
						return runWireUploadAttemptWithPolicy(t, mode, serverChromium, payload, sum[:], policy)
					})
				})
			}
		}
	}
}

// Retry only the transport errors already observed in the package's TLS/ALPN
// loopback harness. Digest, timeout, flow-control and record-size failures are
// never retried.
func retryWireAttempt(t *testing.T, attempt func() error) {
	t.Helper()
	for i := 1; i <= 3; i++ {
		err := attempt()
		if err == nil {
			return
		}
		knownSetupRace := strings.Contains(err.Error(), "tls: first record does not look like a TLS handshake") ||
			strings.Contains(err.Error(), "io: read/write on closed pipe")
		if i == 3 || !knownSetupRace {
			t.Fatal(err)
		}
		t.Logf("known local TLS/ALPN setup race (attempt %d/3), retrying fresh connection: %v", i, err)
	}
}

func newWireClient(t testing.TB, proxy *wireProxy, mode string, sec *tls.Config) (stat.Connection, func(), error) {
	return newWireClientWithPolicy(t, proxy, mode, sec, "")
}

func newWireClientWithPolicy(t testing.TB, proxy *wireProxy, mode string, sec *tls.Config, policy string) (stat.Connection, func(), error) {
	t.Helper()
	h2 := `{"h2Browser":"chromium"}`
	if policy != "" {
		h2 = fmt.Sprintf(`{"h2Browser":"chromium","streamChunkPolicy":%q}`, policy)
	}
	clientConfig := &internet.MemoryStreamConfig{
		ProtocolName: "xhttp",
		ProtocolSettings: &Config{
			Path: "/sh", Mode: mode, H2Params: []byte(h2),
		},
		SecurityType: "tls", SecuritySettings: sec,
	}
	clientDialer, err := NewDialer(context.Background(), clientConfig)
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() {
		if closer, ok := clientDialer.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
	}
	// Both servers are IPv4-only. Pin the destination to avoid an ambiguous
	// localhost resolution reaching an unrelated IPv6 listener.
	conn, err := clientDialer.Dial(context.Background(), net.TCPDestination(net.LocalHostIP, net.Port(proxy.listener.Addr().(*stdnet.TCPAddr).Port)))
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return conn, cleanup, nil
}

func runWireUploadAttempt(t *testing.T, mode string, serverChromium bool, payload, sum []byte) error {
	return runWireUploadAttemptWithPolicy(t, mode, serverChromium, payload, sum, "")
}

func runWireUploadAttemptWithPolicy(t *testing.T, mode string, serverChromium bool, payload, sum []byte, policy string) error {
	results := make(chan error, 1)
	port, sec, closeBackend := startWireBackend(t, mode, serverChromium, func(conn stat.Connection) {
		defer conn.Close()
		h := sha256.New()
		if n, err := io.CopyN(h, conn, int64(len(payload))); err != nil {
			results <- fmt.Errorf("server read %d: %w", n, err)
			return
		}
		if !bytes.Equal(h.Sum(nil), sum) {
			results <- fmt.Errorf("server digest mismatch")
			return
		}
		_, err := conn.Write(sum)
		results <- err
	})
	defer closeBackend()
	proxy := newWireProxy(t, fmt.Sprintf("127.0.0.1:%d", port))
	defer proxy.close()
	conn, closeClient, err := newWireClientWithPolicy(t, proxy, mode, sec, policy)
	if err != nil {
		return err
	}
	defer closeClient()
	for off := 0; off < len(payload); off += 8192 {
		end := min(off+8192, len(payload))
		if n, err := conn.Write(payload[off:end]); err != nil || n != end-off {
			conn.Close()
			return fmt.Errorf("client write at %d: %d/%d: %w", off, n, end-off, err)
		}
	}
	ack := make([]byte, len(sum))
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.ReadFull(conn, ack); err != nil {
		conn.Close()
		return err
	}
	if !bytes.Equal(ack, sum) {
		conn.Close()
		return fmt.Errorf("ack digest mismatch")
	}
	select {
	case err := <-results:
		if err != nil {
			conn.Close()
			return err
		}
	case <-time.After(5 * time.Second):
		conn.Close()
		return fmt.Errorf("server handler did not finish")
	}
	_ = conn.Close()
	proxy.close()
	t.Logf("upload up=%s down=%s", proxy.up.summary(), proxy.down.summary())
	// 2 MiB / 16 KiB = 128 full-size opportunities. Some records coalesce
	// control bytes, finish a small tail, or split at a scheduler boundary on
	// loaded CI runners (observed 114-119 of 128). The outer TLS header adds
	// 5 bytes to the observed encrypted payload, 16401 for a full DATA frame.
	if full := proxy.up.count(16401); full < 100 {
		return fmt.Errorf("upload full-size TLS records = %d, want at least 100", full)
	}
	return nil
}

func runWireDownloadAttempt(t *testing.T, mode string, serverChromium bool, payload []byte) error {
	results := make(chan error, 1)
	port, sec, closeBackend := startWireBackend(t, mode, serverChromium, func(conn stat.Connection) {
		defer conn.Close()
		for off := 0; off < len(payload); off += 8192 {
			end := min(off+8192, len(payload))
			n, err := conn.Write(payload[off:end])
			if err != nil || n != end-off {
				results <- fmt.Errorf("server write at %d: %d/%d: %w", off, n, end-off, err)
				return
			}
		}
		results <- nil
	})
	defer closeBackend()
	proxy := newWireProxy(t, fmt.Sprintf("127.0.0.1:%d", port))
	defer proxy.close()
	conn, closeClient, err := newWireClient(t, proxy, mode, sec)
	if err != nil {
		return err
	}
	defer closeClient()
	got := make([]byte, len(payload))
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.ReadFull(conn, got); err != nil {
		conn.Close()
		return err
	}
	if !bytes.Equal(got, payload) {
		conn.Close()
		return fmt.Errorf("download payload mismatch")
	}
	select {
	case err := <-results:
		if err != nil {
			conn.Close()
			return err
		}
	case <-time.After(5 * time.Second):
		conn.Close()
		return fmt.Errorf("server handler did not finish")
	}
	_ = conn.Close()
	proxy.close()
	t.Logf("download up=%s down=%s", proxy.up.summary(), proxy.down.summary())
	if serverChromium {
		// Go's TLS server still ramps record size on the first writes. Require
		// most of the possible records to carry the full 16401-byte payload.
		if full := proxy.down.count(16401); full < 120 {
			return fmt.Errorf("batched download full-size TLS records = %d, want at least 120", full)
		}
	} else if legacy := proxy.down.count(8218); legacy < 250 {
		return fmt.Errorf("unbatched download 8218-byte records = %d, want at least 250", legacy)
	}
	return nil
}
