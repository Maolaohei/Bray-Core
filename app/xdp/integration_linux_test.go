//go:build linux && xdp_integration

package xdp

// Run inside a Linux VM as root:
//
//   GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go test -c -tags=xdp_integration -o xdp_integration.test ./app/xdp
//   sudo ./xdp_integration.test -test.v
//
// The test creates a veth pair, attaches the real embedded XDP object to one
// end, injects raw Ethernet frames out of the peer and checks the per-CPU
// counters exposed by Stats(). It needs CAP_BPF + CAP_NET_ADMIN and a kernel
// with BPF and generic XDP support (the CI VM uses Linux 6.x).

import (
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

const (
	itfLeft  = "bxdp0"
	itfRight = "bxdp1"
)

type testSender struct {
	fd      int
	ifindex int
	dst     net.HardwareAddr
	src     net.HardwareAddr
}

func htons(v uint16) uint16 {
	return v<<8 | v>>8
}

func newTestSender(peer netlink.Link, dst net.HardwareAddr) (*testSender, error) {
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, int(htons(unix.ETH_P_ALL)))
	if err != nil {
		return nil, fmt.Errorf("AF_PACKET socket: %w", err)
	}
	s := &testSender{
		fd:      fd,
		ifindex: peer.Attrs().Index,
		dst:     dst,
		src:     peer.Attrs().HardwareAddr,
	}
	return s, nil
}

func (s *testSender) close() { _ = unix.Close(s.fd) }

func (s *testSender) send(frame []byte) error {
	addr := &unix.SockaddrLinklayer{
		Protocol: htons(unix.ETH_P_ALL),
		Ifindex:  s.ifindex,
		Halen:    6,
	}
	copy(addr.Addr[:], s.dst)
	return unix.Sendto(s.fd, frame, 0, addr)
}

func etherFrame(dst, src net.HardwareAddr, etherType uint16) []byte {
	frame := make([]byte, 14)
	copy(frame[0:6], dst)
	copy(frame[6:12], src)
	binary.BigEndian.PutUint16(frame[12:14], etherType)
	return frame
}

func ipv4Header(src, dst [4]byte, proto uint8, payloadLen int) []byte {
	ip := make([]byte, 20)
	ip[0] = 0x45
	binary.BigEndian.PutUint16(ip[2:4], uint16(20+payloadLen))
	binary.BigEndian.PutUint16(ip[4:6], 1)
	binary.BigEndian.PutUint16(ip[6:8], 0x4000) // DF; XDP does not require a valid checksum
	ip[8] = 64
	ip[9] = proto
	copy(ip[12:16], src[:])
	copy(ip[16:20], dst[:])
	return ip
}

func tcpHeader(sport, dport uint16, flags uint8) []byte {
	tcp := make([]byte, 20)
	binary.BigEndian.PutUint16(tcp[0:2], sport)
	binary.BigEndian.PutUint16(tcp[2:4], dport)
	binary.BigEndian.PutUint32(tcp[4:8], 1)
	tcp[12] = 0x50 // data offset 5, no options
	tcp[13] = flags
	binary.BigEndian.PutUint16(tcp[14:16], 0xffff)
	return tcp
}

func (s *testSender) tcp4(src, dst [4]byte, sport, dport uint16, flags uint8, vlan bool) []byte {
	tcp := tcpHeader(sport, dport, flags)
	ip := ipv4Header(src, dst, 6, len(tcp))
	var frame []byte
	if vlan {
		frame = etherFrame(s.dst, s.src, 0x8100)
		frame = append(frame, 0x00, 0x01, 0x08, 0x00)
	} else {
		frame = etherFrame(s.dst, s.src, 0x0800)
	}
	frame = append(frame, ip...)
	return append(frame, tcp...)
}

