#!/bin/bash -p
# Explicit Bash invocations may inherit xtrace. Turn it off before reading authentication or JIT.
{ set +x; } >/dev/null 2>&1

fail() {
    printf '%s\n' "$*" >&2
    exit 1
}

check_host_macos() {
    local version major
    version=$(sw_vers -productVersion) || fail "macOSのバージョンを確認できません。"
    major=${version%%.*}
    [[ "$major" =~ ^[0-9]{1,3}$ ]] && (( 10#$major >= 26 )) ||
        fail "Softnetを使用するにはmacOS 26以降が必要です。"
}

set_tart_command() {
    tart_command=(/usr/bin/env -i "HOME=$HOME" "PATH=$softnet_dir:$PATH" "TART_HOME=$tart_home")
    if [[ -n "${TMPDIR:-}" ]]; then
        tart_command+=("TMPDIR=$TMPDIR")
    fi
    tart_command+=("$tart")
}

tart_blocked_networks() {
    local blocked=10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,169.254.0.0/16,100.64.0.0/10
    local extra=${LOCAL_ACTIONS_TART_BLOCK_IPV4_CIDRS:-} network a b c d bits
    local octet='(0|[1-9][0-9]{0,2})'
    local -a networks=()
    if [[ -n "$extra" ]]; then
        [[ "$extra" =~ ^[0-9./,]+$ && "$extra" != ,* && "$extra" != *, && "$extra" != *,,* ]] ||
            fail "追加の遮断範囲はIPv4 CIDRをカンマ区切りで指定してください。"
        IFS=, read -r -a networks <<< "$extra"
        for network in "${networks[@]}"; do
            [[ "$network" =~ ^$octet\.$octet\.$octet\.$octet/(0|[1-9][0-9]?)$ ]] ||
                fail "追加の遮断範囲はIPv4 CIDRで指定してください。"
            IFS='./' read -r a b c d bits <<< "$network"
            (( a < 256 && b < 256 && c < 256 && d < 256 && bits <= 32 )) ||
                fail "追加の遮断範囲に無効なIPv4アドレスまたはプレフィックス長があります。"
            (( ((a << 24 | b << 16 | c << 8 | d) & ((1 << (32 - bits)) - 1)) == 0 )) ||
                fail "追加の遮断範囲はネットワークアドレスで指定してください。"
        done
        blocked+=",$extra"
    fi
    printf '%s\n' "$blocked"
}

vm_directory_identity() {
    [[ -d "$vm_dir" && ! -L "$vm_dir" ]] && stat -f '%d:%i:%B' "$vm_dir"
}

recover_stopped_clone() {
    local identity state
    if [[ -e "$vm_dir" || -L "$vm_dir" ]]; then
        identity=$(vm_directory_identity) || fail "残存VMの所有を確認してください: $vm"
        [[ -f "$vm_owner" && ! -L "$vm_owner" && "$(<"$vm_owner")" == "$repository $identity" ]] ||
            fail "残存VMの所有を確認してください: $vm"
        state=$("${tart_command[@]}" get "$vm" --format json | plutil -extract State raw -)
        [[ "$state" == stopped ]] || fail "RunnerのVMはすでに起動しています。"
        "${tart_command[@]}" delete "$vm" || fail "VMの削除を確認してください: $vm"
    fi
    rm -f -- "$vm_owner"
}

check_private_repository() (
    shopt -s nocasematch
    local name
    name=$(GH_TOKEN="$host_gh_token" GH_DEBUG= GH_PROMPT_DISABLED=1 "$gh" api --hostname github.com "repos/$repository" \
        --jq 'select(.visibility == "private") | .full_name')
    [[ "$name" == "$repository" ]] || fail "起動対象のリポジトリが非公開であることを確認できません。"
)

install_stage=
cleanup_install() {
    local status=$?
    trap - EXIT
    sudo /bin/rm -f -- "$install_stage/softnet.tar.gz" "$install_stage/softnet" &&
        sudo /bin/rmdir -- "$install_stage" || exit 1
    exit "$status"
}

install_network() {
    check_host_macos
    sudo /usr/bin/install -d -o root -g wheel -m 0755 /Library/LocalActionsRunner "$softnet_dir"
    install_stage=$(sudo /usr/bin/mktemp -d "$softnet_dir/.softnet.XXXXXXXX")
    trap cleanup_install EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
    sudo /bin/chmod 0755 "$install_stage"
    sudo /usr/bin/install -o root -g wheel -m 0644 "$work_dir/softnet.tar.gz" "$install_stage/softnet.tar.gz"
    printf '%s  %s\n' "$softnet_sha" "$install_stage/softnet.tar.gz" | shasum -a 256 -c
    tar -xOf "$install_stage/softnet.tar.gz" softnet | sudo /usr/bin/tee "$install_stage/softnet" >/dev/null
    codesign --verify --strict --arch arm64 "$install_stage/softnet"
    [[ ! -L "$softnet" && ( ! -e "$softnet" || -f "$softnet" ) ]] ||
        fail "Softnetのインストール先を確認してください: $softnet"
    sudo /usr/sbin/chown root:wheel "$install_stage/softnet"
    sudo /bin/chmod 4755 "$install_stage/softnet"
    sudo /bin/mv -f -- "$install_stage/softnet" "$softnet"
    stat -f 'Softnet: %Su %Sp %N' "$softnet"
}

check_runtime() {
    check_host_macos
    [[ -x "$tart" ]] || fail "Tartが見つかりません。"
    [[ -f "$softnet" && -x "$softnet" && -u "$softnet" && "$(stat -f %u "$softnet")" == 0 ]] ||
        fail "Softnetを有効にするには、先に install-network を実行してください。"
    local state
    state=$("${tart_command[@]}" get "$base" --format json | plutil -extract State raw -)
    [[ "$state" == stopped ]] || fail "ベースVMを停止してください: $base"
    [[ "$runner_version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ && "$runner_sha" =~ ^[0-9a-f]{64}$ ]] ||
        fail "RunnerのバージョンとSHA-256を確認してください。"
}

if [[ "${BASH_SOURCE[0]}" != "$0" ]]; then
    return
fi

if [[ "${1:-}" == capabilities ]]; then
    (( $# == 1 )) || fail "capabilities に追加引数は指定できません。"
    printf '%s\n' 'local-actions-tart-provisioner-v1'
    exit
fi

set -euo pipefail
umask 077
export PATH=/usr/bin:/bin:/usr/sbin:/sbin

work_dir=${LOCAL_ACTIONS_RUNNER_WORK_DIR:-"$HOME/Library/Application Support/LocalActionsRunner"}
tart="$work_dir/tart.app/Contents/MacOS/tart"
base=${LOCAL_ACTIONS_BASE_VM:-gha-tahoe-base}
gh=${LOCAL_ACTIONS_GH_PATH:-/opt/homebrew/bin/gh}
softnet_dir=/Library/LocalActionsRunner/bin
softnet="$softnet_dir/softnet"
softnet_sha=8469759f9cdfaaba52a150b629877985129308461702bc074c3ad7727837db82
runner_version=${LOCAL_ACTIONS_RUNNER_VERSION:-2.339.1}
runner_sha=${LOCAL_ACTIONS_RUNNER_SHA256:-7858ee3f0b31047857e4d2a5ab1858ac57dc585152033cc3c806434376826962}
tart_home="$work_dir/tart-home"
set_tart_command

set +a
unset host_gh_token
host_gh_token=${GH_TOKEN:-${GITHUB_TOKEN:-}}
unset GH_TOKEN GITHUB_TOKEN GH_ENTERPRISE_TOKEN GITHUB_ENTERPRISE_TOKEN

mode=${1:-}
if [[ "$mode" == jit-v1 ]]; then
    mode=jit
fi
case "$mode" in
    install-network) install_network; exit ;;
    check) tart_blocked_networks >/dev/null; check_runtime; exit ;;
    smoke-network|verify-network)
        printf '%s\n' 'VMの起動と公開HTTPSへの接続を試験します。ホスト・LANへの遮断は確認しません。' >&2
        ;;
    jit)
        repository=${2:?repository in owner/repo form is required}
        [[ "$repository" =~ ^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$ ]] ||
            fail "リポジトリを owner/repo 形式で指定してください。"
        IFS= read -r jit_config
        [[ -n "$jit_config" ]] || fail "JIT設定が空です。"
        check_private_repository
        ;;
    *) fail "使い方 $0 {install-network|check|capabilities|smoke-network|jit owner/repo}" ;;
esac

check_runtime
private_networks=$(tart_blocked_networks)

vm="gha-$(uuidgen | tr '[:upper:]' '[:lower:]')"
if [[ "$mode" == jit ]]; then
    vm="gha-scale-${repository//\//-}"
fi
vm_dir="$tart_home/vms/$vm"
vm_owner="$work_dir/.$vm.owner"
if [[ "$mode" == jit ]]; then
    recover_stopped_clone
elif [[ -e "$vm_dir" || -L "$vm_dir" ]]; then
    fail "既存のVMを確認してください: $vm"
fi
vm_log="$work_dir/$vm.log"
boot_pid=
probe_pid=
clone_identity=
cleanup() {
    local status=$? identity
    trap - EXIT
    if [[ -n "$probe_pid" ]]; then
        kill "$probe_pid" 2>/dev/null || true
        wait "$probe_pid" 2>/dev/null || true
    fi
    if [[ -n "$boot_pid" ]]; then
        identity=$(vm_directory_identity) || identity=
        if [[ -n "$clone_identity" && "$identity" == "$clone_identity" ]]; then
            "${tart_command[@]}" stop "$vm" >/dev/null 2>&1 || kill "$boot_pid" 2>/dev/null || true
        else
            kill "$boot_pid" 2>/dev/null || true
        fi
        wait "$boot_pid" 2>/dev/null || true
    fi
    if [[ -e "$vm_dir" || -L "$vm_dir" ]]; then
        identity=$(vm_directory_identity) || identity=
        if [[ -z "$clone_identity" || "$identity" != "$clone_identity" ]] ||
            ! "${tart_command[@]}" delete "$vm"; then
            printf 'VMの所有と削除を確認してください: %s\n' "$vm" >&2
            exit 1
        fi
    fi
    if [[ "$mode" == jit && -n "$clone_identity" ]]; then
        rm -f -- "$vm_owner" || exit 1
    fi
    exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
"${tart_command[@]}" clone "$base" "$vm"
clone_identity=$(vm_directory_identity)

if [[ "$mode" == jit ]]; then
    (set -o noclobber; printf '%s %s\n' "$repository" "$clone_identity" > "$vm_owner")
    if [[ -n "${LOCAL_ACTIONS_VCPUS:-}" ]]; then
        "${tart_command[@]}" set "$vm" --cpu "$LOCAL_ACTIONS_VCPUS" --memory "$LOCAL_ACTIONS_MEMORY_MIB"
    fi
fi

"${tart_command[@]}" run --net-softnet --net-softnet-block "$private_networks" \
    --no-graphics --no-audio --no-usb-accessories --no-clipboard "$vm" >"$vm_log" 2>&1 &
boot_pid=$!

deadline=$(( SECONDS + 240 ))
while :; do
    "${tart_command[@]}" exec "$vm" /usr/bin/true >/dev/null 2>&1 &
    probe_pid=$!
    while kill -0 "$probe_pid" 2>/dev/null; do
        kill -0 "$boot_pid" 2>/dev/null || fail "VMが起動できませんでした。ログ: $vm_log"
        (( SECONDS < deadline )) || fail "VMの起動がタイムアウトしました。ログ: $vm_log"
        sleep 1
    done
    if wait "$probe_pid"; then
        probe_pid=
        break
    fi
    probe_pid=
    kill -0 "$boot_pid" 2>/dev/null || fail "VMが起動できませんでした。ログ: $vm_log"
    (( SECONDS < deadline )) || fail "VMの起動がタイムアウトしました。ログ: $vm_log"
    sleep 2
done

"${tart_command[@]}" exec -i "$vm" /bin/bash -s <<'GUEST'
set -euo pipefail
sudo -n /usr/sbin/networksetup -setdnsservers Ethernet 1.1.1.1 9.9.9.9
sudo -n /usr/sbin/networksetup -setv6off Ethernet
sudo -n /usr/sbin/sysadminctl -addUser gha-ci -fullName "GitHub Actions" -password "$(uuidgen)" >/dev/null 2>&1
sudo -n /usr/sbin/createhomedir -c -u gha-ci >/dev/null 2>&1
sudo -n /usr/bin/install -d -o gha-ci -g staff -m 0700 /Users/gha-ci/actions-runner
/usr/bin/id gha-ci
if /usr/bin/dsmemberutil checkmembership -U gha-ci -G admin | /usr/bin/grep -q 'is a member'; then
    exit 1
fi
if sudo -n -u gha-ci /usr/bin/sudo -n /usr/bin/true 2>/dev/null; then
    exit 1
fi
GUEST

"${tart_command[@]}" exec "$vm" /usr/bin/sudo -n -H -u gha-ci /bin/bash -c '
    set -euo pipefail
    umask 077
    cd /Users/gha-ci/actions-runner
    archive=runner.tar.gz
    curl -fLsS --retry 2 --connect-timeout 15 --max-time 120 -o "$archive" \
        "https://github.com/actions/runner/releases/download/v$1/actions-runner-osx-arm64-$1.tar.gz"
    printf "%s  %s\n" "$2" "$archive" | shasum -a 256 -c
    tar -xzf "$archive"
    rm "$archive"
' runner "$runner_version" "$runner_sha"
if [[ "$mode" == jit ]]; then
    check_private_repository
    printf '%s\n' "$jit_config" | "${tart_command[@]}" exec -i "$vm" /usr/bin/sudo -n -H -u gha-ci /bin/bash -c '
        set -eu
        cd /Users/gha-ci/actions-runner
        IFS= read -r jit_config
        export ACTIONS_RUNNER_INPUT_JITCONFIG="$jit_config"
        unset jit_config
        exec ./run.sh
    '
    exit
fi
"${tart_command[@]}" exec "$vm" /usr/bin/sudo -n -H -u gha-ci /bin/bash -c 'cd /Users/gha-ci/actions-runner && ./bin/Runner.Listener --version'
