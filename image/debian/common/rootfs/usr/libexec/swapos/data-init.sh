#!/bin/bash
# Format the first blank, unpartitioned, non-root disk as ext4 LABEL=swapos-data.
# Never touches a disk that has any signature or partition. No blank disk: do nothing
# (the nofail mount then fails and swaposd, which requires the mount, stays down).
set -euo pipefail
udevadm settle --timeout=10 || true
rootdisk=$(lsblk -no PKNAME "$(findmnt -no SOURCE /)" 2>/dev/null | head -n1 || true)
for d in $(lsblk -dnpo NAME,TYPE | awk '$2=="disk"{print $1}'); do
  [ "$(basename "$d")" = "$rootdisk" ] && continue
  [ -z "$(lsblk -no NAME "$d" | tail -n +2)" ] || continue
  if [ -n "$(blkid -p -o value -s TYPE "$d" 2>/dev/null || true)" ] || \
     [ -n "$(blkid -p -o value -s PTTYPE "$d" 2>/dev/null || true)" ]; then continue; fi
  echo "swapos-data-init: formatting blank disk $d"
  mkfs.ext4 -q -L swapos-data "$d"
  udevadm settle --timeout=10 || true
  exit 0
done
echo "swapos-data-init: no blank disk found, nothing to do"