func (s *testSender) udp4(src, dst [4]byte, sport, dport uint16) []byte {
	udp := make([]byte, 8)
	binary.BigEndian.PutUint16(udp[0:2], sport)
	binary.BigEndian.PutUint16(udp[2:4], dport)
	binary.BigEndian.PutUint16(udp[4:6], 8)
	ip := ipv4Header(src, dst, 17, len(udp))
	frame := etherFrame(s.dst, s.src, 0x0800)
	frame = append(frame, ip...)
	return append(frame, udp...)
}

func (s *testSender) tcp6(src, dst [16]byte, sport, dport uint16, flags uint8) []byte {
	tcp := tcpHeader(sport, dport, flags)
	ip6 := make([]byte, 40)
	ip6[0] = 0x60
	binary.BigEndian.PutUint16(ip6[4:6], uint16(len(tcp)))
	ip6[6] = 6
	ip6[7] = 64
	copy(ip6[8:24], src[:])
	copy(ip6[24:40], dst[:])
	frame := etherFrame(s.dst, s.src, 0x86dd)
	frame = append(frame, ip6...)
	return append(frame, tcp...)
}

func setupVeth(t *testing.T) (netlink.Link, netlink.Link, func()) {
	t.Helper()
	for _, name := range []string{itfLeft, itfRight} {
		if old, err := netlink.LinkByName(name); err == nil {
			_ = netlink.LinkDel(old)
		}
	}
	// Avoid IPv6 link-local DAD noise affecting the Total counter.
	for _, name := range []string{itfLeft, itfRight} {
		_ = os.WriteFile("/proc/sys/net/ipv6/conf/"+name+"/disable_ipv6", []byte("1"), 0o644)
	}
	veth := &netlink.Veth{
		LinkAttrs: netlink.LinkAttrs{Name: itfLeft, MTU: 1500},
		PeerName:  itfRight,
	}
	if err := netlink.LinkAdd(veth); err != nil {
		t.Fatalf("create veth pair: %v", err)
	}
	left, err := netlink.LinkByName(itfLeft)
	if err != nil {
		t.Fatalf("lookup %s: %v", itfLeft, err)
	}
	right, err := netlink.LinkByName(itfRight)
	if err != nil {
		t.Fatalf("lookup %s: %v", itfRight, err)
	}
	cleanup := func() { _ = netlink.LinkDel(left) }
	if err := netlink.LinkSetUp(left); err != nil {
		cleanup()
		t.Fatalf("up %s: %v", itfLeft, err)
	}
	if err := netlink.LinkSetUp(right); err != nil {
		cleanup()
		t.Fatalf("up %s: %v", itfRight, err)
	}
	return left, right, cleanup
}

