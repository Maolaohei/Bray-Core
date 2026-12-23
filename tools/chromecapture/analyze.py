#!/usr/bin/env python3
"""Summarize chromecapture JSON without retaining or inspecting payload bytes.

Usage:
  python tools/chromecapture/analyze.py docs/evidence/chrome159/chrome-run1.json ...
"""
from __future__ import annotations
import argparse
import collections
import json
import os
from pathlib import Path
import sys

def chrome_phase(path: str) -> str | None:
    p = path.split("?", 1)[0]
    if p == "/":
        return "page"
    if p == "/done":
        return "done"
    for marker in ("upload-bulk", "upload-64k", "download-bulk", "cancel-download", "cancel-upload"):
        if marker in p:
            return marker
    return p

def phase_name(c: dict, detail: str) -> str:
    if c.get("Label"):
        return c["Label"]
    if "path=" in detail:
        raw = detail.split("path=", 1)[1].split(" ", 1)[0]
        return chrome_phase(raw) or raw
    return "unknown"

def summarize_phase(name: str, req: dict, sub: list[dict]) -> dict:
    def is_c2s_frame(e: dict) -> bool:
        return e.get("layer") == "h2" and e.get("kind") == "frame" and e.get("dir") == "c2s"

    data = [e for e in sub if is_c2s_frame(e) and e.get("type") == "DATA"]
    nonzero = [e for e in data if (e.get("data_len", e.get("len", 0)) or 0) > 0]
    sizes = collections.Counter(e.get("data_len", e.get("len", 0)) for e in nonzero)
    req_t = req["t_ns"]
    update = []
    for e in sub:
        if is_c2s_frame(e) and e.get("type") == "WINDOW_UPDATE":
            update.append({
                "stream": e.get("stream", 0) or 0,
                "increment": int(e["detail"].split("=")[1]),
                "after_request_ms": round((e["t_ns"] - req_t) / 1e6, 2),
            })
    rst = []
    for e in sub:
        if is_c2s_frame(e) and e.get("type") == "RST_STREAM":
            rst.append({
                "stream": e.get("stream", 0) or 0,
                "code": e.get("code", ""),
                "after_request_ms": round((e["t_ns"] - req_t) / 1e6, 2),
            })
    s2c_tls = [e.get("len", 0) for e in sub if e.get("layer") == "tls" and e.get("dir") == "s2c"]
    s2c_big = collections.Counter(n for n in s2c_tls if n > 1000)
    starts = [e["t_ns"] for e in nonzero]
    end = max(starts) if starts else None
    return {
        "name": name,
        "conn_id": None,
        "request_t_ms": round(req_t / 1e6, 2),
        "data_nonzero_frames": len(nonzero),
        "data_bytes": sum(sizes[k] * v for k, v in sizes.items()),
        "data_sizes": [[k, sizes[k]] for k in sorted(sizes, key=lambda x: (-sizes[x], -x))],
        "data_end_stream_frames": sum(1 for e in data if "END_STREAM" in (e.get("flags") or "")),
        "data_padded_frames": sum(1 for e in data if e.get("padding", 0) > 0),
        "data_first_to_last_ms": None if end is None else round((end - min(starts)) / 1e6, 2),
        "window_updates": update,
        "reset": rst,
        "s2c_tls_big": [[k, s2c_big[k]] for k in sorted(s2c_big, key=lambda x: (-s2c_big[x], -x))],
        "s2c_tls_records_total": len(s2c_tls),
    }

def summarize(path: Path) -> dict:
    p = json.loads(path.read_text(encoding="utf-8"))
    phases = []
    for c in p["connections"]:
        ev = c["Events"]
        out = []
        if c.get("Label"):
            starts = [i for i, e in enumerate(ev) if e.get("kind") == "request"]
            if starts:
                out.append((phase_name(c, ev[starts[0]].get("detail", "")), ev[starts[0]], ev[starts[0]:]))
        else:
            starts = [i for i, e in enumerate(ev) if e.get("kind") == "request"]
            for j, ri in enumerate(starts):
                ei = starts[j + 1] if j + 1 < len(starts) else len(ev)
                out.append((phase_name(c, ev[ri].get("detail", "")), ev[ri], ev[ri:ei]))
        for name, req, sub in out:
            row = summarize_phase(name, req, sub)
            row["conn_id"] = c.get("ID")
            phases.append(row)
    return {
        "file": str(path.as_posix()),
        "captured_at_utc": p.get("captured_at_utc"),
        "policy": p.get("config", {}).get("StreamChunkPolicy", ""),
        "chrome": p.get("meta", {}).get("chrome"),
        "runs": p.get("runs", []),
        "connections": len(p.get("connections", [])),
        "phases": phases,
    }

def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("files", nargs="+", type=Path)
    ap.add_argument("--output", type=Path)
    args = ap.parse_args()
    rows = [summarize(path) for path in args.files]
    text = json.dumps(rows, indent=2, ensure_ascii=True) + "\n"
    if args.output:
        args.output.write_text(text, encoding="utf-8")
    else:
        sys.stdout.write(text)

if __name__ == "__main__":
    main()
