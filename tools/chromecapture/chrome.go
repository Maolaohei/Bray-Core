package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func chromePageHTML(cfg captureConfig) string {
	script := `
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));
async function upload(path, total, chunk, gapMs) {
  let sent = 0;
  const body = new ReadableStream({
    async pull(ctrl) {
      if (sent >= total) { ctrl.close(); return; }
      const n = Math.min(chunk, total - sent);
      const bytes = new Uint8Array(n);
      bytes.fill((sent / n) & 255);
      sent += n;
      ctrl.enqueue(bytes);
      if (gapMs > 0) await sleep(gapMs);
    }
  }, { highWaterMark: 1 });
  const r = await fetch(path, { method: "POST", body, duplex: "half", cache: "no-store", headers: { "content-type": "application/octet-stream" } });
  if (!r.ok) throw new Error(path + " status " + r.status);
  await r.arrayBuffer();
}
async function download(path, total) {
  const r = await fetch(path, { cache: "no-store" });
  if (!r.ok) throw new Error(path + " status " + r.status);
  const reader = r.body.getReader();
  let got = 0;
  for (;;) {
    const { value, done } = await reader.read();
    if (done) break;
    got += value.byteLength;
  }
  if (got !== total) throw new Error(path + " got " + got + " want " + total);
}
async function cancelDownload() {
  const ac = new AbortController();
  const r = await fetch("/chrome-cancel-download", { signal: ac.signal, cache: "no-store" });
  const reader = r.body.getReader();
  let got = 0;
  while (got < __CANCEL_READ__) {
    const { value, done } = await reader.read();
    if (done) throw new Error("cancel download ended early");
    got += value.byteLength;
  }
  ac.abort();
  try { await reader.read(); } catch (_) {}
  await sleep(300);
}
async function cancelUpload() {
  const ac = new AbortController();
  let sent = 0;
  const total = 16 << 20;
  const body = new ReadableStream({
    async pull(ctrl) {
      if (sent >= total) { ctrl.close(); return; }
      const bytes = new Uint8Array(8192);
      sent += bytes.byteLength;
      ctrl.enqueue(bytes);
      await sleep(1);
    }
  }, { highWaterMark: 1 });
  const pending = fetch("/chrome-cancel-upload", { method: "POST", body, duplex: "half", signal: ac.signal, cache: "no-store" })
    .then(r => r.arrayBuffer()).catch(() => {});
  await sleep(__CANCEL_UPLOAD_MS__);
  ac.abort();
  await pending;
  await sleep(300);
}
(async () => {
  await upload("/chrome-upload-bulk", __UPLOAD__, 8192, 0);
  await sleep(250);
  await upload("/chrome-upload-64k", __UPLOAD__, 65536, 0);
  await sleep(250);
  await download("/chrome-download-bulk", __DOWNLOAD__);
  await sleep(__IDLE_MS__);
  await cancelDownload();
  await cancelUpload();
  await sleep(300);
  await fetch("/done");
})().catch(async e => {
  try { await fetch("/done?error=" + encodeURIComponent(String(e))); } catch (_) {}
});
`
	script = strings.NewReplacer(
		"__CANCEL_READ__", strconv.Itoa(cfg.CancelReadBytes),
		"__CANCEL_UPLOAD_MS__", "80",
		"__UPLOAD__", strconv.Itoa(cfg.UploadBytes),
		"__DOWNLOAD__", strconv.Itoa(cfg.DownloadBytes),
		"__IDLE_MS__", strconv.Itoa(cfg.IdleMillis),
	).Replace(script)
	return "<!doctype html><meta charset=utf-8><title>local h2 connection trace</title>" +
		"<link rel=icon href='data:,'><body><p>local synthetic capture</p><script>" + script + "</script></body>"
}

func chromeVersion(path string) string {
	// Windows is the capture host. This only labels the trace; it does not
	// participate in traffic generation.
	cmd := exec.Command("powershell", "-NoProfile", "-Command",
		fmt.Sprintf("(Get-Item -LiteralPath %q).VersionInfo.ProductVersion", path))
	out, err := cmd.Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}

func runChromeCapture(chromePath string, srv *captureServer, cfg captureConfig) (map[string]any, error) {
	profile, err := os.MkdirTemp("", "xray-chrome-capture-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(profile)
	url := fmt.Sprintf("https://localhost:%d/", srv.port())
	args := []string{
		"--headless=new", "--no-first-run", "--no-default-browser-check",
		"--disable-background-networking", "--disable-component-update", "--disable-sync",
		"--metrics-recording-only", "--disable-default-apps", "--disable-extensions",
		"--mute-audio", "--disable-quic", "--ignore-certificate-errors",
		"--user-data-dir=" + profile, url,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, chromePath, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	started := time.Now()
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	timeout := time.Duration(cfg.IdleMillis)*time.Millisecond + 45*time.Second
	var runErr error
	finished := false
	select {
	case <-srv.doneCh:
		finished = true
		// Let the final response and any immediate teardown frames arrive.
		time.Sleep(500 * time.Millisecond)
		cancel()
		runErr = <-waitDone
	case runErr = <-waitDone:
		finished = false
	case <-time.After(timeout):
		runErr = fmt.Errorf("Chrome capture timed out after %s", timeout)
		cancel()
		<-waitDone
	}
	// Chrome is an owned, throwaway headless process. The context kills it;
	// clean up crashpad/network-service children that inherited the profile.
	if cmd.Process != nil {
		kill := exec.Command("taskkill", "/PID", strconv.Itoa(cmd.Process.Pid), "/T", "/F")
		_ = kill.Run()
	}
	time.Sleep(150 * time.Millisecond)
	_ = os.RemoveAll(profile)
	meta := map[string]any{
		"engine": "real Chrome", "executable": chromePath, "version": chromeVersion(chromePath),
		"url": url, "args": args, "elapsed_ms": time.Since(started).Milliseconds(),
		"done_request_seen": finished,
	}
	if runErr != nil {
		// A killed headless browser normally returns a non-zero status on
		// Windows. Only report it as diagnostic; the trace decides validity.
		meta["process_status"] = runErr.Error()
	}
	if tail := strings.TrimSpace(stderr.String()); tail != "" {
		if len(tail) > 1500 {
			tail = tail[len(tail)-1500:]
		}
		meta["stderr_tail"] = tail
	}
	return meta, nil
}

func defaultChromePath() string {
	candidates := []string{
		`C:\Program Files\Google\Chrome\Application\chrome.exe`,
		`C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`,
		filepath.Join(os.Getenv("LOCALAPPDATA"), `Google\Chrome\Application\chrome.exe`),
	}
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}
