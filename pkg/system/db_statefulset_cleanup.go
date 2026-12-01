package system

import (
	"fmt"
	"slices"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	"github.com/noobaa/noobaa-operator/v5/pkg/util"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const standaloneDBCleanupSkippedReason = "StandaloneDBCleanupSkipped"

// cleanupStandaloneDB is best effort: cleanup must never fail normal reconciliation.
func (r *Reconciler) cleanupStandaloneDB() {
	r.waitingForStandaloneDBCleanup = false
	if !r.shouldReconcileCNPGCluster() || r.JoinSecret != nil {
		return
	}
	if err := r.removeStandaloneDB(); err != nil {
		reportErr := r.reportStandaloneDBCleanupSkipped(err)
		for _, cleanupErr := range []error{err, reportErr} {
			if cleanupErr == nil || errors.IsForbidden(cleanupErr) || errors.IsUnauthorized(cleanupErr) ||
				errors.IsBadRequest(cleanupErr) || errors.IsInvalid(cleanupErr) || errors.IsNotFound(cleanupErr) {
				continue
			}
			if perr, ok := cleanupErr.(*util.PersistentError); ok && perr.Reason == standaloneDBCleanupSkippedReason {
				continue
			}
			r.waitingForStandaloneDBCleanup = true
		}
	}
}

// removeStandaloneDB deletes the legacy DB StatefulSet after verifying it is
// scaled down, CNPG is healthy, and NooBaa components are configured to use CNPG.
func (r *Reconciler) removeStandaloneDB() error {
	sts := &appsv1.StatefulSet{}
	key := client.ObjectKey{Namespace: r.NooBaa.Namespace, Name: r.NooBaa.Name + "-db-pg"}
	if err := r.Client.Get(r.Ctx, key, sts); err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("cannot read standalone DB StatefulSet %s: %w", key, err)
	}
	if !sts.DeletionTimestamp.IsZero() {
		return nil
	}
	if err := r.checkStandaloneDBRemovalPreconditions(sts); err != nil {
		return err
	}

	// Preconditions prevent deleting a replacement or a StatefulSet scaled up since the replica check.
	// PVC retention policy is intentionally not guarded.
	if err := r.Client.Delete(r.Ctx, sts, client.Preconditions{UID: &sts.UID, ResourceVersion: &sts.ResourceVersion}); err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("cannot delete standalone DB StatefulSet %s: %w", key, err)
	}
	r.Logger.Infof("deleted standalone DB StatefulSet %s", key)
	if r.Recorder != nil {
		r.Recorder.Eventf(r.NooBaa, nil, corev1.EventTypeNormal,
			"StandaloneDBDeleted", "CleanupStandaloneDB",
			"Deleted legacy DB StatefulSet %s after verifying CNPG is active. You can manually delete the old StatefulSet PVCs if they are no longer needed. PVC retention policy was left unchanged.", key)
	}
	return nil
}

