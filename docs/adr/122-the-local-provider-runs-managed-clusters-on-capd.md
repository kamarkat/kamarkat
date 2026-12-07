# ADR-122: The local provider runs managed clusters on CAPD

**Date:** 2026-12-07
**Status:** Accepted (implementation pending)
**Amends:** ADR-046 (the removal of the CAPD provider and its registry entry), ADR-036 §3 (CAPD as the local development provider, superseded by ADR-046)
**Relates to:** ADR-008 (the Crossplane API boundary, and the SpokePool composition contract its check enforces), ADR-111 (hub sizing), ADR-115 (cluster acceptance), ADR-118 (the lakehouse, proven on `kakt local`), ADR-120, ADR-121

## Context

- **`kakt local` runs a hub on one machine, with no managed cluster.** A tenant application, its databases and every spoke-side capability are therefore untested locally. They are verified only on a cloud box.
- **There is no cloud test box.** The persistent RE box was deleted on 2026-12-03, and the platform's acceptance work is now proven on `kakt local` (ADR-118's amendment of 2026-12-04).
- **ADR-046 removed CAPD,** because the earlier model used a Windows Docker engine as the control plane and a Mac as the worker, and never worked. It removed the `capd` registry entry and every composition with it.
- **The local machine is one host with Docker.** It is a Mac mini with 32 GB, of which about 24 GiB is given to Docker. Cluster API's Docker provider creates clusters as containers on that same engine. The hub already runs there in kind.
- **Local differences are provider values.** `kakt local` carries no local code path in the platform's templates (the render-diff test of 2026-12-07).

## Decision

**`kakt local` provisions its managed clusters with Cluster API's Docker provider (CAPD), on the same Docker engine as its hub. CAPD is a local development and acceptance provider only, never a production provider.**

### 1. Registration

- The provider registry maps `docker` to one SpokePool composition under the local provider's manifests. The composition passes the SpokePool composition contract check like every other provider's.
- A Docker ClusterClass defines the managed cluster's shape. Its Kubernetes version and its add-ons are the cloud ClusterClass's, so a managed cluster differs from a cloud one only in infrastructure.
- `docker` is accepted only on a box whose provider is `local`. A cloud box that declares it fails.

### 2. Single host, single engine

- The hub reaches the Docker engine through its socket, mounted only into the CAPD controller.
- Each managed cluster is one control-plane node and the workers its `dev` environment declares, all containers on the same engine.
- **Sizing:** a managed cluster uses its environment's `dev` values, as on cloud. Nothing is sized down by hand. A box that doesn't fit the host fails its capacity check, and is not shrunk to pass.

### 3. Reaching the hub

- Pods on a managed cluster resolve the hub's public names (`*.localtest.me`) and trust the box's CA, through the same CoreDNS rewrite and CA trust the hub uses locally.
- JVM workloads receive a Java truststore delivered the same way, because Java ignores the operating system's CA file settings.
- These are provider values of the managed cluster, and are listed in the render-diff test.

### 4. Images

Every image a managed cluster runs is published for `linux/amd64` and `linux/arm64`, so the same bundle runs on the Mac and on cloud nodes.

### 5. Acceptance

A managed cluster on CAPD is accepted under ADR-115 like any other: registered, reconciled, and passing every cluster check that applies to it. A check that cannot apply to CAPD (cloud load balancers, provider DNS, object-storage policies of a cloud provider) is declared inapplicable by the box's declarations, never skipped.

### Alternatives considered

- **Testing spoke behaviour on the hub cluster.** Rejected: the hub and a managed cluster differ in identity, network and ownership, which is exactly what spoke-side capabilities must be proven against.
- **The hybrid provider (ADR-046).** Rejected for local development: it needs a Hetzner control plane, so it is not local and not free.
- **vcluster or another virtual-cluster runtime.** Rejected: it is not Cluster API, so the SpokePool and cluster lifecycle would not be the production path.

## Ownership

| Resource Class | System of Record | Lifecycle Owner | Reconciler | Consumer | Phase |
|---|---|---|---|---|---|
| `docker` provider registration and SpokePool composition | Git (local provider manifests) | Platform | Crossplane | SpokePool claims on local boxes | Day-1+ |
| Docker ClusterClass | Git (local provider manifests) | Platform | Cluster API | Managed clusters on local boxes | Day-1+ |
| Managed cluster containers | The host's Docker engine | Platform | CAPD | The managed cluster | Day-1+ |
| Name resolution, CA trust and Java truststore | The managed cluster's provider values | Platform | ArgoCD | Pods on the managed cluster | Day-1+ |

## Consequences

### Positive

- Tenant applications and spoke-side capabilities are proven locally on the production cluster lifecycle.
- The lakehouse, tenant databases and per-application authorizers have a place to be accepted without a cloud box.

### Negative

- One host carries the hub and every managed cluster. Its memory bounds what can be proven locally, and some acceptance runs are long.
- CAPD has none of a cloud provider's networking, storage or availability guarantees. Cloud-only behaviour is still proven on cloud.
- The platform maintains a third SpokePool composition.

## Impact

- **ADR-046:** CAPD returns as the local provider's managed-cluster provider. The `docker` registry entry is restored for local boxes only. ADR-046's reasons for removing the old model stand: it was a split-host model, which this is not.
- **ADR-036 §3:** reinstated for `kakt local`, on a single host.
- **`kakt local`:** the Docker socket, the ClusterClass, the SpokePool composition and the provider values in §3.
- **Validation:** the SpokePool contract check covers the `docker` composition, and the cluster checks run against a CAPD managed cluster.

## References

- ADR-008: Federated API Boundary (Crossplane)
- ADR-036: Pluggable Infrastructure Provider Architecture
- ADR-046: Hybrid Provider Cell
- ADR-111: Hub Succession and Reconstruction
- ADR-115: A Cluster Is Accepted, or It Is Not
- ADR-118: A Governed Iceberg Lakehouse: Catalog on the Hub, Data on Each Spoke
- Cluster API Provider Docker: https://cluster-api.sigs.k8s.io/
