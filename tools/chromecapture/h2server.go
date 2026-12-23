package main

import (
	"bytes"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xtls/xray-core/common/protocol/tls/cert"
	"golang.org/x/net/http2/hpack"
)

const (
	clientPreface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"
	frameData     = 0
	frameHeaders  = 1
	framePriority = 2
	frameRST      = 3
	frameSettings = 4
	framePush     = 5
	framePing     = 6
	frameGoAway   = 7
	frameWindow   = 8
	frameContinue = 9
)

type captureConfig struct {
	UploadBytes       int
	DownloadBytes     int
	DownloadChunk     int
	IdleMillis        int
	UploadChunk       int
	UploadGapMicros   int
	CancelReadBytes   int
	StreamChunkPolicy string
}

func (c captureConfig) withDefaults() captureConfig {
	if c.UploadBytes <= 0 {
		c.UploadBytes = 2 << 20
	}
	if c.DownloadBytes <= 0 {
		c.DownloadBytes = 16 << 20
	}
	if c.DownloadChunk <= 0 {
		c.DownloadChunk = 16375
	}
	if c.UploadChunk <= 0 {
		c.UploadChunk = 8192
	}
	if c.IdleMillis <= 0 {
		c.IdleMillis = 50000
	}
	if c.CancelReadBytes <= 0 {
		c.CancelReadBytes = 256 << 10
	}
	return c
}

type captureServer struct {
	ln       net.Listener
	cfg      captureConfig
	tlsCfg   *tls.Config
	pin      []byte
	nextID   atomic.Int64
	wg       sync.WaitGroup
	mu       sync.Mutex
	traces   []*connTrace
	conns    map[*h2Conn]struct{}
	closed   bool
	doneCh   chan struct{}
	doneOnce sync.Once
}

func newCaptureServer(cfg captureConfig) (*captureServer, error) {
	cfg = cfg.withDefaults()
	generated, hash := cert.MustGenerate(nil, cert.CommonName("localhost"), cert.DNSNames("localhost"))
	certPEM, keyPEM := generated.ToPEM()
	stdCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &captureServer{
		ln: ln, cfg: cfg, conns: make(map[*h2Conn]struct{}), pin: append([]byte(nil), hash[:]...), doneCh: make(chan struct{}),
		tlsCfg: &tls.Config{Certificates: []tls.Certificate{stdCert}, NextProtos: []string{"h2"}, MinVersion: tls.VersionTLS12},
	}
	s.wg.Add(1)
	go s.accept()
	return s, nil
}

func (s *captureServer) port() int { return s.ln.Addr().(*net.TCPAddr).Port }

func (s *captureServer) accept() {
	defer s.wg.Done()
	for {
		raw, err := s.ln.Accept()
		if err != nil {
			return
		}
		id := int(s.nextID.Add(1))
		tr := newConnTrace(id, raw.RemoteAddr().String())
		c := &h2Conn{srv: s, id: id, trace: tr, raw: raw, streams: make(map[uint32]*h2Stream)}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = raw.Close()
			return
		}
		s.traces = append(s.traces, tr)
		s.conns[c] = struct{}{}
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			c.serve()
			s.mu.Lock()
			delete(s.conns, c)
			s.mu.Unlock()
		}()
	}
}

func (s *captureServer) close() {
	s.mu.Lock()
	s.closed = true
	_ = s.ln.Close()
	for c := range s.conns {
		_ = c.raw.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *captureServer) snapshot() []*connTrace {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*connTrace, len(s.traces))
	copy(out, s.traces)
	return out
}

type h2Stream struct {
	id         uint32
	method     string
	path       string
	sendWindow int64
	recvBytes  int64
	recvEnded  bool
	reset      bool
	acked      bool
	role       string
}

type h2Conn struct {
	srv   *captureServer
	id    int
	trace *connTrace
	raw   net.Conn
	tls   *tls.Conn

	writeMu             sync.Mutex
	hpackEnc            *hpack.Encoder
	hencBuf             bytes.Buffer
	decoder             *hpack.Decoder
	pendingHeaderStream uint32
	pendingHeaderBlock  []byte

	flowMu       sync.Mutex
	flowCond     *sync.Cond
	closed       bool
	connSend     int64
	peerInitSend int64
	peerMaxFrame int
	streams      map[uint32]*h2Stream
}

