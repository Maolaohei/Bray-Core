package splithttp

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	neturl "net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apernet/quic-go/http3"
	"github.com/xtls/xray-core/common"
	"github.com/xtls/xray-core/common/buf"
	xctx "github.com/xtls/xray-core/common/ctx"
	"github.com/xtls/xray-core/common/errors"
	"github.com/xtls/xray-core/common/http2"
	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/netmon"
	"github.com/xtls/xray-core/common/signal/done"
)

// streamHeaderCache holds a bounded set of immutable http.Header maps for a
// stable (Config, URL, profile) stream request. Each slot uses its own repeat-x
// padding length in [From, To), selected by the shuffled padding ring's index;
// this keeps per-client memory bounded even when xmux creates many clients.
const streamHeaderCacheSlots = 64

type streamHeaderCache struct {
	url     string
	grpc    bool
	base    [2]atomic.Pointer[http.Header] // [0]=download, [1]=upload
	entries [2][streamHeaderCacheSlots]atomic.Pointer[http.Header]
}

var streamHeaderCacheSize = streamHeaderCacheSlots

// interface to abstract between use of browser dialer, vs net/http
type DialerClient interface {
	IsClosed() bool

	// ctx, url, sessionId, body, uploadOnly
	OpenStream(context.Context, string, string, io.Reader, bool) (io.ReadCloser, net.Addr, net.Addr, error)

	// ctx, url, sessionId, seqStr, body, contentLength
	PostPacket(context.Context, string, string, string, buf.MultiBuffer) error
}

type packetHTTPStatusError struct {
	code int
}

func (e *packetHTTPStatusError) Error() string {
	return fmt.Sprintf("bad status code: %d", e.code)
}

func (e *packetHTTPStatusError) StatusCode() int { return e.code }

// implements splithttp.DialerClient in terms of direct network connections
type DefaultDialerClient struct {
	ctx             context.Context
	cancel          context.CancelFunc
	transportConfig *Config
	client          *http.Client
	closed          atomic.Bool

	// Raw HTTP/1.1 connections for packet-up.
	uploadRawPool      *sync.Pool
	dialUploadConn     http2.DialFunc
	uploadBufPool      sync.Pool // *bytes.Buffer for serialized HTTP/1.1 packet-up requests
	uploadConnsMu      sync.Mutex
	uploadConns        []*H1Conn
	cachedPacketURL    string
	cachedPacketBase   string
	cachedPacketHost   string
	cachedPacketPrefix string
	cachedPacketQuery  string
	packetTemplate     atomic.Pointer[h1PacketTemplate]
	streamHeaders      atomic.Pointer[streamHeaderCache]
	// Non-zero enables Chromium-sized framing of stream-up/stream-one uploads.
	streamUploadChunk int
	streamFlushDelay  time.Duration
	streamChunkPolicy string // "chromium" selects bounded Chromium-shaped upload framing
	browser           http2.Browser
}

func (c *DefaultDialerClient) IsClosed() bool {
	return c.closed.Load()
}

func (c *DefaultDialerClient) canUseStreamHeaderFastPath() bool {
	cfg := c.transportConfig
	return len(cfg.Headers) == 0 &&
		!cfg.XPaddingObfsMode &&
		isRepeatX(PaddingMethod(cfg.XPaddingMethod)) &&
		(cfg.XPaddingBytes == nil || cfg.XPaddingBytes.To == 0) &&
		c.client.Jar == nil
}

func (c *DefaultDialerClient) getStreamHeader(rawURL string, hasBody bool, padLen int32) *http.Header {
	cache := c.streamHeaders.Load()
	if cache == nil || cache.url != rawURL {
		cache = &streamHeaderCache{
			url:  rawURL,
			grpc: c.browser == http2.Golang && !c.transportConfig.NoGRPCHeader,
		}
		c.streamHeaders.Store(cache)
	}
	profile := 0
	if hasBody {
		profile = 1
	}
	idx := int(padLen) & (streamHeaderCacheSlots - 1)
	if hdr := cache.entries[profile][idx].Load(); hdr != nil {
		return hdr
	}
	base := cache.base[profile].Load()
	if base == nil {
		h := c.transportConfig.GetRequestHeader()
		if hasBody && cache.grpc && h.Get("Content-Type") == "" {
			h.Set("Content-Type", "application/grpc")
		}
		cache.base[profile].Store(&h)
		base = &h
	}
	hdr := base.Clone()
	slotPadLen := int32(defaultXPaddingBytes.From) +
		int32(idx)*(int32(defaultXPaddingBytes.To)-int32(defaultXPaddingBytes.From))/streamHeaderCacheSlots
	if referer, ok := fastRefererURL(rawURL, "x_padding", repeatXAll[:slotPadLen]); !ok {
		return nil
	} else {
		hdr.Set("Referer", referer)
	}
	cache.entries[profile][idx].Store(&hdr)
	return &hdr
}

