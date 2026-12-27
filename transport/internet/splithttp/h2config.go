package splithttp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/xtls/xray-core/common/errors"
	"github.com/xtls/xray-core/common/http2"
	"github.com/xtls/xray-core/transport/internet/reality"
	"github.com/xtls/xray-core/transport/internet/tls"
)

const (
	H2BrowserAuto     = "auto"
	H2BrowserChromium = "chromium"
	H2BrowserFirefox  = "firefox"
	H2BrowserGolang   = "golang"
	H2BrowserSafari   = "safari"

	h2BrowserField         = "h2Browser"
	h2MaxBufferedField     = "maxBufferedBytes"
	h2MaxTotalPrepaidField = "maxTotalPrepaidBytes"
	h2MaxStreamBufferField = "maxStreamBufferBytes"
	h2StreamFlushField     = "streamFlushDelayMicros"
	h2StreamChunkField     = "streamChunkPolicy"
	defaultH2MaxBuffered   = int64(32 << 20)

	streamChunkPolicySourceWarning = `streamChunkPolicy "source" has been removed as a standalone mode and is no longer maintained; using "chromium" instead, which has better stability and Chrome emulation. This compatibility mapping will be removed in a future release, after which "source" will be rejected.`
)

// H2Options are Bray-Core extensions carried alongside the standard
// net/http.HTTP2Config inside the existing h2Params JSON object.
type H2Options struct {
	Browser string
	// MaxBufferedBytes bounds unread response data per connection in Chromium
	// mode, including the peer's initial connection window. Zero selects
	// defaultH2MaxBuffered; negative disables the extra budget.
	MaxBufferedBytes int64
	// MaxTotalPrepaidBytes bounds prepaid unread response bytes across all
	// connections of one outbound client. Zero disables the aggregate cap;
	// negative values are rejected. Initial per-connection windows are not
	// included in this aggregate allowance.
	MaxTotalPrepaidBytes int64
	// MaxStreamBufferBytes optionally caps the per-request framing scratch
	// buffer. Zero keeps the profile default; explicit values must be within
	// http2.MinimumMaxStreamBufferBytes..http2.MaximumMaxStreamBufferBytes.
	MaxStreamBufferBytes int
	// StreamFlushDelay bounds how long a partial Chromium stream chunk is
	// retained. Zero uses the built-in default, positive values override it,
	// and a negative value disables stream coalescing for tuning/rollback.
	// It is encoded as streamFlushDelayMicros in JSON.
	StreamFlushDelay time.Duration
	// StreamChunkPolicy selects upload shaping for Chromium stream modes.
	// Empty/"full" keeps the fixed full-frame coalescer; "chromium" lets
	// overlapping writes fill a bounded queue of full frames while preserving
	// immediate availability of a trailing partial frame. The removed
	// "source" value is accepted only as a temporary alias for "chromium".
	StreamChunkPolicy string
	// legacySourcePolicy records that the decoded configuration used the
	// removed "source" alias. NormalizeH2Params rewrites it to "chromium".
	legacySourcePolicy bool
}

// h2ParamFields is the JSON-settable part of net/http.HTTP2Config.
// CountError is a Go callback and cannot be represented in JSON.
var h2ParamFields = map[string]string{
	"maxconcurrentstreams":          "MaxConcurrentStreams",
	"strictmaxconcurrentrequests":   "StrictMaxConcurrentRequests",
	"maxdecoderheadertablesize":     "MaxDecoderHeaderTableSize",
	"maxencoderheadertablesize":     "MaxEncoderHeaderTableSize",
	"maxreadframesize":              "MaxReadFrameSize",
	"maxreceivebufferperconnection": "MaxReceiveBufferPerConnection",
	"maxreceivebufferperstream":     "MaxReceiveBufferPerStream",
	"sendpingtimeout":               "SendPingTimeout",
	"pingtimeout":                   "PingTimeout",
	"writebytetimeout":              "WriteByteTimeout",
	"permitprohibitedciphersuites":  "PermitProhibitedCipherSuites",
}

// NormalizeH2Browser validates a browser profile selector.
func NormalizeH2Browser(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", H2BrowserAuto:
		return H2BrowserAuto, nil
	case H2BrowserChromium:
		return H2BrowserChromium, nil
	case H2BrowserFirefox:
		return H2BrowserFirefox, nil
	case H2BrowserGolang:
		return H2BrowserGolang, nil
	case H2BrowserSafari:
		return H2BrowserSafari, nil
	default:
		return "", fmt.Errorf("invalid h2Browser %q: expected auto, chromium, firefox, safari, or golang", value)
	}
}

