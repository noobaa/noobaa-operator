package tenantpolicy

import (
	"context"

	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	"github.com/noobaa/noobaa-operator/v5/pkg/options"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// emulateServerSideApply makes the fake client create or replace the object for apply patches,
// because the fake client of this controller-runtime version does not support server-side apply.
func emulateServerSideApply(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if patch.Type() != types.ApplyPatchType {
		return c.Patch(ctx, obj, patch, opts...)
	}
	current := obj.DeepCopyObject().(client.Object)
	err := c.Get(ctx, client.ObjectKeyFromObject(obj), current)
	if errors.IsNotFound(err) {
		return c.Create(ctx, obj)
	}
	if err != nil {
		return err
	}
	obj.SetResourceVersion(current.GetResourceVersion())
	return c.Update(ctx, obj)
}

var _ = Describe("Tenant admission policy reconciler", func() {
	var (
		ctx  context.Context
		kube client.Client
		nb   *nbv1.NooBaa
	)

	newReconciler := func(supported bool) *Reconciler {
		r := NewReconciler(
			reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testNS, Name: "noobaa"}},
			kube, kube)
		r.VAPSupported = func() (bool, error) { return supported, nil }
		return r
	}

	getVAP := func(name string) (*admissionv1.ValidatingAdmissionPolicy, error) {
		vap := &admissionv1.ValidatingAdmissionPolicy{}
		return vap, kube.Get(ctx, client.ObjectKey{Name: name}, vap)
	}

	policyNames := []string{
		BucketClassPolicyName, ObjectBucketClaimPolicyName,
	}

	BeforeEach(func() {
		ctx = context.Background()
		options.Namespace = testNS
		nb = &nbv1.NooBaa{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "noobaa", UID: "uid"}}
		defaultBC := bucketClass(testNS, "noobaa-default-bucket-class", placement)
		nsBC := bucketClass(testNS, "ns-bc", nbv1.BucketClassSpec{NamespacePolicy: &nbv1.NamespacePolicy{}})
		tenantBC := bucketClass("tenant-a", "noobaa-default-bucket-class", placement)
		tenantBC.Labels = map[string]string{"noobaa-operator": testNS}
		defaultSC := storageClass("openshift-storage.noobaa.io", testProvisioner, map[string]string{"bucketclass": "noobaa-default-bucket-class"})
		kube = fake.NewClientBuilder().WithScheme(scheme.Scheme).
			WithObjects(nb, &defaultBC, &nsBC, &tenantBC, &defaultSC).
			WithInterceptorFuncs(interceptor.Funcs{Patch: emulateServerSideApply}).Build()
	})

	It("creates the allow-list, the policies and the bindings", func() {
		res, err := newReconciler(true).Reconcile(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(ResyncPeriod))

		allowlist := &corev1.ConfigMap{}
		Expect(kube.Get(ctx, client.ObjectKey{Namespace: testNS, Name: AllowlistConfigMapName}, allowlist)).To(Succeed())

		for _, name := range policyNames {
			vap, err := getVAP(name)
			Expect(err).NotTo(HaveOccurred())
			Expect(vap.Labels).To(HaveKeyWithValue(ManagedLabel, "true"))
			Expect(vap.Annotations).To(HaveKey(hashAnnotation))
			binding := &admissionv1.ValidatingAdmissionPolicyBinding{}
			Expect(kube.Get(ctx, client.ObjectKey{Name: name + "-binding"}, binding)).To(Succeed())
			Expect(binding.Spec.ParamRef.Namespace).To(Equal(testNS))
		}

		obcVAP, _ := getVAP(ObjectBucketClaimPolicyName)
		Expect(obcVAP.Spec.Variables[0].Expression).To(Equal("{'noobaa-default-bucket-class': true}"))
		Expect(obcVAP.Spec.Variables[1].Expression).To(Equal("{'tenant-a/noobaa-default-bucket-class': true}"))
	})

	It("does not update unchanged objects", func() {
		_, err := newReconciler(true).Reconcile(ctx)
		Expect(err).NotTo(HaveOccurred())
		before, _ := getVAP(ObjectBucketClaimPolicyName)

		_, err = newReconciler(true).Reconcile(ctx)
		Expect(err).NotTo(HaveOccurred())
		after, _ := getVAP(ObjectBucketClaimPolicyName)
		Expect(after.ResourceVersion).To(Equal(before.ResourceVersion))
	})

	It("updates the policy when a StorageClass changes the classification", func() {
		_, err := newReconciler(true).Reconcile(ctx)
		Expect(err).NotTo(HaveOccurred())
		sc := storageClass("brownfield", testProvisioner, map[string]string{"bucketName": "b"})
		Expect(kube.Create(ctx, &sc)).To(Succeed())

		_, err = newReconciler(true).Reconcile(ctx)
		Expect(err).NotTo(HaveOccurred())
		vap, _ := getVAP(ObjectBucketClaimPolicyName)
		Expect(vap.Spec.Variables[3].Expression).To(Equal("{'brownfield': true}"))
	})

	It("takes over policies applied manually from the KCS", func() {
		manual := &admissionv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: ObjectBucketClaimPolicyName}}
		Expect(kube.Create(ctx, manual)).To(Succeed())

		_, err := newReconciler(true).Reconcile(ctx)
		Expect(err).NotTo(HaveOccurred())
		vap, _ := getVAP(ObjectBucketClaimPolicyName)
		Expect(vap.Labels).To(HaveKeyWithValue(ManagedLabel, "true"))
		Expect(vap.Spec.Validations).To(HaveLen(6))
	})

	It("keeps an existing allow-list untouched", func() {
		existing := RenderAllowlist(testNS)
		existing.Data = map[string]string{"bucketclass.ns-bc": "tenant-b"}
		Expect(kube.Create(ctx, existing)).To(Succeed())

		_, err := newReconciler(true).Reconcile(ctx)
		Expect(err).NotTo(HaveOccurred())
		allowlist := &corev1.ConfigMap{}
		Expect(kube.Get(ctx, client.ObjectKey{Namespace: testNS, Name: AllowlistConfigMapName}, allowlist)).To(Succeed())
		Expect(allowlist.Data).To(Equal(map[string]string{"bucketclass.ns-bc": "tenant-b"}))
	})

	It("removes only managed objects when disabled by annotation", func() {
		_, err := newReconciler(true).Reconcile(ctx)
		Expect(err).NotTo(HaveOccurred())
		unmanaged := &admissionv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: "other-binding"}}
		Expect(kube.Create(ctx, unmanaged)).To(Succeed())

		Expect(kube.Get(ctx, client.ObjectKeyFromObject(nb), nb)).To(Succeed())
		nb.Annotations = map[string]string{nbv1.DisableTenantAdmissionPolicy: "true"}
		Expect(kube.Update(ctx, nb)).To(Succeed())

		_, err = newReconciler(true).Reconcile(ctx)
		Expect(err).NotTo(HaveOccurred())
		for _, name := range policyNames {
			_, err := getVAP(name)
			Expect(errors.IsNotFound(err)).To(BeTrue())
			binding := &admissionv1.ValidatingAdmissionPolicyBinding{}
			Expect(errors.IsNotFound(kube.Get(ctx, client.ObjectKey{Name: name + "-binding"}, binding))).To(BeTrue())
		}
		Expect(kube.Get(ctx, client.ObjectKeyFromObject(unmanaged), unmanaged)).To(Succeed())
	})

	It("removes the policies when the NooBaa CR is gone", func() {
		_, err := newReconciler(true).Reconcile(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(kube.Delete(ctx, nb)).To(Succeed())

		res, err := newReconciler(true).Reconcile(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeZero())
		for _, name := range policyNames {
			_, err := getVAP(name)
			Expect(errors.IsNotFound(err)).To(BeTrue())
		}
	})

	It("does not take over or delete objects managed by another NooBaa system", func() {
		other := &admissionv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{
			Name:        BucketClassPolicyName,
			Labels:      map[string]string{ManagedLabel: "true"},
			Annotations: map[string]string{ownerAnnotation: "other-ns", hashAnnotation: "x"},
		}}
		Expect(kube.Create(ctx, other)).To(Succeed())

		_, err := newReconciler(true).Reconcile(ctx)
		Expect(err).NotTo(HaveOccurred())
		vap, _ := getVAP(BucketClassPolicyName)
		Expect(vap.Annotations).To(HaveKeyWithValue(ownerAnnotation, "other-ns"))
		Expect(vap.Spec.Validations).To(BeEmpty())
		obcVAP, _ := getVAP(ObjectBucketClaimPolicyName)
		Expect(obcVAP.Annotations).To(HaveKeyWithValue(ownerAnnotation, testNS))

		Expect(kube.Delete(ctx, nb)).To(Succeed())
		_, err = newReconciler(true).Reconcile(ctx)
		Expect(err).NotTo(HaveOccurred())
		_, err = getVAP(BucketClassPolicyName)
		Expect(err).NotTo(HaveOccurred())
		_, err = getVAP(ObjectBucketClaimPolicyName)
		Expect(errors.IsNotFound(err)).To(BeTrue())
	})

	It("skips clusters without ValidatingAdmissionPolicy support", func() {
		res, err := newReconciler(false).Reconcile(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(ResyncPeriod))
		_, err = getVAP(BucketClassPolicyName)
		Expect(errors.IsNotFound(err)).To(BeTrue())
		allowlist := &corev1.ConfigMap{}
		Expect(errors.IsNotFound(kube.Get(ctx, client.ObjectKey{Namespace: testNS, Name: AllowlistConfigMapName}, allowlist))).To(BeTrue())
	})

	It("ignores StorageClasses of other provisioners", func() {
		sc := storageClass("rgw", "openshift-storage.ceph.rook.io/bucket", map[string]string{"bucketName": "b"})
		Expect(kube.Create(ctx, &sc)).To(Succeed())

		_, err := newReconciler(true).Reconcile(ctx)
		Expect(err).NotTo(HaveOccurred())
		vap, _ := getVAP(ObjectBucketClaimPolicyName)
		Expect(vap.Spec.Variables[3].Expression).To(Equal("{}"))
	})

})