func (c *h2Conn) serve() {
	tr := c.trace
	c.tls = tls.Server(&rawRecorder{
		Conn: c.raw,
		in:   &tlsRecorder{trace: tr, dir: "c2s"},
		out:  &tlsRecorder{trace: tr, dir: "s2c"},
	}, c.srv.tlsCfg)
	c.flowCond = sync.NewCond(&c.flowMu)
	c.connSend = 65535
	c.peerInitSend = 65535
	c.peerMaxFrame = 16384
	c.decoder = hpack.NewDecoder(65536, nil)
	c.hpackEnc = hpack.NewEncoder(&c.hencBuf)
	defer func() {
		_ = c.tls.Close()
		_ = c.raw.Close()
		c.flowMu.Lock()
		c.closed = true
		c.flowCond.Broadcast()
		c.flowMu.Unlock()
	}()
	_ = c.raw.SetDeadline(time.Now().Add(10 * time.Second))
	if err := c.tls.Handshake(); err != nil {
		tr.note("handshake_error", err.Error())
		return
	}
	_ = c.raw.SetDeadline(time.Time{})
	state := c.tls.ConnectionState()
	tr.mark("s2c", "handshake_done", fmt.Sprintf("tls=%#x alpn=%q cipher=%#x", state.Version, state.NegotiatedProtocol, state.CipherSuite))
	if state.NegotiatedProtocol != "h2" {
		tr.note("unexpected_alpn", state.NegotiatedProtocol)
		return
	}
	// Initial frames of Go 1.27's net/http HTTP/2 server, which is the peer
	// used by the patched XHTTP listener. Both real Chrome and our client see
	// the same peer settings.
	var settings bytes.Buffer
	for _, kv := range [][2]uint32{{5, 1 << 20}, {3, 250}, {6, 1048896}, {1, 4096}, {4, 1 << 20}, {8, 1}} {
		_ = binary.Write(&settings, binary.BigEndian, uint16(kv[0]))
		_ = binary.Write(&settings, binary.BigEndian, kv[1])
	}
	if err := c.writeFrame(frameSettings, 0, 0, settings.Bytes()); err != nil {
		tr.note("write_initial_settings_error", err.Error())
		return
	}
	if err := c.writeFrame(frameWindow, 0, 0, u32((1<<20)-65535)); err != nil {
		tr.note("write_initial_window_error", err.Error())
		return
	}
	c.readLoop()
}

func u32(v uint32) []byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	return b[:]
}

func (c *h2Conn) writeFrameLocked(typ, flags byte, stream uint32, payload []byte) error {
	if len(payload) > 0xffffff {
		return errors.New("frame payload too large")
	}
	frame := make([]byte, 9+len(payload))
	frame[0] = byte(len(payload) >> 16)
	frame[1] = byte(len(payload) >> 8)
	frame[2] = byte(len(payload))
	frame[3] = typ
	frame[4] = flags
	binary.BigEndian.PutUint32(frame[5:9], stream&0x7fffffff)
	copy(frame[9:], payload)
	_, err := c.tls.Write(frame)
	if err != nil {
		c.trace.event(Event{Layer: "h2", Dir: "s2c", Kind: "write_error", Type: frameTypeName(typ), Stream: stream, Detail: err.Error()})
	}
	return err
}

func (c *h2Conn) writeFrame(typ, flags byte, stream uint32, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.writeFrameLocked(typ, flags, stream, payload)
}

func (c *h2Conn) writeHeaders(stream uint32, end bool, fields ...hpack.HeaderField) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.hencBuf.Reset()
	for _, f := range fields {
		if err := c.hpackEnc.WriteField(f); err != nil {
			return err
		}
	}
	block := append([]byte(nil), c.hencBuf.Bytes()...)
	var flags byte = 0x4
	if end {
		flags |= 0x1
	}
	return c.writeFrameLocked(frameHeaders, flags, stream, block)
}

func (c *h2Conn) writeStatus(stream uint32, end bool) error {
	return c.writeHeaders(stream, end, hpack.HeaderField{Name: ":status", Value: "200"})
}

