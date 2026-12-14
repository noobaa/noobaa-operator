package obc

import (
	"context"
	"errors"

	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	"github.com/noobaa/noobaa-operator/v5/pkg/nb"
	"github.com/noobaa/noobaa-operator/v5/pkg/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sirupsen/logrus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type bucketClassGetClient struct {
	client.Client
	get func(client.ObjectKey) error
}

func (c bucketClassGetClient) Get(_ context.Context, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	return c.get(key)
}

var _ = Describe("OBC referenced BucketClass", func() {
	Context("When a bucketclass exists in the same namespace that of OBC", func() {
		It("should return the BucketClass wth namespace to be the same as that of OBC", func() {
			obcNS := "obc-ns"
			systemNS := "test"

			obc := &nbv1.ObjectBucketClaim{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: obcNS,
				},
				Spec: nbv1.ObjectBucketClaimSpec{
					AdditionalConfig: map[string]string{
						"bucketclass": "bc1",
					},
				},
			}

			ns, ok := getBucketClass(
				obc,
				nil,
				systemNS,
				func(o client.Object) bool {
					return o.GetNamespace() == obcNS
				},
			)

			Expect(ok).To(BeTrue())
			Expect(ns.GetNamespace()).To(Equal(obcNS))
		})
	})

	Context("When a bucketclass exists in the system namespace", func() {
		It("should return the BucketClass's namespace to be the same as that of system", func() {
			obcNS := "obc-ns"
			systemNS := "test"

			obc := &nbv1.ObjectBucketClaim{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: obcNS,
				},
				Spec: nbv1.ObjectBucketClaimSpec{
					AdditionalConfig: map[string]string{
						"bucketclass": "bc1",
					},
				},
			}

			bc, ok := getBucketClass(
				obc,
				nil,
				systemNS,
				func(o client.Object) bool {
					return o.GetNamespace() == systemNS
				},
			)

			Expect(ok).To(BeTrue())
			Expect(bc.GetNamespace()).To(Equal(systemNS))
		})
	})

	Context("When a bucketclass exists in the system namespace as well as OBC namespace", func() {
		It("should return the BucketClass's namespace to be the same as that of OBC", func() {
			obcNS := "obc-ns"
			systemNS := "test"

			obc := &nbv1.ObjectBucketClaim{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: obcNS,
				},
				Spec: nbv1.ObjectBucketClaimSpec{
					AdditionalConfig: map[string]string{
						"bucketclass": "bc1",
					},
				},
			}

			bc, ok := getBucketClass(
				obc,
				nil,
				systemNS,
				func(o client.Object) bool {
					return o.GetNamespace() == systemNS || o.GetNamespace() == obcNS
				},
			)

			Expect(ok).To(BeTrue())
			Expect(bc.GetNamespace()).To(Equal(obcNS))
		})
	})

	Context("When a bucketclass does not exists in system namespace or OBC namespace", func() {
		It("should return the BucketClass's namespace to be the same as that of system namespace with \"ok\" set to false", func() {
			obcNS := "obc-ns"
			systemNS := "test"

			obc := &nbv1.ObjectBucketClaim{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: obcNS,
				},
				Spec: nbv1.ObjectBucketClaimSpec{
					AdditionalConfig: map[string]string{
						"bucketclass": "bc1",
					},
				},
			}

			bc, ok := getBucketClass(
				obc,
				nil,
				systemNS,
				func(o client.Object) bool {
					return false
				},
			)

			Expect(ok).To(BeFalse())
			Expect(bc.GetNamespace()).To(Equal(systemNS))
		})
	})

	Context("When a bucketclass is not specified in the OBC", func() {
		It("should return empty string for namespace and \"exists\" set to false", func() {
			obcNS := "obc-ns"
			systemNS := "test"

			obc := &nbv1.ObjectBucketClaim{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: obcNS,
				},
				Spec: nbv1.ObjectBucketClaimSpec{
					AdditionalConfig: map[string]string{
						"bucketclass": "",
					},
				},
			}

			bc, ok := getBucketClass(
				obc,
				nil,
				systemNS,
				func(o client.Object) bool {
					return false
				},
			)

			Expect(ok).To(BeFalse())
			Expect(bc.GetNamespace()).To(Equal(""))
		})
	})
})

