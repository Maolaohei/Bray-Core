package http2

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A Chromium-mode connection normally refunds connection credit as soon as
// DATA arrives. With MaxBufferedBytes set, unread bodies must stop replenishing
// that credit once the budget is reached, then resume as bodies are drained.
func TestChromiumBufferedBytesBudgetBoundsAndResumes(t *testing.T) {
	const (
		perResponse = int64(8 << 20)
		requests    = 4
		chunkSize   = 16 << 10
	)
	// Below the initial window the budget cannot shrink that pre-granted
	// window; above it, unread data must stop at the configured total.
	for _, budget := range []int64{1 << 20, 24 << 20} {
		t.Run(fmt.Sprintf("budget_%dMiB", budget>>20), func(t *testing.T) {
			testChromiumBufferedBytesBudget(t, budget, perResponse, requests, chunkSize)
		})
	}
}

func testChromiumBufferedBytesBudget(t *testing.T, budget, perResponse int64, requests, chunkSize int) {
	var sent atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := make([]byte, chunkSize)
		for remaining := perResponse; remaining > 0; {
			n := min(int64(len(chunk)), remaining)
			written, err := w.Write(chunk[:n])
			sent.Add(int64(written))
			if err != nil {
				return
			}
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			remaining -= int64(written)
		}
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	tr := &Transport{
		Browser:          Chromium,
		MaxBufferedBytes: budget,
		TLSClientConfig:  srv.Client().Transport.(*http.Transport).TLSClientConfig,
	}
	defer tr.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	responses := make([]*http.Response, 0, requests)
	for range requests {
		req, err := http.NewRequestWithContext(ctx, "GET", srv.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		responses = append(responses, resp)
	}

	// Wait for the peer to use its initial connection window. A budget below
	// chromiumHold means no refund reaches the peer yet, so sending must stop.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && sent.Load() < chromiumConnWindow {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	stalled := sent.Load()
	if stalled < chromiumConnWindow {
		t.Fatalf("server sent only %d bytes, want at least the initial window %d", stalled, chromiumConnWindow)
	}
	if limit := max(int64(chromiumConnWindow), budget) + int64(chunkSize); stalled > limit {
		t.Fatalf("server sent %d bytes while bodies were unread, want at most %d with a %d-byte budget", stalled, limit, budget)
	}
	if total := perResponse * int64(requests); stalled >= total {
		t.Fatalf("server sent all %d bytes despite unread bodies and a %d-byte budget", stalled, budget)
	}

	// All bodies are read concurrently, as a proxy serves independent streams.
	// Connection-level credit is shared by the peer, so reading only one body
	// while three others remain unread can let the peer spend returned credit
	// on those other streams instead.
	type result struct {
		n        int64
		err      error
		closeErr error
	}
	results := make(chan result, len(responses))
	var wg sync.WaitGroup
	for _, resp := range responses {
		wg.Add(1)
		go func(resp *http.Response) {
			defer wg.Done()
			n, err := io.Copy(io.Discard, resp.Body)
			results <- result{n: n, err: err, closeErr: resp.Body.Close()}
		}(resp)
	}
	wg.Wait()
	close(results)
	for res := range results {
		if res.err != nil {
			t.Fatalf("draining after backpressure: %v", res.err)
		}
		if res.closeErr != nil {
			t.Fatalf("closing response body: %v", res.closeErr)
		}
		if res.n != perResponse {
			t.Fatalf("drained %d bytes, want %d", res.n, perResponse)
		}
	}
	if got, want := sent.Load(), perResponse*int64(requests); got != want {
		t.Fatalf("server sent %d bytes after draining, want %d", got, want)
	}
}

// Releasing a few small reads under budget pressure must not emit a TLS
// record and WINDOW_UPDATE per Read. Credit is coalesced until the batch is
// worthwhile, while draining or closing a stream flushes it immediately.
func TestBufferedWindowUpdateBatching(t *testing.T) {
	cc := &ClientConn{
		t:                &Transport{},
		refundOnArrival:  true,
		maxBufferedBytes: 1 << 20,
	}
	cc.inflow.init(chromiumConnWindow)
	cc.inflow.hold = chromiumConnWindow
	const arrived = 256 << 10
	if got := cc.accountArrivedDataLocked(arrived); got != arrived {
		t.Fatalf("withheld %d bytes on arrival, want all %d with no prepaid allowance", got, arrived)
	}
	const readSize = 8 << 10
	for i := range 7 {
		if got := cc.releaseBufferedLocked(readSize, false); got != 0 {
			t.Fatalf("release %d emitted %d before reaching the batch threshold", i+1, got)
		}
	}
	if got := cc.releaseBufferedLocked(readSize, false); got != bufferedWindowUpdateBatch {
		t.Fatalf("release 8 emitted %d, want the coalesced %d-byte update", got, bufferedWindowUpdateBatch)
	}
	if got, want := cc.inflow.avail, int32(chromiumConnWindow+bufferedWindowUpdateBatch); got != want {
		t.Fatalf("available window = %d, want %d", got, want)
	}
	if got := cc.releaseBufferedLocked(readSize, false); got != 0 {
		t.Fatalf("sub-threshold release emitted %d, want 0", got)
	}
	// The forced release flushes both this read and the preceding sub-threshold one.
	if got := cc.releaseBufferedLocked(readSize, true); got != 2*readSize {
		t.Fatalf("forced release emitted %d, want %d", got, 2*readSize)
	}
}

// A Transport-wide allowance is shared by every connection. Reading prepaid
// bytes makes room for another connection, and closing a connection returns
// its whole share without a later body Close double-counting it.
func TestTransportPrepaidBudgetAcrossConnections(t *testing.T) {
	const (
		mib            = int64(1 << 20)
		globalLimit    = 3 * mib
		perConnBudget  = 32 * mib
		perConnPrepaid = perConnBudget - int64(chromiumConnWindow)
	)
	tr := &Transport{MaxTotalPrepaidBytes: globalLimit}
	newConn := func() *ClientConn {
		return &ClientConn{
			t:                tr,
			refundOnArrival:  true,
			maxBufferedBytes: perConnBudget,
			maxPrepaidBytes:  perConnPrepaid,
		}
	}
	cc1, cc2, cc3 := newConn(), newConn(), newConn()
	if got := cc1.accountArrivedDataLocked(2 * mib); got != 0 {
		t.Fatalf("first connection deferred %d, want 0", got)
	}
	if got := cc2.accountArrivedDataLocked(2 * mib); got != 1*mib {
		t.Fatalf("second connection deferred %d, want 1 MiB beyond the shared allowance", got)
	}
	if got := cc3.accountArrivedDataLocked(1 * mib); got != 1*mib {
		t.Fatalf("third connection deferred %d, want all 1 MiB with the allowance exhausted", got)
	}
	if got := tr.totalPrepaid.Load(); got != globalLimit {
		t.Fatalf("transport prepaid total = %d, want %d", got, globalLimit)
	}
	if got := cc1.releaseBufferedLocked(512<<10, false); got != 0 {
		t.Fatalf("reading prepaid bytes emitted unexpected window update %d", got)
	}
	if got := tr.totalPrepaid.Load(); got != globalLimit-(512<<10) {
		t.Fatalf("transport prepaid total after read = %d, want %d", got, globalLimit-(512<<10))
	}
	if got := cc3.accountArrivedDataLocked(512 << 10); got != 0 {
		t.Fatalf("new arrival deferred %d, want 0 after the read freed shared room", got)
	}
	if got := tr.totalPrepaid.Load(); got != globalLimit {
		t.Fatalf("transport prepaid total after reuse = %d, want %d", got, globalLimit)
	}

	cc2.releaseConnectionBudgetLocked()
	if got, want := tr.totalPrepaid.Load(), int64(2*mib); got != want {
		t.Fatalf("transport prepaid total after closing second connection = %d, want %d", got, want)
	}
	if got := cc2.releaseBufferedLocked(int(mib), true); got != 0 {
		t.Fatalf("late release on closed connection returned %d, want 0", got)
	}
	cc1.releaseConnectionBudgetLocked()
	cc3.releaseConnectionBudgetLocked()
	if got := tr.totalPrepaid.Load(); got != 0 {
		t.Fatalf("transport prepaid total after all connections closed = %d, want 0", got)
	}
	if cc1.prepaidOutstanding != 0 || cc2.prepaidOutstanding != 0 || cc3.prepaidOutstanding != 0 {
		t.Fatalf("outstanding prepaid after close: %d %d %d", cc1.prepaidOutstanding, cc2.prepaidOutstanding, cc3.prepaidOutstanding)
	}

	unlimited := &ClientConn{t: &Transport{}, refundOnArrival: true, maxBufferedBytes: perConnBudget, maxPrepaidBytes: perConnPrepaid}
	if got := unlimited.accountArrivedDataLocked(2 * mib); got != 0 {
		t.Fatalf("transport without aggregate limit deferred %d, want 0", got)
	}
	unlimited.releaseConnectionBudgetLocked()
	if got := unlimited.t.totalPrepaid.Load(); got != 0 {
		t.Fatalf("disabled aggregate limit changed counter to %d", got)
	}
}
