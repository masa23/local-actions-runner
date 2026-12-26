#!/bin/bash
# Install root-owned as /usr/local/sbin/local-actions-qemu-network.

namespace=gha-qemu
netns_path=/run/netns/$namespace
host_link=gha-qhost
vm_link=gha-quplink
table=gha_qemu
state=/run/local-actions-qemu
transit_host=198.19.0.1
transit_vm=198.19.0.2
# Each slot uses a /30 in 198.18.0.0/16, separate from the transit network.
guest_slot_capacity=$((1 << (30 - 16)))
topology_files=(uid uplink gateway routes host-firewall runner-firewall slots runner-ingress)

fail() {
    printf '%s\n' "$*" >&2
    exit 1
}

host_net() { nsenter --net=/proc/1/ns/net -- "$@"; }
runner_net() { nsenter --net="$netns_path" -- "$@"; }

configure_slots() {
    local count=$1 slot offset prefix
    [[ "$count" =~ ^[1-9][0-9]{0,4}$ ]] && (( count <= guest_slot_capacity )) ||
        fail "Runner slot count must fit in the guest network (1 to $guest_slot_capacity)."
    slot_taps=()
    slot_subnets=()
    slot_gateways=()
    slot_guests=()
    for ((slot=0; slot<count; slot++)); do
        offset=$((slot * 4))
        prefix="198.18.$((offset >> 8))"
        offset=$((offset & 255))
        slot_taps+=("gha-qemu$slot")
        slot_subnets+=("$prefix.$offset/30")
        slot_gateways+=("$prefix.$((offset+1))")
        slot_guests+=("$prefix.$((offset+2))")
    done
}

write_guest_netplan() {
    local slot mac address
    configure_slots "$1"
    printf '%s\n' 'network:' '  version: 2' '  renderer: networkd' '  ethernets:'
    for slot in "${!slot_guests[@]}"; do
        mac=$((0x474841 + slot))
        printf -v address '52:54:00:%02x:%02x:%02x' "$((mac >> 16))" "$((mac >> 8 & 255))" "$((mac & 255))"
        cat <<EOF
    runner-$slot:
      match:
        macaddress: "$address"
      addresses: [${slot_guests[slot]}/30]
      routes:
        - to: default
          via: ${slot_gateways[slot]}
      nameservers:
        addresses: [1.1.1.1, 9.9.9.9]
      link-local: []
      dhcp4: false
      dhcp6: false
      accept-ra: false
EOF
    done
}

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

ingress_guard_hash() {
    (
        local tap
        for tap in "${slot_taps[@]}"; do
            runner_net tc -j filter show dev "$tap" ingress |
                jq -ceS 'select(type == "array" and length > 0)' || exit 1
        done
    ) | sha256sum | cut -d ' ' -f 1
}

write_ingress_guard() {
    local tap=$1 guest=$2 gateway=$3 prefix priority=2
    shift 3
    printf 'qdisc add dev %s ingress\n' "$tap"
    printf 'filter add dev %s ingress pref 1 protocol arp flower skip_hw arp_sip %s arp_tip %s action pass\n' \
        "$tap" "$guest" "$gateway"
    for prefix in "$@"; do
        printf 'filter add dev %s ingress pref %d protocol ip flower skip_hw dst_ip %s action drop\n' \
            "$tap" "$priority" "$prefix"
        priority=$((priority+1))
    done
    printf 'filter add dev %s ingress pref %d protocol ip flower skip_hw src_ip %s action pass\n' \
        "$tap" "$priority" "$guest"
    printf 'filter add dev %s ingress pref %d protocol all matchall skip_hw action drop\n' \
        "$tap" "$((priority+1))"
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
    local topology=${1:-"$state"} uplink gateway file slot subnet ingress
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
    configure_slots "$(<"$topology/slots")"
    [[ "$(default_gateway host_net "$uplink")" == "$gateway" &&
       "$(default_gateway runner_net "$vm_link")" == "$transit_host" ]] || fail "Runner gateway has changed."
    for slot in "${!slot_taps[@]}"; do
        check_link runner_net "${slot_taps[slot]}" "${slot_gateways[slot]}"
        subnet=${slot_subnets[slot]}
        host_net ip -4 -j route show exact "$subnet" | jq -e --arg dev "$host_link" --arg via "$transit_vm" '
            length == 1 and .[0].dev == $dev and .[0].gateway == $via
        ' >/dev/null || fail "The host route to guest network $subnet has changed."
    done
    routed_prefixes | cmp -s - "$topology/routes" || fail "Host routes changed. Review and reprovision the Runner network."
    [[ "$(firewall_hash host_net)" == "$(<"$topology/host-firewall")" &&
       "$(firewall_hash runner_net)" == "$(<"$topology/runner-firewall")" ]] ||
        fail "A Runner firewall is missing or has changed."
    ingress=$(ingress_guard_hash) || fail "A Runner TAP ingress guard is missing."
    [[ "$ingress" == "$(<"$topology/runner-ingress")" ]] || fail "A Runner TAP ingress guard has changed."
}

write_forward_rules() {
    local ingress=$1 uplink=$2 gateway=$3 source=$4 destination=$5
    cat <<RULES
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
RULES
}

