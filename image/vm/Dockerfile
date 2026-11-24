# QEMU toolbox for test hosts without a native QEMU install (image/vm/up.sh).
# Built on the fly as swapos-vm-qemu:local; alpine tag pinned on purpose.
FROM alpine:3.22
RUN apk add --no-cache qemu-system-x86_64 qemu-img e2fsprogs socat