// DecodeH2Params parses h2Params and returns both the standard HTTP/2
// configuration and Bray-Core's client options.
func DecodeH2Params(raw []byte) (*http.HTTP2Config, H2Options, error) {
	options := H2Options{Browser: H2BrowserAuto}
	if len(raw) == 0 {
		return nil, options, nil
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, options, fmt.Errorf("invalid h2Params: expected a JSON object")
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, options, fmt.Errorf("invalid h2Params: %w", err)
	}
	if fields == nil {
		return nil, options, fmt.Errorf("invalid h2Params: expected a JSON object")
	}

	filtered := make(map[string]json.RawMessage, len(fields))
	seen := make(map[string]string, len(fields))
	for key, value := range fields {
		lower := strings.ToLower(key)
		if previous, ok := seen[lower]; ok {
			return nil, options, fmt.Errorf("invalid h2Params: duplicate field %q (also %q)", key, previous)
		}
		seen[lower] = key

		if lower == strings.ToLower(h2BrowserField) {
			var valueString string
			if err := json.Unmarshal(value, &valueString); err != nil {
				return nil, options, fmt.Errorf("invalid h2Params.%s: expected a string", key)
			}
			normalized, err := NormalizeH2Browser(valueString)
			if err != nil {
				return nil, options, err
			}
			options.Browser = normalized
			continue
		}
		if lower == strings.ToLower(h2MaxBufferedField) {
			var valueInt int64
			if err := json.Unmarshal(value, &valueInt); err != nil {
				return nil, options, fmt.Errorf("invalid h2Params.%s: expected an integer number of bytes", key)
			}
			if valueInt < -1 {
				return nil, options, fmt.Errorf("invalid h2Params.%s %d: expected -1 (disabled), 0 (default), or a positive byte count", key, valueInt)
			}
			options.MaxBufferedBytes = valueInt
			continue
		}
		if lower == strings.ToLower(h2MaxTotalPrepaidField) {
			var valueInt int64
			if err := json.Unmarshal(value, &valueInt); err != nil {
				return nil, options, fmt.Errorf("invalid h2Params.%s: expected an integer number of bytes", key)
			}
			if valueInt < 0 {
				return nil, options, fmt.Errorf("invalid h2Params.%s %d: expected 0 (disabled) or a positive byte count", key, valueInt)
			}
			options.MaxTotalPrepaidBytes = valueInt
			continue
		}
		if lower == strings.ToLower(h2MaxStreamBufferField) {
			var valueInt int64
			if err := json.Unmarshal(value, &valueInt); err != nil {
				return nil, options, fmt.Errorf("invalid h2Params.%s: expected an integer number of bytes", key)
			}
			if valueInt != 0 && (valueInt < http2.MinimumMaxStreamBufferBytes || valueInt > http2.MaximumMaxStreamBufferBytes) {
				return nil, options, fmt.Errorf("invalid h2Params.%s %d: expected 0 (default) or %d..%d bytes", key, valueInt, http2.MinimumMaxStreamBufferBytes, http2.MaximumMaxStreamBufferBytes)
			}
			options.MaxStreamBufferBytes = int(valueInt)
			continue
		}
		if lower == strings.ToLower(h2StreamChunkField) {
			var valueString string
			if err := json.Unmarshal(value, &valueString); err != nil {
				return nil, options, fmt.Errorf("invalid h2Params.%s: expected a string", key)
			}
			normalized := strings.ToLower(strings.TrimSpace(valueString))
			switch normalized {
			case "source":
				// "source" was retired as a standalone mode. Keep parsing
				// old configurations so they transparently use the more
				// stable Chromium-shaped path, but tell the user that the
				// compatibility alias itself will eventually be removed.
				options.legacySourcePolicy = true
				normalized = "chromium"
				errors.LogWarning(context.Background(), streamChunkPolicySourceWarning)
			case "full", "chromium":
			default:
				return nil, options, fmt.Errorf("invalid h2Params.%s %q: expected full or chromium", key, valueString)
			}
			options.StreamChunkPolicy = normalized
			continue
		}
		if lower == strings.ToLower(h2StreamFlushField) {
			var valueInt int64
			if err := json.Unmarshal(value, &valueInt); err != nil {
				return nil, options, fmt.Errorf("invalid h2Params.%s: expected an integer number of microseconds", key)
			}
			if valueInt < -1 || valueInt > 1_000_000 {
				return nil, options, fmt.Errorf("invalid h2Params.%s %d: expected -1 (disabled), 0 (default), or 1..1000000 microseconds", key, valueInt)
			}
			options.StreamFlushDelay = time.Duration(valueInt) * time.Microsecond
			continue
		}

		canonical, ok := h2ParamFields[lower]
		if !ok {
			return nil, options, fmt.Errorf("unsupported h2Params field %q", key)
		}
		filtered[canonical] = value
	}

	if len(filtered) == 0 {
		return nil, options, nil
	}
	normalized, err := json.Marshal(filtered)
	if err != nil {
		return nil, options, fmt.Errorf("invalid h2Params: %w", err)
	}
	config := new(http.HTTP2Config)
	if err := json.Unmarshal(normalized, config); err != nil {
		return nil, options, fmt.Errorf("invalid h2Params: %w", err)
	}
	if err := validateH2Params(config); err != nil {
		return nil, options, err
	}
	return config, options, nil
}