write_rules() {
    local run_in=$1 uplink=$2 gateway=$3 ranges=$4 slot host_sources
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
RULES
    if [[ "$run_in" == host_net ]]; then
        printf '        iifname "%s" drop\n' "$host_link"
    else
        printf '        iifname "%s" drop\n' "${slot_taps[@]}"
    fi
    cat <<'RULES'
    }
    chain vm_forward {
        type filter hook forward priority -10; policy accept;
RULES
    if [[ "$run_in" == host_net ]]; then
        host_sources=$(printf '%s\n' "$transit_vm" "${slot_guests[@]}" | paste -sd, -)
        write_forward_rules "$host_link" "$uplink" "$gateway" "$host_sources" "$host_sources"
    else
        for slot in "${!slot_taps[@]}"; do
            write_forward_rules "${slot_taps[slot]}" "$uplink" "$gateway" "${slot_guests[slot]}" "${slot_guests[slot]}"
        done
    fi
    printf '    }\n'
    if [[ "$run_in" == host_net ]]; then
        cat <<RULES
    chain vm_nat {
        type nat hook postrouting priority srcnat; policy accept;
        iifname "$host_link" oifname "$uplink" ip saddr { $host_sources } masquerade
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
    (( $# >= 2 )) || fail "Usage: $0 setup RUNNER_USER UPLINK [--slots COUNT] [ADDITIONAL_LAN_CIDR ...]"
    [[ "$(stat -Lc %i /proc/self/ns/net)" == "$(stat -Lc %i /proc/1/ns/net)" ]] ||
        fail "Run setup in the host network namespace."
    local uid uplink gateway prefix prefixes file host_table_exists count=1 slot
    uid=$(id -u -- "$1")
    (( uid != 0 )) || fail "The Runner must use a non-root account."
    uplink=$2
    shift 2
    if [[ "${1:-}" == --slots ]]; then
        (( $# >= 2 )) || fail "--slots requires a count."
        count=$2
        shift 2
    fi
    configure_slots "$count"
    [[ "$uplink" =~ ^[[:alnum:]_.-]+$ && "$uplink" != "$host_link" && "$uplink" != gha-qemu* && "$uplink" != lo ]] ||
        fail "Invalid uplink."
    gateway=$(default_gateway host_net "$uplink")
    [[ "$gateway" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] || fail "Invalid IPv4 gateway."
    if [[ -e "$netns_path" ]] || host_net ip link show dev "$host_link" >/dev/null 2>&1; then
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
    for slot in "${!slot_taps[@]}"; do
        runner_net ip tuntap add dev "${slot_taps[slot]}" mode tap user "$uid"
        # This ingress guard survives an nftables ruleset reload. Install it
        # before bringing up the TAP or enabling forwarding in the namespace.
        write_ingress_guard "${slot_taps[slot]}" "${slot_guests[slot]}" "${slot_gateways[slot]}" "${ranges[@]}" |
            runner_net tc -batch -
    done

    # Separate rule sets survive a reload in either namespace.
    {
        if [[ "$host_table_exists" == true ]]; then
            printf 'delete table inet %s\n' "$table"
        fi
        write_rules host_net "$uplink" "$gateway" "$prefixes"
    } > "$setup_staging/host.nft"
    write_rules runner_net "$vm_link" "$transit_host" "$prefixes" > "$setup_staging/runner.nft"
    host_net nft --check -f "$setup_staging/host.nft"
    runner_net nft --check -f "$setup_staging/runner.nft"
    host_net nft -f "$setup_staging/host.nft"
    setup_host_rules_installed=1
    runner_net nft -f "$setup_staging/runner.nft"

    runner_net sysctl -qw net.ipv4.ip_forward=1
    host_net sysctl -qw "net.ipv6.conf.$host_link.disable_ipv6=1"
    runner_net sysctl -qw "net.ipv6.conf.$vm_link.disable_ipv6=1"
    host_net ip addr add "$transit_host/30" dev "$host_link"
    runner_net ip addr add "$transit_vm/30" dev "$vm_link"
    runner_net ip link set lo up
    runner_net ip link set "$vm_link" up
    host_net ip link set "$host_link" up
    runner_net ip route add default via "$transit_host" dev "$vm_link"
    for slot in "${!slot_taps[@]}"; do
        runner_net sysctl -qw "net.ipv6.conf.${slot_taps[slot]}.disable_ipv6=1"
        runner_net ip addr add "${slot_gateways[slot]}/30" dev "${slot_taps[slot]}"
        runner_net ip link set "${slot_taps[slot]}" up
        host_net ip route add "${slot_subnets[slot]}" via "$transit_vm" dev "$host_link"
    done

    printf '%s\n' "$uid" > "$setup_staging/uid"
    printf '%s\n' "$uplink" > "$setup_staging/uplink"
    printf '%s\n' "$gateway" > "$setup_staging/gateway"
    printf '%s\n' "$count" > "$setup_staging/slots"
    firewall_hash host_net > "$setup_staging/host-firewall"
    firewall_hash runner_net > "$setup_staging/runner-firewall"
    ingress_guard_hash > "$setup_staging/runner-ingress"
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

    if [[ "${1:-}" == guest-netplan ]]; then
        (( $# == 2 )) || fail "Usage: $0 guest-netplan COUNT"
        write_guest_netplan "$2"
        return
    fi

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
            printf '%s ingress-v1\n' "$(<"$state/slots")"
            ;;
        *) fail "Usage: $0 {setup RUNNER_USER UPLINK [--slots COUNT] [ADDITIONAL_LAN_CIDR ...]|check|guest-netplan COUNT}" ;;
    esac
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
    main "$@"
fi
