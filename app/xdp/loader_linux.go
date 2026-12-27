//go:build linux

package xdp

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
)

// xdpObject is the clang -target bpfel build of bpf/xdp_fw.bpf.c. It is
// committed so Linux builds do not need clang at build time.
//
//go:embed bpf/xdp_fw.bpf.o
var xdpObject []byte

// The Go mirrors use the same field order as the C structs.
type cfgValue struct {
	SynRate       uint32
	SynBurst      uint32
	TCPFlagFilter uint32
	UDPFilter     uint32
}

type synLimitValue struct {
	Rate  uint32
	Burst uint32
}

type lpmV4Key struct {
	PrefixLen uint32
	Addr      [4]byte
}

type lpmV6Key struct {
	PrefixLen uint32
	Addr      [16]byte
}

const (
	portMaskTCP uint8 = 1
	portMaskUDP uint8 = 2
)

const (
	statTotal = iota
	statDropFlag
	statDropSYN
	statDropUDP
	statProtectedHit

	statCount = 5
)

type linuxHandle struct {
	coll  *ebpf.Collection
	links []link.Link
	stats *ebpf.Map
	stop  chan struct{}
	done  chan struct{}
	close sync.Once
	err   error
}

func (h *linuxHandle) Stats() (StatsSnapshot, error) {
	var snap StatsSnapshot
	cpus, err := ebpf.PossibleCPU()
	if err != nil {
		return snap, fmt.Errorf("xdp: read possible CPU count: %w", err)
	}
	values := make([]uint64, statCount)
	for i := 0; i < statCount; i++ {
		key := uint32(i)
		perCPU := make([]uint64, cpus)
		if err := h.stats.Lookup(&key, &perCPU); err != nil {
			return snap, fmt.Errorf("xdp: read stat %d: %w", i, err)
		}
		for _, v := range perCPU {
			values[i] += v
		}
	}
	snap.Total = values[statTotal]
	snap.DropInvalidFlags = values[statDropFlag]
	snap.DropSYNRate = values[statDropSYN]
	snap.DropUDP = values[statDropUDP]
	snap.ProtectedHits = values[statProtectedHit]
	return snap, nil
}

func (h *linuxHandle) logLoop(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-h.stop:
			close(h.done)
			return
		case <-ticker.C:
			s, err := h.Stats()
			if err != nil {
				log.Printf("xdp: stats error: %v", err)
				continue
			}
			log.Printf("xdp: stats total=%d protected=%d drop_invalid_flags=%d drop_syn_rate=%d drop_udp=%d",
				s.Total, s.ProtectedHits, s.DropInvalidFlags, s.DropSYNRate, s.DropUDP)
		}
	}
}

