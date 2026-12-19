# ADR-052: Sandbox Compute and S3-Backed Workspaces

*Originally "Elastic Burst Capacity for Tenant Workloads". Renamed 2026-09-25:
burst capacity is one of several things decided here, and the workspace design —
the largest part — was invisible in the old title.*

**Date:** 2026-08-23
**Status:** Accepted (amended 2026-08-31, 2026-09-02, 2026-09-06, 2026-09-06b,
2026-09-07, 2026-09-25, 2026-10-12, 2026-12-14). §§16–19 are
normative contracts — durable work, control-plane availability, workspace
durability, tenant isolation — not aspirational sections. **§19 is
conditionally satisfied and is the one open approval gate.** It carries four
live gaps, each stated with its evidence rather than implied: effective
sandbox egress is any host on 443 (§19.2, replacement control specified in
§19.3 but not built); the existing policy check passes over that open boundary
and so must not be read as verification (§19.5); sandbox pods automount a
ServiceAccount token and the workload container still holds `DATABASE_URL`
(`WAYPOINT_INTERNAL_TOKEN` moved to agent-vault on 2026-10-16), so the
single-channel credential contract is not yet in force (§19.6); and credentials are stored as plaintext literals in the
`EphemeralJob` CR (§19.6). No tenant-facing confidentiality claim may be made
until these close. §20 records the CAPI/Kubernetes version floor these
contracts assume, the requirement that deployed artifacts pin exact versions
rather than prose, and the two re-measurement obligations the upgrade carries.
**Relates to:** ADR-005 (unified abstraction layers in Crossplane), ADR-011 (declarative over imperative), ADR-012 (billing/metering), ADR-014 (platform-owned stateful infrastructure), ADR-033 (fleet scale targets), ADR-034 (control-plane failure domains), ADR-036 (pluggable provider architecture), ADR-039 (ownership model), ADR-041 (controller responsibility matrix), ADR-043 (control plane authority), ADR-046 (placement classes, burst worker pool), ADR-047 (fleet tenant deployment contract), `crossplane-capi-ownership-pattern`

*Amended by: ADR-098 (Metering Sources over Spoke Egress and Records in Lago) — the
metering sentence under Ownership and the Burst Compute Usage row's System of
Record (OpenMeter → Lago events, the usage record) are replaced; both body
edits are applied with this ADR.*

---

> **Amendment 2026-09-02b — Ephemeral compute is two mechanisms, not one.**
> §0's premise that a burst node is an ordinary node of the spoke does not hold
> on a HYBRID spoke: Cilium needs a tailnet InternalIP to reach home-lab nodes
> and the hcloud CCM needs the private one, and a node publishes only one. Five
> bootstrap versions were attempted; §13 records each and why it failed. The
> decision splits by what a workload needs rather than by what is available — a
> render needs nothing inbound and runs on a VM outside the cluster, a sandbox is
> connected to and must be a pod. Pure-Hetzner spokes are unaffected and keep
> burst capacity for both. §10's capacity rule is scoped rather than withdrawn.

---

> **Amendment 2026-09-02 — Authorship replaces admission; the count gets an owner.**
> Two gaps, both found by running the path end to end. Neither changes the four
> layers. §8 is withdrawn and rewritten: placing a sandbox by admission policy is
> a weaker guarantee than authoring its pod, and on the dev spoke the policy was
> absent from the catalog entirely, so every sandbox ran unplaced on home-lab
> capacity — the outcome this ADR exists to prevent. `EphemeralJob` now carries a
> lifecycle discriminator and the operator authors the pod for both shapes.
> Separately, the component §3 and the Ownership table name as owner of Burst
> Node Count — cluster-autoscaler — had never been deployed. The burst
> MachineDeployment is rendered with autoscaler bounds and deliberately no
> replicas field, so with nothing filling that role the pool sat at zero
> permanently and every burst pod pended against capacity that could not arrive.
> An ADR naming an owner does not create one.

---

> **Amendment 2026-08-31 — Cold-start budget and sandbox provisioning visibility.**
> Two gaps, both on the interactive-sandbox path, neither of which changes the
> decision. The four layers stand and no consumer gains an infrastructure
> permission. What is added is a *stated*
> cold-start budget (§11) — this ADR names node-join latency as a cost but never
> as a number, and the first consumer to reach burst capacity holds a
> 120-second readiness deadline that a node join cannot meet — and a
> provisioning-visibility contract for `Sandbox` (§12), which §7 grants
> `EphemeralJob` and §8 withholds from the workload where a human is actually
> waiting.

> **Amendment 2026-08-31 (2) — Placement authorship, and why the job path stays
> a controller.**
> Two clarifications to the Decision, neither changing it.
>
> **Placement is supplied by whichever component authors the pod (§4).** The job
> controller authors the `batch/v1` Job and therefore writes `nodeSelector`, the
> burst toleration and `priorityClassName` into it directly. Kyverno mutation is
> scoped to `Sandbox`, the one pod the platform does not author because its CRD
> is vendored (constraint 1). An arrangement in which the controller marks the
> Job for classification and admission policy then adds placement to that same
> object is rejected: it holds the weaker guarantee while the platform has
> already paid for the stronger one.
>
> **`EphemeralJob` is deliberately not an XRD and composition (§7).** ADR-005
> would normally place a tenant-facing abstraction there, and it was considered.
> It does not hold for this resource class: submission rate follows a fleet's
> concurrent users, so job objects are numerous and short-lived, while
> Crossplane's costs are proportional to object lifetime. The exception is
> recorded in §Impact and does not generalise.
>
> A consequence of that volume is stated in §Consequences and is not resolved
> here: at the expected rate, admission rejection under the §5 quota is the
> common case rather than an error path, and this ADR provides no queue.

---

## Context

Spoke worker capacity is a platform asset with a hard ceiling. Under ADR-046 the
default worker pool is home-lab hardware and the cloud `MachineDeployment` sits
at `replicas: 0` as an escape hatch. Every node added to serve a tenant workload
becomes capacity the platform must own, size, patch and pay for permanently — to
serve demand that is bursty, tenant-driven and unpredictable.

Two workload shapes drive that demand and neither belongs in a fixed pool:

| Shape | Consumer API | Profile |
|---|---|---|
| Batch execution | ephemeral job | Fire-and-forget, minutes, high resource envelope |
| Interactive sandbox | `agents.x-k8s.io/Sandbox` | Session-scoped, idle-terminated, reachable in-cluster, tenant-supplied image |

The platform needs both to run on capacity that appears when work exists and
disappears when it does not, while the cluster keeps serving control-plane and
infrastructure workloads on capacity the platform sizes for itself.

Four existing constraints bound the answer:

1. **The `Sandbox` CRD is vendored upstream and must not be forked** (ADR-019:
   OSS consumed unmodified). Its schema is `podTemplate`-shaped and already
   carries `nodeSelector`, `tolerations` and `runtimeClassName`.
2. **Sandboxes are reached over the cluster network** at
   `http://<service>.<namespace>.svc.cluster.local:<port>`, and their egress is
   policed by a platform-owned `CiliumClusterwideNetworkPolicy`. Compute that
   cannot be reached this way, or policed this way, cannot serve them.
3. **Crossplane composes only Managed Resources.** Per
   `crossplane-capi-ownership-pattern` and ADR-005, CAPI and core Kubernetes
   objects must be wrapped in `provider-kubernetes` `Object` resources.
4. **Infrastructure authority is Crossplane** (ADR-043), and CAPI/CAPH is the
   platform's established mechanism for cloud machines. A controller that calls
   a cloud provider API directly is a second infrastructure provisioner — the
   responsibility creep ADR-041 exists to prevent.

---

## Decision

The abstraction, end to end. Each boundary below is a place where a decision
stops being the fleet's and becomes the platform's, and nothing crosses back:

```text
  FLEET                    │ PLATFORM
  ─────────────────────────┼──────────────────────────────────────────────────
                           │
  EphemeralJob             │   ephemeral-job-operator          §7, §8
    image, command         │     authors the Pod
    capacity (envelope)    │     writes nodeSelector,          §4
    mode: Job | Service    │       tolerations, priorityClass
    timeout / idle         │     never provisions a node
                           │            │
  ── declares what ────────┼────────────┼── decides where ────────────────────
                           │            ▼
                           │   scheduler: any node that fits?
                           │            │
                           │     ┌──────┴───────┐
                           │   yes              no
                           │     │               │
                           │     ▼               │  the ONLY path that
                           │  runs on an         │  costs a new node      §3
                           │  existing node      │
                           │  — no node made     ▼
                           │            Pod: unschedulable
                           │                     │
                           │                     │ demand, not a loop    §3
                           │                     ▼
                           │            cluster-autoscaler
                           │              reads MachineDeployment bounds
                           │              min 0 .. max N                 §2
                           │                     │
  ── asks for capacity ────┼─────────────────────┼── owns the count ──────────
                           │                     ▼
                           │            MachineDeployment.replicas
                           │                     │
                           │                     ▼
                           │            CAPI + provider → burst node     §0
                           │              joins the spoke
                           │                     │
                           │                     ▼
                           │            Pod scheduled, bounded by        §5
                           │              ResourceQuota
                           │                     │
  ◄── terminal result ─────┼─────────────────────┘
      (callback)           │
```

Four objects, four owners, one direction. A fleet expresses demand and never a
node property; the autoscaler owns the count and never the placement; the
operator owns the pod and never the infrastructure. §11 keeps the two clocks —
waiting for a node, and running — separate, so neither is charged for the other.


**Home-lab capacity is reserved for platform infrastructure and fleet
control-plane services. Tenant execution runs on elastic cloud nodes,
provisioned through the platform's existing CAPI/CAPH path and scaled by
unschedulable demand.**

The only new component is the ephemeral job reconciliation logic. No new
infrastructure controller is introduced.

### 0. Invariant: burst nodes join the spoke, they do not form a cluster

Burst nodes are members of **the same spoke cluster** that already runs the
fleet's workloads. They are the ADR-046 burst `MachineDeployment` for that spoke,
scaled off zero — not a separate cluster, not a separate control plane, not an
external execution target.

The distinction this ADR draws is **placement, not membership**: a workload moves
from a home-lab node to a cloud node within one cluster, distinguished only by
the `workload-location` label (ADR-046 §11 placement classes).

```
            ONE spoke cluster — one control plane, one CNI, one DNS, one quota
 ┌────────────────────────────────────────────────────────────────────────────────┐
 │                                                                                │
 │   workload-location: home                     workload-location: hetzner       │
 │   ┌──────────────────────────────┐            ┌──────────────────────────────┐ │
 │   │  home-lab nodes — FIXED      │            │  burst nodes — ELASTIC       │ │
 │   │  (capacity you already own)  │            │  MachineDeployment 0 ──► N   │ │
 │   │                              │            │  (ADR-046 burst pool)        │ │
 │   │  · platform infrastructure   │            │                              │ │
 │   │  · platform controllers      │            │  · Sandbox pods              │ │
 │   │  · fleet control plane:      │            │  · EphemeralJob pods         │ │
 │   │      API, BFF, frontend,     │            │  · renders, inference,       │ │
 │   │      coordinating workers    │            │    fine-tuning, batch        │ │
 │   │                              │            │                              │ │
 │   │  envelope set by PLATFORM    │            │  envelope set by TENANT      │ │
 │   └──────────────────────────────┘            └──────────────────────────────┘ │
 │                  ▲                                           ▲                 │
 │                  │                                           │                 │
 │                  └───────────────── same cluster ────────────┘                 │
 │                    ClusterIP resolves · cluster DNS answers                    │
 │                    CiliumClusterwideNetworkPolicy enforces                     │
 │                    kubectl logs streams · events, CSI, quota apply             │
 └────────────────────────────────────────────────────────────────────────────────┘

   NOT a second cluster · NOT a second control plane · NOT an external executor.
   A burst node is an ordinary node of this spoke that happens to be disposable.
```

```
EphemeralJob → Job → unschedulable Pod → autoscaler → CAPI/CAPH → Hetzner → scheduler → Pod
```

Everything else in this decision depends on that invariant. Constraint 2 is
satisfied — `ClusterIP` Services resolve, cluster DNS answers, the platform
`CiliumClusterwideNetworkPolicy` enforces, `kubectl logs` streams — because the
burst node is in the *same* cluster as the consumer, not merely because it is in
*a* cluster. A design that placed burst nodes in a second cluster would
reintroduce every problem §Alternatives rejects, with a cross-cluster hop added.

Consequently: no burst node ever carries a control-plane role, and the burst pool
scales only within one spoke. A cell that needs more burst capacity than one
spoke's pool allows raises `maxNodes`; it does not gain a second cluster.

### 1. Four layers, four questions

Each layer answers exactly one question and owns nothing the layer below owns:

```
EphemeralJob / Sandbox
        │  "this workload must run on cloud capacity"
        ▼
EphemeralJob controller (jobs)  ·  Kyverno mutation (Sandbox only)
        │  emits a Pod already carrying burst placement
        ▼
Scheduler + cluster-autoscaler
        │  "I need N more nodes"
        ▼
BurstCapacity XR → provider-kubernetes Object → burst MachineDeployment
        │  "those N nodes should exist, within the declared envelope"
        ▼
CAPI / CAPH
        │
        ▼
Hetzner nodes  (workload-location: hetzner)
        │
        ▼
Normal Kubernetes scheduling → workload Pod
```

**This layer expresses capacity intent; it never expresses capacity quantity.**
Neither the controller nor the mutation creates, patches or computes `replicas`,
and neither owns the `BurstCapacity` XR. The relationship to that XR is a
*dependency* — the job requires capacity the XR governs — not ownership. If every job scaled
infrastructure independently, N jobs would produce N uncoordinated scaling
decisions; deciding how many nodes serve a set of pending pods is the
autoscaler's single responsibility.

### 2. `BurstCapacity` XR — the envelope, not the count

`BurstCapacity` is a **platform-owned, per-cell, Git-declared** composite
resource. It is reconciled by ArgoCD → Crossplane → `provider-kubernetes`
`Object` → the burst `MachineDeployment` that ADR-046 already defines at
`replicas: 0`. One XR per cell per size class; never one per job.

```yaml
apiVersion: compute.nutgraf.in/v1alpha1
kind: BurstCapacity
metadata:
  name: burst-standard
spec:
  cellId: <cell>
  placementClass: hetzner        # ADR-046 placement class
  machineType: <provider size class>
  minNodes: 0                    # >0 keeps warm capacity (§6)
  maxNodes: 8                    # the cell's burst spend ceiling
  scaleDownUnneededAfter: 10m
```

The XR composes the `MachineDeployment` and the autoscaler bounds annotations
(`cluster.x-k8s.io/cluster-api-autoscaler-node-group-{min,max}-size`) that
derive from `minNodes`/`maxNodes`. **`maxNodes` is the cell's cloud spend
ceiling**, declared in Git, reviewed like any other infrastructure change, and
enforced by a component that cannot exceed it.

Crossplane owns whether the pool exists and what shape it has. It does not own
how many nodes are running right now.

### 3. Scaling is unschedulable demand, not a control loop we write

**A node is created only when no existing node will do, and that is a cost
decision.** Recorded here because the mechanism below is what delivers it and
nothing said so.

A burst pod is schedulable on an ORDINARY worker. Its selector names
`workload-location` and the worker role; the burst taint is keyed on workload CLASS,
not location, and ordinary workers are deliberately left untainted — tainting them by
location would make every workload on a single-provider spoke unschedulable (§4). The
toleration therefore ADDS tainted burst nodes to the set of places the pod may run. It
does not restrict the pod to them.

So the scheduler uses capacity that already exists and is already paid for, and a node
is created only once it has tried every existing node and found room on none. That is
what "unschedulable" means, and it is the only input the autoscaler acts on.

**Every new node costs by the hour**, which makes this ordering a commercial property
of the design rather than an implementation detail: a design in which burst work could
only run on burst nodes would provision a machine for work an idle worker could have
absorbed, and would do it every time. What prevents that is the selector and the taint
being keyed on different things — and that is easy to undo by accident. Tainting
ordinary workers, or narrowing the burst selector to the burst label, each silently
converts this into pay-per-job with no error anywhere.

The operator never requests capacity. It authors the pod and then OBSERVES: a pod that
reaches `PodScheduled` is reported as scheduled, whatever node took it, and no node
group is consulted. Capacity is assessed only once a pod is unschedulable.

`cluster-autoscaler` with `--cloud-provider=clusterapi` scales the burst
`MachineDeployment` from unschedulable pods, within the annotated bounds. It is
deployed **one instance per spoke, running on the hub**, using the
CAPI-generated spoke kubeconfig the hub already holds: the `MachineDeployment`
it scales lives on the hub, so this placement keeps the management credential on
the management cluster and adds no cross-cluster credential to a
tenant-serving spoke.

Scaling is therefore hub-dependent. Per ADR-034 this is a degradation, not an
outage: during a hub outage running workloads continue and the existing burst
pool keeps serving; only *new* capacity is unavailable. The dependency is
inherent to the `MachineDeployment` living on the hub and is not introduced by
this placement.

The platform writes no scaling logic. Node group discovery, scale-down,
draining, PodDisruptionBudget awareness, unready-node handling and expander
policy are all inherited.

### 4. Placement is platform-supplied, never fleet-declared

Placement is set by whichever component authors the pod, and the platform authors
it on both paths — but by different means, because it authors the two pods to a
different degree.

**Jobs: authored.** The platform writes the entire `batch/v1` Job (§7), so
`nodeSelector`, the burst toleration and `priorityClassName` are written into it
directly. The fleet's `EphemeralJob` has no field in which to express placement,
so on this path there is nothing to mutate and nothing to reject.

**Sandboxes: mutated.** The `Sandbox` CRD is vendored (constraint 1) and the
upstream controller authors the pod from `spec.podTemplate`, so the platform
cannot compose it. Here a platform-owned Kyverno mutating policy adds, to pods
matching the platform-owned `agents.x-k8s.io/sandbox` selector, in namespaces
whose fleet has the capability enabled:

- `nodeSelector: workload-location: <placementClass>`
- the matching toleration for the burst pool taint
- the platform `PriorityClass` for burst work (§5)

A companion validating policy rejects fleet-authored burst tolerations and
`priorityClassName` values on that path. This preserves ADR-047: a fleet can
neither place itself onto burst capacity it was not granted, nor escape burst
placement to consume home-lab nodes.

The two mechanisms are not equally strong, and the difference is worth stating.
Mutation is a guarantee that holds because a policy matches correctly and a
companion policy rejects correctly. Authorship is a guarantee that holds because
the fleet-facing resource has no field to carry the value. **Unrepresentable is
a stronger property than rejected** — it survives a policy being disabled,
mis-scoped, or lost in a refactor.

The test is therefore not which component supplies placement in the abstract,
but whether the platform authors the pod. Where it does, it writes placement and
no mutation is required. Where an unmodifiable upstream CRD means it does not,
mutation is correct and the validating policy carries the guarantee. A design in
which the platform authors the pod and *then* has a second component add
placement to it satisfies neither test: it holds the weaker guarantee while
paying for the stronger one.

### 5. Per-fleet bounds are native Kubernetes, not a new admission path

Burst pods carry a platform-owned `PriorityClass` (`burst-tenant`) with a value
below every platform workload, so burst work can never preempt infrastructure.

Per-fleet burst capacity is then a `ResourceQuota` with a
`scopeSelector` on that priority class:

```yaml
spec:
  hard: { requests.cpu: "16", requests.memory: 32Gi, pods: "8" }
  scopeSelector:
    matchExpressions:
      - operator: In
        scopeName: PriorityClass
        values: ["burst-tenant"]
```

This bounds a fleet's burst footprint without bounding its in-cluster
footprint, is enforced by the API server, and requires no custom webhook. It
composes with `maxNodes` (§2): the XR caps the cell, the quota caps the fleet.

Two bounds, two authors, two enforcement points — neither raisable by a fleet:

```
   PLATFORM Git                                FLEET REGISTRY (ADR-047 Tier 2)
   BurstCapacity.maxNodes: 8                   fleet declares a burst request,
        │                                      platform AUTHORS the object
        │                                           │
        │  caps the CELL's spend                    │  caps the FLEET's share
        ▼                                           ▼
 ┌───────────────────────────────┐       ┌────────────────────────────────────┐
 │ node-group-max-size           │       │ ResourceQuota                      │
 │   annotation on the burst     │       │   scopeSelector: PriorityClass     │
 │   MachineDeployment           │       │     In [burst-tenant]              │
 │                               │       │   hard: cpu / memory / pods        │
 │ enforced by the autoscaler    │       │ enforced by the API server         │
 └───────────────────────────────┘       └────────────────────────────────────┘
        │                                           │
        └──────────────────┬────────────────────────┘
                           ▼
              a fleet cannot exceed EITHER bound:
              quota rejects the pod before it is ever pending,
              maxNodes refuses the node even if the pod is pending
```

The `burst-tenant` PriorityClass sits below every platform workload, so burst
work can never preempt infrastructure — the quota scope and the preemption order
come from the same object.
The quota is platform-rendered from `fleet-registry` values at ADR-047 Tier 2 —
a fleet declares its request, the platform authors the object.

### 6. Warm capacity and scale-down are settings, not features

`minNodes > 0` keeps that many nodes permanently available, so the first burst
workload of the day does not pay node-join latency. This is the warm pool,
expressed natively; the platform writes no pre-warming code.

`scaleDownUnneededAfter` governs reclamation. One consequence must be stated
plainly: **an idle interactive sandbox pins its node for as long as its own
idle timeout allows**, so burst cost tracks sandbox idle timeout rather than
sandbox usage. Sandbox `shutdownTime`/`shutdownPolicy` and
`scaleDownUnneededAfter` must be tuned together, and the sandbox idle timeout is
the dominant cost lever.

### 7. `EphemeralJob` owns the job state machine and nothing else

`compute.nutgraf.in/v1alpha1 EphemeralJob` is a fleet-authored, namespaced
resource. Its controller materialises a `batch/v1` Job and owns exactly one
thing: the job lifecycle.

```
Pending → Provisioning → Running → Succeeded | Failed | TimedOut → Cleanup
```

`Provisioning` is the interval in which the pod is unschedulable and capacity is
being created. The controller surfaces *why* — unschedulable, scaling, node
joining, image pulling — by projecting pod events and node conditions into
`status`, so a submitter sees infrastructure progress without holding
infrastructure permissions.

Beyond the state machine the CRD adds what a bare `batch/v1` Job lacks: a
single-use completion token, an input/output object contract, a terminal result
the submitter can await, and TTL cleanup. It provisions nothing.

**Why a controller and not a composition** (Amendment 2). A tenant-facing
abstraction on this platform is normally an XRD and a composition, and ADR-005
would point that way. It does not hold here, because job objects are not
infrastructure. Submission rate scales with the number of concurrent users of a
fleet's product rather than with how often infrastructure changes, so the
population is large, short-lived and continuously turning over. Crossplane
reconciles a composite and its managed resources for as long as they exist,
polls their observed state, and holds finalizers on both — costs proportional to
object lifetime, which is the correct trade for a database and the wrong one for
a workload measured in seconds. Deletion is where this concentrates: TTL cleanup
is the most frequently executed path in the system, and it is the path on which
finalizer-bound objects accumulate. A controller reconciles on watch rather than
on a timer and adds one object per request rather than three.

**Placement is written by the controller, not stamped for another component**
(Amendment 2). Because the controller authors the Job, it supplies the §4
placement fields directly. An arrangement in which the controller marks the Job
with a burst classification and admission policy then adds placement to the same
object is rejected: it holds the weaker guarantee — placement present only while
a policy is loaded and correctly scoped — while the platform has already paid
for the stronger one by authoring the object. The validating policy remains, as
defence in depth rather than as the mechanism.

This does not reopen the ADR-041 boundary. The controller writes placement into
a workload it owns; it does not author placement *policy*, and it holds no
authority over nodes, machine templates or replica counts.

### 8. One authored pod, two lifecycles (Amendment 2026-09-02)

This section previously read "`Sandbox` is unmodified": the upstream controller
created the pod, Kyverno placed it, the autoscaler provided the node. That is
withdrawn. It rested on admission being a sufficient insertion point for
placement, and it is not.

A mutating policy places a pod only while it is loaded, enabled and correctly
scoped. When it is not, the pod is admitted anyway — unplaced, on whatever node
has room, with nothing in error. On the dev spoke the policy was absent from the
catalog entirely and every sandbox ran on home-lab capacity, which is the outcome
this ADR exists to prevent. §4 already states that authorship is the stronger
property; §8 was the one place the platform did not hold it.

`EphemeralJob` therefore carries a lifecycle discriminator, and the operator
authors the pod in both cases:

```
mode: Job      Pending → Provisioning → Running → Succeeded | Failed | TimedOut
               bounded by its own exit; reaped by TTL after a terminal phase

mode: Service  Pending → Provisioning → Running → Succeeded
               no completion to wait for; reaped by an idle clock
```

`Service` adds a Pod rather than a `batch/v1` Job, because `batch/v1` exists to
drive something to completion and an interactive sandbox has none; a Service in
front of it, owned by the same request, gives the stable in-cluster address.

