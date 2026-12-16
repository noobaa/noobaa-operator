[NooBaa Operator](../README.md) /
# Annotations

The NooBaa operator reads a small set of Kubernetes annotations to turn on optional or advanced behavior
that is not part of the CRD spec. This page lists every annotation the operator reads, on which resource,
which values it accepts, and what it does.

Unless noted otherwise, an annotation that is absent, or set to any value other than the accepted one, keeps the default behavior.

## Setting and removing annotations

Use `kubectl annotate` (or `oc annotate` on OpenShift). Add `--overwrite` to change an existing value, and add a
trailing `-` to the key to remove it:

```shell
# set
kubectl annotate noobaa noobaa -n <NAMESPACE> noobaa.io/enable_s3_tables_dev_preview=true
# change
kubectl annotate noobaa noobaa -n <NAMESPACE> noobaa.io/enable_s3_tables_dev_preview=false --overwrite
# remove
kubectl annotate noobaa noobaa -n <NAMESPACE> noobaa.io/enable_s3_tables_dev_preview-
```

Adding, changing or removing any `noobaa.io/*` annotation on the `NooBaa` CR triggers a reconcile of the system.
Changes to annotations without the `noobaa.io/` prefix (such as `MulticloudObjectGatewayProviderMode`) do not
trigger a reconcile by themselves; they are applied on the next reconcile.

## NooBaa CR annotations

These annotations are set on the `NooBaa` resource (`kubectl get noobaa -n <NAMESPACE>`).

