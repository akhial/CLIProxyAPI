#!/usr/bin/env python3
"""Decrypt a capture.sh directory into JSONL.

Writes <dir>/requests.jsonl (one HTTP exchange per line, tagged "agy" or
"proxy" by whose TLS keys decrypt the connection) and <dir>/hellos.jsonl (one
TLS ClientHello per line). Request headers keep wire order and case. Tokens in
Authorization headers and OAuth bodies are replaced by a short hash.

tshark reads the pcap from stdin because some AppArmor profiles block it from
opening files outside the home directory.

Usage: fork/capture/export.py <capture-dir>
"""

import datetime
import gzip
import hashlib
import json
import os
import re
import subprocess
import sys
import tempfile

SECRET_KEY_RE = re.compile(r"(?i)(authorization|token|secret|password|cookie|api[_-]?key|code_verifier|^code$|^key$)")
SECRET_VALUE_RES = [
    re.compile(r"(?i)(bearer\s+)([A-Za-z0-9._~+/=-]{8,})"),
    re.compile(r"(ya29\.[A-Za-z0-9._-]+)"),
    re.compile(r"(1//[A-Za-z0-9._-]{20,})"),
]


def tag(value):
    return "<redacted:" + hashlib.sha256(str(value).encode()).hexdigest()[:8] + ">"


def redact_text(text):
    for pattern in SECRET_VALUE_RES:
        if pattern.groups == 2:
            text = pattern.sub(lambda m: m.group(1) + tag(m.group(2)), text)
        else:
            text = pattern.sub(lambda m: tag(m.group(1)), text)
    return text


def redact_header(name, value):
    if SECRET_KEY_RE.search(name):
        scheme, sep, token = value.partition(" ")
        return f"{scheme} {tag(token)}" if sep else tag(value)
    return redact_text(value)


def redact_json(obj):
    """Redacts secret-named keys and token-looking strings at any depth."""
    if isinstance(obj, dict):
        return {
            k: tag(v) if isinstance(v, str) and SECRET_KEY_RE.search(k) else redact_json(v)
            for k, v in obj.items()
        }
    if isinstance(obj, list):
        return [redact_json(v) for v in obj]
    if isinstance(obj, str):
        return redact_text(obj)
    return obj


def decode_body(raw, content_type, content_encoding=""):
    if not raw:
        return None
    if isinstance(raw, str):
        raw = bytes.fromhex(raw.replace(":", ""))
    if "gzip" in content_encoding:
        try:
            raw = gzip.decompress(raw)
        except (OSError, EOFError):
            return {"undecodable": content_encoding, "bytes": len(raw)}
    text = raw.decode("utf-8", errors="replace")
    if "json" in content_type:
        try:
            return redact_json(json.loads(text))
        except ValueError:
            pass
    if "x-www-form-urlencoded" in content_type:
        pairs = [p.split("=", 1) + [""] for p in text.split("&")]
        return [[k, tag(v) if SECRET_KEY_RE.search(k) else redact_text(v)] for k, v, *_ in pairs]
    if "event-stream" in content_type:
        events = []
        for line in text.splitlines():
            if line.startswith("data:"):
                try:
                    events.append(redact_json(json.loads(line[5:].strip())))
                except ValueError:
                    events.append(redact_text(line[5:].strip()))
        return {"sse": events}
    return {"text": redact_text(text[:20000])}


def tshark(pcap, keylog, display_filter, fields, extra=()):
    cmd = ["tshark", "-r", "-", "-o", f"tls.keylog_file:{keylog}", "-Y", display_filter, "-T", "json", *extra]
    for f in fields:
        cmd += ["-e", f]
    with open(pcap, "rb") as src:
        out = subprocess.run(cmd, stdin=src, capture_output=True, check=True).stdout
    return [p["_source"]["layers"] for p in json.loads(out or b"[]")]


def first(layer, key, default=""):
    v = layer.get(key)
    return v[0] if v else default