The idle clock is required in `Service` mode, not defaulted. A long-lived
workload with no idle bound never terminates, and a bound guessed on a session's
behalf is how burst capacity leaks. It is refreshed through the status
subresource, so a client saying "still in use" cannot also rewrite the request's
image, capacity or placement class.

Because a burst node is an ordinary node of the same spoke cluster (§0),
everything constraint 2 requires keeps working unchanged: `ClusterIP` Services,
cluster DNS, the platform `CiliumClusterwideNetworkPolicy` egress allowlist,
`kubectl logs`, events, CSI and quota. The sandbox client's
`http://<svc>.<ns>.svc.cluster.local:<port>` address is unaffected by placement.

The vendored `Sandbox` CRD is no longer the provisioning path. Constraint 1 — do
not fork upstream — is satisfied more completely than before: the platform does
not modify the upstream controller, it stops depending on it for placement.

The validating policy that rejects fleet-supplied placement remains, and the
mutating policy is now redundant on this path. Defence in depth, not the
mechanism.

### 9. Isolation, and the one workload class that needs more

Burst workloads are isolated at the pod boundary — the same boundary they have
today, relocated to cloud nodes. This is not a regression.

Workloads requiring host-level privilege (nested containers, a container
runtime socket) are the exception: as pods they would need privileged
`securityContext`, which is worse on a shared node than on a disposable
machine. The remedy is **node dedication, not a second execution mechanism**: a
separate placement class whose `BurstCapacity` provisions a dedicated tainted
pool sized so one pod occupies one node. Machine-level isolation, same four
layers, no new component.

### 10. Capacity rule

> **May consume home-lab nodes:** platform infrastructure and controllers, and
> fleet control-plane services whose resource envelope is set by the platform —
> API, BFF, frontend, coordinating workers.
>
> **Must burst:** any workload whose resource envelope is set by tenant demand —
> sandboxes, batch jobs, renders, inference, fine-tuning.

Fleet quota (ADR-047) bounds the first. `BurstCapacity.maxNodes` and the
priority-scoped `ResourceQuota` bound the second.

### 11. Cold start is a budget, not an acknowledgement (Amendment 2026-08-31)

§Consequences records that "cold-start latency is a node join, materially slower
than starting a pod on existing capacity." That is true and it is not actionable.
It names no number, and it says nothing about what the latency demands of the
consumers this ADR moves onto burst capacity — which is where the cost is
actually paid.

The first such consumer already contradicts it. `@waypoint/sandbox-k8s` — the
library that creates every `Sandbox` CR under §8 — holds `POLL_TIMEOUT_MS` and
`HTTP_READY_TIMEOUT_MS` at 120 seconds. A cold burst start is the serial sum of
the autoscaler's scan interval, the CAPI/CAPH machine create, Hetzner
provisioning and boot, kubeadm join, CNI readiness, image pull and container
start. Two minutes does not cover it, and no tuning of the consumer's polling
interval changes that.

**The resulting failure is not a clean timeout.** In-cluster, the readiness wait
polls the `ClusterIP` URL and never reads pod phase, so an unschedulable pod and
a crashed sandbox are the same observation — connection refused until the
deadline — and the error distinguishes neither. Worse, the registry row is
written only *after* readiness succeeds, so a timeout leaves a `Sandbox` CR with
no registry entry. The next message finds no active mapping, takes the recreate
branch, and deletes the deterministically-named CR — destroying the pending pod
whose node was still being provisioned. The autoscaler observes the pending pod
disappear and may reverse the scale-up it had already triggered; a new pod with
the same name appears moments later and the cycle repeats. The system does not
converge, it thrashes, and it pays for node joins that never serve a request.

This is a contract gap, not a bug in one consumer. Any consumer written against
existing capacity carries a deadline calibrated to pod start, and this ADR moves
such consumers onto capacity measured in machine start without telling them.
Therefore:

1. **Every placement class MUST declare a cold-start budget** — p50 and p95
   seconds from unschedulable pod to `Running` — as a measured, documented
   property of the `BurstCapacity` XR. This ADR deliberately declines to name a
   number: it depends on machine type, image size and registry locality, and an
   invented default would be adopted as though it had been measured.

2. **No consumer may hold a readiness deadline shorter than the p95 budget of
   the placement class it targets.** A consumer that cannot wait that long has
   not been made burst-ready by relabelling its pods; the remedy is `minNodes > 0`
   (§6), which is what warm capacity exists for.

3. **A consumer MUST NOT delete a workload object solely because a readiness
   deadline expired.** To the autoscaler, deletion during provisioning is
   indistinguishable from deletion of a healthy workload, and is the thrash
   described above. Provisioning-timeout and provisioning-failure are different
   terminal conditions and must be distinguished before any cleanup runs.

4. **Where an interactive path cannot tolerate the budget, warm capacity is a
   required cost, not a tuning preference.** `minNodes > 0` is the only setting
   under which cold start does not apply, and §6's trade — money for latency —
   is then already decided by the workload, not open to the operator.

The migration consequence is explicit: **a fleet is not burst-ready when its
pods carry burst placement. It is burst-ready when its timeouts and its
failure handling match the budget of the class it was placed in.**

### 12. `Sandbox` provisioning visibility (Amendment 2026-08-31)

§7 gives `EphemeralJob` a `Provisioning` state that surfaces *why* —
unschedulable, scaling, node joining, image pulling — "so a submitter sees
infrastructure progress without holding infrastructure permissions." §8 says
`Sandbox` is unmodified. Both are right, and together they left the asymmetry
backwards: batch work, where no human is waiting, got the progress signal;
the interactive session, where a human is waiting, got none.

The asymmetry is not in the CRD and the remedy must not be. Constraint 1 stands
— `Sandbox` is vendored and is not forked — and nothing here amends it. The gap
is that this ADR never said where a sandbox consumer is *permitted* to read
provisioning state from, so the only obvious answers are the ones ADR-047
forbids it: `Node` conditions, the `MachineDeployment`, the autoscaler's own
status, all cluster-scoped and all outside a Tier-2 namespaced grant.

**Burst placement MUST be observable from namespaced objects alone.** The
pending Pod's `PodScheduled` condition carries `reason: Unschedulable` and its
message, and `cluster-autoscaler` writes its `TriggeredScaleUp` /
`NotTriggerScaleUp` events onto that same Pod — in the tenant's own namespace.
Between them, "waiting on capacity" is already distinguishable from "failed to
start" without reading a single cluster-scoped object. That this signal exists
where a fleet may read it is now a **requirement on the platform**, not an
incidental property of the components chosen: any future change to the scaling
component must preserve a namespaced provisioning signal on the pending Pod.

Two obligations follow.

**On the platform:** the burst placement path must not require a fleet consumer
to read `Nodes`, `MachineDeployments`, or autoscaler state to learn that its pod
is waiting for capacity. The ADR-047 Tier-2 grant for a sandbox-consuming fleet
must therefore include `pods` and `events` read in its own namespace — which the
existing example grant, scoped to `agents.x-k8s.io/sandboxes` verbs alone, does
not cover.

**On the consumer:** a wait on a burst-placed pod MUST read that signal before
concluding failure, and MUST distinguish three outcomes that are not the same
condition and must not share a code path:

| Observation | Meaning | Correct response |
|---|---|---|
| Create rejected at admission | Fleet's priority-scoped `ResourceQuota` (§5) is full | Terminal. Do not retry, do not create. Surface the quota. |
| Pod exists, `PodScheduled=false`, scale-up event present | Capacity is being provisioned | Wait, up to the §11 p95 budget. Report progress. |
| Pod exists, `PodScheduled=false`, `NotTriggerScaleUp` | `maxNodes` reached, or no node group fits | Terminal for now. Surface the cell ceiling; do not delete and recreate. |

The first case is easy to mistake for the second and is the opposite of it: a
quota rejection means the pod was never created, so a consumer that treats it as
"still pending" waits out its full budget before reporting a condition that was
knowable at the create call.

This adds no component. It states where the signal lives, that the platform must
keep it there, and that a consumer must read it — which is what §7 already
promised the batch path and §8 left unsaid for the interactive one.

**Scope.** The two paths reach the same guarantee by different routes. On the
**job path** the controller already holds the projection responsibility §7
assigns it, so a fleet reads its own `EphemeralJob` status and needs no access
to the Pod at all. On the **`Sandbox` path** no such component exists — the
upstream controller projects nothing about capacity — so the consumer reads the
Pod and its Events directly, and the namespaced-signal requirement above is what
makes that possible without a cluster-scoped grant. Both learn that they are
waiting on capacity rather than broken, which is the guarantee; only the route
differs, and only the `Sandbox` path constrains the platform's choice of scaling
component.

---

### 13. Ephemeral compute per environment (Amendment 2026-09-02)

§0 assumes a burst node is an ordinary node of the spoke. On a **hybrid** spoke
that assumption does not hold, and the reason is structural rather than a defect
to be fixed: two components require different values in the same field.

- Cilium derives the VXLAN tunnel endpoint from the node's `InternalIP`, so
  reaching home-lab nodes requires a **tailnet** address (ADR-046 invariant 6).
- The hcloud CCM validates `provided-node-ip` against the addresses the Hetzner
  API reports, so initialising the node requires the **private** address.

A node cannot publish both. Five bootstrap versions were attempted and each
failed in a way worth recording, because each looked like the previous one had
been fixed:

| version | change | outcome |
|---|---|---|
| v1 | no node-ip mechanism | joins, CCM-initialised, **unreachable** from home-lab nodes |
| v2 | force tailnet node-ip at join | reachable, but CCM refuses the node; `uninitialized` taint never clears, nothing schedules |
| v3 | register privately, wait for the taint, then switch | joins **and** initialises — the only version to do both — but the address never switches |
| v4 | port the hub CP's script, incl. self-assigned `--provider-id` from the metadata service | node never joins at all |
| v5 | drop the pre-join kubelet restart from v4 | node still never joins |

v3 is the high-water mark and the evidence that sequencing is achievable. v4/v5
regressed node join for a cause not identified from the API; the remaining
signal is on the server (`/var/log/cloud-init-answer.log`), and the preflight
now asserts each of these four properties separately so a future attempt fails
at the check rather than on a spoke.

**Decision, by environment.** Ephemeral compute is not one mechanism. It is two,
selected by what the workload needs rather than by what is available:

| | dev (hybrid) | staging / production (pure Hetzner) |
|---|---|---|
| **render** — S3 in, callback out, nothing inbound | `ephemeral-vm-provisioner`: a Hetzner VM outside the cluster | `EphemeralJob` on burst capacity |
| **sandbox** — the SDK connects *to* it over SSE | `EphemeralJob`, `placementClass: home` | `EphemeralJob` on burst capacity |

The split follows **direction**, which is the property that actually decides it.
A render needs no inbound path, so a VM with no cluster membership serves it and
the node-ip conflict never arises — the VM has no `InternalIP`, no Cilium and no
CCM. A sandbox is connected to at
`sandbox-<id>-svc.<ns>.svc.cluster.local`, so it must be a pod with a Service,
and on a hybrid spoke the only nodes a pod can occupy today are home-lab ones.

On a pure-Hetzner spoke neither constraint exists: every node is Hetzner,
reachable over the private network, so `InternalIP` is uncontested and both
workloads use burst capacity as §0 describes. **The hybrid arrangement is a
topology consequence, not a downgrade**, and it does not generalise to other
cells.

**§10's capacity rule is scoped, not withdrawn.** It reserved home-lab capacity
for platform infrastructure; a hybrid sandbox now runs there. The protections
that rule existed for are kept rather than dropped: home placement carries the
`burst-tenant` PriorityClass, so tenant execution still cannot preempt platform
infrastructure, and it remains inside the `burst-compute` ResourceQuota scoped to
that class. What changes is that on a hybrid spoke the binding limit is the
hardware, not the quota — measured headroom is roughly 1.6 and 0.8 CPU across the
two home workers, against a quota ceiling of 8 CPU those nodes cannot supply.

### 14. Workspace persistence: a platform-owned PVC plus a platform-owned S3 tier (Amendment 2026-09-06)

> **THE PVC IS WITHDRAWN. THE WORKSPACE IS S3 ONLY.** §14.2 replaced it with an
> `emptyDir` restored from the object store, and §14.7 keeps it withdrawn — a
> node-published volume over node-local scratch, with the durable record staying
> in S3. Nothing in the platform provisions, mounts or reaps a PVC for a
> workspace, and `ensureWorkspacePVC()` no longer exists.
>
> This heading is left as written because it is what §14 decided and the
> reasoning below is still the reasoning the later amendments argue against. Read
> it as history, not as the contract.
>
> **What this costs, stated once rather than left to be discovered:** anything
> needing block-device semantics — a database file, a tree large enough that an
> O(n) restore is untenable, a workload depending on `fsync` durability rather
> than checkpoint durability — has no home in this design. §14.2 accepted that
> when it removed the PVC; §14.7 inherits it. A workload class that needs it
> needs a different storage primitive and a different ADR.

Some sandboxes need `/workspace` to survive pod recreation — a coding-agent
sandbox whose disk holds work in progress, not a stateless request/response
one. Until now this was a *fleet's* problem twice over: waypoint's
harness-runtime hand-rolled git-commit-and-upload-to-S3 from inside the sandbox
process (waypoint ADR-036 §4–§8) because the sandbox pod it received had no
persistence primitive of its own (only `emptyDir`), *and* held a broker-scoped
path to the S3 credential itself (`s3-presign.ts`) to do the upload. That is
exactly the kind of thing §4's principle already forbids doing twice: a fleet
holding provisioning-adjacent responsibility the platform should carry,
because the platform authors the pod either way. This amendment moves both
pieces — the disk and the S3 mechanics — to the operator. **Only two
decisions remain the fleet's: when a unit of work is worth checkpointing
(frequent, produces an S3 Workspace Checkpoint), and when a user has
explicitly finalized their work (rare, produces a git commit)** — both are
domain knowledge (what a conversation turn means, what the user asked for)
the platform cannot have and should not try to have. Waypoint ADR-036 §10
records that fleet-side delta; this section is the mechanism both decisions
call into, and owns the diagrams below in full — ADR-036 §10 does not repeat
them.

**Component diagram (ASCII):**

```
                    TENANT (waypoint-sdk)
             EphemeralJob.spec.workspacePersistence
                       { workspaceId }
                             │
                             ▼
        ┌────────────────────────────────────────┐
        │    ephemeral-job-operator (platform)    │
        │  buildPodSpec: PVC lookup-or-create     │
        │   + BOTH workspace containers, as       │
        │     initContainers (see §14.1)          │
        └────────────────────┬─────────────────────┘
                             │
          ┌──────────────────┼──────────────────────┐
          ▼                  ▼                       ▼
 ┌──────────────────┐ ┌──────────────────┐  ┌────────────────────────┐
 │  PVC /workspace   │ │ init container:  │  │ NATIVE sidecar:        │
 │  local-path (home)│ │ workspace-sync   │  │ workspace-sync serve   │
 │  hcloud-volumes   │ │ restore          │  │  (initContainer with   │
 │  (burst)          │ │ (runs once, at   │  │   restartPolicy:Always)│
 │                   │ │  pod start)      │  │  on-demand /checkpoint │
 │                   │ │                  │  │  + periodic backstop   │
 │                   │ │                  │  │  + SIGTERM teardown    │
 └─────────┬─────────┘ └────────┬─────────┘  └────────────┬────────────┘
           │                    │                          │
           │                    └───────────┬──────────────┘
           │                                ▼
           │                    ┌─────────────────────────────┐
           │                    │  S3: content-addressed       │
           │                    │  objects + per-checkpoint     │
           │                    │  manifests                    │
           │                    └─────────────────────────────┘
           ▼
 ┌───────────────────────────────┐
 │  fleet's workload container    │
 │  (e.g. harness-runtime)        │
 │  — writes files continuously   │
 │  — calls sidecar's local       │
 │    /checkpoint endpoint        │
 │  — only it ever runs           │
 │    git commit (on finalize)    │
 └───────────────────────────────┘
```

**Lifecycle (ASCII):**

```
Pod created
     │
     ▼
init container: is the PVC freshly empty?
     │                              │
    yes                             no  (reattach after crash/idle-reap)
     │                              │
     ▼                              ▼
download latest manifest       skip — PVC already
+ objects from S3,              has the data
materialize verbatim
     │                              │
     └──────────────┬───────────────┘
                    ▼
        workload container starts
                    │
                    ▼
    ┌───────────────────────────────────┐
    │ loop: each turn / meaningful       │◄────────────────┐
    │ boundary                           │                  │
    │  workload writes files              │                  │
    │  workload → POST /checkpoint        │                  │
    │  sidecar hashes files, uploads      │                  │
    │  only changed content, writes       │                  │
    │  manifest, returns checkpoint_id    │                  │
    └──────────────────┬──────────────────┘                  │
                       │                                      │
                       ▼                                      │
       (periodic backstop, same engine, no  ────────────────────┘
        name — OFF by default since §14.6;
        opt-in for unattended workloads)
                       │
                       ▼
       idle-timeout fires, or explicit delete
                       │
                       ▼
       kubelet SIGTERMs the WORKLOAD containers
                       │
                       ▼
       workload containers exit — nothing is
       writing the tree any more
                       │
                       ▼
       ONLY THEN does the kubelet SIGTERM the
       native sidecar (this ordering is the
       whole reason it is a native sidecar)
                       │
                       ▼
       sidecar: stop backstop → drain in-flight
       /checkpoint → snapshot → exit
                       │
                       ▼
       pod terminates; PVC retained (no ownerRef
       to the EphemeralJob) — reattaches next time
       this workspaceId is used
```

Nothing in that sequence involves the operator. It reaps the workload; the
workload's own sidecar finalizes the state it owns.

**Component diagram (Mermaid, same information, for renderers that support it):**

```mermaid
graph TB
    SDK["waypoint-sdk<br/>submits EphemeralJob"]
    subgraph OPERATOR["ephemeral-job-operator (this ADR)"]
        RECON["buildPodSpec: PVC lookup-or-create<br/>+ both workspace containers as initContainers"]
        INITC["init container: workspace-sync restore<br/>owned image, holds S3 credential via Secret"]
        SIDEC["NATIVE sidecar: workspace-sync serve<br/>initContainer, restartPolicy: Always<br/>snapshot engine — on user save + teardown SIGTERM<br/>(periodic backstop opt-in, off by default: §14.6)<br/>owned image, holds S3 credential via Secret"]
        REAPER["separate reconcile loop:<br/>workspace-PVC reaper (30-day TTL)"]
    end
    subgraph POD["Sandbox Pod"]
        PVC[("PVC /workspace<br/>local-path (home) | hcloud-volumes (burst)")]
        WORKLOAD["fleet's workload container<br/>(e.g. harness-runtime)<br/>calls sidecar's local /checkpoint endpoint;<br/>only it ever runs git commit"]
    end
    S3[("S3: content-addressed objects + per-checkpoint manifests")]

    SDK -->|EphemeralJob.spec.workspacePersistence.workspaceId| RECON
    RECON -->|creates/reuses, no ownerRef| PVC
    RECON -->|adds| INITC
    RECON -->|adds| SIDEC
    INITC -.->|mounts, runs once at pod start| PVC
    SIDEC -.->|mounts, runs alongside workload| PVC
    INITC <-->|download latest or a specific checkpoint's manifest + objects, only if PVC empty| S3
    WORKLOAD -->|POST /checkpoint name, description| SIDEC
    SIDEC <-->|hash, PutIfAbsent new objects, write manifest| S3
    WORKLOAD -->|writes files + git commit (finalize only)| PVC
    REAPER -.->|deletes abandoned PVCs, last-touched TTL| PVC
```

**Decision.** `EphemeralJobSpec` gains an optional field:

```go
type EphemeralJobSpec struct {
    ...
    // WorkspacePersistence gives the pod a durable /workspace, backed by both
    // a PVC (crash/restart tier) and an S3-compatible object store (disaster
    // recovery / cross-node-move tier). The operator owns StorageClass
    // selection, PVC naming and reuse, the S3 credential, and the
    // restore/flush mechanics; the fleet states only which workspace, never a
    // storage mechanism (§4's rule, applied to storage: unrepresentable is
    // stronger than a convention the fleet is trusted to follow).
    WorkspacePersistence *WorkspacePersistenceSpec `json:"workspacePersistence,omitempty"`
}

type WorkspacePersistenceSpec struct {
    // Identifies the workspace, not this request. Two EphemeralJobs with the
    // same WorkspaceID — e.g. two sessions of the same app — resolve to the
    // same PVC and the same S3 prefix. This is deliberate reuse, not a
    // collision to guard against.
    WorkspaceID string `json:"workspaceId"`
}
```

**The operator adds two containers when this field is set, both from a single
platform-owned image (`workspace-sync`, alongside `ephemeral-job-operator`
itself — same packaging shape as `agent-vault`, never fleet-supplied):**

**Terminology: S3 Workspace Checkpoints.** Immutable, independently addressable, point-in-time snapshots of the complete `/workspace` tree — tracked, untracked, and uncommitted files alike, `.git` included as an ordinary subdirectory, never as the payload. This is a distinct concept from a git commit (§ below) and the naming is deliberate: a design that instead synced only committed git objects and restored via `git checkout HEAD -- .` would silently discard any edit made after the agent's last commit — exactly the class of loss this whole mechanism exists to prevent, and exactly the failure mode observed once already (waypoint ADR-036: *"a session produced a complete app... and recorded zero sync activity... that work existed only until the pod died"*).

**Correction to an earlier draft of this section:** it claimed content-addressed dedup "does not carry over to arbitrary working-tree files, which have no equivalent immutable content identity." That's wrong — any file has a content-addressed identity, namely a hash of its bytes; git's object model isn't required to get that property, and Sandbox0's own object store (`rootfsblock/objectstore.go`'s `ObjectStorePublisher.PutImmutable`, vendored at `zero-ops/reference-projects/sandbox/sandbox0`) proves it: it content-addresses and conditionally-writes (`PutIfAbsentContext`, fail-closed on a hash collision with different content) arbitrary byte payloads, not git blobs. `workspace-sync` is redesigned below as a snapshot engine on that same principle, adapted from Sandbox0's actual granularity (block ranges, tied to their custom NBD device — not portable here, see the earlier discussion in waypoint ADR-036 §10) to file granularity, which needs no block device at all.

**Snapshot engine, not a backup uploader:**

```mermaid
graph TB
    PVC[("PVC /workspace")] --> TRAV["filesystem traversal"]
    TRAV --> HASH["hash each file's content<br/>(sha256 of bytes)"]
    HASH --> CHECK{"object already exists<br/>in S3 at this hash?"}
    CHECK -->|yes| SKIP["skip upload — reference existing object"]
    CHECK -->|no| UPLOAD["PutIfAbsent: upload content-addressed object"]
    SKIP --> MANIFEST
    UPLOAD --> MANIFEST["write manifest:<br/>checkpoint_id, parent_checkpoint_id,<br/>workspace_id, path→content_hash map, metadata"]
    MANIFEST --> S3[("S3")]
```

A checkpoint is one manifest plus whatever content-addressed objects it references. Two checkpoints that share 9,997 of 10,000 files cost exactly 3 new objects — deduplication falls out of content-addressing itself, with no need to diff against a specific parent to get it. `parent_checkpoint_id` is carried for lineage/diffing in the UI, not for the dedup property.

**One primitive, two triggers — not two mechanisms:**
- **On-demand, named.** The agent (harness-runtime) calls a local, credential-free control endpoint on the sidecar — `POST /checkpoint {name?, description?}` — at whatever boundary it considers meaningful (a turn, a tool call). The sidecar runs the snapshot engine above and returns a `checkpoint_id`. This is the common case, and it is why the sidecar needs no periodic timer to be the primary mechanism — the agent decides when a checkpoint is worth taking, exactly as it previously decided when a commit was worth making, just redirected to a different payload.
- **Periodic, anonymous — a backstop only.** On a low-frequency interval, and again at graceful teardown (see §14.1), the sidecar runs the same snapshot engine with no name attached, covering the span since the agent's last on-demand checkpoint. This exists for the one case an on-demand checkpoint can't help: the agent crashes or the node dies mid-edit, before it ever called `/checkpoint`. **The periodic interval — not the teardown snapshot — is what actually bounds worst-case loss**, because the failure modes that matter most (node loss, hard eviction, SIGKILL) provide no graceful window in which a teardown snapshot could run at all.

Both triggers call the identical underlying function — there is one snapshot engine, not two.

- **Init container (`workspace-sync restore`).** Runs before the workload container starts. Checks whether the PVC is freshly empty — first-ever provisioning for this `WorkspaceID`, or a genuine delete — and only then reads the workspace's latest manifest, downloads every object it references, and materializes the tree verbatim. On an ordinary reattach (idle-timeout recreate, crash restart) the PVC already has the data and this is a no-op, exiting immediately.
- **Restore-to-a-specific-checkpoint** (not just latest) is the same operation parameterized by `checkpoint_id` instead of "latest" — this is what a user-initiated "undo to checkpoint-002" resolves to (see waypoint ADR-036 §10 for the caller-side flow and the checkpoint-history record this populates).
- **Teardown snapshot is taken in-pod, on SIGTERM, by the sidecar itself** — see §14.1. It is a graceful-shutdown optimization, not the durability mechanism.
- **S3 credential.** Provisioned into the sidecar's env from the FLEET's own
objects — the same two its SDK reads S3 from, rendered into the tenant namespace
by an ExternalSecret from Infisical (ADR-003, ADR-047 Tier 2): the Secret
`<appId>-sdk-secrets` (`S3_ACCESS_KEY_ID`, `S3_SECRET_ACCESS_KEY`) and the
ConfigMap `<appId>-config` (`S3_ENDPOINT_URL`, `S3_BUCKET_NAME`, `S3_REGION`).

The operator holds **templates**, not names: `WORKSPACE_SYNC_SECRET` defaults to
`{fleetId}-sdk-secrets` and `WORKSPACE_SYNC_CONFIG` to `{fleetId}-config`, where
`{fleetId}` is the sandbox namespace's `app-id` label, read at reconcile. So each
resolves to the fleet's own objects while the platform names none. The operator's
deployment manifest sets neither (a test guards this): an override there once
pinned `{namespace}-app-secrets`, a Secret no deployed namespace has, and every
deployed sandbox ran without object storage while local Kind, which created a
Secret of that name, worked.

That is required, not stylistic. ADR-047's addendum forbids a tenant identifier
in platform code and preflight enforces it — and a literal name would resolve to
one fleet's Secret for *every* fleet on the spoke. Because each injected
reference is `optional`, the second fleet onboarded would not error: its sidecar
would find nothing, report "object storage not configured", and no-op every
checkpoint silently. A literal value is still accepted where a spoke's single
fleet uses a non-conventional name; expansion is a no-op without the
placeholder.

Reusing the fleet's Secret rather than rendering a parallel platform-owned one
means a credential rotation lands in one place, and the sidecar and the SDK
cannot disagree about which bucket a workspace lives in. The keys are mapped
individually with `secretKeyRef`, never `envFrom`: that Secret also holds LLM
keys, database URLs and provider tokens, and §19.6 is about what a process can
reach.

An earlier revision named a platform INFRASTRUCTURE Secret (`hetzner-credentials`,
"For CAPI/CCM/CSI") because the local Kind manifest binds S3 from it. The
registry never does, so that worked locally and in no deployed environment — and
silently, because every injected reference is optional and a missing Secret is
indistinguishable from a cluster with no object storage.

Previously described as: provisioned into the init container and sidecar's env from a zero-ops-owned Secret (the platform's existing Infisical/ESO secret-delivery pattern), the same shape `agent-vault` already uses for GitHub/Tavily/RunPod/AI-Gateway credentials (`buildWorkloadContainer`, `agent-vault-entrypoint.sh`). The fleet's own workload container never receives this credential, brokered or otherwise — it only ever calls the sidecar's local, unauthenticated-to-S3 control endpoint.
#### §14.1 The teardown checkpoint: native sidecar, not operator flush

