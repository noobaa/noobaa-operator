package system

import (
	"fmt"

	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	"github.com/noobaa/noobaa-operator/v5/pkg/bundle"
	"github.com/noobaa/noobaa-operator/v5/pkg/nb"
	"github.com/noobaa/noobaa-operator/v5/pkg/util"
	secv1 "github.com/openshift/api/security/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// SetDesiredServiceBgWorkers updates the BG workers Service selectors, labels, and ports.
// Ports come from the bundle so an existing Service drops the old HTTP metrics port.
func (r *Reconciler) SetDesiredServiceBgWorkers() error {
	r.ServiceBgWorkers.Spec.Selector["noobaa-bg-workers"] = r.Request.Name
	r.ServiceBgWorkers.Labels["noobaa-bg-workers-svc"] = "true"
	desired := util.KubeObject(bundle.File_deploy_internal_service_bg_workers_yaml).(*corev1.Service)
	r.ServiceBgWorkers.Spec.Ports = desiredServicePorts(r.ServiceBgWorkers.Spec.Ports, desired.Spec.Ports)
	return nil
}

// SetDesiredBgWorkersApp updates the BG workers StatefulSet as desired for reconciling.
// It copies CR scheduling, Postgres SSL mounts, bucket-logging / notification
// volumes, and the noobaa-config hash so ConfigMap changes roll the single BG
// ordinal via RollingUpdate.
// StatefulSet replicas=1 keeps at most one scanner pod identity (unlike Deployment Recreate).
//
// Replicas stay at 0 until EnableDedicatedBgWorkers is set and a Ready core pod
// runs ActualImage (and no Ready core still runs an older image), unless BG is
// already running on ActualImage with the flag enabled. That avoids dual BG
// during operator/core skew and image upgrade without tearing BG down on every
// core Ready flap. When the flag is false/omitted, replicas stay 0 even if BG
// was already scaled up.
func (r *Reconciler) SetDesiredBgWorkersApp() error {
	r.BgWorkersApp.Spec.Template.Labels["app"] = "noobaa"
	r.BgWorkersApp.Spec.Template.Labels["noobaa-bg-workers"] = r.Request.Name
	r.BgWorkersApp.Spec.Template.Labels["noobaa-component"] = "bg-workers"
	r.BgWorkersApp.Spec.Selector.MatchLabels["noobaa-bg-workers"] = r.Request.Name
	r.BgWorkersApp.Spec.ServiceName = r.ServiceBgWorkers.Name

	coreReady, err := r.isCoreReadyOnActualImage()
	if err != nil {
		return err
	}
	// CreateOrUpdate passes the live object in; read image before we overwrite it.
	alreadyRunning := bgWorkersAlreadyRunningOnActualImage(r.BgWorkersApp, r.NooBaa.Status.ActualImage)
	replicas := dedicatedBgWorkersDesiredReplicas(
		r.NooBaa.Spec.EnableDedicatedBgWorkers, coreReady, alreadyRunning, 1)
	if !r.NooBaa.Spec.EnableDedicatedBgWorkers {
		r.Logger.Infof("holding bg-workers at 0 replicas until enableDedicatedBgWorkers is set")
	} else if replicas == 0 {
		r.Logger.Infof("holding bg-workers at 0 replicas until a Ready core pod runs %s",
			r.NooBaa.Status.ActualImage)
	}
	r.BgWorkersApp.Spec.Replicas = &replicas

	podSpec := &r.BgWorkersApp.Spec.Template.Spec
	podSpec.ServiceAccountName = "noobaa-core"
	podSpec.Volumes = r.DefaultBgWorkersApp.Volumes

	for i := range podSpec.Containers {
		c := &podSpec.Containers[i]
		for j := range r.DefaultBgWorkersApp.Containers {
			def := &r.DefaultBgWorkersApp.Containers[j]
			if def.Name != c.Name {
				continue
			}
			c.VolumeMounts = def.VolumeMounts
			util.MergeEnvArrays(&c.Env, &def.Env)
			c.Command = append([]string(nil), def.Command...)
			c.Ports = append([]corev1.ContainerPort(nil), def.Ports...)
			break
		}
		r.setDesiredCoreEnv(c)

		switch c.Name {
		case "noobaa-log-processor":
			c.Image = r.NooBaa.Status.ActualImage
			c.Resources = getLogResources(r.NooBaa)
			// we want to check that the cm exists and also that it has data in it
			if util.KubeCheckQuiet(r.CaBundleConf) && len(r.CaBundleConf.Data) > 0 {
				configMapVolumeMounts := []corev1.VolumeMount{{
					Name:      r.CaBundleConf.Name,
					MountPath: "/etc/ocp-injected-ca-bundle",
					ReadOnly:  true,
				}}
				util.MergeVolumeMountList(&c.VolumeMounts, &configMapVolumeMounts)
			}

		case "bg-workers":
			r.setDesiredBgWorkersEnv(c)

			c.Resources = getBgWorkersResources(r.NooBaa)
			c.Image = r.NooBaa.Status.ActualImage
			util.ReflectEnvVariable(&c.Env, "HTTP_PROXY")
			util.ReflectEnvVariable(&c.Env, "HTTPS_PROXY")
			util.ReflectEnvVariable(&c.Env, "NO_PROXY")

			r.setDesiredRootMasterKeyMounts(podSpec, c)

			if c.ReadinessProbe == nil {
				c.ReadinessProbe = &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						TCPSocket: &corev1.TCPSocketAction{
							Port: intstr.FromInt(8445),
						},
					},
					InitialDelaySeconds: 5,
					PeriodSeconds:       10,
					TimeoutSeconds:      2,
				}
			}
			// Readiness-only on :8445 (no startupProbe) so partial startups stay 0/1 Running.
			c.StartupProbe = nil

			if r.shouldReconcileCNPGCluster() {
				dbSecretVolumeMounts := []corev1.VolumeMount{{
					Name:      r.CNPGCluster.Name,
					MountPath: postgresSecretMountPath,
					ReadOnly:  true,
				}}
				util.MergeVolumeMountList(&c.VolumeMounts, &dbSecretVolumeMounts)
			} else if r.NooBaa.Spec.ExternalPgSecret != nil {
				dbSecretVolumeMounts := []corev1.VolumeMount{{
					Name:      r.NooBaa.Spec.ExternalPgSecret.Name,
					MountPath: postgresSecretMountPath,
					ReadOnly:  true,
				}}
				util.MergeVolumeMountList(&c.VolumeMounts, &dbSecretVolumeMounts)
			}

			if util.KubeCheckQuiet(r.CaBundleConf) && len(r.CaBundleConf.Data) > 0 {
				configMapVolumeMounts := []corev1.VolumeMount{{
					Name:      r.CaBundleConf.Name,
					MountPath: "/etc/ocp-injected-ca-bundle",
					ReadOnly:  true,
				}}
				util.MergeVolumeMountList(&c.VolumeMounts, &configMapVolumeMounts)
			}
			if r.ExternalPgSSLSecret != nil && util.KubeCheckQuiet(r.ExternalPgSSLSecret) {
				secretVolumeMounts := []corev1.VolumeMount{{
					Name:      r.ExternalPgSSLSecret.Name,
					MountPath: "/etc/external-db-secret",
					ReadOnly:  true,
				}}
				util.MergeVolumeMountList(&c.VolumeMounts, &secretVolumeMounts)
			}
			if r.NooBaa.Spec.BucketLogging.LoggingType == nbv1.BucketLoggingTypeGuaranteed {
				bucketLogVolumeMounts := []corev1.VolumeMount{{
					Name:      r.BucketLoggingVolume,
					MountPath: r.BucketLoggingVolumeMount,
				}}
				util.MergeVolumeMountList(&c.VolumeMounts, &bucketLogVolumeMounts)
			}
			if r.NooBaa.Spec.BucketNotifications.Enabled {
				notificationVolumeMounts := []corev1.VolumeMount{{
					Name:      notificationsVolume,
					MountPath: "/var/logs/notifications",
				}}
				util.MergeVolumeMountList(&c.VolumeMounts, &notificationVolumeMounts)

				for _, notifSecret := range r.NooBaa.Spec.BucketNotifications.Connections {
					secretVolumeMounts := []corev1.VolumeMount{{
						Name:      notifSecret.Name,
						MountPath: "/etc/notif_connect/" + notifSecret.Name,
						ReadOnly:  true,
					}}
					util.MergeVolumeMountList(&c.VolumeMounts, &secretVolumeMounts)
				}
			}
		}
	}

	if r.shouldReconcileCNPGCluster() {
		dbSecretVolumes := []corev1.Volume{{
			Name: r.CNPGCluster.Name,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: r.getClusterSecretName(),
				},
			},
		}}
		util.MergeVolumeList(&podSpec.Volumes, &dbSecretVolumes)
	} else if r.NooBaa.Spec.ExternalPgSecret != nil {
		dbSecretVolumes := []corev1.Volume{{
			Name: r.NooBaa.Spec.ExternalPgSecret.Name,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: r.NooBaa.Spec.ExternalPgSecret.Name,
				},
			},
		}}
		util.MergeVolumeList(&podSpec.Volumes, &dbSecretVolumes)
	}

	if util.KubeCheckQuiet(r.CaBundleConf) && len(r.CaBundleConf.Data) > 0 {
		configMapVolumes := []corev1.Volume{{
			Name: r.CaBundleConf.Name,
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: r.CaBundleConf.Name,
					},
				},
			},
		}}
		util.MergeVolumeList(&podSpec.Volumes, &configMapVolumes)
	}
	if r.ExternalPgSSLSecret != nil && util.KubeCheckQuiet(r.ExternalPgSSLSecret) {
		secretVolumes := []corev1.Volume{{
			Name: r.ExternalPgSSLSecret.Name,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: r.ExternalPgSSLSecret.Name,
				},
			},
		}}
		util.MergeVolumeList(&podSpec.Volumes, &secretVolumes)
	}
	if r.NooBaa.Spec.BucketLogging.LoggingType == nbv1.BucketLoggingTypeGuaranteed {
		bucketLogVolumes := []corev1.Volume{{
			Name: r.BucketLoggingVolume,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: r.BucketLoggingPVC.Name,
				},
			},
		}}
		util.MergeVolumeList(&podSpec.Volumes, &bucketLogVolumes)
	}
	if r.NooBaa.Spec.BucketNotifications.Enabled {
		notificationVolumes := []corev1.Volume{{
			Name: notificationsVolume,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: r.BucketNotificationsPVC.Name,
				},
			},
		}}
		util.MergeVolumeList(&podSpec.Volumes, &notificationVolumes)

		for _, notifSecret := range r.NooBaa.Spec.BucketNotifications.Connections {
			secretVolumes := []corev1.Volume{{
				Name: notifSecret.Name,
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{
						SecretName: notifSecret.Name,
					},
				},
			}}
			util.MergeVolumeList(&podSpec.Volumes, &secretVolumes)
		}
	}

	if r.NooBaa.Spec.ImagePullSecret == nil {
		podSpec.ImagePullSecrets =
			[]corev1.LocalObjectReference{}
	} else {
		podSpec.ImagePullSecrets =
			[]corev1.LocalObjectReference{*r.NooBaa.Spec.ImagePullSecret}
	}
	podSpec.Tolerations = r.NooBaa.Spec.Tolerations
	podSpec.Affinity = r.GetAffinity()
	podSpec.PriorityClassName = r.NooBaa.Spec.BgWorkersPriorityClassName

	if r.BgWorkersApp.Spec.Template.Annotations == nil {
		r.BgWorkersApp.Spec.Template.Annotations = make(map[string]string)
	}
	r.BgWorkersApp.Spec.Template.Annotations[coreConfigMapHashAnnotation] = r.CoreAppConfig.Annotations[coreConfigMapHashAnnotation]
	r.BgWorkersApp.Spec.Template.Annotations[secv1.RequiredSCCAnnotation] = "noobaa-core"
	return nil
}

