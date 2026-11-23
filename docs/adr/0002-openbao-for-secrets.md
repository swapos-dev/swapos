# ADR-0002: OpenBao for secrets

- Status: accepted
- Date: 2026-11-23

## Context

SwapOS stores AI account credentials, API keys, GitHub tokens and service passwords.
Agents must never see raw secrets, and every read must be auditable. The project is
open source, so the secrets store must be too. HashiCorp Vault moved to the Business
Source License in 2023 and is no longer open source.

## Decision

Use OpenBao (Linux Foundation fork of Vault, MPL-2.0): KV v2 for credentials, the
transit engine for encrypting SwapOS state, short-lived tokens per agent run, audit
device enabled. Back-ups are encrypted with age; config kept in git is encrypted
with SOPS + age.

## Consequences

- Unseal on a single-node appliance needs a design: passphrase at boot first,
  TPM2-sealed key or remote KMS as options (follow-up ADR).
- `swaposd` injects secrets into the one process that needs them and redacts them
  from transcripts, logs and memory writes.
- Adds one service to the image (memory footprint to be measured).