// checkStandaloneDBRemovalPreconditions verifies that the legacy DB is scaled down,
// CNPG is healthy, and NooBaa clients are configured to use CNPG.
func (r *Reconciler) checkStandaloneDBRemovalPreconditions(sts *appsv1.StatefulSet) error {
	key := client.ObjectKeyFromObject(sts)
	if !metav1.IsControlledBy(sts, r.NooBaa) {
		return util.NewPersistentError(standaloneDBCleanupSkippedReason, fmt.Sprintf("Keeping standalone DB StatefulSet %s: it is not controlled by this NooBaa", key))
	}
	// Desired replicas must be zero so the controller will not create DB pods.
	// Observed replicas must also be zero because existing pods may still be terminating.
	// A nil desired replica count defaults to one.
	if sts.Spec.Replicas == nil || *sts.Spec.Replicas != 0 || sts.Status.Replicas != 0 {
		return util.NewPersistentError(standaloneDBCleanupSkippedReason, fmt.Sprintf("Keeping standalone DB StatefulSet %s: desired and current replicas must both be zero", key))
	}
	if r.CNPGCluster == nil {
		return util.NewPersistentError(standaloneDBCleanupSkippedReason, fmt.Sprintf("Keeping standalone DB StatefulSet %s: CNPG cluster is unavailable", key))
	}
	cluster := &cnpgv1.Cluster{}
	if err := r.Client.Get(r.Ctx, client.ObjectKeyFromObject(r.CNPGCluster), cluster); err != nil {
		return fmt.Errorf("cannot read CNPG cluster: %w", err)
	}
	if !cluster.DeletionTimestamp.IsZero() || !isClusterReady(cluster) || cluster.Status.ReadyInstances < 1 || cluster.Status.CurrentPrimary == "" {
		return util.NewPersistentError(standaloneDBCleanupSkippedReason, fmt.Sprintf("Keeping standalone DB StatefulSet %s: CNPG must be Ready with a ready primary", key))
	}
	primary := &corev1.Pod{}
	if err := r.Client.Get(r.Ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: cluster.Status.CurrentPrimary}, primary); err != nil {
		return fmt.Errorf("cannot read CNPG primary pod: %w", err)
	}
	if !metav1.IsControlledBy(primary, cluster) || !primary.DeletionTimestamp.IsZero() || primary.Status.Phase != corev1.PodRunning || !isPodReady(primary) {
		return util.NewPersistentError(standaloneDBCleanupSkippedReason, fmt.Sprintf("Keeping standalone DB StatefulSet %s: CNPG primary pod is not Running and Ready", key))
	}

	// Verify the secret's host points to CNPG.
	secret := &corev1.Secret{}
	if err := r.Client.Get(r.Ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: r.getClusterSecretName()}, secret); err != nil {
		return fmt.Errorf("cannot read CNPG application secret: %w", err)
	}
	host := string(secret.Data["host"])
	// NooBaa needs metadata writes, so the main host must use the read-write service.
	service := cluster.Name + "-rw"
	if host != service && host != service+"."+cluster.Namespace && host != service+"."+cluster.Namespace+".svc" && host != service+"."+cluster.Namespace+".svc.cluster.local" {
		return util.NewPersistentError(standaloneDBCleanupSkippedReason, fmt.Sprintf("Keeping standalone DB StatefulSet %s: application secret host does not point to the CNPG read-write service", key))
	}

	// Check the current core and endpoint configuration.
	core := &appsv1.StatefulSet{}
	if err := r.Client.Get(r.Ctx, client.ObjectKeyFromObject(r.CoreApp), core); err != nil {
		return fmt.Errorf("cannot read core StatefulSet: %w", err)
	}
	endpoint := &appsv1.Deployment{}
	if err := r.Client.Get(r.Ctx, client.ObjectKeyFromObject(r.DeploymentEndpoint), endpoint); err != nil {
		return fmt.Errorf("cannot read endpoint Deployment: %w", err)
	}
	if !r.isDBPodConfiguredForCNPG(&core.Spec.Template.Spec, "core") || !r.isDBPodConfiguredForCNPG(&endpoint.Spec.Template.Spec, "endpoint") {
		return util.NewPersistentError(standaloneDBCleanupSkippedReason, fmt.Sprintf("Keeping standalone DB StatefulSet %s: core and endpoint workloads must use the CNPG host", key))
	}
	ready, err := r.areDBClientsReadyForCleanup()
	if err != nil {
		return fmt.Errorf("cannot check DB client pods: %w", err)
	}
	if !ready {
		return util.NewPersistentError(standaloneDBCleanupSkippedReason, fmt.Sprintf("Keeping standalone DB StatefulSet %s: waiting for DB client pods to use CNPG and a core pod to be Ready", key))
	}

	return r.checkNooBaaHealthForDBCleanup(core, endpoint)
}

