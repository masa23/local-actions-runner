#!/bin/bash
set -euo pipefail

project=$(cd "$(dirname "$0")/.." && pwd)
source "$project/scripts/mac-runner.sh"
fixture=$(mktemp -d)
trap 'rm -rf -- "$fixture"' EXIT

printf '%s\n' 'local-actions-tart-provisioner-v1' > "$fixture/expected-capabilities"
/usr/bin/env -i PATH=/usr/bin:/bin /bin/bash "$project/scripts/mac-runner.sh" capabilities > "$fixture/capabilities"
cmp -s "$fixture/expected-capabilities" "$fixture/capabilities"
printf '%s\n' 'touch "$HOME/bash-env-was-loaded"' > "$fixture/bash-env"
/usr/bin/env -i "HOME=$fixture" PATH=/usr/bin:/bin "BASH_ENV=$fixture/bash-env" SHELLOPTS=xtrace \
    "$project/scripts/mac-runner.sh" capabilities > "$fixture/direct-capabilities"
cmp -s "$fixture/expected-capabilities" "$fixture/direct-capabilities"
[[ ! -e "$fixture/bash-env-was-loaded" ]] || fail "Direct execution loaded BASH_ENV."
if /usr/bin/env -i PATH=/usr/bin:/bin /bin/bash "$project/scripts/mac-runner.sh" capabilities extra >/dev/null 2>&1; then
    fail "Accepted an unexpected capability argument."
fi
if /usr/bin/env -i "HOME=$fixture" PATH=/usr/bin:/bin /bin/bash "$project/scripts/mac-runner.sh" jit-v1 \
    > "$fixture/missing-repository" 2>&1; then
    fail "Accepted a versioned JIT invocation without a repository."
fi
grep -q 'repository in owner/repo form is required' "$fixture/missing-repository"

cat > "$fixture/gh-trace-fixture" <<'FIXTURE_GH'
#!/bin/bash -p
[[ "${GH_TOKEN:-}" == 'trace-token-fixture' ]] || exit 41
[[ "$*" == *'repos/owner/repo'* ]] || exit 42
touch "$HOME/gh-was-called"
printf '%s\n' 'owner/repo'
FIXTURE_GH
chmod 0700 "$fixture/gh-trace-fixture"
if printf '%s\n' 'trace-jit-fixture' |
    /usr/bin/env -i "HOME=$fixture" PATH=/usr/bin:/bin SHELLOPTS=xtrace 'PS4=${GH_TOKEN}' \
        GH_TOKEN=trace-token-fixture "LOCAL_ACTIONS_GH_PATH=$fixture/gh-trace-fixture" \
        "LOCAL_ACTIONS_RUNNER_WORK_DIR=$fixture" /bin/bash "$project/scripts/mac-runner.sh" jit-v1 owner/repo \
        > "$fixture/trace-output" 2>&1; then
    fail "The fixture must stop before starting Tart."
fi
[[ -f "$fixture/gh-was-called" ]] || fail "The host authentication fixture was not reached."
if grep -Eq 'trace-token-fixture|trace-jit-fixture' "$fixture/trace-output"; then
    fail "Shell tracing exposed authentication or JIT input."
fi

unset LOCAL_ACTIONS_TART_BLOCK_IPV4_CIDRS
default_networks=$(tart_blocked_networks)
extra=203.0.113.0/24,198.51.100.42/32
[[ "$(LOCAL_ACTIONS_TART_BLOCK_IPV4_CIDRS="$extra" tart_blocked_networks)" == "$default_networks,$extra" ]]
for invalid in '::1/128' '203.0.113.1/24' '203.0.113.256/32' '203.0.113.0/33' \
    '203.0.113.00/24' ',203.0.113.0/24' '203.0.113.0/24,' '203.0.113.0/24,,198.51.100.0/24' \
    '203.0.113.0/24, 198.51.100.0/24' $'203.0.113.0/24\n198.51.100.0/24'; do
    if (LOCAL_ACTIONS_TART_BLOCK_IPV4_CIDRS="$invalid" tart_blocked_networks) >/dev/null 2>&1; then
        fail "Accepted invalid CIDR input: $invalid"
    fi
done

sw_vers() { printf '%s\n' "$host_version"; }
host_version=26.0
check_host_macos
host_version=15.7
if (check_host_macos) >/dev/null 2>&1; then
    fail "Accepted an unsupported Softnet host."
fi

softnet_dir=$fixture/bin
tart_home=$fixture/tart-home
tart=/usr/bin/env
export GH_TOKEN=test-token GITHUB_TOKEN=test-legacy-token GH_CONFIG_DIR=/test/gh
export GH_ENTERPRISE_TOKEN=test-enterprise-token GITHUB_ENTERPRISE_TOKEN=test-legacy-enterprise-token
set_tart_command
tart_env=$("${tart_command[@]}")
[[ "$tart_env" == *"TART_HOME=$tart_home"* ]]
if [[ "$tart_env" == *GH_TOKEN=* || "$tart_env" == *GITHUB_TOKEN=* ||
      "$tart_env" == *GH_ENTERPRISE_TOKEN=* || "$tart_env" == *GITHUB_ENTERPRISE_TOKEN=* ||
      "$tart_env" == *GH_CONFIG_DIR=* ]]; then
    fail "A GitHub authentication variable reached Tart."
fi

mock_tart() {
    case "$1" in
        get) cat "$fixture/state" ;;
        delete)
            printf '%s\n' "$2" > "$fixture/deleted"
            rm -r -- "$vm_dir"
            ;;
        *) fail "Unexpected Tart command: $1" ;;
    esac
}
plutil() { cat; }
stat() { cat "$vm_dir/identity"; }
tart_command=(mock_tart)
vm=gha-scale-owner-repo
repository=owner/repo
vm_dir=$fixture/$vm
vm_owner=$fixture/.$vm.owner
mkdir -- "$vm_dir"
printf '%s\n' '7:42:100' > "$vm_dir/identity"
printf '%s\n' stopped > "$fixture/state"

if (recover_stopped_clone) >/dev/null 2>&1; then
    fail "Recovered a VM without an ownership record."
fi
[[ -d "$vm_dir" && ! -e "$fixture/deleted" ]]
printf '%s\n' 'owner/repo 7:12:100' > "$vm_owner"
if (recover_stopped_clone) >/dev/null 2>&1; then
    fail "Recovered a VM with a different directory identity."
fi
[[ -d "$vm_dir" && ! -e "$fixture/deleted" ]]
printf '%s\n' 'owner/repo 7:42:100' > "$vm_owner"
printf '%s\n' running > "$fixture/state"
if (recover_stopped_clone) >/dev/null 2>&1; then
    fail "Recovered a running VM."
fi
[[ -d "$vm_dir" && ! -e "$fixture/deleted" ]]
printf '%s\n' stopped > "$fixture/state"
mv -- "$vm_dir" "$fixture/other-vm"
ln -s -- "$fixture/other-vm" "$vm_dir"
if (recover_stopped_clone) >/dev/null 2>&1; then
    fail "Recovered a symlink instead of an owned VM directory."
fi
[[ -L "$vm_dir" && -d "$fixture/other-vm" && ! -e "$fixture/deleted" ]]
rm -- "$vm_dir"
mv -- "$fixture/other-vm" "$vm_dir"
recover_stopped_clone
[[ ! -e "$vm_dir" && ! -e "$vm_owner" && "$(<"$fixture/deleted")" == "$vm" ]]

printf 'Tart CIDR, runtime, authentication and recovery checks passed.\n'
