package http2

import "io"

// directRequestBody exposes immutable in-memory bytes so the transport can
// frame them without copying through a scratch buffer.
type directRequestBody interface {
	io.ReadCloser
	Remaining() []byte
	Consume(n int)
}

// memoryBody is a read-only, in-memory request body. It implements
// directRequestBody so it can be both read normally by any RoundTripper and
// written directly into HTTP/2 DATA frames by this package.
type memoryBody struct {
	data []byte
	off  int
}

// NewMemoryBody returns a request body over data without copying it. The
// caller must not mutate data until every body returned by this constructor,
// including retry bodies, has been closed.
func NewMemoryBody(data []byte) io.ReadCloser {
	return &memoryBody{data: data}
}

func (b *memoryBody) Read(p []byte) (int, error) {
	remaining := b.Remaining()
	if len(remaining) == 0 {
		return 0, io.EOF
	}
	n := copy(p, remaining)
	b.off += n
	return n, nil
}

func (b *memoryBody) Close() error { return nil }

// Remaining returns the bytes not yet read or consumed. They are owned by the
// body and must not be modified.
func (b *memoryBody) Remaining() []byte { return b.data[b.off:] }

// Consume advances the body after n bytes were written directly to a frame.
func (b *memoryBody) Consume(n int) {
	if n < 0 || n > len(b.Remaining()) {
		panic("http2: invalid memory body consume")
	}
	b.off += n
}