func (c *DefaultDialerClient) fillStreamRequestHeader(req *http.Request, rawURL, sessionId string, hasBody bool) {
	if sessionId == "" && c.canUseStreamHeaderFastPath() {
		if padLen, ok := c.transportConfig.fastPaddingLength(); ok {
			if hdr := c.getStreamHeader(rawURL, hasBody, padLen); hdr != nil {
				req.Header = *hdr
				return
			}
		}
	}
	c.transportConfig.fillStreamRequest(req, sessionId, "", c.browser)
}

func (c *DefaultDialerClient) OpenStream(ctx context.Context, url string, sessionId string, body io.Reader, uploadOnly bool) (wrc io.ReadCloser, remoteAddr, localAddr net.Addr, err error) {
	// this is done when the TCP/UDP connection to the server was established,
	// and we can unblock the Dial function and print correct net addresses in
	// logs
	gotConn := done.New()
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(connInfo httptrace.GotConnInfo) {
			remoteAddr = connInfo.Conn.RemoteAddr()
			localAddr = connInfo.Conn.LocalAddr()
			gotConn.Close()
		},
	})

	method := "GET" // stream-down
	if body != nil {
		method = c.transportConfig.GetNormalizedUplinkHTTPMethod() // stream-up/one
	}
	reqCtx, cancelReq := xctx.ContextWithParents(context.WithoutCancel(ctx), c.ctx)
	req, err := http.NewRequestWithContext(reqCtx, method, url, body)
	if err != nil {
		cancelReq()
		errors.LogInfoInner(ctx, err, "failed to create HTTP request for "+url)
		return nil, nil, nil, err
	}
	c.fillStreamRequestHeader(req, url, sessionId, body != nil)

	waitReadCloser := &WaitReadCloser{wait: done.New(), cancel: cancelReq}
	wrc = waitReadCloser
	go func() {
		resp, err := c.client.Do(req)
		if err != nil {
			if !uploadOnly { // stream-down is enough
				c.closed.Store(true)
				errors.LogInfoInner(ctx, err, "failed to "+method+" "+url)
			}
			gotConn.Close()
			common.Close(body)
			waitReadCloser.Close()
			return
		}
		if resp.StatusCode != 200 && !uploadOnly {
			errors.LogInfo(ctx, "unexpected status ", resp.StatusCode)
		}
		if resp.StatusCode != 200 || uploadOnly { // stream-up
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close() // if it is called immediately, the upload will be interrupted also
			common.Close(body)
			waitReadCloser.Close()
			return
		}
		waitReadCloser.Set(resp.Body)
	}()

	if netmon.Epoch() == 0 {
		<-gotConn.Wait()
		return
	}

	timer := time.NewTimer(openStreamConnectionTimeout)
	defer timer.Stop()
	select {
	case <-gotConn.Wait():
		return
	case <-timer.C:
		c.closed.Store(true)
		cancelReq()
		waitReadCloser.Close()
		errors.LogInfo(ctx, "xhttp: timed out waiting for connection")
		return nil, nil, nil, errors.New("xhttp: timeout waiting for connection")
	}
}