// setDesiredBgWorkersEnv fills RPC router and mode env for the BG workers pod.
func (r *Reconciler) setDesiredBgWorkersEnv(c *corev1.Container) {
	mgmtBaseAddr := fmt.Sprintf(`wss://%s.%s.svc`, r.ServiceMgmt.Name, r.Request.Namespace)
	s3BaseAddr := fmt.Sprintf(`wss://%s.%s.svc`, r.ServiceS3.Name, r.Request.Namespace)

	for j := range c.Env {
		switch c.Env[j].Name {
		case "BG_WORKERS_MODE":
			// Workers run scanners and producers (default mode).
			c.Env[j].Value = "default"
		case "MGMT_ADDR":
			port := nb.FindPortByName(r.ServiceMgmt, "mgmt-https")
			c.Env[j].Value = fmt.Sprintf(`%s:%d`, mgmtBaseAddr, port.Port)
		case "HOSTED_AGENTS_ADDR":
			port := nb.FindPortByName(r.ServiceMgmt, "hosted-agents-https")
			c.Env[j].Value = fmt.Sprintf(`%s:%d`, mgmtBaseAddr, port.Port)
		case "MD_ADDR":
			port := nb.FindPortByName(r.ServiceS3, "md-https")
			c.Env[j].Value = fmt.Sprintf(`%s:%d`, s3BaseAddr, port.Port)
		case "BG_ADDR":
			// Self-RPC for archive/replication/scrubber within the BG workers process.
			c.Env[j].Value = "wss://localhost:8445"
		}
	}
}

