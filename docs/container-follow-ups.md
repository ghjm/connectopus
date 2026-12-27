# Container follow-ups

Review these draft issues against the working MVP before filing them on GitHub.
Each heading is a proposed issue title. Record any failures seen during the MVP
and drop items that are already covered.

## Networking

### Advertise a default gateway through a host interface

Let an operator opt a `host_interfaces` entry into providing Internet access
for mesh endpoints. Compare routed forwarding with NAT, including return
routes, host privileges and firewall changes. Define how nodes select and
withdraw a gateway. Verify that losing a gateway leaves mesh traffic working.

### Support IPv4 on the mesh

Define addressing, route advertisement and DNS A records for IPv4 and
dual-stack endpoints. Demonstrate an IPv4-only container communicating with
a peer on another node.

### Make mesh DNS injection optional

If applications need their own resolver, allow a container to opt out of the
generated `/etc/resolv.conf` mount. Specify whether Podman or the image supplies
the fallback file. Keep mesh DNS and both search domains as the default.

## Operations

### Recover managed containers after an unclean node exit

Kill Connectopus while a container is running and during creation. Document
which containers, shim processes and namespace references survive. Reconcile
stale resources on startup without disturbing other nodes, unrelated Podman
containers or persistent volumes.

### Stage replacement images before stopping a workload

Evaluate pulling a changed image asynchronously while the old container runs.
Keep shutdown prompt and unrelated reconciliation independent of registry
latency. Test failed pulls and a second config change during a pull.

### Support opt-in automatic image updates

Define when to check mutable tags, when to restart and how to report failed
updates. Preserve explicit manual pulls and digest pins.

### Add workload health checks

Distinguish a running process from a ready service. Consider Podman image
health checks and define how failures interact with restart policies.

### Support service startup dependencies

Define whether a dependent waits for startup or readiness. Handle cycles,
failed dependencies and later restarts without blocking node reconciliation.

### Expose container management in the rewritten web UI

Use the CLI's GraphQL operations for status, logs, image pulls and restarts.
Show the deployed image and failures without exposing secret values.

### Document Podman compatibility and prerequisites

Use deployment experience to establish supported versions and actionable
diagnostics for rootless UID/GID mapping, SELinux, TUN and resource limits.
Keep nodes without containers independent of Podman.

## Configuration and security

### Validate mesh addresses and workload names across the configuration

Detect duplicate addresses and conflicting DNS names across nodes, host
interfaces and containers. Check DNS labels and report both locations for
conflicts. Container names, volume paths and environment sources are checked by the
MVP. Assess conflicts with host interfaces and node services before
expanding these checks.

### Restrict command execution through node-local policy

Evaluate retiring `services.command` or letting a node refuse it independently
of distributed configuration. Define what happens to existing services when
policy changes.

### Design distributed secrets

Define who can provision, read, rotate and revoke secrets. Preserve local
`podman-secret` environment references. Keep plaintext out of distributed
configuration, logs and management responses.

### Support administrator-approved host bind mounts

Determine whether workloads need files outside named volumes. Define local
authorization, read-only access, path confinement and SELinux behavior before
allowing distributed configuration to select host files.

### Handle complex volume ownership requirements

Collect examples where initial directory permissions and explicit UID/GID
are insufficient. Evaluate multi-user images and ownership changes on upgrade
without recursively rewriting existing application data by default.

## Deployment and portability

### Build images from source

Evaluate where builds run, how build inputs are authorized and how the
resulting image digest reaches the target node.

### Schedule and migrate workloads between nodes

Define placement, address and DNS changes, and how to prevent duplicate
instances during a move. Separate stateless migration from storage transfer.

### Replicate or migrate persistent volumes

Define consistency, ownership mapping, recovery and cutover for named volumes
when moving between hosts. Verify recovery with a stateful application.

### Evaluate additional container runtimes

Compare alternatives such as gVisor against the Podman implementation using
the same requirements for rootless execution, native mesh networking, DNS,
persistence and lifecycle management.

### Evaluate confidential execution with Intel TDX or AMD SEV-SNP

Consider placing a whole Connectopus node inside a confidential VM. Compare
that with per-workload isolation before choosing the trust boundary. Identify
which components hold mesh keys, terminate traffic and require attestation.
