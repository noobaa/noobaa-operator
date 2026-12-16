package bucket

import (
	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	"github.com/noobaa/noobaa-operator/v5/pkg/nb"
	"github.com/noobaa/noobaa-operator/v5/pkg/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("CmdUpdate", func() {
	It("should register the deep-archive-resource flag", func() {
		cmd := CmdUpdate()
		f := cmd.Flags().Lookup("deep-archive-resource")
		Expect(f).NotTo(BeNil())
		Expect(f.DefValue).To(Equal(""))
	})

	It("should register the strict-quota flag", func() {
		cmd := CmdUpdate()
		f := cmd.Flags().Lookup("strict-quota")
		Expect(f).NotTo(BeNil())
		Expect(f.DefValue).To(Equal("false"))
	})
})

var _ = Describe("CmdCreate", func() {
	It("should register the strict-quota flag", func() {
		cmd := CmdCreate()
		f := cmd.Flags().Lookup("strict-quota")
		Expect(f).NotTo(BeNil())
		Expect(f.DefValue).To(Equal("false"))
	})
})

var _ = Describe("QuotaModeChange", func() {
	It("rejects clearing strict mode when it is not already strict", func() {
		_, err := nb.QuotaModeChange("", nb.QuotaModeAsync)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("only valid when previous quota mode is strict"))
	})

	It("clears strict mode when it is already strict", func() {
		mode, err := nb.QuotaModeChange(nb.QuotaModeStrict, nb.QuotaModeAsync)
		Expect(err).NotTo(HaveOccurred())
		Expect(mode).To(Equal(nb.QuotaModeAsync))
	})

	It("leaves the current mode unchanged when the flag is omitted", func() {
		mode, err := nb.QuotaModeChange(nb.QuotaModeStrict, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(mode).To(Equal(nb.QuotaModeStrict))
	})
})

var _ = Describe("applyQuotaMode", func() {
	It("sets mode strict when a limit is present", func() {
		quota := &nb.QuotaConfig{Quantity: &nb.QuantityQuotaConfig{Value: 2}}
		Expect(applyQuotaMode(quota, nb.QuotaModeStrict)).To(Succeed())
		Expect(quota.Mode).To(Equal(nb.QuotaModeStrict))
	})

	It("sets mode async when strict quota is turned off", func() {
		quota := &nb.QuotaConfig{
			Quantity: &nb.QuantityQuotaConfig{Value: 2},
			Mode:     nb.QuotaModeStrict,
		}
		Expect(applyQuotaMode(quota, nb.QuotaModeAsync)).To(Succeed())
		Expect(quota.Mode).To(Equal(nb.QuotaModeAsync))
	})

	It("leaves mode unchanged when the flag is not set", func() {
		quota := &nb.QuotaConfig{Quantity: &nb.QuantityQuotaConfig{Value: 2}, Mode: nb.QuotaModeStrict}
		Expect(applyQuotaMode(quota, "")).To(Succeed())
		Expect(quota.Mode).To(Equal(nb.QuotaModeStrict))
	})

	It("sets mode async when a limit is present and the flag is not set", func() {
		quota := &nb.QuotaConfig{Quantity: &nb.QuantityQuotaConfig{Value: 2}}
		Expect(applyQuotaMode(quota, "")).To(Succeed())
		Expect(quota.Mode).To(Equal(nb.QuotaModeAsync))
	})

	It("leaves mode empty when no limit is present and the flag is not set", func() {
		quota := &nb.QuotaConfig{}
		Expect(applyQuotaMode(quota, "")).To(Succeed())
		Expect(quota.Mode).To(BeEmpty())
	})

	It("returns an error when strict quota has no limit", func() {
		quota := &nb.QuotaConfig{}
		err := applyQuotaMode(quota, nb.QuotaModeStrict)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("strict quota requires max-size and/or max-objects"))
	})
})

