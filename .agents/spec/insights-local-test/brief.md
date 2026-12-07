# Brief: bring up `kakt local` with a CAPD managed cluster, then verify "Insights for a tenant application" on it

**Date:** 2026-12-07
**For:** a platform team agent. This is the first test of these changes; the product team tests after you.
**Two parts, in order:**
- **Part A (§3, §5):** `kakt local` with one CAPD managed cluster (ADR-122, committed in `521cdb5e`). It has passed static checks only; this is its first end-to-end run.
- **Part B (§4, §6–§8):** the Insights changes (ADR-078 addendum 12) on that cluster.
**Design:** ADR-078 addendum 12 (`docs/adr/078-the-observability-capability.md`, at the end of the file). It answers Waypoint's request P-1 to P-4:
- **P-1:** an app queries its own metrics;
- **P-2:** an OTLP endpoint with the platform's identity;
- **P-3:** dashboards grouped per group file;
- **P-4:** published observability settings.

**Status of the code:** implemented in the working tree on `main`, **uncommitted**. Static validation passes. **Nothing has run on a cluster yet; that is this brief.**

## 1. Rules

- **Test, don't fix.** If something fails, record the step, the command, the raw output, and what you expected. Don't edit platform code to make a step pass.
- **Don't commit or push anything.** The changes are uncommitted on purpose.
- **Use this working tree.** Build the box from this checkout (`kakt local up` pushes the charts listed in `internal/kakt-cli/local/bundle_push.go` from it), so the box runs exactly what is under test.
- **No hand-made changes on the cluster** beyond what each step says. If you need one to get past a blocker, say so in the report.
- **Never say "pass" for a step you couldn't run.** Mark it blocked, with the reason.

## 2. What changed (the files under test)

| Area | Files |
|---|---|
| P-2: OTLP receiver and identity | `manifests/spoke/spoke-catalog/infra/grafana-alloy.yaml` (pipeline, and Service `grafana-alloy-otlp`); `infra/observability-network-policy.yaml`; `infra/tenant-telemetry-egress.yaml` (new); one line in `infra/kustomization.yaml` |
| P-1: application query route | `infra/victoriametrics/vmauth.yaml` (VMAuth `application`); `spoke-catalog/templated-fields.yaml` (its replicas); `infra/observability-network-policy.yaml` (`platform-observability-application-query`) |
| App and workload declarations | `manifests/tenants/charts/universal-tenant/` (`values.yaml`: `observability`, `environment`; `templates/namespace.yaml`; `templates/observability.yaml` (new)); `manifests/tenants/charts/platform-workload/templates/_values.tpl` (`workload.telemetry`) |
| P-3: dashboards | `manifests/tenants/charts/tenant-dashboards/` (new chart); `manifests/argocd/environment-manager/templates/09-tenant-dashboards-appset.yaml` (new); `05-tenant-app-appset.yaml` (spoke `environment` parameter; `dashboards/` excluded from workloads); `internal/kakt-cli/local/bundle_push.go` (pushes the new chart) |
| P-4: published settings | `universal-tenant/templates/observability.yaml` (ConfigMap `<app>-observability`) |
| Validation | `scripts/validate/preflight/078-{otlp-identity,application-query-isolation,tenant-dashboards}.{sh,py}`; `scripts/validate/cluster/078-{application-telemetry,tenant-dashboards}.sh` |

**How it fits together:**
- **App level:** an app opts in with `observability: {otlp, query, dashboards}` in its `values.yaml`.
- **Workload level:** each workload opts in with `workload.telemetry: {otlp, query}`.
- **Network:** a pod reaches the receiver or the query route only when its namespace carries the platform's opt-in label **and** the pod carries the matching label. Sandbox and session-peer pods are excluded.

## 3. Prerequisites

1. **Host:** the Mac mini. Docker Desktop with at least 24 GiB of memory and 100 GB of free disk.
   - Stop other kind clusters you don't need: `kind get clusters` lists them.
   - Record `docker stats --no-stream` before you start.
   - If memory is the limit, stop and report it. Don't shrink the platform by hand (the local-development skill, A6).
