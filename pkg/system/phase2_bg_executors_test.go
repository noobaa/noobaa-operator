package system

import (
	"strings"
	"testing"

	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	"github.com/noobaa/noobaa-operator/v5/pkg/bundle"
	"github.com/noobaa/noobaa-operator/v5/pkg/util"
	"github.com/sirupsen/logrus"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// The executor serves md in-process (LOCAL_MD_SERVER), so the local S3 handler does not depend on an
// endpoint's md port. MD_ADDR stays as the fallback when it is not set.
func TestBgExecutorsLocalMDServer(t *testing.T) {
	t.Parallel()

	deploy := util.KubeObject(bundle.File_deploy_internal_deployment_bg_executors_yaml).(*appsv1.Deployment)
	if got := util.GetEnvVariable(&deploy.Spec.Template.Spec.Containers[0].Env, "LOCAL_MD_SERVER"); got == nil || got.Value != "true" {
		t.Fatalf("LOCAL_MD_SERVER = %+v, want \"true\"", got)
	}
	if got := util.GetEnvVariable(&deploy.Spec.Template.Spec.Containers[0].Env, "MD_ADDR"); got == nil {
		t.Fatal("MD_ADDR must be declared as the fallback md server")
	}
}

// The executor serves the S3 handler in-process, so it runs a local N2N agent like an endpoint
// and must accept N2N connections on the same port range the endpoint policy opens.
func TestBgExecutorsLocalN2NAgent(t *testing.T) {
	t.Parallel()

	deploy := util.KubeObject(bundle.File_deploy_internal_deployment_bg_executors_yaml).(*appsv1.Deployment)
	if got := util.GetEnvVariable(&deploy.Spec.Template.Spec.Containers[0].Env, "LOCAL_N2N_AGENT"); got == nil || got.Value != "true" {
		t.Fatalf("LOCAL_N2N_AGENT = %+v, want \"true\"", got)
	}

	np := util.KubeObject(bundle.File_deploy_internal_networkpolicy_bg_executors_yaml).(*networkingv1.NetworkPolicy)
	found := false
	for _, rule := range np.Spec.Ingress {
		for _, p := range rule.Ports {
			if p.Port != nil && p.Port.IntValue() == 60101 && p.EndPort != nil && *p.EndPort == 60600 {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("network policy ingress %+v does not open the N2N range 60101-60600", np.Spec.Ingress)
	}
}

// Executors serve S3 requests on NSFS buckets, so they mount the NSFS namespacestore PVCs and get
// NSFS_NSR_<name> like an endpoint, through the same helper.
func TestBgExecutorsNSFSMounts(t *testing.T) {
	nsStore := func(name, pvc string) nbv1.NamespaceStore {
		return nbv1.NamespaceStore{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "nbns"},
			Spec: nbv1.NamespaceStoreSpec{
				Type: nbv1.NSStoreTypeNSFS,
				NSFS: &nbv1.NSFSSpec{PvcName: pvc, SubPath: "sub"},
			},
		}
	}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "nsfs-pvc", Namespace: "nbns"}}
	cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects([]client.Object{pvc}...).Build()
	prev := util.SetKubeClientForTest(cl)
	t.Cleanup(func() { util.SetKubeClientForTest(prev) })

	list := &nbv1.NamespaceStoreList{Items: []nbv1.NamespaceStore{
		nsStore("fs1", "nsfs-pvc"),
		nsStore("missing-pvc", "no-such-pvc"),
		{ObjectMeta: metav1.ObjectMeta{Name: "aws1", Namespace: "nbns"}, Spec: nbv1.NamespaceStoreSpec{Type: nbv1.NSStoreTypeAWSS3}},
	}}
	podSpec := &corev1.PodSpec{}
	container := &corev1.Container{Name: "bg-executors"}
	(&Reconciler{Logger: logrus.WithField("test", t.Name())}).setDesiredNSFSMounts(podSpec, container, list)

	if len(podSpec.Volumes) != 1 || podSpec.Volumes[0].PersistentVolumeClaim == nil ||
		podSpec.Volumes[0].PersistentVolumeClaim.ClaimName != "nsfs-pvc" {
		t.Fatalf("volumes = %+v, want only the nsfs-pvc claim", podSpec.Volumes)
	}
	if len(container.VolumeMounts) != 1 || container.VolumeMounts[0].MountPath != "/nsfs/fs1" ||
		container.VolumeMounts[0].SubPath != "sub" {
		t.Fatalf("volumeMounts = %+v, want /nsfs/fs1 with subPath sub", container.VolumeMounts)
	}
	if got := util.GetEnvVariable(&container.Env, "NSFS_NSR_fs1"); got == nil || got.Value != "mounted" {
		t.Fatalf("NSFS_NSR_fs1 = %+v, want mounted", got)
	}
	for _, name := range []string{"NSFS_NSR_missing-pvc", "NSFS_NSR_aws1"} {
		if got := util.GetEnvVariable(&container.Env, name); got != nil {
			t.Fatalf("%s = %+v, want it unset", name, got)
		}
	}
}

