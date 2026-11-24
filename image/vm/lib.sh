# Shared helpers for image/vm/*.sh (sourced, not executed).
# shellcheck shell=bash

VM_DIR="${SWAPOS_VM_DIR:-$HOME/.cache/swapos-vm}"
VM_CONTAINER="swapos-vm"
VM_QEMU_IMAGE="swapos-vm-qemu:local"
VM_SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

die() { echo "vm: $*" >&2; exit 1; }

case "$VM_DIR" in
  /*) ;;
  *) die "SWAPOS_VM_DIR must be an absolute path (got '$VM_DIR')" ;;
esac
[ "$VM_DIR" != "/" ] || die "SWAPOS_VM_DIR must not be /"

need_uint() { # name value
  case "$2" in
    ''|*[!0-9]*) die "$1 must be a positive integer (got '$2')" ;;
  esac
}

have() { command -v "$1" >/dev/null 2>&1; }

container_exists() {
  have docker || return 1
  docker container inspect "$VM_CONTAINER" >/dev/null 2>&1
}

container_running() {
  have docker || return 1
  [ "$(docker container inspect --format '{{.State.Running}}' "$VM_CONTAINER" 2>/dev/null)" = "true" ]
}

# Build the QEMU toolbox image if it is not there yet.
ensure_qemu_image() {
  have docker || die "neither qemu-system-x86_64 nor docker found on PATH"
  if ! docker image inspect "$VM_QEMU_IMAGE" >/dev/null 2>&1; then
    echo "vm: building $VM_QEMU_IMAGE (one-off)"
    docker build -q -t "$VM_QEMU_IMAGE" -f "$VM_SCRIPT_DIR/Dockerfile" "$VM_SCRIPT_DIR" >/dev/null
  fi
}

# Run a tool (qemu-img, mkfs.ext4) on the host if present, else in the container.
# VM_EXTRA_MOUNT (optional): directory of the base image, mounted read-only.
run_tool() {
  local tool="$1"; shift
  if have "$tool"; then
    "$tool" "$@"
    return
  fi
  ensure_qemu_image
  local mounts=(-v "$VM_DIR:$VM_DIR")
  if [ -n "${VM_EXTRA_MOUNT:-}" ]; then
    mounts+=(-v "$VM_EXTRA_MOUNT:$VM_EXTRA_MOUNT:ro")
  fi
  docker run --rm --user "$(id -u):$(id -g)" "${mounts[@]}" \
    --entrypoint "$tool" "$VM_QEMU_IMAGE" "$@"
}

# Send one monitor command to the running VM. Returns non-zero if it cannot.
monitor_send() {
  local sock="$VM_DIR/run/monitor.sock"
  [ -S "$sock" ] || return 1
  if have socat; then
    printf '%s\n' "$1" | socat - "UNIX-CONNECT:$sock" >/dev/null 2>&1
  elif container_running; then
    printf '%s\n' "$1" | docker exec -i "$VM_CONTAINER" socat - "UNIX-CONNECT:$sock" >/dev/null 2>&1
  else
    return 1
  fi
}