// checkNooBaaHealthForDBCleanup requires core and endpoint controllers to have observed
// their latest specs, core to have its desired ready replicas, and endpoints to have
// their desired updated, ready and available replicas. Neither workload may be
// terminating or scaled to zero. The NooBaa API must also respond with READY.
// The API reports initialization state, so READY alone does not confirm workload
// health; it can still be returned while pods are unavailable or a rollout is incomplete.
func (r *Reconciler) checkNooBaaHealthForDBCleanup(core *appsv1.StatefulSet, endpoint *appsv1.Deployment) error {
	coreReplicas := int32(1)
	if core.Spec.Replicas != nil {
		coreReplicas = *core.Spec.Replicas
	}
	if !core.DeletionTimestamp.IsZero() || core.Status.ObservedGeneration < core.Generation || coreReplicas < 1 || core.Status.ReadyReplicas < coreReplicas {
		return util.NewPersistentError(standaloneDBCleanupSkippedReason, "Keeping standalone DB StatefulSet: core has not reached its desired ready replicas")
	}
	endpointReplicas := int32(1)
	if endpoint.Spec.Replicas != nil {
		endpointReplicas = *endpoint.Spec.Replicas
	}
	if !endpoint.DeletionTimestamp.IsZero() || endpoint.Status.ObservedGeneration < endpoint.Generation || endpointReplicas < 1 ||
		endpoint.Status.UpdatedReplicas < endpointReplicas || endpoint.Status.ReadyReplicas < endpointReplicas || endpoint.Status.AvailableReplicas < endpointReplicas {
		return util.NewPersistentError(standaloneDBCleanupSkippedReason, "Keeping standalone DB StatefulSet: endpoints have not reached their desired updated, ready and available replicas")
	}
	if r.NBClient == nil {
		return util.NewPersistentError(standaloneDBCleanupSkippedReason, "Keeping standalone DB StatefulSet: NooBaa API client is unavailable")
	}
	status, err := r.NBClient.ReadSystemStatusAPI()
	if err != nil {
		return fmt.Errorf("cannot check NooBaa system readiness: %w", err)
	}
	if status.State != "READY" {
		return util.NewPersistentError(standaloneDBCleanupSkippedReason, fmt.Sprintf("Keeping standalone DB StatefulSet: NooBaa system state is %q, expected READY", status.State))
	}
	return nil
}

// Save the last reported reason so retries and operator restarts do not repeat the same event.
// Return reporting errors so transient failures can be retried without failing reconciliation.
func (r *Reconciler) reportStandaloneDBCleanupSkipped(cleanupErr error) error {
	const standaloneDBCleanupSkipReasonAnnotation = "noobaa.io/standalone-db-cleanup-skip-reason"

	if r.Recorder == nil {
		return nil
	}
	sts := &appsv1.StatefulSet{}
	key := client.ObjectKey{Namespace: r.NooBaa.Namespace, Name: r.NooBaa.Name + "-db-pg"}
	if err := r.Client.Get(r.Ctx, key, sts); err != nil {
		r.Logger.Warnf("cannot read standalone DB StatefulSet %s: %v", key, err)
		return err
	}
	reason := cleanupErr.Error()
	if sts.Annotations[standaloneDBCleanupSkipReasonAnnotation] == reason {
		return nil
	}
	before := sts.DeepCopy()
	if sts.Annotations == nil {
		sts.Annotations = make(map[string]string)
	}
	sts.Annotations[standaloneDBCleanupSkipReasonAnnotation] = reason
	if err := r.Client.Patch(r.Ctx, sts, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		r.Logger.Warnf("cannot save standalone DB cleanup skip reason: %v", err)
		return err
	}
	r.Logger.Warnf("skipping standalone DB cleanup: %v", cleanupErr)
	r.Recorder.Eventf(r.NooBaa, nil, corev1.EventTypeWarning,
		standaloneDBCleanupSkippedReason, "CleanupStandaloneDB", "%v", cleanupErr)
	return nil
}

// isDBPodConfiguredForCNPG checks whether the named container in the pod spec is configured to use CNPG.
func (r *Reconciler) isDBPodConfiguredForCNPG(spec *corev1.PodSpec, containerName string) bool {
	for i := range spec.Containers {
		if spec.Containers[i].Name == containerName {
			return r.isDBContainerConfiguredForCNPG(&spec.Containers[i], spec)
		}
	}
	return false
}