var _ = Describe("getBucketClassByName", func() {
	Context("When a bucketclass exists in the same namespace that of OBC", func() {
		It("should return the BucketClass with namespace to be the same as that of OBC", func() {
			obcNS := "obc-ns"
			systemNS := "test"

			bc, ok := getBucketClassByName(
				"bc1",
				obcNS,
				systemNS,
				func(o client.Object) bool {
					return o.GetNamespace() == obcNS
				},
			)

			Expect(ok).To(BeTrue())
			Expect(bc.GetNamespace()).To(Equal(obcNS))
		})
	})

	Context("When a bucketclass exists in the system namespace", func() {
		It("should return the BucketClass's namespace to be the same as that of system", func() {
			obcNS := "obc-ns"
			systemNS := "test"

			bc, ok := getBucketClassByName(
				"bc1",
				obcNS,
				systemNS,
				func(o client.Object) bool {
					return o.GetNamespace() == systemNS
				},
			)

			Expect(ok).To(BeTrue())
			Expect(bc.GetNamespace()).To(Equal(systemNS))
		})
	})

	Context("When a bucketclass exists in the system namespace as well as OBC namespace", func() {
		It("should return the BucketClass's namespace to be the same as that of OBC", func() {
			obcNS := "obc-ns"
			systemNS := "test"

			bc, ok := getBucketClassByName(
				"bc1",
				obcNS,
				systemNS,
				func(o client.Object) bool {
					return o.GetNamespace() == systemNS || o.GetNamespace() == obcNS
				},
			)

			Expect(ok).To(BeTrue())
			Expect(bc.GetNamespace()).To(Equal(obcNS))
		})
	})

	Context("When a bucketclass does not exists in system namespace or OBC namespace", func() {
		It("should return the BucketClass's namespace to be the same as that of system namespace with \"ok\" set to false", func() {
			obcNS := "obc-ns"
			systemNS := "test"

			bc, ok := getBucketClassByName(
				"bc1",
				obcNS,
				systemNS,
				func(o client.Object) bool {
					return false
				},
			)

			Expect(ok).To(BeFalse())
			Expect(bc.GetNamespace()).To(Equal(systemNS))
		})
	})

	Context("When a bucketclass name is empty", func() {
		It("should return empty string for namespace and \"exists\" set to false", func() {
			obcNS := "obc-ns"
			systemNS := "test"

			bc, ok := getBucketClassByName(
				"",
				obcNS,
				systemNS,
				func(o client.Object) bool {
					return false
				},
			)

			Expect(ok).To(BeFalse())
			Expect(bc.GetNamespace()).To(Equal(""))
		})
	})
})

var _ = Describe("getExternalDNSDetails", func() {
	noobaaWithExternalDNS := func(s3URLs, vectorsURLs []string) *nbv1.NooBaa {
		return &nbv1.NooBaa{
			Status: nbv1.NooBaaStatus{
				Services: &nbv1.ServicesStatus{
					ServiceS3:      nbv1.ServiceStatus{ExternalDNS: s3URLs},
					ServiceVectors: nbv1.ServiceStatus{ExternalDNS: vectorsURLs},
				},
			},
		}
	}

	It("returns host and port from the first S3 ExternalDNS entry", func() {
		host, port, err := getExternalDNSDetails(
			noobaaWithExternalDNS([]string{"https://s3.route.example.com:443"}, nil),
			externalDNSServiceS3,
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(host).To(Equal("s3.route.example.com"))
		Expect(port).To(Equal(443))
	})

	It("returns host and port from the first Vectors ExternalDNS entry", func() {
		host, port, err := getExternalDNSDetails(
			noobaaWithExternalDNS(nil, []string{"https://vectors.apps.example.com:8443"}),
			externalDNSServiceVectors,
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(host).To(Equal("vectors.apps.example.com"))
		Expect(port).To(Equal(8443))
	})

	It("uses the first URL when S3 ExternalDNS lists multiple entries", func() {
		host, port, err := getExternalDNSDetails(
			noobaaWithExternalDNS([]string{"https://first.route.test:443", "https://second.route.test:443"}, nil),
			externalDNSServiceS3,
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(host).To(Equal("first.route.test"))
		Expect(port).To(Equal(443))
	})

	It("returns an error when the selected service has no ExternalDNS", func() {
		_, _, err := getExternalDNSDetails(
			noobaaWithExternalDNS(nil, []string{"https://vectors-only:443"}),
			externalDNSServiceS3,
		)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("no external"))
		Expect(err.Error()).To(ContainSubstring("s3"))
	})

	It("returns an error for an unknown externalDNSService value", func() {
		_, _, err := getExternalDNSDetails(
			noobaaWithExternalDNS([]string{"https://x:443"}, nil),
			externalDNSService("other"),
		)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("unknown external DNS service"))
	})

	It("returns a parse error when the primary URL is invalid", func() {
		_, _, err := getExternalDNSDetails(
			noobaaWithExternalDNS([]string{"not-a-valid-request-uri"}, nil),
			externalDNSServiceS3,
		)
		Expect(err).To(HaveOccurred())
	})

	It("returns an error when the URL omits a numeric port", func() {
		_, _, err := getExternalDNSDetails(
			noobaaWithExternalDNS([]string{"https://s3.example.com"}, nil),
			externalDNSServiceS3,
		)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("failed to parse external DNS"))
	})

	It("getExternalDNSDetails returns an error when NooBaa Status.Services is nil", func() {
		for _, nb := range []*nbv1.NooBaa{
			{},
			{Status: nbv1.NooBaaStatus{Services: nil}},
		} {
			_, _, err := getExternalDNSDetails(nb, externalDNSServiceS3)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("no services found"))
		}
	})
})