| Annotation | Accepted value | Default |
| :--- | :--- | :--- |
| [`noobaa.io/skip_topology_spread_constraints`](#noobaaioskip_topology_spread_constraints) | `"true"` (exact) | Default topology spread constraints are set |
| [`noobaa.io/disable_db_default_monitoring`](#noobaaiodisable_db_default_monitoring) | `"true"` (exact) | DB monitoring enabled |
| [`noobaa.io/alertmanager_host_override`](#noobaaioalertmanager_host_override) | `https://<host>:<port>` | In-cluster OpenShift Alertmanager |
| [`noobaa.io/pvc_access_mode_rwo`](#noobaaiopvc_access_mode_rwo) | `"true"` (exact) | `ReadWriteOncePod` |
| [`noobaa.io/enable_s3_tables_dev_preview`](#noobaaioenable_s3_tables_dev_preview) | `"true"` (case-insensitive) | Disabled |
| [`noobaa.io/disable_n2n_tls`](#noobaaiodisable_n2n_tls) | `"true"` (case-insensitive) | N2N TLS enabled |
| [`MulticloudObjectGatewayProviderMode`](#multicloudobjectgatewayprovidermode) | `"true"` (case-insensitive) | Disabled |

### `noobaa.io/skip_topology_spread_constraints`

When set to `"true"`, the operator does not reconcile the topology spread constraints of the `noobaa-endpoint`
deployment. By default, the operator sets a constraint that spreads endpoint pods across hosts, plus one on
`spec.affinity.topologyKey` when it is set to another key (only when the cluster supports
`NodeInclusionPolicyInPodTopologySpread`). Use it when you want to manage the endpoint topology spread
constraints yourself.

### `noobaa.io/disable_db_default_monitoring`

When set to `"true"`, the operator disables the default monitoring (`spec.monitoring.enablePodMonitor`) of the
CNPG database cluster. By default, monitoring is enabled.

### `noobaa.io/alertmanager_host_override`

Overrides the Alertmanager address that the operator uses to silence the CNPG PodDisruptionBudget alerts.
The value must be in the format `https://<alertmanager-host>:<port>`. When absent or empty, the operator uses
`https://alertmanager-main.openshift-monitoring.svc.cluster.local:9094`. A change takes effect on the next
eligible silence check, which is throttled for 1 hour after the previous check.

### `noobaa.io/pvc_access_mode_rwo`

When set to `"true"`, the CNPG database PVC template uses the `ReadWriteOnce` access mode instead of the default
`ReadWriteOncePod`. Use it when the CSI driver does not support `ReadWriteOncePod`. Kubernetes does not allow
changing the access mode of an existing PVC, so this affects only DB PVCs that are created after the change.

### `noobaa.io/enable_s3_tables_dev_preview`

Enables the S3 Tables Developer Preview. When set to `"true"`, the operator:

- Creates the tables Service, and the tables Route (unless `spec.disableRoutes` is set).
- Sets `CONFIG_JS_S3_TABLES_ENABLED=true` on the core, endpoint (including joined endpoints), bg-workers and
  bg-executors containers.

When the annotation is removed or set to another value, the operator removes the env variable and deletes the
tables Service and Route that it owns. Table-bucket data is not deleted.

### `noobaa.io/disable_n2n_tls`

> **Testing / development knob only. Do not use in production.** It turns off encryption of node-to-node (N2N)
> data traffic between NooBaa components.

When set to `"true"`, the operator sets the `N2N_TLS_DISABLED=true` env variable on:

- The `noobaa-core` statefulset, the `noobaa-endpoint` deployment (including joined endpoints),
  the `noobaa-bg-workers` statefulset and the `noobaa-bg-executors` deployment.
- PV-pool backing store agent pods.

When the annotation is removed or set to another value, the operator removes the env variable. Changing the
effective setting rolls the core, endpoint and bg pods, and the operator deletes and recreates the PV-pool agent
pods, so all N2N peers use the same setting. A case-only edit (for example `"true"` to `"TRUE"`) queues a
reconcile but does not roll pods because the rendered env variable (`N2N_TLS_DISABLED=true`) is unchanged.
Because `noobaa-core`, `noobaa-bg-workers` and `noobaa-bg-executors` also import `noobaa-config` via `envFrom`,
if `N2N_TLS_DISABLED` was set manually in `noobaa-config`, remove that key as well when re-enabling TLS.

In joined-cluster deployments, changing the annotation on the primary `NooBaa` CR does not update joined
clusters. Each joined `NooBaa` CR controls its own `noobaa-endpoint` deployment and must carry the same
effective setting as the primary CR. (A joined cluster is a separate `NooBaa` CR configured with
`spec.joinSecret` that runs only `noobaa-endpoint` pods connected to a primary cluster's `noobaa-core` and
database, rather than deploying its own core, database or background workers.)

### `MulticloudObjectGatewayProviderMode`

When set to `"true"`, the operator sets `RESTRICT_RESOURCE_DELETION=true` on the core container (otherwise
`"false"`). With this setting, noobaa-core allows a pool or resource to be deleted only by its owner account
or by the system owner. This annotation has no `noobaa.io/` prefix, so changing it does not trigger a reconcile
by itself.

## Other CR annotations

| Annotation | Resource | Accepted value | Behavior |
| :--- | :--- | :--- | :--- |
| `noobaa.io/pause-reconcile` | `BackingStore`, `NamespaceStore` | `"true"` (exact) | The reconciler skips the store and requeues after 5 seconds. The store endpoint-change validation is also skipped. Set and removed by the connection update CLI - see [Connection Update](connection-update.md). |
| `rgw` | `BackingStore` | any value (presence only) | Marks an S3-compatible backing store as backed by Ceph RGW. The operator reports the Ceph cluster available capacity to noobaa-core for this store. The operator sets it on the default backing store it creates on RGW. |
| `remote-obc-creation` | `ObjectBucketClaim` | `"true"` (case-insensitive) | Marks an OBC created for a client cluster. The provisioner uses the external S3 or Vectors address when available (falling back to the internal address). In the `noobaa obc` CLI, `list` hides remote claims only when `--local-obc-only` is passed, and `delete`, `status` and `regenerate` refuse them (`status` and `regenerate` can be forced with `--remote-obc`). |

Annotation-only edits to `BackingStore` and `NamespaceStore` (such as `noobaa.io/pause-reconcile` or `rgw`) do not
independently queue their store controllers; they take effect on the next reconcile (once paused via
`noobaa.io/pause-reconcile`, the store reconciler requeues every 5 seconds until the annotation is removed).

## Operator-managed annotations

The operator also writes some annotations on the resources it manages, for example `noobaa.io/configmap-hash`
on the core, endpoint and bg pod templates (used to roll pods when `noobaa-config` changes) and
`openshift.io/required-scc` (see [SCC Annotation](scc-annotation.md)). These are internal - do not set or change them manually.