func waitStats(t *testing.T, h Handle, timeout time.Duration, what string, cond func(StatsSnapshot) bool) StatsSnapshot {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last StatsSnapshot
	var lastErr error
	for {
		last, lastErr = h.Stats()
		if lastErr == nil && cond(last) {
			return last
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s: last=%+v err=%v", what, last, lastErr)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type wantDelta struct {
	total     uint64
	flags     uint64
	syn       uint64
	udp       uint64
	protected uint64
}

func checkDelta(t *testing.T, name string, base, got StatsSnapshot, want wantDelta) {
	t.Helper()
	cond := func(s StatsSnapshot) bool {
		return s.Total-base.Total >= want.total &&
			s.DropInvalidFlags-base.DropInvalidFlags == want.flags &&
			s.DropSYNRate-base.DropSYNRate == want.syn &&
			s.DropUDP-base.DropUDP == want.udp &&
			s.ProtectedHits-base.ProtectedHits == want.protected
	}
	s := waitStats(t, testHandle, 3*time.Second, name, cond)
	d := StatsSnapshot{
		Total:            s.Total - base.Total,
		DropInvalidFlags: s.DropInvalidFlags - base.DropInvalidFlags,
		DropSYNRate:      s.DropSYNRate - base.DropSYNRate,
		DropUDP:          s.DropUDP - base.DropUDP,
		ProtectedHits:    s.ProtectedHits - base.ProtectedHits,
	}
	t.Logf("%s: total_delta=%d flags=%d syn=%d udp=%d protected=%d", name, d.Total, d.DropInvalidFlags, d.DropSYNRate, d.DropUDP, d.ProtectedHits)
	// Give a tiny window for a delayed packet to show an unexpected drop.
	time.Sleep(30 * time.Millisecond)
	end, err := testHandle.Stats()
	if err != nil {
		t.Fatalf("%s: final stats: %v", name, err)
	}
	if end.DropInvalidFlags-base.DropInvalidFlags != want.flags ||
		end.DropSYNRate-base.DropSYNRate != want.syn ||
		end.DropUDP-base.DropUDP != want.udp ||
		end.ProtectedHits-base.ProtectedHits != want.protected ||
		end.Total-base.Total < want.total {
		t.Fatalf("%s: unexpected final delta: base=%+v end=%+v want=%+v", name, base, end, want)
	}
}

// testHandle is set for the duration of one subtest; checkDelta uses it to
// keep the assertion call sites compact.
var testHandle Handle

func TestXDPIntegration(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("xdp_integration needs root (CAP_BPF + CAP_NET_ADMIN)")
	}
	left, right, cleanup := setupVeth(t)
	defer cleanup()

	sender, err := newTestSender(right, left.Attrs().HardwareAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer sender.close()

	srcA := [4]byte{192, 0, 2, 10}
	srcB := [4]byte{192, 0, 2, 11}
	dst := [4]byte{198, 51, 100, 1}
	var src6, dst6 [16]byte
	src6[0], src6[1], src6[2], src6[3] = 0x20, 0x01, 0x0d, 0xb8
	src6[15] = 0x10
	dst6[0], dst6[1], dst6[2], dst6[3] = 0x20, 0x01, 0x0d, 0xb8
	dst6[15] = 0x20
	srcC := [4]byte{198, 51, 100, 20}
	var src6Other [16]byte
	src6Other[0], src6Other[1], src6Other[2], src6Other[3], src6Other[4] = 0x20, 0x01, 0x0d, 0xb8, 0x01
	src6Other[15] = 0x20

	send := func(name string, frame []byte) {
		t.Helper()
		if err := sender.send(frame); err != nil {
			t.Fatalf("send %s: %v", name, err)
		}
	}
	getStats := func() StatsSnapshot {
		t.Helper()
		s, err := testHandle.Stats()
		if err != nil {
			t.Fatalf("Stats: %v", err)
		}
		return s
	}

	t.Run("flags_and_udp", func(t *testing.T) {
		h, err := Attach(&Config{
			Enabled:       true,
			Interfaces:    []string{itfLeft},
			AllowedPorts:  []uint16{443, 8443},
			UDPPorts:      []uint16{8443},
			StatsInterval: 3600,
		})
		if err != nil {
			t.Fatalf("Attach: %v", err)
		}
		testHandle = h
		defer h.Close()

		// Five illegal TCP flag combinations to a protected port.
		base := getStats()
		for i, flags := range []uint8{0x00, 0x29, 0x03, 0x06, 0x05} {
			send(fmt.Sprintf("bad flags 0x%02x", flags), sender.tcp4(srcA, dst, 40000+uint16(i), 443, flags, false))
		}
		checkDelta(t, "ipv4 illegal flags", base, getStats(), wantDelta{total: 5, flags: 5, protected: 5})

		// Normal SYN, SYN+ACK, ACK, PSH+ACK must pass.
		base = getStats()
		for i, flags := range []uint8{0x02, 0x12, 0x10, 0x18} {
			send(fmt.Sprintf("good flags 0x%02x", flags), sender.tcp4(srcA, dst, 41000+uint16(i), 443, flags, false))
		}
		checkDelta(t, "ipv4 legal flags", base, getStats(), wantDelta{total: 4, protected: 4})

		// IPv6 Xmas tree.
		base = getStats()
		send("ipv6 xmas", sender.tcp6(src6, dst6, 42000, 443, 0x29))
		checkDelta(t, "ipv6 xmas", base, getStats(), wantDelta{total: 1, flags: 1, protected: 1})

		// 802.1Q-tagged IPv4 NULL scan.
		base = getStats()
		send("vlan null", sender.tcp4(srcA, dst, 42001, 443, 0x00, true))
		checkDelta(t, "vlan null", base, getStats(), wantDelta{total: 1, flags: 1, protected: 1})

		// The same illegal flags to an unprotected port are not touched.
		base = getStats()
		for i, flags := range []uint8{0x00, 0x29, 0x03, 0x06, 0x05} {
			send(fmt.Sprintf("unprotected 0x%02x", flags), sender.tcp4(srcA, dst, 43000+uint16(i), 22, flags, false))
		}
		checkDelta(t, "unprotected tcp", base, getStats(), wantDelta{total: 5})

		// UDP to a protected TCP-only port is dropped.
		base = getStats()
		for i := 0; i < 3; i++ {
			send("udp 443", sender.udp4(srcA, dst, 44000+uint16(i), 443))
		}
		checkDelta(t, "udp protected no-udp", base, getStats(), wantDelta{total: 3, udp: 3, protected: 3})

		// UDP to a port marked in udpPorts passes.
		base = getStats()
		for i := 0; i < 2; i++ {
			send("udp 8443", sender.udp4(srcA, dst, 45000+uint16(i), 8443))
		}
		checkDelta(t, "udp allowed port", base, getStats(), wantDelta{total: 2, protected: 2})

		// Unrelated UDP is never filtered, even though udpFilter=true.
		base = getStats()
		for i := 0; i < 3; i++ {
			send("udp 53", sender.udp4(srcA, dst, 46000+uint16(i), 53))
		}
		checkDelta(t, "udp unrelated", base, getStats(), wantDelta{total: 3})
		testHandle = nil
		if err := h.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("udp_filter_off", func(t *testing.T) {
		off := false
		h, err := Attach(&Config{
			Enabled:       true,
			Interfaces:    []string{itfLeft},
			AllowedPorts:  []uint16{443},
			UDPFilter:     &off,
			StatsInterval: 3600,
		})
		if err != nil {
			t.Fatalf("Attach: %v", err)
		}
		testHandle = h
		defer h.Close()
		base := getStats()
		for i := 0; i < 2; i++ {
			send("udp 443 filter off", sender.udp4(srcA, dst, 47000+uint16(i), 443))
		}
		checkDelta(t, "udp filter disabled", base, getStats(), wantDelta{total: 2, protected: 2})
		testHandle = nil
	})

	t.Run("exempt_cidrs", func(t *testing.T) {
		h, err := Attach(&Config{
			Enabled:       true,
			Interfaces:    []string{itfLeft},
			AllowedPorts:  []uint16{443},
			ExemptCIDRs:   []string{"192.0.2.0/24", "2001:db8::/120"},
			StatsInterval: 3600,
		})
		if err != nil {
			t.Fatalf("Attach: %v", err)
		}
		testHandle = h
		defer h.Close()

		base := getStats()
		// Exempt IPv4 source: illegal flags and UDP/443 both pass untouched.
		send("exempt v4 bad flags", sender.tcp4(srcA, dst, 48500, 443, 0x29, false))
		send("exempt v4 udp", sender.udp4(srcA, dst, 48501, 443))
		// Non-exempt IPv4 source: both are dropped.
		send("non-exempt v4 bad flags", sender.tcp4(srcC, dst, 48502, 443, 0x29, false))
		send("non-exempt v4 udp", sender.udp4(srcC, dst, 48503, 443))
		// IPv6 LPM lookup: matching /120 is exempt, another prefix is not.
		send("exempt v6 bad flags", sender.tcp6(src6, dst6, 48504, 443, 0x29))
		send("non-exempt v6 bad flags", sender.tcp6(src6Other, dst6, 48505, 443, 0x29))
		checkDelta(t, "exempt CIDRs", base, getStats(), wantDelta{total: 6, flags: 2, udp: 1, protected: 3})
		testHandle = nil
	})

	t.Run("syn_token_bucket", func(t *testing.T) {
		h, err := Attach(&Config{
			Enabled:       true,
			Interfaces:    []string{itfLeft},
			AllowedPorts:  []uint16{443},
			SynRateLimit:  &SynRateLimit{PerSecond: 1, Burst: 4},
			StatsInterval: 3600,
		})
		if err != nil {
			t.Fatalf("Attach: %v", err)
		}
		testHandle = h
		defer h.Close()

		// First source: 4 initial tokens, 4 excess SYNs dropped.
		base := getStats()
		for i := 0; i < 8; i++ {
			send("syn A", sender.tcp4(srcA, dst, 48000+uint16(i), 443, 0x02, false))
		}
		checkDelta(t, "source A burst", base, getStats(), wantDelta{total: 8, syn: 4, protected: 8})

		// A different IPv4 source has an independent bucket.
		base = getStats()
		for i := 0; i < 6; i++ {
			send("syn B", sender.tcp4(srcB, dst, 48100+uint16(i), 443, 0x02, false))
		}
		checkDelta(t, "source B independent", base, getStats(), wantDelta{total: 6, syn: 2, protected: 6})

		// IPv6 uses a separate key (family=6).
		base = getStats()
		for i := 0; i < 6; i++ {
			send("syn ipv6", sender.tcp6(src6, dst6, 48200+uint16(i), 443, 0x02))
		}
		checkDelta(t, "ipv6 bucket", base, getStats(), wantDelta{total: 6, syn: 2, protected: 6})

		// SYN+ACK is never subject to the SYN bucket.
		base = getStats()
		for i := 0; i < 10; i++ {
			send("synack", sender.tcp4(srcA, dst, 48300+uint16(i), 443, 0x12, false))
		}
		checkDelta(t, "synack bypass", base, getStats(), wantDelta{total: 10, protected: 10})

		// After a full second the bucket is replenished to burst.
		time.Sleep(1100 * time.Millisecond)
		base = getStats()
		send("syn after refill", sender.tcp4(srcA, dst, 48400, 443, 0x02, false))
		checkDelta(t, "source A refill", base, getStats(), wantDelta{total: 1, protected: 1})
		testHandle = nil
	})

	t.Run("dummy_interface_fallback", func(t *testing.T) {
		const dummyName = "bxdum0"
		if old, err := netlink.LinkByName(dummyName); err == nil {
			_ = netlink.LinkDel(old)
		}
		if err := netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: dummyName}}); err != nil {
			t.Fatalf("create dummy: %v", err)
		}
		dummy, err := netlink.LinkByName(dummyName)
		if err != nil {
			t.Fatalf("lookup dummy: %v", err)
		}
		defer func() { _ = netlink.LinkDel(dummy) }()
		if err := netlink.LinkSetUp(dummy); err != nil {
			t.Fatalf("up dummy: %v", err)
		}
		// A dummy netdev has no native XDP; Attach must fall back to generic.
		h, err := Attach(&Config{
			Enabled:       true,
			Interfaces:    []string{dummyName},
			AllowedPorts:  []uint16{443},
			StatsInterval: 3600,
		})
		if err != nil {
			t.Fatalf("Attach on dummy: %v", err)
		}
		if _, err := h.Stats(); err != nil {
			t.Fatalf("Stats on dummy: %v", err)
		}
		if err := h.Close(); err != nil {
			t.Fatalf("Close on dummy: %v", err)
		}
	})
}