func (c *DefaultDialerClient) PostPacket(ctx context.Context, url string, sessionId string, seqStr string, payload buf.MultiBuffer) error {
	if data, ok := fastPacketUpPayload(payload); ok &&
		c.transportConfig.canUsePacketUpH1FastPath() &&
		isSafePacketPathSegment(sessionId) && isSafePacketPathSegment(seqStr) &&
		c.dialUploadConn != nil {
		if base, host, pathPrefix, query, ok := c.packetURLParts(url); ok {
			reqCtx, cancelReq := xctx.ContextWithParents(context.WithoutCancel(ctx), c.ctx)
			defer cancelReq()
			dialH1 := c.dialUploadConn
			if t, ok := c.client.Transport.(*http2.ALPNTransport); ok {
				var err error
				dialH1, err = t.HTTP1Dialer(reqCtx)
				if err != nil {
					c.closed.Store(true)
					return err
				}
			}
			if dialH1 != nil {
				requestBuff := c.acquireUploadRequestBuffer()
				defer c.releaseUploadRequestBuffer(requestBuff)
				reqURI := pathPrefix + sessionId + "/" + seqStr
				if query != "" {
					reqURI += "?" + query
				}
				tmpl := c.packetTemplate.Load()
				if tmpl == nil {
					tmpl = c.transportConfig.getPacketUpH1Template()
					c.packetTemplate.Store(tmpl)
				}
				c.transportConfig.writePacketUpH1Request(requestBuff, tmpl, c.transportConfig.GetNormalizedUplinkHTTPMethod(), base, reqURI, host, data)
				return c.writeH1UploadRequest(reqCtx, dialH1, requestBuff)
			}
		}
	}

	method := c.transportConfig.GetNormalizedUplinkHTTPMethod()
	reqCtx, cancelReq := xctx.ContextWithParents(context.WithoutCancel(ctx), c.ctx)
	defer cancelReq()
	req, err := http.NewRequestWithContext(reqCtx, method, url, nil)
	if err != nil {
		cancelReq()
		return err
	}
	c.transportConfig.FillPacketRequest(req, sessionId, seqStr, payload)

	dialH1 := c.dialUploadConn
	if t, ok := c.client.Transport.(*http2.ALPNTransport); ok {
		dialH1, err = t.HTTP1Dialer(req.Context())
		if err != nil {
			c.closed.Store(true)
			cancelReq()
			return err
		}
	}

	if dialH1 == nil {
		resp, err := c.client.Do(req)
		if err != nil {
			c.closed.Store(true)
			return err
		}

		io.Copy(io.Discard, resp.Body)
		defer resp.Body.Close()

		if resp.StatusCode != 200 {
			return &packetHTTPStatusError{code: resp.StatusCode}
		}
	} else {
		// HTTP/1.1 upload connections are pooled across PostPacket calls, so do not cancel reqCtx on return.
		// stringify the entire HTTP/1.1 request so it can be
		// safely retried. if instead req.Write is called multiple
		// times, the body is already drained after the first
		// request
		requestBuff := c.acquireUploadRequestBuffer()
		defer c.releaseUploadRequestBuffer(requestBuff)
		requestBuff.Grow(512 + int(req.ContentLength))
		common.Must(req.Write(requestBuff))
		return c.writeH1UploadRequest(reqCtx, dialH1, requestBuff)
	}
	return nil
}

func (c *DefaultDialerClient) writeH1UploadRequest(reqCtx context.Context, dialH1 http2.DialFunc, requestBuff *bytes.Buffer) error {
	var h1UploadConn *H1Conn

	for {
		h1UploadConn = c.takeUploadConn()
		newConnection := h1UploadConn == nil
		if newConnection {
			newConn, err := dialH1(reqCtx)
			if err != nil {
				return err
			}
			h1UploadConn = NewH1Conn(newConn)
		} else if h1UploadConn.UnreadedResponsesCount > 0 {
			statusCode, err := readH1Response(h1UploadConn.RespBufReader)
			if err != nil {
				c.closed.Store(true)
				return fmt.Errorf("error while reading response: %w", err)
			}
			h1UploadConn.UnreadedResponsesCount--
			if statusCode != 200 {
				return &packetHTTPStatusError{code: statusCode}
			}
		}

		_, err := h1UploadConn.Write(requestBuff.Bytes())
		// If the write failed, try another connection from the pool until
		// the write on a new connection fails. Failed writes to a pooled
		// connection are normal when it has been closed in the meantime.
		if err == nil {
			h1UploadConn.UnreadedResponsesCount++
			c.putUploadConn(h1UploadConn)
			return nil
		} else if newConnection {
			return err
		}
		h1UploadConn.Close()
	}
}

func fastPacketUpPayload(payload buf.MultiBuffer) ([]byte, bool) {
	if len(payload) != 1 || !payload[0].IsUnmanaged() {
		return nil, false
	}
	return payload[0].Bytes(), true
}

func isSafePacketPathSegment(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~' {
			continue
		}
		return false
	}
	return true
}

