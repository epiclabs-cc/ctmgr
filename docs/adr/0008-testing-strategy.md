# ADR-0008 — Testing strategy: mocked exec + real-binary integration harness

Date: 2026-12-06
Status: Accepted

## Context

ctmgr's core behavior is remote command execution over SSH, which is slow,
stateful, and awkward to unit-test directly. At the same time, unit tests
with mocks alone would not catch real-world issues in `docker compose`
output parsing, `.env` rewriting, or tar/SCP flows. The brief calls for CI
with lint and tests, and an integration harness is scheduled for M5.

## Decision

- **Unit tests**: the SSH layer sits behind a mockable remote command-runner
  interface. Unit tests inject a fake runner that returns canned stdout,
  stderr, and exit codes. This interface must exist from M1 onward — it is a
  prerequisite, not a later refactor.
- **Integration tests**: run the real ctmgr binary end-to-end in CI against
  a Docker-based harness:
  - an `sshd` container plus a docker-in-docker (DinD) container, together
    standing in for the remote container host;
  - a throwaway SSH keypair generated per test run.
- The harness itself is built in M5 (Hardening & release); until then, unit
  tests with the mock runner carry the test load.

## Consequences

- Business logic (discovery, upgrade sequencing, retention math) is testable
  fast and deterministically without SSH.
- The mockable-runner interface becomes a core architectural seam (also
  useful for ADR-0001's library-first goal and potential Podman support).
- Integration tests are slower and heavier; they run against real `docker
  compose` output, catching parser drift and SSH plumbing issues that mocks
  cannot.
- Per-run throwaway keys keep CI credential handling simple and safe; no
  long-lived test secrets are stored in the repo.
