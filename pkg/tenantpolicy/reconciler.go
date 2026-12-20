package tenantpolicy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sync"
	"time"

	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	"github.com/noobaa/noobaa-operator/v5/pkg/options"
	"github.com/noobaa/noobaa-operator/v5/pkg/util"
	"github.com/sirupsen/logrus"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// DisableEnv removes the policies when set to "true" on the operator deployment
	DisableEnv = "NOOBAA_DISABLE_TENANT_ADMISSION_POLICY"

	// ResyncPeriod is how often the policies are recomputed without events
	ResyncPeriod = 5 * time.Minute

	hashAnnotation  = "noobaa.io/tenant-admission-policy-hash"
	ownerAnnotation = "noobaa.io/tenant-admission-policy-namespace"

	// fieldOwner is the server-side apply field manager of the policies
	fieldOwner = "noobaa-operator"
)

var (
	vapSupportedMu sync.Mutex
	vapSupported   bool
)

// VAPSupported returns true when the cluster serves admissionregistration.k8s.io/v1
// ValidatingAdmissionPolicies (Kubernetes 1.30+, OpenShift 4.17+)
func VAPSupported() (bool, error) {
	vapSupportedMu.Lock()
	defer vapSupportedMu.Unlock()
	if vapSupported {
		return true, nil
	}
	dc, err := discovery.NewDiscoveryClientForConfig(util.KubeConfig())
	if err != nil {
		return false, err
	}
	res, err := dc.ServerResourcesForGroupVersion(admissionv1.SchemeGroupVersion.String())
	if err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	for _, r := range res.APIResources {
		if r.Name == "validatingadmissionpolicies" {
			vapSupported = true
			return true, nil
		}
	}
	return false, nil
}

// Reconciler deploys the tenant admission policies for the NooBaa system
type Reconciler struct {
	Request   reconcile.Request
	Client    client.Client
	APIReader client.Reader
	Logger    *logrus.Entry

	// VAPSupported is replaceable for tests
	VAPSupported func() (bool, error)
}

// NewReconciler initializes a reconciler
func NewReconciler(
	req reconcile.Request,
	c client.Client,
	apiReader client.Reader,
) *Reconciler {
	return &Reconciler{
		Request:   req,
		Client:    c,
		APIReader: apiReader,
		Logger:    logrus.WithField("tenantpolicy", req.Namespace+"/"+req.Name),

		VAPSupported: VAPSupported,
	}
}

// Reconcile installs, updates or removes the policies
func (r *Reconciler) Reconcile(ctx context.Context) (reconcile.Result, error) {
	nb := &nbv1.NooBaa{}
	err := r.APIReader.Get(ctx, r.Request.NamespacedName, nb)
	if errors.IsNotFound(err) {
		return reconcile.Result{}, r.removePolicies(ctx)
	}
	if err != nil {
		return reconcile.Result{}, err
	}
	if nb.DeletionTimestamp != nil {
		return reconcile.Result{}, r.removePolicies(ctx)
	}

	if nb.Annotations[nbv1.DisableTenantAdmissionPolicy] == "true" || os.Getenv(DisableEnv) == "true" {
		return reconcile.Result{RequeueAfter: ResyncPeriod}, r.removePolicies(ctx)
	}

	supported, err := r.VAPSupported()
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to discover ValidatingAdmissionPolicy support: %w", err)
	}
	if !supported {
		r.Logger.Warnf("This cluster does not serve admissionregistration.k8s.io/v1 ValidatingAdmissionPolicy " +
			"(requires Kubernetes 1.30 / OpenShift 4.17), the CVE-2026-133354 tenant admission policy is not applied")
		return reconcile.Result{RequeueAfter: ResyncPeriod}, nil
	}

	if err := r.ensureAllowlist(ctx); err != nil {
		return reconcile.Result{}, err
	}

	bucketClasses := &nbv1.BucketClassList{}
	if err := r.APIReader.List(ctx, bucketClasses); err != nil {
		return reconcile.Result{}, err
	}
	storageClasses := &storagev1.StorageClassList{}
	if err := r.APIReader.List(ctx, storageClasses); err != nil {
		return reconcile.Result{}, err
	}
	in := ComputeInputs(nb.Namespace, options.ObjectBucketProvisionerName(), bucketClasses.Items, storageClasses.Items)

	obcPolicy, err := RenderObjectBucketClaimPolicy(in)
	if err != nil {
		return reconcile.Result{}, err
	}
	bcPolicy, err := RenderBucketClassPolicy(nb.Namespace)
	if err != nil {
		return reconcile.Result{}, err
	}
	objects := []client.Object{bcPolicy, obcPolicy}
	for _, b := range RenderBindings(nb.Namespace) {
		objects = append(objects, b)
	}
	for _, obj := range objects {
		owner, err := r.apply(ctx, obj)
		if err != nil {
			r.Logger.Errorf("Failed to apply %T %s: %v", obj, obj.GetName(), err)
			return reconcile.Result{}, err
		}
		if owner != "" {
			r.Logger.Warnf("Skipping %T %s, it is managed by the NooBaa system in namespace %s", obj, obj.GetName(), owner)
		}
	}
	return reconcile.Result{RequeueAfter: ResyncPeriod}, nil
}

