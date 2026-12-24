package testutil

import (
	"context"
	"fmt"
	"sort"
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	"github.com/noobaa/noobaa-operator/v5/pkg/util"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// UseReadWriteOnce configures PVCs for Kind's local-path storage.
func UseReadWriteOnce(noobaa *nbv1.NooBaa) {
	if noobaa.Annotations == nil {
		noobaa.Annotations = make(map[string]string)
	}
	noobaa.Annotations[nbv1.PVCAccessModeRWO] = "true"
}

// DeleteNooBaa waits for background cleanup before tests reuse the system name.
func DeleteNooBaa(noobaa *nbv1.NooBaa) error {
	// Use a separate client because the shared client cannot discover PDBs.
	// CNPG uses PDBs (PodDisruptionBudgets) to protect database availability during voluntary pod disruptions.
	c, err := client.New(util.KubeConfig(), client.Options{})
	if err != nil {
		return fmt.Errorf("create KMS cleanup client: %w", err)
	}
	// Use background deletion to avoid repeated KMS cleanup while CNPG resources terminate.
	// Wait for dependents below before the next test reuses the name.
	if !util.KubeDelete(noobaa, client.PropagationPolicy(metav1.DeletePropagationBackground)) {
		return fmt.Errorf("failed to delete KMS test NooBaa")
	}
	// Fail the test if dependent resources take more than five minutes to disappear.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	noobaaResourceUIDs := map[types.UID]bool{noobaa.UID: true}
	var remainingResources []string
	err = wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		var err error
		remainingResources, err = remainingDependents(ctx, c, noobaa, noobaaResourceUIDs)
		return len(remainingResources) == 0, err
	})
	if err != nil {
		return fmt.Errorf("wait for KMS test resource cleanup; remaining resources: %v: %w", remainingResources, err)
	}
	return nil
}

// remainingDependents lists old NooBaa resources that still exist and remembers their UIDs for later polls.
func remainingDependents(ctx context.Context, c client.Client, noobaa *nbv1.NooBaa, noobaaResourceUIDs map[types.UID]bool) ([]string, error) {
	lists := []client.ObjectList{
		&cnpgv1.ClusterList{}, &cnpgv1.ImageCatalogList{},
		&appsv1.StatefulSetList{}, &appsv1.DeploymentList{}, &appsv1.ReplicaSetList{},
		&batchv1.JobList{}, &policyv1.PodDisruptionBudgetList{},
		&corev1.PodList{}, &corev1.PersistentVolumeClaimList{},
		&corev1.SecretList{}, &corev1.ConfigMapList{}, &corev1.ServiceList{},
	}
	var objects []client.Object
	for _, list := range lists {
		if err := c.List(ctx, list, client.InNamespace(noobaa.Namespace)); err != nil {
			return nil, err
		}
		items, err := meta.ExtractList(list)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			objects = append(objects, item.(client.Object))
		}
	}
	// Remember descendant UIDs across polls, including when their parent is gone.
	// Scan again when a new parent is found so list order does not hide its children.
	for {
		foundNewResource := false
		for _, obj := range objects {
			if obj.GetUID() != "" && !noobaaResourceUIDs[obj.GetUID()] && belongsToSystem(obj, noobaa, noobaaResourceUIDs) {
				noobaaResourceUIDs[obj.GetUID()] = true
				foundNewResource = true
			}
		}
		if !foundNewResource {
			break
		}
	}
	var remainingResources []string
	for _, obj := range objects {
		if belongsToSystem(obj, noobaa, noobaaResourceUIDs) {
			remainingResources = append(remainingResources, fmt.Sprintf("%T/%s", obj, obj.GetName()))
		}
	}
	sort.Strings(remainingResources)
	return remainingResources, nil
}

// belongsToSystem identifies NooBaa and CNPG resources by their UIDs, owner references, or labels.
func belongsToSystem(obj client.Object, noobaa *nbv1.NooBaa, noobaaResourceUIDs map[types.UID]bool) bool {
	if obj.GetUID() != "" && noobaaResourceUIDs[obj.GetUID()] {
		return true
	}
	for _, owner := range obj.GetOwnerReferences() {
		if owner.UID != "" && noobaaResourceUIDs[owner.UID] {
			return true
		}
	}
	labels := obj.GetLabels()
	if labels["cnpg.io/cluster"] == noobaa.Name+"-db-pg-cluster" {
		return true
	}
	for _, label := range []string{"noobaa-core", "noobaa-s3", "noobaa-bg-workers", "noobaa-bg-executors"} {
		if labels[label] == noobaa.Name {
			return true
		}
	}
	return false
}
