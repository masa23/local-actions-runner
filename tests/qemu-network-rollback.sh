#!/bin/bash
set -euo pipefail

helper=$(cd -- "$(dirname -- "$0")/.." && pwd)/scripts/qemu-network.sh
test_dir=$(mktemp -d)
trap 'rm -rf -- "$test_dir"' EXIT

run_setup() {
    # A fresh shell keeps errexit active when the caller captures a failure.
    /bin/bash -s -- "$helper" "$1" "$2" <<'MOCK_SETUP'
set -euo pipefail
umask 077

unexpected() {
    printf 'Unexpected fixture operation: %s\n' "$*" >&2
    exit 99
}

# Block real setup and networking even if sourcing the helper starts its CLI.
install() { unexpected install "$@"; }
ip() { unexpected ip "$@"; }
nft() { unexpected nft "$@"; }
nsenter() { unexpected nsenter "$@"; }
sysctl() { unexpected sysctl "$@"; }
tc() { unexpected tc "$@"; }

source "$1"
fixture=$2 fault=$3
state=$fixture/state
netns_path=$fixture/netns
configure_slots 1
tap=${slot_taps[0]}
guest_subnet=${slot_subnets[0]}
guest_gateway=${slot_gateways[0]}

id() { printf '1001\n'; }
stat() { printf '1\n'; }
default_gateway() { printf '192.168.1.1\n'; }
routed_prefixes() { printf '192.168.1.0/24\n'; }

ip() {
    case "$*" in
        "netns add $namespace") mkdir -- "$netns_path" ;;
        "netns del $namespace") rm -r -- "$netns_path" ;;
        *) unexpected ip "$@" ;;
    esac
}

host_net() {
    case "$*" in
        "ip link show dev $host_link") [[ -e "$fixture/link" ]] ;;
        "ip link show dev $tap") return 1 ;;
        "ip link add $host_link type veth peer name $vm_link netns $namespace")
            if [[ "$fault" == veth ]]; then
                return 55
            fi
            touch -- "$fixture/link"
            ;;
        "ip link del dev $host_link") rm -- "$fixture/link" ;;
        "sysctl -n net.ipv4.ip_forward") printf '1\n' ;;
        "sysctl -qw net.ipv6.conf.$host_link.disable_ipv6=1" | \
        "ip addr add $transit_host/30 dev $host_link" | \
        "ip link set $host_link up" | \
        "ip route add $guest_subnet via $transit_vm dev $host_link") ;;
        "nft -j list tables")
            if [[ -f "$fixture/host.nft" ]]; then
                printf '{"nftables":[{"table":{"family":"inet","name":"%s"}}]}\n' "$table"
            else
                printf '{"nftables":[]}\n'
            fi
            ;;
        "nft -n list table inet $table") cat -- "$fixture/host.nft" ;;
        "nft --check -f $state/setup."*/host.nft) [[ -s "$4" ]] ;;
        "nft -f $state/setup."*/host.nft) sed '/^delete table /d' "$3" > "$fixture/host.nft" ;;
        "nft -f -") sed '1d' > "$fixture/host.nft" ;;
        "nft delete table inet $table") rm -- "$fixture/host.nft" ;;
        *) unexpected host_net "$@" ;;
    esac
}

runner_net() {
    case "$*" in
        "ip tuntap add dev $tap mode tap user 1001" | \
        "sysctl -qw net.ipv4.ip_forward=1" | \
        "sysctl -qw net.ipv6.conf.$vm_link.disable_ipv6=1" | \
        "sysctl -qw net.ipv6.conf.$tap.disable_ipv6=1" | \
        "ip addr add $transit_vm/30 dev $vm_link" | \
        "ip addr add $guest_gateway/30 dev $tap" | \
        "ip link set lo up" | \
        "ip link set $vm_link up" | \
        "ip route add default via $transit_host dev $vm_link") ;;
        "ip link set $tap up") [[ -s "$netns_path/ingress.rules" ]] ;;
        "tc -batch -")
            cat > "$netns_path/ingress.rules"
            if [[ "$fault" == ingress-guard ]]; then
                return 57
            fi
            ;;
        "tc -j filter show dev $tap ingress")
            [[ -s "$netns_path/ingress.rules" ]]
            printf '[{"kind":"flower"},{"kind":"matchall"}]\n'
            ;;
        "nft --check -f $state/setup."*/runner.nft) [[ -s "$4" ]] ;;
        "nft -f $state/setup."*/runner.nft)
            if [[ "$fault" == guest-firewall ]]; then
                return 56
            fi
            cp -- "$3" "$netns_path/runner.nft"
            ;;
        "nft -n list table inet $table") cat -- "$netns_path/runner.nft" ;;
        *) unexpected runner_net "$@" ;;
    esac
}

