package http2

import (
	"errors"
	"io"
	"net/http"
	"testing"
)

type eofDirectFrameReader struct{}

func (eofDirectFrameReader) NextDirectFrames([]DirectFrame) (int, error) {
	return 0, io.EOF
}

func (eofDirectFrameReader) ReleaseDirectFrame(DirectFrame) {}

func TestDirectFrameEOFAfterBodyClosedStopsWrite(t *testing.T) {
	cc := &ClientConn{}
	cs := &clientStream{
		cc:            cc,
		reqBodyClosed: make(chan struct{}),
	}
	err := cs.writeDirectFrameRequestBody(&http.Request{}, eofDirectFrameReader{})
	if !errors.Is(err, errStopReqBodyWrite) {
		t.Fatalf("write error = %v, want %v", err, errStopReqBodyWrite)
	}
}
