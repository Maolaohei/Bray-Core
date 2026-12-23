# common/http2 provenance and local patches

This directory is Bray-Core's in-tree HTTP/2 client, not a module with its own
`go.mod`. It keeps the transport fixes local so the XHTTP upload/download path
can be tuned without changing the root module's `golang.org/x/net` version
(`v0.65.0` is still used elsewhere).

## Imported upstream history

| Upstream XTLS/Xray-core commit | Upstream PR | Imported scope |
| --- | --- | --- |
| `58d5fcd6` (2026-12-20) | #7613 | Extracted the client from the `x/net v0.63.0` HTTP/2 snapshot into `common/http2`; added `h2Params` and ALPN integration; reduced the default unknown-length upload scratch to 8 KiB. |
| `0d9a2f51` (2026-12-22) | #7674 | Added the Chromium HTTP/2 imitation and made unknown-length DATA scratch 16,375 bytes so one DATA frame plus its header fills a TLS record. `finalmask/` and `xdrive/` from this commit are deliberately not imported. |

The import is a source snapshot plus later local edits, not a clean vendor
drop. When comparing against upstream, diff this directory against the two
commits above and against the matching `golang.org/x/net/http2` sources before
changing its defaults.

## Bray-Core local changes

- Restored the local HTTP/1.1 response-header timeout path in `alpn.go` while
  adopting the upstream HTTP/2 transport.
- Added `MaxBufferedBytes` flow-control budget (`flow.go`, `transport.go`):
  limits unread response data per Chromium-mode connection, including the
  peer's initial connection window.
- Added `MaxTotalPrepaidBytes` (`transport_common.go`, `transport.go`): an
  optional Transport-wide cap on unread bytes whose connection credit was
  refunded before an application read, across all connections. Each
  connection's initial window is outside this aggregate allowance. Zero keeps
  the aggregate cap disabled. Under budget pressure, connection
  WINDOW_UPDATEs are coalesced up to 64 KiB and flushed when a stream drains,
  closes, or errors; no DATA-frame batching or wire-setting changes are made.
- Added `MaxStreamBufferBytes` request scratch limit (`transport.go`,
  `transport_common.go`, `alpn.go`): zero keeps the imported profile defaults;
  an explicit positive cap applies to known- and unknown-length uploads.
  Power-of-two pool classes keep a smaller configured scratch from reusing
  buffers allocated for the default profile.
- Added `NewMemoryBody` (`request_body.go`): a read-only in-memory request body
  that the transport can write directly into DATA frames using flow control,
  avoiding a scratch copy for known-length packet bodies. Generic readers keep
  the original scratch path. XHTTP `packet-up` body placement uses this type.
- Added the direct frame request-body path (`direct_body.go`, `frame.go`,
  `transport.go`): a `DirectFrameReader` hands pooled, preallocated frame
  buffers to the HTTP/2 writer; `WriteDataBuffer` sends their reserved header
  and payload without copying through the Framer scratch buffer, and flow
  control can be reserved in a burst for the handed-out frames.
- Added an optional Firefox profile (`firefox.go`): initial SETTINGS, 12 MiB
  connection/effective stream windows with the per-stream WINDOW_UPDATE,
  ordinary-request HEADERS priority weight and deterministic header ordering.
  Reference points are Mozilla's `Http2Session` and `Http2StreamBase` at
  `mozilla-firefox/firefox` commit
  `a7e2219c438f305ad65f3a031d2b8b63f5e55a9c`. This is an HTTP/2 approximation,
  not a Firefox TLS fingerprint or a reproduction of every request class:
  net/http does not retain original header insertion order and the Go HPACK
  encoder is retained. Ordinary requests also advertise `te: trailers` when
  the caller did not set TE explicitly, matching the pinned request path.
- Local tests: `buffer_budget_test.go`, `concurrency_test.go`,
  `firefox_test.go`, `request_body_test.go`, `request_body_bench_test.go`,
  and the configured-scratch cases in `chromium_test.go`. The Firefox selector
  and option parsing tests live in `transport/internet/splithttp/h2config_test.go`.

## Verification and update checklist

1. Read upstream `common/http2` changes and the corresponding `x/net/http2`
   diff; preserve local options and tests above.
2. Run `go test -count=1 ./common/http2` and the XHTTP/config packages.
3. Run `go test -race ./common/http2 -run 'TestChromiumConcurrentStreamsBudgetSoak|TestChromiumBufferedBytesBudget|TestTransportPrepaidBudgetAcrossConnections|TestFirefoxRoundTrip'`.
4. Run `go test ./common/http2 -run '^$' -bench '^BenchmarkMemoryBodyUpload$' -benchmem`
   on the target OS/architecture before drawing conclusions about packet-up
   throughput; `BenchmarkHTTP2DownloadStreams` covers local concurrent
   download profiles. Always also check slow-reader memory and high-RTT
   behavior on the target device/link; loopback results are not WAN evidence.