func frameTypeName(t byte) string {
	switch t {
	case frameData:
		return "DATA"
	case frameHeaders:
		return "HEADERS"
	case framePriority:
		return "PRIORITY"
	case frameRST:
		return "RST_STREAM"
	case frameSettings:
		return "SETTINGS"
	case framePush:
		return "PUSH_PROMISE"
	case framePing:
		return "PING"
	case frameGoAway:
		return "GOAWAY"
	case frameWindow:
		return "WINDOW_UPDATE"
	case frameContinue:
		return "CONTINUATION"
	default:
		return fmt.Sprintf("FRAME_%d", t)
	}
}

func flagNames(typ, flags byte) string {
	var names []string
	switch typ {
	case frameSettings, framePing:
		if flags&1 != 0 {
			names = append(names, "ACK")
		}
	case frameData, frameHeaders:
		if flags&1 != 0 {
			names = append(names, "END_STREAM")
		}
		if flags&8 != 0 {
			names = append(names, "PADDED")
		}
	}
	if typ == frameHeaders || typ == frameContinue {
		if flags&4 != 0 {
			names = append(names, "END_HEADERS")
		}
		if typ == frameHeaders && flags&8 != 0 {
			names = append(names, "PADDED")
		}
		if typ == frameHeaders && flags&0x20 != 0 {
			names = append(names, "PRIORITY")
		}
	}
	return strings.Join(names, "|")
}

func errorCodeName(code uint32) string {
	switch code {
	case 0:
		return "NO_ERROR"
	case 1:
		return "PROTOCOL_ERROR"
	case 2:
		return "INTERNAL_ERROR"
	case 3:
		return "FLOW_CONTROL_ERROR"
	case 4:
		return "SETTINGS_TIMEOUT"
	case 5:
		return "STREAM_CLOSED"
	case 6:
		return "FRAME_SIZE_ERROR"
	case 7:
		return "REFUSED_STREAM"
	case 8:
		return "CANCEL"
	case 9:
		return "COMPRESSION_ERROR"
	case 10:
		return "CONNECT_ERROR"
	case 11:
		return "ENHANCE_YOUR_CALM"
	case 12:
		return "INADEQUATE_SECURITY"
	case 13:
		return "HTTP_1_1_REQUIRED"
	default:
		return fmt.Sprintf("ERROR_%d", code)
	}
}

func (c *h2Conn) readLoop() {
	var buf []byte
	prefaceDone := false
	readBuf := make([]byte, 64<<10)
	for {
		n, err := c.tls.Read(readBuf)
		if n > 0 {
			buf = append(buf, readBuf[:n]...)
			if !prefaceDone {
				if len(buf) < len(clientPreface) {
					continue
				}
				if string(buf[:len(clientPreface)]) != clientPreface {
					c.trace.note("bad_preface", fmt.Sprintf("%q", buf[:len(clientPreface)]))
					return
				}
				buf = buf[len(clientPreface):]
				prefaceDone = true
			}
			for len(buf) >= 9 {
				length := int(buf[0])<<16 | int(buf[1])<<8 | int(buf[2])
				if len(buf) < 9+length {
					break
				}
				frame := append([]byte(nil), buf[:9+length]...)
				buf = buf[9+length:]
				if err := c.processFrame(frame); err != nil {
					c.trace.note("frame_error", err.Error())
					return
				}
			}
		}
		if err != nil {
			kind := "read_end"
			if !errors.Is(err, io.EOF) {
				kind = "read_error"
			}
			c.trace.event(Event{Layer: "note", Kind: kind, Detail: err.Error()})
			return
		}
	}
}

