package splithttp

import (
	"context"
	gotls "crypto/tls"
	stderrors "errors"
	"fmt"
	"io"
	stdnet "net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apernet/quic-go"
	"github.com/apernet/quic-go/http3"
	"github.com/xtls/xray-core/common"
	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/common/errors"
	"github.com/xtls/xray-core/common/http2"
	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/netmon"
	"github.com/xtls/xray-core/common/pipe"
	"github.com/xtls/xray-core/common/signal/done"
	"github.com/xtls/xray-core/transport/internet"
	"github.com/xtls/xray-core/transport/internet/browser_dialer"
	"github.com/xtls/xray-core/transport/internet/hysteria/congestion"
	"github.com/xtls/xray-core/transport/internet/hysteria/congestion/bbr"
	"github.com/xtls/xray-core/transport/internet/reality"
	"github.com/xtls/xray-core/transport/internet/stat"
	"github.com/xtls/xray-core/transport/internet/tls"
)

const (
	defaultH2ReadIdleTimeout          = 10 * time.Second
	defaultHTTP1ResponseHeaderTimeout = 10 * time.Second
	uploadPacketMaxAttempts           = 3
)

var (
	openStreamConnectionTimeout = 8 * time.Second
	uploadPacketRetryDelay      = 200 * time.Millisecond
)

type dialerConf struct {
	net.Destination
	*internet.MemoryStreamConfig
}

type dialer struct {
	ctx      context.Context
	settings *internet.MemoryStreamConfig

	mu     sync.Mutex
	closed bool
	xmux   map[dialerConf]*XmuxManager

	netmonCancel func()
}

func NewDialer(ctx context.Context, streamSettings *internet.MemoryStreamConfig) (internet.Dialer, error) {
	d := &dialer{
		ctx:      ctx,
		settings: streamSettings,
		xmux:     make(map[dialerConf]*XmuxManager),
	}
	d.netmonCancel = netmon.Subscribe(d.resetXmux)
	return d, nil
}

func (d *dialer) Close() error {
	if d.netmonCancel != nil {
		d.netmonCancel()
		d.netmonCancel = nil
	}

	d.mu.Lock()
	d.closed = true
	managers := d.xmux
	d.xmux = nil
	var clients []*XmuxClient
	for _, m := range managers {
		clients = append(clients, m.detachClients()...)
	}
	d.mu.Unlock()

	closeXmuxClients(clients)
	return nil
}

// resetXmux drops all pooled XHTTP clients after a host network change.
// Sockets created on the old network may be black-holed until their kernel
// timeout; never hand them out for new streams.
func (d *dialer) resetXmux() {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	managers := d.xmux
	d.xmux = make(map[dialerConf]*XmuxManager)
	var clients []*XmuxClient
	for _, m := range managers {
		clients = append(clients, m.detachClients()...)
	}
	d.mu.Unlock()

	closeXmuxClients(clients)
}

