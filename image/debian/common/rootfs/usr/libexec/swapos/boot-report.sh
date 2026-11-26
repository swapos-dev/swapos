#!/bin/bash
# Spike diagnostics: after boot, print the facts the smoke test and a human need to the
# serial console (stdout of the unit is journal+console). No secrets are printed.
# The smoke test greps the BOOT-REPORT lines; the kernel's own "Command line:" message is
# unreliable because Debian's grub adds "quiet", which hides it.
set -u
sleep "${SWAPOS_REPORT_DELAY:-20}"
echo "BOOT-REPORT BEGIN"
echo "BOOT-REPORT cmdline=$(cat /proc/cmdline)"
echo "BOOT-REPORT root-options=$(findmnt -no OPTIONS / 2>/dev/null)"
echo "BOOT-REPORT failed-count=$(systemctl --failed --no-legend --plain --no-pager 2>/dev/null | wc -l)"
echo "BOOT-REPORT failed-units:"
systemctl --failed --no-legend --no-pager 2>&1 | sed 's/^/BOOT-REPORT   /'
for u in $(systemctl --failed --no-legend --plain --no-pager 2>/dev/null | awk '{print $1}'); do
  echo "BOOT-REPORT journal for $u:"
  journalctl -b -u "$u" -n 25 --no-pager -o cat 2>&1 | sed 's/^/BOOT-REPORT   /'
done
echo "BOOT-REPORT mounts:"
findmnt -no TARGET,FSTYPE,OPTIONS /var/lib/swapos /var/lib/systemd /var/lib/cloud 2>&1 | sed 's/^/BOOT-REPORT   /'
echo "BOOT-REPORT END"
