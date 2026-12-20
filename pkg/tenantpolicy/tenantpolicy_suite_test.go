package tenantpolicy

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestTenantPolicy(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Tenant Policy Suite")
}