// bgWorkersServiceAddr returns the cluster DNS WSS address for the BG workers RPC service.
func (r *Reconciler) bgWorkersServiceAddr() string {
	port := nb.FindPortByName(r.ServiceBgWorkers, "bg-https")
	return fmt.Sprintf(`wss://%s.%s.svc:%d`, r.ServiceBgWorkers.Name, r.Request.Namespace, port.Port)
}

// dedicatedBgWorkersDesiredReplicas returns whenEnabled when the CR opt-in is
// set and core has cut over (or dedicated BG is already running on ActualImage).
// When enableDedicatedBgWorkers is false, always returns 0.
func dedicatedBgWorkersDesiredReplicas(enabled, coreReady, alreadyRunning bool, whenEnabled int32) int32 {
	if !enabled {
		return 0
	}
	if coreReady || alreadyRunning {
		return whenEnabled
	}
	return 0
}

// isCoreReadyOnActualImage reports whether core has cut over to ActualImage.
func (r *Reconciler) isCoreReadyOnActualImage() (bool, error) {
	podList := &corev1.PodList{}
	if !util.KubeList(podList, client.InNamespace(r.Request.Namespace), client.MatchingLabels{"noobaa-core": r.Request.Name}) {
		return false, fmt.Errorf("failed listing noobaa-core pods")
	}
	return coreReadyOnActualImage(r.NooBaa.Status.ActualImage, r.CoreApp, podList.Items), nil
}

