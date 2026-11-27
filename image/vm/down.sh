#!/usr/bin/env bash
# Stop the VM started by up.sh and clean up.
#
# Usage: image/vm/down.sh [--purge]
#   always:  shut down (ACPI via the monitor, then kill), remove the container
#            swapos-vm if used, remove $SWAPOS_VM_DIR/run
#   --purge: also remove $SWAPOS_VM_DIR/images and the swapos-vm-qemu:local image
set -euo pipefail
# shellcheck source=lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

PURGE=0
case "${1:-}" in
  "") ;;
  --purge) PURGE=1 ;;
  *) echo "usage: down.sh [--purge]" >&2; exit 2 ;;
esac
[ "$#" -le 1 ] || { echo "usage: down.sh [--purge]" >&2; exit 2; }

RUN="$VM_DIR/run"

is_up() {
  if container_running; then return 0; fi
  [ -f "$RUN/qemu.pid" ] && kill -0 "$(cat "$RUN/qemu.pid")" 2>/dev/null
}

if is_up; then
  echo "vm: asking the guest to power down"
  monitor_send system_powerdown || echo "vm: monitor not reachable, will kill" >&2
  # The guest stops its services first; give it the time the smoke test allows.
  for _ in $(seq 1 90); do
    is_up || break
    sleep 1
  done
  if is_up; then
    echo "vm: still running after 90s, killing"
    if container_running; then
      docker kill "$VM_CONTAINER" >/dev/null 2>&1 || true
    elif [ -f "$RUN/qemu.pid" ]; then
      kill -9 "$(cat "$RUN/qemu.pid")" 2>/dev/null || true
    fi
  else
    echo "vm: powered off"
  fi
else
  echo "vm: no running VM"
fi

if container_exists; then
  docker rm -f "$VM_CONTAINER" >/dev/null
  echo "vm: container removed"
fi

rm -rf "$RUN"

if [ "$PURGE" -eq 1 ]; then
  rm -rf "$VM_DIR/images"
  if have docker && docker image inspect "$VM_QEMU_IMAGE" >/dev/null 2>&1; then
    docker rmi "$VM_QEMU_IMAGE" >/dev/null
    echo "vm: removed image $VM_QEMU_IMAGE"
  fi
  echo "vm: purged images"
fi
echo "vm: done"
