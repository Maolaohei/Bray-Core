package dns

import (
	"context"
	"net"
	"reflect"
	"testing"

	dns "github.com/xtls/xray-core/app/dns/types"
)

type sortTestServer struct {
	name string
}

func (s sortTestServer) Name() string         { return s.name }
func (s sortTestServer) IsDisableCache() bool { return false }
func (s sortTestServer) QueryIP(context.Context, string, dns.IPOption) ([]net.IP, uint32, error) {
	return nil, 0, nil
}

func sortTestClient(name string, skipFallback, finalQuery bool) *Client {
	return &Client{
		id:           name,
		server:       sortTestServer{name: name},
		skipFallback: skipFallback,
		finalQuery:   finalQuery,
	}
}

func clientNames(clients []*Client) []string {
	names := make([]string, 0, len(clients))
	for _, client := range clients {
		names = append(names, client.Name())
	}
	return names
}

func TestSortClientsDefaultOrder(t *testing.T) {
	c0 := sortTestClient("c0", false, false)
	c1 := sortTestClient("c1", true, false)
	c2 := sortTestClient("c2", false, false)
	c3 := sortTestClient("c3", false, true)
	c4 := sortTestClient("c4", false, false)
	d := &DNS{clients: []*Client{c0, c1, c2, c3, c4}}

	want := []string{"c0", "c2", "c3"}
	for i := 0; i < 3; i++ {
		if got := clientNames(d.sortClients("example.com")); !reflect.DeepEqual(got, want) {
			t.Fatalf("sortClients=%v, want %v", got, want)
		}
	}
}

func TestSortClientsFallback(t *testing.T) {
	c0 := sortTestClient("c0", false, false)
	c1 := sortTestClient("c1", true, false)

	d := &DNS{clients: []*Client{c0, c1}, disableFallback: true}
	if got := clientNames(d.sortClients("example.com")); !reflect.DeepEqual(got, []string{"c0"}) {
		t.Fatalf("disableFallback sortClients=%v, want [c0]", got)
	}

	skip0 := sortTestClient("skip0", true, false)
	skip1 := sortTestClient("skip1", true, false)
	d = &DNS{clients: []*Client{skip0, skip1}}
	if got := clientNames(d.sortClients("example.com")); !reflect.DeepEqual(got, []string{"skip0"}) {
		t.Fatalf("all-skip sortClients=%v, want [skip0]", got)
	}

	d = &DNS{}
	if got := d.sortClients("example.com"); len(got) != 0 {
		t.Fatalf("empty sortClients=%v, want empty", got)
	}
}
