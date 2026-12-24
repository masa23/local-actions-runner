#!/bin/bash
# Install root-owned as /usr/local/sbin/local-actions-qemu-network.

namespace=gha-qemu
netns_path=/run/netns/$namespace
tap=gha-qemu0
host_link=gha-qhost
vm_link=gha-quplink
table=gha_qemu
state=/run/local-actions-qemu
guest_subnet=198.18.0.0/30
guest_gateway=198.18.0.1
guest=198.18.0.2
transit_host=198.19.0.1
transit_vm=198.19.0.2
topology_files=(uid uplink gateway routes host-firewall runner-firewall)

fail() {
    printf '%s\n' "$*" >&2
    exit 1
}

host_net() { nsenter --net=/proc/1/ns/net -- "$@"; }
runner_net() { nsenter --net="$netns_path" -- "$@"; }

routed_prefixes() {
    host_net ip -4 -j route show table all | jq -r --arg link "$host_link" '
        .[] | select(.dev != $link and .dst != null and .dst != "default" and .dst != "0.0.0.0/0") | .dst
    ' | sort -u
}

default_gateway() {
    "$1" ip -4 -j route show default dev "$2" | jq -er '
        [ .[] | .gateway | select(. != null) ] | unique | if length == 1 then .[0] else error("need one IPv4 gateway") end
    '
}

firewall_hash() {
    "$1" nft -n list table inet "$table" | sha256sum | cut -d ' ' -f 1
}

check_link() {
    local run_in=$1 name=$2 address=$3
    [[ "$("$run_in" sysctl -n "net.ipv6.conf.$name.disable_ipv6")" == 1 ]] ||
        fail "IPv6 is enabled on $name."
    "$run_in" ip -4 -j addr show dev "$name" | jq -e --arg ip "$address" '
        length == 1 and .[0].master == null and (.[0].flags | index("UP") != null) and
        ([.[0].addr_info[] | select(.local == $ip and .prefixlen == 30)] | length == 1)
    ' >/dev/null || fail "Network link $name has changed."
}

check_topology() {
    local topology=${1:-"$state"} uplink gateway file
    for file in "${topology_files[@]}"; do
        [[ -f "$topology/$file" ]] || fail "Install the isolated QEMU network before starting a Runner."
    done
    [[ -e "$netns_path" ]] || fail "Install the isolated QEMU network before starting a Runner."
    uplink=$(<"$topology/uplink")
    gateway=$(<"$topology/gateway")
    [[ "$(host_net sysctl -n net.ipv4.ip_forward)" == 1 &&
       "$(runner_net sysctl -n net.ipv4.ip_forward)" == 1 ]] || fail "IPv4 forwarding is disabled."
    check_link host_net "$host_link" "$transit_host"
    check_link runner_net "$vm_link" "$transit_vm"
    check_link runner_net "$tap" "$guest_gateway"
    [[ "$(default_gateway host_net "$uplink")" == "$gateway" &&
       "$(default_gateway runner_net "$vm_link")" == "$transit_host" ]] || fail "Runner gateway has changed."
    host_net ip -4 -j route show exact "$guest_subnet" | jq -e --arg dev "$host_link" --arg via "$transit_vm" '
        length == 1 and .[0].dev == $dev and .[0].gateway == $via
    ' >/dev/null || fail "The host route to the guest has changed."
    routed_prefixes | cmp -s - "$topology/routes" || fail "Host routes changed. Review and reprovision the Runner network."
    [[ "$(firewall_hash host_net)" == "$(<"$topology/host-firewall")" &&
       "$(firewall_hash runner_net)" == "$(<"$topology/runner-firewall")" ]] ||
        fail "A Runner firewall is missing or has changed."
}