func (c *h2Conn) processFrame(frame []byte) error {
	length := len(frame) - 9
	typ, flags := frame[3], frame[4]
	streamID := binary.BigEndian.Uint32(frame[5:9]) & 0x7fffffff
	payload := frame[9:]
	ev := Event{Layer: "h2", Dir: "c2s", Kind: "frame", Type: frameTypeName(typ), Flags: flagNames(typ, flags), RawFlags: flags, Len: length, Stream: streamID}
	var controlWrites [][2]interface{}
	switch typ {
	case frameData:
		actual := payload
		if flags&8 != 0 && len(payload) > 0 {
			pad := int(payload[0])
			if pad+1 > len(payload) {
				return errors.New("invalid DATA padding")
			}
			ev.Padding = pad
			actual = payload[1 : len(payload)-pad]
		}
		ev.DataLen = len(actual)
		c.flowMu.Lock()
		st := c.streams[streamID]
		if st != nil {
			st.recvBytes += int64(len(actual))
		}
		c.flowMu.Unlock()
		// The lab server consumes as it reads and refunds both windows. It
		// does this identically for Chrome and the implementation under test.
		if length > 0 && !strings.Contains(stPath(st), "cancel") {
			controlWrites = append(controlWrites,
				[2]interface{}{streamID, u32(uint32(length))},
				[2]interface{}{uint32(0), u32(uint32(length))})
		}
		if st != nil {
			c.maybeAck(st)
		}
		if flags&1 != 0 {
			c.endRequest(streamID)
		}
	case frameHeaders:
		block := payload
		start, end := 0, len(block)
		if flags&8 != 0 {
			if len(block) == 0 || int(block[0])+1 > len(block) {
				return errors.New("invalid HEADERS padding")
			}
			start++
			end -= int(block[0])
		}
		if flags&0x20 != 0 {
			start += 5
		}
		if start > end {
			return errors.New("invalid HEADERS priority")
		}
		block = block[start:end]
		c.pendingHeaderStream = streamID
		c.pendingHeaderBlock = append(c.pendingHeaderBlock[:0], block...)
		if flags&4 != 0 {
			if err := c.decodeRequestHeaders(&ev, streamID); err != nil {
				return err
			}
		}
		if flags&1 != 0 {
			c.endRequest(streamID)
		}
	case frameContinue:
		if streamID != c.pendingHeaderStream {
			return errors.New("CONTINUATION stream mismatch")
		}
		c.pendingHeaderBlock = append(c.pendingHeaderBlock, payload...)
		if flags&4 != 0 {
			if err := c.decodeRequestHeaders(&ev, streamID); err != nil {
				return err
			}
		}
	case framePriority:
		if len(payload) != 5 {
			return errors.New("invalid PRIORITY length")
		}
		ev.Detail = fmt.Sprintf("dep=%d exclusive=%v weight=%d", binary.BigEndian.Uint32(payload[:4])&0x7fffffff, payload[0]&0x80 != 0, payload[4]+1)
	case frameRST:
		if len(payload) != 4 {
			return errors.New("invalid RST_STREAM length")
		}
		ev.Code = errorCodeName(binary.BigEndian.Uint32(payload))
		c.flowMu.Lock()
		if st := c.streams[streamID]; st != nil {
			st.reset = true
		}
		c.flowCond.Broadcast()
		c.flowMu.Unlock()
	case frameSettings:
		if flags&1 != 0 {
			if len(payload) != 0 {
				return errors.New("SETTINGS ACK with payload")
			}
		} else {
			if len(payload)%6 != 0 {
				return errors.New("invalid SETTINGS length")
			}
			for i := 0; i < len(payload); i += 6 {
				id := binary.BigEndian.Uint16(payload[i : i+2])
				val := binary.BigEndian.Uint32(payload[i+2 : i+6])
				ev.Settings = append(ev.Settings, [2]uint32{uint32(id), val})
				c.applyPeerSetting(id, val)
			}
		}
	case framePush:
		return errors.New("client sent PUSH_PROMISE")
	case framePing:
		if len(payload) != 8 {
			return errors.New("invalid PING length")
		}
		ev.Detail = hex.EncodeToString(payload)
		if flags&1 == 0 {
			controlWrites = append(controlWrites, [2]interface{}{uint32(0), append([]byte(nil), payload...)})
			// Encode the ACK flag separately below.
		}
	case frameGoAway:
		if len(payload) < 8 {
			return errors.New("invalid GOAWAY length")
		}
		ev.Stream = binary.BigEndian.Uint32(payload[:4]) & 0x7fffffff
		ev.Code = errorCodeName(binary.BigEndian.Uint32(payload[4:8]))
		if len(payload) > 8 {
			ev.Detail = hex.EncodeToString(payload[8:])
		}
	case frameWindow:
		if len(payload) != 4 {
			return errors.New("invalid WINDOW_UPDATE length")
		}
		inc := binary.BigEndian.Uint32(payload) & 0x7fffffff
		ev.Detail = fmt.Sprintf("increment=%d", inc)
		c.flowMu.Lock()
		if streamID == 0 {
			c.connSend += int64(inc)
		} else if st := c.streams[streamID]; st != nil {
			st.sendWindow += int64(inc)
		}
		c.flowCond.Broadcast()
		c.flowMu.Unlock()
	}
	c.trace.event(ev)
	for _, w := range controlWrites {
		if typ == framePing {
			if err := c.writeFrame(framePing, 1, 0, w[1].([]byte)); err != nil {
				return err
			}
			continue
		}
		if err := c.writeFrame(frameWindow, 0, w[0].(uint32), w[1].([]byte)); err != nil {
			return err
		}
	}
	return nil
}