`workspace-sync serve` is a **native sidecar** — an entry in `.spec.initContainers` carrying `restartPolicy: Always` (Kubernetes ≥1.29, stable in 1.33; this fleet's version floor is §20). Both of the operator's workspace containers live in `initContainers`, `workspace-restore` first and `workspace-sync` last. Three properties follow from that placement, and all three are load-bearing:

1. **A `mode: Job` pod can complete.** A pod reaches `Succeeded` only when every container in `.spec.containers` has exited. A never-exiting snapshot process there would hang every batch workload that asked for a persisted workspace, until a deadline killed it.
2. **The teardown snapshot is application-consistent.** The kubelet terminates native sidecars only *after* the regular containers exit. The tree is therefore quiescent when it is read — the one checkpoint in this design that is not merely crash-consistent (§18.3).
3. **Restore completes before sync starts, and both before the workload.** Plain init containers before a native sidecar run to completion first; the sidecar is then up before the workload begins.

The teardown snapshot runs in the sidecar's own SIGTERM handler, in a fixed order: stop the periodic backstop, drain in-flight `/checkpoint` requests via graceful server shutdown, take the snapshot under a bounded context, then exit. The HTTP listener must not be allowed to disappear before the handler finishes.

**`terminationGracePeriodSeconds` has a floor when `workspacePersistence` is set** (`minWorkspaceGraceSeconds`). The kubelet SIGKILLs whatever is still running when the grace period expires, so that value is a hard ceiling on the teardown snapshot, and the 30s default is not a chosen number. It is a floor, not an override — a fleet asking for more keeps it — and it should be re-derived from measured p95 checkpoint latency once there is any. Manifest-written-last ordering means a truncated run leaves *no* checkpoint rather than a corrupt one: it fails safe, but it fails.

**An earlier revision of this ADR specified a finalizer-gated flush**, in which the operator added a finalizer, POSTed to the sidecar to snapshot, and released the finalizer on completion — modelled on the quiescence-via-finalizer pattern in the vendored `agent-sandbox` reference. It was implemented and it could never have worked. Three independent defects, none of which any test caught because the path never executed:

- **It was unreachable.** The operator dialled the pod IP; the sidecar binds `127.0.0.1`. Containers share a network namespace with each other, not with other pods, so the connection could never establish. The code comment justifying the loopback bind (*"this only works from inside the pod network"*) described precisely why the call must fail.
- **It fired against a pod that was already gone.** The finalizer ran on `EphemeralJob` deletion, but the pod is reaped at idle timeout, long before anything deletes the CR. The two lifetimes it tried to coordinate were never the same lifetime. Observed directly: `Succeeded` CRs holding an unfired finalizer with no pod behind them.
- **It held deletion open on a call that could not succeed**, and `PhaseCheckpointing` — the phase meant to protect an in-flight flush from cancellation — was never assigned by any code path.

The generalisable error is that **durability of pod-local state was modelled as an operator responsibility.** The operator's authority is over the workload's lifecycle; it has no privileged access to the workload's state and no way to reach into a pod that has already terminated. Moving the checkpoint into the process that already holds the credential, the volume mount, and a kubelet-guaranteed termination signal removes the network call, the authentication question, the finalizer, and the phase — the correct boundary is that **the operator manages the lifecycle of the workload, and the workload manages the durability of its own state.**

The limit is explicit and unavoidable: no signal-based design survives node failure, hard eviction, or SIGKILL. Under those conditions there is no teardown checkpoint, and — since §14.6 turned the periodic backstop off by default — nothing else covers that window either. What bounds the loss is how recently the user saved. That is a deliberate trade, argued in §14.6.

- **Checkpoint retention is an open question, not resolved here.** Deleting a manifest is cheap. Reclaiming the content-addressed objects it referenced is not automatically safe — another checkpoint (this workspace's or, if objects are ever shared cross-workspace, another's) may reference the same hash. This needs either per-workspace-scoped object keys (simpler, no cross-checkpoint reference-counting, some dedup benefit given up) or a real mark-and-sweep/reference-counted GC pass (more dedup, more complexity) — Sandbox0's own snapshot delete is consistent with not solving this eagerly either (*"Delete a snapshot... does not affect forks created from the same rootfs state"*, implying it doesn't naively free shared content on delete). Left as an implementation decision.

**PVC naming and ownership.** The operator derives a PVC name deterministically
from `WorkspaceID` (a short hash, not the raw string — RFC 1123 subdomain
rules), looks it up, and creates it if absent. **The PVC carries no ownerRef to
the `EphemeralJob` CR.** A CR is reaped by TTL/idle-timeout on a timescale of
minutes; a workspace is meant to outlive any single sandbox's idle cycle, so CR
garbage collection must never cascade into deleting the disk. A separate,
long-interval reconcile loop (last-touched annotation, default 30-day TTL)
garbage-collects abandoned workspace PVCs — deliberately conservative, because
`reclaimPolicy: Delete` on `local-path` (below) means a PVC delete is an
immediate, unrecoverable `rm -rf` with nothing to restore from.

**StorageClass selection follows the same placement resolution §4 already
performs, not a new input.** `local-path` for `placementClass: home` (already
deployed cluster-wide, `manifests/hub-core-services/storage/local-path-
storage.yaml`, DaemonSet-restricted to `workload-location: home` nodes);
`hcloud-volumes` for burst/cloud placement (already deployed per-spoke via the
CAPI addon template, `manifests/providers/hetzner/base/spoke-addons/csi-addon-
template.yaml`). Both StorageClasses predate this amendment; nothing new is
deployed to support it.

**Node-pinning is a consequence of `WaitForFirstConsumer`, not operator code.**
Both StorageClasses declare `volumeBindingMode: WaitForFirstConsumer`. The PV
`local-path-provisioner` creates on first bind carries `nodeAffinity` for the
specific node it landed on, and the default scheduler already refuses to place
a pod whose PVC is bound to that PV anywhere else. So every subsequent
`EphemeralJob` sharing a `WorkspaceID` is pinned to the same node as a
consequence of ordinary PVC/PV binding — the operator writes no nodeSelector
for this beyond what §4 already writes for `placementClass`.

**Durability is asymmetric between the two StorageClasses, and this is an
accepted trade, not an oversight.** `local-path` is `hostPath`-backed with no
replication: that node's hardware failure or a manual drain permanently loses
the workspace, with nothing to fall back to. `hcloud-volumes` is a real
network-attached block volume — Hetzner's CSI can reattach it to a different
node in-region, so node loss alone does not lose the workspace there. This
mirrors an asymmetry §13 already established for compute placement itself
(home-lab sandboxes on a hybrid spoke have no burst alternative); §14 extends
the same accepted trade to the sandbox's disk. `ReadWriteOnce` is accepted
platform-wide for this workload class: a workspace shared across sessions of
one app (waypoint ADR-017/036 §4) is shared by pinning every session's sandbox
to the same node, not by concurrent multi-node access. **§18.1 states this
normatively as a product property — a workspace is single-writer,
serial-session — rather than leaving it as an implementation consequence.**

**Both the PVC and the S3 tier are this operator's responsibility now, in
full.** The PVC closes the crash/restart/idle-recreate gap. The
`workspace-sync` sidecar closes the gap the PVC cannot — a
home-lab node's hardware failure (`local-path` has no replication) and moving
a workspace to a different node entirely — and it is what previously lived,
S3 credential and all, inside waypoint's harness-runtime (ADR-036 §4–§8).
Waypoint ADR-036 §10 records the corresponding reduction on the fleet side:
harness-runtime keeps exactly two things — deciding when a unit of work is
worth checkpointing, and deciding when the user has finalized their work —
because those are the pieces that require knowledge only the agent and the
user have. Every S3 credential, every upload, every restore decision moves
here.

#### §14.2 Squashfs-based O(1) restore and PVC decoupling (Amendment 2026-09-06b)

> **Its privilege decision is superseded by §14.7 (2026-09-25).** The squashfs
> archive, S3 as source of truth and the rejection of a node-pinned PVC all
> stand. Placing the FUSE mount in a container beside the tenant's workload does
> not: it broke §19.1's normative pod-security rows and §18.1's single-writer
> enforcement, and no sandbox requesting a workspace has been admitted since.

**The gap.** §14's restore path materialises a checkpoint by downloading every
file individually from S3 — O(n) where n is the number of files in the workspace.
A 10,000-file workspace takes minutes to restore. The user-facing "undo to
checkpoint" flow requires the agent to stop, the workspace to be wiped, and every
file to be re-downloaded before work can resume. The Cloudflare sandbox SDK
(`zero-ops/reference-projects/sandbox/sandbox-sdk`) solves this with squashfs:
a compressed read-only filesystem image mounted via FUSE (`squashfuse` +
`fuse-overlayfs`), giving O(1) restore regardless of workspace size. §14's
content-addressed system has no equivalent.

**The coupling.** §14 ties workspace persistence to a platform-authored PVC:
the operator creates a deterministic PVC (`ws-<sha256(workspaceId)[:32]>`), the
sidecar restores into it, and the PVC is node-pinned via RWO +
`WaitForFirstConsumer` binding. This creates three problems:

1. **Node pinning.** `local-path` PVs carry `nodeAffinity`; once bound, the
   workspace cannot move nodes. A home-lab node failure loses the workspace with
   nothing to fall back to (§14 already acknowledges this; squashfs closes it).
2. **Operator complexity.** The operator must do PVC lookup-or-create on every
   reconcile, maintain deterministic naming, hold no `ownerRef`, and operate a
   separate long-interval reaper with a 30-day TTL.
3. **Slow cold start.** A fresh PVC on a new node triggers a full file-by-file
   restore — the exact scenario where speed matters most (interactive user
   waiting).

**Decision.** Two changes, composed:

**A. Squashfs archive as the fast-restore primitive.** Every `Snapshot()` now
creates a squashfs archive (`mksquashfs <root> <archive> -comp zstd`) alongside
the existing content-addressed objects and uploads it to S3 at
`<appId>/<workspaceId>/code/archive.sqsh` (§14.4). The archive is a monolithic,
compressed, read-only image of the entire workspace tree — tracked, untracked,
and uncommitted alike, `.git` included as ordinary files. Content-addressed
objects and manifests remain the ongoing checkpoint mechanism; the squashfs
archive is the restore mechanism. They are complementary, not replacements:

```
Checkpoint path (unchanged):
  workspace tree → hash each file → putIfAbsent → write manifest

Restore path (new):
  S3 archive.sqsh → download → squashfuse mount (read-only lower)
                              → fuse-overlayfs mount (writable upper)
                              → /workspace = merged view, O(1)
```

The archive is created on every snapshot because squashfs creation is cheap
(seconds, not minutes) and ensures every checkpoint has a corresponding fast-
restore image.

**Archives do not deduplicate against each other, and retention is what bounds
storage.** An earlier draft claimed the total was bounded by workspace size
because "dedup within squashfs's block layer handles shared content
implicitly". That is wrong: squashfs deduplicates *within* a single archive,
never *across* archives. Each checkpoint archive is an independent blob, so
without a bound, storage grows linearly with the number of checkpoints ever
taken — reintroducing exactly the "one big archive every time" cost that §14's
content-addressed design was chosen to avoid.

Retention is therefore not housekeeping, it is the property that makes this
section affordable:

- **The newest N checkpoints survive**, N defaulting to 5 and **selectable by
  the fleet** via `spec.workspacePersistence.keepCheckpoints`. This is the one
  storage knob the fleet-facing type exposes, and the distinction from §14's
  "the fleet states WHICH workspace and nothing else" is deliberate: it changes
  no mechanism, only how much history is kept. How far back a user can undo is a
  question about the fleet's own product — a coding agent checkpointing every
  turn wants more history than one checkpointing per long-running job — and the
  platform is in no position to answer it for them.

  It is **bounded to 1..50** and clamped by the operator as well as by the CRD
  schema, because it is simultaneously a cost knob: each retained checkpoint is
  a full compressed copy of the workspace, so an unbounded value would let one
  fleet's preference become the platform's bill. The operator clamps
  independently of admission so that a CR applied before the schema was updated
  cannot deliver `keep: 0` — which the sidecar would read as "keep only the
  newest" and act on destructively.

  **Lowering it deletes checkpoints** at the next snapshot. The operator does
  not warn; a fleet lowering the value is presumed to mean it.
- **Pruning runs immediately after a snapshot**, the only moment a checkpoint
  can become surplus.
- **Surplus manifests and their `.sqsh` archives are deleted, and then
  `objects/` is swept** against the manifests that *remain*. Capping archives
  alone would bound only the large objects; `objects/` accumulates one entry per
  distinct file version forever, so without the sweep half the growth is
  uncapped. Per-workspace key scoping (§18.6) is what makes a sweep safe to do
  by prefix.
- **`keep <= 0` deletes nothing.** Defence in depth behind the clamp above: if
  a zero ever reaches the sidecar anyway, retention must degrade to unbounded
  storage — recoverable — never to an empty bucket.

The `objects/` layer still earns its place: it is what the restore falls back to
when an archive is missing or unmountable, and it is per-file rather than
per-workspace, so a checkpoint that changes 3 of 10,000 files still uploads 3
objects. What it no longer does alone is bound total storage.

**B. PVC decoupled from sandbox creation.** The workspace volume is now an
`emptyDir`, not a PVC. The sidecar restores from the squashfs archive on every
startup. The PVC, the deterministic naming, the StorageClass selection, the
node-pinning, and the workspace reaper are all removed. The architecture becomes:

```
S3: archive.sqsh + content-addressed objects + manifests
            │
            ▼
Pod starts (emptyDir — always fresh)
            │
            ▼
sidecar: download archive → squashfuse → fuse-overlayfs → /workspace
            │
            ▼
workload: reads/writes /workspace (overlay upper layer)
            │
            ▼
checkpoint: walk tree → content-addressed objects → manifest → squashfs archive
            │
            ▼
pod terminates → emptyDir gone → no cleanup needed
```

**S3 is the source of truth. The emptyDir is a local working cache.**
A workspace is no longer pinned to a node, a PVC, or a pod. It is identified
by its `workspaceId`, which determines the S3 prefix, and is restorable from
any node in the cluster in O(1) time.

**Restore flow in detail:**

The `workspace-sync` native sidecar handles the FUSE mount, not the init
container. This is required because FUSE mounts do not survive a Kubernetes init
container's exit — the mount namespace is torn down when the container
terminates. The native sidecar stays alive for the pod's lifetime, keeping the
FUSE mounts active.

There is **no `workspace-restore` init container**. A separate one cannot
work — its mount would die with its own mount namespace — so it could only
download an archive the sidecar downloads again, or mount an overlay destroyed
before the workload starts. Restore has exactly one owner.

```
Pod created
    │
    ▼
native sidecar: workspace-sync serve   (restartPolicy: Always)
    │  1. Create staging dirs: /ws-staging/{lower,upper,work}
    │  2. Download archive.sqsh from S3 → /ws-staging/archive.sqsh
    │  3. squashfuse -o allow_other archive.sqsh → /ws-staging/lower
    │  4. fuse-overlayfs -o lowerdir=…,upperdir=…,workdir=…,allow_other
    │           /workspace          (Bidirectional → visible to workload)
    │  5. Write /ws-staging/.ready
    │  6. Start HTTP server (/checkpoint, /flush, /restore,
    │                        /list-checkpoints, /healthz)
    │
    ▼
startupProbe: test -f /ws-staging/.ready
    │  kubelet holds the workload here until restore has finished
    ▼
workload container starts (sees the restored /workspace)
```

**Gating.** The workload must not start against a half-restored tree, and for a
native sidecar the kubelet gates the next container on the **startup probe**. It
is an `exec` probe on a marker file, not `httpGet`: the kubelet probes from the
node against the pod IP, and this server binds `127.0.0.1`, so an HTTP probe
could only ever fail. The marker lives in the staging `emptyDir`, fresh on every
pod, so it cannot survive from a previous life. No liveness or readiness probe —
a degraded object store is reduced durability, not a reason to restart a healthy
sidecar or to deny the user a workspace.

**Failure is fatal, deliberately.** Restore distinguishes three outcomes:

| Condition | Behaviour |
|---|---|
| Archive present | Mount it — O(1) |
| No archive, no manifest | Genuinely new workspace — start empty |
| No archive, manifests exist | File-by-file restore (pre-§14.2, or archive creation failed) |
| **Anything else** | **Fail. The sidecar exits, the marker is never written, the workload never starts.** |

That last row is a data-loss guard, not defensive style. With §14.2 there is no
PVC and no third copy, so if an unreachable bucket produced "empty workspace"
instead of a failure, the workload would start on an empty tree, the periodic
backstop would upload that emptiness as a new checkpoint, and **retention would
evict the real checkpoints behind it within five intervals.** A sandbox that
refuses to start is always recoverable; one that silently starts empty is not.

The same guard exists at the other end: `Snapshot` refuses to write a checkpoint
containing **zero** entries when the workspace already has one, because a real
agent workspace always holds at least `.git`, and an empty tree is a mount or
restore failure rather than a change worth recording. Restore-side and
snapshot-side together bracket the window in which this design could destroy the
data it exists to protect.

An earlier revision of this section had precisely that bug in the opposite
direction: "no checkpoint yet" was returned as an *error*, so enabling object
storage — a durability feature — made every brand-new sandbox fail to start.

**Undo-to-checkpoint flow:**

The sidecar exposes `POST /restore { checkpointId: "..." }` for user-initiated
reverts. The workload (or SDK) calls this endpoint; the sidecar:

1. Unmounts the current overlay (`fusermount -u /workspace`)
2. Clears the staging area (`rm -rf /ws-staging/lower /ws-staging/upper /ws-staging/work`)
3. Downloads the target checkpoint's squashfs archive (each checkpoint has a
   corresponding archive at `checkpoints/<id>.sqsh`)
4. Remounts via squashfuse + fuse-overlayfs
5. Returns success; the workload sees the reverted state immediately

This is O(1) — a single S3 download plus two FUSE mount syscalls — regardless
of workspace size. The user says "undo to checkpoint-002," the sidecar
remounts, and work resumes in seconds.

**Container image changes.** The `workspace-sync` image moves from
`distroless/static:nonroot` to `debian:bookworm-slim` with **`squashfs-tools`,
`squashfuse`, `fuse-overlayfs` and `fuse3`** installed. The image grows from
~50MB to ~150MB.

`squashfs-tools` is the one easily omitted, because `squashfuse` sounds as
though it would provide `mksquashfs` and does not. Without it every
`CreateArchive` fails — and since archive creation is best-effort, the failure
is one log line and the O(1) restore path silently never exists.
This is accepted: the sidecar already holds the S3 credential and is platform-
owned (§19.6); the larger surface is a platform concern, not a tenant-facing
one. The Go binary remains statically linked (`CGO_ENABLED=0`).

**Mount propagation — the mount is not visible without it.** Containers in a
pod share a network namespace but **not a mount namespace**. A `fuse-overlayfs`
mount the sidecar makes at `/workspace` is, by default, invisible to the
workload container, which goes on seeing the bare `emptyDir`. Restore logs
success, the agent finds nothing, and no error is raised anywhere.

The mount therefore requires a propagation **pair**, and both halves are
mandatory:

| Container | `mountPropagation` on the workspace volume |
|---|---|
| `workspace-sync` (sidecar) | `Bidirectional` — pushes the mount out to the host |
| workload | `HostToContainer` — picks it up from there |

`allow_other` is required on both FUSE mounts for the same class of reason: a
FUSE mount is accessible only to the uid that created it, the sidecar mounts as
root, and the workload runs as uid 1000. Without it the agent gets `EACCES` on
its own workspace.

**The sidecar is privileged, and that is the real cost of this section.**

An earlier draft of §14.2 specified a `devices` entry for `/dev/fuse`
(device 229), described as "narrower than `SYS_ADMIN`". That mechanism does not
exist and the narrower variant cannot work, for four independent reasons:

1. Kubernetes `SecurityContext` has **no `devices` field**. Exposing a device
   requires a device plugin or privileged mode; otherwise `/dev/fuse` is simply
   absent and `squashfuse` fails with "device not found".
2. `Bidirectional` propagation — without which the workload cannot see the
   overlay at all — is **rejected by the kubelet on a non-privileged container**.
3. `allowPrivilegeEscalation: false` sets `NoNewPrivs`, which blocks setuid
   execution — and both tools mount through `fusermount3`, which is setuid root.
4. A capability added to a container that then drops to a non-root uid leaves
   the effective set unless the binary carries file capabilities. These do not.

So the choice is `privileged: true` or no FUSE. This ADR takes the former and
states it plainly rather than describing a middle ground that does not exist.

What keeps it inside §19.6 is *where* the privilege sits: the container is
platform-authored and platform-owned, a fleet can neither supply it, name its
image, nor exec into it, and the **tenant's workload container is unchanged** —
unprivileged, no added capabilities, no device access, no ServiceAccount token.
The `ws-staging` volume holding the overlay's upper layer is likewise not
mounted into the workload, so tenant code cannot write around the filesystem
presenting its own workspace.

This is a genuine widening of the platform's trust surface and should be
weighed against the O(1) restore it buys. If that trade proves unattractive,
the fallback is the §14 content-addressed path, which needs none of it.

**Pod filesystem layout.** Two `emptyDir` volumes, three FUSE layers, and one
of them is visible to the workload:

```
                    SANDBOX POD

  ┌─ workspace-sync (native sidecar, privileged) ──────────────┐
  │                                                             │
  │  /ws-staging/                    ← emptyDir "ws-staging"    │
  │  │                                 NOT mounted in workload  │
  │  ├── archive.sqsh                downloaded from S3         │
  │  ├── .ready                      startup-probe marker       │
  │  ├── lower/   ←─ squashfuse ──┘  read-only, the checkpoint  │
  │  ├── upper/                      writes made this session   │
  │  └── work/                       fuse-overlayfs scratch     │
  │           │                                                 │
  │           └─ fuse-overlayfs(lower,upper,work) ─┐            │
  │                                                 ▼           │
  │  /workspace/  ═══ merged view ═══════════════════           │
  └──────────────────│──────────────────────────────────────────┘
                     │  mountPropagation: Bidirectional
                     ▼         (requires privileged)
                  ── host mount namespace ──
                     │  mountPropagation: HostToContainer
                     ▼
  ┌─ workload (harness-runtime, unprivileged, uid 1000) ───────┐
  │                                                             │
  │  /workspace/                     ← emptyDir "workspace",    │
  │  ├── .git/                         overlaid by the mount    │
  │  ├── app/                          above. Ordinary files    │
  │  └── package.json                  to this container.       │
  │                                                             │
  │  /tmp/                           ← emptyDir "tmp"           │
  └─────────────────────────────────────────────────────────────┘
```