2. **Tools:** Go, `make`, `kubectl`, `helm`, `jq`, `curl`, `python3` with PyYAML, and Docker.
3. **Build `kakt` from this checkout:** `make build`. It regenerates `internal/platform/embedded/` and builds `./bin/kakt`; an un-rebuilt binary runs stale manifests. The regenerated files show up as modified in git: **don't commit them**.
4. **A probe image** for Part B:
   - pinned by digest, because the spoke's Kyverno refuses tags;
   - contains `sh` and `curl`;
   - answers HTTP 200 on port 3000 at the probe paths you set;
   - runs as non-root with a read-only root filesystem.

   **One way to get one:** build `FROM curlimages/curl:<version>` and add `busybox-extras` (as root, then switch back to the image's user). Run it with `command: ["sh","-c","exec busybox-extras httpd -f -p 3000 -h /etc"]` and probe path `/hostname`. Push it to the box's local registry and use its digest. If Kyverno refuses the image, record the refusal and use any digest-pinned image that meets the four conditions above.

## 4. Static checks (no cluster)

Run from this checkout:

```bash
scripts/validate/run.sh preflight --only=otlp-identity,application-query-isolation,tenant-dashboards
```
**Expected:** `modules: 3 passed, 0 failed`, 45+ assertions passed.

```bash
python3 - <<'EOF' > /tmp/config.alloy
import yaml
d=[x for x in yaml.safe_load_all(open('manifests/spoke/spoke-catalog/infra/grafana-alloy.yaml')) if x and x['kind']=='ConfigMap' and x['metadata']['name']=='alloy-config'][0]
print(d['data']['config.alloy'])
EOF
docker run --rm -e NODE_NAME=n -e CELL_ID=c -e TENANT_ID=t -v /tmp:/w \
  grafana/alloy@sha256:9acc2529bc1edb7f5b2bd801dd8334ebc80c158e3a9e5526ecd7c9a273d43189 validate /w/config.alloy
```
**Expected:** exit 0 and no output. This is the pinned Alloy v1.22.0 validating the node agent's config.

## 5. Part A: the box and its CAPD managed cluster

### 5a. The box

| # | Do | Expected |
|---|---|---|
| A1 | `./bin/kakt local up` (fresh; `./bin/kakt local reset --name <name>` first if a box exists). **Don't pass `--bundle-version`**, so the bundle is packaged from this working tree | Reaches `finalize`. `kakt verify` passes. Record the time taken and `docker stats --no-stream` |
| A2 | `./bin/kakt local status` | Shows the box, its ports and its GitOps directory (`$GITOPS` below) |
| A3 | On the hub: `kubectl get infrastructureprovider docker -n platform-capi -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}'` | `True` |
| A4 | On the hub: `kubectl -n platform-capi get pods -l cluster.x-k8s.io/provider=infrastructure-docker` | the CAPD controller is Running |

### 5b. The managed cluster

| # | Do | Expected |
|---|---|---|
| A5 | In `$GITOPS`: `../bin/kakt tenant add-cluster --name <tenant>-dev-01 --environment dev` (adjust the path to `kakt`). The provider, tenant, management cluster, TLS issuer and repository URL are read from the box | Writes `registry/clusters/<tenant>-dev-01/` and the management cluster's `<tenant>-dev-01-infrastructure.yaml`, with provider `docker`, 1 worker and issuer `mkcert-ca`. It reports which values it filled from the box |
| A6 | Run `finalize-cluster` if `add-cluster` says it is needed. Commit and push to the box's repository | The push succeeds |
| A7 | On the hub: `kubectl get spokepools,clusters.cluster.x-k8s.io -A` | The SpokePool is Ready and the Cluster is `Provisioned`. Record the time to get there |
| A8 | `docker ps --format '{{.Names}}' \| grep <tenant>-dev-01` | the control-plane and worker containers, plus the load balancer |
| A9 | On the hub: `kubectl -n platform-ops get secrets -l argocd.argoproj.io/secret-type=cluster --show-labels` | the managed cluster is registered with `spoke-type=pool` and `environment=dev` |
| A10 | ArgoCD: the managed cluster's platform Applications (the spoke catalogue and its siblings) | all Synced and Healthy. List any that aren't, with their conditions |
| A11 | Get the managed cluster's kubeconfig (`$SPOKE`), then run `kubectl --kubeconfig $SPOKE get nodes -o wide` and `kubectl --kubeconfig $SPOKE get pods -A \| grep -v Running \| grep -v Completed` | the nodes are Ready and `arm64`; no pod is stuck. **Report every `ImagePullBackOff` with its image**: a missing `arm64` image is fixed upstream, never worked around |
| A12 | `ZERO_OPS_DIR=$GITOPS scripts/validate/run.sh cluster --only=capd-managed-cluster,managed-cluster-registered,workload-cluster-lifecycle --mode=final` | 0 failed, 0 unverified, 0 pending |

**If Part A doesn't reach A12, stop there** and report it. Part B needs a healthy managed cluster.

### 5c. Insights' platform objects on the managed cluster

| # | Command | Expected |
|---|---|---|
| 5.1 | `kubectl --kubeconfig $SPOKE -n platform-observability get svc grafana-alloy-otlp -o jsonpath='{.spec.internalTrafficPolicy} {.spec.ports[*].port}'` | `Local 4318` |
| 5.2 | `kubectl --kubeconfig $SPOKE -n platform-observability get pods -l observability.platform.io/component=vmauth-application` | 1 pod Running (the `dev` ladder) |
| 5.3 | `kubectl --kubeconfig $SPOKE -n platform-observability get svc vmauth-application` | exists, port 8427 |
| 5.4 | `kubectl --kubeconfig $SPOKE get ccnp tenant-otlp-egress tenant-observability-query-egress` | both exist |
| 5.5 | `kubectl --kubeconfig $SPOKE -n platform-observability get networkpolicy platform-observability-application-query` | exists |
| 5.6 | `kubectl --kubeconfig $SPOKE -n platform-observability logs ds/grafana-alloy --tail=200 \| grep -iE "error\|k8sattributes"` | no component errors; k8sattributes started |
| 5.7 | On the hub: `kubectl -n platform-ops get applicationset tenant-dashboards-folder tenant-dashboards-group` | both exist, no generator error in `.status.conditions` |

## 6. Deploy the probe application

In the box's GitOps repository, create `environments/dev/probe/`. Start from `kakt tenant add-app` if it fits; otherwise copy an existing app's `values.yaml` shape.

**`environments/dev/probe/values.yaml`:** the app's usual required fields (`tenantId` = this box's tenant, `appId: probe`, and the rest your box needs), plus:
```yaml
observability:
  otlp: true
  query: true
  dashboards: true
```