def parse_lines(lines):
    headers = []
    for line in lines:
        name, _, value = line.rstrip("\r\n").partition(": ")
        headers.append([name, redact_header(name, value)])
    return headers


def epoch(value):
    try:
        return float(value)
    except ValueError:
        # Full JSON output renders the epoch as ISO 8601 with nanoseconds.
        whole, _, frac = value.rstrip("Z").partition(".")
        return datetime.datetime.fromisoformat(whole + "+00:00").timestamp() + float("0." + (frac or "0"))


def as_list(value):
    if value is None:
        return []
    return value if isinstance(value, list) else [value]


def http2_exchanges(pcap, keylog, stream_owner):
    """Rebuilds HTTP/2 exchanges from HEADERS and DATA frames per (tcp stream, h2 stream)."""
    cmd = [
        "tshark", "-r", "-", "-o", f"tls.keylog_file:{keylog}", "-Y", "http2.type==0 || http2.type==1",
        "-T", "json", "--no-duplicate-keys", "-J", "http2 tcp frame",
    ]
    with open(pcap, "rb") as src:
        out = subprocess.run(cmd, stdin=src, capture_output=True, check=True).stdout
    flows = {}
    order = []
    for packet in json.loads(out or b"[]"):
        layers = packet["_source"]["layers"]
        tcp_stream = layers["tcp"]["tcp.stream"]
        ts = epoch(layers["frame"]["frame.time_epoch"])
        for http2 in as_list(layers.get("http2")):
            for frame in as_list(http2.get("http2.stream")):
                if not isinstance(frame, dict) or frame.get("http2.type") not in ("0", "1"):
                    continue
                key = (tcp_stream, frame.get("http2.streamid"))
                flow = flows.get(key)
                if flow is None:
                    flow = flows[key] = {"ts": ts, "req_h": [], "resp_h": [], "req_b": bytearray(), "resp_b": bytearray()}
                    order.append(key)
                if frame["http2.type"] == "1":
                    headers = [[h.get("http2.header.name", ""), h.get("http2.header.value", "")] for h in as_list(frame.get("http2.header"))]
                    if any(n == ":status" for n, _ in headers):
                        flow["resp_h"] = headers
                    elif not flow["req_h"]:
                        flow["req_h"] = headers
                    continue
                data = frame.get("http2.data.data", "")
                if data:
                    target = flow["resp_b"] if flow["resp_h"] else flow["req_b"]
                    target.extend(bytes.fromhex(data.replace(":", "")))
    exchanges = []
    for key in order:
        flow = flows[key]
        req = dict(flow["req_h"])
        if ":method" not in req:
            continue
        resp = dict(flow["resp_h"])
        exchanges.append({
            "who": stream_owner.get(key[0], "other"), "ts": flow["ts"], "stream": int(key[0]),
            "http_version": "HTTP/2", "method": req[":method"],
            "url": f"{req.get(':scheme', 'https')}://{req.get(':authority', '')}{req.get(':path', '')}",
            "request_headers": [[n, redact_header(n, v)] for n, v in flow["req_h"]],
            "request_body": decode_body(bytes(flow["req_b"]), req.get("content-type", ""), req.get("content-encoding", "")),
            "status": int(resp.get(":status", "0") or 0),
            "response_headers": [[n, redact_header(n, v)] for n, v in flow["resp_h"]],
            "response_body": decode_body(bytes(flow["resp_b"]), resp.get("content-type", ""), resp.get("content-encoding", "")),
        })
    return exchanges


