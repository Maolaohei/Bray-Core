package main

import (
	"context"
	"fmt"
	"io"
	stdnet "net"
	"os"
	"runtime/pprof"
	"time"

	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/transport/internet"
	"github.com/xtls/xray-core/transport/internet/splithttp"
	xtls "github.com/xtls/xray-core/transport/internet/tls"
)

func (s *captureServer) labelLatest(label string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.traces) == 0 {
		return 0
	}
	t := s.traces[len(s.traces)-1]
	t.setLabel(label)
	return t.ID
}

func (s *captureServer) markLatest(kind, detail string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.traces) > 0 {
		s.traces[len(s.traces)-1].mark("client", kind, detail)
	}
}

func dialOurs(srv *captureServer, path, mode string, delayMicros int, chunkPolicy string) (stdnet.Conn, func(), error) {
	h2 := fmt.Sprintf(`{"h2Browser":"chromium","streamFlushDelayMicros":%d`, delayMicros)
	if chunkPolicy != "" {
		h2 += fmt.Sprintf(`,"streamChunkPolicy":%q`, chunkPolicy)
	}
	h2 += "}"
	sec := &xtls.Config{PinnedPeerCertSha256: [][]byte{srv.pin}, NextProtocol: []string{"h2"}}
	clientConfig := &internet.MemoryStreamConfig{
		ProtocolName: "xhttp",
		ProtocolSettings: &splithttp.Config{
			Path: path, Mode: mode, H2Params: []byte(h2),
		},
		SecurityType: "tls", SecuritySettings: sec,
	}
	d, err := splithttp.NewDialer(context.Background(), clientConfig)
	if err != nil {
		return nil, nil, err
	}
	cleanupDialer := func() {
		if closer, ok := d.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	conn, err := d.Dial(ctx, net.TCPDestination(net.LocalHostIP, net.Port(srv.port())))
	if err != nil {
		cleanupDialer()
		return nil, nil, err
	}
	cleanup := func() {
		_ = conn.Close()
		cleanupDialer()
	}
	return conn, cleanup, nil
}

func writeChunks(conn stdnet.Conn, total, chunk int) error {
	payload := make([]byte, chunk)
	for i := range payload {
		payload[i] = byte(i*29 + i/8192)
	}
	for remaining := total; remaining > 0; {
		n := min(chunk, remaining)
		written, err := conn.Write(payload[:n])
		if err != nil || written != n {
			return fmt.Errorf("write %d/%d: %w", written, n, err)
		}
		remaining -= n
	}
	return nil
}

func runOurUpload(srv *captureServer, label, mode, path string, cfg captureConfig, delayMicros int, cancel bool) error {
	conn, cleanup, err := dialOurs(srv, path, mode, delayMicros, cfg.StreamChunkPolicy)
	if err != nil {
		return fmt.Errorf("%s dial: %w", label, err)
	}
	defer cleanup()
	srv.labelLatest(label)
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	total := cfg.UploadBytes
	if cancel {
		// Same upper bound as the browser's cancelled ReadableStream. The
		// deadline below, not the payload limit, normally ends this probe.
		total = 16 << 20
	}
	if cancel {
		// Mirror the browser probe: 8 KiB application writes paced one per
		// millisecond, then abort at 80 ms while the request is still open.
		payload := make([]byte, cfg.UploadChunk)
		deadline := time.Now().Add(80 * time.Millisecond)
		written := 0
		for written < total && time.Now().Before(deadline) {
			n := min(cfg.UploadChunk, total-written)
			w, err := conn.Write(payload[:n])
			if err != nil || w != n {
				return fmt.Errorf("%s write %d/%d: %w", label, w, n, err)
			}
			written += n
			time.Sleep(time.Millisecond)
		}
		srv.markLatest("cancel", fmt.Sprintf("client aborts after %d paced bytes", written))
		return nil
	}
	if err := writeChunks(conn, total, cfg.UploadChunk); err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	ack := make([]byte, 32)
	if _, err := io.ReadFull(conn, ack); err != nil {
		return fmt.Errorf("%s acknowledgement: %w", label, err)
	}
	srv.markLatest("phase_end", "acknowledgement received")
	time.Sleep(50 * time.Millisecond)
	return nil
}

func runOurDownload(srv *captureServer, label, mode, path string, cfg captureConfig, delayMicros int, cancel bool) error {
	conn, cleanup, err := dialOurs(srv, path, mode, delayMicros, cfg.StreamChunkPolicy)
	if err != nil {
		return fmt.Errorf("%s dial: %w", label, err)
	}
	defer cleanup()
	srv.labelLatest(label)
	total := cfg.DownloadBytes
	if label == "ours-idle" {
		total = 65536
	}
	if cancel {
		total = cfg.CancelReadBytes
	}
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	got := make([]byte, total)
	if _, err := io.ReadFull(conn, got); err != nil {
		return fmt.Errorf("%s read: %w", label, err)
	}
	if cancel {
		srv.markLatest("cancel", "client closes during download")
		return nil
	}
	if label == "ours-idle" {
		srv.markLatest("idle_start", fmt.Sprintf("waiting %dms", cfg.IdleMillis))
		time.Sleep(time.Duration(cfg.IdleMillis) * time.Millisecond)
		srv.markLatest("idle_end", "normal close after idle")
		return nil
	}
	srv.markLatest("phase_end", "download consumed")
	time.Sleep(50 * time.Millisecond)
	return nil
}

var stageFilter string

func runOurs(srv *captureServer, cfg captureConfig) ([]map[string]any, error) {
	var runs []map[string]any
	run := func(label string, fn func() error) error {
		if stageFilter != "" && label != stageFilter {
			return nil
		}
		fmt.Fprintln(os.Stderr, "running", label)
		start := time.Now()
		watchdog := time.AfterFunc(20*time.Second, func() {
			pprof.Lookup("goroutine").WriteTo(os.Stderr, 2)
			os.Exit(2)
		})
		err := fn()
		watchdog.Stop()
		row := map[string]any{"label": label, "elapsed_ms": time.Since(start).Milliseconds()}
		if err != nil {
			row["error"] = err.Error()
			runs = append(runs, row)
			return err
		}
		runs = append(runs, row)
		time.Sleep(150 * time.Millisecond)
		return nil
	}
	if err := run("ours-upload-stream-one", func() error {
		return runOurUpload(srv, "ours-upload-stream-one", "stream-one", "/upload", cfg, 0, false)
	}); err != nil {
		return runs, err
	}
	if err := run("ours-upload-64k-stream-one", func() error {
		cfg64 := cfg
		cfg64.UploadChunk = 65536
		return runOurUpload(srv, "ours-upload-64k-stream-one", "stream-one", "/upload", cfg64, 0, false)
	}); err != nil {
		return runs, err
	}
	if err := run("ours-upload-stream-up", func() error {
		return runOurUpload(srv, "ours-upload-stream-up", "stream-up", "/upload", cfg, 0, false)
	}); err != nil {
		return runs, err
	}
	if err := run("ours-download-stream-one", func() error {
		return runOurDownload(srv, "ours-download-stream-one", "stream-one", "/downloadone", cfg, 0, false)
	}); err != nil {
		return runs, err
	}
	if err := run("ours-download-stream-up", func() error {
		return runOurDownload(srv, "ours-download-stream-up", "stream-up", "/downloadup", cfg, 0, false)
	}); err != nil {
		return runs, err
	}
	if err := run("ours-cancel-download-stream-one", func() error {
		return runOurDownload(srv, "ours-cancel-download-stream-one", "stream-one", "/canceldownone", cfg, 0, true)
	}); err != nil {
		return runs, err
	}
	if err := run("ours-cancel-download-stream-up", func() error {
		return runOurDownload(srv, "ours-cancel-download-stream-up", "stream-up", "/canceldownup", cfg, 0, true)
	}); err != nil {
		return runs, err
	}
	if err := run("ours-cancel-upload-stream-one", func() error {
		return runOurUpload(srv, "ours-cancel-upload-stream-one", "stream-one", "/cancelup", cfg, 0, true)
	}); err != nil {
		return runs, err
	}
	if err := run("ours-cancel-upload-stream-up", func() error {
		return runOurUpload(srv, "ours-cancel-upload-stream-up", "stream-up", "/cancelup", cfg, 0, true)
	}); err != nil {
		return runs, err
	}
	if err := run("ours-idle", func() error {
		return runOurDownload(srv, "ours-idle", "stream-one", "/idle", cfg, 0, false)
	}); err != nil {
		return runs, err
	}
	return runs, nil
}