func (d *dialer) getHTTPClient(ctx context.Context, dest net.Destination, streamSettings *internet.MemoryStreamConfig) (DialerClient, *XmuxClient, error) {
	realityConfig := reality.ConfigFromStreamSettings(streamSettings)

	if browser_dialer.HasBrowserDialer() && realityConfig == nil {
		return &BrowserDialerClient{transportConfig: streamSettings.ProtocolSettings.(*Config)}, nil, nil
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.ctx.Err(); err != nil {
		return nil, nil, err
	}
	if d.closed {
		return nil, nil, errors.New("XHTTP dialer closed")
	}

	key := dialerConf{dest, streamSettings}
	xmuxManager, found := d.xmux[key]
	if !found {
		transportConfig := streamSettings.ProtocolSettings.(*Config)
		var xmuxConfig XmuxConfig
		if transportConfig.Xmux != nil {
			xmuxConfig = *transportConfig.Xmux
		}

		var h2Config *http.HTTP2Config
		h2Options := H2Options{Browser: H2BrowserAuto}
		tlsConfig := tls.ConfigFromStreamSettings(streamSettings)
		version := decideHTTPVersion(tlsConfig, realityConfig)
		resolvedBrowser := http2.Golang
		if version == "2" || version == "auto" {
			var err error
			h2Config, h2Options, err = DecodeH2Params(transportConfig.H2Params)
			if err != nil {
				return nil, nil, err
			}
			resolvedBrowser, err = ResolveH2Browser(h2Options.Browser, tlsConfig, realityConfig)
			if err != nil {
				return nil, nil, errors.New("inconsistent XHTTP TLS/HTTP2 profile").Base(err)
			}
		}

		xmuxManager = NewXmuxManager(xmuxConfig, func() XmuxConn {
			return createHTTPClient(d.ctx, dest, streamSettings, h2Config, h2Options, resolvedBrowser)
		})
		d.xmux[key] = xmuxManager
	}

	xmuxClient := xmuxManager.GetXmuxClient(ctx)
	return xmuxClient.XmuxConn.(DialerClient), xmuxClient, nil
}

func decideHTTPVersion(tlsConfig *tls.Config, realityConfig *reality.Config) string {
	if realityConfig != nil {
		return "2"
	}
	if tlsConfig == nil {
		return "1.1"
	}
	if len(tlsConfig.NextProtocol) == 1 {
		switch tlsConfig.NextProtocol[0] {
		case "h3":
			return "3"
		case "http/1.1":
			if tls.GetFingerprint(tlsConfig.Fingerprint) == nil { // uTLS may offer h2 even when only HTTP/1.1 is configured.
				return "1.1"
			}
		}
	}

	return "auto"
}

func createHTTPClient(parentCtx context.Context, dest net.Destination, streamSettings *internet.MemoryStreamConfig, h2Config *http.HTTP2Config, h2Options H2Options, resolvedBrowser http2.Browser) DialerClient {
	tlsConfig := tls.ConfigFromStreamSettings(streamSettings)
	realityConfig := reality.ConfigFromStreamSettings(streamSettings)

	httpVersion := decideHTTPVersion(tlsConfig, realityConfig)
	if httpVersion == "3" {
		dest.Network = net.Network_UDP // better to keep this line
	}

	var gotlsConfig *gotls.Config
	if tlsConfig != nil {
		gotlsConfig = tlsConfig.GetTLSConfig(tls.WithDestination(dest))
	}

	// resolvedBrowser is either explicit h2Browser or inferred from the TLS/REALITY
	// fingerprint by ResolveH2Browser. Keep that profile and only pair the non-Chromium
	// profiles with their special User-Agent.
	browser := resolvedBrowser
	transportConfig := streamSettings.ProtocolSettings.(*Config)
	if userAgent := h2BrowserUserAgent(browser); userAgent != "" && httpVersion != "3" {
		transportConfig = transportConfig.withUserAgent(userAgent)
	}

	dialContext := func(ctxInner context.Context) (net.Conn, error) {
		conn, err := streamSettings.FinalMask.DialTCP(ctxInner, dest)
		if err != nil {
			return nil, err
		}

		if realityConfig != nil {
			return reality.UClient(conn, realityConfig, ctxInner, dest)
		}

		if gotlsConfig != nil {
			if fingerprint := tls.GetFingerprint(tlsConfig.Fingerprint); fingerprint != nil {
				conn = tls.UClient(conn, gotlsConfig, fingerprint)
			} else {
				conn = tls.Client(conn, gotlsConfig)
			}
			handshakeCtx, cancel := context.WithTimeout(ctxInner, 10*time.Second)
			defer cancel()
			if err := conn.(tls.Interface).HandshakeContext(handshakeCtx); err != nil {
				_ = conn.Close()
				return nil, err
			}
		}

		return conn, nil
	}

	var keepAlivePeriod time.Duration
	if streamSettings.ProtocolSettings.(*Config).Xmux != nil {
		keepAlivePeriod = time.Duration(streamSettings.ProtocolSettings.(*Config).Xmux.HKeepAlivePeriod) * time.Second
	}
	if keepAlivePeriod < 0 {
		keepAlivePeriod = 0
	}
	if keepAlivePeriod == 0 {
		keepAlivePeriod = tls.BrowserKeepAlivePeriod(browser)
		if netmon.Epoch() > 0 {
			keepAlivePeriod = defaultH2ReadIdleTimeout
		}
	}

	clientCtx, cancel := context.WithCancel(parentCtx)
	client := &DefaultDialerClient{
		ctx:             clientCtx,
		cancel:          cancel,
		transportConfig: transportConfig,
		uploadRawPool:   &sync.Pool{},
		browser:         browser,
	}

	var maxBufferedBytes int64
	if browser == http2.Chromium {
		maxBufferedBytes = h2Options.MaxBufferedBytes
		if maxBufferedBytes == 0 {
			maxBufferedBytes = defaultH2MaxBuffered
		} else if maxBufferedBytes < 0 {
			maxBufferedBytes = 0
		}
		if httpVersion == "2" || httpVersion == "auto" {
			if h2Options.StreamChunkPolicy == "chromium" {
				client.streamChunkPolicy = "chromium"
				client.streamUploadChunk = http2.DefaultMaxStreamBufferBytes
				if h2Options.MaxStreamBufferBytes > 0 {
					client.streamUploadChunk = min(client.streamUploadChunk, h2Options.MaxStreamBufferBytes)
				}
			} else {
				client.streamFlushDelay = effectiveStreamFlushDelay(h2Options.StreamFlushDelay)
				if client.streamFlushDelay > 0 {
					client.streamUploadChunk = http2.DefaultMaxStreamBufferBytes
					if h2Options.MaxStreamBufferBytes > 0 {
						client.streamUploadChunk = min(client.streamUploadChunk, h2Options.MaxStreamBufferBytes)
					}
				}
			}
		}
	}

	httpConfig := http2.ClientConfig{
		Dial:            dialContext,
		HTTP2:           h2Config,
		IdleConnTimeout: net.ConnIdleTimeout,
		ReadIdleTimeout: keepAlivePeriod,
		// Keep-alives break chunked downloads with our custom dialer.
		DisableHTTP1KeepAlives: true,
		HTTP1ResponseHeaderTimeout: func() time.Duration {
			if netmon.Epoch() > 0 {
				return defaultHTTP1ResponseHeaderTimeout
			}
			return 0
		}(),
		Browser:              browser,
		MaxBufferedBytes:     maxBufferedBytes,
		MaxTotalPrepaidBytes: h2Options.MaxTotalPrepaidBytes,
		MaxStreamBufferBytes: h2Options.MaxStreamBufferBytes,
	}

	var transport http.RoundTripper

	switch httpVersion {
	case "3":
		quicParams := streamSettings.QuicParams
		if quicParams == nil {
			quicParams = &internet.QuicParams{
				BbrProfile: string(bbr.ProfileStandard),
			}
		}

		quicConfig := &quic.Config{
			InitialStreamReceiveWindow:     quicParams.InitStreamReceiveWindow,
			MaxStreamReceiveWindow:         quicParams.MaxStreamReceiveWindow,
			InitialConnectionReceiveWindow: quicParams.InitConnReceiveWindow,
			MaxConnectionReceiveWindow:     quicParams.MaxConnReceiveWindow,
			MaxIdleTimeout:                 time.Duration(quicParams.MaxIdleTimeout) * time.Second,
			KeepAlivePeriod:                time.Duration(quicParams.KeepAlivePeriod) * time.Second,
			MaxIncomingStreams:             quicParams.MaxIncomingStreams,
			DisablePathMTUDiscovery:        quicParams.DisablePathMtuDiscovery || (runtime.GOOS != "linux" && runtime.GOOS != "windows" && runtime.GOOS != "darwin"),
			ChromeParrot:                   !quicParams.DisableChromeParrot,
		}
		if quicParams.MaxIdleTimeout == 0 {
			quicConfig.MaxIdleTimeout = net.ConnIdleTimeout
		}
		if quicParams.KeepAlivePeriod == 0 {
			if keepAlivePeriod == 0 {
				quicConfig.KeepAlivePeriod = net.QuicgoH3KeepAlivePeriod
			} else if keepAlivePeriod > 0 {
				quicConfig.KeepAlivePeriod = keepAlivePeriod
			}
		}
		if quicParams.MaxIncomingStreams == 0 {
			// these two are defaults of quic-go/http3. the default of quic-go (no
			// http3) is different, so it is hardcoded here for clarity.
			// https://github.com/quic-go/quic-go/blob/b8ea5c798155950fb5bbfdd06cad1939c9355878/http3/client.go#L36-L39
			quicConfig.MaxIncomingStreams = -1
		}

		transport = &http3.Transport{
			QUICConfig:      quicConfig,
			TLSClientConfig: gotlsConfig,
			Dial: func(ctx context.Context, addr string, tlsCfg *gotls.Config, cfg *quic.Config) (*quic.Conn, error) {
				rawConn, err := streamSettings.FinalMask.DialUDP(ctx, dest)
				if err != nil {
					return nil, errors.New("failed to dial to dest").Base(err)
				}
				pktConn, udpAddr := internet.PacketConnFromConn(rawConn)

				tr := &quic.Transport{Conn: pktConn, DisableGSO: quicParams.DisableGSO}

				if !quicParams.DisableChromeParrot {
					tr.ConnectionIDGenerator = quic.ZeroLengthConnectionIDGenerator{}
					tlsCfg.GetCertificate = nil
				}

				conn, err := tr.DialEarly(ctx, udpAddr, tlsCfg, cfg)
				if err != nil {
					// pktConn first: tr.Close() waits for the read from it to return, which with dialerProxy has no deadline
					pktConn.Close()
					tr.Close()
					return nil, err
				}
				context.AfterFunc(conn.Context(), func() { pktConn.Close(); tr.Close() })

				switch quicParams.Congestion {
				case "reno":
				case "", "bbr":
					congestion.UseBBR(conn, bbr.Profile(quicParams.BbrProfile))
				case "force-brutal":
					congestion.UseBrutal(conn, quicParams.BrutalUp, quicParams.BrutalDisableLossCompensation)
				default:
					panic(quicParams.Congestion)
				}

				return conn, nil
			},
		}
	case "2":
		transport = httpConfig.NewHTTP2Transport()
	case "auto":
		transport = &http2.ALPNTransport{
			ClientConfig:     httpConfig,
			OnProtocolChange: func() { client.closed.Store(true) },
		}
	default:
		transport = httpConfig.NewHTTP1Transport()
		client.dialUploadConn = dialContext
	}

	client.client = &http.Client{Transport: transport}
	return client
}

func (d *dialer) Dial(ctx context.Context, dest net.Destination) (stat.Connection, error) {
	streamSettings := d.settings
	tlsConfig := tls.ConfigFromStreamSettings(streamSettings)
	realityConfig := reality.ConfigFromStreamSettings(streamSettings)

	httpVersion := decideHTTPVersion(tlsConfig, realityConfig)
	if httpVersion == "3" {
		dest.Network = net.Network_UDP
	}

	transportConfiguration := streamSettings.ProtocolSettings.(*Config)
	var requestURL url.URL

	if tlsConfig != nil || realityConfig != nil {
		requestURL.Scheme = "https"
	} else {
		requestURL.Scheme = "http"
	}
	requestURL.Host = transportConfiguration.Host
	if requestURL.Host == "" && tlsConfig != nil {
		requestURL.Host = tlsConfig.ServerName
	}
	if requestURL.Host == "" && realityConfig != nil {
		requestURL.Host = realityConfig.ServerName
	}
	if requestURL.Host == "" {
		requestURL.Host = dest.Address.String()
	}
	if browser_dialer.HasBrowserDialer() && realityConfig == nil {
		// For Browser Dialer's optimized IP and non-standard port
		if !(requestURL.Scheme == "http" && dest.Port == 80) && !(requestURL.Scheme == "https" && dest.Port == 443) {
			requestURL.Host += ":" + dest.Port.String()
		}
	}

	requestURL.Path = transportConfiguration.GetNormalizedPath()
	requestURL.RawQuery = transportConfiguration.GetNormalizedQuery()

	httpClient, xmuxClient, err := d.getHTTPClient(ctx, dest, streamSettings)
	if err != nil {
		return nil, err
	}

	mode := transportConfiguration.Mode
	if mode == "" || mode == "auto" {
		mode = "packet-up"
		if realityConfig != nil {
			mode = "stream-one"
			if transportConfiguration.DownloadSettings != nil {
				mode = "stream-up"
			}
		}
	}

	sessionId := ""
	if mode != "stream-one" {
		sessionId = transportConfiguration.GenerateSessionID()
	}

	errors.LogInfo(ctx, fmt.Sprintf("XHTTP is dialing to %s, mode %s, HTTP version %s, host %s", dest, mode, httpVersion, requestURL.Host))

	requestURL2 := requestURL
	httpClient2 := httpClient
	xmuxClient2 := xmuxClient
	if transportConfiguration.DownloadSettings != nil {
		d.mu.Lock()
		if streamSettings.DownloadSettings == nil {
			streamSettings.DownloadSettings = common.Must2(internet.ToMemoryStreamConfig(transportConfiguration.DownloadSettings))
			streamSettings.DownloadSettings.FinalMask.OwnerCtx = d.ctx
			if streamSettings.SocketSettings != nil && streamSettings.SocketSettings.Penetrate {
				streamSettings.DownloadSettings.SocketSettings = streamSettings.SocketSettings
			}
		}
		d.mu.Unlock()
		memory2 := streamSettings.DownloadSettings
		dest2 := *memory2.Destination // just panic
		tlsConfig2 := tls.ConfigFromStreamSettings(memory2)
		realityConfig2 := reality.ConfigFromStreamSettings(memory2)
		httpVersion2 := decideHTTPVersion(tlsConfig2, realityConfig2)
		if httpVersion2 == "3" {
			dest2.Network = net.Network_UDP
		}
		if tlsConfig2 != nil || realityConfig2 != nil {
			requestURL2.Scheme = "https"
		} else {
			requestURL2.Scheme = "http"
		}
		config2 := memory2.ProtocolSettings.(*Config)
		requestURL2.Host = config2.Host
		if requestURL2.Host == "" && tlsConfig2 != nil {
			requestURL2.Host = tlsConfig2.ServerName
		}
		if requestURL2.Host == "" && realityConfig2 != nil {
			requestURL2.Host = realityConfig2.ServerName
		}
		if requestURL2.Host == "" {
			requestURL2.Host = dest2.Address.String()
		}
		if browser_dialer.HasBrowserDialer() && realityConfig2 == nil {
			// For Browser Dialer's optimized IP and non-standard port
			if !(requestURL2.Scheme == "http" && dest2.Port == 80) && !(requestURL2.Scheme == "https" && dest2.Port == 443) {
				requestURL2.Host += ":" + dest2.Port.String()
			}
		}
		requestURL2.Path = config2.GetNormalizedPath()
		requestURL2.RawQuery = config2.GetNormalizedQuery()
		httpClient2, xmuxClient2, err = d.getHTTPClient(ctx, dest2, memory2)
		if err != nil {
			return nil, err
		}
		errors.LogInfo(ctx, fmt.Sprintf("XHTTP is downloading from %s, mode %s, HTTP version %s, host %s", dest2, "stream-down", httpVersion2, requestURL2.Host))
	}

	if xmuxClient != nil {
		xmuxClient.AddRunning()
	}
	if xmuxClient2 != nil && xmuxClient2 != xmuxClient {
		xmuxClient2.AddRunning()
	}
	var closed atomic.Int32

	streamClient, isDefaultClient := httpClient.(*DefaultDialerClient)
	chromiumChunks := isDefaultClient && streamClient.streamChunkPolicy == "chromium" && streamClient.streamUploadChunk > 0 && (mode == "stream-one" || mode == "stream-up")
	coalesceUpload := isDefaultClient && streamClient.streamUploadChunk > 0 && (mode == "stream-one" || mode == "stream-up")
	var reader io.Reader
	var writer io.WriteCloser
	if chromiumChunks {
		// Keep a bounded supply of full chunks ahead of HTTP/2 while leaving
		// the newest partial chunk open for writes that overlap the reader.
		reader, writer = newChromiumStreamPipe(streamClient.streamUploadChunk)
	} else if coalesceUpload {
		// net/http would otherwise observe every small Xray write as its own
		// DATA frame. Coalesce only in-memory chunks; HTTP/2 framing still
		// obeys peer flow control and all existing request semantics stay.
		pipeReader, pipeWriter := stdnet.Pipe()
		reader = newStreamBodyReader(pipeReader, streamClient.streamUploadChunk, streamClient.streamFlushDelay)
		writer = pipeWriter
	} else {
		pipeReader, pipeWriter := io.Pipe()
		reader = pipeReader
		writer = pipeWriter
	}
	conn := splitConn{
		writer: writer,
		onClose: func() {
			if closed.Add(1) > 1 {
				return
			}
			if xmuxClient != nil {
				xmuxClient.DoneRunning()
			}
			if xmuxClient2 != nil && xmuxClient2 != xmuxClient {
				xmuxClient2.DoneRunning()
			}
		},
	}

	if mode == "stream-one" {
		requestURL.Path = transportConfiguration.GetNormalizedPath()
		if xmuxClient != nil {
			xmuxClient.LeftRequests.Add(-1)
		}
		conn.reader, conn.remoteAddr, conn.localAddr, err = httpClient.OpenStream(ctx, requestURL.String(), sessionId, reader, false)
		if err != nil { // browser dialer only
			return nil, err
		}
		return stat.Connection(&conn), nil
	} else { // stream-down
		if xmuxClient2 != nil {
			xmuxClient2.LeftRequests.Add(-1)
		}
		conn.reader, conn.remoteAddr, conn.localAddr, err = httpClient2.OpenStream(ctx, requestURL2.String(), sessionId, nil, false)
		if err != nil { // browser dialer only
			return nil, err
		}
	}
	if mode == "stream-up" {
		if xmuxClient != nil {
			xmuxClient.LeftRequests.Add(-1)
		}
		_, _, _, err = httpClient.OpenStream(ctx, requestURL.String(), sessionId, reader, true)
		if err != nil { // browser dialer only
			return nil, err
		}
		return stat.Connection(&conn), nil
	}

	scMaxEachPostBytes := transportConfiguration.GetNormalizedScMaxEachPostBytes()
	scMinPostsIntervalMs := transportConfiguration.GetNormalizedScMinPostsIntervalMs()

	if scMaxEachPostBytes.From <= 0 {
		panic("`scMaxEachPostBytes` should be bigger than 0")
	}

	maxUploadSize := scMaxEachPostBytes.rand()
	// WithSizeLimit(0) will still allow single bytes to pass, and a lot of
	// code relies on this behavior. Subtract 1 so that together with
	// uploadWriter wrapper, exact size limits can be enforced
	// uploadPipeReader, uploadPipeWriter := pipe.New(pipe.WithSizeLimit(maxUploadSize - 1))
	uploadPipeReader, uploadPipeWriter := pipe.New(pipe.WithSizeLimit(max(0, maxUploadSize-buf.Size)))

	conn.writer = uploadWriter{
		uploadPipeWriter,
		maxUploadSize,
	}

	go func() {
		var seq int64
		var lastWrite time.Time

		dynamicHTTPClient := httpClient
		dynamicXmuxClient := xmuxClient
		for {
			// by offloading the uploads into a buffered pipe, multiple conn.Write
			// calls get automatically batched together into larger POST requests.
			// without batching, bandwidth is extremely limited.
			remainder, err := uploadPipeReader.ReadMultiBuffer()
			if err != nil {
				break
			}

			doSplit := atomic.Bool{}
			for doSplit.Store(true); doSplit.Load(); {
				var chunk buf.MultiBuffer
				remainder, chunk = buf.SplitSize(remainder, maxUploadSize)
				if chunk.IsEmpty() {
					break
				}

				seqStr := strconv.FormatInt(seq, 10)
				seq += 1
				payload := make([]byte, chunk.Len())
				chunk.Copy(payload)
				buf.ReleaseMulti(chunk)

				if scMinPostsIntervalMs.From > 0 {
					time.Sleep(time.Duration(scMinPostsIntervalMs.rand())*time.Millisecond - time.Since(lastWrite))
				}

				lastWrite = time.Now()

				if dynamicXmuxClient != nil && (dynamicXmuxClient.LeftRequests.Add(-1) <= 0 ||
					(dynamicXmuxClient.UnreusableAt != time.Time{} && lastWrite.After(dynamicXmuxClient.UnreusableAt))) {
					var err error
					dynamicHTTPClient, dynamicXmuxClient, err = d.getHTTPClient(ctx, dest, streamSettings)
					if err != nil {
						buf.ReleaseMulti(remainder)
						errors.LogInfoInner(ctx, err, "failed to get upload client")
						uploadPipeReader.Interrupt()
						return
					}
				}

				if _, ok := dynamicHTTPClient.(*DefaultDialerClient); ok {
					// The direct dialer is already asynchronous at the socket
					// level: its completed write means the request bytes were
					// handed to the upload connection. There is no reason to
					// start a goroutine and wait for a trace callback just to
					// call the next synchronous PostPacket.
					if err := postPacketWithRetry(dynamicHTTPClient, ctx, requestURL.String(), sessionId, seqStr, payload); err != nil {
						errors.LogInfoInner(ctx, err, "failed to send upload")
						uploadPipeReader.Interrupt()
						doSplit.Store(false)
					}
				} else {
					wroteRequest := done.New()
					traceCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
						WroteRequest: func(httptrace.WroteRequestInfo) {
							wroteRequest.Close()
						},
					})
					go func(hClient DialerClient) {
						err := postPacketWithRetry(hClient, traceCtx, requestURL.String(), sessionId, seqStr, payload)
						wroteRequest.Close()
						if err != nil {
							errors.LogInfoInner(ctx, err, "failed to send upload")
							uploadPipeReader.Interrupt()
							doSplit.Store(false)
						}
					}(dynamicHTTPClient)
				}
			}
		}
	}()

	return stat.Connection(&conn), nil
}

