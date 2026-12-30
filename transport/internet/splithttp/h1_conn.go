package splithttp

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"net/http/httputil"
)

type H1Conn struct {
	UnreadedResponsesCount int
	RespBufReader          *bufio.Reader
	net.Conn
}

func NewH1Conn(conn net.Conn) *H1Conn {
	return &H1Conn{
		RespBufReader: bufio.NewReader(conn),
		Conn:          conn,
	}
}

// readH1Response consumes one HTTP/1.1 response from an upload connection and
// returns its status code. Packet-up responses carry no data; using a small
// purpose-built header reader avoids allocating a full http.Response and a
// MIME header map for every POST.
func readH1Response(reader *bufio.Reader) (int, error) {
	line, err := reader.ReadSlice('\n')
	if err != nil {
		return 0, err
	}
	if len(line) < 12 || !bytes.HasPrefix(line, []byte("HTTP/")) || line[8] != ' ' {
		return 0, io.ErrUnexpectedEOF
	}
	if line[9] < '0' || line[9] > '9' || line[10] < '0' || line[10] > '9' || line[11] < '0' || line[11] > '9' {
		return 0, io.ErrUnexpectedEOF
	}
	code := int(line[9]-'0')*100 + int(line[10]-'0')*10 + int(line[11]-'0')

	contentLength := int64(-1)
	chunked := false
	for {
		line, err = reader.ReadSlice('\n')
		if err != nil {
			return 0, err
		}
		if len(line) == 2 && line[0] == '\r' && line[1] == '\n' || len(line) == 1 && line[0] == '\n' {
			break
		}
		if bytes.HasPrefix(line, []byte("Content-Length:")) {
			value := bytes.TrimSpace(line[len("Content-Length:"):])
			contentLength = 0
			for _, c := range value {
				if c < '0' || c > '9' {
					break
				}
				contentLength = contentLength*10 + int64(c-'0')
			}
		} else if bytes.HasPrefix(line, []byte("Transfer-Encoding:")) && bytes.Contains(line, []byte("chunked")) {
			chunked = true
		}
	}

	if chunked {
		if _, err := io.Copy(io.Discard, httputil.NewChunkedReader(reader)); err != nil {
			return 0, err
		}
		for {
			line, err := reader.ReadSlice('\n')
			if err != nil {
				return 0, err
			}
			if len(line) == 2 && line[0] == '\r' && line[1] == '\n' || len(line) == 1 && line[0] == '\n' {
				break
			}
		}
	} else if contentLength > 0 {
		if _, err := io.CopyN(io.Discard, reader, contentLength); err != nil {
			return 0, err
		}
	}
	return code, nil
}
