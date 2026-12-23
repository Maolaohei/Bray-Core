package splithttp

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/xtls/xray-core/common/log"
)

type capturedLogEntry struct {
	severity log.Severity
	text     string
}

type capturedLogHandler struct {
	mu      sync.Mutex
	entries []capturedLogEntry
}

func (h *capturedLogHandler) Handle(msg log.Message) {
	entry := capturedLogEntry{text: msg.String()}
	if general, ok := msg.(*log.GeneralMessage); ok {
		entry.severity = general.Severity
	}
	h.mu.Lock()
	h.entries = append(h.entries, entry)
	h.mu.Unlock()
}

func (h *capturedLogHandler) snapshot() []capturedLogEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]capturedLogEntry(nil), h.entries...)
}

func captureSplithttpLogs(t *testing.T) *capturedLogHandler {
	t.Helper()
	handler := &capturedLogHandler{}
	log.RegisterHandler(handler)
	t.Cleanup(func() {
		log.RegisterHandler(log.NewLogger(log.CreateStdoutLogWriter()))
	})
	return handler
}

func TestStreamChunkPolicyDecode(t *testing.T) {
	logs := captureSplithttpLogs(t)
	_, options, err := DecodeH2Params([]byte(`{"h2Browser":"chromium","streamChunkPolicy":"source"}`))
	if err != nil {
		t.Fatal(err)
	}
	if options.StreamChunkPolicy != "chromium" || !options.legacySourcePolicy {
		t.Fatalf("legacy source decoded to policy %q (legacy=%v), want chromium alias", options.StreamChunkPolicy, options.legacySourcePolicy)
	}
	entries := logs.snapshot()
	if len(entries) != 1 {
		t.Fatalf("legacy source emitted %d log entries, want 1: %+v", len(entries), entries)
	}
	if entries[0].severity != log.Severity_Warning {
		t.Fatalf("legacy source log severity = %v, want Warning", entries[0].severity)
	}
	for _, want := range []string{`streamChunkPolicy "source"`, "removed", "no longer maintained", `"chromium"`, "stability", "Chrome", "future release"} {
		if !strings.Contains(entries[0].text, want) {
			t.Fatalf("legacy source warning %q lacks %q", entries[0].text, want)
		}
	}

	_, options, err = DecodeH2Params([]byte(`{"h2Browser":"chromium","streamChunkPolicy":" Chromium "}`))
	if err != nil {
		t.Fatal(err)
	}
	if options.StreamChunkPolicy != "chromium" || options.legacySourcePolicy {
		t.Fatalf("explicit chromium decoded to %q (legacy=%v)", options.StreamChunkPolicy, options.legacySourcePolicy)
	}
	if got := len(logs.snapshot()); got != 1 {
		t.Fatalf("explicit chromium emitted a warning; total log entries = %d", got)
	}

	if _, _, err := DecodeH2Params([]byte(`{"streamChunkPolicy":"random"}`)); err == nil || !strings.Contains(err.Error(), "expected full or chromium") {
		t.Fatalf("invalid policy error = %v, want expected full or chromium", err)
	}
}

func TestNormalizeH2ParamsRewritesLegacySourcePolicy(t *testing.T) {
	logs := captureSplithttpLogs(t)
	raw := []byte(`{"h2Browser":"chromium","streamChunkPolicy":"source","maxBufferedBytes":1048576}`)
	got, err := NormalizeH2Params(raw, "")
	if err != nil {
		t.Fatal(err)
	}
	var fields struct {
		Browser           string `json:"h2Browser"`
		StreamChunkPolicy string `json:"streamChunkPolicy"`
		MaxBufferedBytes  int64  `json:"maxBufferedBytes"`
	}
	if err := json.Unmarshal(got, &fields); err != nil {
		t.Fatalf("decode normalized h2Params %q: %v", got, err)
	}
	if fields.Browser != H2BrowserChromium || fields.StreamChunkPolicy != "chromium" || fields.MaxBufferedBytes != 1<<20 {
		t.Fatalf("normalized legacy h2Params = %+v, raw %q", fields, got)
	}
	if string(raw) != `{"h2Browser":"chromium","streamChunkPolicy":"source","maxBufferedBytes":1048576}` {
		t.Fatalf("NormalizeH2Params mutated its input: %q", raw)
	}
	if entries := logs.snapshot(); len(entries) != 1 || entries[0].severity != log.Severity_Warning {
		t.Fatalf("legacy normalization logs = %+v, want one warning", entries)
	}
	_, options, err := DecodeH2Params(got)
	if err != nil {
		t.Fatal(err)
	}
	if options.StreamChunkPolicy != "chromium" || options.legacySourcePolicy || options.MaxBufferedBytes != 1<<20 {
		t.Fatalf("normalized legacy options = %+v", options)
	}
	if gotLogs := len(logs.snapshot()); gotLogs != 1 {
		t.Fatalf("normalized config warned again at runtime decode; log entries = %d", gotLogs)
	}

	// The alias also normalizes when the browser is supplied separately by
	// the top-level configuration.
	got, err = NormalizeH2Params([]byte(`{"streamChunkPolicy":"source"}`), "Chromium")
	if err != nil {
		t.Fatal(err)
	}
	fields = struct {
		Browser           string `json:"h2Browser"`
		StreamChunkPolicy string `json:"streamChunkPolicy"`
		MaxBufferedBytes  int64  `json:"maxBufferedBytes"`
	}{}
	if err := json.Unmarshal(got, &fields); err != nil {
		t.Fatalf("decode normalized top-level-browser h2Params %q: %v", got, err)
	}
	if fields.Browser != H2BrowserChromium || fields.StreamChunkPolicy != "chromium" {
		t.Fatalf("normalized top-level-browser h2Params = %+v, raw %q", fields, got)
	}
}

func TestChromiumResponseCoalescing(t *testing.T) {
	cases := []struct {
		browser string
		want    bool
	}{
		{H2BrowserChromium, true},
		{H2BrowserFirefox, false},
		{H2BrowserGolang, false},
		{H2BrowserAuto, false},
	}
	for _, tc := range cases {
		if got := chromiumResponseCoalescing(tc.browser); got != tc.want {
			t.Fatalf("chromiumResponseCoalescing(%q) = %v, want %v", tc.browser, got, tc.want)
		}
	}
}
