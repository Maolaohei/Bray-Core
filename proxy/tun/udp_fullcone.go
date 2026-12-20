package tun

import (
	"context"
	"io"
	"net/netip"
	"sync"
	"time"

	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/common/errors"
	"github.com/xtls/xray-core/common/net"
)

// sub-handler specifically for udp connections under main handler
type udpConnectionHandler struct {
	sync.RWMutex

	udpConns map[netip.AddrPort]*udpConn
	// closed is set by closeAll; a packet that arrives after it opens no flow
	closed bool

	handleConnection func(conn net.Conn, dest net.Destination)
	writePacket      func(data []byte, src net.Destination, dst net.Destination) error
}

func newUdpConnectionHandler(handleConnection func(conn net.Conn, dest net.Destination), writePacket func(data []byte, src net.Destination, dst net.Destination) error) *udpConnectionHandler {
	handler := &udpConnectionHandler{
		udpConns:         make(map[netip.AddrPort]*udpConn),
		handleConnection: handleConnection,
		writePacket:      writePacket,
	}

	return handler
}

// HandlePacket handles UDP packets coming from tun, to forward to the dispatcher
// this custom handler support FullCone NAT of returning packets, binding connection only by the source addr:port
func (u *udpConnectionHandler) HandlePacket(src net.Destination, dst net.Destination, data *buf.Buffer) {
	srcAddr, ok := destAddrPort(src)
	if !ok {
		data.Release()
		return
	}
	dstAddr, ok := destAddrPort(dst)
	if !ok {
		data.Release()
		return
	}
	u.handlePacket(srcAddr, dstAddr, data)
}