var _ = Describe("GetQuotaConfig", func() {
	It("uses the minimum maxObjects when BucketClass and OBC both specify a limit", func() {
		bcSpec := &nbv1.BucketClassSpec{
			Quota: &nbv1.Quota{
				MaxObjects: "1000",
			},
		}
		obConfig := map[string]string{
			"maxObjects": "2000",
		}
		log := logrus.NewEntry(logrus.New())

		quota, err := GetQuotaConfig("test-bucket", bcSpec, obConfig, log)

		Expect(err).NotTo(HaveOccurred())
		Expect(quota.Quantity).NotTo(BeNil())
		Expect(quota.Quantity.Value).To(Equal(1000))
		Expect(quota.Mode).To(BeEmpty())
	})

	It("sets mode strict when the OBC mode is strict and a limit is set", func() {
		bcSpec := &nbv1.BucketClassSpec{}
		obConfig := map[string]string{
			"maxObjects": "1000",
			"mode":       nb.QuotaModeStrict,
		}
		log := logrus.NewEntry(logrus.New())

		quota, err := GetQuotaConfig("test-bucket", bcSpec, obConfig, log)

		Expect(err).NotTo(HaveOccurred())
		Expect(quota.Mode).To(Equal(nb.QuotaModeStrict))
		Expect(quota.Quantity.Value).To(Equal(1000))
	})

	It("sets mode strict when the BucketClass mode is strict", func() {
		bcSpec := &nbv1.BucketClassSpec{
			Quota: &nbv1.Quota{
				MaxSize: "1Gi",
				Mode:    nb.QuotaModeStrict,
			},
		}
		log := logrus.NewEntry(logrus.New())

		quota, err := GetQuotaConfig("test-bucket", bcSpec, nil, log)

		Expect(err).NotTo(HaveOccurred())
		Expect(quota.Mode).To(Equal(nb.QuotaModeStrict))
		Expect(quota.Size).NotTo(BeNil())
	})

	It("keeps BucketClass strict mode when the OBC does not set a mode", func() {
		bcSpec := &nbv1.BucketClassSpec{
			Quota: &nbv1.Quota{
				MaxObjects: "10",
				Mode:       nb.QuotaModeStrict,
			},
		}
		log := logrus.NewEntry(logrus.New())

		quota, err := GetQuotaConfig("test-bucket", bcSpec, map[string]string{}, log)

		Expect(err).NotTo(HaveOccurred())
		Expect(quota.Mode).To(Equal(nb.QuotaModeStrict))
	})

	It("clears BucketClass strict mode when the OBC mode is async", func() {
		bcSpec := &nbv1.BucketClassSpec{
			Quota: &nbv1.Quota{
				MaxObjects: "10",
				Mode:       nb.QuotaModeStrict,
			},
		}
		obConfig := map[string]string{
			"mode": nb.QuotaModeAsync,
		}
		log := logrus.NewEntry(logrus.New())

		quota, err := GetQuotaConfig("test-bucket", bcSpec, obConfig, log)

		Expect(err).NotTo(HaveOccurred())
		Expect(quota.Mode).To(Equal(nb.QuotaModeAsync))
	})

	It("returns an error when strict quota is set without a positive limit", func() {
		bcSpec := &nbv1.BucketClassSpec{}
		obConfig := map[string]string{
			"mode": nb.QuotaModeStrict,
		}
		log := logrus.NewEntry(logrus.New())

		quota, err := GetQuotaConfig("test-bucket", bcSpec, obConfig, log)

		Expect(quota).To(BeNil())
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("strict quota requires maxSize and/or maxObjects"))
	})
})

