package splithttp

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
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
	uploadRawPool  *sync.Pool
	dialUploadConn http2.DialFunc
	uploadBufPool  sync.Pool // *bytes.Buffer for serialized HTTP/1.1 packet-up requests
	// Non-zero enables Chromium-sized framing of stream-up/stream-one uploads.
	streamUploadChunk int
	streamFlushDelay  time.Duration
	streamChunkPolicy string // "chromium" selects bounded Chromium-shaped upload framing
	browser           http2.Browser
}

func (c *DefaultDialerClient) IsClosed() bool {
	return c.closed.Load()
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
	c.transportConfig.fillStreamRequest(req, sessionId, "", c.browser)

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
	method := c.transportConfig.GetNormalizedUplinkHTTPMethod()
	reqCtx, cancelReq := xctx.ContextWithParents(context.WithoutCancel(ctx), c.ctx)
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
		defer cancelReq()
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

		var uploadConn any
		var h1UploadConn *H1Conn

		for {
			uploadConn = c.uploadRawPool.Get()
			newConnection := uploadConn == nil
			if newConnection {
				newConn, err := dialH1(reqCtx)
				if err != nil {
					return err
				}
				h1UploadConn = NewH1Conn(newConn)
				uploadConn = h1UploadConn
			} else {
				h1UploadConn = uploadConn.(*H1Conn)

				// TODO: Replace 0 here with a config value later
				// Or add some other condition for optimization purposes
				if h1UploadConn.UnreadedResponsesCount > 0 {
					resp, err := http.ReadResponse(h1UploadConn.RespBufReader, req)
					if err != nil {
						c.closed.Store(true)
						return fmt.Errorf("error while reading response: %w", err)
					}
					io.Copy(io.Discard, resp.Body)
					defer resp.Body.Close()
					if resp.StatusCode != 200 {
						return &packetHTTPStatusError{code: resp.StatusCode}
					}
				}
			}

			_, err := h1UploadConn.Write(requestBuff.Bytes())
			// if the write failed, we try another connection from
			// the pool, until the write on a new connection fails.
			// failed writes to a pooled connection are normal when
			// the connection has been closed in the meantime.
			if err == nil {
				break
			} else if newConnection {
				return err
			}
		}

		c.uploadRawPool.Put(uploadConn)
	}

	return nil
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
	if c.cancel != nil {
		c.cancel()
	}
	c.client.CloseIdleConnections()
	transport := c.client.Transport
	if h3Transport, ok := transport.(*http3.Transport); ok {
		h3Transport.Close()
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
