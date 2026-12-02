package system

import (
	"testing"

	"github.com/noobaa/noobaa-operator/v5/pkg/bundle"
	"github.com/noobaa/noobaa-operator/v5/pkg/util"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

// n2nTLSDisabledKey is the noobaa-config key that turns off TLS on the N2N
// (endpoint/core <-> agent block traffic) transport.
const n2nTLSDisabledKey = "N2N_TLS_DISABLED"

func newCoreAppConfigReconciler(t *testing.T, data map[string]string) *Reconciler {
	t.Helper()
	r := newBundleTestReconciler(t)
	cm := util.KubeObject(bundle.File_deploy_internal_configmap_empty_yaml).(*corev1.ConfigMap)
	cm.Name = util.CoreAppConfigMapName
	cm.Namespace = bundleTestNamespace
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	for k, v := range data {
		cm.Data[k] = v
	}
	r.CoreAppConfig = cm
	return r
}

// The config map default must be "false" so that an upgrade does not change the
// N2N transport, and an existing value must never be overwritten by the operator,
// since the key is meant to be patched by the admin (and by ODF users, as
// ocs-operator does not own noobaa-config keys).
func TestSetDesiredCoreAppConfigN2NTLSDisabled(t *testing.T) {
	tests := []struct {
		name    string
		initial map[string]string
		want    string
	}{
		{name: "defaults to false", initial: nil, want: "false"},
		{name: "keeps an existing true", initial: map[string]string{n2nTLSDisabledKey: "true"}, want: "true"},
		{name: "keeps an existing false", initial: map[string]string{n2nTLSDisabledKey: "false"}, want: "false"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newCoreAppConfigReconciler(t, tt.initial)
			if err := r.SetDesiredCoreAppConfig(); err != nil {
				t.Fatalf("SetDesiredCoreAppConfig() failed: %v", err)
			}
			if got := r.CoreAppConfig.Data[n2nTLSDisabledKey]; got != tt.want {
				t.Fatalf("%s = %q, want %q", n2nTLSDisabledKey, got, tt.want)
			}
		})
	}
}

// Flipping the key must change the config map hash, because that annotation is what
// rolls core, bg-workers and the endpoints (phase2_creating.go / phase2_bg_workers.go /
// phase4_configuring.go copy it into the pod template).
func TestN2NTLSDisabledChangesConfigMapHash(t *testing.T) {
	off := newCoreAppConfigReconciler(t, map[string]string{n2nTLSDisabledKey: "false"})
	if err := off.SetDesiredCoreAppConfig(); err != nil {
		t.Fatalf("SetDesiredCoreAppConfig() failed: %v", err)
	}
	on := newCoreAppConfigReconciler(t, map[string]string{n2nTLSDisabledKey: "true"})
	if err := on.SetDesiredCoreAppConfig(); err != nil {
		t.Fatalf("SetDesiredCoreAppConfig() failed: %v", err)
	}

	offHash := off.CoreAppConfig.Annotations[coreConfigMapHashAnnotation]
	onHash := on.CoreAppConfig.Annotations[coreConfigMapHashAnnotation]
	if offHash == "" || onHash == "" {
		t.Fatalf("missing %s annotation: off=%q on=%q", coreConfigMapHashAnnotation, offHash, onHash)
	}
	if offHash == onHash {
		t.Fatalf("hash did not change when %s flipped (%q), core/endpoints would not roll", n2nTLSDisabledKey, onHash)
	}
}

// findConfigMapEnv returns the env var with the given name in the container, and whether
// it is sourced from the given noobaa-config key.
func findConfigMapEnv(t *testing.T, c *corev1.Container, name string) bool {
	t.Helper()
	for i := range c.Env {
		env := &c.Env[i]
		if env.Name != name {
			continue
		}
		if env.ValueFrom == nil || env.ValueFrom.ConfigMapKeyRef == nil {
			t.Fatalf("env %s in container %s is not a configMapKeyRef", name, c.Name)
		}
		ref := env.ValueFrom.ConfigMapKeyRef
		if ref.Name != util.CoreAppConfigMapName || ref.Key != name {
			t.Fatalf("env %s in container %s refs %s/%s, want %s/%s",
				name, c.Name, ref.Name, ref.Key, util.CoreAppConfigMapName, name)
		}
		return true
	}
	return false
}

func TestN2NTLSDisabledEnvInCoreTemplate(t *testing.T) {
	sts := util.KubeObject(bundle.File_deploy_internal_statefulset_core_yaml).(*appsv1.StatefulSet)
	found := false
	for i := range sts.Spec.Template.Spec.Containers {
		if findConfigMapEnv(t, &sts.Spec.Template.Spec.Containers[i], n2nTLSDisabledKey) {
			found = true
		}
	}
	if !found {
		t.Fatalf("no container in statefulset-core has the %s env", n2nTLSDisabledKey)
	}
}

func TestN2NTLSDisabledEnvInEndpointTemplate(t *testing.T) {
	dep := util.KubeObject(bundle.File_deploy_internal_deployment_endpoint_yaml).(*appsv1.Deployment)
	found := false
	for i := range dep.Spec.Template.Spec.Containers {
		if findConfigMapEnv(t, &dep.Spec.Template.Spec.Containers[i], n2nTLSDisabledKey) {
			found = true
		}
	}
	if !found {
		t.Fatalf("no container in deployment-endpoint has the %s env", n2nTLSDisabledKey)
	}
}