func (c *h2Conn) applyPeerSetting(id uint16, val uint32) {
	c.flowMu.Lock()
	defer c.flowMu.Unlock()
	switch id {
	case 4:
		delta := int64(val) - c.peerInitSend
		c.peerInitSend = int64(val)
		for _, st := range c.streams {
			st.sendWindow += delta
		}
	case 5:
		if val >= 16384 && val <= 1<<24 {
			c.peerMaxFrame = int(val)
		}
	}
	c.flowCond.Broadcast()
}

func (c *h2Conn) decodeRequestHeaders(ev *Event, streamID uint32) error {
	fields, err := c.decoder.DecodeFull(c.pendingHeaderBlock)
	if err != nil {
		return err
	}
	var method, path string
	for _, f := range fields {
		ev.Headers = append(ev.Headers, [2]string{f.Name, f.Value})
		switch f.Name {
		case ":method":
			method = f.Value
		case ":path":
			path = f.Value
		}
	}
	st := &h2Stream{id: streamID, method: method, path: path}
	c.flowMu.Lock()
	st.sendWindow = c.peerInitSend
	c.streams[streamID] = st
	c.flowMu.Unlock()
	role := c.srv.roleFor(method, path)
	st.role = role
	c.trace.note("request", fmt.Sprintf("stream=%d method=%s path=%s role=%s", streamID, method, path, role))
	switch role {
	case "page":
		c.sendPage(streamID)
	case "done":
		_ = c.writeStatus(streamID, true)
		c.srv.doneOnce.Do(func() { close(c.srv.doneCh) })
	case "upload":
		if method == "GET" {
			_ = c.writeStatus(streamID, false)
			return nil
		}
		if err := c.writeStatus(streamID, false); err != nil {
			return err
		}
	case "download-post", "download-get":
		if role == "download-get" && method != "GET" {
			return c.writeStatus(streamID, false)
		}
		if err := c.writeStatus(streamID, false); err != nil {
			return err
		}
		total := c.srv.cfg.DownloadBytes
		if strings.HasPrefix(path, "/idle") || strings.Contains(path, "idle") {
			total = 65536
		}
		if strings.HasPrefix(path, "/upload") {
			// A stream-up probe uses GET /upload/... for the separate download
			// stream. It needs the same small acknowledgement as a stream-one
			// response, not the bulk download.
			total = 32
		}
		go c.sendDownload(streamID, total, c.srv.cfg.DownloadChunk)
	}
	return nil
}

func (s *captureServer) roleFor(method, path string) string {
	p := strings.SplitN(path, "?", 2)[0]
	switch {
	case p == "/":
		return "page"
	case p == "/done":
		return "done"
	case strings.HasPrefix(p, "/upload"), strings.HasPrefix(p, "/cancelup"), strings.HasPrefix(p, "/chrome-upload"), strings.HasPrefix(p, "/chrome-cancel-upload"):
		if method == "GET" && strings.HasPrefix(p, "/upload") {
			return "download-post"
		}
		return "upload"
	case strings.HasPrefix(p, "/downloadup"), strings.HasPrefix(p, "/canceldownup"):
		if method == "GET" {
			return "download-get"
		}
		return "upload"
	case strings.HasPrefix(p, "/download"), strings.HasPrefix(p, "/canceldown"), strings.HasPrefix(p, "/idle"), strings.HasPrefix(p, "/chrome-download"), strings.HasPrefix(p, "/chrome-cancel-download"), strings.HasPrefix(p, "/chrome-idle"):
		if method == "GET" || strings.Contains(p, "one") || strings.HasPrefix(p, "/canceldown") || strings.HasPrefix(p, "/idle") || strings.HasPrefix(p, "/chrome-") {
			return "download-post"
		}
		return "download-post"
	default:
		return "unknown"
	}
}