// destAddrPort returns the canonical netip key of an IP destination.
func destAddrPort(d net.Destination) (netip.AddrPort, bool) {
	if d.Address == nil || !d.Address.Family().IsIP() {
		return netip.AddrPort{}, false
	}
	addr, ok := netip.AddrFromSlice(d.Address.IP())
	if !ok {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(addr.Unmap(), uint16(d.Port)), true
}

// udpDestination turns a netip address back into the net.Destination that the
// dispatcher and the connection handler use.
func udpDestination(addr netip.AddrPort) net.Destination {
	return net.UDPDestination(net.IPAddressFromAddr(addr.Addr()), net.Port(addr.Port()))
}

// handlePacket is the netip fast path of HandlePacket. The stack reads packet
// addresses as netip and does not need to build a net.Destination for the source
// just to look its flow up. Only the destination pointer saved in the buffer is
// built per packet, because callers may change *data.UDP.
func (u *udpConnectionHandler) handlePacket(src, dst netip.AddrPort, data *buf.Buffer) {
	src = netip.AddrPortFrom(src.Addr().Unmap(), src.Port())
	dst = netip.AddrPortFrom(dst.Addr().Unmap(), dst.Port())
	dstDest := udpDestination(dst)
	data.UDP = &dstDest

	u.RLock()
	conn, found := u.udpConns[src]
	if found {
		if !conn.queue.push(data) {
			errors.LogDebug(context.Background(), "drop udp with size ", data.Len(), " to ", dstDest.NetAddr(), " original ", conn.dst.NetAddr(), " > queue full")
			data.Release()
		}
		u.RUnlock()
		return
	}
	u.RUnlock()

	u.Lock()
	defer u.Unlock()

	if u.closed {
		data.Release()
		return
	}
	conn, found = u.udpConns[src]
	if !found {
		conn = &udpConn{handler: u, queue: newPacketQueue(udpQueueLimit), src: udpDestination(src), dst: dstDest, srcKey: src}
		u.udpConns[src] = conn

		go u.handleConnection(conn, dstDest)
	}

	// queue the packet for the reader of the connection, or discard it
	if !conn.queue.push(data) {
		errors.LogDebug(context.Background(), "drop udp with size ", data.Len(), " to ", dstDest.NetAddr(), " original ", conn.dst.NetAddr(), " > queue full 2")
		data.Release()
	}
}

// closeAll ends every UDP flow and takes no new ones: the readers get EOF, so the dispatch of each flow
// returns and lets go of its outbound. Called when the stack closes; without it an inbound's UDP flows,
// and whatever carries them, outlive the instance.
func (u *udpConnectionHandler) closeAll() {
	u.Lock()
	u.closed = true
	conns := make([]*udpConn, 0, len(u.udpConns))
	for _, c := range u.udpConns {
		conns = append(conns, c)
	}
	u.udpConns = make(map[netip.AddrPort]*udpConn)
	u.Unlock()
	for _, c := range conns {
		c.queue.close()
	}
}

func (u *udpConnectionHandler) connectionFinished(conn *udpConn) {
	u.Lock()
	// Close runs twice per flow; a newer conn may already own this src.
	if u.udpConns[conn.srcKey] == conn {
		delete(u.udpConns, conn.srcKey)
		conn.queue.close()
	}
	u.Unlock()
}

// udp connection abstraction
type udpConn struct {
	handler *udpConnectionHandler

	queue *packetQueue
	src   net.Destination
	dst   net.Destination
	// srcKey is the flow key of src in the handler's table.
	srcKey netip.AddrPort
}

func (c *udpConn) ReadMultiBuffer() (buf.MultiBuffer, error) {
	b, ok := c.queue.pop()
	if !ok {
		return nil, io.EOF
	}
	return buf.MultiBuffer{b}, nil
}

// Read packets from the connection
func (c *udpConn) Read(p []byte) (int, error) {
	b, ok := c.queue.pop()
	if !ok {
		return 0, io.EOF
	}
	defer b.Release()
	n := copy(p, b.Bytes())
	if n != int(b.Len()) {
		return 0, io.ErrShortBuffer
	}
	return n, nil
}

func (c *udpConn) WriteMultiBuffer(mb buf.MultiBuffer) error {
	for i, b := range mb {
		dst := c.dst
		if b.UDP != nil {
			if b.UDP.Address.Family().IsDomain() {
				errors.LogError(context.Background(), "impossible domain packet ", b.UDP, " reply via original target ", dst)
			} else {
				dst = *b.UDP
			}
		}
		err := c.handler.writePacket(b.Bytes(), dst, c.src)
		if err != nil {
			buf.ReleaseMulti(mb[i:])
			return err
		}
		b.Release()
	}
	return nil
}

// Write returning packets back
func (c *udpConn) Write(p []byte) (int, error) {
	// sending packets back mean sending payload with source/destination reversed
	err := c.handler.writePacket(p, c.dst, c.src)
	if err != nil {
		return 0, err
	}

	return len(p), nil
}

func (c *udpConn) Close() error {
	c.handler.connectionFinished(c)

	return nil
}

func (c *udpConn) LocalAddr() net.Addr {
	return c.dst.RawNetAddr()
}

func (c *udpConn) RemoteAddr() net.Addr {
	return c.src.RawNetAddr()
}

func (c *udpConn) SetDeadline(t time.Time) error {
	return nil
}

func (c *udpConn) SetReadDeadline(t time.Time) error {
	return nil
}

func (c *udpConn) SetWriteDeadline(t time.Time) error {
	return nil
}

// udpQueueLimit bounds the packets waiting for one UDP flow; more are dropped.
const udpQueueLimit = 1024

// packetQueue holds the packets waiting for one UDP flow. Unlike a buffered
// channel of the same bound it only allocates for packets actually queued, so
// the many idle flows kept until the idle timeout cost next to nothing.
type packetQueue struct {
	mu     sync.Mutex
	head   *buf.Buffer
	items  []*buf.Buffer
	limit  int
	notify chan struct{}
	closed bool
}

func newPacketQueue(limit int) *packetQueue {
	return &packetQueue{limit: limit, notify: make(chan struct{}, 1)}
}

// push queues b and reports whether it was accepted.
func (q *packetQueue) push(b *buf.Buffer) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := len(q.items)
	if q.head != nil {
		n++
	}
	if q.closed || n >= q.limit {
		return false
	}
	if q.head == nil {
		q.head = b
	} else {
		q.items = append(q.items, b)
	}
	select {
	case q.notify <- struct{}{}:
	default:
	}
	return true
}

// pop blocks until a packet is queued or the queue is closed and drained.
func (q *packetQueue) pop() (*buf.Buffer, bool) {
	for {
		q.mu.Lock()
		if q.head != nil {
			b := q.head
			if len(q.items) > 0 {
				q.head = q.items[0]
				q.items[0] = nil
				q.items = q.items[1:]
				if len(q.items) == 0 {
					q.items = nil
				}
			} else {
				q.head = nil
			}
			q.mu.Unlock()
			return b, true
		}
		if q.closed {
			q.mu.Unlock()
			return nil, false
		}
		q.mu.Unlock()
		<-q.notify
	}
}

func (q *packetQueue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.closed {
		q.closed = true
		close(q.notify)
	}
}