func (h *linuxHandle) Close() error {
	h.close.Do(func() {
		close(h.stop)
		<-h.done
		var errs []error
		for _, l := range h.links {
			if err := l.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		if h.coll != nil {
			h.coll.Close()
		}
		h.err = errors.Join(errs...)
	})
	return h.err
}

func putPort(m *ebpf.Map, port uint16, mask uint8) error {
	if err := m.Put(&port, &mask); err != nil {
		return fmt.Errorf("xdp: put port %d: %w", port, err)
	}
	return nil
}

func addExemptCIDRs(m4, m6 *ebpf.Map, cidrs []string) error {
	// Local loopback is always allowed so host-local health checks keep
	// working even if the user did not list 127.0.0.0/8.
	all := append([]string{"127.0.0.0/8", "::1/128"}, cidrs...)
	seen := make(map[string]struct{}, len(all))
	for _, text := range all {
		p, err := netip.ParsePrefix(strings.TrimSpace(text))
		if err != nil {
			return fmt.Errorf("xdp: parse exempt CIDR %q: %w", text, err)
		}
		key := p.String()
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		addr := p.Addr()
		if addr.Is4() {
			k := lpmV4Key{PrefixLen: uint32(p.Bits()), Addr: addr.As4()}
			var v uint8 = 1
			if err := m4.Put(&k, &v); err != nil {
				return fmt.Errorf("xdp: add IPv4 exempt CIDR %q: %w", text, err)
			}
		} else {
			k := lpmV6Key{PrefixLen: uint32(p.Bits()), Addr: addr.As16()}
			var v uint8 = 1
			if err := m6.Put(&k, &v); err != nil {
				return fmt.Errorf("xdp: add IPv6 exempt CIDR %q: %w", text, err)
			}
		}
	}
	return nil
}

func attachOne(prog *ebpf.Program, ifindex int) (link.Link, string, error) {
	l, err := link.AttachXDP(link.XDPOptions{Program: prog, Interface: ifindex, Flags: link.XDPDriverMode})
	if err == nil {
		return l, "driver", nil
	}
	l, err2 := link.AttachXDP(link.XDPOptions{Program: prog, Interface: ifindex, Flags: link.XDPGenericMode})
	if err2 == nil {
		return l, "generic", nil
	}
	return nil, "", fmt.Errorf("native: %v; generic: %w", err, err2)
}

// Attach loads the embedded XDP object and attaches it to every configured
// interface. On any error the partially-created collection is closed.
//
// The first attachment asks for native driver mode and falls back to generic
// (SKB) mode when the driver reports no native XDP support.
func Attach(c *Config) (Handle, error) {
	if c == nil || !c.Enabled {
		return nil, errors.New("xdp: xdp.enabled is false")
	}
	c = c.Normalized()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if len(c.AllowedPorts) == 0 {
		return nil, errors.New("xdp: allowedPorts is empty (set xdp.allowedPorts or an inbound port)")
	}

	spec, err := ebpf.LoadCollectionSpecFromReader(bytes.NewReader(xdpObject))
	if err != nil {
		return nil, fmt.Errorf("xdp: load collection spec: %w", err)
	}
	coll, err := ebpf.NewCollection(spec)
	if err != nil {
		return nil, fmt.Errorf("xdp: create collection: %w", err)
	}
	cleanup := func(e error) (Handle, error) {
		coll.Close()
		return nil, e
	}

	cfgMap := coll.Maps["xdp_cfg"]
	portMap := coll.Maps["xdp_ports"]
	synLimitMap := coll.Maps["xdp_syn_limit"]
	statsMap := coll.Maps["xdp_stats"]
	ex4 := coll.Maps["xdp_exempt_v4"]
	ex6 := coll.Maps["xdp_exempt_v6"]
	if cfgMap == nil || portMap == nil || synLimitMap == nil || statsMap == nil || ex4 == nil || ex6 == nil {
		return cleanup(errors.New("xdp: embedded object is missing required maps"))
	}

	var zero uint32
	cfg := cfgValue{
		SynRate:       0,
		SynBurst:      0,
		TCPFlagFilter: boolToU32(c.DropInvalidTCPFlagsEnabled()),
		UDPFilter:     boolToU32(c.UDPFilterEnabled()),
	}
	if err := cfgMap.Put(&zero, &cfg); err != nil {
		return cleanup(fmt.Errorf("xdp: write xdp_cfg: %w", err))
	}
	if r := c.SynRateLimit; r != nil && r.PerSecond != 0 {
		limitPorts := r.Ports
		if len(limitPorts) == 0 {
			limitPorts = c.AllowedPorts
		}
		for _, p := range limitPorts {
			limit := synLimitValue{Rate: r.PerSecond, Burst: r.Burst}
			if err := synLimitMap.Put(&p, &limit); err != nil {
				return cleanup(fmt.Errorf("xdp: put syn limit for port %d: %w", p, err))
			}
		}
	}

	udpSet := make(map[uint16]bool, len(c.UDPPorts))
	for _, p := range c.UDPPorts {
		udpSet[p] = true
	}
	for _, p := range c.AllowedPorts {
		mask := portMaskTCP
		if udpSet[p] {
			mask |= portMaskUDP
		}
		if err := putPort(portMap, p, mask); err != nil {
			return cleanup(err)
		}
	}
	for _, p := range c.UDPPorts {
		// A UDP port may also be listed on its own.
		var probe uint8
		if err := portMap.Lookup(&p, &probe); err == nil {
			continue
		}
		if err := putPort(portMap, p, portMaskUDP); err != nil {
			return cleanup(err)
		}
	}
	if err := addExemptCIDRs(ex4, ex6, c.ExemptCIDRs); err != nil {
		return cleanup(err)
	}

	prog := coll.Programs["xdp_filter"]
	if prog == nil {
		for _, p := range coll.Programs {
			if p.Type() == ebpf.XDP {
				prog = p
				break
			}
		}
	}
	if prog == nil {
		return cleanup(errors.New("xdp: embedded object has no XDP program"))
	}

	var links []link.Link
	var modes []string
	for _, name := range c.Interfaces {
		iface, err := net.InterfaceByName(name)
		if err != nil {
			for _, l := range links {
				_ = l.Close()
			}
			return cleanup(fmt.Errorf("xdp: interface %q: %w", name, err))
		}
		l, mode, err := attachOne(prog, iface.Index)
		if err != nil {
			for _, old := range links {
				_ = old.Close()
			}
			return cleanup(fmt.Errorf("xdp: attach %q: %w", name, err))
		}
		links = append(links, l)
		modes = append(modes, name+"="+mode)
		log.Printf("xdp: attached to %s (%s mode)", name, mode)
	}

	h := &linuxHandle{
		coll:  coll,
		links: links,
		stats: statsMap,
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
	}
	if c.StatsInterval > 0 {
		go h.logLoop(time.Duration(c.StatsInterval) * time.Second)
	} else {
		close(h.done)
	}
	log.Printf("xdp: filter active on %v", modes)
	return h, nil
}

func boolToU32(v bool) uint32 {
	if v {
		return 1
	}
	return 0
}
