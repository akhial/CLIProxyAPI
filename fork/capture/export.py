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

import hashlib
import json
import os
import re
import subprocess
import sys
import tempfile

SECRET_FIELDS = {"access_token", "refresh_token", "id_token", "client_secret", "code", "code_verifier"}


def tag(value):
    return "<redacted:" + hashlib.sha256(value.encode()).hexdigest()[:8] + ">"


def redact_header(name, value):
    if name.lower() in ("authorization", "x-goog-api-key", "cookie"):
        scheme, sep, token = value.partition(" ")
        return f"{scheme} {tag(token)}" if sep else tag(value)
    return value


def redact_json(obj):
    if isinstance(obj, dict):
        return {k: tag(v) if k in SECRET_FIELDS and isinstance(v, str) else redact_json(v) for k, v in obj.items()}
    if isinstance(obj, list):
        return [redact_json(v) for v in obj]
    return obj


def decode_body(hexdata, content_type):
    if not hexdata:
        return None
    raw = bytes.fromhex(hexdata.replace(":", ""))
    text = raw.decode("utf-8", errors="replace")
    if "json" in content_type:
        try:
            return redact_json(json.loads(text))
        except ValueError:
            pass
    if "x-www-form-urlencoded" in content_type:
        pairs = [p.split("=", 1) + [""] for p in text.split("&")]
        return [[k, tag(v) if k in SECRET_FIELDS else v] for k, v, *_ in pairs]
    if "event-stream" in content_type:
        events = []
        for line in text.splitlines():
            if line.startswith("data:"):
                try:
                    events.append(json.loads(line[5:].strip()))
                except ValueError:
                    events.append(line[5:].strip())
        return {"sse": events}
    return {"text": text[:20000]}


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

    count = 0
    with open(os.path.join(directory, "requests.jsonl"), "w") as out:
        for frame in order:
            req = requests[frame]
            if req["who"] == "other":
                continue
            out.write(json.dumps(req, ensure_ascii=False) + "\n")
            count += 1
    os.unlink(keylog)
    print(f"{count} requests, {sum(1 for h in hellos if stream_owner.get(first(h, 'tcp.stream')) != 'other')} hellos")


if __name__ == "__main__":
    main()