// bgWorkersAlreadyRunningOnActualImage is true when the live BG StatefulSet already
// runs on actualImage. Used so a core Ready flap does not scale a healthy BG to 0.
func bgWorkersAlreadyRunningOnActualImage(sts *appsv1.StatefulSet, actualImage string) bool {
	if actualImage == "" || sts == nil || sts.Spec.Replicas == nil || *sts.Spec.Replicas == 0 {
		return false
	}
	return bgWorkersContainerImage(sts) == actualImage
}

func bgWorkersContainerImage(sts *appsv1.StatefulSet) string {
	if sts == nil {
		return ""
	}
	for i := range sts.Spec.Template.Spec.Containers {
		c := &sts.Spec.Template.Spec.Containers[i]
		if c.Name == "bg-workers" {
			return c.Image
		}
	}
	return ""
}

// coreReadyOnActualImage is true when the core STS template is on actualImage and
// at least one Ready, non-deleting core pod runs that image, with no Ready
// non-deleting core pod still on another image.
func coreReadyOnActualImage(actualImage string, sts *appsv1.StatefulSet, pods []corev1.Pod) bool {
	if actualImage == "" || sts == nil {
		return false
	}
	if len(sts.Spec.Template.Spec.Containers) == 0 ||
		sts.Spec.Template.Spec.Containers[0].Image != actualImage {
		return false
	}

	readyOnActual := false
	for i := range pods {
		pod := &pods[i]
		if pod.DeletionTimestamp != nil || !isPodReady(pod) {
			continue
		}
		img := ""
		if len(pod.Spec.Containers) > 0 {
			img = pod.Spec.Containers[0].Image
		}
		if img != actualImage {
			return false
		}
		readyOnActual = true
	}
	return readyOnActual
}
