package kmsibmkptest

import (
	"context"
	"log"
	"os"
	"testing"
	"time"

	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/noobaa/noobaa-operator/v5/pkg/util/kms"
)

var logger *log.Logger

// KMS - IBM KP - integration test entry point
func TestIBMKPKMS(t *testing.T) {
	// this variable is defined in .github/workflows/run_kms_*_test.yml
	// indication of running in integration test environment
	_, ok := os.LookupEnv("OPERATOR_IMAGE")
	if !ok {
		t.Skip() // Not an integration test, skip
	}

	id, idOk := os.LookupEnv(kms.IbmInstanceIDKey)
	if !idOk || id == "" {
		t.Skip() // No access to secrets
	}

	RegisterFailHandler(Fail)
	RunSpecs(t, "KMS (IBM KP) Suite")
}

var _ = BeforeSuite(func(ctx context.Context) {
	logger = log.New(GinkgoWriter, "INFO: ", log.Lshortfile)
}, NodeTimeout(60*time.Second))

// Check the fixture without requiring an integration cluster or KMS service.
func TestMiniNooBaaDatabaseConfiguration(t *testing.T) {
	noobaa := getMiniNooBaa()
	if noobaa.Spec.DBSpec == nil {
		t.Fatal("KMS test systems must configure CNPG")
	}
	if noobaa.Annotations[nbv1.PVCAccessModeRWO] != "true" {
		t.Fatal("KMS test systems must use ReadWriteOnce for Kind storage")
	}
}
