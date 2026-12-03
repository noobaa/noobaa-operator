# N2N TLS Configuration

NooBaa uses N2N for block traffic between endpoints, core, and storage agents.
Storage agents run in pv-pool pods or inside core. N2N uses `wss://` by default.

Set `N2N_TLS_DISABLED` to `"true"` to use `ws://` and avoid the CPU cost of N2N TLS.
Review the [security considerations](#security-considerations) before enabling it.
S3, IAM, STS, core RPC on port 5443, and database connections use their own TLS settings.

## Configuration

Set the `N2N_TLS_DISABLED` key in the `noobaa-config` ConfigMap. The operator
defaults missing values to `"false"` and preserves an existing value across
operator restarts and upgrades.

```bash
# disable TLS on N2N
oc patch configmap noobaa-config -n openshift-storage --type merge \
  -p '{"data":{"N2N_TLS_DISABLED":"true"}}'

# back to the default
oc patch configmap noobaa-config -n openshift-storage --type merge \
  -p '{"data":{"N2N_TLS_DISABLED":"false"}}'
```

| Pod | Delivery |
|---|---|
| `noobaa-core` | `configMapKeyRef` in `statefulset-core.yaml` |
| `noobaa-endpoint` | `configMapKeyRef` in `deployment-endpoint.yaml` |
| `noobaa-bg-workers` | `envFrom` imports the ConfigMap |
| pv-pool agents | The BackingStore reconciler copies the ConfigMap value into the environment |

The `noobaa.io/configmap-hash` annotation triggers a rollout for core, endpoints,
and background workers when the value changes. The BackingStore reconciler
recreates pv-pool agent pods whose environment differs from the ConfigMap. The
first reconcile after upgrading can also recreate pods that lack the new variable.

### Verifying

```bash
oc get configmap noobaa-config -n openshift-storage -o jsonpath='{.data.N2N_TLS_DISABLED}{"\n"}'
oc exec noobaa-core-0 -n openshift-storage -- printenv N2N_TLS_DISABLED
oc exec deployment/noobaa-endpoint -n openshift-storage -- printenv N2N_TLS_DISABLED
oc get pods -n openshift-storage -l pool
# Replace agent-pod with the name of a pv-pool agent pod.
oc exec agent-pod -n openshift-storage -- printenv N2N_TLS_DISABLED
```

Expect the agent logs to report the listen scheme (`ws` instead of `wss`) after the
agent pods are recreated.

### ODF

Use the same ConfigMap patch on ODF. The NooBaa operator owns these keys, so
the patch persists when `ocs-operator` reconciles the `StorageCluster`.

## Rollout and mixed versions

**Enable the flag after all core, background worker, endpoint, and pv-pool agent
pods have upgraded.** Older dialers reject `ws://` N2N endpoints, which can cause
reads and writes against pv-pool BackingStores to fail.

Each agent advertises the scheme it serves. Updated WebSocket dialers accept both
schemes, so peers can connect while agents start with the new setting in either
direction. Pod replacement can still interrupt existing connections.

With `ROLLBACK_N2N_TO_ICE=true`, both peers must agree on TCP TLS. Toggle
`N2N_TLS_DISABLED` during a period without N2N traffic and wait for the affected
pods to restart before resuming traffic.

## Security considerations

With `N2N_TLS_DISABLED=true`, **observers on the pod network can read N2N RPC
metadata and any auth tokens carried in requests.** Chunk payloads retain their
own encryption and digest checks. The default chunk cipher is AES-256-GCM.
With transport TLS enabled, N2N uses self-signed certificates and skips peer
certificate verification.

The `noobaa-pvpool` NetworkPolicy permits ingress to ports 60101–60600 from pods
in the NooBaa namespace. Restrict plaintext N2N to a trusted pod network.
