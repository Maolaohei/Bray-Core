package tun

import (
	"context"
	"encoding/binary"
	"io"
	"math"
	gonet "net"
	"net/netip"
	"testing"
	"time"

	"github.com/xtls/xray-core/common/buf"
	xnet "github.com/xtls/xray-core/common/net"
)

// benchTun is the hot-path boundary of the stack: reads are not used, writes only count.
type benchTun struct {
	bytes int
}

func (*benchTun) Start() error          { return nil }
func (*benchTun) Name() (string, error) { return "bench", nil }
func (*benchTun) Index() (int, error)   { return 1, nil }
func (*benchTun) Close() error          { return nil }
func (*benchTun) ReadPacket([]byte) ([]byte, error) {
	return nil, io.EOF
}

func (t *benchTun) WritePacket(header, payload []byte) error {
	t.bytes += len(header) + len(payload)
	return nil
}

func newBenchTCP(tb testing.TB) (*stack, *tcpConn, *benchTun) {
	tb.Helper()
	tun := &benchTun{}
	s := &stack{
		ctx:    context.Background(),
		tun:    tun,
		mtu:    testMTU,
		window: tcpWindow,
		conns:  make(map[flow]*tcpConn),
	}
	f := flow{
		src: netip.MustParseAddrPort("192.0.2.2:40000"),
		dst: netip.MustParseAddrPort("198.51.100.2:443"),
	}
	c := newTCPConn(s, f)
	c.established = true
	c.mss = 1400
	c.rcvShift, c.sndShift = tcpWindowShift, 14
	c.sndWnd = math.MaxUint16 << c.sndShift
	c.cwnd, c.ssthresh = 1<<20, 1<<20
	c.sndUna, c.sndNxt, c.sndBase = 1000, 1000, 1000
	c.rcvNxt, c.rcvAcked, c.rcvAdvertised = 1000, 1000, tcpWindow
	c.timedAt = time.Time{}
	s.conns[f] = c
	return s, c, tun
}

// BenchmarkTCPWrite measures splitting an outbound buffer into MSS-sized segments and
// checksumming them, with the local peer acknowledging each write.
func BenchmarkTCPWrite(b *testing.B) {
	_, c, _ := newBenchTCP(b)
	payload := make([]byte, 32<<10)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	for b.Loop() {
		mb := buf.MultiBuffer{buf.FromBytes(payload)}
		if err := c.WriteMultiBuffer(mb); err != nil {
			b.Fatal(err)
		}
		c.mu.Lock()
		c.acknowledge(segment{ack: c.sndNxt, window: math.MaxUint16})
		c.mu.Unlock()
	}
}

// BenchmarkTCPRead measures parsing one in-order data segment, queueing its payload and
// acknowledging it to the local peer.
func BenchmarkTCPRead(b *testing.B) {
	s, c, _ := newBenchTCP(b)
	payload := make([]byte, 1400)
	packet := make([]byte, ipv4HeaderSize+tcpHeaderSize+len(payload))
	n := putIPHeader(packet, protoTCP, c.flow.src.Addr(), c.flow.dst.Addr())
	tcp := packet[n : n+tcpHeaderSize]
	binary.BigEndian.PutUint16(tcp, c.flow.src.Port())
	binary.BigEndian.PutUint16(tcp[2:], c.flow.dst.Port())
	tcp[12] = tcpHeaderSize / 4 << 4
	tcp[13] = tcpAck | tcpPsh
	binary.BigEndian.PutUint16(tcp[14:], math.MaxUint16)
	setIPLength(packet[:n], len(packet))
	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	for b.Loop() {
		c.mu.Lock()
		seq := c.rcvNxt
		c.mu.Unlock()
		binary.BigEndian.PutUint32(tcp[4:], seq)
		copy(packet[n+tcpHeaderSize:], payload)
		s.Input(packet)
		mb, err := c.ReadMultiBuffer()
		if err != nil {
			b.Fatal(err)
		}
		buf.ReleaseMulti(mb)
	}
}

// BenchmarkUDPWrite measures building and writing one outbound IPv4 UDP packet
// from a proxy response into the tunnel.
func BenchmarkUDPWrite(b *testing.B) {
	s, _, _ := newBenchTCP(b)
	src := xnet.UDPDestination(xnet.IPAddress([]byte{198, 51, 100, 2}), 443)
	dst := xnet.UDPDestination(xnet.IPAddress([]byte{192, 0, 2, 2}), 40000)
	payload := make([]byte, 1200)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	for b.Loop() {
		if err := s.writeUDP(payload, src, dst); err != nil {
			b.Fatal(err)
		}
	}
}

type benchHandler struct{}

func (benchHandler) HandleConnection(gonet.Conn, xnet.Destination) {}

// BenchmarkUDPRead measures parsing one inbound IPv4 UDP packet, assigning its
// source and destination and queueing it for the proxy, including draining the
// queue so the benchmark measures steady-state work.
func BenchmarkUDPRead(b *testing.B) {
	tun := &benchTun{}
	s, err := NewStack(context.Background(), StackOptions{Tun: tun, MTU: testMTU}, benchHandler{})
	if err != nil {
		b.Fatal(err)
	}
	st := s.(*stack)
	payload := make([]byte, 1200)
	packet := make([]byte, ipv4HeaderSize+udpHeaderSize+len(payload))
	n := putIPHeader(packet, protoUDP, netip.MustParseAddr("192.0.2.2"), netip.MustParseAddr("198.51.100.2"))
	u := packet[n : n+udpHeaderSize]
	binary.BigEndian.PutUint16(u, 40000)
	binary.BigEndian.PutUint16(u[2:], 443)
	binary.BigEndian.PutUint16(u[4:], uint16(udpHeaderSize+len(payload)))
	copy(packet[n+udpHeaderSize:], payload)
	setIPLength(packet[:n], len(packet))

	// The first packet creates the UDP flow; keep using that flow afterwards.
	st.Input(packet)
	st.udp.RLock()
	var conn *udpConn
	for _, c := range st.udp.udpConns {
		conn = c
		break
	}
	st.udp.RUnlock()
	if conn == nil {
		b.Fatal("UDP flow was not created")
	}
	if first, ok := conn.queue.pop(); !ok {
		b.Fatal("first UDP packet was not queued")
	} else {
		first.Release()
	}

	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	for b.Loop() {
		st.Input(packet)
		pkt, ok := conn.queue.pop()
		if !ok {
			b.Fatal("UDP packet was not queued")
		}
		pkt.Release()
	}
}