// postPacketWithRetry retries the same sequence number on the same dialer
// client. XHTTP packet-up is idempotent at the server's upload queue, which
// discards a sequence number it has already accepted. A dropped upload POST
// during a network handover therefore heals without tearing down the whole
// stream.
func postPacketWithRetry(client DialerClient, ctx context.Context, url string, sessionId string, seqStr string, payload []byte) error {
	var err error
	for attempt := 0; attempt < uploadPacketMaxAttempts; attempt++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if attempt > 0 {
			timer := time.NewTimer(uploadPacketRetryDelay * time.Duration(1<<(attempt-1)))
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		err = client.PostPacket(ctx, url, sessionId, seqStr, buf.MultiBuffer{buf.FromBytes(payload)})
		if err == nil {
			return nil
		}
		if !isRetryableUploadError(err) {
			return err
		}
		errors.LogInfoInner(ctx, err, "failed to send upload, attempt ", attempt+1)
	}
	return err
}

func isRetryableUploadError(err error) bool {
	if err == nil {
		return false
	}
	if stderrors.Is(err, context.Canceled) || stderrors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var statusErr *packetHTTPStatusError
	if stderrors.As(err, &statusErr) {
		return statusErr.code == 408 || statusErr.code == 425 || statusErr.code == 429 || statusErr.code >= 500
	}
	var netErr stdnet.Error
	if stderrors.As(err, &netErr) {
		return true
	}
	return stderrors.Is(err, io.EOF) || stderrors.Is(err, io.ErrUnexpectedEOF)
}

