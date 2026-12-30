package splithttp

import (
	"bytes"
	"net/textproto"
	"runtime"
	"sort"
	"strings"
	"sync"
	"weak"
)

// h1PacketTemplate holds the immutable, wire-formatted static headers for the
// common packet-up HTTP/1.1 request shape. Building it once per *Config avoids
// reconstructing the browser masquerade header map and canonicalizing its keys
// on every 64-byte TCP packet.
type h1PacketTemplate struct {
	userAgent     string
	beforeReferer []byte
	afterReferer  []byte
}

const h1XPaddingChunk = "XXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX"

var packetUpH1Templates sync.Map // weak.Pointer[Config] -> *h1PacketTemplate

// canUsePacketUpH1FastPath reports whether PostPacket can serialize the request
// directly into the reusable upload buffer without changing a single header or
// byte of the request line relative to http.Request.Write.
func (c *Config) canUsePacketUpH1FastPath() bool {
	if c == nil {
		return false
	}
	if c.XPaddingObfsMode {
		return false
	}
	if c.UplinkDataPlacement != "" && c.UplinkDataPlacement != PlacementBody {
		return false
	}
	if c.SessionIDPlacement != "" && c.SessionIDPlacement != PlacementPath {
		return false
	}
	if c.SeqPlacement != "" && c.SeqPlacement != PlacementPath {
		return false
	}
	if c.XPaddingMethod != "" && c.XPaddingMethod != string(PaddingMethodRepeatX) {
		return false
	}
	if c.XPaddingKey != "" && c.XPaddingKey != "x_padding" {
		return false
	}
	if c.XPaddingHeader != "" && c.XPaddingHeader != "Referer" {
		return false
	}
	if c.XPaddingPlacement != "" && c.XPaddingPlacement != PlacementQueryInHeader {
		return false
	}
	for k := range c.Headers {
		switch textproto.CanonicalMIMEHeaderKey(k) {
		case "Host", "Content-Length", "Transfer-Encoding", "Trailer", "Connection", "Upgrade", "Referer":
			return false
		}
	}
	return true
}

func (c *Config) getPacketUpH1Template() *h1PacketTemplate {
	key := weak.Make(c)
	if cached, ok := packetUpH1Templates.Load(key); ok {
		return cached.(*h1PacketTemplate)
	}
	header := c.GetRequestHeader()
	tmpl := &h1PacketTemplate{
		userAgent: header.Get("User-Agent"),
	}
	keys := make([]string, 0, len(header))
	for k := range header {
		if k == "User-Agent" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var before, after bytes.Buffer
	for _, k := range keys {
		if k == "Referer" {
			continue
		}
		dst := &before
		if k > "Referer" {
			dst = &after
		}
		for _, v := range header[k] {
			dst.WriteString(k)
			dst.WriteString(": ")
			dst.WriteString(v)
			dst.WriteString("\r\n")
		}
	}
	tmpl.beforeReferer = before.Bytes()
	tmpl.afterReferer = after.Bytes()
	stored, loaded := packetUpH1Templates.LoadOrStore(key, tmpl)
	if !loaded {
		runtime.AddCleanup(c, func(k weak.Pointer[Config]) {
			packetUpH1Templates.Delete(k)
		}, key)
	}
	return stored.(*h1PacketTemplate)
}

// writePacketUpH1Request serializes one packet-up POST into dst. baseURL is the
// absolute request URL before session/seq path segments are appended; reqURI is
// the escaped request target (path + query) sent on the request line.
func (c *Config) writePacketUpH1Request(dst *bytes.Buffer, tmpl *h1PacketTemplate, method, baseURL, reqURI, host string, payload []byte) {
	padLen, ok := c.fastPaddingLength()
	if !ok {
		padLen = c.GetNormalizedXPaddingBytes().rand()
	}
	paddingLen := int(padLen)
	dst.Grow(len(method) + len(reqURI) + len(host) + len(tmpl.beforeReferer) + len(tmpl.afterReferer) + len(payload) + paddingLen + 160)

	dst.WriteString(method)
	dst.WriteByte(' ')
	dst.WriteString(reqURI)
	dst.WriteString(" HTTP/1.1\r\nHost: ")
	dst.WriteString(host)
	dst.WriteString("\r\n")
	if tmpl.userAgent != "" {
		dst.WriteString("User-Agent: ")
		dst.WriteString(tmpl.userAgent)
		dst.WriteString("\r\n")
	}
	dst.WriteString("Content-Length: ")
	writeDecimal(dst, len(payload))
	dst.WriteString("\r\n")
	dst.Write(tmpl.beforeReferer)

	// Default XPadding placement replaces the query with x_padding=<repeat-x>.
	refererBase, _, _ := strings.Cut(baseURL, "?")
	dst.WriteString("Referer: ")
	dst.WriteString(refererBase)
	dst.WriteString("?x_padding=")
	for paddingLen >= len(h1XPaddingChunk) {
		dst.WriteString(h1XPaddingChunk)
		paddingLen -= len(h1XPaddingChunk)
	}
	if paddingLen > 0 {
		dst.WriteString(h1XPaddingChunk[:paddingLen])
	}
	dst.WriteString("\r\n")
	dst.Write(tmpl.afterReferer)
	dst.WriteString("\r\n")
	dst.Write(payload)
}

func writeDecimal(dst *bytes.Buffer, n int) {
	var digits [20]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	if i == len(digits) {
		dst.WriteByte('0')
		return
	}
	dst.Write(digits[i:])
}
