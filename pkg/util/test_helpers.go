package util

import (
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Test-only hooks for overriding process-wide Kubernetes client/config singletons.
// Kept in a non-_test.go file so unit tests in sibling packages (pkg/system, pkg/backingstore)
// can import them without requiring a live cluster or kubeconfig.

// SetKubeClientForTest replaces the process-wide client used by KubeCheck and KubeList.
// It returns the previous client so the caller can restore it.
func SetKubeClientForTest(c client.Client) client.Client {
	prev := lazyClient
	lazyClient = c
	return prev
}

// SetKubeConfigForTest replaces the process-wide rest.Config used by KubeConfig.
// It returns the previous config so the caller can restore it.
func SetKubeConfigForTest(c *rest.Config) *rest.Config {
	prev := lazyConfig
	lazyConfig = c
	return prev
}
