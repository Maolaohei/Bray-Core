package http2

import (
	"io"
	"net/http"
)

// DataFrameHeaderLen is the prefix a DirectFrame body reserves in each of
// its buffers for WriteDataBuffer.
const DataFrameHeaderLen = frameHeaderLen

// DirectFrame is an upload chunk owned by a DirectFrameReader until the HTTP/2
// writer has handed its bytes to the transport and released it.
type DirectFrame struct {
	// Buffer starts with DataFrameHeaderLen reserved bytes followed by
	// PayloadLen payload bytes.
	Buffer     []byte
	PayloadLen int
	owner      any
}

// MakeDirectFrame constructs a frame buffer for a DirectFrameReader.
func MakeDirectFrame(buffer []byte, payloadLen int, owner any) DirectFrame {
	return DirectFrame{Buffer: buffer, PayloadLen: payloadLen, owner: owner}
}

// Owner returns the opaque release token passed to MakeDirectFrame.
func (f DirectFrame) Owner() any { return f.owner }

// DirectFrameReader lets a streaming request-body implementation hand
// preallocated, pre-prefixed chunks to the HTTP/2 writer. NextDirectFrames
// fills dst with the frames immediately available, waiting only when none are
// ready. The writer must release every returned frame, including after errors.
// EOF is reported only with zero frames. Read must not be mixed with it.
type DirectFrameReader interface {
	NextDirectFrames(dst []DirectFrame) (int, error)
	ReleaseDirectFrame(DirectFrame)
}

// writeDirectFrameRequestBody writes body-owned chunks without copying their
// payload through the ordinary request-body scratch buffer. A frame normally
// becomes one full DATA frame. If peer flow control grants a smaller span, the
// first span is still sent from the owned buffer and only later spans use a
// reusable fallback buffer.
func (cs *clientStream) writeDirectFrameRequestBody(req *http.Request, body DirectFrameReader) error {
	cc := cs.cc
	hasContentLen := cs.reqBodyContentLength >= 0
	remainLen := cs.reqBodyContentLength
	var fallback []byte
	var frames [4]DirectFrame

	for {
		nFrames, err := body.NextDirectFrames(frames[:])
		if err != nil {
			cc.mu.Lock()
			bodyClosed := cs.reqBodyClosed != nil
			cc.mu.Unlock()
			if bodyClosed {
				return errStopReqBodyWrite
			}
			if err == io.EOF {
				break
			}
			return err
		}
		if nFrames <= 0 || nFrames > len(frames) {
			for i := 0; i < nFrames; i++ {
				body.ReleaseDirectFrame(frames[i])
			}
			return io.ErrNoProgress
		}
		batchBytes := 0
		valid := true
		for i := 0; i < nFrames; i++ {
			n := frames[i].PayloadLen
			if n <= 0 || n > len(frames[i].Buffer)-DataFrameHeaderLen {
				valid = false
				break
			}
			batchBytes += n
		}
		if !valid {
			for i := 0; i < nFrames; i++ {
				body.ReleaseDirectFrame(frames[i])
			}
			return io.ErrShortBuffer
		}
		if hasContentLen {
			if int64(batchBytes) > remainLen {
				for i := 0; i < nFrames; i++ {
					body.ReleaseDirectFrame(frames[i])
				}
				return errReqBodyTooLong
			}
			remainLen -= int64(batchBytes)
		}

		frameIndex, frameOffset := 0, 0
		batchRemaining := batchBytes
		for frameIndex < nFrames {
			allowed, flowErr := cs.awaitFlowControlBatch(batchRemaining)
			if flowErr != nil {
				for i := 0; i < nFrames; i++ {
					body.ReleaseDirectFrame(frames[i])
				}
				return flowErr
			}
			allowedLeft := int(allowed)
			cc.wmu.Lock()
			err = nil
			for allowedLeft > 0 && frameIndex < nFrames {
				frame := frames[frameIndex]
				n := frame.PayloadLen
				take := min(allowedLeft, n-frameOffset)
				var sendBuffer []byte
				if frameOffset == 0 {
					// The owned buffer already has room for the DATA header.
					sendBuffer = frame.Buffer
				} else {
					need := DataFrameHeaderLen + take
					if cap(fallback) < need {
						fallback = make([]byte, need)
					}
					fallback = fallback[:need]
					copy(fallback[DataFrameHeaderLen:], frame.Buffer[DataFrameHeaderLen+frameOffset:DataFrameHeaderLen+frameOffset+take])
					sendBuffer = fallback
				}
				err = cc.fr.WriteDataBuffer(sendBuffer, cs.ID, false, take)
				if err != nil {
					break
				}
				allowedLeft -= take
				frameOffset += take
				batchRemaining -= take
				if frameOffset == n {
					frameIndex++
					frameOffset = 0
				}
			}
			if err == nil {
				err = cc.bw.Flush()
			}
			cc.wmu.Unlock()
			if err != nil {
				for i := 0; i < nFrames; i++ {
					body.ReleaseDirectFrame(frames[i])
				}
				return err
			}
		}
		for i := 0; i < nFrames; i++ {
			body.ReleaseDirectFrame(frames[i])
		}
	}

	cc.mu.Lock()
	maxFrameSize := int(cc.maxFrameSize)
	cc.mu.Unlock()
	return cs.finishRequestBody(req, maxFrameSize)
}
