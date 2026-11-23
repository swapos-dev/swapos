# ADR-0008: Two image variants — Alpine (default) and Debian

- Status: accepted
- Date: 2026-11-23
- Supersedes: ADR-0003

## Context

ADR-0003 chose a single Alpine VM image. That remains the right default for a small
CPU-only appliance: a small image, an easy read-only root, few packages to attack.
Two needs do not fit it well:

1. **GPU hosts and local models.** ARCHITECTURE §7 plans an optional local model, and
   users with a GPU server will want to run inference next to the agents. NVIDIA's
   driver, CUDA and the NVIDIA Container Toolkit target glibc distributions; on
   Alpine (musl) the driver is hard to install and is not supported by the vendor.
2. **Host-level tools that assume glibc.** Most agent workloads already run in
   containers (ADR-0003, ADR-0006), so this is mostly a sandbox-image question.
   Some operators still expect to install vendor agents, backup tools or
   monitoring on the host, and many of those ship only glibc builds.

Options considered for a second base:

| Option | For | Against |
| --- | --- | --- |
| **Debian 13 (stable)** | glibc; NVIDIA driver and container toolkit packaged; same base as our sandbox images; no snap; images can be rebuilt and redistributed freely | Larger than Alpine; systemd instead of OpenRC |
| Ubuntu LTS | Largest user base; NVIDIA support | Snap in the base system; Canonical's trademark policy limits redistributing modified images under the Ubuntu name |
| Rocky Linux | 10-year support, RHEL-compatible for enterprise users | Heavier and older packages; RPM tooling we do not use elsewhere; little gain over Debian for an appliance |

## Decision

SwapOS ships **two image variants of the same system**. Everything above the base
image (`swaposd`, built-in services as containers, sandboxes, ADR-0004 to ADR-0007)
is identical; only the base layer differs.

| | `swapos-alpine` (default) | `swapos-debian` |
| --- | --- | --- |
| Base | Alpine (current stable) | Debian 13 stable |
| Intended for | CPU-only VMs and VPS, small installs | GPU hosts, local models, glibc host tools |
| Init / services | OpenRC | systemd |
| Image build | `alpine-make-vm-image` / mkimage | `mkosi` (candidate; spike decides between `mkosi` and `debos`) |
| GPU | not supported | NVIDIA driver (non-free) + NVIDIA Container Toolkit; GPUs passed to jobs that request them |
| Updates (v1) | pinned `apk` repository snapshot + reboot | pinned `snapshot.debian.org` date + reboot |

### Kept from ADR-0003 (both variants)

- VM image outputs: qcow2, raw, VMDK/OVA, cloud images with cloud-init.
- Read-only root, state under `/var/lib/swapos`, a separate data volume.
- Built-in services run as containers managed by `swaposd`; containerd/Docker and
  `tailscaled` on the host.
- Same first-boot wizard (`swapos init`).
- Bare-metal installer ISO and A/B root updates stay in the backlog, for both.

### New rules

1. **Agent sandboxes are glibc on both variants.** Job containers use a Debian slim
   based sandbox image whatever the host is. The host variant never decides what
   tools an agent can run.
2. **Service management behind an interface.** `swaposd` talks to the host init
   system through a small backend interface (`openrc`, `systemd`). No other code
   calls `rc-service` or `systemctl` directly.
3. **cgroup v2 on both.** On Debian, systemd owns the cgroup tree: `swaposd` runs as
   a unit with `Delegate=yes` and creates job cgroups (ADR-0006 §2) only inside its
   delegated subtree. On Alpine, `swaposd` mounts and owns the unified hierarchy.
4. **GPU is a job resource.** A job declares `gpu: <count|any>`; the supervisor's
   admission control (ADR-0006 §6) counts GPUs like other host capacity. On the
   Alpine variant such a job is rejected with a clear reason, not queued forever.
5. **Same tests for both.** CI builds both images and boots each in QEMU with the same
   smoke suite (first boot, `swaposd` up, job start/kill, reboot reconciliation).
   Alpine stays tier 1; Debian is tier 2 until it has passed that suite on every
   commit for a release cycle.
6. **Secure Boot.** On the Debian variant the NVIDIA kernel module must be signed
   (DKMS + an enrolled MOK) or Secure Boot disabled; the first-boot wizard detects
   this and tells the operator. No silent fallback.

### Out of scope

- Rocky/RHEL and Ubuntu images. They can be revisited if users ask for them; the
  init backend and the shared smoke suite are what would make a third variant cheap.
- AMD/Intel GPUs: later, behind the same `gpu` job resource.

## Consequences

- Two images to build, test and patch; CI time roughly doubles for image jobs.
- `swaposd` gains an init-system abstraction and must be tested against both
  backends; the job supervisor must respect systemd's cgroup ownership.
- The Debian image is larger (estimate several hundred MB more, mostly NVIDIA
  packages); it is opt-in, so the default stays small.
- Go binaries remain static (`CGO_ENABLED=0`), so one build of `swaposd` runs on both.
- ADR-0003 is superseded; its content lives on as the Alpine column above.
