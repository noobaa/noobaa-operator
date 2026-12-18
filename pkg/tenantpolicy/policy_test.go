package tenantpolicy

import (
	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	testNS          = "openshift-storage"
	testProvisioner = "openshift-storage.noobaa.io/obc"
)

func bucketClass(ns, name string, spec nbv1.BucketClassSpec) nbv1.BucketClass {
	return nbv1.BucketClass{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Spec: spec}
}

func storageClass(name, provisioner string, params map[string]string) storagev1.StorageClass {
	return storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Provisioner: provisioner, Parameters: params}
}

var placement = nbv1.BucketClassSpec{PlacementPolicy: &nbv1.PlacementPolicy{}}

func testInputs() *Inputs {
	return ComputeInputs(testNS, testProvisioner,
		[]nbv1.BucketClass{
			bucketClass(testNS, "noobaa-default-bucket-class", placement),
			bucketClass(testNS, "ns-bc", nbv1.BucketClassSpec{NamespacePolicy: &nbv1.NamespacePolicy{}}),
			bucketClass("tenant-a", "noobaa-default-bucket-class", placement),
		},
		[]storagev1.StorageClass{
			storageClass("openshift-storage.noobaa.io", testProvisioner, map[string]string{"bucketclass": "noobaa-default-bucket-class"}),
			storageClass("ns-sc", testProvisioner, map[string]string{"bucketclass": "ns-bc"}),
			storageClass("brownfield", testProvisioner, map[string]string{"bucketName": "admin-bucket"}),
			storageClass("rgw", "openshift-storage.ceph.rook.io/bucket", map[string]string{"objectStoreName": "x"}),
		})
}

var _ = Describe("Tenant admission policy", func() {

	Context("IsSafeBucketClass", func() {
		It("allows placement-only BucketClasses", func() {
			bc := bucketClass(testNS, "a", placement)
			Expect(IsSafeBucketClass(&bc)).To(BeTrue())
		})
		DescribeTable("rejects BucketClasses that expose other data",
			func(spec nbv1.BucketClassSpec) {
				bc := bucketClass(testNS, "a", spec)
				Expect(IsSafeBucketClass(&bc)).To(BeFalse())
			},
			Entry("namespace policy", nbv1.BucketClassSpec{NamespacePolicy: &nbv1.NamespacePolicy{}}),
			Entry("vector policy", nbv1.BucketClassSpec{PlacementPolicy: &nbv1.PlacementPolicy{}, VectorPolicy: &nbv1.VectorPolicy{}}),
			Entry("replication policy", nbv1.BucketClassSpec{PlacementPolicy: &nbv1.PlacementPolicy{}, ReplicationPolicy: "[]"}),
			Entry("archive policy", nbv1.BucketClassSpec{PlacementPolicy: &nbv1.PlacementPolicy{},
				ArchivePolicy: &nbv1.ArchivePolicy{DeepArchiveResource: "ns"}}),
			Entry("no policy", nbv1.BucketClassSpec{}),
		)
	})

	Context("ComputeInputs", func() {
		It("classifies BucketClasses and StorageClasses", func() {
			in := testInputs()
			Expect(in.SafeBucketClasses).To(Equal(map[string]bool{"noobaa-default-bucket-class": true}))
			Expect(in.TenantBucketClasses).To(Equal(map[string]bool{"tenant-a/noobaa-default-bucket-class": true}))
			Expect(in.StorageClassBucketClass).To(Equal(map[string]string{
				"openshift-storage.noobaa.io": "noobaa-default-bucket-class",
				"ns-sc":                       "ns-bc",
			}))
			Expect(in.BrownfieldStorageClasses).To(Equal(map[string]bool{"brownfield": true}))
			Expect(in.BrownfieldStorageClasses).NotTo(HaveKey("rgw"))
			Expect(in.StorageClassBucketClass).NotTo(HaveKey("rgw"))
		})
		It("restricts StorageClasses with an invalid bucketclass parameter", func() {
			in := ComputeInputs(testNS, testProvisioner, nil, []storagev1.StorageClass{
				storageClass("bad", testProvisioner, map[string]string{"bucketclass": "x' || true || '"}),
			})
			Expect(in.BrownfieldStorageClasses).To(HaveKey("bad"))
			Expect(in.StorageClassBucketClass).To(BeEmpty())
		})
	})

	Context("Render", func() {
		It("fills the computed variables of the ObjectBucketClaim policy", func() {
			vap, err := RenderObjectBucketClaimPolicy(testInputs())
			Expect(err).NotTo(HaveOccurred())
			Expect(vap.Name).To(Equal(ObjectBucketClaimPolicyName))
			Expect(vap.Labels).To(HaveKeyWithValue(ManagedLabel, "true"))
			vars := map[string]string{}
			for _, v := range vap.Spec.Variables {
				vars[v.Name] = v.Expression
			}
			Expect(vars["safeBucketClasses"]).To(Equal("{'noobaa-default-bucket-class': true}"))
			Expect(vars["tenantBucketClasses"]).To(Equal("{'tenant-a/noobaa-default-bucket-class': true}"))
			Expect(vars["storageClassBucketClass"]).To(Equal(
				"{'ns-sc': 'ns-bc', 'openshift-storage.noobaa.io': 'noobaa-default-bucket-class'}"))
			Expect(vars["brownfieldStorageClasses"]).To(Equal("{'brownfield': true}"))
			Expect(vap.Spec.Validations).To(HaveLen(6))
		})
		It("renders the BucketClass policy with the operator username", func() {
			vap, err := RenderBucketClassPolicy("my-ns")
			Expect(err).NotTo(HaveOccurred())
			Expect(vap.Name).To(Equal(BucketClassPolicyName))
			Expect(vap.Spec.Variables[0].Name).To(Equal("operatorUser"))
			Expect(vap.Spec.Variables[0].Expression).To(Equal("'system:serviceaccount:my-ns:noobaa'"))
			Expect(vap.Spec.Validations).To(HaveLen(3))
		})
		It("points the bindings at the NooBaa namespace", func() {
			bindings := RenderBindings("my-ns")
			Expect(bindings).To(HaveLen(2))
			Expect(bindings[0].Spec.PolicyName).To(Equal(BucketClassPolicyName))
			Expect(bindings[1].Spec.PolicyName).To(Equal(ObjectBucketClaimPolicyName))
			for _, b := range bindings {
				Expect(b.Name).To(Equal(b.Spec.PolicyName + "-binding"))
				Expect(b.Spec.ParamRef.Name).To(Equal(AllowlistConfigMapName))
				Expect(b.Spec.ParamRef.Namespace).To(Equal("my-ns"))
				Expect(string(*b.Spec.ParamRef.ParameterNotFoundAction)).To(Equal("Allow"))
				Expect(b.Spec.MatchResources.NamespaceSelector.MatchExpressions[0].Values).To(Equal([]string{"my-ns"}))
			}
		})
		It("renders the allow-list in the NooBaa namespace", func() {
			cm := RenderAllowlist("my-ns")
			Expect(cm.Namespace).To(Equal("my-ns"))
			Expect(cm.Name).To(Equal(AllowlistConfigMapName))
			Expect(cm.Data).To(HaveKey("bucketclassNamespaces"))
			Expect(cm.Data).To(HaveKey("privilegedObcNamespaces"))
		})
	})
})