var _ = Describe("IsArchiveNamespaceStore for deep archive update", func() {
	It("should return true when archive is set", func() {
		ns := &nbv1.NamespaceStore{
			Spec: nbv1.NamespaceStoreSpec{
				Type:    nbv1.NSStoreTypeS3Compatible,
				Archive: true,
			},
		}
		Expect(util.IsArchiveNamespaceStore(ns)).To(BeTrue())
	})

	It("should return false when archive is not set on s3-compatible store", func() {
		ns := &nbv1.NamespaceStore{
			Spec: nbv1.NamespaceStoreSpec{
				Type:    nbv1.NSStoreTypeS3Compatible,
				Archive: false,
			},
		}
		Expect(util.IsArchiveNamespaceStore(ns)).To(BeFalse())
	})

	It("should return false when archive is not set on aws-s3 store", func() {
		ns := &nbv1.NamespaceStore{
			Spec: nbv1.NamespaceStoreSpec{
				Type:    nbv1.NSStoreTypeAWSS3,
				Archive: false,
			},
		}
		Expect(util.IsArchiveNamespaceStore(ns)).To(BeFalse())
	})

	It("should return false when archive is set but type is not s3-compatible", func() {
		ns := &nbv1.NamespaceStore{
			Spec: nbv1.NamespaceStoreSpec{
				Type:    nbv1.NSStoreTypeAWSS3,
				Archive: true,
			},
		}
		Expect(util.IsArchiveNamespaceStore(ns)).To(BeFalse())
	})

	It("should return false for a nil NamespaceStore", func() {
		Expect(util.IsArchiveNamespaceStore(nil)).To(BeFalse())
	})
})