func (r *Reconciler) isDBContainerConfiguredForCNPG(container *corev1.Container, podSpec *corev1.PodSpec) bool {
	// Direct connection settings take precedence over the mounted CNPG host.
	// Require explicit empty values so EnvFrom cannot supply an old DB address.
	for _, name := range []string{"POSTGRES_HOST", "POSTGRES_CONNECTION_STRING", "POSTGRES_CONNECTION_STRING_PATH"} {
		env := util.GetEnvVariable(&container.Env, name)
		if env == nil || env.Value != "" || env.ValueFrom != nil {
			return false
		}
	}
	hostPath := util.GetEnvVariable(&container.Env, "POSTGRES_HOST_PATH")
	if hostPath == nil || hostPath.ValueFrom != nil || hostPath.Value != postgresSecretMountPath+"/host" {
		return false
	}
	// Find the volume mounted at /etc/postgres-secret without a subpath.
	secretVolumeName := ""
	for _, mount := range container.VolumeMounts {
		if mount.MountPath == postgresSecretMountPath && mount.SubPath == "" && mount.SubPathExpr == "" {
			secretVolumeName = mount.Name
			break
		}
	}
	if secretVolumeName == "" {
		return false
	}

	// Check that the CNPG secret's host key is mounted as the host file.
	for _, volume := range podSpec.Volumes {
		if volume.Name == secretVolumeName {
			secret := volume.Secret
			if secret == nil || secret.SecretName != r.getClusterSecretName() {
				return false
			}
			return len(secret.Items) == 0 || slices.ContainsFunc(secret.Items, func(item corev1.KeyToPath) bool {
				return item.Key == "host" && item.Path == "host"
			})
		}
	}
	return false
}

// areDBClientsReadyForCleanup checks that core, endpoint and BG pods are configured to use CNPG
// and at least one core pod is Running and Ready.
// Check the pods themselves because existing pods may still have the old DB settings.
func (r *Reconciler) areDBClientsReadyForCleanup() (bool, error) {
	pods := &corev1.PodList{}
	// Custom core labels can omit app=noobaa; component labels are always restored.
	for _, componentLabel := range []string{"noobaa-core", "noobaa-s3", "noobaa-bg-workers", "noobaa-bg-executors"} {
		componentPods := &corev1.PodList{}
		if err := r.Client.List(r.Ctx, componentPods, client.InNamespace(r.NooBaa.Namespace), client.MatchingLabels{componentLabel: r.NooBaa.Name}); err != nil {
			return false, err
		}
		pods.Items = append(pods.Items, componentPods.Items...)
	}

	// Records whether we found at least one core pod that Kubernetes reports as Running and Ready.
	hasReadyCorePod := false

	for i := range pods.Items {
		pod := &pods.Items[i]
		containerName := ""
		switch {
		case pod.Labels["noobaa-core"] == r.NooBaa.Name:
			containerName = "core"
		case pod.Labels["noobaa-s3"] == r.NooBaa.Name:
			containerName = "endpoint"
		case pod.Labels["noobaa-bg-workers"] == r.NooBaa.Name:
			containerName = "bg-workers"
		case pod.Labels["noobaa-bg-executors"] == r.NooBaa.Name:
			containerName = "bg-executors"
		default:
			continue
		}
		// Finished pods no longer connect to the DB, so they do not block cleanup.
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		// A terminating pod may still have open connections to the StatefulSet DB.
		if !pod.DeletionTimestamp.IsZero() {
			return false, nil
		}

		if !r.isDBPodConfiguredForCNPG(&pod.Spec, containerName) {
			return false, nil
		}
		if containerName == "core" && pod.Status.Phase == corev1.PodRunning && isPodReady(pod) {
			hasReadyCorePod = true
		}
	}
	return hasReadyCorePod, nil
}