check_topology() {
    local file
    for file in "${topology_files[@]}"; do
        [[ -s "$1/$file" ]] || fail "Missing fixture topology data: $file"
    done
}

setup runner eth0
MOCK_SETUP
}

expect_setup_failure() {
    local status=0
    run_setup "$1" "$2" || status=$?
    if [[ "$status" != "$3" ]]; then
        printf 'Expected exit %s for %s, got %s.\n' "$3" "$2" "$status" >&2
        exit 1
    fi
    [[ ! -e "$1/netns" && ! -e "$1/link" ]]
    if compgen -G "$1/state/setup.*" >/dev/null; then
        printf 'Setup staging was left behind after %s.\n' "$2" >&2
        exit 1
    fi
}

veth_fixture=$test_dir/veth
mkdir -p -- "$veth_fixture/state"
expect_setup_failure "$veth_fixture" veth 55
[[ ! -e "$veth_fixture/host.nft" && ! -e "$veth_fixture/state/uid" ]]
run_setup "$veth_fixture" none
[[ -f "$veth_fixture/netns/runner.nft" && "$(<"$veth_fixture/state/uid")" == 1001 ]]

firewall_fixture=$test_dir/firewall
mkdir -p -- "$firewall_fixture/state"
printf 'table inet gha_qemu {}\n' > "$test_dir/previous-firewall"
cp -- "$test_dir/previous-firewall" "$firewall_fixture/host.nft"
printf '1002\n' > "$firewall_fixture/state/uid"
expect_setup_failure "$firewall_fixture" guest-firewall 56
cmp -s -- "$test_dir/previous-firewall" "$firewall_fixture/host.nft"
[[ "$(<"$firewall_fixture/state/uid")" == 1002 ]]
run_setup "$firewall_fixture" none
[[ -f "$firewall_fixture/netns/runner.nft" && "$(<"$firewall_fixture/state/uid")" == 1001 ]]

printf 'QEMU network rollback and retry passed.\n'

ingress_fixture=$test_dir/ingress
mkdir -p -- "$ingress_fixture/state"
expect_setup_failure "$ingress_fixture" ingress-guard 57
[[ ! -e "$ingress_fixture/host.nft" && ! -e "$ingress_fixture/state/runner-ingress" ]]
run_setup "$ingress_fixture" none
[[ -s "$ingress_fixture/state/runner-ingress" ]]
printf 'QEMU TAP stays down until the ingress guard has been installed.\n'

(
    source "$helper"
    configure_slots 4
    [[ "${slot_subnets[*]}" == '198.18.0.0/30 198.18.0.4/30 198.18.0.8/30 198.18.0.12/30' ]]
    rules=$(write_rules runner_net "$vm_link" "$transit_host" '198.18.0.0/15, 10.0.0.0/8')
    for slot in "${!slot_taps[@]}"; do
        tap=${slot_taps[slot]}
        guest=${slot_guests[slot]}
        [[ "$rules" == *"iifname \"$tap\" ip saddr != { $guest } drop"* ]]
        [[ "$rules" == *"oifname \"$tap\" ip daddr { $guest } ct state { established, related } accept"* ]]
        guard=$(write_ingress_guard "$tap" "$guest" "${slot_gateways[slot]}" '198.18.0.0/15' '10.0.0.0/8')
        [[ "$guard" == *"pref 2 protocol ip flower skip_hw dst_ip 198.18.0.0/15 action drop"* ]]
        [[ "$guard" == *"pref 4 protocol ip flower skip_hw src_ip $guest action pass"* ]]
        [[ "$guard" == *"pref 5 protocol all matchall skip_hw action drop"* ]]
    done
    printf 'QEMU slot subnets and per-TAP rules passed.\n'
)

for count in 1 5 10 11; do
    config=$(bash "$helper" guest-netplan "$count")
    [[ "$(grep -c '^    runner-[0-9]*:$' <<< "$config")" == "$count" ]]
done
[[ "$config" == *'macaddress: "52:54:00:47:48:4b"'* && "$config" == *'addresses: [198.18.0.42/30]'* ]]
(
    source "$helper"
    configure_slots 192
    [[ "${slot_taps[9]}" == 'gha-qemu9' && "${slot_subnets[9]}" == '198.18.0.36/30' ]]
    [[ "${slot_subnets[63]}" == '198.18.0.252/30' && "${slot_guests[64]}" == '198.18.1.2' ]]
    config=$(write_guest_netplan 192)
    [[ "$config" == *'macaddress: "52:54:00:47:49:00"'* ]]
)
for invalid in 0 -1 16385 999999999999999999999999; do
    if bash "$helper" guest-netplan "$invalid" > /dev/null 2>&1; then
        printf 'Accepted invalid slot count %s\n' "$invalid" >&2
        exit 1
    fi
done
printf 'QEMU guest configurations cover varying slot counts and address boundaries.\n'
