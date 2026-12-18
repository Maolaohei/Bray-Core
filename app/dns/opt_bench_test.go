package dns

import (
	"context"
	"fmt"
	"net"
	"testing"

	dns "github.com/xtls/xray-core/app/dns/types"
	"github.com/xtls/xray-core/common/log"
)

type benchDNSServer struct {
	name string
}

func (s benchDNSServer) Name() string         { return s.name }
func (s benchDNSServer) IsDisableCache() bool { return false }
func (s benchDNSServer) QueryIP(context.Context, string, dns.IPOption) ([]net.IP, uint32, error) {
	return nil, 0, nil
}

type benchDiscardLogHandler struct{}

func (benchDiscardLogHandler) Handle(log.Message) {}
func (benchDiscardLogHandler) Severity() log.Severity {
	return log.Severity_Warning
}

func BenchmarkSortClientsDefaultOrder(b *testing.B) {
	log.RegisterHandler(benchDiscardLogHandler{})
	clients := make([]*Client, 8)
	for i := range clients {
		clients[i] = &Client{
			id:     fmt.Sprintf("dns-%d", i),
			server: benchDNSServer{name: fmt.Sprintf("bench-dns-%d", i)},
		}
	}
	d := &DNS{clients: clients}
	_ = d.sortClients("example.com")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = d.sortClients("example.com")
	}
}
