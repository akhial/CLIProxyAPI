#!/usr/bin/env python3
"""Compare native agy traffic with the proxy's, from export.py output.

Prints, per call type, the shapes each side uses (headers, User-Agent forms,
HTTP version, body keys, labels, generation config, tools, TLS handshake) and
marks shapes only one side produced. Values that vary per request (IDs,
timestamps, prompt text) are reduced to their form.

Usage: fork/capture/compare.py <agy-capture-dir> [proxy-capture-dir]
  With one directory, both sides come from it.
"""

import collections
import json
import os
import re
import sys

UUID = re.compile(r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}")


def load(directory, name, who):
    path = os.path.join(directory, name)
    with open(path) as f:
        return [r for r in map(json.loads, f) if r.get("who") == who]


def endpoint(r):
    path = r["url"].split("?")[0]
    host = path.split("/")[2]
    tail = path.rsplit("/", 1)[-1]
    return f"{host} {tail}" if ":" in tail else f"{host} {path.split(host, 1)[1][:40]}"


def ua_form(ua):
    ua = re.sub(r"os_type=\w+; arch=\w+", "os_type=*; arch=*", ua or "")
    return re.sub(r"host_path=[^)]*", "host_path=*", ua)


def id_form(value):
    value = UUID.sub("<uuid>", str(value))
    value = re.sub(r"/\d{13}/", "/<ms>/", value)
    return re.sub(r"(?<=[/-])\d+$", "<n>", value)


def number_form(value):
    s = str(value)
    if not re.fullmatch(r"-?\d+", s):
        return s
    return ("-" if s.startswith("-") else "+") + f"{len(s.lstrip('-'))} digits"


def generation_shapes(r):
    body = r.get("request_body")
    if not isinstance(body, dict):
        return []
    req = body.get("request", {})
    labels = req.get("labels") or {}
    out = [
        ("envelope keys", ",".join(body)),
        ("request keys", ",".join(req)),
        ("requestType", body.get("requestType")),
        ("userAgent field", body.get("userAgent")),
        ("requestId form", id_form(body.get("requestId", ""))),
        ("sessionId form", number_form(req.get("sessionId"))),
        ("label keys", ",".join(labels)),
        ("trajectory_source", labels.get("trajectory_source")),
        ("generationConfig", json.dumps({k: v for k, v in (req.get("generationConfig") or {}).items()})),
        ("toolConfig", json.dumps(req.get("toolConfig"))),
        ("safetySettings present", "safetySettings" in req),
        ("systemInstruction keys", ",".join(req.get("systemInstruction") or {})),
    ]
    tools = req.get("tools")
    if tools:
        decl_keys = sorted({k for t in tools for d in t.get("functionDeclarations", []) for k in d})
        out.append(("tools shape", f"{'1 group' if len(tools) == 1 else 'split'}; decl keys {decl_keys}"))
    content_keys = collections.Counter(",".join(c) for c in req.get("contents", []))
    out.append(("content keys", ",".join(sorted(content_keys))))
    if labels.get("last_step_index") and "/" in str(body.get("requestId", "")):
        seq = str(body["requestId"]).rsplit("/", 1)[-1]
        out.append(("requestId seq == step+1", seq == str(int(labels["last_step_index"]) + 1)))
    return out


def shapes(records, hellos):
    by_endpoint = collections.defaultdict(collections.Counter)
    for r in records:
        ep = endpoint(r)
        names = [n for n, _ in r["request_headers"]]
        values = {n.lower(): v for n, v in r["request_headers"]}
        by_endpoint[ep][("http version", r["http_version"])] += 1
        by_endpoint[ep][("header order", "|".join(names))] += 1
        by_endpoint[ep][("user-agent", ua_form(values.get("user-agent")))] += 1
        if ep.endswith("streamGenerateContent"):
            for item in generation_shapes(r):
                by_endpoint[ep][item] += 1
        elif isinstance(r.get("request_body"), dict):
            by_endpoint[ep][("body", json.dumps(r["request_body"], sort_keys=False)[:200])] += 1
    for h in hellos:
        by_endpoint["TLS " + h["sni"]][("ja4", h["ja4"])] += 1
        by_endpoint["TLS " + h["sni"]][("alpn", ",".join(h["alpn"]))] += 1
    return by_endpoint


def main():
    agy_dir = sys.argv[1]
    proxy_dir = sys.argv[2] if len(sys.argv) > 2 else agy_dir
    agy = shapes(load(agy_dir, "requests.jsonl", "agy"), load(agy_dir, "hellos.jsonl", "agy"))
    proxy = shapes(load(proxy_dir, "requests.jsonl", "proxy"), load(proxy_dir, "hellos.jsonl", "proxy"))
    for ep in sorted(set(proxy)):
        print(f"\n== {ep}" + ("" if ep in agy else "   (agy never makes this call)"))
        aspects = sorted({k for k, _ in agy.get(ep, {})} | {k for k, _ in proxy[ep]})
        for aspect in aspects:
            a = {v: n for (k, v), n in agy.get(ep, {}).items() if k == aspect}
            p = {v: n for (k, v), n in proxy[ep].items() if k == aspect}
            if ep in agy and set(a) == set(p):
                print(f"   ok    {aspect}: {', '.join(str(v)[:120] for v in p)}")
                continue
            for v, n in a.items():
                if v not in p:
                    print(f"   AGY   {aspect}: {str(v)[:220]}  (x{n})")
            for v, n in p.items():
                if v not in a:
                    print(f"   PROXY {aspect}: {str(v)[:220]}  (x{n})")


if __name__ == "__main__":
    main()
