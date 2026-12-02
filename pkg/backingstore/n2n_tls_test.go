package backingstore

import (
	"context"
	"os"
	"testing"

	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	"github.com/noobaa/noobaa-operator/v5/pkg/bundle"
	"github.com/noobaa/noobaa-operator/v5/pkg/util"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const n2nTestNamespace = "test-ns"

// clearProxyEnv makes needUpdate() independent of the proxy variables of the machine
// running the test.
func clearProxyEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"} {
		if val, ok := os.LookupEnv(name); ok {
			if err := os.Unsetenv(name); err != nil {
				t.Fatalf("unset %s: %v", name, err)
			}
			t.Cleanup(func() { _ = os.Setenv(name, val) })
		}
	}
}

func newN2NTestReconciler(t *testing.T, configMapData map[string]string) *Reconciler {
	t.Helper()
	cm := util.KubeObject(bundle.File_deploy_internal_configmap_empty_yaml).(*corev1.ConfigMap)
	cm.Name = util.CoreAppConfigMapName
	cm.Namespace = n2nTestNamespace
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	for k, v := range configMapData {
		cm.Data[k] = v
	}

	nb := util.KubeObject(bundle.File_deploy_crds_noobaa_io_v1alpha1_noobaa_cr_yaml).(*nbv1.NooBaa)
	nb.Namespace = n2nTestNamespace
	nb.Status.ActualImage = "noobaa-core:test"
	nb.Spec.Tolerations = nil
	nb.Spec.Affinity = nil

	bs := util.KubeObject(bundle.File_deploy_crds_noobaa_io_v1alpha1_backingstore_cr_yaml).(*nbv1.BackingStore)
	bs.Namespace = n2nTestNamespace
	bs.Labels = nil
	bs.Spec.PVPool = nil

	return &Reconciler{
		Request:          types.NamespacedName{Name: bs.Name, Namespace: n2nTestNamespace},
		Ctx:              context.TODO(),
		Scheme:           scheme.Scheme,
		Logger:           logrus.WithField("test", t.Name()),
		NooBaa:           nb,
		BackingStore:     bs,
		CoreAppConfig:    cm,
		PodAgentTemplate: util.KubeObject(bundle.File_deploy_internal_pod_agent_yaml).(*corev1.Pod),
	}
}

// agentPod builds the pod that the reconciler would create from the template,
// without the parts of updatePodTemplate that need a live cluster.
func (r *Reconciler) agentPodForTest() *corev1.Pod {
	pod := r.PodAgentTemplate.DeepCopy()
	r.setCoreConfigEnv(&pod.Spec.Containers[0])
	pod.Spec.Containers[0].Image = r.NooBaa.Status.ActualImage
	return pod
}

// The pod-agent template must declare every key the reconciler reflects, otherwise
// setCoreConfigEnv has nothing to fill and the agents silently keep the core default.
func TestPodAgentTemplateDeclaresCoreConfigEnvKeys(t *testing.T) {
	pod := util.KubeObject(bundle.File_deploy_internal_pod_agent_yaml).(*corev1.Pod)
	env := pod.Spec.Containers[0].Env
	for _, name := range coreConfigPodAgentEnvKeys {
		if util.GetEnvVariable(&env, name) == nil {
			t.Fatalf("pod-agent.yaml does not declare the %s env variable", name)
		}
	}
}

func TestSetCoreConfigEnvAppliesN2NTLSDisabled(t *testing.T) {
	for _, want := range []string{"true", "false"} {
		t.Run(want, func(t *testing.T) {
			r := newN2NTestReconciler(t, map[string]string{"N2N_TLS_DISABLED": want})
			c := &r.PodAgentTemplate.Spec.Containers[0]
			r.setCoreConfigEnv(c)
			env := util.GetEnvVariable(&c.Env, "N2N_TLS_DISABLED")
			if env == nil {
				t.Fatal("N2N_TLS_DISABLED env is missing from the agent container")
			}
			if env.Value != want {
				t.Fatalf("N2N_TLS_DISABLED = %q, want %q", env.Value, want)
			}
		})
	}
}

// A change of N2N_TLS_DISABLED in noobaa-config must recreate the pv-pool agent pods,
// since the agent decides the N2N scheme it advertises at listen time.
func TestNeedUpdateOnN2NTLSDisabledChange(t *testing.T) {
	clearProxyEnv(t)
	// no service account object -> the image pull secret check is skipped without a cluster
	prev := util.SetKubeClientForTest(fake.NewClientBuilder().WithScheme(scheme.Scheme).Build())
	t.Cleanup(func() { util.SetKubeClientForTest(prev) })

	r := newN2NTestReconciler(t, map[string]string{"N2N_TLS_DISABLED": "false"})
	pod := r.agentPodForTest()

	if r.needUpdate(pod) {
		t.Fatal("needUpdate() = true for an up to date pod, want false")
	}

	r.CoreAppConfig.Data["N2N_TLS_DISABLED"] = "true"
	if !r.needUpdate(pod) {
		t.Fatal("needUpdate() = false after N2N_TLS_DISABLED changed to true, want true")
	}
}

// MapConfigMapToBackingStores is what actually enqueues the reconciles above:
// noobaa-config is controller-owned by the NooBaa CR, so an owner handler on
// BackingStore produces nothing for it.
func TestMapConfigMapToBackingStores(t *testing.T) {
	pvPool := &nbv1.BackingStore{
		ObjectMeta: metav1.ObjectMeta{Name: "local-pool", Namespace: n2nTestNamespace},
		Spec:       nbv1.BackingStoreSpec{Type: nbv1.StoreTypePVPool},
	}
	otherNamespace := pvPool.DeepCopy()
	otherNamespace.Namespace = "another-namespace"
	cloudStore := &nbv1.BackingStore{
		ObjectMeta: metav1.ObjectMeta{Name: "cloud-store", Namespace: n2nTestNamespace},
		Spec:       nbv1.BackingStoreSpec{Type: nbv1.StoreTypeS3Compatible},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(pvPool, otherNamespace, cloudStore).Build()
	prev := util.SetKubeClientForTest(cl)
	t.Cleanup(func() { util.SetKubeClientForTest(prev) })

	reqs := MapConfigMapToBackingStores(types.NamespacedName{
		Name: util.CoreAppConfigMapName, Namespace: n2nTestNamespace,
	})
	want := types.NamespacedName{Name: pvPool.Name, Namespace: pvPool.Namespace}
	if len(reqs) != 1 || reqs[0].NamespacedName != want {
		t.Fatalf("noobaa-config mapped to %v, want one request for %s", reqs, want)
	}

	// any other noobaa owned config map must not fan out to all the backingstores
	if reqs := MapConfigMapToBackingStores(types.NamespacedName{
		Name: "noobaa-ca-inject", Namespace: n2nTestNamespace,
	}); len(reqs) != 0 {
		t.Fatalf("unrelated config map mapped to %d requests, want 0: %v", len(reqs), reqs)
	}
}
