package tenantpolicy

import (
	"context"

	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	"github.com/noobaa/noobaa-operator/v5/pkg/options"
	"github.com/noobaa/noobaa-operator/v5/pkg/tenantpolicy"
	"github.com/noobaa/noobaa-operator/v5/pkg/util"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// Add creates the tenant admission policy controller and adds it to the namespace scoped Manager.
// Every event maps to a single request for the NooBaa system.
func Add(mgr manager.Manager) error {
	c, err := controller.New("tenantpolicy-controller", mgr, controller.Options{
		MaxConcurrentReconciles: 1,
		Reconciler: reconcile.Func(
			func(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
				return tenantpolicy.NewReconciler(
					req,
					mgr.GetClient(),
					mgr.GetAPIReader(),
				).Reconcile(ctx)
			}),
		SkipNameValidation: &[]bool{true}[0],
	})
	if err != nil {
		return err
	}

	systemRequest := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{
			Namespace: options.Namespace,
			Name:      options.SystemName,
		}}}
	})
	logEventsPredicate := util.LogEventsPredicate{}

	err = c.Watch(source.Kind[client.Object](mgr.GetCache(), &nbv1.NooBaa{}, systemRequest,
		predicate.Or[client.Object](predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}),
		&logEventsPredicate))
	if err != nil {
		return err
	}

	// The namespace scoped cache only sees the BucketClasses in the NooBaa namespace.
	// BucketClasses in other namespaces are picked up by the periodic resync.
	err = c.Watch(source.Kind[client.Object](mgr.GetCache(), &nbv1.BucketClass{}, systemRequest,
		predicate.GenerationChangedPredicate{}, &logEventsPredicate))
	if err != nil {
		return err
	}

	err = c.Watch(source.Kind[client.Object](mgr.GetCache(), &storagev1.StorageClass{}, systemRequest,
		predicate.GenerationChangedPredicate{}, &logEventsPredicate))
	if err != nil {
		return err
	}

	allowlistPredicate := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetName() == tenantpolicy.AllowlistConfigMapName
	})
	return c.Watch(source.Kind[client.Object](mgr.GetCache(), &corev1.ConfigMap{}, systemRequest,
		allowlistPredicate, &logEventsPredicate))
}