Three things about that picture are load-bearing:

- **The propagation pair.** Containers share a network namespace but *not* a
  mount namespace. Without `Bidirectional` on the sidecar and
  `HostToContainer` on the workload, the overlay exists only in the sidecar and
  the agent sees the bare `emptyDir` — restore reports success and the workspace
  is empty.
- **`/ws-staging` is not mounted in the workload.** It holds the overlay's
  `upper/` layer; a tenant able to write there could edit its own workspace out
  from under the filesystem presenting it.
- **Everything written locally goes to `/ws-staging`, never `/tmp`.** Both
  containers run `readOnlyRootFilesystem`, and the writable `/tmp` is mounted
  into the workload only — an archive built in the sidecar's `/tmp` fails on
  every snapshot, silently, because archive creation is best-effort.

**Staging volume.** An `emptyDir` volume (`ws-staging`) is mounted at
`/ws-staging` in the sidecar. It holds the downloaded archive, the FUSE working
directories, the archive being built during a snapshot, and the readiness
marker. It is **not** mounted into the workload container: it contains the
overlay's upper layer, and tenant write access there would bypass the filesystem
presenting the workspace.

Everything written locally goes here rather than to `os.TempDir()`. Both
containers run with `readOnlyRootFilesystem`, and the operator mounts a writable
`/tmp` onto the **workload only** — so an archive built in `/tmp` failed on
every single snapshot, silently, because archive creation is best-effort.

**Fallback.** If the squashfs archive is unavailable (first-ever checkpoint,
S3 misconfiguration, or archive corruption), the sidecar falls back to the
existing file-by-file content-addressed restore. The two mechanisms are not
mutually exclusive; squashfs is the fast path, content-addressed is the safe
path.

**What is removed:**

| Removed | Replacement |
|---|---|
| `workspace-restore` init container | None — the sidecar owns restore (a mount cannot outlive an init container) |
| PVC `ws-<hash>` per workspace | emptyDir (ephemeral, cleans up with pod) |
| `ensureWorkspacePVC()` in operator | No PVC management |
| Deterministic PVC naming | No naming scheme needed |
| StorageClass per placement class | No StorageClass selection |
| Node-pinning via PV affinity | No node affinity (restore works anywhere) |
| Workspace PVC reaper (30-day TTL) | No reaper (emptyDir is gone when pod terminates) |
| `labelWorkspacePVC`, `annotationWorkspaceID` | No PVC labels/annotations |
| `defaultWorkspaceSize` (10Gi) | No PVC size |

**What is added:**

| Added | Purpose |
|---|---|
| `store.CreateArchive()` | Creates squashfs archive via `mksquashfs` |
| `store.Prune()` + `planRetention()` | Retention: keep newest N, sweep unreferenced objects |
| `spec.workspacePersistence.keepCheckpoints` | Fleet-selectable retention, 1..50, default 5 |
| `mountPropagation` pair (Bidirectional / HostToContainer) | Makes the FUSE mount visible to the workload |
| `startupProbe` (exec, marker file) | Holds the workload until restore completes |
| `privileged: true` on the sidecar | FUSE mount + Bidirectional propagation |
| `WORKSPACE_UID` env | Chowns a file-by-file restore back to the workload uid |
| `store.UploadArchive()` | Uploads archive to S3 |
| `store.DownloadArchive()` | Downloads archive from S3 |
| `POST /restore` endpoint | User-initiated undo-to-checkpoint |
| `/ws-staging` emptyDir volume | Staging area for FUSE mounts, archives, readiness marker |
| `debian:bookworm-slim` base image | FUSE tools + `squashfs-tools` |

**What is unchanged:**

- Content-addressed checkpoint system (`store.Snapshot()`)
- Manifest format and crash-safety guarantees (manifest written last)
- Periodic backstop mechanism — retained, but OFF by default as of §14.6
- SIGTERM teardown checkpoint (application-consistent, in sidecar)
- `workspaceId` as workspace identity (determines S3 prefix)
- Native sidecar lifecycle properties (§14.1: Job completion, termination
  ordering, startup ordering)
- Callback system
- Kueue admission (§15)

**Durability contract (§18) amends:**

- **§18.1** Concurrency model is unchanged: single-writer, serial-session.
  The `ReadWriteOnce` constraint is no longer enforced by PVC binding but by
  the platform's convention that sessions sharing a `workspaceId` are serialised.
- **§18.2** Source of truth: S3 archive is authoritative at all times. The
  emptyDir is a local cache; its contents are always reproducible from S3.
- **§18.7** RPO/RTO: RPO remains one checkpoint interval. RTO improves from
  O(n) file download to O(1) squashfs mount — measured per placement class
  rather than asserted here.

**Ownership table amends:**

The row "Sandbox Workspace PVC" is removed. The row "Sandbox Workspace S3
Backup" is amended: the `workspace-sync` sidecar now creates both
content-addressed objects AND squashfs archives during snapshot, and mounts the
archive during restore. No PVC is created, managed, or reaped by the operator.

#### §14.3 Pinned, read-only workspaces: builds and undo (Amendment 2026-09-07)

**The gap.** §14.2 gives every workspace-bearing pod the same treatment: restore
the *latest* checkpoint, mount it read-write, snapshot it periodically, snapshot
it again at teardown, and prune. That is right for an interactive sandbox and
wrong for everything else that wants to read a workspace.

Two callers now want to, and both are damaged by the sandbox behaviour:

- A **build** must compile the checkpoint it was asked for. Restoring *latest*
  means it races the session that triggered it and ships whatever the agent
  happened to have written by the time the pod scheduled.
- An **undo** ("take me back to checkpoint 3") has no in-place mechanism left.
  The workspace is an `emptyDir` and S3 is the source of truth, so there is
  nothing local to roll back.

The build case is not merely wrong, it is destructive. A build's tree fills with
`node_modules`, `dist` and caches. With read-write persistence the periodic
backstop uploads that as a legitimate checkpoint, the teardown snapshot uploads
it again, and **retention then counts those toward the bound — evicting the
user's real checkpoints to make room for build droppings.** With source history
living only in S3 (§14.2) and git removed, that loss is permanent and has no
second copy.

**Decision.** Two optional fields on `workspacePersistence`:

```yaml
workspacePersistence:
  workspaceId: "42"
  checkpointId: abc123     # unset = latest (sandbox behaviour, unchanged)
  readOnly: true           # unset = read-write (sandbox behaviour, unchanged)
```

`checkpointId` pins restore to one exact checkpoint. **A pin that does not
resolve is a hard failure**, never a silent fall back to latest: a build
shipping a different revision than the one requested, or an undo landing
somewhere other than where the user asked, is indistinguishable from success and
so is the worst available outcome. The pinned path also fetches
`checkpoints/<id>.sqsh` rather than the workspace-level `archive.sqsh`, because
the latter is whatever was checkpointed *last*.

`readOnly` disables every write to object storage: no periodic backstop, no
teardown snapshot, no retention pass, no `/checkpoint`, no `/flush`, no
`/restore`. The workload still gets a writable `/workspace` — the overlay's
upper layer is local scratch that dies with the pod, which is exactly what a
build wants.

**Enforced twice, deliberately.** The sidecar does not start the backstop or the
shutdown snapshot in read-only mode, *and* `Snapshot()` and `Prune()` refuse
outright with `ErrReadOnly`. The first is so a build does not generate a refused
checkpoint attempt every five minutes and bury a real failure in log noise; the
second is because the consequence of one path being missed is permanent data
loss, and a guard at the write closes every path at once, including endpoints
added later. The HTTP endpoints answer `409`, not `500` — the request is
well-formed and the workspace simply cannot do it, which a caller should be able
to tell apart from object storage being broken.

**Undo becomes a pod, not an operation.** With `checkpointId` available, undo is
a sandbox recreated with an older checkpoint pinned. No files are rewritten
under a running agent — which is what the previous `restore_git_sha` path did,
invalidating every file descriptor the agent held open — and the harness needs
no knowledge of checkpoints at all (waypoint ADR-036 §10). One field serves both
callers because they want the same thing: *this exact workspace state, and
nothing written back.*

**§19.6 improves as a side effect.** The build path previously received
`AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` directly in the environment of a
tenant-supplied image, which was a second credential channel into a workload and
a standing violation. Its source now arrives as a mounted filesystem, so the
build holds no object-store credential at all. A build that additionally
*uploads* artifacts still needs one for that, and it should be a scoped,
write-only credential for its own `builds/<deployment>/` prefix rather than the
workspace key it has stopped needing.

**Retention must not evict a deployed checkpoint**, and
`workspacePersistence.pinnedCheckpoints` is how that holds. Retention alone
knows only "newest N" and cannot see which checkpoint any deployment was built
from — that lives in the fleet's database — so the fleet passes the pinned set
in and those ids survive regardless of age.

Without it a long-lived deployment outlives its own source: the app keeps
serving, but it can no longer be reproduced, diffed, or rolled back into an
editable workspace, and nothing about serving the build reveals the loss.

A pin does **not** consume a retention slot. Keeping N recent checkpoints and
keeping the deployed one are separate promises, and making them compete would
let one old deployment quietly shrink a workspace's usable history. Naming a
checkpoint that no longer exists is inert rather than an error, so a stale
deployment record cannot fail a prune.

#### §14.4 App-rooted object layout (Amendment 2026-09-07)

**The gap.** Object keys had grown three unrelated shapes, one per component
that touched storage: `workspaces/<workspaceId>/...` for checkpoints,
`<workspaceId>/chat-attachments/...` for chat assets, `sessions/<sessionId>/...`
for agent output. Nothing tied an app's data together, so "delete this app",
"export this app" and "scope a credential to this app" were each a list of
places to remember rather than one prefix.

**Decision.** Every key an app owns is rooted at the app, then the workspace,
then a kind. Object storage has no directories — these are key prefixes — but
they behave as a tree for listing, deletion and credential scoping, which is the
whole point of the layout.

```
<bucket>/
└── <appId>/                                  ← ONE app = ONE prefix
    └── <workspaceId>/                        ← WHAT this is depends on the surface:
        │                                       Builder App tab (app-scoped)  → the APP id
        │                                       Playground     (session-scoped) → the SESSION id
        │                                       resolveHarnessWorkspaceId() decides; the
        │                                       platform never interprets it (see below)
        │
        ├── code/                             ═══ workspace-sync OWNS this subtree ═══
        │   ├── archive.sqsh                      newest snapshot, squashfs image
        │   │                                     · the O(1) restore fast path (§14.2)
        │   ├── objects/
        │   │   └── <sha256>                      immutable file content, content-addressed
        │   │                                     · deduped within this workspace only (§18.6)
        │   │                                     · swept by retention (§14.2)
        │   └── checkpoints/
        │       ├── LATEST                        pointer → newest checkpoint id
        │       ├── <checkpointId>.json           manifest: path → hash, mode, size
        │       │                                 · written LAST, so a partial run
        │       │                                   leaves an absent checkpoint,
        │       │                                   never a corrupt one (§18.3)
        │       └── <checkpointId>.sqsh           that checkpoint's own image
        │                                         · what a PINNED restore reads (§14.3)
        │
        ├── chat-attachments/                 ═══ waypoint SDK writes ═══
        │   └── <uuid>.<ext>                      images/files a user attached to a message
        │
        ├── builds/                           ═══ the build job writes ═══
        │   └── <deploymentId>/                   one directory per deployment
        │       └── ...                           · see §14.5 — <deploymentId> is
        │                                           currently the build JOB id, which
        │                                           is per-attempt, not per-deployment
        │
        └── artifacts/                        ═══ waypoint SDK writes ═══
            └── <path>                            renders, audio, exports (ADR-021)
```

**The two segments are not always different values**, and a reader looking at a
bucket listing needs to know that before it looks like a bug.

*App-scoped* — Builder App tab (`code-builders-workflow`), app `123`. Every
session of the app shares one workspace, which is the entire point: the coder
specialist's disk must survive a session ending. `workspaceId` **is** the app
id, so the first two segments repeat:

```
123/123/code/checkpoints/LATEST                 → "01J8F2..."
123/123/code/checkpoints/01J8F2....json         the manifest deploy 987 was built from
123/123/code/objects/9f86d0818...               a file inside it
123/123/builds/987/index.html
```

*Session-scoped* — Playground, app `123`, session `42`. Each session gets its
own isolated workspace (ADR-014), so the segments differ:

```
123/42/code/checkpoints/LATEST
123/42/chat-attachments/6b1e...png
123/42/artifacts/renders/scene001.mp4
```

The repetition in the app-scoped case is accepted rather than collapsed.
Special-casing it — emitting `<appId>/code/` when the two match — would make the
layout conditional on a value the platform is not supposed to interpret, and a
prefix would then mean different things at different depths depending on which
surface wrote it. One rule, applied always, is worth a duplicated path segment.

**Only `code/` is platform-owned.** The sidecar reads and writes that subtree
and nothing else; every list, stat, get, put and delete it performs is scoped to
`<appId>/<workspaceId>/code`, asserted by test rather than left to review. The
three sibling prefixes are written by the SDK and the build job, and the sidecar
never enumerates them.

That containment is what makes an app-rooted layout safe. Retention (§14.2)
deletes every object under `code/objects/` that no surviving manifest
references. Without a kind segment, that sweep would sit directly above the same
app's chat attachments and build artifacts:

```
        <appId>/<workspaceId>/          ← a sweep rooted here would reach
        ├── objects/                       everything below, including data
        ├── chat-attachments/   ⚠           retention knows nothing about
        └── builds/             ⚠
```

**`appId` is required on `workspacePersistence`.** There is no app-less location
in this layout, so a defaulted or guessed root does not fail — it writes a
workspace to a prefix nothing else addresses, and surfaces much later as an
empty restore with nothing in any log pointing at the cause. A caller with no
app id must not request workspace persistence; the SDK sets
`workspacePersistence` only when both ids are present.

**What `workspaceId` contains is the caller's business.** For code-builders it
is the app id, so every session of an app shares one workspace; elsewhere it is
session-scoped. The platform does not interpret it — it is the second path
segment, and callers needing the values to agree already share
`resolveHarnessWorkspaceId()`.

**`code/` is what makes an app-rooted layout safe to share.** Retention (§14.2)
deletes every object under `<prefix>/objects/` that no surviving manifest
references. Without a kind segment that sweep would sit directly above the same
app's chat attachments and build artifacts. With it, the workspace agent reads
and writes code and only code — every list, stat, get, put and delete in the
store is scoped to `<appId>/<workspaceId>/code`, which is asserted by test
rather than left to review.

**Paths are constructed by the platform, never passed in.** The CR carries
identity (`appId`, `workspaceId`, `checkpointId`) and nothing that can express a
prefix, bucket or segment — the same rule as §4 placement and §14 storage, and
it matters more here: the bucket is shared, so a caller that could name its own
prefix could read or write another app's data, and could aim retention's
prefix-scoped delete at it. On the SDK side the equivalent is a single key
module; the layout used to live in template strings in every file that touched
S3, which is how it came to have three shapes.

The sidecar builds the `code/` prefix independently, in Go, from the same two
ids — the two implementations cannot import one another and must agree.

**This is a breaking key change with no migration.** Nothing reads
`workspaces/<workspaceId>/...` after this. Existing checkpoints become
invisible rather than corrupt, so a workspace with history restores as new.
Either the old objects are copied to the new layout before rollout, or existing
workspaces start empty — a decision, not an oversight.

#### §14.5 The deployment entity is missing, and §14.3's pin has no supplier (Gap, 2026-09-07)

**Recorded as an open gap, not a decision.** §14.3 added
`workspacePersistence.pinnedCheckpoints` so retention cannot evict a checkpoint
a live deployment was built from. The mechanism is built and tested. **Nothing
can populate it**, because no deployment entity exists to be asked.

The tenant's intended model, and what of it exists:

```
  ┌─ DATABASE ─────────────────────────────────────────────────────┐
  │                                                                 │
  │   apps                          chat_sessions                   │
  │   ├── id            = 123 ✓     ├── id                     ✓    │
  │   │   (App tab is app-scoped, so this app's                     │
  │   │    workspaceId is also 123 — §14.4)                         │
  │   ├── tenant_id           ✓     └── pending_restore_       ✓    │
  │   ├── workspace_          ✓         checkpoint_id  (§14.3)      │
  │   │   generation                                                │
  │   │   (a CAS counter: records THAT something                    │
  │   │    was published, never WHAT)                               │
  │   │                                                             │
  │   └── current_deployment = 987   ✗ DOES NOT EXIST               │
  │       └── checkpoint_id          ✗ ── the pin's only source     │
  │                                     │                           │
  └─────────────────────────────────────┼───────────────────────────┘
                                        │
                    pinnedCheckpoints ◀──┘  always empty ⇒ §14.3 inert
                            │
  ┌─ OBJECT STORAGE ────────▼──────────────────────────────────────┐
  │                                                                 │
  │   123/123/code/checkpoints/<id>.json     ✓  retention-managed   │
  │   123/123/code/objects/<sha256>          ✓  swept (§14.2)       │
  │        │     ▲                                                  │
  │        │     └─ app-scoped: workspaceId IS the app id here,     │
  │        │        because a deployed app is built from the        │
  │        │        Builder App tab (§14.4)                         │
  │        │                                                        │
  │        └── ⚠ evictable even when deployment 987 was built       │
  │              from it — nothing marks it load-bearing            │
  │                                                                 │
  │   123/123/builds/987/...                 ✓  key reserved,       │
  │               ▲                             but 987 is today    │
  │               └── the build JOB id, per-attempt, not a          │
  │                   deployment id                                 │
  └─────────────────────────────┬───────────────────────────────────┘
                                │
  ┌─ RUNTIME ────────────────────▼──────────────────────────────────┐
  │                                                                 │
  │   deployment-987                         ✗ no per-deployment    │
  │   (today: static files at latest/web-build/, promoted by a      │
  │    counter — one live version, no addressable deployments)      │
  └─────────────────────────────────────────────────────────────────┘
```

The break is a single missing edge — deployment → checkpoint — and everything
downstream of it degrades quietly rather than failing.

Three of those four are real. `current_deployment` is not, and its absence
propagates:

| Missing | Consequence |
|---|---|
| No `deployments` row | Nothing knows which checkpoint a running deployment was built from, so `pinnedCheckpoints` is always empty and §14.3's guarantee is inert |
| No deployment id | `builds/<deploymentId>/` is currently keyed by the build **job** id, which is per-attempt — two builds of one revision produce two prefixes and neither is authoritative |
| No deployment lifecycle | "Roll back to the previous deployment" has nothing to name, and promotion is a CAS counter (`apps.workspace_generation`) that records *that* something was published, never *what* |

The failure this leaves open is silent and permanent: an app keeps serving while
the checkpoint it was built from ages past the retention window and is deleted.
Nothing about serving the build depends on that checkpoint still existing, so
the loss surfaces only when someone tries to reproduce, diff, or roll back the
deployment — and with git removed (waypoint ADR-037) and object storage the sole
source of truth (§14.2), there is no second copy.

**What the platform already provides**, and therefore what the gap actually is:
the operator accepts pinned ids, the sidecar honours them, retention exempts
them without consuming a retention slot, and an id naming a checkpoint that no
longer exists is inert rather than an error. The platform side is complete. What
is absent is a tenant-side record of which checkpoints are load-bearing, and the
step that passes them on each provision.

This ADR does not specify that record — a deployment's identity, lifecycle and
promotion semantics are tenant concerns (waypoint), not platform mechanism. It
states the contract the platform needs from it:

- a deployment MUST record the `checkpointId` it was built from, durably, before
  it can serve;
- every `EphemeralJob` for a workspace SHOULD carry the checkpoint ids of that
  workspace's retained deployments in `pinnedCheckpoints`;
- a deployment that is retired MAY drop its pin, at which point its checkpoint
  becomes ordinarily evictable.

**Interim mitigation.** Until that exists, `keepCheckpoints` is the only thing
standing between a deployed checkpoint and deletion. A fleet that deploys rarely
relative to its checkpoint rate should raise it (§14.2 bounds it at 50) and
accept the storage cost, which is linear and predictable — one compressed copy
of the workspace per retained checkpoint.

#### §14.6 Snapshots are taken on intent, not on a clock (Amendment 2026-09-07)

**The gap.** §14 specified a periodic backstop, and it ran unconditionally every
five minutes. Two costs, neither theoretical:

- Every run writes a full compressed squashfs image **twice** (the per-checkpoint
  archive and the workspace `archive.sqsh`) whether or not a byte changed. An
  idle sandbox shipped an entire workspace to object storage twelve times an hour.
- At twelve checkpoints an hour against a retention bound of five (§14.2), the
  checkpoints a user actually cared about were evicted by identical idle ones
  within roughly twenty-five minutes.

The content layer was never the problem — `putIfAbsent` uploads only new hashes,
so an unchanged tree costs a handful of `Stat` calls. The archives are the cost,
and they are rebuilt every time.

**The reference design does not do this.** The Cloudflare sandbox SDK
(`reference-projects/sandbox/sandbox-sdk`) has **no periodic snapshot anywhere**:
its container saves when suspended, and the platform deliberately declines to
destroy the container so that save can finish —

```ts
// devin/src/index.ts
async stop(sessionId: string, reason: string): Promise<void> {
  // On sleep the Devin CLI exits naturally and the entrypoint saves before
  // the container exits. Destroying here would interrupt that checkpoint.
  if (reason === 'suspended') return;
```

Checkpointing there is purely lifecycle-driven, to a single overwritten object
per session. §14's content-addressed store comes from the *other* reference
(Sandbox0) and stands; the periodic trigger had no support from either.

**Decision.** A snapshot is taken when something means it:

| Trigger | Owner | When |
|---|---|---|
| **User save** | the person | `POST /workspace/checkpoint`, from a Save action in the UI |
| **Teardown** | the platform | the sidecar's SIGTERM handler, after the workload exits (§14.1) |
| Periodic | opt-in | `WORKSPACE_SYNC_INTERVAL_SECONDS`, unset by default |

The periodic backstop is **off unless configured**. It remains available for an
unattended workload with nobody to press Save — a long batch job — where the
teardown checkpoint alone is too coarse.

**The user save path crosses four processes, and it has to.** The sidecar binds
`127.0.0.1` (§14.1), so nothing outside the pod can reach it:

```
frontend → BFF → SDK  ──starts──▶ save-workspace-workflow
                                        │  system/save-workspace
                                        ▼
                     sandbox harness (shares the pod's netns)
                                        │  POST 127.0.0.1:7070/checkpoint
                                        ▼
                          workspace-sync sidecar ──▶ object storage
```

The harness is a pass-through: it does not decide when to checkpoint, does not
know what one contains, and holds no object-store credential (waypoint ADR-037
§1) — the same reason it already proxies Metro on localhost.

**The workflow owns the trigger; the sidecar owns the data.** A save is a
platform operation a person asked for, so it runs through the workflow engine
like every other one, gaining an execution record, retry semantics and the same
observability — the division `submit-app-build` already uses.

It is worth being explicit about why the workflow does not move the data itself,
since its sibling `s3-sync-artifacts` does. That step can upload content because
the content is already in Postgres. A workspace snapshot's bytes are on
pod-local disk, and four things follow: routing them through the SDK means
pod → HTTP → SDK → object storage for every byte; no endpoint exposes the right
bytes (the editor's file listing deliberately skips `.git`, `node_modules` and
build output, while a snapshot is defined as *tracked, untracked and uncommitted
alike, `.git` included*); the squashfs image is built by `mksquashfs` against a
real local filesystem; and the teardown checkpoint fires after the workload
exits, a moment no caller outside the pod can act in.

Status codes are forwarded rather than flattened, because a person pressing Save
needs to know which of these happened: `503` no workspace persistence on this
sandbox, `409` the workspace is read-only (a build, §14.3), or `200` with an
empty `checkpointId` — the request was correct and this deployment has no object
storage. That last one is a success to the server and a failure to the user, and
the UI reports it as a warning.

**What this trades.** Unsaved work is now bounded by user behaviour, not by a
timer: a crash, a SIGKILL or node loss between saves loses everything since the
last one. That is the same exposure the reference design accepts, and it is why
the UI prompts for a save each time the preview refreshes with new work rather
than leaving the user to remember.

#### §14.7 Privilege belongs to the storage layer, not to the sandbox pod (Amendment 2026-09-25)

**Supersedes §14.2's privilege decision.** §14.2's squashfs archive, its
S3-as-source-of-truth and its rejection of a node-pinned PVC all stand. What is
withdrawn is the conclusion it drew from them: that the FUSE mount may live in a
container beside the tenant's workload.

**The evidence.** No sandbox requesting a workspace has ever started in a tenant
namespace. The EphemeralJob is created, the operator retries forever, and no Pod
is admitted:

```
pods "ej-sandbox-…" is forbidden: violates PodSecurity "restricted:latest":
  privileged            (container "workspace-sync" must not set privileged=true)
  allowPrivilegeEscalation != false   (workspace-sync)
  unrestricted capabilities           (workspace-sync, workspace-sync-shared)
  runAsNonRoot != true                (workspace-sync, workspace-sync-shared)
  runAsUser=0                         (workspace-sync, workspace-sync-shared)
```

The caller sees a step that never returns. Nothing reports a policy decision —
the failure is an admission refusal inside a controller's retry loop, three
systems away from the user waiting on it.

**This ADR contradicted itself for nineteen days.** §19.1 is normative and dated
2026-09-06. It requires `pod-security.kubernetes.io/enforce: restricted`,
`runAsNonRoot`, `runAsUser: 1000` and `drop: [ALL]` on the sandbox pod, names
§14's PVC as the storage control, and states the invariant that ties the table
together. §14.2 landed the next day as `2026-09-06b` and broke three of those
rows. §18.1 lost its enforcement in the same change: a workspace is
single-writer *because* sessions sharing a `workspaceId` are serialised by the
RWO PVC binding, and §14.2 removed the PVC without replacing the serialisation.

**Why the justification does not hold.** §14.2 argued:

> What keeps it inside §19.6 is *where* the privilege sits: the container is
> platform-authored and platform-owned … and the **tenant's workload container
> is unchanged**.

Pod Security Admission evaluates the **whole Pod**. The threat model §19 names
is *"tenant-authored agent code with a shell"* — the strongest on the platform —
and that code runs in this Pod. A privileged container beside it does not produce
a platform Pod containing a tenant container; it produces a privileged Pod
containing untrusted workload. **Authorship of a Pod spec is not a trust
boundary. What runs in the Pod is.**

That also disposes of relocating the Pod to a namespace whose policy permits
privilege: the tenant code travels with it.

§14.2 took the squashfs mechanism from the Cloudflare sandbox SDK and cited it as
prior art. Cloudflare runs each sandbox in **its own VM**, so a privileged mount
inside crosses no tenant boundary. This platform runs shared-kernel Pods under
`restricted`. The mechanism was portable; the isolation it assumed was not.

##### Decision

**The privileged filesystem operation moves out of the sandbox Pod and into
platform-owned node storage infrastructure. The sandbox Pod receives a volume and
stays `restricted`.**

```
tenant namespace — PSA restricted
┌───────────────────────────────────────────────┐
│ sandbox Pod                                   │
│   tenant workload                             │  runAsNonRoot, runAsUser 1000,
│                                               │  drop: [ALL], no device access,
│   /workspace           ← session identity     │  NO privileged container
│   /workspace/<reserved> ← app identity        │
└───────────────────────▲───────────────────────┘
                        │  volume, published by the plugin
┌───────────────────────┴───────────────────────┐
│ node-local scratch    THE WORKING FILESYSTEM  │  ordinary node disk;
│   the tree the workload reads and writes      │  nothing durable lives here
└───────────────────────▲───────────────────────┘
                        │  materialise ▲  /  checkpoint ▼
┌───────────────────────┴───────────────────────┐
│ node storage plugin   DaemonSet, one per node │  the ONLY privileged
│   publish → materialise  teardown → checkpoint│  component, platform-owned,
│   periodic checkpoint worker per publication  │  runs no tenant code
└───────────────────────▲───────────────────────┘
                        │
┌───────────────────────┴───────────────────────┐
│ object store          THE DURABLE RECORD      │  content-addressed objects,
│   nothing mounts this; the plugin alone       │  per-checkpoint manifests,
│   reads and writes it                         │  archive for O(1) restore
└───────────────────────────────────────────────┘
```

Three layers, three roles, and conflating any two of them is how this went wrong
before: **the object store is the durable record, node-local scratch is the
working filesystem, and the plugin is the mechanism that moves between them.**
The object store is never mounted. A design in which it were would be the remote
POSIX filesystem this amendment rejects.

Both workspace identities resolve into the one working tree — the app-scoped one
at a reserved directory inside the session's — and each checkpoint excludes the
other's root. Neither is a separate mount.

No container in the sandbox Pod performs a filesystem operation on the
workspace's behalf. That is the difference from §14.2, and it is the whole of it.

CSI volumes are a permitted volume type under the Restricted profile, which is
what makes this a resolution rather than a relocation. Every gain §14.2 bought is
kept: the archive remains the O(1) restore primitive, S3 remains the source of
truth once the pod is gone, the workspace is still not pinned to a node, and the
operator still does no PVC lookup-or-create. What changes is only **where the
mount happens**.

##### What is NOT adopted, and why

**A PVC per sandbox on `hcloud-volumes`.** Rejected on four counts, not one:
`ATTACHREQUIRED: true` puts attach/detach latency on the sandbox start path;
per-node attachment limits cap concurrency independently of CPU and memory; RWO
cannot serve a second workspace; and a 10 GiB floor prices a workspace that is
usually tens of megabytes. §14.2's node-pinning objection to `local-path` also
still stands. This is recorded explicitly because the cost argument alone invites
re-proposal.

**A general-purpose S3 filesystem driver.** Mountpoint for S3 is read-oriented
and lacks POSIX rename; JuiceFS needs a metadata engine, which is a new stateful
component on the critical path; s3fs-backed drivers are the same s3fs this
amendment exists to remove. All three solve a problem this platform does not
have. **The workspace is a checkpoint store with a local working layer, not a
mounted object store** — §14.2 established that and it is reaffirmed here.

**A PSA exemption for the operator's ServiceAccount.** PSA exempts usernames,
RuntimeClasses and namespaces. The Pod is created by the Job controller, not by
the operator's identity, so the exemption would not apply where it was intended
and would be too broad where it did.

**Lowering the namespace to `baseline`.** Baseline forbids `privileged` as well,
so it does not work; and it would void §19.1 for every other Pod in the namespace.

##### Checkpointing is this platform's contract, not a storage semantic

The node plugin's teardown RPC is the **boundary at which** a final flush and
checkpoint are performed. It is not a checkpoint primitive: the storage interface
defines removal of a publication and says nothing about application durability.
Writing it the other way would make this platform's durability contract read as
something the storage layer guarantees.

```
RUNNING
  ├── periodic checkpoint      driver-owned, per publication (§14.6 intent rules apply)
  └── user-initiated Save      see below

TERMINATING
  ├── final flush / checkpoint platform-defined
  ├── publication removed      storage interface
  └── volume unmounted
```

Using the teardown boundary preserves the ordering §14.1 chose the native sidecar
for: the kubelet tears the volume down after the workload's containers have
exited, so the tree is read only once it has stopped being written.

**Every checkpoint operation MUST be idempotent**, because these RPCs are retried
and reconciled. The store is content-addressed, so this is cheap to honour.

**Teardown requires proof, not inference.** A publication is released only after
the mount, the writer and the process are observed absent. Sandbox0 states the
same rule for the same reason — *"driver disappearance alone is never terminal
proof"* — and it is what makes §18.1's single-writer guarantee enforceable now
that the RWO binding is gone. **The node plugin owns the single active writer per
workspace, explicitly, and that replaces the serialisation §14.2 removed.**

##### The platform offers no workload-facing checkpoint API

Durability is bounded by the platform's own periodic checkpoint and its teardown
checkpoint. **The platform exposes no interface a sandbox workload can call to
trigger one**, and adding one would make the workload aware of a persistence
layer it is the point of this design to hide.

Two operations therefore remain outside that surface:

- **Restore is provisioning, not a control call.** A workspace is restored by
  creating a sandbox whose `workspacePersistence` names a `checkpointId`. The
  storage layer honours it when it materialises the volume. There is no
  operation that rewrites a running sandbox's tree, which also removes the class
  of fault where files change under open descriptors. §14.3's pinned read-only
  path is unaffected.
- **Enumerating checkpoints is a control-plane read.** Manifests are S3 objects;
  listing them requires no sandbox and no platform endpoint.

A **human-initiated** checkpoint is the one case the platform does serve, and it
is served as a Kubernetes resource rather than as a network endpoint: rare,
attributable, and worth an audit record. A request names a workspace, a session
and a target node; the node-local component acts only on publications it holds.
Authentication, authorisation, routing, reconciliation and audit come from the
API server rather than from a new control plane.

**The privileged component MUST NOT be addressable by a sandbox.** Today's
sidecar binds `127.0.0.1`, so nothing outside the pod can reach it; a node-level
endpoint a sandbox could dial would be a weaker boundary than the one being
replaced. A fleet reaches this capability through the platform's control plane,
never by connecting to the storage layer.

##### The tenant selects no storage configuration

Workspace identity travels as volume attributes. That mechanism carries an
explicit warning where attributes expose administrator-controlled parameters, so:

> **Tenant-authored resources MUST NOT be able to select volume attributes,
> object-store locations, host paths, mount options, credentials or any other
> driver configuration. Workspace attributes are generated exclusively by the
> operator from an authenticated workspace identity, and inline use of this
> driver is admission-restricted to the operator.**

`appId`, `workspaceId` and checkpoint identifiers are **opaque**. They name a
workspace; they must never become an indirect way to choose a bucket or a prefix.
A fleet that could would have recovered, by another route, the privilege this
amendment removes. This is §19.1's invariant applied to storage.

##### Single-writer, re-enforced for an app-scoped workspace

§18.1 is normative: a workspace is single-writer, serial-session. It held because
sessions sharing a workspace were serialised onto one node by the RWO PVC
binding, and §14.2 removed the PVC without replacing the serialisation. The
guarantee has been stated and unenforced since.

Whether that matters depends on what the workspace identity resolves to, and
there are two cases:

- **Session-scoped.** The workspace is the session's. One session provisions one
  sandbox at a time, so single-writer holds by construction and needs nothing
  added.
- **App-scoped.** The workspace is the APP's, so several concurrent sessions of
  one app resolve the same identity. Each is a different session, so nothing
  session-shaped constrains them, and they become concurrent writers of one
  tree. This is the case the RWO binding was carrying.

**The control plane holds the writer, in the sandbox registry.** A sandbox row
records the workspace it holds, and a partial unique index over active rows
permits exactly one. A second live sandbox for an app-scoped workspace is
refused rather than admitted as a second writer.

This is deliberately in the control plane and not in the storage layer. §14.7
moves the mount to node infrastructure, and a node plugin can enforce single
writer per NODE — which is not the guarantee: two sessions of one app may be
scheduled anywhere. The registry is the one place that sees every sandbox for a
workspace regardless of where it runs.

A refusal is not smoothed over. Two agents editing one tree produce a state
neither intended, so the caller decides whether to wait for the lease to expire
or report the workspace busy; the platform's part is to make the second writer
impossible rather than to choose between them.

##### A second workspace identity

The CRD carries `workspacePersistence.sharedWorkspaceId`, which provisions a
second instance against another identity under the same app. The platform's
obligations for it are exactly those above: it is a workspace, §18.1 applies to
it as to any other, and its container runs the same unprivileged posture as
every other container in the pod.

What a fleet mounts it at, why, and how it reconciles concurrent access across
its own sessions is that fleet's design and belongs in that fleet's ADR. The
platform provides the identity and the isolation; it does not decide what the
tree is for.

##### Until the storage layer exists

Sandboxes requesting a workspace do not start. That is the correct behaviour for
an unresolved contradiction in a normative contract: it fails closed, at
admission, rather than running tenant code beside a privileged container.

A workload that declares no workspace is unaffected and starts normally, which
makes provisioning without one a way to isolate this from an unrelated fault.
That is a diagnostic, recorded as one, and it is not a fix.

#### §14.8 Unbounded retention on request, and pins that arrive at any time (Amendment 2026-10-12)

**The gap.** Two things a workload may need from its snapshot history are not
expressible:

- **Keeping every snapshot.** `keepCheckpoints` is the retention bound
  (§14.2). The sidecar already treats `KEEP_CHECKPOINTS <= 0` as "delete
  nothing", but the EphemeralJob schema admits only 1–50 and the operator
  clamps to that range (`resolveKeepCheckpoints`), so a workload cannot ask for
  unbounded history.
- **Protecting a snapshot after the sandbox started.** `pinnedCheckpoints`
  (§14.3) exempts named snapshots from retention without consuming a slot, but
  it is read once, from the pod's environment, when the sandbox is created,
  and holds at most 50 ids. A snapshot that becomes worth keeping while the
  sandbox runs is pruned like any other.

**Decision.**

- **Unbounded on request.** The workspace spec gains `retainAllCheckpoints`,
  an explicit request for no bound, refused together with `keepCheckpoints`.
  The operator passes it to the sidecar as `KEEP_CHECKPOINTS=unbounded`, a
  word rather than a number so no reader mistakes it for a count, and the
  sidecar then deletes no checkpoint. Unset still means the default of five;
  out-of-range numbers are still refused at admission and clamped by the
  operator.
- **Pins in object storage.** A workspace may hold pin markers at
  `<appId>/<workspaceId>/pins/<checkpointId>/<holder>`, beside `objects/` and
  `checkpoints/` (§14.4). Whoever needs a snapshot kept writes a marker naming
  itself as the holder and deletes it when it no longer needs it. The sidecar
  never writes this subtree; at every prune it lists the markers and treats
  each checkpoint that has at least one as pinned, together with
  `pinnedCheckpoints`. As with every pin, a marked checkpoint does not consume
  a retention slot, and a marker naming a checkpoint that no longer exists is
  inert.

Neither changes how snapshots are taken, what they contain, or how they are
restored.

**What this trades.** An unbounded workspace keeps one compressed image per
snapshot for its whole life, because images do not share blocks (§14.2); its
storage is the workload's choice and cost. A prune costs one extra list of a
small prefix.

#### §14.9 A reader may refresh its shared workspace in place (Amendment 2026-10-25)

**The gap.** A sandbox that reads a shared workspace (`sharedWorkspaceId` with
`sharedWorkspaceReadOnly`) restores it once, at start. A writer's later
checkpoint reaches it only through a new sandbox, so a long-lived reader works
from a tree that is older than the shared workspace for the rest of its life.

**Decision.** The workspace spec gains `sharedWorkspaceRefresh`, admitted only
together with a `sharedWorkspaceId` read with `sharedWorkspaceReadOnly` (a CEL
rule on the EphemeralJob). The operator passes it to the shared workspace's
sidecar as `WORKSPACE_REFRESH=true`; the sidecar refuses to start with it on a
writable, pinned or archive-mounted workspace.

- **Layout.** The shared root (`/workspace/.global`) is a relative symlink to
  one complete file-by-file restore, a *generation*, under
  `/workspace/.global-gen/<n>`. At start, generation 1 holds `LATEST`, or is
  empty for a workspace never checkpointed.
- **`POST /refresh`**, on the sidecar's loopback port like `/checkpoint`,
  serialised with every other save and restore. It reads `LATEST`; if that is
  the checkpoint the reader holds it answers `200 {"outcome":"unchanged"}`.
  Otherwise it restores that checkpoint into generation n+1, hands it to the
  workload's uid, and repoints the link with a rename, answering
  `200 {"outcome":"refreshed","checkpoint":<id>,"files":<n>}`. Any failure
  answers non-2xx `{"outcome":"failed","error":...}`, removes the partial
  generation, and leaves the link and the tree it names unchanged.
- **Visibility.** A writer's `/checkpoint` answers 200 only after the manifest
  and `LATEST` are written, so a refresh issued after that answer sees it.
- **No tree is rewritten under a reader.** A generation is never modified once
  the link names it. The swap is atomic, so a reader sees the whole old tree or
  the whole new one. The generation just replaced is kept, so a process that
  resolved the link before the swap still reads a tree that exists; the one
  before it is removed. This is what keeps refresh clear of §14.7's objection
  to operations that rewrite a running sandbox's tree.
- **Never checkpointed.** The session snapshot skips symlinks, and
  `.global-gen` joins `.global` in the derived-tree exclusions, for both the
  file walk and the archive.

A reader's local edits to its tree are not saved, as before, and a refresh
replaces them with the newer checkpoint. When §14.7's storage layer replaces the
sidecar, refresh is carried over as a reader's request to materialise a newer
generation and switch to it. It is not a write path.

### 15. A workload queue (Kueue) and a durable agentic state machine (Amendment 2026-09-06)

**The gap, in this ADR's own words, from §"Negative / Trade-offs" above:**
*"Admission rejection is the expected steady state, and this ADR provides no
queue... a batch API whose common case is rejection is unusable without a
queue and a submitter-visible position in it... this ADR does not settle
[whether admission is synchronous] and must be decided before the job path
carries production load."* This amendment settles it.

**Decision: adopt Kueue as the admission/fairness layer, in front of the
mechanism this ADR already owns — not in place of it.** Kueue does not
replace `ephemeral-job-operator`, CAPI, Crossplane, or cluster-autoscaler; it
sits between "a fleet submitted an `EphemeralJob`" and "the operator creates
the underlying Job/Pod and lets the autoscaler see unschedulable demand"
(§3). Concretely:

- Each tenant namespace gets a Kueue `LocalQueue`, pointing at a shared
  `ClusterQueue` scoped to the `burst-tenant` resource class this ADR already
  defines (§5, §10). The `ClusterQueue`'s quota *is* the enforcement point
  this ADR's `ResourceQuota`/`scopeSelector` mechanism (§5) used to be —
  Kueue's admission check replaces it, rather than sitting alongside a
  second, redundant quota; `maxNodes` (§2) is unaffected, since it bounds the
  cell, not the fleet.
- `ephemeral-job-operator`, on reconciling an `EphemeralJob`, creates a Kueue
  `Workload` object representing its resource ask (Kueue's supported
  extension point for a custom controller, the same integration model
  batch/v1 Job, JobSet, and RayJob use) and waits for it to be admitted
  before creating the underlying Job/Pod — this is the one new step in a
  reconcile loop that otherwise proceeds exactly as it does today.
- Fairness, priority, and preemption ordering are Kueue's own mechanisms
  (`ClusterQueue` fair-sharing, workload priority), not new code this
  operator has to write — the `burst-tenant` `PriorityClass` (§5) continues
  to set the *pod-level* preemption floor against platform infrastructure;
  Kueue's priority governs fairness *among* burst-tenant workloads
  competing for the same `ClusterQueue`, a distinct axis this ADR did not
  previously have at all.
- Kueue reports pending-workload position/count on the `Workload` object,
  which the operator projects into `EphemeralJob.status` the same way it
  already projects pod/node conditions (§7) — so a submitter sees "queued,
  position N" rather than a rejected pod with no further signal.

**The state machine gains the phases Kueue's own admission step requires,
plus one this ADR's workspace-persistence work (§14) already implies but
never named:**

```go
const (
    PhaseAccepted     Phase = "Accepted"     // CR created, not yet admitted
    PhaseQueued       Phase = "Queued"       // Kueue Workload pending admission
    PhaseAdmitted     Phase = "Admitted"     // Kueue granted quota; Job/Pod about to be created
    PhaseProvisioning Phase = "Provisioning" // unchanged (§7): pod pending, capacity being created
    PhaseRunning      Phase = "Running"      // unchanged
    // No Checkpointing phase. An earlier revision had one, for a
    // finalizer-gated flush that no longer exists (§14.1): the teardown
    // snapshot happens inside the pod on SIGTERM, so there is no operator-side
    // state to represent.
    PhaseSucceeded    Phase = "Succeeded"
    PhaseFailed       Phase = "Failed"
    PhaseTimedOut     Phase = "TimedOut"
    PhaseCancelled    Phase = "Cancelled"    // new: an explicit submitter cancellation, distinct
                                              // from a timeout or a failure
)
```

`PhasePending` (§7's original name) is renamed `PhaseAccepted` for clarity now
that there are two distinct kinds of waiting (`Queued` before Kueue admits,
`Provisioning` after, while capacity is created) where one undifferentiated
`Pending` used to cover both — a submitter previously could not tell "waiting
on quota" from "waiting on a node," which is exactly the ambiguity §7's
`ConditionCapacity` reasons (`WaitingForCapacity` vs `QuotaRejected`) already
existed to resolve for the second half; `Queued` extends the same principle
to the first half.

**Kueue's operating model, decided explicitly rather than left to defaults.**
Kueue offers more than queue-and-admit, and the elastic-capacity setting makes
several of its options load-bearing rather than cosmetic:

| Mechanism | Decision | Reason |
|---|---|---|
| Fair sharing between `LocalQueue`s | **Enabled** | the reason for adopting Kueue at all (§15 opening) |
| `waitForPodsReady` | **Enabled, with a placement-class-derived timeout** | see the warning below — the default is actively dangerous here |
| Requeue on readiness timeout | **Enabled, with capped exponential backoff** | prevents an unschedulable workload monopolising an admission slot |
| Preemption within `burst-tenant` | **Enabled** | fairness needs it; the pod-level floor against platform infrastructure remains the `PriorityClass` (§5), which Kueue does not touch |
| `ProvisioningRequest` admission check | **Optional optimisation. MUST NOT be load-bearing** | see below — the normative mechanism is unschedulable-pod-driven scale-up (§3), which works on every autoscaler build |
| All-or-nothing / gang admission | **Not applicable today, not disabled** | every workload here is a single pod; this becomes required the moment a multi-pod shape (JobSet, indexed Job) is introduced |
| Topology-aware scheduling | **Rejected for now** | no gang or locality requirement exists for single-pod workloads; revisit with multi-pod |

> **`waitForPodsReady` has a sharp edge on burst capacity, and its default
> configuration violates §11.** Its purpose is to catch workloads admitted but
> never becoming ready, and its remedy is to evict and requeue. On existing
> capacity that is correct. On burst capacity, "admitted but not ready" is the
> *normal* state for as long as a node takes to join — and §11 already
> establishes, from a real incident, that deleting a workload whose node is
> mid-join makes the autoscaler reverse the scale-up it had already started,
> so the next attempt begins the same wait from nothing and the system
> thrashes instead of converging. A `waitForPodsReady.timeout` left at a
> pod-start-shaped default would therefore reintroduce exactly the failure
> §11 exists to prevent, at a new layer.
>
> Therefore: `waitForPodsReady.timeout` MUST be set from the placement class's
> *provisioning timeout* — §17.2's terminal threshold, not its p95 SLO target,
> for exactly the reason §17.2 gives — and eviction MUST NOT fire while the
> workload's pod reports the provisioning-in-progress signals §12 defines
> (`TriggeredScaleUp`, `PodScheduled=false` with a scale-up in flight).
> Eviction is for workloads that are stuck, never for workloads that are
> waiting.

**Why unschedulable-pod-driven scale-up stays the normative mechanism, and
`ProvisioningRequest` is an optimisation on top of it.** §3 already decided
that scaling is driven by unschedulable demand rather than by a control loop
the platform writes, and that mechanism works on every cluster-autoscaler
build. `ProvisioningRequest` inverts the order — it reserves capacity *before*
Kueue admits, so a workload does not become `Admitted` only to sit pending —
which is a genuine improvement to the admitted-but-not-ready window
`waitForPodsReady` exists to police. But making it normative would make a
load-bearing scheduling property depend on a feature of whichever autoscaler
build the hub happens to run, and this platform's autoscaler is a hub
component on the CAPI provider path (§17.1), not something a spoke controls.

The decision is therefore deterministic rather than conditional: **the
platform's correctness MUST NOT depend on `ProvisioningRequest`.** Where it is
available it MAY be enabled, and its only permitted effect is to shorten the
provisioning wait; where it is absent, behaviour is unchanged and no contract
in §§16–19 is weakened. Any future change that makes admission *depend* on it
is a change to §3 and must be argued there.

**This is additive to §7 and §8, not a rewrite of either.** The controller
still authors the Job/Pod, still owns exactly the state machine (now richer),
still writes placement directly (§4). Kueue governs *when* the controller is
allowed to proceed, not *what* it creates or *where*.

### 16. The durable work contract (Amendment 2026-09-06)

Normative. This section replaces an earlier draft that listed these as future
amendments; review was correct that they are API surface, not post-launch
hardening. "MUST" here binds the operator's implementation, not a fleet.

**16.1 Identity and idempotency.** Every submission MUST carry a
fleet-supplied `requestId`, unique per logical unit of work and stable across
retries. The CR's `metadata.name` is derived from it deterministically (§7
already does this for sandboxes, from the session id, and reuses on `409
Conflict` — this generalises that behaviour and makes it the contract rather
than an implementation detail of one path). Consequences, all MUST:

- A resubmission with the same `requestId` and an identical spec returns the
  existing work item. It is not a new execution and MUST NOT produce a second
  pod.
- A resubmission with the same `requestId` and a *different* spec is rejected
  with a terminal `SpecConflict` reason. Silently honouring either the old or
  the new spec is forbidden — both are wrong for a caller that believes it
  submitted the other.
- Idempotency is enforced at the CR, which is the durable record. A caller
  that never observes its own response still has exactly one work item.

**16.2a Lifecycle notification is a contract, and Service mode has two events
(2026-10-02).** Recorded because the code said the opposite and a fleet built
against the comment rather than the behaviour.

Job mode receives one event, the terminal one. **Service mode receives two kinds**:
`Running` when the workload starts serving, and a terminal event when it ends —
pod failure, pod exit, the never-ready bound, idle reap or timeout. Both are
supported contract. The operator posts them; an earlier comment attributed the
callback to the result sidecar and was wrong.