func TestGetBgExecutorsReplicas(t *testing.T) {
	t.Parallel()

	int32ptr := func(v int32) *int32 { return &v }
	tests := []struct {
		name string
		spec *nbv1.BgExecutorsSpec
		want int32
	}{
		{name: "nil spec defaults to 1", spec: nil, want: 1},
		{name: "nil replicas defaults to 1", spec: &nbv1.BgExecutorsSpec{}, want: 1},
		{name: "explicit zero disables", spec: &nbv1.BgExecutorsSpec{Replicas: int32ptr(0)}, want: 0},
		{name: "negative treated as disabled", spec: &nbv1.BgExecutorsSpec{Replicas: int32ptr(-2)}, want: 0},
		{name: "explicit replicas", spec: &nbv1.BgExecutorsSpec{Replicas: int32ptr(3)}, want: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nb := &nbv1.NooBaa{Spec: nbv1.NooBaaSpec{BgExecutors: tt.spec}}
			if got := getBgExecutorsReplicas(nb); got != tt.want {
				t.Fatalf("getBgExecutorsReplicas() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestBgExecutorsCommandRunsBgWorkers(t *testing.T) {
	t.Parallel()

	// Repo-layout parity: executors run bg_workers.js with BG_WORKERS_MODE=executor.
	deploy := util.KubeObject(bundle.File_deploy_internal_deployment_bg_executors_yaml).(*appsv1.Deployment)
	const wantScript = "/root/node_modules/noobaa-core/src/server/bg_workers.js"
	cmd := deploy.Spec.Template.Spec.Containers[0].Command
	if len(cmd) < 3 || cmd[2] != wantScript {
		t.Fatalf("bg-executors command script = %v, want … %s", cmd, wantScript)
	}
	if deploy.Spec.Template.Spec.Containers[0].Name != "bg-executors" {
		t.Fatalf("expected container name bg-executors, got %q", deploy.Spec.Template.Spec.Containers[0].Name)
	}
	mode := ""
	for _, e := range deploy.Spec.Template.Spec.Containers[0].Env {
		if e.Name == "BG_WORKERS_MODE" {
			mode = e.Value
		}
	}
	if mode != "executor" {
		t.Fatalf("bundle BG_WORKERS_MODE = %q, want executor", mode)
	}
	if deploy.Spec.Template.Spec.ServiceAccountName != "noobaa-bg-executors" {
		t.Fatalf("serviceAccountName = %q, want noobaa-bg-executors", deploy.Spec.Template.Spec.ServiceAccountName)
	}
	if got := deploy.Spec.Template.Annotations["openshift.io/required-scc"]; got != "noobaa-bg-executors" {
		t.Fatalf("required-scc = %q, want noobaa-bg-executors", got)
	}
	podSC := deploy.Spec.Template.Spec.SecurityContext
	if podSC == nil || podSC.RunAsUser == nil || *podSC.RunAsUser != 0 {
		t.Fatalf("pod securityContext.runAsUser = %v, want 0", podSC)
	}
	cSC := deploy.Spec.Template.Spec.Containers[0].SecurityContext
	if cSC == nil || cSC.Capabilities == nil {
		t.Fatalf("container securityContext capabilities missing: %+v", cSC)
	}
	hasSETUID, hasSETGID := false, false
	for _, cap := range cSC.Capabilities.Add {
		switch string(cap) {
		case "SETUID":
			hasSETUID = true
		case "SETGID":
			hasSETGID = true
		}
	}
	if !hasSETUID || !hasSETGID {
		t.Fatalf("capabilities.Add = %v, want SETUID and SETGID", cSC.Capabilities.Add)
	}
	if cSC.SELinuxOptions != nil {
		t.Fatalf("container seLinuxOptions = %+v, want nil (MustRunAs SCC)", cSC.SELinuxOptions)
	}
	probe := deploy.Spec.Template.Spec.Containers[0].ReadinessProbe
	if probe == nil || probe.Exec == nil || len(probe.Exec.Command) == 0 || probe.Exec.Command[0] != "true" {
		t.Fatalf("expected exec readinessProbe [true], got %+v", probe)
	}
}

func TestBgExecutorsAlreadyRunningOnActualImage(t *testing.T) {
	t.Parallel()

	const newImage = "noobaa/noobaa-core:new"
	const oldImage = "noobaa/noobaa-core:old"

	bgDeploy := func(replicas int32, image string) *appsv1.Deployment {
		return &appsv1.Deployment{
			Spec: appsv1.DeploymentSpec{
				Replicas: &replicas,
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{
							Name:  "bg-executors",
							Image: image,
						}},
					},
				},
			},
		}
	}

	tests := []struct {
		name        string
		deploy      *appsv1.Deployment
		actualImage string
		want        bool
	}{
		{name: "nil deploy", deploy: nil, actualImage: newImage, want: false},
		{name: "empty actual image", deploy: bgDeploy(1, newImage), actualImage: "", want: false},
		{name: "zero replicas", deploy: bgDeploy(0, newImage), actualImage: newImage, want: false},
		{name: "old image still running", deploy: bgDeploy(1, oldImage), actualImage: newImage, want: false},
		{name: "already on actual image", deploy: bgDeploy(1, newImage), actualImage: newImage, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := bgExecutorsAlreadyRunningOnActualImage(tt.deploy, tt.actualImage)
			if got != tt.want {
				t.Fatalf("bgExecutorsAlreadyRunningOnActualImage() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSetDesiredBgExecutorsEnv(t *testing.T) {
	t.Parallel()

	r := &Reconciler{
		Request:          types.NamespacedName{Name: "noobaa", Namespace: "nbns"},
		ServiceMgmt:      util.KubeObject(bundle.File_deploy_internal_service_mgmt_yaml).(*corev1.Service),
		ServiceS3:        util.KubeObject(bundle.File_deploy_internal_service_s3_yaml).(*corev1.Service),
		ServiceBgWorkers: util.KubeObject(bundle.File_deploy_internal_service_bg_workers_yaml).(*corev1.Service),
		ServiceSyslog:    util.KubeObject(bundle.File_deploy_internal_service_syslog_yaml).(*corev1.Service),
	}
	r.ServiceMgmt.Name = "noobaa-mgmt"
	r.ServiceS3.Name = "s3"
	r.ServiceBgWorkers.Name = "noobaa-bg-workers"
	r.ServiceSyslog.Name = "noobaa-syslog"

	c := &corev1.Container{
		Env: []corev1.EnvVar{
			{Name: "BG_WORKERS_MODE"},
			{Name: "MGMT_ADDR"},
			{Name: "SYSLOG_ADDR"},
			{Name: "HOSTED_AGENTS_ADDR"},
			{Name: "MD_ADDR"},
			{Name: "BG_ADDR"},
		},
	}
	r.setDesiredBgExecutorsEnv(c)

	got := map[string]string{}
	for _, e := range c.Env {
		got[e.Name] = e.Value
	}

	if got["BG_WORKERS_MODE"] != "executor" {
		t.Fatalf("BG_WORKERS_MODE = %q, want executor", got["BG_WORKERS_MODE"])
	}
	want := map[string]string{
		"MGMT_ADDR":          "wss://noobaa-mgmt.nbns.svc:443",
		"SYSLOG_ADDR":        "udp://noobaa-syslog.nbns.svc:514",
		"HOSTED_AGENTS_ADDR": "wss://noobaa-mgmt.nbns.svc:8446",
		"MD_ADDR":            "wss://s3.nbns.svc:8444",
		"BG_ADDR":            "wss://noobaa-bg-workers.nbns.svc:8445",
	}
	for name, wantAddr := range want {
		if got[name] != wantAddr {
			t.Fatalf("%s = %q, want %q", name, got[name], wantAddr)
		}
	}
	if strings.Contains(got["BG_ADDR"], "localhost") {
		t.Fatal("BG_ADDR must not be localhost for executors")
	}
}

// Not parallel: t.Setenv cannot be used in parallel tests.
func TestReconcilerBgExecutorsReplicasGatedByEnv(t *testing.T) {
	three := int32(3)
	r := &Reconciler{NooBaa: &nbv1.NooBaa{Spec: nbv1.NooBaaSpec{
		BgExecutors: &nbv1.BgExecutorsSpec{Replicas: &three},
	}}}

	t.Setenv(util.EnableBgExecutorsEnv, "")
	if got := r.getBgExecutorsReplicas(); got != 0 {
		t.Fatalf("disabled: getBgExecutorsReplicas() = %d, want 0", got)
	}
	t.Setenv(util.EnableBgExecutorsEnv, "true")
	if got := r.getBgExecutorsReplicas(); got != 3 {
		t.Fatalf("enabled: getBgExecutorsReplicas() = %d, want 3", got)
	}
}
