package backingstore

import (
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"

	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	"github.com/noobaa/noobaa-operator/v5/pkg/util"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// clearProxyEnvForTest removes HTTP_PROXY/HTTPS_PROXY/NO_PROXY for the duration of the test
// so ReflectEnvVariable in updatePodTemplate and needUpdate is deterministic regardless of
// the host environment.
func clearProxyEnvForTest(t *testing.T) {
	t.Helper()
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"} {
		prev, had := os.LookupEnv(key)
		if err := os.Unsetenv(key); err != nil {
			t.Fatalf("Unsetenv(%s): %v", key, err)
		}
		t.Cleanup(func() {
			if had {
				_ = os.Setenv(key, prev)
			} else {
				_ = os.Unsetenv(key)
			}
		})
	}
}

// newN2NTestReconciler returns a PV-pool backing store reconciler built from the bundle
// templates, backed by a fake kube client and local version server so updatePodTemplate
// and needUpdate run without a live cluster.
func newN2NTestReconciler(t *testing.T, annotations map[string]string) *Reconciler {
	t.Helper()
	clearProxyEnvForTest(t)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
	prevClient := util.SetKubeClientForTest(fakeClient)
	t.Cleanup(func() { util.SetKubeClientForTest(prevClient) })

	versionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"major":"1","minor":"28"}`))
	}))
	t.Cleanup(versionSrv.Close)
	prevCfg := util.SetKubeConfigForTest(&rest.Config{Host: versionSrv.URL})
	t.Cleanup(func() { util.SetKubeConfigForTest(prevCfg) })

	r := NewReconciler(types.NamespacedName{Name: "pv-pool", Namespace: "test-ns"}, fakeClient, scheme.Scheme, nil)
	r.BackingStore.Spec.Type = nbv1.StoreTypePVPool
	r.BackingStore.Spec.PVPool = &nbv1.PVPoolSpec{}
	r.NooBaa.Status.ActualImage = r.PodAgentTemplate.Spec.Containers[0].Image
	r.NooBaa.Annotations = annotations
	return r
}

// agentPodFromTemplate builds an agent pod via updatePodTemplate, matching reconcileMissingPods.
func agentPodFromTemplate(t *testing.T, r *Reconciler) *corev1.Pod {
	t.Helper()
	if err := r.updatePodTemplate(); err != nil {
		t.Fatalf("updatePodTemplate() failed: %v", err)
	}
	return r.PodAgentTemplate.DeepCopy()
}

// legacyAgentPod returns an up-to-date agent pod created before N2N_TLS_DISABLED existed:
// no N2N_TLS_DISABLED env var at all.
func legacyAgentPod(t *testing.T, r *Reconciler) *corev1.Pod {
	t.Helper()
	pod := r.PodAgentTemplate.DeepCopy()
	c := &pod.Spec.Containers[0]
	util.ReflectEnvVariable(&c.Env, "HTTP_PROXY")
	util.ReflectEnvVariable(&c.Env, "HTTPS_PROXY")
	util.ReflectEnvVariable(&c.Env, "NO_PROXY")
	if util.GetEnvVariable(&c.Env, util.N2NTLSDisabledEnv) != nil {
		t.Fatalf("legacy pod must not have %s", util.N2NTLSDisabledEnv)
	}
	return pod
}

func TestSetDesiredAgentN2NTLSEnv(t *testing.T) {
	const envName = util.N2NTLSDisabledEnv
	cases := []struct {
		name         string
		annotations  map[string]string
		startEnv     []corev1.EnvVar
		wantDisabled bool
	}{
		{"annotation absent omits N2N_TLS_DISABLED", nil, nil, false},
		{"annotation false omits N2N_TLS_DISABLED", map[string]string{nbv1.DisableN2NTLS: "false"}, nil, false},
		{"annotation true sets N2N_TLS_DISABLED=true", map[string]string{nbv1.DisableN2NTLS: "true"}, nil, true},
		{"annotation uppercase TRUE sets N2N_TLS_DISABLED=true", map[string]string{nbv1.DisableN2NTLS: "TRUE"}, nil, true},
		{"removing annotation clears existing N2N_TLS_DISABLED", nil, []corev1.EnvVar{{Name: envName, Value: "true"}}, false},
		{"annotation false clears existing N2N_TLS_DISABLED", map[string]string{nbv1.DisableN2NTLS: "false"}, []corev1.EnvVar{{Name: envName, Value: "true"}}, false},
		{
			"conflicting duplicate N2N_TLS_DISABLED entries collapse to one literal true",
			map[string]string{nbv1.DisableN2NTLS: "true"},
			[]corev1.EnvVar{
				{Name: envName, Value: "true"},
				{Name: "KEEP_ME", Value: "1"},
				{Name: envName, Value: "false"},
			},
			true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newN2NTestReconciler(t, tc.annotations)
			c := &r.PodAgentTemplate.Spec.Containers[0]
			c.Env = append(c.Env, tc.startEnv...)
			var wantOther []string
			for _, e := range c.Env {
				if e.Name != envName {
					wantOther = append(wantOther, e.Name)
				}
			}

			if err := r.updatePodTemplate(); err != nil {
				t.Fatalf("updatePodTemplate() failed: %v", err)
			}

			if !util.HasDesiredN2NTLSEnv(c.Env, tc.wantDisabled) {
				t.Fatalf("unexpected %s state (wantDisabled=%v): %+v", envName, tc.wantDisabled, c.Env)
			}
			var gotOther []string
			for _, e := range c.Env {
				if e.Name != envName {
					gotOther = append(gotOther, e.Name)
				}
			}
			if !reflect.DeepEqual(gotOther, wantOther) {
				t.Fatalf("unrelated env vars changed: got %v, want %v", gotOther, wantOther)
			}
		})
	}
}

// TestNeedUpdateN2NTLS exercises the full needUpdate entry point with a fake kube client
// so a missing production call or drift-check regression fails the test.
func TestNeedUpdateN2NTLS(t *testing.T) {
	enabled := map[string]string{nbv1.DisableN2NTLS: "true"}

	t.Run("baseline pod from template is up to date", func(t *testing.T) {
		for _, ann := range []map[string]string{nil, {nbv1.DisableN2NTLS: "false"}, enabled, {nbv1.DisableN2NTLS: "TRUE"}} {
			r := newN2NTestReconciler(t, ann)
			if r.needUpdate(agentPodFromTemplate(t, r)) {
				t.Fatalf("annotations %v: pod built from the template must not need an update", ann)
			}
		}
	})

	t.Run("existing pod without the var does not restart when annotation is absent", func(t *testing.T) {
		r := newN2NTestReconciler(t, nil)
		if r.needUpdate(legacyAgentPod(t, r)) {
			t.Fatal("pod without N2N_TLS_DISABLED must not restart while the annotation is absent")
		}
	})

	t.Run("existing pod without the var does not restart when annotation is false", func(t *testing.T) {
		r := newN2NTestReconciler(t, map[string]string{nbv1.DisableN2NTLS: "false"})
		if r.needUpdate(legacyAgentPod(t, r)) {
			t.Fatal("pod without N2N_TLS_DISABLED must not restart while the annotation is false")
		}
	})

	t.Run("pod without the var restarts when annotation is set", func(t *testing.T) {
		r := newN2NTestReconciler(t, enabled)
		if !r.needUpdate(legacyAgentPod(t, r)) {
			t.Fatal("pod without N2N_TLS_DISABLED must restart when the annotation is set to true")
		}
	})

	t.Run("pod with the var restarts when annotation is removed", func(t *testing.T) {
		rEnabled := newN2NTestReconciler(t, enabled)
		pod := agentPodFromTemplate(t, rEnabled)
		if !util.HasDesiredN2NTLSEnv(pod.Spec.Containers[0].Env, true) {
			t.Fatalf("setup: expected pod with single %s=true", util.N2NTLSDisabledEnv)
		}
		for _, ann := range []map[string]string{nil, {nbv1.DisableN2NTLS: "false"}} {
			if !newN2NTestReconciler(t, ann).needUpdate(pod) {
				t.Fatalf("annotations %v: pod with N2N_TLS_DISABLED=true must restart", ann)
			}
		}
	})

	t.Run("pod with stale literal false restarts to remove or update the env var", func(t *testing.T) {
		rAbsent := newN2NTestReconciler(t, nil)
		pod := legacyAgentPod(t, rAbsent)
		pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{Name: util.N2NTLSDisabledEnv, Value: "false"})
		if !rAbsent.needUpdate(pod) {
			t.Fatal("expected pod with stale N2N_TLS_DISABLED=false to need update when annotation is absent (env var should be removed)")
		}
		if !newN2NTestReconciler(t, enabled).needUpdate(pod) {
			t.Fatal("expected pod with N2N_TLS_DISABLED=false to need update when annotation is set to true")
		}
	})

	t.Run("pod with ValueFrom entry restarts both when annotation is cleared and when set", func(t *testing.T) {
		rAbsent := newN2NTestReconciler(t, nil)
		pod := legacyAgentPod(t, rAbsent)
		pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{
			Name: util.N2NTLSDisabledEnv,
			ValueFrom: &corev1.EnvVarSource{
				ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "noobaa-config"},
					Key:                  util.N2NTLSDisabledEnv,
				},
			},
		})
		if !rAbsent.needUpdate(pod) {
			t.Fatal("pod with N2N_TLS_DISABLED ValueFrom must restart when annotation is absent")
		}
		if !newN2NTestReconciler(t, enabled).needUpdate(pod) {
			t.Fatal("pod with N2N_TLS_DISABLED ValueFrom must restart when annotation is set to true")
		}
	})

	t.Run("pod with duplicate entries restarts to normalize", func(t *testing.T) {
		rEnabled := newN2NTestReconciler(t, enabled)
		pod := legacyAgentPod(t, rEnabled)
		pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env,
			corev1.EnvVar{Name: util.N2NTLSDisabledEnv, Value: "true"},
			corev1.EnvVar{Name: util.N2NTLSDisabledEnv, Value: "false"},
		)
		if !rEnabled.needUpdate(pod) {
			t.Fatal("pod with duplicate N2N_TLS_DISABLED entries must restart when annotation is set to true")
		}
		if !newN2NTestReconciler(t, nil).needUpdate(pod) {
			t.Fatal("pod with duplicate N2N_TLS_DISABLED entries must restart when annotation is absent")
		}
	})
}