func (c *DefaultDialerClient) packetURLParts(rawURL string) (base, host, pathPrefix, query string, ok bool) {
	c.uploadConnsMu.Lock()
	if c.cachedPacketURL == rawURL {
		base, host, pathPrefix, query = c.cachedPacketBase, c.cachedPacketHost, c.cachedPacketPrefix, c.cachedPacketQuery
		c.uploadConnsMu.Unlock()
		return base, host, pathPrefix, query, true
	}
	c.uploadConnsMu.Unlock()

	u, err := neturl.Parse(rawURL)
	if err != nil || u.Host == "" {
		return "", "", "", "", false
	}
	base = u.Scheme + "://" + u.Host + u.EscapedPath()
	pathPrefix = u.EscapedPath()
	if pathPrefix == "" {
		pathPrefix = "/"
	}
	if pathPrefix[len(pathPrefix)-1] != '/' {
		pathPrefix += "/"
	}
	query = u.RawQuery

	c.uploadConnsMu.Lock()
	if c.cachedPacketURL != rawURL {
		c.cachedPacketURL = rawURL
		c.cachedPacketBase = base
		c.cachedPacketHost = u.Host
		c.cachedPacketPrefix = pathPrefix
		c.cachedPacketQuery = query
	}
	base, host, pathPrefix, query = c.cachedPacketBase, c.cachedPacketHost, c.cachedPacketPrefix, c.cachedPacketQuery
	c.uploadConnsMu.Unlock()
	return base, host, pathPrefix, query, true
}

func (c *DefaultDialerClient) takeUploadConn() *H1Conn {
	c.uploadConnsMu.Lock()
	defer c.uploadConnsMu.Unlock()
	n := len(c.uploadConns)
	if n == 0 {
		return nil
	}
	conn := c.uploadConns[n-1]
	c.uploadConns[n-1] = nil
	c.uploadConns = c.uploadConns[:n-1]
	return conn
}

func (c *DefaultDialerClient) putUploadConn(conn *H1Conn) {
	if c.closed.Load() {
		_ = conn.Close()
		return
	}
	c.uploadConnsMu.Lock()
	if !c.closed.Load() && len(c.uploadConns) < 16 {
		c.uploadConns = append(c.uploadConns, conn)
		c.uploadConnsMu.Unlock()
		return
	}
	c.uploadConnsMu.Unlock()
	_ = conn.Close()
}

// maxPooledUploadRequestBuffer avoids retaining unusually large packet
// buffers for the lifetime of the dialer; ordinary uploads reuse the same
// allocation.
const maxPooledUploadRequestBuffer = 128 << 10

func (c *DefaultDialerClient) acquireUploadRequestBuffer() *bytes.Buffer {
	if pooled, ok := c.uploadBufPool.Get().(*bytes.Buffer); ok && pooled != nil {
		pooled.Reset()
		return pooled
	}
	return new(bytes.Buffer)
}

func (c *DefaultDialerClient) releaseUploadRequestBuffer(requestBuff *bytes.Buffer) {
	if requestBuff != nil && requestBuff.Cap() <= maxPooledUploadRequestBuffer {
		requestBuff.Reset()
		c.uploadBufPool.Put(requestBuff)
	}
}

func (c *DefaultDialerClient) Close() error {
	c.closed.Store(true)
	if c.cancel != nil {
		c.cancel()
	}
	c.client.CloseIdleConnections()
	transport := c.client.Transport
	if h3Transport, ok := transport.(*http3.Transport); ok {
		h3Transport.Close()
	}
	c.streamHeaders.Store(nil)
	c.uploadConnsMu.Lock()
	conns := c.uploadConns
	c.uploadConns = nil
	c.uploadConnsMu.Unlock()
	for _, conn := range conns {
		if conn != nil {
			_ = conn.Close()
		}
	}
	return nil
}

type WaitReadCloser struct {
	wait   *done.Instance
	cancel context.CancelFunc
	reader atomic.Pointer[io.ReadCloser]
}

func (w *WaitReadCloser) Set(rc io.ReadCloser) {
	w.reader.Store(&rc)
	if w.wait.Done() {
		if p := w.reader.Swap(nil); p != nil {
			(*p).Close()
		}
	}
	w.wait.Close()
}

func (w *WaitReadCloser) Read(b []byte) (int, error) {
	rc := w.reader.Load()
	if rc == nil {
		<-w.wait.Wait()
		if rc = w.reader.Load(); rc == nil {
			return 0, io.ErrClosedPipe
		}
	}
	return (*rc).Read(b)
}

func (w *WaitReadCloser) Close() error {
	w.wait.Close()
	if w.cancel != nil {
		w.cancel()
	}
	if p := w.reader.Swap(nil); p != nil {
		return (*p).Close()
	}
	return nil
}
