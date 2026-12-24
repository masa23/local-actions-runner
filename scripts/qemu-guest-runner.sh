#!/bin/bash
set -eu

if (( EUID == 0 )); then
    printf 'Run this service as the guest runner user.\n' >&2
    exit 1
fi

cd /opt/actions-runner
port=/dev/virtio-ports/org.localactions.jit
for (( attempt=0; attempt<60; attempt++ )); do
    if [[ -c "$port" && -r "$port" && -w "$port" ]]; then
        break
    fi
    sleep 1
done
exec 3<>"$port"
printf 'READY\n' >&3
IFS= read -r jit <&3
if [[ -z "$jit" ]]; then
    printf 'EXIT 1\n' >&3
    exit 1
fi

status=0
ACTIONS_RUNNER_INPUT_JITCONFIG="$jit" ./run.sh 3>&- || status=$?
unset jit
printf 'EXIT %d\n' "$status" >&3
exit "$status"