`Running` fires once per POD, not once per workload. A Service-mode workload whose
pod is lost gets a replacement rather than a terminal state (§8), so the caller is
told it is serving again — a second `Running`, which a receiver reads as "replaced".
Without that, a caller holding state about the previous pod would never learn it had
gone, and the alternative — a terminal event on pod loss — would destroy sessions
that a node restart currently rescues.

**Cancellation and deletion notify nothing.** `spec.cancelled` reaches a terminal
phase without a callback, and a deleted EphemeralJob is left to garbage collection.
Both are caller-initiated, so the caller already knows, and reporting a deletion
would require a finalizer — which would make this operator a blocker on garbage
collection, on the teardown path. An out-of-band deletion is therefore unreported
by design; a caller that needs to detect one compares what it holds against what
exists.

**The payload identifies the EVENT and the INCARNATION, and both are needed.** A
caller may recycle a workload by deleting the EphemeralJob and creating another
under the same name, so the job name identifies neither. The event key deduplicates
repeats of one event. The `uid` separates incarnations — and it is not redundant: the
terminal event key is derived from `requestId` when one is set, so a caller that
derives `requestId` from the same session as the name produces IDENTICAL terminal
keys for both incarnations. In that case `uid` is the only field that tells them
apart, and a caller matching on name alone would end a live workload on a
redelivered event from its predecessor.

**16.2 Execution semantics: at-least-once throughout, with a stable
idempotency key at every boundary.** The platform does not promise
exactly-once *execution* — a node can die mid-run and the work is retried,
which is the correct behaviour for a job. Fleets MUST treat the workload body
as retryable and MUST NOT assume a single execution.

**Terminal notification is at-least-once delivery with a stable terminal-event
key — not exactly-once side effects.** An earlier draft of this section
claimed the latter on the strength of `ConditionCallbackDelivered` (§7), and
that claim was wrong. The marker makes *reconciliation* idempotent — a resync,
a status write or an operator restart does not re-POST — but it cannot make
*delivery* exactly-once, because there is an unavoidable window between the
receiver committing its side effect and the operator persisting the condition:

```
POST callback ──► receiver commits side effect
                          │
                  operator crashes here
                          │
        ConditionCallbackDelivered never persisted
                          │
                  operator restarts, re-POSTs
                          ▼
                  duplicate delivery
```

No durable marker on the sender closes that window; only the receiver can.
The platform therefore promises, and a fleet MUST design against:

- Every terminal callback carries a stable `terminalEventId`, derived from
  the work item's `requestId` and its terminal phase. It is identical across
  every redelivery of the same outcome and different for any other outcome.
- Delivery is **at-least-once**. `ConditionCallbackDelivered` suppresses the
  common duplicate (the reconcile-driven one), which is a real and worthwhile
  reduction, but it is an optimisation of delivery count, not a guarantee of
  delivery cardinality.
- The receiver MUST deduplicate on `terminalEventId`. A receiver that does
  not is not protected by anything on this side of the boundary.

This is deliberately the same posture as the execution contract above: the
platform gives a stable key and honest at-least-once semantics; exactly-once
*effects* are achievable only at the endpoint that owns the effect.

**16.3 Retry classification and budget.** Failures MUST be classified before
they are retried, because the classes have opposite correct responses:

| Class | Example | Response |
|---|---|---|
| Infrastructure-transient | node evicted, image pull timeout, DNS race on a cold node (§8) | retry, counts against budget |
| Capacity | `QuotaRejected`, `CapacityUnavailable` (§12) | requeue in Kueue, does NOT count against the retry budget |
| Workload-terminal | non-zero exit, `podFailurePolicy` match | terminal, no retry |
| Platform-terminal | `SpecConflict`, malformed spec, admission rejection | terminal, no retry |

The retry budget is bounded per work item (`spec.retryLimit`, default 3) and
is a count of *infrastructure-transient* attempts only. Capacity waiting is
explicitly not failure: a workload can sit queued indefinitely without
consuming retries, which is the whole point of §15's queue.

**The classification MUST be expressed in native Job semantics wherever
Kubernetes can enforce it, not re-implemented in controller logic.** In
`mode: Job`, `podFailurePolicy` is the mechanism: `Ignore` for the
disruption-shaped conditions that make a failure infrastructure-transient
(`DisruptionTarget` — preemption, node drain, eviction), `FailJob` for
workload-terminal exit codes. That keeps the operator out of the business of
re-deriving, from pod status, a judgement the API server will make correctly
and consistently — and it means the table above is a specification of
configuration rather than of new code. The operator's own classification
logic is then confined to what `podFailurePolicy` cannot see: capacity
conditions (§12), which are properties of the *scheduling* attempt rather
than of a pod that ran. `mode: Service` has no `Job` object and therefore no
`podFailurePolicy`; its restart behaviour remains the `RestartPolicy: Always`
§8 already sets, and its terminal conditions remain the idle clock and
explicit deletion.

**16.4 Cancellation, and the race it creates.** Cancellation is a spec-level
request (`spec.cancelled: true`), never a delete. It MUST be resolvable at any
phase, and the resolution MUST be deterministic:

- `Accepted`/`Queued`/`Admitted` → the Kueue `Workload` is withdrawn, no pod
  is ever created, terminal phase `Cancelled`.
- `Provisioning`/`Running` → the pod is deleted, terminal phase `Cancelled`.
- Already terminal (`Succeeded`/`Failed`/`TimedOut`) → cancellation is a
  no-op. The terminal phase MUST NOT be overwritten; a result that already
  happened is not undone by a later cancel.
Cancellation is immediate from every phase, with no exception for workspace
persistence. An earlier revision made `Checkpointing` wait for an in-flight
flush; that phase and that flush are both gone (§14.1). A cancel now deletes
the pod, and the uncommitted work is protected by the same mechanism as every
other teardown — the kubelet SIGTERMs the workload, then the native sidecar,
which takes its final checkpoint on the way out.

**16.5 Recovery.** Each named failure has a defined convergence path, and none
of them depend on in-memory state:

- **Operator restart.** All state lives in the CR's `status` and in the Kueue
  `Workload`; the operator reconstructs from a watch on both. A pod that
  exists without a live CR is garbage-collected by ownerRef; a CR whose pod
  vanished re-enters `Provisioning`, subject to the retry budget. **The
  workspace PVC is exempt from ownerRef GC (§14) and MUST survive every
  recovery path in this list.**
- **Kueue restart.** `Workload` objects are durable API objects in the
  spoke's own etcd. Admission state is re-derived; already-admitted workloads
  are not re-queued behind newly submitted ones.
- **Hub partition / autoscaler failure.** See §17 — these do not stop
  admission or execution, only the creation of *new* capacity.
- **Stale work detection.** A work item in a non-terminal phase whose pod has
  not existed for longer than `provisioningGrace` MUST be re-driven or failed
  explicitly. §11's rule still binds and is the sharp edge here: a workload
  waiting on a node that is genuinely still being provisioned MUST NOT be
  deleted, so staleness is measured from *last observed progress*, not from
  submission time.

### 17. Control-plane availability contract (Amendment 2026-09-06)

Normative, and derived from where the components actually run rather than
asserted: cluster-autoscaler is a **hub** component
(`manifests/hub-core-services/cluster-autoscaler/`, driving CAPI
`MachineDeployment`s through a management kubeconfig), while Kueue, the
operator, the CRs and the workloads all run on the **spoke**. That split is
the whole contract.

**17.1 What a hub partition does and does not break.**

| Capability | During a hub partition | Why |
|---|---|---|
| Submitting new work | **Works** | CR is written to the spoke's own API server |
| Admission / queueing / fairness | **Works** | Kueue and its `Workload` objects are spoke-local |
| Running work that fits existing capacity | **Works** | scheduler and kubelet are spoke-local |
| Work already running | **Unaffected** | no hub component is in the data path |
| Workspace checkpoint/restore (§14) | **Works** | S3 endpoint is reached directly from the spoke |
| **Provisioning new burst nodes** | **Blocked** | autoscaler → CAPI → provider API all traverse the hub |
| Scale-down / node reclamation | Blocked | same path |

The single degraded behaviour is therefore precise: **during a hub partition
the cell cannot grow.** Work that fits on existing capacity is admitted and
runs normally; work that needs a new node stays `Queued` with
`WaitingForCapacity` rather than failing, and drains when the hub returns.
This is materially stronger than the pre-amendment posture, where the same
condition surfaced as admission *rejection* (§15) — queueing converts a hub
outage from an error the caller must handle into latency it must tolerate.

**17.2 Objectives.** These are the contract; the numeric targets are fleet
configuration, not constants of the architecture:

- **RTO, new-work admission: unaffected by hub availability.** Not a target —
  a structural property of 17.1. Admission depends on no hub component, and a
  regression here is a design break, not a missed SLO.
- **Capacity recovery after a hub partition heals — an SLO and a threshold,
  which are different things.** An earlier draft of this section called the
  p95 cold-start budget a "bound," which is a category error: a p95 is a
  percentile, and roughly one attempt in twenty exceeds it by definition. A
  percentile cannot bound anything. The contract is therefore two quantities,
  not one:
  - **Capacity-recovery SLO (a target):** `p95(autoscaler resync + node join)
    ≤ the placement class's declared cold-start budget` (§11). This is the
    number to alert on and to hold the platform to.
  - **Provisioning timeout (a threshold):** a separate, strictly larger value
    at which an individual workload's wait is declared terminal
    (`CapacityUnavailable`, §12) rather than continuing. It exists to stop
    one workload waiting forever; it is not a promise about the distribution.
  - The two MUST NOT be set to the same value. Setting the terminal threshold
    at the p95 target guarantees that ~5% of provisioning attempts are failed
    while they are behaving exactly as designed — which is §11's thrash
    failure re-created by arithmetic rather than by configuration.
- **RPO for work items: zero.** Work items are API objects; nothing about a
  hub partition can lose one.
- **Queued work survives a hub partition, a Kueue restart and an operator
  restart** (16.5). Queue *position* is a derived view and MAY be recomputed;
  the work item and its admission state MUST NOT be.

**17.3 Explicitly not claimed.** A spoke API-server or etcd failure is a
different failure domain and is out of scope for this ADR — it takes the
workloads with it and is the spoke's own HA problem. This section is about the
hub dependency only, which is the one this ADR introduced.

### 18. Workspace durability contract (Amendment 2026-09-06)

Normative. This section closes the items §14 left open.

**18.1 Concurrency model — stated as a product property, not an
implementation footnote.** A workspace is **single-writer, serial-session**.
Exactly one sandbox pod may have a workspace mounted at a time; sessions
sharing a `workspaceId` are serialised onto the same node by the RWO PVC
binding (§14). This is a deliberate scope limit, and it is the correct one for
a coding agent editing a working tree, where concurrent writers would produce
a tree neither session intended. Multi-reader and multi-writer workspaces are
**not** supported and MUST NOT be presented as available; a workload class
that needs them requires a different storage primitive (RWX) and a different
conflict model, and is out of scope for this ADR rather than a tuning change
to it.

**18.2 Source of truth, and it changes by phase.** This MUST be unambiguous
because restore correctness depends on it:

- While a sandbox is running, the **PVC is authoritative**. S3 is a lagging
  copy.
- Once the pod is gone, the **latest S3 checkpoint manifest is
  authoritative**. The PVC may still exist and MAY be reused as a fast path,
  but only after verification (18.4).
- A `finalized` git commit (waypoint ADR-036 §10) is authoritative for
  *project history* and is never overwritten by a workspace restore. Restoring
  a checkpoint changes the working tree; it MUST NOT rewrite committed
  history.

**18.3 Consistency.** Checkpoints are **crash-consistent, not
application-consistent.** The snapshot engine reads the tree while the agent
may still be writing it, so a checkpoint captures a point-in-time filesystem
state, not a quiesced one. This is acceptable *because* of when checkpoints
are taken: the on-demand trigger (§14) fires at agent turn boundaries, when
the agent is not mid-write, so the common case is quiescent in practice
without needing a freeze primitive Kubernetes does not offer. The periodic
backstop makes no such claim and MUST be treated as crash-consistent only.
Manifests are written **last and atomically**: a manifest exists only if every
object it references was fully uploaded first, so a partial upload is an
absent checkpoint rather than a corrupt one.

**18.4 Corruption detection.** Every object is stored under a key derived from
its content hash (§14). On restore the engine MUST verify each downloaded
object against the hash the manifest names, and MUST fail the restore loudly
rather than materialise unverified bytes. This is close to free given the
hashing the dedup path already performs, and it is the difference between
"restore failed" and a workspace that silently contains something other than
what was checkpointed.

**18.5 Encryption and key management.** Objects MUST be encrypted at rest.
Server-side encryption at the object store is the baseline requirement.
Application-layer encryption before upload (the model Sandbox0 uses, per
`docs/sandbox/snapshot-restore`) is **not** adopted: it defeats
content-addressed dedup unless keyed deterministically, and deterministic
keying reintroduces the correlation leak the encryption was for. The
consequence MUST be stated rather than hidden — the object store operator can
read workspace contents, so a workspace is only as confidential as the
storage account holding it. Per-tenant key separation is a real requirement
for a future multi-tenant confidentiality claim and is **not** satisfied
today.

**18.6 Retention and garbage collection.** Checkpoint objects are
content-addressed and therefore shared between checkpoints, so per-checkpoint
deletion is unsafe without reference tracking. The resolution:

- Object keys MUST be **scoped per `workspaceId`**. Dedup applies within a
  workspace, not across them. This gives up cross-workspace dedup and buys
  three things worth more than it: deletion becomes a prefix operation, a
  tenant's data is separable on request, and one workspace's checkpoint can
  never be a load-bearing dependency of another tenant's.
- Retention is **N most recent checkpoints per workspace plus all
  `finalized`-referenced state**, N being fleet configuration.
- GC is a mark-and-sweep over one workspace's prefix, run by the same
  long-interval reconcile that reaps abandoned PVCs (§14), and MUST be
  conservative: an unreferenced object is deleted only after a grace period,
  because the alternative failure is unrecoverable.
- A workspace's entire prefix is deletable in one operation, which is what
  makes a tenant deletion or data-retention obligation satisfiable at all.

**18.7 RPO/RTO.** RPO is bounded by checkpoint cadence: **zero for
pod-level failures** (the PVC survives, §14) and **one checkpoint interval for
node-level loss**. RTO for workspace availability after node loss is a fresh
PVC plus a full restore of the latest manifest, which scales with workspace
size and MUST be measured per placement class rather than asserted here.

### 19. Tenant isolation contract (Amendment 2026-09-06)

Normative, and consolidating what was previously scattered across this ADR,
ADR-047, and code. The workload this protects against is **tenant-authored
agent code with a shell**, which is the strongest threat model on the
platform.

**19.1 The boundary, in the order a request crosses it.**

| Layer | Control | Owner | Where it lives today |
|---|---|---|---|
| Namespace | one per tenant; fleets cannot author cluster-scoped resources | Platform | ADR-047 Tier 1/2/3 |
| Pod Security | `pod-security.kubernetes.io/enforce: restricted` | Platform | `universal-tenant/templates/namespace.yaml` |
| Pod runtime | `runAsNonRoot`, `runAsUser: 1000`, seccomp `RuntimeDefault`, `drop: [ALL]`, read-only root + explicit tmpfs | Platform (operator authors the pod) | `buildPodSpec` (§8) |
| Placement | `nodeSelector`/toleration/`priorityClassName` unrepresentable in the fleet-facing CR | Platform | §4, §7 |
| Quota / fairness | Kueue `ClusterQueue`, `burst-tenant` PriorityClass | Platform | §5, §15 |
| Network egress | cluster-wide default-deny `CiliumClusterwideNetworkPolicy` | Platform | `sandbox-network-policy.yaml` — **not effective today, §19.2/§19.3** |
| Credentials | single-channel injection at the proxy layer; no credential in the tenant container | Platform | `agent-vault` — **partially true today, §19.6** |
| Storage | PVC provisioned and mounted by the operator; fleets cannot author PVCs | Platform | §14, ADR-047 Tier 3 exclusion |

The invariant tying these together, and the one that MUST hold for any future
addition: **every control in this table is enforced on an object the platform
authors, not on one a fleet submits.** That is why §4's authorship argument
generalises — a fleet cannot omit, relabel or weaken any row above.

**19.2 A live gap, stated rather than implied.** The sandbox egress policy
currently contains a stopgap `toEntities: world` rule permitting outbound
HTTPS to any host on 443, because Cilium's FQDN cache does not populate on
this platform and the intended `toFQDNs` allowlist consequently enforces
deny-all. The file documents this honestly; this ADR elevates it, because a
tenant-isolation contract that describes the *intended* allowlist while the
*effective* posture is open-egress-on-443 would be false. **The effective
egress posture for tenant agent code today is: any host, port 443.** Data
exfiltration by tenant-authored code is therefore not currently prevented by
network policy. The compensating controls are the credential boundary (19.1 —
the tenant container holds no platform credential) and the fact that the
allowlist it replaced already contained `github.com`, itself an exfiltration
path. This MUST be closed before a confidentiality claim is made to any
tenant, and its revisit trigger is already recorded in the policy file.

**This is a blocking precondition on §19 as a whole, not a caveat inside it.**
The threat model this contract names is tenant-authored agent code with a
shell (§19 preamble); unrestricted outbound HTTPS is not a partial failure of
that boundary but the absence of one of its load-bearing controls. §19's other
rows are enforced and verifiable today; this one is not, and the contract is
therefore **conditionally satisfied, with the condition named in §19.3**.

**19.3 The replacement egress control — specified here, not yet built.** The
`toFQDNs` approach MUST NOT be the sandbox egress control. **An earlier draft
justified this by calling the FQDN path "exhausted." That was wrong, and the
correction strengthens the decision rather than weakening it.** The path is not
exhausted — it is diagnosed and unfixed, which is a different and more
actionable thing (`.agents/spec/enhancements/2026-08-31.md`, items 9–11):

- The mechanism is established, not mysterious: `ip rule` priority 9 sends
  fwmark `0x200/0xf00` to table 2004 (`local default dev lo`), so a
  TPROXY-matched DNS packet is **misrouted rather than dropped** and never
  reaches the DNS proxy socket. Every hop up to local delivery is measured
  correct; `proxy received 0` is the only failure.
- The obvious fix is **falsified with a reason**: the priority-8 exemption
  (`to 100.64.0.0/10 lookup 52`) covers *tailnet* destinations, and a DNS query
  to CoreDNS is addressed to a **pod**. The notes say it directly — "same class
  of fault, different path, and it needs its own exemption" — and that
  exemption has not been written.
- The exemptions that do exist live only in the mangle-guard DaemonSet
  (`cilium-addon-hybrid.yaml`), which is `nodeSelector`-pinned to
  `node-role.kubernetes.io/control-plane`. **Every sandbox runs on a worker,
  where none of them are applied.**

The reason to build an independent control is therefore not that the FQDN path
cannot be repaired, but that repairing it is **upstream-grade work on Cilium
1.17.18 with no established fix, and diagnosing it in place has already cost a
live tenant its DNS**. The platform's own conclusion is to reproduce it in a
scratch namespace rather than bisect further on a spoke. A tenant-isolation
boundary MUST NOT wait on that.

**This fault is also not only a sandbox problem, and MUST be tracked
independently of §19.3.** The same inert `toFQDNs` rules are why the BFF's JWKS
fetch fails, surfacing as `401 Unauthenticated` on a request the gateway
authenticated correctly. Building the egress proxy does not fix that, and
closing §19.3 MUST NOT be treated as closing it.

The replacement MUST NOT depend on the DNS-proxy path at all:

```
        BEFORE (broken)                    AFTER (specified)

  sandbox pod                        sandbox pod
      │                                  │  toEndpoints: egress-proxy only
      │ toFQDNs: allowlist               │  (ordinary L3/L4 identity rule —
      │ (cache empty → matches           │   this class of rule works today)
      │  nothing → deny-all)             ▼
      │                            egress-proxy (platform Deployment)
      │ ⇒ stopgap toEntities:world       │  host allowlist enforced at
      ▼                                  │  HTTP CONNECT / TLS SNI
   any host :443                         ▼
                                    allowed hosts only
```

Normative requirements:

- Sandbox pods MUST NOT hold `toEntities: world`. Their only permitted
  non-cluster egress is to a platform-owned egress proxy, expressed as an
  endpoint-to-endpoint rule — the rule class that demonstrably works on this
  platform, since only `toFQDNs` depends on the empty cache.
- The proxy is a **separate Deployment, not a sidecar.** `agent-vault` cannot
  serve this role despite already proxying sandbox traffic: it runs inside the
  sandbox pod (§8 `sidecars`), and a pod cannot be network-isolated from its
  own container. An in-pod proxy is a credential-injection mechanism, not an
  egress boundary, and conflating the two is how this control would be
  reintroduced in a form that does not enforce anything.
- The allowlist moves to the proxy, which sees the CONNECT target or TLS SNI
  directly and therefore needs no DNS cache to make its decision.
- §19.5's verification obligation applies: the policy MUST be asserted to
  select a non-zero endpoint set, and the proxy MUST be asserted to be
  *refusing* non-allowlisted hosts, continuously. "Egress works" is not
  evidence that egress is *restricted*.

**TLS inspection: the proxy MUST NOT terminate TLS.** An earlier draft left
this open; review was right that an approval-grade security architecture
cannot leave its own inspection boundary undecided, because the confidentiality
guarantee is a function of that choice. The decision, and the reasoning, in
full:

The control's job is **destination restriction**, and destination restriction
is fully achievable without decryption. For an `HTTP CONNECT` proxy the
requested host is plaintext in the CONNECT line, and the proxy — not the
sandbox — performs the DNS resolution and opens the upstream connection. The
sandbox therefore cannot reach a destination the proxy did not itself resolve
and approve, which is exactly the property §19.2 is missing today. Terminating
TLS adds no destination-restriction strength; it adds *content* inspection,
which is a different capability answering a question this threat model does
not ask.

Terminating TLS would also actively worsen the thing this section exists to
protect. The sandbox legitimately handles the tenant's own secrets — the
GitHub token and model-provider credentials `agent-vault` injects (§8), the
tenant's source code, the prompts and model responses. A terminating proxy
sees all of it in plaintext, so a control introduced to stop tenant data
leaving would itself become the single place where every tenant's plaintext
is concentrated. That is a strictly larger confidentiality exposure than the
exfiltration risk it mitigates, and it is the same reasoning §18.5 already
applied when declining application-layer encryption: do not create a
platform-side plaintext chokepoint in the name of confidentiality. Termination
additionally requires distributing a MITM CA into the sandbox trust store,
breaks any upstream that pins certificates, and is fragile against Encrypted
Client Hello.

**The guarantee that follows, stated precisely so it is not over-read:**

- **Guaranteed:** a sandbox can open connections only to hosts on the
  allowlist, resolved by the proxy. Connections to non-allowlisted
  destinations are refused, and the refusal is observable (§19.5).
- **Not guaranteed:** anything about *what* is sent to an allowlisted host.
  The proxy does not and will not inspect payloads.
- **Therefore the allowlist is the entire security boundary**, and its design
  is a security decision rather than a convenience one. Every allowlisted host
  that accepts writes is an exfiltration channel by construction — `github.com`
  and any package registry are read-write and cannot be made otherwise. Each
  such host MUST be explicitly enumerated and accepted as residual risk rather
  than assumed benign because it is well-known. Content inspection would not
  close this either: a terminating proxy cannot distinguish a legitimate
  `git push` from an exfiltrating one.
- The allowlist MUST be minimal and platform-owned. A fleet MUST NOT be able
  to extend it, since that would let a tenant authorise its own exfiltration
  destination.

**Remaining costs, which are real and are the reason this is a trade:** the
proxy becomes an availability chokepoint for all sandbox egress and must be
scaled and monitored as one, and it adds a hop to every outbound request.

**Status: specified, not implemented.** No part of §19.3 exists yet. This
section closes the *design* gap — there is now a control that can work with
the FQDN path broken, and its inspection boundary is decided rather than
open — and explicitly does not close the *security* gap. Until §19.3 is built
and its verification passes, §19.2 stands and no tenant-facing confidentiality
claim may be made.

**Status: specified, not implemented.** No part of §19.3 exists yet. This
section closes the *design* gap — there is now a control that can work with
the FQDN path broken — and explicitly does not close the *security* gap.
Until §19.3 is built and its verification passes, §19.2 stands and no
tenant-facing confidentiality claim may be made.

**19.4 Policy-engine decision, made rather than inherited.** Kyverno's
mutating placement policy is deleted, not migrated: §4/§8 made the operator
the author of placement, so the mutation is redundant, and a redundant
mutating webhook is a liability rather than defence in depth. The *validating*
policy that rejects fleet-supplied placement is retained and MUST migrate to
native `ValidatingAdmissionPolicy` (CEL, in-process, no webhook availability
dependency).