var _ = Describe("mergeQuotaForUpdate", func() {
	Context("when only max-objects is set and a size quota already exists", func() {
		It("should preserve the size limit and apply the object limit", func() {
			existing := &nb.QuotaConfig{
				// Unit uses NooBaa short suffixes (K,M,G,...) from GetBytesAndUnits / QuotaSizeToBytes, not Kubernetes GiB-style strings.
				Size: &nb.SizeQuotaConfig{Value: 5, Unit: "G"},
			}
			mergedQuota, err := mergeQuotaForUpdate(existing, "b", "", "2", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(mergedQuota).To(Equal(nb.QuotaConfig{
				Size:     &nb.SizeQuotaConfig{Value: 5, Unit: "G"},
				Quantity: &nb.QuantityQuotaConfig{Value: 2},
			}))
		})
	})

	Context("when only max-objects is set and both limits already exist", func() {
		It("should preserve size and replace the object limit", func() {
			existing := &nb.QuotaConfig{
				Size:     &nb.SizeQuotaConfig{Value: 1.5, Unit: "G"},
				Quantity: &nb.QuantityQuotaConfig{Value: 10},
			}
			mergedQuota, err := mergeQuotaForUpdate(existing, "b", "", "3", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(mergedQuota.Size).NotTo(BeNil())
			Expect(mergedQuota.Size.Value).To(Equal(1.5))
			Expect(mergedQuota.Size.Unit).To(Equal("G"))
			Expect(mergedQuota.Quantity).NotTo(BeNil())
			Expect(mergedQuota.Quantity.Value).To(Equal(3))
		})
	})

	Context("when an existing quota uses strict mode", func() {
		It("keeps mode when only a limit is updated", func() {
			existing := &nb.QuotaConfig{
				Size: &nb.SizeQuotaConfig{Value: 5, Unit: "G"},
				Mode: nb.QuotaModeStrict,
			}
			mergedQuota, err := mergeQuotaForUpdate(existing, "b", "", "2", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(mergedQuota.Mode).To(Equal(nb.QuotaModeStrict))
			Expect(mergedQuota.Quantity.Value).To(Equal(2))
		})
	})

	Context("when both limits are cleared on a strict quota", func() {
		It("removes the quota mode along with the limits", func() {
			existing := &nb.QuotaConfig{
				Size:     &nb.SizeQuotaConfig{Value: 5, Unit: "G"},
				Quantity: &nb.QuantityQuotaConfig{Value: 2},
				Mode:     nb.QuotaModeStrict,
			}
			mergedQuota, err := mergeQuotaForUpdate(existing, "b", "0", "0", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(mergedQuota).To(Equal(nb.QuotaConfig{}))
		})
	})

	Context("when only strict mode is requested", func() {
		It("omits size and quantity and keeps mode strict", func() {
			existing := &nb.QuotaConfig{
				Size:     &nb.SizeQuotaConfig{Value: 5, Unit: "G"},
				Quantity: &nb.QuantityQuotaConfig{Value: 2},
				Mode:     nb.QuotaModeStrict,
			}
			mergedQuota, err := mergeQuotaForUpdate(existing, "b", "", "", nb.QuotaModeStrict)
			Expect(err).NotTo(HaveOccurred())
			Expect(mergedQuota).To(Equal(nb.QuotaConfig{Mode: nb.QuotaModeStrict}))
		})
	})

	Context("when strict mode is requested together with an object limit", func() {
		It("keeps the existing size limit and applies the object limit", func() {
			existing := &nb.QuotaConfig{
				Size: &nb.SizeQuotaConfig{Value: 5, Unit: "G"},
			}
			mergedQuota, err := mergeQuotaForUpdate(existing, "b", "", "4", nb.QuotaModeStrict)
			Expect(err).NotTo(HaveOccurred())
			Expect(mergedQuota.Size).To(Equal(&nb.SizeQuotaConfig{Value: 5, Unit: "G"}))
			Expect(mergedQuota.Quantity).To(Equal(&nb.QuantityQuotaConfig{Value: 4}))
		})
	})

	Context("when max-size is explicitly cleared with zero", func() {
		It("should remove the size limit and keep the object limit", func() {
			existing := &nb.QuotaConfig{
				Size:     &nb.SizeQuotaConfig{Value: 5, Unit: "G"},
				Quantity: &nb.QuantityQuotaConfig{Value: 2},
			}
			mergedQuota, err := mergeQuotaForUpdate(existing, "b", "0", "", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(mergedQuota.Size).To(BeNil())
			Expect(mergedQuota.Quantity).NotTo(BeNil())
			Expect(mergedQuota.Quantity.Value).To(Equal(2))
		})
	})
})

var _ = Describe("ValidateQuotaAgainstBucketUsage", func() {
	It("returns a validation error when maxObjects quota is below current usage", func() {
		bucket := &nb.BucketInfo{Name: "b", BucketType: "REGULAR"}
		bucket.NumObjects = &struct {
			Value      int64 `json:"value"`
			LastUpdate int64 `json:"last_update"`
		}{Value: 10}
		quota := &nb.QuotaConfig{Quantity: &nb.QuantityQuotaConfig{Value: 5}}
		err := nb.ValidateQuotaAgainstBucketUsage(bucket, quota)
		Expect(err).To(HaveOccurred())
		Expect(util.IsValidationError(err)).To(BeTrue())
	})

	It("returns a validation error when maxSize quota is below current data usage", func() {
		used := nb.BigInt{N: 10000}
		bucket := &nb.BucketInfo{Name: "b", BucketType: "REGULAR"}
		bucket.NumObjects = &struct {
			Value      int64 `json:"value"`
			LastUpdate int64 `json:"last_update"`
		}{Value: 0}
		bucket.DataCapacity = &struct {
			Size                      *nb.BigInt `json:"size,omitempty"`
			SizeReduced               *nb.BigInt `json:"size_reduced,omitempty"`
			Free                      *nb.BigInt `json:"free,omitempty"`
			AvailableSizeToUpload     *nb.BigInt `json:"available_size_for_upload,omitempty"`
			AvailableQuantityToUpload *nb.BigInt `json:"available_quantity_for_upload,omitempty"`
			LastUpdate                int64      `json:"last_update"`
		}{
			Size: &used,
		}
		// 1 KiB cap (QuotaSizeToBytes) vs 10000 bytes used
		quota := &nb.QuotaConfig{Size: &nb.SizeQuotaConfig{Value: 1, Unit: "K"}}
		err := nb.ValidateQuotaAgainstBucketUsage(bucket, quota)
		Expect(err).To(HaveOccurred())
		Expect(util.IsValidationError(err)).To(BeTrue())
	})
})
