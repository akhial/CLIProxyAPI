#!/usr/bin/env bash
# Passively capture agy's and CLIProxyAPI's TLS traffic on this host.
#
# Nothing sits in the connection path: tcpdump records packets, and a uprobe
# on Go's crypto/tls.(*Config).writeKeyLog copies each TLS session's secrets
# out of the agy and proxy processes. Google sees the clients' real TLS
# handshakes. Decrypt afterwards with export.py.
#
# Only TCP 443 to Google's published IP ranges is recorded upstream. The local
# agy -> proxy hop (port 8317) also carries every other client's traffic, so
# it is recorded only with CAPTURE_LOCAL=1.
#
# Usage: fork/capture/capture.sh [output-dir]   (stop with Ctrl-C or SIGTERM)
# Env:   AGY_BIN (default: newest T3-managed agy), CPA_CONTAINER (cli-proxy-api),
#        CAPTURE_LOCAL=1
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
out=${1:-/srv/work/agy-captures/$(date +%Y%m%d-%H%M%S)}
container=${CPA_CONTAINER:-cli-proxy-api}
func='crypto/tls.(*Config).writeKeyLog'
agy_bin=${AGY_BIN:-$(ls -t /srv/work/.t3/tools/antigravity-acp/linux-x64/versions/*/antigravity | head -n 1)}
cpa_pid=$(docker inspect -f '{{.State.Pid}}' "$container")
cpa_bin=/proc/$cpa_pid/root/CLIProxyAPI/CLIProxyAPI
iface=$(ip route get 8.8.8.8 | sed -n 's/.* dev \([^ ]*\).*/\1/p')
google_nets=$(curl -fsS https://www.gstatic.com/ipranges/goog.json |
	python3 -c 'import json, sys; print(" or ".join("net " + (p.get("ipv4Prefix") or p["ipv6Prefix"]) for p in json.load(sys.stdin)["prefixes"]))')

# Key logs decrypt everything captured, including OAuth tokens: owner-only.
umask 077
mkdir -p "$out"
chmod 700 "$out"
sudo cat "$cpa_bin" >"$out/.cpa-bin"
agy_off=$(go run "$here/gofuncaddr.go" "$agy_bin" "$func")
cpa_off=$(go run "$here/gofuncaddr.go" "$out/.cpa-bin" "$func")
rm -f "$out/.cpa-bin"

# Go register ABI: BX/CX label, DI/SI client random, R9/R10 secret. One
# printf per event so lines from different CPUs never interleave.
args='buf(reg("bx"), reg("cx")), buf(reg("di"), reg("si")), buf(reg("r9"), reg("r10"))'
cat >"$out/keylog.bt" <<EOF
uprobe:$agy_bin:$agy_off { printf("agy %r %rx %rx\n", $args); }
uprobe:$cpa_bin:$cpa_off { printf("proxy %r %rx %rx\n", $args); }
EOF

cat >"$out/meta.txt" <<EOF
started=$(date -Is)
agy_bin=$agy_bin agy_off=$agy_off
cpa_container=$container cpa_pid=$cpa_pid cpa_off=$cpa_off
iface=$iface
EOF

pids=()
cleanup() {
	trap - EXIT INT TERM
	sudo pkill -INT -f "bpftrace --unsafe -q $out/keylog.bt" 2>/dev/null || true
	if [ ${#pids[@]} -gt 0 ]; then
		sudo kill -INT "${pids[@]}" 2>/dev/null || true
	fi
	wait 2>/dev/null || true
	sudo chown -R "$(id -u):$(id -g)" "$out"
	chmod -R go-rwx "$out"
	echo "stopped=$(date -Is)" >>"$out/meta.txt"
	echo "capture saved in $out"
}
trap cleanup EXIT INT TERM

sudo tcpdump -q -i "$iface" -s 0 -U -w "$out/upstream.pcap" "tcp port 443 and ($google_nets)" 2>"$out/tcpdump-upstream.log" &
pids+=($!)
if [ "${CAPTURE_LOCAL:-0}" = 1 ]; then
	sudo tcpdump -q -i lo -s 0 -U -w "$out/local.pcap" 'tcp port 8317' 2>"$out/tcpdump-local.log" &
	pids+=($!)
fi
# The uprobes target instruction-aligned function entries found by gofuncaddr,
# so --unsafe only skips bpftrace's symbol-based alignment check.
sudo bpftrace --unsafe -q "$out/keylog.bt" 2>"$out/bpftrace.log" |
	awk -v out="$out" 'NF == 4 { gsub(/\\x/, ""); f = out "/keys-" $1 ".log"; print $2, $3, $4 >f; fflush(f) }' &
pids+=($!)

sleep 3
echo "capturing to $out (agy $agy_off, proxy pid $cpa_pid $cpa_off, iface $iface)"
wait
