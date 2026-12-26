#!/bin/bash
set -euo pipefail

helper=$(cd -- "$(dirname -- "$0")/.." && pwd)/scripts/qemu-network.sh
# All interfaces and filters below are created in process-local namespaces.
exec unshare --net -- /bin/bash -s -- "$helper" <<'TEST'
set -euo pipefail
source "$1"
[[ "$(readlink /proc/self/ns/net)" != "$(readlink /proc/1/ns/net)" ]]
runner_net() { "$@"; }

unshare --net -- sleep infinity &
peer=$!
trap 'kill "$peer" 2>/dev/null || true; wait "$peer" 2>/dev/null || true' EXIT
peer_net() { nsenter --net="/proc/$peer/ns/net" -- "$@"; }
local_net=$(readlink /proc/self/ns/net)
for ((attempt=0; attempt<50; attempt++)); do
    peer_namespace=$(readlink "/proc/$peer/ns/net" 2>/dev/null || true)
    if [[ -n "$peer_namespace" && "$peer_namespace" != "$local_net" ]]; then
        break
    fi
    sleep 0.1
done
[[ -n "$peer_namespace" && "$peer_namespace" != "$local_net" ]]

tap=ingress-test
guest=198.18.0.2
gateway=198.18.0.1
allowed=192.0.2.1
protected=198.18.0.6
slot_taps=("$tap")
ip link add "$tap" type veth peer name ingress-peer netns "$peer"
write_ingress_guard "$tap" "$guest" "$gateway" '198.18.0.0/15' | tc -batch -
guard=$(ingress_guard_hash)
ip addr add "$gateway/30" dev "$tap"
ip link set "$tap" up
ip link set lo up
ip addr add "$allowed/32" dev lo
ip addr add "$protected/32" dev lo
peer_net ip addr add "$guest/30" dev ingress-peer
peer_net ip link set ingress-peer up
peer_net ip route add default via "$gateway"

# The guard must work in a namespace with no nftables rules at all.
nft -j list tables | jq -e '.nftables | all(.table == null)' >/dev/null
peer_net ping -nq -c 1 -W 1 "$allowed"
if peer_net ping -nq -c 1 -W 1 "$protected"; then
    printf '%s\n' 'TAP ingress let a packet reach the protected guest subnet.' >&2
    exit 1
fi
peer_net ping -nq -c 1 -W 1 "$allowed"
[[ "$(ingress_guard_hash)" == "$guard" ]]

peer_net ip link set ingress-peer down
tc filter del dev "$tap" ingress pref 2 protocol ip
[[ "$(ingress_guard_hash)" != "$guard" ]]
tc qdisc del dev "$tap" ingress
if ingress_guard_hash >/dev/null; then
    printf '%s\n' 'The ingress check accepted an interface with no guard.' >&2
    exit 1
fi
printf '%s\n' 'TAP ingress guards isolated the protected subnet without nftables and detected guard removal.'
TEST