write_rules() {
    local run_in=$1 ingress=$2 uplink=$3 gateway=$4 source=$5 destination=$6 ranges=$7
    cat <<RULES
table inet $table {
    set denied_v4 {
        type ipv4_addr
        flags interval
        auto-merge
        elements = { $ranges }
    }
    chain local_input {
        type filter hook input priority -10; policy accept;
        iifname "$ingress" drop
    }
    chain vm_forward {
        type filter hook forward priority -10; policy accept;
        iifname "$ingress" meta nfproto != ipv4 drop
        iifname "$ingress" ip saddr != { $source } drop
        iifname "$ingress" ip daddr @denied_v4 drop
        iifname "$ingress" oifname != "$uplink" drop
        iifname "$ingress" rt ip nexthop != $gateway drop
        iifname "$ingress" ip daddr { 1.1.1.1, 9.9.9.9 } udp dport 53 ct state { new, established } accept
        iifname "$ingress" ip daddr { 1.1.1.1, 9.9.9.9 } tcp dport 53 ct state { new, established } accept
        iifname "$ingress" tcp dport 443 ct state { new, established } accept
        iifname "$ingress" drop
        iifname "$uplink" oifname "$ingress" ip daddr { $destination } ct state { established, related } accept
        oifname "$ingress" drop
    }
RULES
    if [[ "$run_in" == host_net ]]; then
        cat <<RULES
    chain vm_nat {
        type nat hook postrouting priority srcnat; policy accept;
        iifname "$ingress" oifname "$uplink" ip saddr { $source } masquerade
    }
RULES
    fi
    printf '}\n'
}

rollback_setup() {
    local status=$? file rollback_failed=0 link_detached=1
    trap - EXIT
    trap '' INT TERM

    if (( setup_link_created )) && ! host_net ip link del dev "$host_link"; then
        printf 'Could not remove Runner link %s; leaving the host firewall in place.\n' "$host_link" >&2
        rollback_failed=1
        link_detached=0
    fi
    if (( setup_ns_created )) && ! ip netns del "$namespace"; then
        printf 'Could not remove Runner network namespace %s.\n' "$namespace" >&2
        rollback_failed=1
    fi
    if (( setup_host_rules_installed && link_detached )); then
        if [[ -s "$setup_staging/previous-host.nft" ]]; then
            if ! { printf 'delete table inet %s\n' "$table"
                   cat "$setup_staging/previous-host.nft"
                 } | host_net nft -f -; then
                printf 'Could not restore the previous Runner host firewall.\n' >&2
                rollback_failed=1
            fi
        elif ! host_net nft delete table inet "$table"; then
            printf 'Could not remove the Runner host firewall.\n' >&2
            rollback_failed=1
        fi
    fi
    if (( setup_publishing_state )); then
        for file in "${topology_files[@]}"; do
            if [[ -e "$setup_staging/previous-state/$file" ]]; then
                if ! cp -p -- "$setup_staging/previous-state/$file" "$state/$file"; then
                    rollback_failed=1
                fi
            elif ! rm -f -- "$state/$file"; then
                rollback_failed=1
            fi
        done
    fi
    if (( rollback_failed )); then
        printf 'Runner network rollback is incomplete; retained setup data in %s.\n' "$setup_staging" >&2
    else
        rm -rf -- "$setup_staging" || printf 'Could not remove setup data in %s.\n' "$setup_staging" >&2
    fi
    exit "$status"
}

setup() {
    (( $# >= 2 )) || fail "Usage: $0 setup RUNNER_USER UPLINK [ADDITIONAL_LAN_CIDR ...]"
    [[ "$(stat -Lc %i /proc/self/ns/net)" == "$(stat -Lc %i /proc/1/ns/net)" ]] ||
        fail "Run setup in the host network namespace."
    local uid uplink gateway prefix prefixes file host_table_exists
    uid=$(id -u -- "$1")
    (( uid != 0 )) || fail "The Runner must use a non-root account."
    uplink=$2
    shift 2
    [[ "$uplink" =~ ^[[:alnum:]_.-]+$ && "$uplink" != "$host_link" && "$uplink" != "$tap" && "$uplink" != lo ]] ||
        fail "Invalid uplink."
    gateway=$(default_gateway host_net "$uplink")
    [[ "$gateway" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] || fail "Invalid IPv4 gateway."
    if [[ -e "$netns_path" ]] || host_net ip link show dev "$host_link" >/dev/null 2>&1 ||
        host_net ip link show dev "$tap" >/dev/null 2>&1; then
        fail "A Runner network already exists. Stop the service and remove the old Runner links before setup."
    fi
    [[ "$(host_net sysctl -n net.ipv4.ip_forward)" == 1 ]] || fail "Enable host IPv4 forwarding before setup."

    # The EXIT trap runs after setup's local variables have gone out of scope.
    setup_staging=$(mktemp -d "$state/setup.XXXXXXXX")
    setup_ns_created=0
    setup_link_created=0
    setup_host_rules_installed=0
    setup_publishing_state=0
    trap rollback_setup EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
    routed_prefixes > "$setup_staging/routes"
    local -a ranges=(
        0.0.0.0/8 10.0.0.0/8 100.64.0.0/10 127.0.0.0/8 169.254.0.0/16
        172.16.0.0/12 192.0.0.0/24 192.0.2.0/24 192.168.0.0/16
        198.18.0.0/15 198.51.100.0/24 203.0.113.0/24 224.0.0.0/4 240.0.0.0/4
        "$gateway"
    )
    while IFS= read -r prefix; do ranges+=("$prefix"); done < "$setup_staging/routes"
    ranges+=("$@")
    for prefix in "${ranges[@]}"; do
        [[ "$prefix" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}(/[0-9]{1,2})?$ ]] || fail "Invalid denied IPv4 range: $prefix"
    done
    prefixes=$(printf '%s\n' "${ranges[@]}" | sort -u | paste -sd, -)

    mkdir "$setup_staging/previous-state"
    for file in "${topology_files[@]}"; do
        if [[ -e "$state/$file" ]]; then
            cp -p -- "$state/$file" "$setup_staging/previous-state/$file"
        fi
    done
    host_table_exists=$(
        host_net nft -j list tables |
            jq -r --arg name "$table" 'any(.nftables[]; .table.family == "inet" and .table.name == $name)'
    )
    if [[ "$host_table_exists" == true ]]; then
        host_net nft -n list table inet "$table" > "$setup_staging/previous-host.nft"
    fi

    ip netns add "$namespace"
    setup_ns_created=1
    host_net ip link add "$host_link" type veth peer name "$vm_link" netns "$namespace"
    setup_link_created=1
    runner_net ip tuntap add dev "$tap" mode tap user "$uid"

    # Separate rule sets survive a reload in either namespace.
    {
        if [[ "$host_table_exists" == true ]]; then
            printf 'delete table inet %s\n' "$table"
        fi
        write_rules host_net "$host_link" "$uplink" "$gateway" "$guest, $transit_vm" "$guest, $transit_vm" "$prefixes"
    } > "$setup_staging/host.nft"
    write_rules runner_net "$tap" "$vm_link" "$transit_host" "$guest" "$guest" "$prefixes" > "$setup_staging/runner.nft"
    host_net nft --check -f "$setup_staging/host.nft"
    runner_net nft --check -f "$setup_staging/runner.nft"
    host_net nft -f "$setup_staging/host.nft"
    setup_host_rules_installed=1
    runner_net nft -f "$setup_staging/runner.nft"

    runner_net sysctl -qw net.ipv4.ip_forward=1
    host_net sysctl -qw "net.ipv6.conf.$host_link.disable_ipv6=1"
    runner_net sysctl -qw "net.ipv6.conf.$vm_link.disable_ipv6=1"
    runner_net sysctl -qw "net.ipv6.conf.$tap.disable_ipv6=1"
    host_net ip addr add "$transit_host/30" dev "$host_link"
    runner_net ip addr add "$transit_vm/30" dev "$vm_link"
    runner_net ip addr add "$guest_gateway/30" dev "$tap"
    runner_net ip link set lo up
    runner_net ip link set "$tap" up
    runner_net ip link set "$vm_link" up
    host_net ip link set "$host_link" up
    runner_net ip route add default via "$transit_host" dev "$vm_link"
    host_net ip route add "$guest_subnet" via "$transit_vm" dev "$host_link"

    printf '%s\n' "$uid" > "$setup_staging/uid"
    printf '%s\n' "$uplink" > "$setup_staging/uplink"
    printf '%s\n' "$gateway" > "$setup_staging/gateway"
    firewall_hash host_net > "$setup_staging/host-firewall"
    firewall_hash runner_net > "$setup_staging/runner-firewall"
    check_topology "$setup_staging"
    setup_publishing_state=1
    for file in "${topology_files[@]}"; do
        mv -- "$setup_staging/$file" "$state/$file"
    done
    trap - EXIT INT TERM
    rm -rf -- "$setup_staging" || printf 'Could not remove setup data in %s.\n' "$setup_staging" >&2
}

main() {
    set -euo pipefail
    export PATH=/usr/sbin:/usr/bin:/sbin:/bin
    umask 077

    (( EUID == 0 )) || fail "Run this helper as root."
    [[ ! -L "$state" ]] || fail "Invalid network state directory."
    install -d -m 0700 "$state"

    case "${1:-}" in
        setup)
            shift
            exec 9>"$state/setup.lock"
            flock -x 9
            setup "$@"
            ;;
        check)
            (( $# == 1 )) || fail "check accepts no arguments."
            exec 9>"$state/setup.lock"
            flock -s 9
            [[ -f "$state/uid" && -e "$netns_path" ]] || fail "Install the QEMU network before starting a Runner."
            [[ "${SUDO_UID:-0}" == "$(<"$state/uid")" || "${SUDO_UID:-0}" == 0 ]] || fail "This TAP was configured for another user."
            [[ "$(stat -Lc %i /proc/self/ns/net)" == "$(stat -Lc %i "$netns_path")" ]] ||
                fail "Start the controller in the isolated QEMU network namespace."
            check_topology
            ;;
        *) fail "Usage: $0 {setup RUNNER_USER UPLINK [ADDITIONAL_LAN_CIDR ...]|check}" ;;
    esac
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
    main "$@"
fi