**Two workloads, each a directory with its own chart.** Each chart vendors this checkout's `platform-workload` library: copy `manifests/tenants/charts/platform-workload` into the workload's `charts/`. Helm loads a chart under `charts/` without a `dependencies:` entry, which avoids needing a published release of `platform-workload`.
- `environments/dev/probe/api/`:
  - `Chart.yaml`: `apiVersion: v2`, `name: api`, `version: 0.0.1`, and `appVersion` set to your probe image's `sha256:…` digest;
  - `templates/workload.yaml`: `{{ include "platform-workload.all" . }}`;
  - `values.yaml`:
    ```yaml
    tenantId: <box tenant>
    appId: probe
    costCenter: probe
    workload:
      component: api
      image: {repository: <your probe image repository>}
      command: ["sh", "-c", "exec busybox-extras httpd -f -p 3000 -h /etc"]
      probes:
        liveness: {path: /hostname}
        readiness: {path: /hostname}
      telemetry: {otlp: true, query: true}
    ```
- `environments/dev/probe/nosend/`: the same, with `component: nosend` and **no** `telemetry` block.

**One dashboard group,** in `environments/dev/probe/dashboards/insights.yaml`:
```yaml
dashboards:
  - uid: probe-dev-insights-overview
    title: Insights overview
    templating: {list: [{name: datasource, type: datasource, query: prometheus}]}
    panels:
      - type: timeseries
        title: probe metric
        datasource: {type: prometheus, uid: "${datasource}"}
        targets: [{expr: platform_probe_forge}]
```

Commit and push to the box's repository. **Expected:**

| # | Check | Expected |
|---|---|---|
| 6.1 | ArgoCD Applications for `probe`: spoke provisioning, `api`, `nosend`, `<tenant>-probe-dev-dashboards`, `<tenant>-probe-dev-dashboards-insights` | all Synced and Healthy |
| 6.2 | **No** workload Application named after `dashboards` | none exists |
| 6.3 | `kubectl --kubeconfig $SPOKE get ns tenant-<tenant>-probe --show-labels` | carries `observability.platform.io/otlp=enabled` and `observability.platform.io/query=enabled` |
| 6.4 | `kubectl --kubeconfig $SPOKE -n tenant-<tenant>-probe get pods -L observability.platform.io/otlp-sender,observability.platform.io/query-client` | `api` has both `true`; `nosend` has neither |
| 6.5 | `kubectl --kubeconfig $SPOKE -n tenant-<tenant>-probe get secret probe-observability-query -o jsonpath='{.data.token}' \| wc -c` | non-zero |
| 6.6 | `kubectl --kubeconfig $SPOKE -n tenant-<tenant>-probe get configmap probe-observability -o yaml` | `GRAFANA_URL`, `GRAFANA_METRICS_DATASOURCE=<cluster>-metrics`, `GRAFANA_LOGS_DATASOURCE`, `GRAFANA_FOLDER_UID=probe-dev`, `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_EXPORTER_OTLP_PROTOCOL`, `OBSERVABILITY_QUERY_URL`, `OBSERVABILITY_QUERY_TOKEN_SECRET`, and **no** credential |
| 6.7 | `kubectl --kubeconfig $SPOKE -n platform-observability get vmuser app-<tenant>-probe -o jsonpath='{.spec.targetRefs[0].target_path_suffix}'` | `/?extra_label=namespace=tenant-<tenant>-probe` |