func validateH2Params(config *http.HTTP2Config) error {
	for name, value := range map[string]int{
		"MaxConcurrentStreams":      config.MaxConcurrentStreams,
		"MaxDecoderHeaderTableSize": config.MaxDecoderHeaderTableSize,
		"MaxEncoderHeaderTableSize": config.MaxEncoderHeaderTableSize,
	} {
		if value != 0 && (value < 1 || uint64(value) > math.MaxUint32) {
			return fmt.Errorf("invalid h2Params.%s %d: expected 1..%d", name, value, uint64(math.MaxUint32))
		}
	}
	if value := config.MaxReadFrameSize; value != 0 && (value < 16<<10 || value > 1<<24-1) {
		return fmt.Errorf("invalid h2Params.MaxReadFrameSize %d: expected %d..%d", value, 16<<10, 1<<24-1)
	}
	if value := config.MaxReceiveBufferPerConnection; value != 0 && (value < 65535 || int64(value) > math.MaxInt32) {
		return fmt.Errorf("invalid h2Params.MaxReceiveBufferPerConnection %d: expected %d..%d", value, 65535, math.MaxInt32)
	}
	if value := config.MaxReceiveBufferPerStream; value != 0 && (value < 1 || int64(value) > math.MaxInt32) {
		return fmt.Errorf("invalid h2Params.MaxReceiveBufferPerStream %d: expected 1..%d", value, math.MaxInt32)
	}
	for name, value := range map[string]time.Duration{
		"SendPingTimeout":  config.SendPingTimeout,
		"PingTimeout":      config.PingTimeout,
		"WriteByteTimeout": config.WriteByteTimeout,
	} {
		if value < 0 {
			return fmt.Errorf("invalid h2Params.%s %d: expected a non-negative duration", name, value)
		}
	}
	return nil
}

// NormalizeH2Params validates the user-supplied h2Params/h2Browser pair and
// stores the browser selector alongside the standard HTTP/2 settings. The
// browser selector travels in the existing h2Params byte field so no protobuf
// schema change is needed; server-side net/http decoding ignores that key.
func NormalizeH2Params(raw []byte, browser string) ([]byte, error) {
	_, options, hasEmbedded, err := decodeH2ParamsDetailed(raw)
	if err != nil {
		return nil, err
	}
	if options.legacySourcePolicy {
		raw, err = rewriteLegacyStreamChunkPolicy(raw)
		if err != nil {
			return nil, fmt.Errorf("normalize legacy h2Params.%s: %w", h2StreamChunkField, err)
		}
	}
	provided := strings.TrimSpace(browser) != ""
	normalized, err := NormalizeH2Browser(browser)
	if err != nil {
		return nil, err
	}
	if !provided {
		return raw, nil
	}
	if hasEmbedded && options.Browser != normalized {
		return nil, fmt.Errorf("h2Browser %q conflicts with h2Params.%s %q", normalized, h2BrowserField, options.Browser)
	}
	if hasEmbedded {
		return raw, nil
	}

	fields := make(map[string]json.RawMessage)
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, fmt.Errorf("invalid h2Params: %w", err)
		}
	}
	value, err := json.Marshal(normalized)
	if err != nil {
		return nil, err
	}
	fields[h2BrowserField] = value
	normalizedRaw, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("invalid h2Params: %w", err)
	}
	return normalizedRaw, nil
}

