package splithttp

import (
	"context"
	"math"
	"sync/atomic"
	"time"

	"github.com/xtls/xray-core/common"
	"github.com/xtls/xray-core/common/errors"
)

type XmuxConn interface {
	IsClosed() bool
}

type XmuxClient struct {
	XmuxConn     XmuxConn
	Running      atomic.Int32
	leftUsage    int32
	LeftRequests atomic.Int32
	UnreusableAt time.Time
	NotUsed      atomic.Bool
}

func (c *XmuxClient) AddRunning() {
	c.Running.Add(1)
}

func (c *XmuxClient) DoneRunning() {
	c.Running.Add(-1)
	c.maybeClose()
}

// close the XmuxConn if it is not used and has no running requests
func (c *XmuxClient) maybeClose() {
	if c.NotUsed.Load() && c.Running.Load() <= 0 {
		common.Close(c.XmuxConn)
	}
}

type XmuxManager struct {
	xmuxConfig  XmuxConfig
	concurrency int32
	connections int32
	newConnFunc func() XmuxConn
	xmuxClients []*XmuxClient
	next        int
}

func NewXmuxManager(xmuxConfig XmuxConfig, newConnFunc func() XmuxConn) *XmuxManager {
	return &XmuxManager{
		xmuxConfig:  xmuxConfig,
		concurrency: xmuxConfig.GetNormalizedMaxConcurrency().rand(),
		connections: xmuxConfig.GetNormalizedMaxConnections().rand(),
		newConnFunc: newConnFunc,
		xmuxClients: make([]*XmuxClient, 0),
	}
}

func (m *XmuxManager) detachClients() []*XmuxClient {
	clients := m.xmuxClients
	m.xmuxClients = nil
	return clients
}

func closeXmuxClients(clients []*XmuxClient) {
	for _, xmuxClient := range clients {
		xmuxClient.NotUsed.Store(true)
		common.Close(xmuxClient.XmuxConn)
	}
}

func (m *XmuxManager) newXmuxClient() *XmuxClient {
	xmuxClient := &XmuxClient{
		XmuxConn:  m.newConnFunc(),
		leftUsage: -1,
	}
	if x := m.xmuxConfig.GetNormalizedCMaxReuseTimes().rand(); x > 0 {
		xmuxClient.leftUsage = x - 1
	}
	xmuxClient.LeftRequests.Store(math.MaxInt32)
	if x := m.xmuxConfig.GetNormalizedHMaxRequestTimes().rand(); x > 0 {
		xmuxClient.LeftRequests.Store(x)
	}
	if x := m.xmuxConfig.GetNormalizedHMaxReusableSecs().rand(); x > 0 {
		xmuxClient.UnreusableAt = time.Now().Add(time.Duration(x) * time.Second)
	}
	m.xmuxClients = append(m.xmuxClients, xmuxClient)
	return xmuxClient
}

func (m *XmuxManager) GetXmuxClient(ctx context.Context) *XmuxClient { // when locking
	return m.getXmuxClient(ctx, true)
}

func (m *XmuxManager) GetExistingXmuxClient(ctx context.Context) *XmuxClient {
	return m.getXmuxClient(ctx, false)
}

func (m *XmuxManager) isXmuxClientUsable(xmuxClient *XmuxClient) bool {
	if xmuxClient.leftUsage == 0 || xmuxClient.LeftRequests.Load() <= 0 {
		return false
	}
	if xmuxClient.UnreusableAt != (time.Time{}) && time.Now().After(xmuxClient.UnreusableAt) {
		return false
	}
	return !xmuxClient.XmuxConn.IsClosed()
}

func (m *XmuxManager) removeXmuxClient(ctx context.Context, i int) {
	xmuxClient := m.xmuxClients[i]
	errors.LogDebug(ctx, "XMUX: removing xmuxClient, IsClosed() = ", xmuxClient.XmuxConn.IsClosed(),
		", Running = ", xmuxClient.Running.Load(),
		", leftUsage = ", xmuxClient.leftUsage,
		", LeftRequests = ", xmuxClient.LeftRequests.Load(),
		", UnreusableAt = ", xmuxClient.UnreusableAt)
	xmuxClient.NotUsed.Store(true)
	xmuxClient.maybeClose()
	copy(m.xmuxClients[i:], m.xmuxClients[i+1:])
	m.xmuxClients[len(m.xmuxClients)-1] = nil
	m.xmuxClients = m.xmuxClients[:len(m.xmuxClients)-1]
}

func (m *XmuxManager) getXmuxClient(ctx context.Context, create bool) *XmuxClient {
	// Fast path for the overwhelmingly common one-client pool. It avoids the
	// rotating-cursor arithmetic and the outer loop while preserving every
	// admission condition from the general path.
	if n := len(m.xmuxClients); n == 1 && (m.connections == 0 || n >= int(m.connections)) {
		xmuxClient := m.xmuxClients[0]
		if (m.concurrency <= 0 || xmuxClient.Running.Load() < m.concurrency) &&
			xmuxClient.leftUsage != 0 && xmuxClient.LeftRequests.Load() > 0 &&
			(xmuxClient.UnreusableAt == (time.Time{}) || !time.Now().After(xmuxClient.UnreusableAt)) &&
			!xmuxClient.XmuxConn.IsClosed() {
			if xmuxClient.leftUsage > 0 {
				xmuxClient.leftUsage -= 1
			}
			return xmuxClient
		}
	}

outer:
	for {
		n := len(m.xmuxClients)
		if n == 0 {
			if !create {
				return nil
			}
			errors.LogDebug(ctx, "XMUX: creating xmuxClient because xmuxClients is empty")
			return m.newXmuxClient()
		}

		if create && m.connections > 0 && n < int(m.connections) {
			errors.LogDebug(ctx, "XMUX: creating xmuxClient because maxConnections was not hit, xmuxClients = ", n)
			return m.newXmuxClient()
		}

		// Probe from a rotating cursor instead of validating every client on
		// every acquisition. A healthy pool answers in O(1); an unhealthy
		// client is removed lazily and the search resumes at the new slice.
		start := m.next
		if start >= n {
			start = 0
		}
		for i := 0; i < n; i++ {
			idx := start + i
			if idx >= n {
				idx -= n
			}
			xmuxClient := m.xmuxClients[idx]
			if !m.isXmuxClientUsable(xmuxClient) {
				m.removeXmuxClient(ctx, idx)
				continue outer
			}
			if m.concurrency > 0 && xmuxClient.Running.Load() >= m.concurrency {
				continue
			}
			m.next = idx + 1
			if xmuxClient.leftUsage > 0 {
				xmuxClient.leftUsage -= 1
			}
			return xmuxClient
		}

		if !create {
			return nil
		}
		errors.LogDebug(ctx, "XMUX: creating xmuxClient because maxConcurrency was hit, xmuxClients = ", n)
		return m.newXmuxClient()
	}
}