// ensureAllowlist creates the allow-list ConfigMap when missing, and never updates it
func (r *Reconciler) ensureAllowlist(ctx context.Context) error {
	cm := RenderAllowlist(r.Request.Namespace)
	err := r.Client.Get(ctx, client.ObjectKeyFromObject(cm), &corev1.ConfigMap{})
	if err == nil || !errors.IsNotFound(err) {
		return err
	}
	err = r.Client.Create(ctx, cm)
	if err == nil {
		r.Logger.Infof("Created ConfigMap %s/%s", cm.Namespace, cm.Name)
		return nil
	}
	if errors.IsAlreadyExists(err) {
		return nil
	}
	return err
}

// apply creates or replaces the object when its rendered content changed.
// It returns the owner namespace, without changing the object, when another NooBaa system manages it.
func (r *Reconciler) apply(ctx context.Context, desired client.Object) (string, error) {
	content, err := json.Marshal(desired)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(content)
	hash := hex.EncodeToString(sum[:])
	desired.SetAnnotations(map[string]string{hashAnnotation: hash, ownerAnnotation: r.Request.Namespace})

	// Read into an empty object, decoding into a copy of desired would merge its annotations
	current := reflect.New(reflect.TypeOf(desired).Elem()).Interface().(client.Object)
	err = r.APIReader.Get(ctx, client.ObjectKeyFromObject(desired), current)
	if errors.IsNotFound(err) {
		r.Logger.Infof("Creating %T %s", desired, desired.GetName())
		return "", r.serverSideApply(ctx, desired)
	}
	if err != nil {
		return "", err
	}
	if owner := r.otherOwner(current); owner != "" {
		return owner, nil
	}
	if current.GetAnnotations()[hashAnnotation] == hash {
		return "", nil
	}
	if current.GetLabels()[ManagedLabel] != "true" {
		r.Logger.Infof("Taking over %T %s that was created outside the operator", desired, desired.GetName())
	} else {
		r.Logger.Infof("Updating %T %s", desired, desired.GetName())
	}
	return "", r.serverSideApply(ctx, desired)
}

// serverSideApply applies the object with server-side apply, so the operator only needs the
// patch verb on the named policy objects. The operator takes over fields set by another manager.
func (r *Reconciler) serverSideApply(ctx context.Context, obj client.Object) error {
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return err
	}
	u := &unstructured.Unstructured{Object: content}
	gvk, err := apiutil.GVKForObject(obj, r.Client.Scheme())
	if err != nil {
		return err
	}
	u.SetGroupVersionKind(gvk)
	// Zero values that the typed object serializes, but that must not be part of the apply
	unstructured.RemoveNestedField(u.Object, "metadata", "creationTimestamp")
	unstructured.RemoveNestedField(u.Object, "status")
	return r.Client.Apply(ctx, client.ApplyConfigurationFromUnstructured(u),
		client.FieldOwner(fieldOwner), client.ForceOwnership)
}

// otherOwner returns the namespace of another NooBaa system that manages the object
func (r *Reconciler) otherOwner(obj client.Object) string {
	if obj.GetLabels()[ManagedLabel] != "true" {
		return ""
	}
	if owner := obj.GetAnnotations()[ownerAnnotation]; owner != "" && owner != r.Request.Namespace {
		return owner
	}
	return ""
}

// removePolicies deletes the bindings and the policies that the operator manages
func (r *Reconciler) removePolicies(ctx context.Context) error {
	if supported, err := r.VAPSupported(); err != nil || !supported {
		return err
	}
	var objects []client.Object
	for _, name := range []string{BucketClassPolicyName, ObjectBucketClaimPolicyName} {
		binding := &admissionv1.ValidatingAdmissionPolicyBinding{}
		binding.Name = name + "-binding"
		objects = append(objects, binding)
	}
	for _, name := range []string{BucketClassPolicyName, ObjectBucketClaimPolicyName} {
		policy := &admissionv1.ValidatingAdmissionPolicy{}
		policy.Name = name
		objects = append(objects, policy)
	}

	for _, obj := range objects {
		err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(obj), obj)
		if errors.IsNotFound(err) || meta.IsNoMatchError(err) {
			continue
		}
		if err != nil {
			return err
		}
		if obj.GetLabels()[ManagedLabel] != "true" || r.otherOwner(obj) != "" {
			continue
		}
		r.Logger.Infof("Deleting %T %s", obj, obj.GetName())
		if err := r.Client.Delete(ctx, obj); err != nil && !errors.IsNotFound(err) {
			return err
		}
	}
	return nil
}
