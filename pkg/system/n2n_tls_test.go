package system

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	"github.com/noobaa/noobaa-operator/v5/pkg/util"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func n2nTLSReconciler(annotations map[string]string) *Reconciler {
	return &Reconciler{NooBaa: &nbv1.NooBaa{ObjectMeta: metav1.ObjectMeta{Annotations: annotations}}}
}

func countEnv(c *corev1.Container, name string) int {
	count := 0
	for _, e := range c.Env {
		if e.Name == name {
			count++
		}
	}
	return count
}

func unrelatedEnvNames(env []corev1.EnvVar, skip string) []string {
	var names []string
	for _, e := range env {
		if e.Name != skip {
			names = append(names, e.Name)
		}
	}
	return names
}

// TestIsN2NTLSDisabled checks that N2N TLS is disabled only when the
// noobaa.io/disable_n2n_tls annotation is "true" (case-insensitive).
func TestIsN2NTLSDisabled(t *testing.T) {
	cases := []struct {
		name        string
		annotations map[string]string
		want        bool
	}{
		{"nil annotations", nil, false},
		{"absent", map[string]string{"noobaa.io/other": "true"}, false},
		{"false", map[string]string{nbv1.DisableN2NTLS: "false"}, false},
		{"empty", map[string]string{nbv1.DisableN2NTLS: ""}, false},
		{"garbage", map[string]string{nbv1.DisableN2NTLS: "yes"}, false},
		{"true", map[string]string{nbv1.DisableN2NTLS: "true"}, true},
		{"TRUE", map[string]string{nbv1.DisableN2NTLS: "TRUE"}, true},
		{"True", map[string]string{nbv1.DisableN2NTLS: "True"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := n2nTLSReconciler(tc.annotations).IsN2NTLSDisabled(); got != tc.want {
				t.Errorf("IsN2NTLSDisabled() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestSetDesiredN2NTLSEnv checks that N2N_TLS_DISABLED is added, normalized without duplicates,
// and removed following the annotation, while preserving unrelated env vars in order.
func TestSetDesiredN2NTLSEnv(t *testing.T) {
	const envName = util.N2NTLSDisabledEnv
	enabled := map[string]string{nbv1.DisableN2NTLS: "true"}

	t.Run("absent annotation leaves env without the var", func(t *testing.T) {
		c := &corev1.Container{Env: []corev1.EnvVar{{Name: "OTHER", Value: "x"}}}
		n2nTLSReconciler(nil).setDesiredN2NTLSEnv(c)
		if len(c.Env) != 1 || c.Env[0].Name != "OTHER" {
			t.Fatalf("expected env unchanged, got %+v", c.Env)
		}
	})

	t.Run("false annotation removes the var", func(t *testing.T) {
		c := &corev1.Container{Env: []corev1.EnvVar{{Name: "OTHER", Value: "x"}, {Name: envName, Value: "true"}}}
		n2nTLSReconciler(map[string]string{nbv1.DisableN2NTLS: "false"}).setDesiredN2NTLSEnv(c)
		if !util.HasDesiredN2NTLSEnv(c.Env, false) {
			t.Fatalf("expected %s removed, got %+v", envName, c.Env)
		}
		if len(c.Env) != 1 || c.Env[0].Name != "OTHER" {
			t.Fatalf("unrelated env vars must be preserved, got %+v", c.Env)
		}
	})

	t.Run("annotation removal removes the var", func(t *testing.T) {
		c := &corev1.Container{}
		r := n2nTLSReconciler(map[string]string{nbv1.DisableN2NTLS: "true"})
		r.setDesiredN2NTLSEnv(c)
		if !util.HasDesiredN2NTLSEnv(c.Env, true) {
			t.Fatalf("expected single %s=true, got %+v", envName, c.Env)
		}
		delete(r.NooBaa.Annotations, nbv1.DisableN2NTLS)
		r.setDesiredN2NTLSEnv(c)
		if !util.HasDesiredN2NTLSEnv(c.Env, false) {
			t.Fatalf("expected %s removed after annotation removal, got %+v", envName, c.Env)
		}
	})

	for _, val := range []string{"true", "TRUE"} {
		t.Run("annotation "+val+" adds the var", func(t *testing.T) {
			c := &corev1.Container{Env: []corev1.EnvVar{{Name: "OTHER", Value: "x"}}}
			n2nTLSReconciler(map[string]string{nbv1.DisableN2NTLS: val}).setDesiredN2NTLSEnv(c)
			if !util.HasDesiredN2NTLSEnv(c.Env, true) {
				t.Fatalf("expected single %s=true, got %+v", envName, c.Env)
			}
		})
	}

	t.Run("stale value and ValueFrom are fixed in place without duplicates", func(t *testing.T) {
		c := &corev1.Container{Env: []corev1.EnvVar{{
			Name:      envName,
			Value:     "false",
			ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{Key: envName}},
		}}}
		n2nTLSReconciler(enabled).setDesiredN2NTLSEnv(c)
		if !util.HasDesiredN2NTLSEnv(c.Env, true) {
			t.Fatalf("expected single %s=true without ValueFrom, got %+v", envName, c.Env)
		}
	})

	t.Run("conflicting duplicate entries are collapsed to one literal true preserving unrelated vars", func(t *testing.T) {
		c := &corev1.Container{Env: []corev1.EnvVar{
			{Name: "BEFORE", Value: "1"},
			{Name: envName, ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{Key: envName}}},
			{Name: "MID", Value: "2"},
			{Name: envName, Value: "false"},
			{Name: "AFTER", Value: "3"},
		}}
		n2nTLSReconciler(enabled).setDesiredN2NTLSEnv(c)
		if !util.HasDesiredN2NTLSEnv(c.Env, true) {
			t.Fatalf("expected single %s=true, got %+v", envName, c.Env)
		}
		wantUnrelated := []string{"BEFORE", "MID", "AFTER"}
		if got := unrelatedEnvNames(c.Env, envName); !reflect.DeepEqual(got, wantUnrelated) {
			t.Fatalf("unrelated env order = %v, want %v", got, wantUnrelated)
		}

		// Re-add a duplicate and verify disabling removes all of them while preserving order.
		c.Env = append(c.Env, corev1.EnvVar{Name: envName, Value: "false"})
		n2nTLSReconciler(nil).setDesiredN2NTLSEnv(c)
		if !util.HasDesiredN2NTLSEnv(c.Env, false) {
			t.Fatalf("expected all %s entries removed, got %+v", envName, c.Env)
		}
		if got := unrelatedEnvNames(c.Env, envName); !reflect.DeepEqual(got, wantUnrelated) {
			t.Fatalf("unrelated env order = %v, want %v", got, wantUnrelated)
		}
	})

	t.Run("idempotent", func(t *testing.T) {
		c := &corev1.Container{}
		r := n2nTLSReconciler(enabled)
		r.setDesiredN2NTLSEnv(c)
		r.setDesiredN2NTLSEnv(c)
		if n := countEnv(c, envName); n != 1 {
			t.Fatalf("expected a single %s entry, got %d", envName, n)
		}
	})
}

func newWorkloadN2NReconciler(t *testing.T, annotations map[string]string, joined bool) *Reconciler {
	t.Helper()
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

	r := NewReconciler(types.NamespacedName{Name: "noobaa", Namespace: "test-ns"}, fakeClient, scheme.Scheme, nil)
	r.NooBaa.UID = "noobaa-uid"
	r.NooBaa.Status.ActualImage = "noobaa/noobaa-core:test"
	r.NooBaa.Status.Services = &nbv1.ServicesStatus{}
	ann := map[string]string{}
	for k, v := range annotations {
		ann[k] = v
	}
	r.NooBaa.Annotations = ann
	if joined {
		r.JoinSecret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "join-secret", Namespace: "test-ns"},
			StringData: map[string]string{
				"mgmt_addr":          "wss://remote-mgmt:8443",
				"syslog":             "udp://remote-syslog:514",
				"bg_addr":            "wss://remote-bg:8445",
				"md_addr":            "wss://remote-md:8444",
				"hosted_agents_addr": "wss://remote-hosted:8446",
			},
		}
	}
	return r
}

// TestN2NTLSEnvWiredIntoWorkloadSetters exercises the real workload entry points
// (SetDesiredCoreApp, SetDesiredDeploymentEndpoint for main and joined clusters,
// SetDesiredBgWorkersApp, and SetDesiredBgExecutorsApp) end to end.
func TestN2NTLSEnvWiredIntoWorkloadSetters(t *testing.T) {
	workloads := []struct {
		name      string
		joined    bool
		run       func(*Reconciler) error
		container func(*Reconciler) *corev1.Container
	}{
		{
			name:      "core",
			run:       (*Reconciler).SetDesiredCoreApp,
			container: func(r *Reconciler) *corev1.Container { return &r.CoreApp.Spec.Template.Spec.Containers[0] },
		},
		{
			name:      "endpoint-main",
			run:       (*Reconciler).SetDesiredDeploymentEndpoint,
			container: func(r *Reconciler) *corev1.Container { return &r.DeploymentEndpoint.Spec.Template.Spec.Containers[0] },
		},
		{
			name:      "endpoint-joined",
			joined:    true,
			run:       (*Reconciler).SetDesiredDeploymentEndpoint,
			container: func(r *Reconciler) *corev1.Container { return &r.DeploymentEndpoint.Spec.Template.Spec.Containers[0] },
		},
		{
			name:      "bg-workers",
			run:       (*Reconciler).SetDesiredBgWorkersApp,
			container: func(r *Reconciler) *corev1.Container { return &r.BgWorkersApp.Spec.Template.Spec.Containers[0] },
		},
		{
			name:      "bg-executors",
			run:       (*Reconciler).SetDesiredBgExecutorsApp,
			container: func(r *Reconciler) *corev1.Container { return &r.BgExecutorsApp.Spec.Template.Spec.Containers[0] },
		},
	}

	for _, wl := range workloads {
		t.Run(wl.name, func(t *testing.T) {
			// Absent annotation must not add N2N_TLS_DISABLED.
			rAbsent := newWorkloadN2NReconciler(t, nil, wl.joined)
			if err := wl.run(rAbsent); err != nil {
				t.Fatalf("%s (absent): %v", wl.name, err)
			}
			if !util.HasDesiredN2NTLSEnv(wl.container(rAbsent).Env, false) {
				t.Fatalf("%s (absent): expected no %s, got %+v", wl.name, util.N2NTLSDisabledEnv, wl.container(rAbsent).Env)
			}

			// Annotation set to TRUE must produce exactly one literal N2N_TLS_DISABLED=true.
			r := newWorkloadN2NReconciler(t, map[string]string{nbv1.DisableN2NTLS: "TRUE"}, wl.joined)
			if err := wl.run(r); err != nil {
				t.Fatalf("%s (enabled): %v", wl.name, err)
			}
			if !util.HasDesiredN2NTLSEnv(wl.container(r).Env, true) {
				t.Fatalf("%s (enabled): expected single %s=true, got %+v", wl.name, util.N2NTLSDisabledEnv, wl.container(r).Env)
			}

			// Removing the annotation on the next reconcile must strip N2N_TLS_DISABLED.
			delete(r.NooBaa.Annotations, nbv1.DisableN2NTLS)
			if err := wl.run(r); err != nil {
				t.Fatalf("%s (removed): %v", wl.name, err)
			}
			if !util.HasDesiredN2NTLSEnv(wl.container(r).Env, false) {
				t.Fatalf("%s (removed): expected %s removed, got %+v", wl.name, util.N2NTLSDisabledEnv, wl.container(r).Env)
			}
		})
	}
}
