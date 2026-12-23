package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

type captureResult struct {
	CapturedAtUTC string           `json:"captured_at_utc"`
	Config        captureConfig    `json:"config"`
	Meta          map[string]any   `json:"meta"`
	Runs          []map[string]any `json:"runs,omitempty"`
	Connections   []*connTrace     `json:"connections"`
}

func main() {
	which := flag.String("which", "chrome", "chrome, ours, or all")
	only := flag.String("only", "", "when which=ours, run only this labelled phase")
	out := flag.String("out", "", "path for the JSON trace")
	chrome := flag.String("chrome", defaultChromePath(), "Google Chrome executable")
	cfg := captureConfig{}
	streamPolicy := flag.String("ours-policy", "", "optional streamChunkPolicy for ours (chromium; legacy source maps to chromium; empty keeps old full coalescer)")
	flag.IntVar(&cfg.UploadBytes, "upload-bytes", 2<<20, "bulk upload payload bytes")
	flag.IntVar(&cfg.DownloadBytes, "download-bytes", 16<<20, "bulk download payload bytes")
	flag.IntVar(&cfg.DownloadChunk, "download-chunk", 16375, "server DATA payload bytes per frame")
	flag.IntVar(&cfg.UploadChunk, "upload-chunk", 8192, "XHTTP application write size")
	flag.IntVar(&cfg.IdleMillis, "idle-ms", 50000, "quiet interval after the completed download")
	flag.IntVar(&cfg.CancelReadBytes, "cancel-bytes", 256<<10, "bytes transferred before a cancellation probe")
	flag.Parse()
	cfg.StreamChunkPolicy = *streamPolicy
	if *which != "chrome" && *which != "ours" && *which != "all" {
		fmt.Fprintln(os.Stderr, "-which must be chrome, ours, or all")
		os.Exit(2)
	}
	cfg = cfg.withDefaults()
	srv, err := newCaptureServer(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "start capture server:", err)
		os.Exit(1)
	}
	result := &captureResult{CapturedAtUTC: time.Now().UTC().Format(time.RFC3339Nano), Config: cfg, Meta: map[string]any{}}
	result.Meta["server_initial_settings"] = "Go 1.27 net/http HTTP/2 defaults: max frame 1MiB, concurrent streams 250, header list 1048896, header table 4096, stream window 1MiB, connection window 1MiB"
	result.Meta["data_source"] = "synthetic local payloads; no external sites or real user traffic"
	var captureErr error
	if *which == "chrome" || *which == "all" {
		if *chrome == "" {
			captureErr = fmt.Errorf("Chrome executable not found")
		} else {
			meta, err := runChromeCapture(*chrome, srv, cfg)
			if err != nil {
				captureErr = err
			}
			result.Meta["chrome"] = meta
		}
	}
	if captureErr == nil && (*which == "ours" || *which == "all") {
		stageFilter = *only
		runs, err := runOurs(srv, cfg)
		result.Runs = runs
		if err != nil {
			captureErr = err
		}
	}
	srv.close()
	for _, tr := range srv.snapshot() {
		tr.mu.Lock()
		result.Connections = append(result.Connections, tr)
		tr.mu.Unlock()
	}
	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "encode trace:", err)
		os.Exit(1)
	}
	data = append(data, '\n')
	if *out == "" {
		_, err = os.Stdout.Write(data)
	} else {
		err = os.MkdirAll(filepath.Dir(*out), 0o755)
		if err == nil {
			err = os.WriteFile(*out, data, 0o644)
		}
	}
	if err == nil && captureErr != nil {
		err = captureErr
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "capture:", err)
		os.Exit(1)
	}
	for _, tr := range srv.snapshot() {
		fmt.Fprintf(os.Stderr, "connection %d %s: %d events\n", tr.ID, tr.Label, len(tr.Events))
	}
}