## 7. The validation modules on the live box

```bash
ZERO_OPS_DIR=<box gitops repo> scripts/validate/run.sh cluster --only=application-telemetry,tenant-dashboards --mode=final
```
**Expected:** both modules passed, **0 failed, 0 unverified, 0 pending**. The assertions:
- **T1:** the receiver and the route exist.
- **T2:** a sender claiming `platform-observability`, a fake pod, tenant and cluster is stored as `tenant-<tenant>-probe/<api pod>`.
- **T3 and T6:** `nosend` can't reach the receiver or the route; `curl` gets HTTP 000.
- **T4:** only the app's namespace comes back, for every series, an injected `extra_label`, injected `extra_filters[]`, regex, `or`, `unless`, a subquery, and `/api/v1/series`.
- **T5:** write, import, export, delete, admin, status, `/metrics` and remote read are refused; no token and a wrong token get 401.
- **T7:** the published values are right.
- **G1–G3:** the folders and the dashboard are synchronised to Grafana, the group folder is a child of `probe-dev`, and the dashboard is in it.

Then run the full cluster tier once, to show nothing else regressed:
```bash
ZERO_OPS_DIR=<box gitops repo> scripts/validate/run.sh cluster --mode=final
```
**Expected:** no module that passed before this change fails now. If a failure is unrelated to this change, say so with your reasons.

## 8. Manual checks

| # | Do | Expected |
|---|---|---|
| 8.1 | **Answer Waypoint's question: which stored label names do their attributes get?** From the `api` pod, send a metric with data-point attributes `waypoint.tenant.id`, `waypoint.app.id` and `waypoint.pack` (OTLP/JSON to `$OTEL_EXPORTER_OTLP_ENDPOINT/v1/metrics`), then read its labels with `curl -H "Authorization: Bearer $OBSERVABILITY_QUERY_TOKEN" --data-urlencode 'match[]=<metric>' "$OBSERVABILITY_QUERY_URL/api/v1/series"` | **Record the exact label names.** Expected `waypoint_tenant_id`, `waypoint_app_id` and `waypoint_pack`; report what you actually see |
| 8.2 | Send the same metric with those attributes as **resource** attributes instead | They do **not** appear as labels (§3: resource attributes aren't promoted) |
| 8.3 | Grafana at `https://grafana.<hubDomain>` → Dashboards | Folder `probe (dev)` → child folder `insights` → `Insights overview`, with the `datasource` variable listing `<cluster>-metrics`, and the panel showing the probe metric |
| 8.4 | Delete `dashboards/insights.yaml`, commit and push | Its Application is removed and the `insights` folder and dashboard disappear from Grafana. `probe (dev)` stays while the directory exists |
| 8.5 | Restore it | Folder and dashboard return, **with the same uids** |
| 8.6 | Set `observability.query: false` in the app's `values.yaml`, then sync | The VMUser, the token Secret and generator, the Role and RoleBinding, the SecretStore and the ExternalSecret are removed. The namespace loses `observability.platform.io/query`. From `api`, the route no longer answers (HTTP 000 or 401) |
| 8.7 | Restore `observability.query: true` | Everything returns. The token is a **new** value |
| 8.8 | If your box can start a sandbox (an EphemeralJob) in the probe's namespace, start one and `curl` both addresses from it (`http://grafana-alloy-otlp.platform-observability.svc:4318/v1/metrics` and `http://vmauth-application.platform-observability.svc:8427/api/v1/labels`) | HTTP 000 from both. If you can't start a sandbox, mark this blocked |

## 9. Report

Use one table, numbered as in this brief: step, result (pass, fail or blocked), the raw command output (trimmed), and notes. Include:
- for Part A: how long `kakt local up` took and how long until the managed cluster was provisioned; peak `docker stats` memory; every image that failed to pull on `arm64`;
- the exact stored label names from 8.1;
- the box version (`kakt version`), the managed cluster's name, and the probe image digest;
- every change you made outside this brief's steps.
