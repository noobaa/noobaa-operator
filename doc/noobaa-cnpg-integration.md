# NooBaa CloudNative-PG Integration

[NooBaa Operator](../README.md) /

## Introduction

NooBaa operator integrates with [CloudNative-PG (CNPG)](https://cloudnative-pg.io/) to provide high availability PostgreSQL database deployments for NooBaa metadata storage. This integration eliminates the single point of failure that existed with the previous standalone PostgreSQL StatefulSet approach.

CloudNative-PG is an open-source Kubernetes operator designed to manage PostgreSQL workloads on any supported Kubernetes cluster. It provides automated failover, self-healing capabilities, and declarative management of PostgreSQL configurations, making it an ideal solution for NooBaa's database requirements.

### Key Benefits

- **High Availability**: Automated failover and self-healing capabilities
- **Zero Data Loss**: Optional synchronous replication support
- **Declarative Management**: Kubernetes-native database configuration
- **Scalability**: Support for read replicas and cluster scaling
- **Monitoring**: Prometheus-compatible metrics export

## High-level CloudNative-PG Concepts

### Core Components

CloudNative-PG introduces several custom Kubernetes resources:

- **[Cluster](https://cloudnative-pg.io/documentation/1.27/cloudnative-pg.v1/#postgresql-cnpg-io-v1-Cluster)**: Represents a PostgreSQL cluster with one primary instance and optional replicas
- **[ImageCatalog](https://cloudnative-pg.io/documentation/1.27/cloudnative-pg.v1/#postgresql-cnpg-io-v1-ImageCatalog)**: Maps PostgreSQL major versions to specific container images
- **Services**: Automatically created read-write and read-only services for database access
- **Secrets**: Automatically managed database credentials and certificates

### Key Features

- **Asynchronous Replication**: Default replication mode for better performance
- **Synchronous Replication**: Optional zero data loss guarantee (RPO=0)
- **Automated Failover**: Promotes the most aligned replica when primary fails
- **Self-healing**: Automatic recreation of failed replicas
- **Planned Switchover**: Manual promotion of selected replicas
- **Monitoring**: Built-in Prometheus metrics export
- **TLS Support**: Secure connections with client certificate authentication

### Architecture

CloudNative-PG manages PostgreSQL clusters directly without using StatefulSets, instead directly managing Persistent Volume Claims (PVCs). This provides more flexibility and better integration with Kubernetes storage systems.

## High-level Integration Description

### CLI Integration

The NooBaa CLI provides comprehensive CloudNative-PG management commands:

```bash
noobaa cnpg --help
```

Available commands:
- `install` - Install CloudNative-PG operator
- `uninstall` - Uninstall CloudNative-PG operator  
- `yaml` - Show bundled CloudNative-PG YAML manifests
- `status` - Check CloudNative-PG operator deployment status

The CLI installs CloudNative-PG and sets `spec.dbSpec` when creating a new system with a managed database. External PostgreSQL is also supported through `spec.externalPgSecret`. When configured, NooBaa uses that external database instead of creating a managed CNPG cluster. Starting with NooBaa operator version 6.1, standalone PostgreSQL StatefulSet deployments are no longer supported. When installing via OLM, the CloudNative-PG operator deployment and resources are included in the ClusterServiceVersion (CSV).

### Operator Reconciliation Loop

The NooBaa operator integrates CloudNative-PG reconciliation into its main reconciliation phases:

#### Phase 2: Creating
In version 6.1 and later, during the "Creating" phase, the operator:
1. **Creates ImageCatalog**: Maps PostgreSQL major versions to container images
2. **Creates Cluster**: Establishes the PostgreSQL cluster with appropriate configuration
3. **Handles Snapshot Recovery**: Restores a CNPG cluster from a configured volume snapshot when the Cluster resource is absent

Before version 6.1, CNPG reconciliation also handled importing data from an existing standalone PostgreSQL StatefulSet. This import flow was removed in version 6.1; snapshot recovery is a separate operation.

#### Database Reconciliation Logic
In version 6.1 and later, CNPG reconciliation handles three main scenarios:

1. **Fresh Install**: Creates a new empty CNPG cluster
2. **Existing CNPG Cluster**: Updates configuration and manages cluster lifecycle
3. **Snapshot Recovery**: Recreates a missing CNPG cluster using `spec.dbSpec.dbRecovery`

> **Before version 6.1:** An additional scenario was **Upgrade from Standalone DB**: Imports data from existing StatefulSet-based PostgreSQL. This import flow is no longer supported starting with version 6.1.

### OLM and CSV Generation

CloudNative-PG resources are integrated into the Operator Lifecycle Manager (OLM) deployment:

#### CSV Generation
- CNPG resources are included in the ClusterServiceVersion (CSV) when `--include-cnpg` flag is used
- CNPG CRDs are bundled with NooBaa operator CRDs
- Security contexts are modified for OLM compliance
- Related images include CNPG operator image

#### OLM Integration
- CNPG operator is deployed alongside NooBaa operator
- RBAC permissions are properly configured for namespace-scoped operations
- Webhook configurations are included for admission control

### API Group Customization

To avoid conflicts with upstream CloudNative-PG installations, NooBaa uses a custom API group:

- **Default**: `postgresql.cnpg.noobaa.io/v1`
- **Upstream**: `postgresql.cnpg.io/v1` (when `USE_CNPG_API_GROUP=true`)

This customization is handled through environment variables and YAML manifest modifications.

## Low-level Code Description

### Core Integration Files

#### `pkg/cnpg/cnpg.go`
Main CloudNative-PG integration package containing:

- **Resource Management**: Loading and modifying CNPG operator manifests
- **CLI Commands**: Implementation of `noobaa cnpg` commands
- **API Group Handling**: Custom API group configuration
- **RBAC Configuration**: Namespace-scoped permissions setup

Key functions:
- `LoadCnpgResources()`: Loads CNPG operator manifests from embedded files
- `modifyResources()`: Customizes resources for NooBaa deployment
- `getCnpgAPIGroup()`: Returns appropriate API group based on configuration

#### `pkg/system/db_reconciler.go`
Database reconciliation logic handling:

- **Cluster Reconciliation**: Main reconciliation function for CNPG clusters
- **Image Catalog Management**: Handles PostgreSQL version and image mapping
- **Recovery Logic**: Configures recovery from CNPG volume snapshots
- **Status Updates**: Tracks cluster readiness and status

Key functions:
- `ReconcileCNPGCluster()`: Main reconciliation entry point
- `reconcileCNPGImageCatalog()`: Manages PostgreSQL image versions
- `reconcileDBCluster()`: Handles cluster creation and updates
- `reconcileClusterRecovery()`: Configures database recovery from a volume snapshot

#### `pkg/apis/noobaa/v1alpha1/noobaa_types.go`
API definitions for database configuration:

- **NooBaaDBSpec**: Database specification in NooBaa CR
- **NooBaaDBStatus**: Database status reporting

Database selection fields:
- `DBSpec`: Managed PostgreSQL configuration under `spec.dbSpec`; required for main-cluster systems when not using external PostgreSQL
- `ExternalPgSecret`: External PostgreSQL connection secret under `spec.externalPgSecret`

Joining clusters configured with `spec.joinSecret` require neither `spec.dbSpec` nor `spec.externalPgSecret`.

Configure the managed database through `spec.dbSpec`. Starting with version 6.1, the reconciler no longer uses these standalone DB fields directly under `spec`:

- `dbImage`
- `dbConf`
- `dbType`
- `dbResources`
- `dbVolumeResources`
- `dbStorageClass`

Admission requires new main-cluster systems to specify `spec.dbSpec` or `spec.externalPgSecret`.

When creating a new system, the CLI maps the image, resource, volume-size, and storage-class options into `spec.dbSpec`. When writing or editing a NooBaa CR directly, configure these settings under `spec.dbSpec`.

- `DBImage`: PostgreSQL container image override
- `PostgresMajorVersion`: PostgreSQL major version specification
- `Instances`: Number of database instances
- `DBResources`: Resource requirements for database pods
- `DBMinVolumeSize`: Minimum volume size for database storage
- `DBStorageClass`: Storage class for database volumes
- `DBConf`: PostgreSQL configuration overrides

#### `pkg/apis/noobaa/v1alpha1/cnpg_types.go`
CloudNative-PG type registrations:

- Registers CNPG types with custom API group
- Handles both upstream and custom API group variants
- Integrates with Kubernetes scheme for type recognition

### Database Configuration

#### Default Configuration
The operator sets optimized PostgreSQL parameters:

```go
overrideParameters := map[string]string{
    "huge_pages":                   "off",
    "max_connections":              "600",
    "effective_cache_size":         "3GB",
    "maintenance_work_mem":         "256MB",
    "checkpoint_completion_target": "0.9",
    "wal_buffers":                  "16MB",
    "default_statistics_target":    "100",
    "random_page_cost":             "1.1",
    "effective_io_concurrency":     "300",
    "work_mem":                     "1747kB",
    "min_wal_size":                 "2GB",
    "max_wal_size":                 "8GB",
    "pg_stat_statements.track":     "all",
}
```

#### Resource Management
- **CPU and Memory**: Configurable through `DBSpec.DBResources`
- **Storage**: Configurable through `DBSpec.DBMinVolumeSize` and `DBSpec.DBStorageClass`
- **Instances**: Default 2 instances (1 primary + 1 replica)

### Import Process

> **Version note:** The import process below applies to operator versions before 6.1 that support CNPG migration. Starting with version 6.1, standalone PostgreSQL deployment and import are no longer supported. Complete migration using a version that supports it before upgrading to 6.1 or later.

For upgrades from standalone PostgreSQL deployments:

1. **Pod Shutdown**: Stops NooBaa core and endpoint pods
2. **Volume Analysis**: Checks existing database volume usage
3. **Size Calculation**: Doubles volume size if usage > 33%
4. **Import Configuration**: Sets up external cluster connection
5. **Data Migration**: Uses CNPG's microservice import type
6. **Cleanup**: Scales down old StatefulSet to 0 replicas

### Snapshot Recovery

Set `spec.dbSpec.dbRecovery` and explicitly delete the CNPG Cluster resource to initiate recovery from a volume snapshot. See [NooBaa DB Backup and Recovery](noobaa-db-backup.md) for configuration and recovery instructions.

### Monitoring and Status

#### Status Tracking
The operator tracks database status through `NooBaaDBStatus`:

- `DBClusterStatus`: Current cluster state (None, Creating, Recovering, Ready, Updating, Failed); Importing is retained for compatibility with older versions
- `DBCurrentImage`: Current PostgreSQL image
- `CurrentPgMajorVersion`: PostgreSQL major version
- `ActualVolumeSize`: Actual volume size

#### Monitoring Configuration
- **Default**: Prometheus monitoring enabled with TLS (`monitoring.tls.enabled: true`)
- **Disable**: Set annotation `noobaa.io/disable_db_default_monitoring=true`
- **Metrics**: Exported on port 9187
- **TLS**: The metrics endpoint is served over TLS by default. The operator sets `monitoring.tls.enabled: true` on the CNPG Cluster resource, which forces all database instances to expose their metrics endpoint over HTTPS


### Security Considerations

#### RBAC Configuration
- **Namespace-scoped**: Most permissions limited to NooBaa namespace
- **Cluster-scoped**: Only nodes and clusterimagecatalogs require cluster permissions
- **Webhook Permissions**: Separate cluster role for admission webhooks

#### Network Security
- **Internal Communication**: Database pods communicate within cluster network
- **Service Discovery**: Uses Kubernetes services for database access
- **TLS Support**: TLS encryption is enforced for all TCP connections to the internal database. noobaa-core connects over TLS, and the operator configures a `pg_hba.conf` rule (`hostnossl all all all reject`) on the CNPG Cluster so the server rejects any plaintext (`sslmode=disable`) connection. TLS is also enabled by default for monitoring endpoints

### DB dump command

Diagnostics collection and database dump commands now feature a new `--dump-from` option. This allows users to target either the primary (`primary`) or replica (`replica`) database, with the primary selected by default.
When executed, database dumps direct to the specified database pod and generate SQL output accessible locally


```
noobaa diagnostics db-dump --dump-from primary
```


#### OpenShift Security Context Compatibility

The upstream CloudNative-PG operator deployment pins an explicit `runAsUser`/`runAsGroup` (e.g. `10001`) on its controller pod. On OpenShift the `restricted-v2` SCC rejects explicit UIDs outside the per-namespace allowed range.

During CLI installs and upgrades, NooBaa automatically detects OpenShift by checking for the `restricted-v2` SCC and adjusts the CNPG operator deployment's security context:

- Pod `securityContext`: removes `runAsUser`, `runAsGroup`, and `seccompProfile`; sets `runAsNonRoot: true`.
- Container `securityContext`: removes `runAsUser`/`runAsGroup`; sets `allowPrivilegeEscalation: false`, `readOnlyRootFilesystem: true`, and `capabilities.drop: ["ALL"]`.

With `runAsUser`/`runAsGroup` removed, OpenShift injects a UID from the namespace range. On Kubernetes, the upstream security context is kept. Generated OLM CSVs always apply the same adjustments without requiring a cluster connection.

### Legacy DB StatefulSet cleanup (6.1 and later)

Migration to CNPG scales down the old DB StatefulSet and leaves it in place. Starting with version 6.1, the operator removes this leftover StatefulSet once it has zero replicas, CNPG is healthy, and NooBaa components are configured to use CNPG. NooBaa must also report that it is ready, with ready core and endpoint workloads.

If these conditions are not met, cleanup is skipped until another reconciliation, with an event when the skip reason changes. Temporary failures trigger a retry after 30 seconds. Cleanup does not block normal reconciliation.

A successful cleanup event lets customers know they can manually delete the old PVCs when no longer needed. PVC retention follows the existing StatefulSet policy.

Note: If `whenDeleted` is set to `Delete`, Kubernetes also deletes the associated PVCs when the StatefulSet is deleted.

### Troubleshooting

#### Common Issues
1. **Import Failures** (before version 6.1): Check volume space and permissions
2. **Cluster Not Ready**: Verify CNPG operator deployment
3. **Resource Constraints**: Ensure adequate CPU/memory allocation
4. **Storage Issues**: Verify storage class and volume provisioning
5. **Recovery Failures**: Check the configured volume snapshot and storage provisioning

#### Debugging Commands
```bash
# Check CNPG operator status
noobaa cnpg status

# View cluster status
kubectl get clusters.postgresql.cnpg.noobaa.io

# Check cluster events
kubectl describe cluster <cluster-name>

# View CNPG operator logs
kubectl logs -n <namespace> deployment/cnpg-controller-manager
```

## References

- [CloudNative-PG Documentation v1.27](https://cloudnative-pg.io/documentation/1.27/)
- [PostgreSQL High Availability](https://www.postgresql.org/docs/current/high-availability.html)