def main():
    directory = sys.argv[1]
    keys = {}
    for who in ("agy", "proxy"):
        path = os.path.join(directory, f"keys-{who}.log")
        if os.path.exists(path):
            for line in open(path):
                parts = line.split()
                if len(parts) == 3:
                    keys[parts[1]] = who
    # tshark may only read /tmp and home (AppArmor), so keep the merged keylog in /tmp.
    with tempfile.NamedTemporaryFile("w", suffix=".keys", dir="/tmp", delete=False) as kf:
        for name in ("agy", "proxy"):
            path = os.path.join(directory, f"keys-{name}.log")
            if os.path.exists(path):
                kf.write(open(path).read())
        keylog = kf.name
    pcap = os.path.join(directory, "upstream.pcap")

    hellos = tshark(
        pcap,
        keylog,
        "tls.handshake.type==1",
        [
            "frame.time_epoch", "tcp.stream", "tls.handshake.random", "tls.handshake.extensions_server_name",
            "tls.handshake.ja4", "tls.handshake.ja3", "tls.handshake.extensions_alpn_str",
            "tls.handshake.extension.type", "tls.handshake.ciphersuite",
            "tls.handshake.extensions_supported_group", "tls.handshake.sig_hash_alg",
        ],
    )
    stream_owner = {}
    os.umask(0o077)
    with open(os.path.join(directory, "hellos.jsonl"), "w") as out:
        for h in hellos:
            who = keys.get(first(h, "tls.handshake.random").replace(":", ""), "other")
            stream = first(h, "tcp.stream")
            stream_owner[stream] = who
            if who == "other":
                continue
            out.write(json.dumps({
                "who": who, "ts": float(first(h, "frame.time_epoch")), "stream": int(stream),
                "sni": first(h, "tls.handshake.extensions_server_name"),
                "ja4": first(h, "tls.handshake.ja4"), "ja3": first(h, "tls.handshake.ja3"),
                "alpn": h.get("tls.handshake.extensions_alpn_str", []),
                "extensions": h.get("tls.handshake.extension.type", []),
                "ciphers": h.get("tls.handshake.ciphersuite", []),
                "groups": h.get("tls.handshake.extensions_supported_group", []),
                "sig_algs": h.get("tls.handshake.sig_hash_alg", []),
            }) + "\n")

    msgs = tshark(
        pcap,
        keylog,
        "http.request || http.response",
        [
            "frame.number", "frame.time_epoch", "tcp.stream", "http.request.method", "http.request.full_uri",
            "http.request.version", "http.request.line", "http.response.code", "http.response.line",
            "http.request_in", "http.content_type", "http.file_data",
        ],
        extra=["-o", "http.desegment_body:TRUE", "-o", "http.dechunk_body:TRUE", "-o", "http.decompress_body:TRUE"],
    )
    requests = {}
    order = []
    for m in msgs:
        frame = first(m, "frame.number")
        stream = first(m, "tcp.stream")
        ctype = first(m, "http.content_type").lower()
        if m.get("http.request.method"):
            requests[frame] = {
                "who": stream_owner.get(stream, "other"), "ts": float(first(m, "frame.time_epoch")),
                "stream": int(stream), "http_version": first(m, "http.request.version"),
                "method": first(m, "http.request.method"), "url": first(m, "http.request.full_uri"),
                "request_headers": parse_lines(m.get("http.request.line", [])),
                "request_body": decode_body(first(m, "http.file_data"), ctype),
            }
            order.append(frame)
        else:
            req = requests.get(first(m, "http.request_in"))
            if req is not None:
                req["status"] = int(first(m, "http.response.code", "0"))
                req["response_headers"] = parse_lines(m.get("http.response.line", []))
                req["response_body"] = decode_body(first(m, "http.file_data"), ctype)

    exchanges = [requests[frame] for frame in order] + http2_exchanges(pcap, keylog, stream_owner)
    exchanges.sort(key=lambda r: r["ts"])

    count = 0
    old_umask = os.umask(0o077)
    with open(os.path.join(directory, "requests.jsonl"), "w") as out:
        for req in exchanges:
            if req["who"] == "other":
                continue
            out.write(json.dumps(req, ensure_ascii=False) + "\n")
            count += 1
    os.umask(old_umask)
    os.unlink(keylog)
    print(f"{count} requests, {sum(1 for h in hellos if stream_owner.get(first(h, 'tcp.stream')) != 'other')} hellos")


if __name__ == "__main__":
    main()
