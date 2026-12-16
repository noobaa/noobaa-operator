package system

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func TestSpecReplicasOrZero(t *testing.T) {
	t.Parallel()
	one := int32(1)
	zero := int32(0)
	if got := specReplicasOrZero(nil); got != 0 {
		t.Fatalf("nil = %d, want 0", got)
	}
	if got := specReplicasOrZero(&zero); got != 0 {
		t.Fatalf("0 = %d, want 0", got)
	}
	if got := specReplicasOrZero(&one); got != 1 {
		t.Fatalf("1 = %d, want 1", got)
	}
}

func TestBgWorkloadReadyAgainstSpec(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		spec    *int32
		ready   int32
		wantErr bool
	}{
		{name: "nil spec and 0 ready", spec: nil, ready: 0, wantErr: false},
		{name: "0==0 upgrade hold", spec: int32Ptr(0), ready: 0, wantErr: false},
		{name: "1 ready matches", spec: int32Ptr(1), ready: 1, wantErr: false},
		{name: "want 1 have 0", spec: int32Ptr(1), ready: 0, wantErr: true},
		{name: "want 3 have 2", spec: int32Ptr(3), ready: 2, wantErr: true},
		{name: "ready above spec ok", spec: int32Ptr(1), ready: 2, wantErr: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sts := &appsv1.StatefulSet{}
			sts.Spec.Replicas = tt.spec
			sts.Status.ReadyReplicas = tt.ready
			err := errIfNotReadyAgainstSpec("noobaa-bg-workers", sts.Spec.Replicas, sts.Status.ReadyReplicas)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err=%v, wantErr=%v", err, tt.wantErr)
			}
		})
	}
}

func int32Ptr(v int32) *int32 { return &v }

func TestPodTargetPortNumber(t *testing.T) {
	tests := []struct {
		name       string
		pod        corev1.Pod
		targetPort intstr.IntOrString
		expected   int32
		expectedOK bool
	}{
		{
			name:       "numeric targetPort",
			pod:        corev1.Pod{},
			targetPort: intstr.FromInt32(6443),
			expected:   6443,
			expectedOK: true,
		},
		{
			name: "named port on main container",
			pod: corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Ports: []corev1.ContainerPort{{
							Name:          "iam-https",
							ContainerPort: 13443,
						}},
					}},
				},
			},
			targetPort: intstr.FromString("iam-https"),
			expected:   13443,
			expectedOK: true,
		},
		{
			name: "named port not found",
			pod: corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Ports: []corev1.ContainerPort{{
							Name:          "s3-https",
							ContainerPort: 6443,
						}},
					}},
				},
			},
			targetPort: intstr.FromString("iam-https"),
			expectedOK: false,
		},
		{
			name: "named port on second container",
			pod: corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Ports: []corev1.ContainerPort{{Name: "s3-https", ContainerPort: 6443}}},
						{Ports: []corev1.ContainerPort{{Name: "iam-https", ContainerPort: 13443}}},
					},
				},
			},
			targetPort: intstr.FromString("iam-https"),
			expected:   13443,
			expectedOK: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := podTargetPortNumber(&tt.pod, tt.targetPort)
			if ok != tt.expectedOK {
				t.Errorf("podTargetPortNumber() ok = %v, expected %v", ok, tt.expectedOK)
			}
			if got != tt.expected {
				t.Errorf("podTargetPortNumber() = %d, expected %d", got, tt.expected)
			}
		})
	}
}
