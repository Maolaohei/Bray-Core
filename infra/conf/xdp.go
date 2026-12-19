package conf

import (
	"math"
	"sort"

	"github.com/xtls/xray-core/app/xdp"
)

// XDPConfig is an alias so JSON and programmatic users share one type.
type XDPConfig = xdp.Config

// InboundPorts returns the sorted, de-duplicated destination ports declared
// by all JSON inbounds. It expands "1000-1010" style ranges and is used as
// the default xdp.allowedPorts when the user did not list ports explicitly.
func (c *Config) InboundPorts() []uint16 {
	if c == nil {
		return nil
	}
	set := make(map[uint16]struct{})
	for i := range c.InboundConfigs {
		list := c.InboundConfigs[i].PortList
		if list == nil {
			continue
		}
		for _, r := range list.Range {
			from, to := r.From, r.To
			if from == 0 {
				from = 1
			}
			if to > math.MaxUint16 {
				to = math.MaxUint16
			}
			if from > to {
				continue
			}
			for p := from; p <= to; p++ {
				set[uint16(p)] = struct{}{}
			}
		}
	}
	ports := make([]uint16, 0, len(set))
	for p := range set {
		ports = append(ports, p)
	}
	sort.Slice(ports, func(i, j int) bool { return ports[i] < ports[j] })
	return ports
}
