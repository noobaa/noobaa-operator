package validations

import (
	"strings"
	"testing"

	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	"github.com/noobaa/noobaa-operator/v5/pkg/nb"
	"github.com/noobaa/noobaa-operator/v5/pkg/util"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestValidateQuotaConfigStrictRequiresLimit(t *testing.T) {
	err := ValidateQuotaConfig("case3-bc", &nbv1.Quota{Mode: nb.QuotaModeStrict})
	if err == nil {
		t.Fatal("expected strict quota with no limit to be rejected")
	}
	if !util.IsValidationError(err) {
		t.Fatalf("expected ValidationError, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "strict quota requires maxSize and/or maxObjects") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateQuotaConfigStrictWithMaxSize(t *testing.T) {
	err := ValidateQuotaConfig("bc", &nbv1.Quota{
		Mode:    nb.QuotaModeStrict,
		MaxSize: "10Gi",
	})
	if err != nil {
		t.Fatalf("strict quota with maxSize should be allowed, got: %v", err)
	}
}

func TestValidateQuotaConfigStrictWithMaxObjects(t *testing.T) {
	err := ValidateQuotaConfig("bc", &nbv1.Quota{
		Mode:       nb.QuotaModeStrict,
		MaxObjects: "100",
	})
	if err != nil {
		t.Fatalf("strict quota with maxObjects should be allowed, got: %v", err)
	}
}

func TestValidateQuotaConfigAsyncWithoutLimit(t *testing.T) {
	err := ValidateQuotaConfig("bc", &nbv1.Quota{Mode: nb.QuotaModeAsync})
	if err != nil {
		t.Fatalf("async quota without limit should be allowed, got: %v", err)
	}
}

func TestValidateBucketClassStrictQuotaWithoutLimit(t *testing.T) {
	bc := &nbv1.BucketClass{
		ObjectMeta: metav1.ObjectMeta{Name: "case3-bc"},
		Spec: nbv1.BucketClassSpec{
			PlacementPolicy: &nbv1.PlacementPolicy{
				Tiers: []nbv1.Tier{{BackingStores: []string{"noobaa-default-backing-store"}}},
			},
			Quota: &nbv1.Quota{Mode: nb.QuotaModeStrict},
		},
	}
	err := ValidateBucketClass(bc)
	if err == nil {
		t.Fatal("expected BucketClass with strict quota and no limit to be rejected")
	}
	if !strings.Contains(err.Error(), "strict quota requires maxSize and/or maxObjects") {
		t.Fatalf("unexpected error: %v", err)
	}
}