**The reason for deleting rather than replacing the mutating policy is
redundancy, not unavailability — this distinction is load-bearing and was
nearly lost.** An earlier draft of this section argued partly from the fact
that native `MutatingAdmissionPolicy` did not exist at the platform's then-
current Kubernetes v1.31. §20's upgrade makes that argument false, and an
argument that expires on a version bump is not an argument. The decision
stands on §4's principle alone: **the platform authors the pod, so there is
nothing left to mutate at admission.** A future reader who notices that native
mutating admission is now available MUST NOT read that as an invitation to
reintroduce placement mutation — doing so would restore the weaker guarantee
(placement present only while a policy is loaded and correctly scoped) that
§4 and §8 deliberately traded away, and would reintroduce the silent failure
mode that put every sandbox on home-lab capacity on the dev spoke.

**19.5 Verification is part of the control, not an afterthought.** The egress
policy's selector has silently matched zero endpoints **twice**, and a Cilium
policy selecting nothing reports `Healthy` while enforcing nothing — the two
states are indistinguishable from status. Therefore: any policy in 19.1 whose
enforcement depends on a selector MUST have a corresponding check asserting it
selects a non-zero endpoint set, and that check MUST run continuously rather
than at install time. An isolation control that cannot be observed to be
working is not a control.

**The existing check satisfies half of this, and its green light is currently
misleading.** `scripts/validate/cluster/76-policy-selects-nothing.sh` already
implements the non-inertness half well — it distinguishes a wrong selector
(pods carry the label keys but none match: hard fail) from a workload simply
not running (nothing carries the keys: reported, not failed), and it hard-fails
when its own matcher cannot answer. That is the right shape. But it asserts
only that a policy **selects** endpoints, never that the policy **denies**
anything. The sandbox policy's selector is correct today, so this check
**passes right now, against a policy whose effective posture is
`toEntities: world` on 443** (§19.2). A control that reports green over an
open egress boundary is worse than no check, because it converts an
unmitigated gap into an apparently-verified one.

A second check is therefore required, and §19 is not satisfied without it: a
**negative assertion** that a sandbox-identity workload is *refused* when it
attempts a non-allowlisted destination. It MUST test refusal, not
reachability — "egress works" is evidence of nothing — and it MUST run
continuously against the live policy, not once at install.

**19.6 Single-channel credential contract — agent-vault is the only credential
path, by construction.**

The platform authors the sandbox pod (§4), so *which* mechanisms can deliver a
credential into it is a platform decision, not a fleet convention. This
subsection makes it one. **agent-vault, injecting at the L7 proxy layer, is the
sole permitted channel.** Every other mechanism is forbidden, and forbidden in
the strong sense §4 uses: not discouraged, but absent from the object the
platform authors.

The pattern already exists in the codebase and this generalises it rather than
inventing it: `buildHarnessEnv` already sets `AI_GATEWAY_API_KEY:
'sk-proxy-managed'` — a **placeholder** in the workload's environment, with the
real key held only by agent-vault and injected into matching outbound requests.
That is the target shape for every credential.

**Forbidden, and each MUST be enforced rather than documented:**

- **No secret-valued environment variable in the workload container.** Where a
  library requires the variable to exist, it receives a non-secret placeholder,
  as `AI_GATEWAY_API_KEY` already does.
- **No Secret volume mounts in the workload container.**
- **`automountServiceAccountToken: false`.** This is currently **unset** in the
  operator's `buildPodSpec`, so it defaults to `true` and every sandbox pod
  carries a projected ServiceAccount token that tenant-authored code can read
  and present to the API server. This is a live gap, not a hypothetical, and it
  is the cheapest one on this list to close.
- **No ExternalSecret targeting a sandbox workload.** ADR-047 already denies
  fleets ExternalSecret authorship; this extends the same rule to the sandbox
  pod as a target.

**Credentials MUST NOT appear as literals in the `EphemeralJob` CR.** They do
today: `createSandbox` passes `AGENTREGISTRY_GITHUB_TOKEN`,
`AGENTREGISTRY_TAVILY_API_KEY`, `AGENTREGISTRY_RUNPOD_AUTH` and
`AI_GATEWAY_API_KEY` as literal values in the CR's `sidecars[].env`, which
means every one of them is stored in plaintext in etcd and readable by anyone
holding `get ephemeraljobs` in the tenant namespace. The CR is a *request*, not
a secret store. The operator MUST instead resolve these from a platform-owned
Secret by reference when it authors the sidecar, and the CR schema MUST NOT
accept credential literals — unrepresentable beats forbidden, per §4.

**Two credentials could not use this channel. Naming them is the point; one is
now closed:**

- **`WAYPOINT_INTERNAL_TOKEN`** — *closed (2026-10-16).* It moved to
  agent-vault like every other sandbox credential: delivered to the sidecar's
  Secret (tenant `secrets:` with workload `agent-vault`), registered as a
  service on the SDK's host with agent-vault's `api-key` auth type and header
  `x-waypoint-internal-token`, and no longer in the workload's environment.
  The two blockers this section named are gone: `NO_PROXY` no longer exempts
  `.svc.cluster.local` or `waypoint-sdk`, and `api-key` sets the custom header.
  *Corrected 2026-10-24.* agent-vault (v0.38.0) forwards a host that matches
  no registered service by default (`PolicyPassthrough` is its system-wide
  default), and `AGENT_VAULT_ALLOW_PRIVATE_RANGES` opens every private and
  cluster range to its dialer -- so the earlier claim that "an unmatched host
  is refused before any dial" was false: locally the sandbox reached
  unregistered in-cluster services, the API server and Redis through it.
  **Decision:** the sidecar does not set `AGENT_VAULT_ALLOW_PRIVATE_RANGES`.
  It sets `AGENT_VAULT_NETWORK_ALLOWLIST` to exactly the in-cluster addresses
  the sandbox may reach through it -- the SDK Service and, for an app-preview
  session, that session's own renderer Service -- each resolved at start-up to
  its ClusterIP as a /32, start-up failing if either cannot be resolved. Every
  other private or cluster address is refused at dial (netguard's
  private-range block), cloud metadata is always refused, and public hosts
  pass through as before: an unmatched-host `deny` would also refuse the
  package registries and research hosts a session needs. The network layer
  bounds the same path independently in a real cluster: a sandbox pod's egress
  is DNS, the SDK, the poolers, `world` on 443 plus named hosts, and its own
  session peer only, through the per-session pairing policy the EphemeralJob
  operator writes (ADR-106) -- another session's renderer is not reachable.
  Kind runs no network policy, so there the allowlist is the only bound.
  **A workload reaches an `http://` address through the vault with a plain
  HTTP proxy request, not a CONNECT tunnel.** The vault's proxy port treats a
  CONNECT tunnel as TLS to intercept, so a client that tunnels plain HTTP --
  Node's built-in proxy support (`NODE_USE_ENV_PROXY=1`) does, for every
  target -- has the connection dropped, registered services included. Any
  workload calling an in-cluster `http://` service through the vault must send
  it as an ordinary proxy request.
- **`DATABASE_URL`** carries a Postgres password into the workload container
  and **cannot** move to agent-vault at all: agent-vault is an HTTP/HTTPS MITM
  proxy and the Postgres wire protocol is not HTTP. There is no version of the
  single-channel rule that captures it.