var _ = Describe("quotaModeForOBC", func() {
	It("stores async when a limit is set and the class is not strict", func() {
		bucketClass := &nbv1.BucketClass{
			Spec: nbv1.BucketClassSpec{Quota: &nbv1.Quota{MaxSize: "2Gi"}},
		}
		Expect(quotaModeForOBC("", "1Gi", "", bucketClass)).To(Equal(nb.QuotaModeAsync))
	})

	It("stores async when a limit is set and there is no bucket class", func() {
		Expect(quotaModeForOBC("", "", "10", nil)).To(Equal(nb.QuotaModeAsync))
	})

	It("leaves mode unset when a strict class owns the quota", func() {
		bucketClass := &nbv1.BucketClass{
			Spec: nbv1.BucketClassSpec{Quota: &nbv1.Quota{Mode: nb.QuotaModeStrict, MaxObjects: "5"}},
		}
		Expect(quotaModeForOBC("", "1Gi", "", bucketClass)).To(BeEmpty())
	})

	It("leaves mode unset when the class is strict and the OBC supplies the limit", func() {
		bucketClass := &nbv1.BucketClass{
			Spec: nbv1.BucketClassSpec{Quota: &nbv1.Quota{Mode: nb.QuotaModeStrict}},
		}
		Expect(quotaModeForOBC("", "1Gi", "", bucketClass)).To(BeEmpty())
	})

	It("uses a strict class in the claim namespace ahead of the system namespace", func() {
		bucketClass, exists := getBucketClassByName("X", "app", "noobaa", func(o client.Object) bool {
			if o.GetName() != "X" || o.GetNamespace() != "app" {
				return false
			}
			o.(*nbv1.BucketClass).Spec.Quota = &nbv1.Quota{Mode: nb.QuotaModeStrict, MaxObjects: "5"}
			return true
		})
		Expect(exists).To(BeTrue())
		Expect(bucketClass.Namespace).To(Equal("app"))
		Expect(quotaModeForOBC("", "10", "", bucketClass)).To(BeEmpty())
	})

	It("leaves mode unset for a StorageClass class that is strict", func() {
		bucketClass, exists := getBucketClassByName("strict-bc", "app", "noobaa", func(o client.Object) bool {
			if o.GetName() != "strict-bc" || o.GetNamespace() != "noobaa" {
				return false
			}
			o.(*nbv1.BucketClass).Spec.Quota = &nbv1.Quota{Mode: nb.QuotaModeStrict, MaxObjects: "5"}
			return true
		})
		Expect(exists).To(BeTrue())
		Expect(quotaModeForOBC("", "1Gi", "", bucketClass)).To(BeEmpty())
	})

	It("keeps an explicit strict mode", func() {
		Expect(quotaModeForOBC(nb.QuotaModeStrict, "1Gi", "", nil)).To(Equal(nb.QuotaModeStrict))
	})

	It("leaves mode unset when no quota limit is set", func() {
		Expect(quotaModeForOBC("", "", "", nil)).To(BeEmpty())
	})
})

var _ = Describe("bucketClassExists", func() {
	bucketClassResource := schema.GroupResource{Group: "noobaa.io", Resource: "bucketclasses"}

	It("tries the system namespace when the class is missing from the application namespace", func() {
		var calls []string
		prev := util.SetKubeClientForTest(bucketClassGetClient{get: func(key client.ObjectKey) error {
			calls = append(calls, key.Namespace)
			if key.Namespace == "noobaa" {
				return nil
			}
			return apierrors.NewNotFound(bucketClassResource, key.Name)
		}})
		defer util.SetKubeClientForTest(prev)

		bucketClass, exists := getBucketClassByName("bc", "app", "noobaa", bucketClassExists)
		Expect(exists).To(BeTrue())
		Expect(bucketClass.Namespace).To(Equal("noobaa"))
		Expect(calls).To(Equal([]string{"app", "noobaa"}))
	})

	It("stops when the application namespace read is forbidden", func() {
		calls := 0
		prev := util.SetKubeClientForTest(bucketClassGetClient{get: func(key client.ObjectKey) error {
			calls++
			return apierrors.NewForbidden(bucketClassResource, key.Name, errors.New("denied"))
		}})
		defer util.SetKubeClientForTest(prev)

		logger := util.Logger().Logger
		prevExit := logger.ExitFunc
		logger.ExitFunc = func(int) { panic("forbidden") }
		defer func() { logger.ExitFunc = prevExit }()

		Expect(func() {
			getBucketClassByName("bc", "app", "noobaa", bucketClassExists)
		}).To(PanicWith("forbidden"))
		Expect(calls).To(Equal(1))
	})
})

var _ = Describe("bucketClassHasStrictQuotaLimit", func() {
	It("is false when the class has no strict quota limit", func() {
		Expect(bucketClassHasStrictQuotaLimit(nil)).To(BeFalse())
		Expect(bucketClassHasStrictQuotaLimit(&nbv1.BucketClass{})).To(BeFalse())
		Expect(bucketClassHasStrictQuotaLimit(&nbv1.BucketClass{
			Spec: nbv1.BucketClassSpec{Quota: &nbv1.Quota{MaxObjects: "5"}},
		})).To(BeFalse())
	})

	It("is true when the class is strict and has a size or object limit", func() {
		Expect(bucketClassHasStrictQuotaLimit(&nbv1.BucketClass{
			Spec: nbv1.BucketClassSpec{Quota: &nbv1.Quota{Mode: nb.QuotaModeStrict, MaxObjects: "5"}},
		})).To(BeTrue())
	})
})
