package splithttp_test

import (
	"context"
	"testing"

	. "github.com/xtls/xray-core/transport/internet/splithttp"
)

type controllableXmuxConn struct {
	closed bool
}

func (c *controllableXmuxConn) IsClosed() bool { return c.closed }

func TestXmuxLazyEviction(t *testing.T) {
	var conns []*controllableXmuxConn
	manager := NewXmuxManager(XmuxConfig{
		MaxConnections: &RangeConfig{From: 2, To: 2},
	}, func() XmuxConn {
		conn := &controllableXmuxConn{}
		conns = append(conns, conn)
		return conn
	})

	first := manager.GetXmuxClient(context.Background())
	second := manager.GetXmuxClient(context.Background())
	if first == second {
		t.Fatal("expected two distinct clients while maxConnections was not reached")
	}

	conns[0].closed = true
	if got := manager.GetXmuxClient(context.Background()); got == first {
		t.Fatal("returned the closed client")
	}
	if !first.NotUsed.Load() {
		t.Fatal("closed client was not marked NotUsed on lazy eviction")
	}
	if len(conns) != 3 {
		t.Fatalf("expected the evicted slot to be replenished, got %d connections", len(conns))
	}
}

func TestXmuxRoundRobinDoesNotStarveLargePool(t *testing.T) {
	const size = 1024
	manager := NewXmuxManager(XmuxConfig{
		MaxConnections: &RangeConfig{From: size, To: size},
		MaxConcurrency: &RangeConfig{From: 1, To: 1},
	}, func() XmuxConn { return &controllableXmuxConn{} })
	for i := 0; i < size; i++ {
		manager.GetXmuxClient(context.Background())
	}

	seen := make(map[*XmuxClient]struct{}, size)
	for i := 0; i < size; i++ {
		client := manager.GetXmuxClient(context.Background())
		if _, ok := seen[client]; ok {
			t.Fatalf("client %p selected twice before the pool cycled at %d", client, i)
		}
		seen[client] = struct{}{}
		client.AddRunning()
	}
	if len(seen) != size {
		t.Fatalf("saw %d distinct clients, want %d", len(seen), size)
	}
}
