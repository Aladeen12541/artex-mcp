#!/bin/sh
# Entry point of the artex-lab container (docker:dind), copied in by
# `artex-lab.sh create`. It seals the lab's network namespace, then starts the
# stock DinD entrypoint with a dockerd that listens on its unix socket only
# (no TCP API, TLS or not).
#
# The seal, in the mangle table (dockerd never manages it), on the interface
# that faces the host's Docker bridge:
#   - inbound: a new connection is accepted only from the host side of that
#     bridge (the gateway), which is where the host's 127.0.0.1:8797/8795
#     port mappings come from. Other containers on the host bridge cannot
#     connect to the lab.
#   - outbound: a new connection from the lab, or from anything inside it, may
#     go to public addresses only. The host itself (the gateway), the host's
#     other Docker networks, the LAN, the tailnet (100.64.0.0/10) and every
#     other private or special-use range are dropped.
# If the seal cannot be applied, dockerd is not started.
set -eu

log() { echo "artex-lab-init: $*" >&2; }
ipt() { iptables -w 5 "$@"; }
ip6t() { ip6tables -w 5 "$@"; }

route=$(ip -4 route show default)
iface=$(printf '%s\n' "$route" | awk '{for (i = 1; i < NF; i++) if ($i == "dev") { print $(i + 1); exit }}')
gw=$(printf '%s\n' "$route" | awk '{for (i = 1; i < NF; i++) if ($i == "via") { print $(i + 1); exit }}')
if [ -z "$iface" ] || [ -z "$gw" ]; then
	log "no IPv4 default route; refusing to start"
	exit 1
fi

# chain TABLE NAME: create the chain, or empty it on a restart.
chain() { ipt -t "$1" -N "$2" 2>/dev/null || ipt -t "$1" -F "$2"; }
# hook TABLE BUILTIN RULE...: insert the jump once, at the top.
hook() {
	t=$1 c=$2
	shift 2
	ipt -t "$t" -C "$c" "$@" 2>/dev/null || ipt -t "$t" -I "$c" 1 "$@"
}

chain mangle LAB-IN
ipt -t mangle -A LAB-IN -s "$gw" -j RETURN
ipt -t mangle -A LAB-IN -j DROP
hook mangle PREROUTING -i "$iface" -m conntrack --ctstate NEW -j LAB-IN

chain mangle LAB-OUT
for net in "$gw/32" 0.0.0.0/8 10.0.0.0/8 100.64.0.0/10 127.0.0.0/8 169.254.0.0/16 \
	172.16.0.0/12 192.0.0.0/24 192.0.2.0/24 192.88.99.0/24 192.168.0.0/16 198.18.0.0/15 \
	198.51.100.0/24 203.0.113.0/24 224.0.0.0/4 240.0.0.0/4; do
	ipt -t mangle -A LAB-OUT -d "$net" -j DROP
done
hook mangle POSTROUTING -o "$iface" -m conntrack --ctstate NEW -j LAB-OUT

# The host bridge gives the lab no IPv6 route today; if that changes, no new
# IPv6 connection crosses that interface in either direction.
if ip6t -t mangle -L -n >/dev/null 2>&1; then
	ip6t -t mangle -N LAB-V6 2>/dev/null || ip6t -t mangle -F LAB-V6
	ip6t -t mangle -A LAB-V6 -j DROP
	ip6t -t mangle -C PREROUTING -i "$iface" -m conntrack --ctstate NEW -j LAB-V6 2>/dev/null ||
		ip6t -t mangle -I PREROUTING 1 -i "$iface" -m conntrack --ctstate NEW -j LAB-V6
	ip6t -t mangle -C POSTROUTING -o "$iface" -m conntrack --ctstate NEW -j LAB-V6 2>/dev/null ||
		ip6t -t mangle -I POSTROUTING 1 -o "$iface" -m conntrack --ctstate NEW -j LAB-V6
else
	log "ip6tables unavailable: IPv6 seal not applied (the lab has no IPv6 route)"
fi

log "network seal applied on $iface: inbound from $gw only, outbound to public addresses only"

# dockerd defaults for every container the lab creates, the runner's sandbox
# containers included: bounded json-file logs.
exec dockerd-entrypoint.sh dockerd \
	--host=unix:///var/run/docker.sock \
	--log-opt max-size=10m \
	--log-opt max-file=3 \
	"$@"