The `DATABASE_URL` case is the honest residual and MUST be recorded as such
rather than glossed. The north star is that the sandbox holds no database
credential because it has no direct database access — all persistence flows
through the SDK's HTTP API, and the pooler egress rule is removed from the
sandbox policy. That is a substantial change to harness-runtime, which uses the
connection directly (LangGraph's Postgres checkpointer among others), so it is
not a same-change fix. Until then the required mitigations are: a **per-session
credential**, **least-privilege grants** (only the tables the harness genuinely
uses), and a **short TTL**, with the network policy continuing to restrict
reachability to the pooler alone.

**Token scope is a control, not a detail.** agent-vault registers `github.com`
and `api.github.com` and injects `GITHUB_TOKEN` automatically. Combined with
§19.3's allowlist necessarily containing GitHub, the platform is not merely
permitting egress to a write-capable host — it is **supplying the write
credential for it**. The exfiltration channel §19.3 names is therefore
credentialed by default. The mitigating control is token scope, and it is
mandatory: the injected GitHub credential MUST be fine-grained, scoped to the
specific repositories a session legitimately needs, and short-lived. A
broadly-scoped or long-lived token converts an accepted residual risk into an
unbounded one.

**Why this makes agent-vault's in-pod bypassability acceptable.** agent-vault's
proxy is wired through `HTTPS_PROXY`/`HTTP_PROXY` in `/shared/proxy.env`, so an
agent with a shell can unset them and skip it. That is **not** a hole in this
contract, because bypassing agent-vault is self-defeating: the bypassing
request simply arrives without the injected credential. The security boundary
is never agent-vault — it is §19.3's out-of-pod egress proxy, which the agent
cannot bypass because the network policy gives the pod no other path off-node.
The correct division, stated so it is not re-litigated: **agent-vault is a
credential-injection convenience inside the trust boundary; the egress proxy is
the trust boundary.** This is also why §19.3 forbids collapsing the two.

**19.6.1 The kagent channel: Substrate egress credential injection (Amendment 2026-12-14).**

Waypoint's agent runtime on kagent and Agent Substrate (Waypoint `services/agent-sdk/v2`) runs each
session as a kagent Actor, not an `EphemeralJob` pod, and carries no agent-vault sidecar. For those
Actors, **the Substrate egress gateway with a credential provider is the sole permitted credential
channel.** agent-vault remains the channel for `EphemeralJob` sandbox pods. Every rule in §19.6
applies unchanged to Actors:
- no secret-valued environment variable;
- no Secret mount;
- no ExternalSecret targeting the workload;
- placeholders where a library needs a value.

How the channel works:
- **Interception.** The gateway terminates TLS for the hostnames an `EgressPolicy` lists. The Actor
  trusts the gateway CA through Substrate's projected trust bundle. In-cluster HTTP origins are allowed
  where a service mesh secures transport.
- **Injection.** The Actor sends the header with an inert placeholder (`kagent-credential-injected`).
  The gateway replaces it with `prefix + secret` and never adds a header the request lacks. The Actor
  never holds the value, so it is absent from snapshots.
  - A tool therefore sends its standard credential header from its standard environment variable, as
    the vendor's own client does (for example `Authorization: Bearer ${TAVILY_API_KEY}`). The workload
    environment holds the placeholder.
  - agent-vault overwrites a client-supplied header for `bearer` and `api-key` services, so the same
    tool code runs unchanged in an `EphemeralJob` sandbox, with an inert value in that variable.
- **Source.** The reference `kubernetes-secrets` credential provider reads Kubernetes Secrets in the
  Agent's namespace at request time. These are the same Secrets ESO syncs from OpenBao: the source
  chain is unchanged and only the reader differs.
  - The provider is the only component with read access.
  - Rotation is picked up by the gateway within five minutes (its credential cache), without
    recompiling or restarting the Agent.
  - A renewing writer must therefore replace a Secret at least five minutes before the credential
    expires.
- **The gateway is the trust boundary.** Unlike agent-vault, it runs outside the Actor and the Actor has
  no other path off the node, so injection and the §19.3 boundary are one component and cannot be
  bypassed by unsetting proxy variables.
- **Default deny (closes §19.2 for Actors).** An Actor reaches only the origins its `EgressPolicy`
  references list: exact scheme, host and port, and at most one wildcard label. That is the allowlist
  §19.3 specified.
- **Identity.** Calls to the Waypoint SDK carry an Actor JWT minted by ateapi (`actorJwt` on
  `x-waypoint-sandbox-identity`), replacing `WAYPOINT_INTERNAL_TOKEN` for Actors.

Mapping of every agent-vault service:

| agent-vault service (v1) | Channel for kagent Actors |
|---|---|
| `ai-gateway`, bearer `AI_GATEWAY_KEY` | `authentication: {header: Authorization, prefix: "Bearer ", secretKeyRef}`; workload env `AI_GATEWAY_API_KEY: sk-proxy-managed` |
| `waypoint-sdk`, `x-waypoint-internal-token` | `actorJwt` (audiences `waypoint-sdk`, `kagent-agent-info`) |
| `github-api` (`api.github.com`), bearer `GITHUB_TOKEN` | `authentication: {header: Authorization, prefix: "Bearer ", secretKeyRef}` |
| `github-git` (`github.com`), basic `x-access-token:GITHUB_TOKEN` | `authentication: {header: Authorization, prefix: "Basic ", secretKeyRef}` on a key holding `base64("x-access-token:" + token)`. GitHub documents only Basic for git over HTTPS with installation tokens. The renewing writer, or ESO's `target.template` for an OpenBao source, writes that key beside `token`. The workload sends `Authorization: Basic kagent-credential-injected`. |
| `tavily`, `runpod` | `authentication: {header: Authorization, prefix: "Bearer ", secretKeyRef}` per origin |
| `otel-collector`, `X-Scope-OrgID` = tenant | `authentication: {header: X-Scope-OrgID, secretKeyRef}` on the collector origin, the Secret holding the tenant id. The runtime sends `OTEL_EXPORTER_OTLP_HEADERS=X-Scope-OrgID=kagent-credential-injected`; the gateway replaces it, so the tenant stamp stays authoritative as in v1. |
| `agent-pack` passthrough | Not needed: packs are an OCI image volume in the Actor. |
| `app-renderer` passthrough | Not an Actor egress: the renderer and preview are view Actors reached through the SDK's proxy. |
| `NO_PROXY` in-cluster hosts (Postgres, Redis, pack servers) | Not reachable: Actors call the SDK's HTTP routes only. |

Platform needs for this channel:
- ESO syncs each tool credential into the namespace of every Agent that references it.
- The credential provider is granted read access to exactly those Secrets.
- Renewed GitHub tokens carry both `token` and the `basic` key.

### 20. Platform version floor (Amendment 2026-09-06)

CAPI and the Kubernetes version it provisions are upgraded as part of this
ADR's implementation. Recording it here, rather than treating it as routine
maintenance, because §§16–19 are normative contracts and two of them now
depend on features the previous floor did not have — which makes the version
an architectural assumption, not an operational detail.

**What moves:**

| Component | Was | Now | Where |
|---|---|---|---|
| `clusterctl` / CAPI providers | `v1.10.0` | latest supported | `internal/hub-cli/binaries/clusterctl.go` (pinned with known-good checksums — the pin and its checksums move together) |
| Spoke Kubernetes | `v1.31.6` | current supported release | `spokepool-hetzner-composition.yaml`, `spokepool-hybrid-composition.yaml` (`Cluster.spec.topology.version`) |

**"Latest supported" is a floor, never a deployed value.** The two rows above
say what the upgrade moves *toward*; they are not themselves a configuration.
Prose like "current supported release" MUST NOT reach a deployment artifact:
the compositions' `Cluster.spec.topology.version` and
`clusterctl.go`'s pin MUST each carry a **concrete, exact version**, that
version MUST be the one CI's test matrix exercises, and the `clusterctl` pin
MUST move together with its known-good checksums — a bump that leaves the
checksums stale silently discards the only reason the pin exists. This ADR
fixes the capability floor; release engineering fixes the number, and the
number is the thing that ships.

**The floor this ADR requires, stated as capabilities rather than as a point
release**, because a point release is stale on write and a capability floor is
testable:

| Capability | Required by | Available from |
|---|---|---|
| `ValidatingAdmissionPolicy` (GA) | §19.4 — the native replacement for Kyverno's validating policy | v1.30 (already met before this upgrade) |
| `podFailurePolicy` (GA) | §16.3 — retry classification expressed natively rather than re-derived | v1.31 (already met) |
| Job `successPolicy`, `backoffLimitPerIndex` | §16.3, for any future multi-pod/indexed shape | v1.33 |
| Kueue's current `Workload`/fair-sharing API surface | §15 | tracks recent Kubernetes; the upgrade removes it as a constraint |

Nothing in §§14–19 requires `MutatingAdmissionPolicy`, at any version — see
§19.4 for why that remains true *after* the upgrade makes it available, which
is the one place this version change could otherwise be misread as licence to
change a decision.

**Two upgrade obligations that are this ADR's business, not generic upgrade
hygiene:**

- **§11's cold-start budget MUST be re-measured after the upgrade, not
  carried over.** Every readiness deadline in this design — the operator's
  provisioning timeout, `SANDBOX_READY_TIMEOUT_SECONDS`, and now §15's
  `waitForPodsReady.timeout` — is calibrated against a p95 node-join time
  that a new Kubernetes and a new CAPI can move in either direction. A stale
  budget under the new floor produces exactly §15's thrash failure, silently.
- **§19.5's selector-verification obligation applies with force during the
  upgrade.** The sandbox egress policy's selector has already broken twice on
  changes of exactly this kind — a component upgrade changing which labels
  the pod-authoring component sets. The check that the policy selects a
  non-zero endpoint set MUST pass on the upgraded spoke before it carries
  tenant workloads, because the failure is silent and reports `Healthy`.

**Not claimed:** this section does not assert that any specific newer feature
(`VolumeAttributesClass` for §14/§18 storage classes, DRA for the GPU
workloads §Context mentions) is adopted. They become *available*; adopting
any of them is a separate decision with its own trade-offs, and listing them
as unlocked is not the same as deciding to use them.

## Alternatives considered and rejected

**Dedicated machine per workload (Virtual Kubelet + a new Crossplane provider).**
Register virtual nodes whose pod lifecycle handler creates one cloud machine per
pod, provisioned through a purpose-built `provider-hetzner`.

Rejected as unnecessary complexity. It requires building a Crossplane provider
(none exists for this cloud today), a Virtual Kubelet provider, and a guest
agent, and — because a machine-backed pod is not a CNI endpoint — reconstructing
pod networking, `EndpointSlice` publication, `Service` reachability, NetworkPolicy
enforcement, FQDN egress control, log streaming and a warm pool. It would also
split Network Policy authority away from the CNI, requiring an ADR-043
amendment. The requirement is that tenant workloads run **outside the home
cluster**, not outside Kubernetes; a cloud node satisfies it while a dedicated
machine per pod satisfies only a stricter isolation requirement that §9 meets
with node dedication.

**A controller calling the cloud provider API directly.** Rejected under ADR-043
(Infrastructure authority is Crossplane) and ADR-041 (a second infrastructure
provisioner is responsibility creep). It would additionally reintroduce
credential handling, orphan reclamation and provider-specific logic into a
workload controller.

**The job controller scaling `MachineDeployment` replicas.** Rejected: N jobs
would produce N uncoordinated scaling decisions, and the controller would own a
capacity-planning responsibility that `cluster-autoscaler` already discharges
correctly, including scale-down and draining.

**`EphemeralJob` as an XRD and composition** (Amendment 2). Attractive, and
rejected on volume. It would place the job path on the platform's established
tenant-abstraction pattern and introduce no new component, and for a job
population comparable to the tenant population it would be the right answer.
The population is not comparable: submission rate follows a fleet's concurrent
users, so job objects are numerous, short-lived and continuously turning over,
while Crossplane's costs — continuous reconciliation of composite and managed
resource, observed-state polling, finalizers on both — are proportional to
object lifetime. The pattern is correct for resources that outlive their
reconcile interval and inverted for a workload that does not.

**Fleet-created `batch/v1` Jobs placed by admission policy alone.** Rejected.
It introduces no component and no reconciliation cost, but requires the fleet to
hold `create` on Jobs in its own namespace, which is the authority that makes
burst placement escapable: a fleet holding it can author a Job without burst
placement and consume home-lab capacity. The guarantee would then rest entirely
on a validating policy being present and correctly scoped, which §4 establishes
as the weaker of the two available guarantees.

---

## Ownership

### Ownership under this ADR

Registered against the ADR-039 matrix in its canonical seven-column form:

| Resource Class | Generator | System of Record | Lifecycle Owner | Reconciler | Consumer | Phase |
|---|---|---|---|---|---|---|
| Burst Capacity Envelope | Platform | Git (`zero-ops`) | ArgoCD | Crossplane | cluster-autoscaler | Day-1+ |
| Burst Node Count | cluster-autoscaler | Kubernetes API (`MachineDeployment.spec.replicas`) | cluster-autoscaler | CAPI | Scheduler | Day-1+ |
| Burst Machine | CAPH | Provider API | CAPI | CAPH | Burst pods | Day-1+ |
| Burst Placement | Platform | Git (`zero-ops`) | ArgoCD | ephemeral-job-operator | Burst pods | Day-1+ |
| Burst Placement Policy (defence in depth) | Platform | Git (`zero-ops`) | ArgoCD | Kyverno | Burst pods | Day-1+ |
| Per-Fleet Burst Quota (superseded by Kueue, §15) | Platform | Git (`fleet-registry`) | ArgoCD | Kueue `ClusterQueue` (was: kube-apiserver `ResourceQuota`) | Fleets | Day-1+ |
| Ephemeral Job Request | Fleet workload | Kubernetes API (fleet namespace) | Fleet | ephemeral-job-operator | Fleet workloads | Day-1+ |
| Ephemeral VM (dev/hybrid) | ephemeral-vm-provisioner | Provider API (Hetzner) | ephemeral-vm-provisioner | ephemeral-vm-provisioner | Fleet workloads | Day-1+ |
| Sandbox Workload Pod | ephemeral-job-operator | Kubernetes API (fleet namespace) | Fleet | ephemeral-job-operator | Chat runtime | Day-1+ |
| Burst Compute Usage | metering-agent (spoke) | Lago events (usage record) | Platform | metering-ingest | Billing, SRE | Day-1+ |
| Sandbox Workspace S3 Backup (§14, §14.2) | ephemeral-job-operator, via the `workspace-sync` native sidecar | S3-compatible object storage | ephemeral-job-operator | ephemeral-job-operator | Sandbox pod — content-addressed objects + squashfs archive; FUSE restore on startup | Day-1+ |
| Sandbox Workspace S3 Credential (§14) | ephemeral-job-operator | zero-ops Secret (Infisical/ESO) | ephemeral-job-operator | `workspace-sync` init container + native sidecar only — never the fleet's workload container | Day-1+ |
| Kueue ClusterQueue / Quota (§15) | Platform | Git (`zero-ops`) | ArgoCD | Kueue | Fleets (fairness/admission scope) | Day-1+ |
| Kueue LocalQueue (§15) | Platform | Git (`zero-ops`), one per tenant namespace | ArgoCD | Kueue | Fleet workloads in that namespace | Day-1+ |
| Kueue Workload (§15) | ephemeral-job-operator | Kubernetes API (fleet namespace) | ephemeral-job-operator | Kueue (admission decision), ephemeral-job-operator (waits on it) | Day-1+ |

**The deliberate split.** A fleet is Lifecycle Owner of the *request* — a
`Sandbox` or an `EphemeralJob`. The platform owns every layer the request
depends on. This mirrors `TenantDatabase` (fleet declares, CNPG and Crossplane
own) and `Certificate` (fleet declares, cert-manager owns), and satisfies
ADR-039 constraint 3: Lifecycle Owner and Reconciler are distinct on the request
row.

**Metering** derives from container usage series collected under ADR-098's
collection floor, coverage-gated by the spoke metering-agent and recorded as
events in Lago — identity and the burst dimension come from the Kubernetes
API and platform admission, never from the series. This covers both consumer
APIs uniformly and adds no emission path to the job controller.

### Repository ownership

| Artefact | Owner | Repository |
|---|---|---|
| `EphemeralJob` CRD and controller | Platform | `zero-ops` |
| `BurstCapacity` XRD and composition | Platform | `zero-ops` |
| cluster-autoscaler deployment, Kyverno placement policies, `PriorityClass` | Platform | `zero-ops` |
| Capability opt-in and per-fleet burst quota values | Fleet | `fleet-registry` |
| Workload images and submission call sites | Fleet | fleet's own repository |

The falsifiable test of conformance: **a conforming fleet contains no
compute-provisioning code and no provider credential.**

### ADR-041 matrix entries

**Ephemeral Job Controller**

| Allowed | Forbidden |
|---|---|
| Reconciling `EphemeralJob` CRs and owning the job state machine | Infrastructure provisioning of any kind |
| Creating and owning the `batch/v1` Job for a request, including its placement fields | Creating, patching or computing `MachineDeployment` replicas |
| Projecting pod and node conditions into job status | Holding or reading provider credentials |
| Minting single-use, job-scoped completion tokens | Authoring placement *policy*, quota or `PriorityClass` |
| Enforcing job timeout and TTL cleanup | Secret generation, PKI operations |

Writing placement fields into a Job the controller owns is distinct from
authoring placement policy, which remains platform-declared in Git (§4).

**cluster-autoscaler**

| Allowed | Forbidden |
|---|---|
| Scaling annotated `MachineDeployment` replicas within declared bounds | Creating or modifying machine templates or `MachineDeployment` shape |
| Cordoning and draining nodes it scaled down | Scaling outside the annotated min/max bounds |
| Reading pods, nodes and PodDisruptionBudgets to make scaling decisions | Provisioning infrastructure directly |
| | Acting on node groups it did not discover through CAPI |

### ADR-043 authority

**No amendment is required.** Infrastructure remains Crossplane's domain and is
exercised through the established Crossplane → `provider-kubernetes` → CAPI path.
Network Policy remains the CNI's domain, because burst nodes are ordinary CNI
nodes. Kubernetes State remains ArgoCD's domain, because the burst envelope is
declared in Git.

---

## Consequences

### Positive

- Home-lab node count is sized by platform need alone; tenant demand no longer
  drives it. This is the goal the ADR exists to serve.
- The only new component is the ephemeral job state machine. No new
  infrastructure controller, no new Crossplane provider, no guest agent.
- Placement on the job path is written by the component that owns the workload,
  so it does not depend on an admission policy being loaded and correctly scoped
  (§4).
- `Sandbox` runs on burst capacity with the upstream controller unmodified, and
  every Kubernetes semantic it depends on — Services, DNS, NetworkPolicy, logs,
  CSI — continues to work because a burst node is an ordinary node.
- Spend is bounded twice, declaratively: `maxNodes` per cell in Git, and a
  priority-scoped `ResourceQuota` per fleet, both enforced by components that
  cannot exceed them.
- Warm capacity and scale-down are settings on an existing component rather than
  features to build and operate.
- ADR-043 needs no amendment and no authority is split.
- **(§14)** A fleet needing durable `/workspace` no longer builds *any* part of
  its own persistence layer — not the crash-recovery path (platform-owned
  `workspace-sync` sidecar restores from S3) and not the disaster-recovery path
  either (the `workspace-sync` sidecar absorbs the S3 upload/download/credential
  mechanics that previously lived inside waypoint's harness-runtime, ADR-036
  §4–§8). A fleet keeps exactly one responsibility for this feature: deciding
  when to commit, and making the commit.
- **(§14.2)** Workspace restore is O(1) regardless of workspace size. A squashfs
  archive mounted via FUSE gives instant restore with copy-on-write semantics;
  the "undo to checkpoint" flow completes in seconds, not minutes.
- **(§14.2)** Workspaces are no longer node-pinned. The emptyDir is a local
  cache; the S3 archive is the source of truth. A workspace can be restored on
  any node in the cluster, eliminating the `local-path` durability gap for the
  common case (restore from squashfs) and the node-affinity constraint entirely.
- **(§14.2)** Operator complexity is reduced: no PVC lookup-or-create, no
  deterministic naming, no StorageClass selection, no workspace reaper. The
  emptyDir cleans up with the pod.
- **(§14.1)** The teardown checkpoint needs no coordination between components:
  the sidecar owning it already has the credential, the volume and a
  kubelet-guaranteed signal, so there is no network call, no authentication
  boundary, no finalizer and no operator-side phase to keep consistent. It also
  closes the `preStop`-hook gap waypoint ADR-036 flagged, without the hard,
  unextendable grace window a hook would have imposed — the grace period here
  is a value this operator sets deliberately (§14.1) rather than one inherited.

### Negative / Trade-offs

- **Cold-start latency is a node join**, materially slower than starting a pod
  on existing capacity. `minNodes > 0` trades money for latency; there is no
  setting that is both cheap and fast. The obligation this places on consumers —
  a declared budget, deadlines matched to it, and no deletion on timeout — is
  normative in §11.
- **Idle interactive sandboxes pin nodes**, so burst cost tracks idle timeout
  rather than usage (§6). This is the dominant cost risk and it is a tuning
  problem, not a design flaw.
- **Scaling depends on hub reachability** (§3). Degraded rather than broken, but
  it is a real dependency for a tenant-facing capability.
- **Isolation is pod-level by default.** Workloads needing host privilege
  require a dedicated pool (§9), which is less efficient than shared nodes.
- Node churn adds CAPI/CAPH reconciliation load and cloud API calls that scale
  with burst frequency rather than with fleet count.
- ~~**Admission rejection is the expected steady state, and this ADR provides no
  queue**~~ (Amendment 2) — **RESOLVED by §15 (Amendment 2026-09-06).** The
  original finding stands as the reason §15 exists and is preserved here
  rather than deleted: because submission rate follows a fleet's concurrent
  users while the priority-scoped quota (§5) and `maxNodes` (§2) are fixed,
  demand routinely exceeds both, and a batch API whose common case is
  rejection is unusable without a queue and a submitter-visible position in
  it. §15 settles the contract question this bullet left open — submission is
  **accepted-and-deferred**: a work item is durably `Accepted`, then `Queued`
  with a visible position, and capacity pressure produces latency rather than
  an error. The `ResourceQuota` this bullet names as the rejecting mechanism
  is itself superseded by Kueue's `ClusterQueue` (§15).
- **(§14.2) The `workspace-sync` image grows from ~50MB to ~150MB.** Moving from
  `distroless/static:nonroot` to `debian:bookworm-slim` with `squashfs-tools`,
  `squashfuse`, `fuse-overlayfs` and `fuse3` adds a meaningful dependency
  surface. The sidecar
  is platform-owned (§19.6) and holds the S3 credential, so the larger image is a
  platform concern, not a tenant-facing one — but it is a real increase in attack
  surface and pull time.
- **(§14.2) The FUSE sidecar must run `privileged: true`.** This is the
  largest single cost of §14.2 and it is not reducible: `/dev/fuse` cannot be
  exposed through `SecurityContext` (no `devices` field exists),
  `Bidirectional` mount propagation is refused on non-privileged containers,
  and `NoNewPrivs` blocks the setuid `fusermount3` both tools mount through. A
  `SYS_ADMIN`-only variant was specified in an earlier draft and cannot work.
  The container is platform-owned, never runs tenant code, and the workload
  container stays unprivileged with no added capabilities — but a privileged
  container holding an S3 credential is a materially larger blast radius than
  the distroless, capability-free sidecar it replaces. If this trade is judged
  unattractive, §14's content-addressed path requires none of it.
- **(§14.2) Squashfs restore loses crash-consistent reattach.** The previous
  PVC-based design preserved the working tree across pod restarts on the same
  node: the PVC already had the data, restore was a no-op, and uncommitted
  edits survived. With emptyDir, every restart triggers a squashfs restore from
  the last checkpoint, losing uncommitted work since that checkpoint. The
  periodic backstop bounds this loss (default 5min), but the window is real and
  was zero for same-node restarts under the PVC model.
- **(§14.2) Checkpoint creates a squashfs archive in addition to
  content-addressed objects.** This adds ~5-10s to each snapshot and one
  additional S3 object per checkpoint. The archive is compressed (zstd) and
  typically smaller than the sum of content-addressed objects, but the storage
  cost is non-zero and scales with checkpoint count per workspace.
- **(§14.2) Undo-to-checkpoint requires per-checkpoint squashfs archives.**
  The `POST /restore` endpoint needs the archive for the target checkpoint, not
  just the latest. Either every checkpoint gets its own archive (storage cost
  scales with checkpoint count) or only the latest checkpoint supports O(1)
  undo (earlier checkpoints fall back to file-by-file restore). This is an
  implementation decision left open.
- **(§14) `local-path` durability still has a real window, even with the S3
  tier.** A home-lab node's hardware failure loses everything written after the
  sidecar's last successful checkpoint — but with §14.2's squashfs restore, the
  recovery is O(1) on a new node rather than O(n). The window exists; the
  recovery cost is now bounded.
- **(§14.2) The `workspace-sync` sidecar is now the sole restore path.** If the
  sidecar fails to start (image pull, FUSE misconfiguration, S3 unreachable),
  the workload gets an empty directory with no data. Under the PVC model, a
  reattached PVC provided data even when the sidecar was broken. The sidecar's
  startup is now load-bearing for data availability, not just durability.
- **(§15)** A busy fleet now gets a queue position instead of a rejected pod
  — the production blocker this ADR's own Negative/Trade-offs section already
  named is closed, not merely narrowed.
- **(§15)** Fairness and preemption ordering among competing burst-tenant
  workloads is a real Kueue mechanism now, not an emergent property of raw
  quota rejection — a fleet that submits often no longer starves fleets that
  submit rarely, which the old `ResourceQuota`-only model had no way to
  prevent or even detect.
- **(§15)** The richer phase machine (`Accepted`/`Queued`/`Admitted`/
  `Cancelled`) gives a submitter a durable, named state for
  every point in the lifecycle instead of inferring "waiting on quota" vs.
  "waiting on a node" from `ConditionCapacity` reasons alone.

### §15 amendment — additional Negative

- **A new external dependency for every burst submission.** Kueue's own
  availability and correctness now sit on the path between "fleet submits"
  and "pod exists" — an outage or bug in Kueue blocks admission platform-wide,
  not per-fleet, which is a larger blast radius than a `ResourceQuota`
  misconfiguration ever had (that failed one fleet's requests; this can fail
  all of them).
- **Migration is not free for in-flight state.** Existing `ResourceQuota`
  objects and the raw `Pending`/`Provisioning` phase values need a defined
  cutover — this amendment does not specify whether that is a hard switch, a
  dual-write period, or a per-fleet rollout, and getting it wrong risks
  either double-enforcing quota (both mechanisms rejecting) or briefly
  enforcing neither.
- **§15 made §§16–19 more pressing, which is why they are now normative
  rather than deferred.** A workload sitting `Queued` during a hub partition
  is exactly the "does queued work survive?" question an earlier draft
  deferred; §17.1 now answers it (it survives — Kueue is spoke-local) instead
  of listing it as future work.

### §§16–19 — Consequences of making the contracts normative

**Positive.**
- The four questions that determine correctness under failure — idempotency,
  hub-partition behaviour, workspace durability, and the tenant security
  boundary — are now answerable from this document rather than from code
  archaeology across three repos.
- Two of the four turned out to be **mostly already implemented and merely
  undocumented** (§16's idempotency and exactly-once callback delivery
  already exist as deterministic naming + `ConditionCallbackDelivered`;
  §19's controls all exist and are enforced on platform-authored objects).
  Writing the contract mostly surfaced what was true, which is why this was
  cheaper than the review's gate table implied.
- §17's contract is a *derivation*, not an aspiration: because
  cluster-autoscaler is a hub component and Kueue is spoke-local, "a hub
  partition stops growth but not admission or execution" is a structural
  property that can be regression-tested, not an SLO to be defended.

**Negative.**
- **§19.2 records a real, currently-open confidentiality gap** (effective
  egress is any host on 443, not the intended allowlist, because Cilium's
  FQDN cache does not populate here). Writing the isolation contract made
  this impossible to keep implicit, which is correct but means the platform
  MUST NOT make a tenant-facing confidentiality claim until it is closed.
  §19.3 now specifies a control that can work with the FQDN path broken — an
  out-of-pod egress proxy enforcing the allowlist at CONNECT/SNI — but
  **specifying a control is not deploying one**, and §19 is explicitly
  conditionally satisfied until it ships.
- **A code review against the contract found four further gaps, all now stated
  in §19 rather than discovered later** — and finding them is the argument for
  writing normative contracts at all, since each was invisible while the
  boundary lived as scattered implementation:
  - `automountServiceAccountToken` is unset in `buildPodSpec`, so every
    sandbox pod carries a readable ServiceAccount token (§19.6). Cheapest of
    the four to close.
  - The workload container holds `DATABASE_URL` (with password) and
    `WAYPOINT_INTERNAL_TOKEN`, so §19.1's credential row was overstated and is
    now qualified (§19.6).
  - Credentials are passed as **plaintext literals in the `EphemeralJob` CR**,
    putting them in etcd and in reach of anyone with `get ephemeraljobs` in the
    namespace (§19.6).
  - `76-policy-selects-nothing.sh` **passes today over the open egress
    boundary**, because it verifies non-inertness rather than refusal (§19.5).
    A check that reports green over an unmitigated gap is worse than no check.
- **§19.6 makes credential delivery single-channel by construction**, which is
  a genuine tightening rather than a restatement: the platform authors the pod,
  so forbidden mechanisms are *absent* rather than merely disallowed, and the
  `AI_GATEWAY_API_KEY: 'sk-proxy-managed'` placeholder already in the codebase
  is the shape being generalised rather than a new invention.
- **§19.6 also refuses to pretend `DATABASE_URL` fits.** agent-vault is an
  HTTP proxy and Postgres is not HTTP, so the single-channel rule cannot cover
  it; the ADR states the north star (no direct DB access from the sandbox) and
  the interim mitigations (per-session, least-privilege, short-TTL) instead of
  claiming a coverage it does not have.
- **§19.3 introduces a new availability chokepoint by construction.** Routing
  all sandbox egress through a platform proxy means that proxy's outage is a
  total egress outage for every sandbox, where today's (insecure) posture has
  no such single point. Trading an availability risk for a confidentiality
  control is the right trade here, but it is a trade, and the proxy inherits
  a scaling and monitoring obligation the platform does not have today.
- **§19.3 buys destination restriction and explicitly not content
  inspection.** Deciding against TLS termination means the proxy cannot see
  *what* leaves for an allowlisted host, so the allowlist alone carries the
  boundary — and every write-capable entry on it (`github.com`, package
  registries) is an exfiltration channel that must be enumerated and accepted
  rather than assumed benign. Termination would not have closed this either
  (it cannot distinguish a legitimate `git push` from an exfiltrating one),
  but the limitation is now a stated property rather than an unexamined one.
- **§18.5 declines application-layer encryption**, so the object store
  operator can read workspace contents and per-tenant key separation does not
  exist. That is a deliberate trade against content-addressed dedup, and it
  bounds what can be promised about workspace confidentiality today.
- **§18.1 fixes the product surface as single-writer/serial-session.** Making
  it normative closes off multi-session concurrency as an incremental tuning
  change — a future workload class needing it requires a different storage
  primitive and a conflict model, i.e. a new decision, not a parameter.
- §18.6's per-`workspaceId` key scoping **gives up cross-workspace dedup** to
  make deletion and tenant separation tractable. For workspaces sharing a
  large common dependency tree this is a real storage cost increase.

### §20 — Consequences of the version floor

**Positive.**
- §16.3's retry classification stops being operator logic and becomes
  `podFailurePolicy` configuration the API server enforces — less code, and
  consistent with how every other Job on the cluster behaves.
- The version-availability clause that §19.4's argument partly rested on is
  removed, leaving the decision resting only on §4's authorship principle,
  which does not expire.

**Negative.**
- **The upgrade invalidates §11's cold-start calibration**, and every
  readiness deadline in this design derives from it — including §15's
  `waitForPodsReady.timeout`, where a stale value produces autoscaler thrash
  silently rather than loudly. Re-measurement is an obligation of the
  upgrade (§20), not a follow-up.
- **A Kubernetes upgrade is exactly the class of change that has twice
  silently broken the sandbox egress selector** (§19.2, §19.5), because it
  can change which labels the pod-authoring components set. The upgrade
  therefore carries a security-verification step, not just a functional one.
- Moving the `clusterctl` pin means moving its known-good checksums; the pin
  exists to make provider binaries verifiable, so a bump that skips the
  checksums silently gives up that property.

---

## Impact

- **ADR-046** gains a purpose for the burst `MachineDeployment` it defines at
  `replicas: 0`: it becomes the elastic tenant-execution pool, bounded by a
  `BurstCapacity` XR. The escape hatch becomes a product.
- **ADR-047** gains a platform capability consumed through Tier-2 RBAC and
  platform-rendered quota, and the §10 capacity rule constrains what a fleet may
  run on home-lab capacity. Per §12 the Tier-2 grant for a sandbox-consuming
  fleet must also carry namespaced `pods` and `events` read, without which burst
  placement is unobservable to the consumer that has to wait for it.
- **ADR-039** gains seven resource-class rows; **ADR-041** gains two controller
  entries (§Ownership).
- **ADR-005** records a bounded exception: `EphemeralJob` is a tenant-facing
  abstraction that is deliberately not an XRD and composition, because its
  object population is workload-shaped rather than infrastructure-shaped (§7,
  Amendment 2). The exception is scoped to this resource class and does not
  generalise.
- **ADR-036** gains burst size classes and warm-capacity settings in the
  provider capability contract.
- **ADR-043**, **ADR-014** and **ADR-005** are unaffected.
- Migration of any existing fleet-built provisioning implementation is tracked
  separately as an alignment plan, not in this ADR.
- **Amendment 2026-09-02.** The vendored `Sandbox` CRD is no longer the
  provisioning path for burst compute, so constraint 1 is satisfied more
  completely: the platform does not modify the upstream controller, it stops
  depending on it for placement. The mutating placement policy is retained as
  defence in depth and is no longer load-bearing. **waypoint ADR-031** is amended
  to submit through this ADR's `EphemeralJob` for both job and sandbox shapes,
  and no longer names a machine type — capacity is stated, the machine is
  derived.
- **Amendment 2026-09-06 (§14).** **waypoint ADR-031** gains a new resource-
  class row (Sandbox Workspace Volume) and a cross-reference to
  `workspacePersistence`. **waypoint ADR-036** §10 records the corresponding
  reduction on the fleet side: harness-runtime's `core/s3/restore.py`,
  `sync.py`, `broker_client.py`, `node_modules_cache.py`, and the
  `s3-presign.ts` broker route are all deleted outright — including
  `sync.py`'s former per-turn `git commit` trigger, since ordinary
  checkpointing is no longer a git operation at all (only an explicit user
  "finalize" still triggers a commit). All S3 upload/download/credential
  mechanics this section's `workspace-sync` sidecar now
  performs previously lived in that harness-runtime code; this amendment
  relocates it, it does not duplicate it.
- **Amendment 2026-09-06b (§14.2).** Squashfs-based O(1) restore replaces the
  file-by-file content-addressed restore path. The `workspace-sync` image moves
  from `distroless/static:nonroot` to `debian:bookworm-slim` with FUSE tools.
  The workspace volume is now an `emptyDir` instead of a PVC — the operator no
  longer creates, names, or reaps workspace PVCs, and StorageClass selection is
  removed from `Placement`. The "Sandbox Workspace PVC" ownership row is removed;
  the "Sandbox Workspace S3 Backup" row is amended to include squashfs archive
  creation and FUSE restore. **ADR-041** gains: the operator no longer
  reconciles PVCs. **ADR-039** loses one resource-class row (PVC). The
  workspace-PVC reaper component is withdrawn.
- **Amendment 2026-09-06 (§15).** This ADR's own previously-flagged
  production blocker ("no queue") is closed. **ADR-047**'s Tier-2 quota
  contract is amended: a fleet's declared burst request now renders as a
  Kueue `ClusterQueue`/`LocalQueue` pair instead of a `ResourceQuota`
  `scopeSelector` object — the fleet-facing declaration is unchanged, only
  what it renders to changes. **waypoint ADR-031** gains the richer phase
  vocabulary (`Accepted`/`Queued`/`Admitted`/`Cancelled`)
  on the `EphemeralJob` contract it documents.
- **Amendment 2026-09-06 (§§16–19), superseding the deferral an earlier draft
  of this amendment proposed.** The four areas previously listed as future
  work are now normative sections of this ADR: the durable work contract
  (§16), the control-plane availability contract (§17), the workspace
  durability contract (§18), and the tenant isolation contract (§19).
  Consequences beyond this ADR: **ADR-047** gains an authoritative
  cross-reference target — §19.1 consolidates the tenant boundary its Tier
  1/2/3 model implies but never stated in one place. **ADR-041**'s controller
  matrix gains the operator's cancellation and retry-classification duties
  (§16.3, §16.4). **The Kyverno mutating placement policy
  (`manifests/spoke/spoke-catalog/infra/kyverno-burst-placement.yaml`) is
  deleted and its validating counterpart migrates to native
  `ValidatingAdmissionPolicy`** (§19.4), removing an external webhook from the
  admission path. **§19.2 records an open confidentiality gap** (effective
  sandbox egress is any host on 443) that is now a documented blocker on any
  tenant-facing confidentiality claim, and whose closure trigger already
  exists in `sandbox-network-policy.yaml`.
- **Amendment 2026-09-06 (§20): CAPI and spoke Kubernetes are upgraded as part
  of this ADR's implementation.** `internal/hub-cli/binaries/clusterctl.go`
  moves off the `v1.10.0` pin (with its checksums), and
  `spokepool-hetzner-composition.yaml` / `spokepool-hybrid-composition.yaml`
  move `Cluster.spec.topology.version` off `v1.31.6`. **ADR-046** is affected
  in the same change, since it owns the spoke topology these compositions
  render. Two obligations travel with the upgrade rather than following it:
  §11's cold-start budget MUST be re-measured (every readiness deadline in
  §§8, 14, 15 derives from it, and §15's `waitForPodsReady` fails *silently*
  on a stale value), and §19.5's egress-selector verification MUST pass on the
  upgraded spoke before it carries tenant workloads (a component upgrade is
  precisely what silently broke that selector twice before).
- **Amendment 2026-10-12 (§14.8).** The EphemeralJob schema and the operator
  admit `retainAllCheckpoints` (sidecar `KEEP_CHECKPOINTS=unbounded`);
  the `workspace-sync` sidecar's prune also honours pin markers under
  `<appId>/<workspaceId>/pins/`, which it reads and never writes. **waypoint
  ADR-050** sets the bound from a pack's definition, and **waypoint ADR-048**
  pins the snapshots a share shows.

## References

- ADR-046 §Topology — the burst `MachineDeployment` at `replicas: 0`
- ADR-046 §11 — placement classes
- `crossplane-capi-ownership-pattern` — why CAPI objects are wrapped in `provider-kubernetes` `Object`
- ADR-047 §Sandbox Workloads — the platform-capability contract this ADR extends to elastic capacity
- `manifests/spoke/spoke-catalog/infra/agent-sandbox/` — the upstream CRD that
  must not be forked. Its own repository is vendored at
  `zero-ops/reference-projects/sandbox/agent-sandbox`, and it is the one
  reference that models durable sandbox state as **ordinary Kubernetes
  storage**: `volumeClaimTemplates` on the Sandbox blueprint, with
  `operatingMode: Suspended` terminating the Pod while *"retaining the Sandbox
  object and its volumes"*. That is the PVC path §14.7 records as rejected, with
  its reasons — consult it before re-proposing one, not after.
- `manifests/spoke/spoke-catalog/infra/sandbox-network-policy.yaml` — the egress control that keeps working unchanged
- Kueue (`sigs.k8s.io/kueue`) — the admission/fairness layer adopted in §15; its custom-workload integration pattern (a controller creates a `Workload` object and waits for admission before creating the underlying resource) is the extension point `ephemeral-job-operator` uses, the same one batch/v1 Job, JobSet, and RayJob integrations use
- `zero-ops/reference-projects/sandbox/agent-sandbox/examples/latebind-storage-gke-sandbox` — the quiescence-via-finalizer pattern an earlier revision of §14 mirrored, and which §14.1 rejects: it coordinates a flush against a *claim* the orchestrator deletes, whereas this design's pod is reaped on idle timeout independently of its CR, so the two lifetimes never coincide
- `zero-ops/reference-projects/sandbox/sandbox0` — `pkg/rootfsblock/objectstore.go`'s
  `PutIfAbsentContext`, the content-addressed conditional-write principle §14's
  snapshot engine applies at file granularity instead of Sandbox0's own block
  granularity.

  Also the closest prior art for the boundaries §14.7 draws, and worth
  consulting on three of them specifically (`docs/self-hosted`):

  - **Privilege lives in a node daemon, never in the workload.** `manager` owns
    RootFS metadata; **`ctld` owns node-local block attachment and the exact
    active writer**; the workload runs under `runsc`. That split is what §14.7
    adopts, arrived at independently on different infrastructure.
  - **Single-writer is explicit**, held by the node daemon rather than emerging
    from a storage placement. §18.1's guarantee lost its enforcement when §14.2
    removed the RWO binding, and this is the shape that replaces it.
  - **Teardown requires proof.** A terminal lease releases only after a
    reconciler proves the old writer, process, mount, network state and cgroup
    absent — *"driver disappearance alone is never terminal proof."* §14.7's
    teardown rule is this rule.
- `zero-ops/reference-projects/sandbox/sandbox-sdk` — the squashfs + FUSE
  overlayfs restore pattern §14.2 adopts: `mksquashfs` for archive creation,
  `squashfuse` for the read-only lower layer, `fuse-overlayfs` for the writable
  overlay, presigned-URL direct upload/download for R2/S3 transfers.

  **Consult it for the mechanism. Do not take its placement or its error
  handling without reading §14.7 first**, because §14.2 took both and one of
  them could not survive the trip:

  - **It runs each sandbox in its own VM** (`docs/ARCHITECTURE.md`, "VM-based
    isolation"). A privileged FUSE mount beside the workload crosses no tenant
    boundary there. This platform runs shared-kernel Pods under `restricted`,
    where the same arrangement is refused at admission. The mechanism was
    portable; the isolation it assumed was not, and that is the whole of
    §14.2's defect.
  - **It has no fallback.** `packages/sandbox-container/src/services/backup-service.ts`
    returns `BACKUP_RESTORE_FAILED` from both the `squashfuse` and the
    `fuse-overlayfs` branch, unmounting on the way out, and keeps no second
    representation to fall back to. Our file-by-file fallback was ours — an
    accident of §14's content-addressed store predating §14.2's archive — and
    §14.7 removes it for parity.
  - Its base filesystem is otherwise **ephemeral** (`Sleeping (state lost)`);
    only session metadata is durable. `mountBucket` (s3fs-FUSE, caller-supplied
    endpoint and options) is a separate mechanism from `createBackup`/
    `restoreBackup`, and the two should not be read as one design.
  - It has **no periodic snapshot**, which §14.6 already records.