// A wrapper around pipe that ensures the size limit is exactly honored.
//
// The MultiBuffer pipe accepts any single WriteMultiBuffer call even if that
// single MultiBuffer exceeds the size limit, and then starts blocking on the
// next WriteMultiBuffer call. This means that ReadMultiBuffer can return more
// bytes than the size limit. We work around this by splitting a potentially
// too large write up into multiple.
type uploadWriter struct {
	*pipe.Writer
	maxLen int32
}

func (w uploadWriter) Write(b []byte) (int, error) {
	/*
		capacity := int(w.maxLen - w.Len())
		if capacity > 0 && capacity < len(b) {
			b = b[:capacity]
		}
	*/

	buffer := buf.MultiBufferContainer{}
	common.Must2(buffer.Write(b))

	var writed int
	for _, buff := range buffer.MultiBuffer {
		n := int(buff.Len())
		err := w.WriteMultiBuffer(buf.MultiBuffer{buff})
		if err != nil {
			return writed, err
		}
		writed += n
	}
	return writed, nil
}

// h2BrowserUserAgent returns the special User-Agent token that goes with the
// Firefox and Safari HTTP/2 profiles, or "" when the default headers are kept.
func h2BrowserUserAgent(browser http2.Browser) string {
	switch browser {
	case http2.Firefox:
		return "firefox"
	case http2.Safari:
		return "safari"
	}
	return ""
}
