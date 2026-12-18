#!/usr/bin/env python3
"""Scan an Xray JSON config and list the protocol surface it needs.

Usage: python tools/protocol_scan.py config.json
"""
import json
import sys
from pathlib import Path


def scan_file(path: Path) -> None:
    data = json.loads(path.read_text(encoding="utf-8-sig"))
    for section in ("inbounds", "outbounds"):
        for i, entry in enumerate(data.get(section) or []):
            stream = entry.get("streamSettings") or {}
            settings = entry.get("settings") or {}
            flow = settings.get("flow") if isinstance(settings, dict) else None
            print(
                f"{section}[{i}] tag={entry.get('tag', '-')} "
                f"protocol={entry.get('protocol', '-')} "
                f"network={stream.get('network', 'raw')} "
                f"security={stream.get('security', 'none') or 'none'} "
                f"flow={flow or '-'}"
            )
    extras = [k for k in ("routing", "dns", "login", "policy", "stats", "metrics", "observatory") if data.get(k)]
    print("extra_sections=" + ",".join(extras))


def main() -> int:
    if len(sys.argv) != 2:
        print(__doc__.strip(), file=sys.stderr)
        return 2
    scan_file(Path(sys.argv[1]))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
