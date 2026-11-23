# ADR-0003: Alpine-based VM image as the primary distribution

- Status: superseded by ADR-0008
- Date: 2026-11-23

## Context

SwapOS has to see and manage the host's resources (containers, disks, network).
A single container cannot do that without broad host privileges. The project aims
to feel like an operating system: boot it and it is ready.

## Decision

Ship a VM image built from Alpine Linux (OpenRC, containerd/Docker, tailscaled)
with `alpine-make-vm-image` in CI. Outputs: qcow2, raw, VMDK/OVA and cloud images
with cloud-init. Read-only root, state under `/var/lib/swapos`, separate data
volume. Built-in services run as containers managed by `swaposd`.

A bare-metal installer ISO and A/B root updates are backlog.

## Consequences

- Works on any hypervisor or VPS that accepts a custom image.
- OS updates in v1 are a pinned apk snapshot plus reboot; no atomic rollback yet.
- Node.js is present only because the Claude Code CLI needs it, inside the agent
  sandbox, not in the control plane.