func stPath(st *h2Stream) string {
	if st == nil {
		return ""
	}
	return st.path
}

func (c *h2Conn) sendPage(streamID uint32) {
	html := chromePageHTML(c.srv.cfg)
	_ = c.writeHeaders(streamID, false,
		hpack.HeaderField{Name: ":status", Value: "200"},
		hpack.HeaderField{Name: "content-type", Value: "text/html; charset=utf-8"},
		hpack.HeaderField{Name: "cache-control", Value: "no-store"})
	for off := 0; off < len(html); off += 16000 {
		end := min(off+16000, len(html))
		flags := byte(0)
		if end == len(html) {
			flags = 1
		}
		_ = c.writeFrame(frameData, flags, streamID, []byte(html[off:end]))
	}
}

func (c *h2Conn) maybeAck(st *h2Stream) {
	if st.acked || st.method != "POST" || !strings.HasPrefix(st.path, "/") {
		return
	}
	// Cancellation probes deliberately receive no acknowledgement; the
	// client should abort while the server is still consuming upload bytes.
	if strings.Contains(st.path, "cancel") || strings.HasPrefix(st.path, "/uploadup") {
		return
	}
	c.flowMu.Lock()
	enough := st.recvBytes >= int64(c.srv.cfg.UploadBytes)
	first := !st.acked && enough
	if first {
		st.acked = true
	}
	c.flowMu.Unlock()
	if !first {
		return
	}
	go func() {
		// 32 bytes of synthetic acknowledgement; no application payload from
		// the upload is reflected. Flow control is respected.
		if n := c.reserveSend(st.id, 32); n > 0 {
			_ = c.writeFrame(frameData, 0, st.id, make([]byte, n))
		}
	}()
}

func (c *h2Conn) endRequest(streamID uint32) {
	c.flowMu.Lock()
	st := c.streams[streamID]
	if st == nil {
		c.flowMu.Unlock()
		return
	}
	st.recvEnded = true
	acked := st.acked
	st.acked = true
	method := st.method
	role := st.role
	c.flowMu.Unlock()
	if method == "POST" && role == "upload" && !strings.Contains(st.path, "cancel") {
		// Chrome's fetch closes its request stream after its finite producer.
		// The XHTTP stream modes keep their tunnel body open, so this end is
		// only expected for the real browser uploads.
		if acked || strings.Contains(st.path, "/chrome-") {
			go func() {
				if n := c.reserveSend(streamID, 32); n > 0 {
					_ = c.writeFrame(frameData, 0, streamID, make([]byte, n))
				}
				_ = c.writeFrame(frameData, 1, streamID, nil)
			}()
		}
	}
}

func (c *h2Conn) reserveSend(streamID uint32, want int) int {
	c.flowMu.Lock()
	defer c.flowMu.Unlock()
	for {
		if c.closed {
			return 0
		}
		st := c.streams[streamID]
		if st == nil || st.reset {
			return 0
		}
		if c.connSend > 0 && st.sendWindow > 0 {
			n := int64(want)
			n = min(n, c.connSend, st.sendWindow)
			if n <= 0 {
				return 0
			}
			c.connSend -= n
			st.sendWindow -= n
			return int(n)
		}
		c.flowCond.Wait()
	}
}

func (c *h2Conn) sendDownload(streamID uint32, total, chunk int) {
	remaining := total
	for remaining > 0 {
		want := min(chunk, remaining)
		n := c.reserveSend(streamID, want)
		if n <= 0 {
			return
		}
		flags := byte(0)
		if n == remaining {
			flags = 1
		}
		if err := c.writeFrame(frameData, flags, streamID, make([]byte, n)); err != nil {
			return
		}
		remaining -= n
	}
}