// rewriteLegacyStreamChunkPolicy canonicalizes the retired "source" alias in
// stored configuration. DecodeH2Params has already emitted the one-time
// warning; rewriting the returned h2Params prevents the same config from
// warning again when the dialer or listener decodes it at runtime.
func rewriteLegacyStreamChunkPolicy(raw []byte) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	for key := range fields {
		if strings.EqualFold(key, h2StreamChunkField) {
			fields[key] = json.RawMessage(`"chromium"`)
		}
	}
	return json.Marshal(fields)
}

func decodeH2ParamsDetailed(raw []byte) (*http.HTTP2Config, H2Options, bool, error) {
	config, options, err := DecodeH2Params(raw)
	if err != nil {
		return nil, H2Options{}, false, err
	}
	if len(raw) == 0 {
		return config, options, false, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, H2Options{}, false, err
	}
	_, hasBrowser := fields[h2BrowserField]
	if !hasBrowser {
		for key := range fields {
			if strings.EqualFold(key, h2BrowserField) {
				hasBrowser = true
				break
			}
		}
	}
	return config, options, hasBrowser, nil
}

// fingerprintH2Browser maps the ClientHello family actually selected by the
// dialer to its matching HTTP/2 profile. supported is false for uTLS families
// for which this package has no matching profile.
func fingerprintH2Browser(tlsConfig *tls.Config, realityConfig *reality.Config) (browser http2.Browser, family string, supported bool) {
	var fingerprintName string
	if realityConfig != nil {
		fingerprintName = realityConfig.Fingerprint
	} else if tlsConfig != nil {
		fingerprintName = tlsConfig.Fingerprint
	} else {
		// No TLS layer (for example cleartext XHTTP).
		return http2.Golang, "", true
	}
	fingerprint := tls.GetFingerprint(fingerprintName)
	if fingerprint == nil {
		// The dialer uses crypto/tls when no uTLS ClientHello is selected.
		return http2.Golang, "Golang", true
	}
	switch fingerprint.Client {
	case "Golang":
		return http2.Golang, fingerprint.Client, true
	case "Chrome":
		return http2.Chromium, fingerprint.Client, true
	case "Firefox":
		return http2.Firefox, fingerprint.Client, true
	case "Safari":
		return http2.Safari, fingerprint.Client, true
	case "Edge", "360Browser", "QQBrowser":
		return http2.Chromium, fingerprint.Client, true
	default:
		return http2.Golang, fingerprint.Client, false
	}
}

func h2BrowserOption(browser http2.Browser) string {
	switch browser {
	case http2.Chromium:
		return H2BrowserChromium
	case http2.Firefox:
		return H2BrowserFirefox
	case http2.Safari:
		return H2BrowserSafari
	default:
		return H2BrowserGolang
	}
}

// ResolveH2Browser validates an explicit profile against the TLS ClientHello
// family and, in auto mode, follows that family. Chromium-derived
// fingerprints use the Chromium HTTP/2 profile and Firefox fingerprints use
// Firefox. Selecting a different explicit family is rejected so one XHTTP
// configuration does not produce mismatched TLS and HTTP/2 identities.
func ResolveH2Browser(mode string, tlsConfig *tls.Config, realityConfig *reality.Config) (http2.Browser, error) {
	normalized, err := NormalizeH2Browser(mode)
	if err != nil {
		return http2.Golang, err
	}
	inferred, family, supported := fingerprintH2Browser(tlsConfig, realityConfig)
	if normalized == H2BrowserAuto {
		return inferred, nil
	}
	if tlsConfig == nil && realityConfig == nil {
		// Cleartext HTTP/2 or HTTP/1 has no TLS ClientHello to mismatch.
		switch normalized {
		case H2BrowserChromium:
			return http2.Chromium, nil
		case H2BrowserFirefox:
			return http2.Firefox, nil
		case H2BrowserSafari:
			return http2.Safari, nil
		default:
			return http2.Golang, nil
		}
	}
	var fingerprintName string
	if realityConfig != nil {
		fingerprintName = realityConfig.Fingerprint
	} else {
		fingerprintName = tlsConfig.Fingerprint
	}
	if !supported {
		return 0, fmt.Errorf("h2Browser %q is incompatible with TLS fingerprint %q (family %s has no matching HTTP/2 profile); use h2Browser %q or select a supported TLS fingerprint", normalized, fingerprintName, family, H2BrowserAuto)
	}
	if explicit := h2BrowserOption(inferred); normalized != explicit {
		return 0, fmt.Errorf("h2Browser %q conflicts with TLS fingerprint %q (family %s requires h2Browser %q); align the explicit settings or use %q", normalized, fingerprintName, family, explicit, H2BrowserAuto)
	}
	return inferred, nil
}
