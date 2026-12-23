// Command chromecapture compares real Chrome's HTTP/2 connection behaviour
// with the Chromium-shaped client in this repository. It is an opt-in lab
// instrument, not a production server and not part of the default test suite.
package main

import (
	"encoding/binary"
	"fmt"
	"net"
	"sync"
	"time"
)

// Event is one observable boundary crossing. TLS lengths are ciphertext
// payload lengths (the five-byte TLS header is omitted); H2 lengths are frame
// payload lengths (the nine-byte H2 header is omitted). Payload bytes are
// deliberately not exported.
type Event struct {
	TNS      int64       `json:"t_ns"`
	Layer    string      `json:"layer"`
	Dir      string      `json:"dir,omitempty"`
	Kind     string      `json:"kind"`
	Len      int         `json:"len,omitempty"`
	Type     string      `json:"type,omitempty"`
	Flags    string      `json:"flags,omitempty"`
	RawFlags byte        `json:"raw_flags,omitempty"`
	Stream   uint32      `json:"stream,omitempty"`
	Code     string      `json:"code,omitempty"`
	Detail   string      `json:"detail,omitempty"`
	Settings [][2]uint32 `json:"settings,omitempty"`
	Headers  [][2]string `json:"headers,omitempty"`
	DataLen  int         `json:"data_len,omitempty"`
	Padding  int         `json:"padding,omitempty"`
}

type connTrace struct {
	ID     int
	Peer   string
	Label  string
	start  time.Time
	mu     sync.Mutex
	Events []Event
}

func newConnTrace(id int, peer string) *connTrace {
	return &connTrace{ID: id, Peer: peer, start: time.Now()}
}

func (t *connTrace) event(e Event) {
	t.mu.Lock()
	e.TNS = time.Since(t.start).Nanoseconds()
	t.Events = append(t.Events, e)
	t.mu.Unlock()
}

func (t *connTrace) note(kind, detail string) {
	t.event(Event{Layer: "note", Kind: kind, Detail: detail})
}

func (t *connTrace) mark(dir, kind, detail string) {
	t.event(Event{Layer: "mark", Dir: dir, Kind: kind, Detail: detail})
}

func (t *connTrace) setLabel(label string) {
	t.mu.Lock()
	t.Label = label
	t.mu.Unlock()
}

// tlsRecorder parses TLS record headers without keys. It sees record lengths
// only, including encrypted handshake records; phase marks identify the
// application-data window.
type tlsRecorder struct {
	trace *connTrace
	dir   string
	mu    sync.Mutex
	head  [5]byte
	hn    int
	rem   int
	rec   int
}

func (r *tlsRecorder) consume(p []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for len(p) > 0 {
		if r.hn < len(r.head) {
			n := copy(r.head[r.hn:], p)
			r.hn += n
			p = p[n:]
			if r.hn < len(r.head) {
				return
			}
			r.rec = int(binary.BigEndian.Uint16(r.head[3:5]))
			r.rem = r.rec
			r.trace.event(Event{Layer: "tls", Dir: r.dir, Kind: "record_header", Len: r.rec, Type: fmt.Sprintf("%d", r.head[0])})
			if r.rec == 0 {
				r.hn = 0
			}
			continue
		}
		n := min(r.rem, len(p))
		r.rem -= n
		p = p[n:]
		if r.rem == 0 {
			r.hn = 0
		}
	}
}

type rawRecorder struct {
	net.Conn
	in  *tlsRecorder
	out *tlsRecorder
}

func (c *rawRecorder) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.in.consume(p[:n])
	}
	return n, err
}

func (c *rawRecorder) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.out.consume(p[:n])
	}
	return n, err
}
