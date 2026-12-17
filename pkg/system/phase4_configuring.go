package system

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"time"

	"encoding/json"

	"cloud.google.com/go/storage"
	"github.com/marstr/randname"
	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	"github.com/noobaa/noobaa-operator/v5/pkg/bundle"
	"github.com/noobaa/noobaa-operator/v5/pkg/nb"
	"github.com/noobaa/noobaa-operator/v5/pkg/options"
	"github.com/noobaa/noobaa-operator/v5/pkg/util"
	secv1 "github.com/openshift/api/security/v1"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"github.com/sirupsen/logrus"
	"google.golang.org/api/option"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

const (
	ibmEndpoint                       = "https://s3.direct.%s.cloud-object-storage.appdomain.cloud"
	ibmLocation                       = "%s-standard"
	ibmCosBucketCred                  = "ibm-cloud-cos-creds"
	minutesToWaitForDefaultBSCreation = 10
	systemInitializingTimeout         = 5 * time.Minute // RPCSendTimeout is 2 min, we will wait 5
	credentialsKey                    = "credentials"
	metricsAuthKey                    = "metrics_token"
	serviceMonitorCAFile              = "/etc/prometheus/configmaps/serving-certs-ca-bundle/service-ca.crt"
	podReadyMetaLabel                 = "__meta_kubernetes_pod_ready"
	keepReadyRelabelAction            = "keep"
	keepReadyRelabelRegex             = "true"
)

// OnAdmissionTLSChanged is called by the reconciler when the NooBaa CR's
// APIServerSecurity TLS settings may have changed. It is wired to
// admission.ReloadTLSConfig at startup by the operator manager to avoid a
// circular import between the system and admission packages.
var OnAdmissionTLSChanged func() error

type gcpAuthJSON struct {
	ProjectID string `json:"project_id"`
}

// ReconcilePhaseConfiguring runs the reconcile phase
func (r *Reconciler) ReconcilePhaseConfiguring() error {

	r.SetPhase(
		nbv1.SystemPhaseConfiguring,
		"SystemPhaseConfiguring",
		"noobaa operator started phase 4/4 - \"Configuring\"",
	)

	if err := r.ReconcileSystemSecrets(); err != nil {
		return err
	}

	if err := r.reconcileAdmissionTLSConf(); err != nil {
		return err
	}
	util.KubeApply(util.KubeObject(bundle.File_deploy_scc_endpoint_yaml).(*secv1.SecurityContextConstraints))
	if err := r.ReconcileObject(r.DeploymentEndpoint, r.SetDesiredDeploymentEndpoint); err != nil {
		return err
	}
	if err := r.ReconcileHPAEndpoint(); err != nil {
		return err
	}

	if err := r.RegisterToCluster(); err != nil {
		return err
	}
	if err := r.ReconcileDefaultBackingStore(); err != nil {
		return err
	}
	if err := r.ReconcileDefaultNsfsPvc(); err != nil {
		return err
	}
	if err := r.ReconcileDefaultNamespaceStore(); err != nil {
		return err
	}
	if err := r.ReconcileDefaultBucketClass(); err != nil {
		return err
	}
	if err := r.ReconcileOBCStorageClass(); err != nil {
		return err
	}
	if err := r.ReconcilePrometheusRule(); err != nil {
		return err
	}
	if err := r.ReconcileServiceMonitors(); err != nil {
		return err
	}
	if err := r.ReconcileReadSystem(); err != nil {
		return err
	}
	if err := r.ReconcileDeploymentEndpointStatus(); err != nil {
		return err
	}

	return nil
}

// ReconcileSystemSecrets reconciles secrets used by the system and
// create the system if does not exists
func (r *Reconciler) ReconcileSystemSecrets() error {
	if r.JoinSecret == nil {
		if err := r.ReconcileObject(r.SecretAdmin, r.SetDesiredSecretAdmin); err != nil {
			return err
		}

		// Point the admin account secret reference to the admin secret.
		r.NooBaa.Status.Accounts.Admin.SecretRef.Name = r.SecretAdmin.Name
		r.NooBaa.Status.Accounts.Admin.SecretRef.Namespace = r.SecretAdmin.Namespace
	}

	if err := r.ReconcileObject(r.SecretOp, r.SetDesiredSecretOp); err != nil {
		return err
	}
	r.NBClient.SetAuthToken(r.SecretOp.StringData["auth_token"])

	if r.JoinSecret == nil {
		if err := r.ReconcileObject(r.SecretAdmin, r.SetDesiredSecretAdminAccountInfo); err != nil {
			return err
		}
	}

	if err := r.ReconcileObject(r.SecretEndpoints, r.SetDesiredSecretEndpoints); err != nil {
		return err
	}

	if err := r.ReconcileObject(r.SecretMetricsAuth, r.SetDesiredMetricsAuth); err != nil {
		return err
	}

	return nil
}

// SetDesiredMetricsAuth updates the ServiceAccount as desired for reconciling
func (r *Reconciler) SetDesiredMetricsAuth() error {

	// Load string data from data
	util.SecretResetStringDataFromData(r.SecretMetricsAuth)
	// SecretMetricsAuth exists means the system already created and we can skip
	if r.SecretMetricsAuth.StringData[metricsAuthKey] != "" {
		return nil
	}

	token, err := util.MakeAuthToken(map[string]any{
		"system": r.NooBaa.Name,
		"role":   "metrics",
		"email":  options.OperatorAccountEmail,
	}, []byte(r.SecretServer.StringData["jwt"]))
	if err != nil {
		return fmt.Errorf("cannot create an auth token for metrics, error: %v", err)
	}
	r.SecretMetricsAuth.StringData[metricsAuthKey] = token
	return nil
}

// SetDesiredSecretAdmin set auth related info in admin secret
func (r *Reconciler) SetDesiredSecretAdmin() error {
	// Load string data from data
	util.SecretResetStringDataFromData(r.SecretAdmin)

	r.SecretAdmin.StringData["system"] = r.NooBaa.Name
	r.SecretAdmin.StringData["email"] = options.AdminAccountEmail
	if r.SecretAdmin.StringData["password"] == "" {
		r.SecretAdmin.StringData["password"] = util.RandomBase64(16)
	}
	return nil
}

// SetDesiredSecretOp set auth token in operator secret
func (r *Reconciler) SetDesiredSecretOp() error {
	// Load string data from data
	util.SecretResetStringDataFromData(r.SecretOp)

	// SecretOp exists means the system already created and we can skip
	if r.SecretOp.StringData["auth_token"] != "" {
		return nil
	}

	// Local noobaa case
	if r.JoinSecret == nil {
		res1, err := r.NBClient.ReadSystemStatusAPI()
		if err != nil {
			return fmt.Errorf("Could not read the system status, error: %v", err)
		}

		switch res1.State {
		case "DOES_NOT_EXIST":
			res2, err := r.NBClient.CreateSystemAPI(nb.CreateSystemParams{
				Name:     r.Request.Name,
				Email:    r.SecretAdmin.StringData["email"],
				Password: nb.MaskedString(r.SecretAdmin.StringData["password"]),
			})
			if err != nil {
				return fmt.Errorf("system creation failed, error: %v", err)
			}

			r.SecretOp.StringData["auth_token"] = res2.OperatorToken

		case "COULD_NOT_INITIALIZE":
			// TODO: Try to recover from this situation, maybe delete the system.
			return util.NewPersistentError("SystemCouldNotInitialize",
				"Something went wrong during system initialization")

		case "INITIALIZING":
			// create_system is still running (happy path) or core died mid-create.
			// Use core last_state_change (epoch ms) so the clock survives operator restarts.
			// Do not sleep here — a TemporaryError requeues reconcile every 3s.
			if res1.LastStateChange > 0 && time.Since(time.UnixMilli(res1.LastStateChange)) > systemInitializingTimeout {
				return util.NewPersistentError("SystemInitializingTimeout",
					"system stayed INITIALIZING for more than 5 minutes")
			}
			return fmt.Errorf("system is still initializing, waiting for READY")

		case "READY":
			token, err := util.MakeAuthToken(map[string]any{
				"system": r.Request.Name,
				"role":   "operator",
				"email":  options.OperatorAccountEmail,
			}, []byte(r.SecretServer.StringData["jwt"]))
			if err != nil {
				return fmt.Errorf("cannot create an auth token for operator, error: %v", err)
			}
			r.SecretOp.StringData["auth_token"] = token
		}

		// Remote noobaa case
	} else {
		// Set the operator secret from the join secret
		r.SecretOp.StringData["auth_token"] = r.JoinSecret.StringData["auth_token"]
	}

	return nil
}

// SetDesiredSecretAdminAccountInfo set account related info in admin secret
func (r *Reconciler) SetDesiredSecretAdminAccountInfo() error {
	util.SecretResetStringDataFromData(r.SecretAdmin)

	account, err := r.NBClient.ReadAccountAPI(nb.ReadAccountParams{
		Email: r.SecretAdmin.StringData["email"],
	})
	if err != nil {
		return fmt.Errorf("cannot read admin account info, error: %v", err)
	}
	if len(account.AccessKeys) <= 0 {
		return fmt.Errorf("admin account has no access keys yet")
	}

	r.SecretAdmin.StringData["AWS_ACCESS_KEY_ID"] = string(account.AccessKeys[0].AccessKey)
	r.SecretAdmin.StringData["AWS_SECRET_ACCESS_KEY"] = string(account.AccessKeys[0].SecretKey)
	return nil
}

// SetDesiredSecretEndpoints set auth related info in endpoints secret
func (r *Reconciler) SetDesiredSecretEndpoints() error {
	if r.SecretEndpoints.UID != "" {
		return nil
	}

	// Load string data from data
	util.SecretResetStringDataFromData(r.SecretEndpoints)

	token, err := util.MakeAuthToken(map[string]any{
		"system": r.Request.Name,
		"role":   "admin",
		"email":  options.AdminAccountEmail,
	}, []byte(r.SecretServer.StringData["jwt"]))
	if err != nil {
		return fmt.Errorf("cannot create auth token for use by endpoints, error: %v", err)
	}

	r.SecretEndpoints.StringData["auth_token"] = token
	return nil
}

// setDesiredJoinedEndpointEnv sets the annotation-driven env of a joined endpoint container.
// Joined endpoints have no core env to sync (setDesiredCoreEnv is skipped), but they
// still serve the TABLES listener and take part in N2N traffic, so they must honor the
// S3 Tables and N2N TLS annotations on this NooBaa CR - including clearing a stale value
// when an annotation is removed.
func (r *Reconciler) setDesiredJoinedEndpointEnv(c *corev1.Container) {
	r.setDesiredS3TablesEnv(c)
	r.setDesiredN2NTLSEnv(c)
}

// SetDesiredDeploymentEndpoint updates the endpoint deployment as desired for reconciling
func (r *Reconciler) SetDesiredDeploymentEndpoint() error {
	r.DeploymentEndpoint.Spec.Selector.MatchLabels["noobaa-s3"] = r.Request.Name
	r.DeploymentEndpoint.Spec.Template.Labels["noobaa-s3"] = r.Request.Name
	r.DeploymentEndpoint.Spec.Template.Labels["app"] = r.Request.Name

	endpointsSpec := r.NooBaa.Spec.Endpoints
	podSpec := &r.DeploymentEndpoint.Spec.Template.Spec
	podSpec.Tolerations = r.NooBaa.Spec.Tolerations
	podSpec.Affinity = r.GetAffinity()
	podSpec.PriorityClassName = r.NooBaa.Spec.EndpointPriorityClassName
	if r.NooBaa.Spec.ImagePullSecret == nil {
		podSpec.ImagePullSecrets =
			[]corev1.LocalObjectReference{}
	} else {
		podSpec.ImagePullSecrets =
			[]corev1.LocalObjectReference{*r.NooBaa.Spec.ImagePullSecret}
	}

	if r.DeploymentEndpoint.Spec.Replicas != nil && *r.DeploymentEndpoint.Spec.Replicas == 0 {
		minReplicas, _ := r.getEndpointMinMaxCount()
		r.DeploymentEndpoint.Spec.Replicas = &minReplicas
	}

	rootUIDGid := int64(0)
	podSpec.SecurityContext.RunAsUser = &rootUIDGid
	podSpec.SecurityContext.RunAsGroup = &rootUIDGid
	podSpec.ServiceAccountName = "noobaa-endpoint"

	honor := corev1.NodeInclusionPolicyHonor
	disableDefaultTopologyConstraints, found := r.NooBaa.Annotations[nbv1.SkipTopologyConstraints]
	if !util.HasNodeInclusionPolicyInPodTopologySpread() {
		r.Logger.Debugf("deployment %s TopologySpreadConstraints cannot be set because feature gate NodeInclusionPolicyInPodTopologySpread is not supported on this cluster version",
			r.DeploymentEndpoint.Name)
	} else if found && disableDefaultTopologyConstraints == "true" {
		r.Logger.Debugf("deployment %s TopologySpreadConstraints reconciliation will be skipped because annotation %s was set on noobaa CR",
			r.DeploymentEndpoint.Name, nbv1.SkipTopologyConstraints)
	} else {
		r.Logger.Debugf("default TopologySpreadConstraints is added to %s deployment", r.DeploymentEndpoint.Name)
		topologySpreadConstraintHost := corev1.TopologySpreadConstraint{
			MaxSkew:           1,
			TopologyKey:       "kubernetes.io/hostname",
			WhenUnsatisfiable: corev1.ScheduleAnyway,
			NodeTaintsPolicy:  &honor,
			LabelSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"noobaa-s3": r.Request.Name,
				},
			},
		}
		podSpec.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{topologySpreadConstraintHost}
		if r.NooBaa.Spec.Affinity != nil && r.NooBaa.Spec.Affinity.TopologyKey != "" && r.NooBaa.Spec.Affinity.TopologyKey != "kubernetes.io/hostname" {
			podSpec.TopologySpreadConstraints = append(podSpec.TopologySpreadConstraints, corev1.TopologySpreadConstraint{
				MaxSkew:           1,
				TopologyKey:       r.NooBaa.Spec.Affinity.TopologyKey,
				WhenUnsatisfiable: corev1.ScheduleAnyway,
				NodeTaintsPolicy:  &honor,
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"noobaa-s3": r.Request.Name,
					},
				},
			})
		}
	}
	for i := range podSpec.Containers {
		c := &podSpec.Containers[i]
		switch c.Name {
		case "endpoint":
			c.Image = r.NooBaa.Status.ActualImage
			c.Resources = getEndpointResources(r.NooBaa)
			mgmtBaseAddr := ""
			s3BaseAddr := ""
			syslogBaseAddr := ""
			util.MergeEnvArrays(&c.Env, &r.DefaultDeploymentEndpoint.Containers[0].Env)
			if r.JoinSecret == nil {
				mgmtBaseAddr = fmt.Sprintf(`wss://%s.%s.svc`, r.ServiceMgmt.Name, r.Request.Namespace)
				s3BaseAddr = fmt.Sprintf(`wss://%s.%s.svc`, r.ServiceS3.Name, r.Request.Namespace)
				syslogBaseAddr = fmt.Sprintf(`udp://%s.%s.svc`, r.ServiceSyslog.Name, r.Request.Namespace)
				r.setDesiredCoreEnv(c)
			} else {
				r.setDesiredJoinedEndpointEnv(c)
			}

			for j := range c.Env {
				switch c.Env[j].Name {
				case "MGMT_ADDR":
					if r.JoinSecret == nil {
						port := nb.FindPortByName(r.ServiceMgmt, "mgmt-https")
						c.Env[j].Value = fmt.Sprintf(`%s:%d`, mgmtBaseAddr, port.Port)
					} else {
						c.Env[j].Value = r.JoinSecret.StringData["mgmt_addr"]
					}
				case "SYSLOG_ADDR":
					if r.JoinSecret == nil {
						port := nb.FindPortByName(r.ServiceSyslog, "syslog")
						c.Env[j].Value = fmt.Sprintf(`%s:%d`, syslogBaseAddr, port.Port)
					} else {
						c.Env[j].Value = r.JoinSecret.StringData["syslog"]
					}
				case "BG_ADDR":
					if r.JoinSecret == nil {
						c.Env[j].Value = r.bgWorkersServiceAddr()
					} else {
						c.Env[j].Value = r.JoinSecret.StringData["bg_addr"]
					}
				case "MD_ADDR":
					if r.JoinSecret == nil {
						port := nb.FindPortByName(r.ServiceS3, "md-https")
						c.Env[j].Value = fmt.Sprintf(`%s:%d`, s3BaseAddr, port.Port)
					} else {
						c.Env[j].Value = r.JoinSecret.StringData["md_addr"]
					}
				case "HOSTED_AGENTS_ADDR":
					if r.JoinSecret == nil {
						port := nb.FindPortByName(r.ServiceMgmt, "hosted-agents-https")
						c.Env[j].Value = fmt.Sprintf(`%s:%d`, mgmtBaseAddr, port.Port)
					} else {
						c.Env[j].Value = r.JoinSecret.StringData["hosted_agents_addr"]
					}
				case "LOCAL_MD_SERVER":
					if r.JoinSecret == nil {
						c.Env[j].Value = "true"
					}
				case "LOCAL_N2N_AGENT":
					if r.JoinSecret == nil {
						c.Env[j].Value = "true"
					}
				case "VIRTUAL_HOSTS":
					hosts := []string{}
					for _, addr := range r.NooBaa.Status.Services.ServiceS3.InternalDNS {
						// Ignore mailformed addresses
						if u, err := url.Parse(addr); err == nil {
							if host, _, err := net.SplitHostPort(u.Host); err == nil {
								hosts = append(hosts, host)
							}
						}
					}
					for _, addr := range r.NooBaa.Status.Services.ServiceS3.ExternalDNS {
						// Ignore mailformed addresses
						if u, err := url.Parse(addr); err == nil {
							if host, _, err := net.SplitHostPort(u.Host); err == nil {
								hosts = append(hosts, host)
							}
						}
					}
					if endpointsSpec != nil {
						hosts = append(hosts, endpointsSpec.AdditionalVirtualHosts...)
					}
					c.Env[j].Value = fmt.Sprint(strings.Join(hosts[:], " "))
				case "ENDPOINT_GROUP_ID":
					c.Env[j].Value = fmt.Sprint(r.NooBaa.UID)

				case "REGION":
					if r.NooBaa.Spec.Region != nil {
						c.Env[j].Value = *r.NooBaa.Spec.Region
					} else {
						c.Env[j].Value = ""
					}
				case "NODE_EXTRA_CA_CERTS":
					c.Env[j].Value = r.ApplyCAsToPods
				case "GUARANTEED_LOGS_PATH":
					if r.NooBaa.Spec.BucketLogging.LoggingType == nbv1.BucketLoggingTypeGuaranteed {
						c.Env[j].Value = r.BucketLoggingVolumeMount
					} else {
						c.Env[j].Value = ""
					}
				case "NOTIFICATION_LOG_DIR":
					notification_log_dir_value := ""
					if r.NooBaa.Spec.BucketNotifications.Enabled {
						notification_log_dir_value = "/var/logs/notifications"
					}
					c.Env[j].Value = notification_log_dir_value
				}
			}

			util.ApplyTLSEnvVars(&c.Env, r.NooBaa.Spec.Security.APIServerSecurity)

			c.SecurityContext = &corev1.SecurityContext{
				Capabilities: &corev1.Capabilities{
					Add: []corev1.Capability{"SETUID", "SETGID"},
				},
			}

			util.ReflectEnvVariable(&c.Env, "HTTP_PROXY")
			util.ReflectEnvVariable(&c.Env, "HTTPS_PROXY")
			util.ReflectEnvVariable(&c.Env, "NO_PROXY")

			if r.DeploymentEndpoint.Spec.Template.Annotations == nil {
				r.DeploymentEndpoint.Spec.Template.Annotations = make(map[string]string)
			}

			r.DeploymentEndpoint.Spec.Template.Annotations[coreConfigMapHashAnnotation] = r.CoreAppConfig.Annotations[coreConfigMapHashAnnotation]
			r.DeploymentEndpoint.Spec.Template.Annotations[secv1.RequiredSCCAnnotation] = "noobaa-endpoint"

			r.addContainerPortsIfNotExist(c, []corev1.ContainerPort{
				{
					Name:          "iam-https",
					ContainerPort: 13443,
					Protocol:      corev1.ProtocolTCP,
				},
				{
					Name:          "metrics-https",
					ContainerPort: 9443,
					Protocol:      corev1.ProtocolTCP,
				},
			})

			return r.setDesiredEndpointMounts(podSpec, c)
		}
	}
	return nil
}

// addContainerPortsIfNotExist adds container ports to the container's ports list
// skipping any port whose name already exists
func (r *Reconciler) addContainerPortsIfNotExist(container *corev1.Container, ports []corev1.ContainerPort) {
	existing := make(map[string]bool, len(container.Ports))
	for _, p := range container.Ports {
		existing[p.Name] = true
	}
	for _, port := range ports {
		if !existing[port.Name] {
			container.Ports = append(container.Ports, port)
		}
	}
}

func (r *Reconciler) setDesiredRootMasterKeyMounts(podSpec *corev1.PodSpec, container *corev1.Container) {
	// Don't map secret map volume if the string secret is used
	if len(r.SecretRootMasterKey) > 0 {
		return
	}

	if !util.KubeCheckQuiet(r.SecretRootMasterMap) {
		return
	}

	rootMasterKeyVolumes := []corev1.Volume{{
		Name: r.SecretRootMasterMap.Name,
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName: r.SecretRootMasterMap.Name,
			},
		},
	}}
	util.MergeVolumeList(&podSpec.Volumes, &rootMasterKeyVolumes)
	rootMasterKeyVolumeMounts := []corev1.VolumeMount{{
		Name:      r.SecretRootMasterMap.Name,
		MountPath: "/etc/noobaa-server/root_keys",
		ReadOnly:  true,
	}}
	util.MergeVolumeMountList(&container.VolumeMounts, &rootMasterKeyVolumeMounts)
}

func (r *Reconciler) setDesiredEndpointMounts(podSpec *corev1.PodSpec, container *corev1.Container) error {

	namespaceStoreList := &nbv1.NamespaceStoreList{}
	if !util.KubeList(namespaceStoreList, client.InNamespace(options.Namespace)) {
		return fmt.Errorf("Error: Cant list namespacestores")
	}
	podSpec.Volumes = r.DefaultDeploymentEndpoint.Volumes
	container.VolumeMounts = r.DefaultDeploymentEndpoint.Containers[0].VolumeMounts

	if r.shouldReconcileCNPGCluster() {
		dbSecretVolumeMounts := []corev1.VolumeMount{{
			Name:      r.CNPGCluster.Name,
			MountPath: postgresSecretMountPath,
			ReadOnly:  true,
		}}
		util.MergeVolumeMountList(&container.VolumeMounts, &dbSecretVolumeMounts)
	} else if r.NooBaa.Spec.ExternalPgSecret != nil {
		dbSecretVolumeMounts := []corev1.VolumeMount{{
			Name:      r.NooBaa.Spec.ExternalPgSecret.Name,
			MountPath: postgresSecretMountPath,
			ReadOnly:  true,
		}}
		util.MergeVolumeMountList(&container.VolumeMounts, &dbSecretVolumeMounts)
	}

	// we want to check that the cm exists and also that it has data in it
	if util.KubeCheckQuiet(r.CaBundleConf) && len(r.CaBundleConf.Data) > 0 {
		configMapVolumes := []corev1.Volume{{
			Name: r.CaBundleConf.Name,
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: r.CaBundleConf.Name,
					},
					Items: []corev1.KeyToPath{{
						Key:  "ca-bundle.crt",
						Path: "ca-bundle.crt",
					}},
				},
			},
		}}
		util.MergeVolumeList(&podSpec.Volumes, &configMapVolumes)
		configMapVolumeMounts := []corev1.VolumeMount{{
			Name:      r.CaBundleConf.Name,
			MountPath: "/etc/ocp-injected-ca-bundle",
			ReadOnly:  true,
		}}
		util.MergeVolumeMountList(&container.VolumeMounts, &configMapVolumeMounts)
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
		secretVolumeMounts := []corev1.VolumeMount{{
			Name:      r.ExternalPgSSLSecret.Name,
			MountPath: "/etc/external-db-secret",
			ReadOnly:  true,
		}}
		util.MergeVolumeMountList(&container.VolumeMounts, &secretVolumeMounts)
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

		bucketLogVolumeMounts := []corev1.VolumeMount{{
			Name:      r.BucketLoggingVolume,
			MountPath: r.BucketLoggingVolumeMount,
		}}
		util.MergeVolumeMountList(&container.VolumeMounts, &bucketLogVolumeMounts)
	}

	if r.NooBaa.Spec.BucketNotifications.Enabled {
		notificationVolumes := []corev1.Volume{{
			Name: "notif-vol",
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: r.BucketNotificationsPVC.Name,
				},
			},
		}}
		util.MergeVolumeList(&podSpec.Volumes, &notificationVolumes)

		notificationVolumeMounts := []corev1.VolumeMount{{
			Name:      "notif-vol",
			MountPath: "/var/logs/notifications",
		}}
		util.MergeVolumeMountList(&container.VolumeMounts, &notificationVolumeMounts)
	}

	r.setDesiredRootMasterKeyMounts(podSpec, container)

	r.setDesiredNSFSMounts(podSpec, container, namespaceStoreList)

	for _, notifSecret := range r.NooBaa.Spec.BucketNotifications.Connections {
		secretVolumeMounts := []corev1.VolumeMount{{
			Name:      notifSecret.Name,
			MountPath: "/etc/notif_connect/" + notifSecret.Name,
			ReadOnly:  true,
		}}
		util.MergeVolumeMountList(&container.VolumeMounts, &secretVolumeMounts)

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
		externalPgVolumes := []corev1.Volume{{
			Name: r.NooBaa.Spec.ExternalPgSecret.Name,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: r.NooBaa.Spec.ExternalPgSecret.Name,
				},
			},
		}}
		util.MergeVolumeList(&podSpec.Volumes, &externalPgVolumes)
	}

	// Mount OIDC configuration secret if it exists
	if util.KubeCheckQuiet(r.SecretOIDCKeyCloakConfig) {
		optionalTrue := true
		oidcConfigVolumes := []corev1.Volume{{
			Name: r.SecretOIDCKeyCloakConfig.Name,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: r.SecretOIDCKeyCloakConfig.Name,
					Optional:   &optionalTrue,
				},
			},
		}}
		util.MergeVolumeList(&podSpec.Volumes, &oidcConfigVolumes)

		oidcConfigVolumeMounts := []corev1.VolumeMount{{
			Name:      r.SecretOIDCKeyCloakConfig.Name,
			MountPath: "/etc/noobaa-server/oidc/keycloak_config",
			ReadOnly:  true,
		}}
		util.MergeVolumeMountList(&container.VolumeMounts, &oidcConfigVolumeMounts)
	}

	return nil
}

// setDesiredNSFSMounts mounts the PVC of every valid NSFS namespacestore on the container and
// sets the NSFS_NSR_<name> env that tells the process the namespace resource is mounted on it.
// Shared by the endpoint and the bg executors, which both serve S3 requests on NSFS buckets.
func (r *Reconciler) setDesiredNSFSMounts(podSpec *corev1.PodSpec, container *corev1.Container, namespaceStoreList *nbv1.NamespaceStoreList) {
	for _, nsStore := range namespaceStoreList.Items {
		// Since namespacestore is able to get a rejected state on runtime errors,
		// we want to skip namespacestores with invalid configuration only.
		// Remove this validation when the kubernetes validations hooks will be available.
		if !r.validateNsStoreNSFS(&nsStore) {
			continue
		}
		if nsStore.Spec.NSFS != nil {
			pvcName := nsStore.Spec.NSFS.PvcName
			if !util.PersistentVolumeClaimExists(nsStore.Namespace, pvcName) {
				r.Logger.Warnf("skipping NSFS mount for NamespaceStore %q because PVC %q was not found", nsStore.Name, pvcName)
				// Drop a stale indicator left from a previous reconcile when the PVC existed.
				envName := "NSFS_NSR_" + nsStore.Name
				filtered := container.Env[:0]
				for _, env := range container.Env {
					if env.Name != envName {
						filtered = append(filtered, env)
					}
				}
				container.Env = filtered
				continue
			}
			isPvcExist := false
			volumeName := "nsfs-" + nsStore.Name
			for _, volume := range podSpec.Volumes {
				if volume.PersistentVolumeClaim != nil && volume.PersistentVolumeClaim.ClaimName == pvcName {
					isPvcExist = true // PVC already attached to the pods - no need to add
					volumeName = volume.Name
					break
				}
			}
			if !isPvcExist {
				podSpec.Volumes = append(podSpec.Volumes, corev1.Volume{
					Name: volumeName,
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
							ClaimName: pvcName,
						},
					},
				})
			}
			subPath := nsStore.Spec.NSFS.SubPath
			mountPath := "/nsfs/" + nsStore.Name
			isMountExist := false
			for _, volumeMount := range container.VolumeMounts {
				if volumeMount.Name == volumeName && volumeMount.SubPath == subPath {
					isMountExist = true // volumeMount already created - no need to add
					break
				}
			}
			if !isMountExist {
				container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
					Name:      volumeName,
					MountPath: mountPath,
					SubPath:   subPath,
				})
			}

			//this is a way to let containers explicitly know
			//that an nsr should be mounted on them
			envVar := corev1.EnvVar{
				Name:  "NSFS_NSR_" + nsStore.Name,
				Value: "mounted",
			}

			util.MergeEnvArrays(&container.Env, &[]corev1.EnvVar{envVar})
		}
	}
}

// Duplicate code from validation.go namespacetore pkg.
// Cannot import the namespacestore pkg, because the pkg imports the system pkg
// TODO remove the code
func (r *Reconciler) validateNsStoreNSFS(nsStore *nbv1.NamespaceStore) bool {
	nsfs := nsStore.Spec.NSFS

	if nsfs == nil {
		return true
	}

	//pvcName validation
	if nsfs.PvcName == "" {
		return false
	}

	//Check the mountPath
	mountPath := "/nsfs/" + nsStore.Name
	if len(mountPath) > 63 {
		return false
	}

	//SubPath validation
	if nsfs.SubPath != "" {
		path := nsfs.SubPath
		if len(path) > 0 && path[0] == '/' {
			return false
		}
		parts := strings.Split(path, "/")
		for _, item := range parts {
			if item == ".." {
				return false
			}
		}
	}
	return true
}

// awaitEndpointDeploymentPods wait for the the endpoint deployment to become ready
// before creating the controlling HPA
// See https://bugzilla.redhat.com/show_bug.cgi?id=1885524
func (r *Reconciler) awaitEndpointDeploymentPods() error {

	// Check that all deployment pods are available
	availablePods := r.DeploymentEndpoint.Status.AvailableReplicas
	desiredPods := r.DeploymentEndpoint.Status.Replicas
	if availablePods == 0 || availablePods != desiredPods {
		return errors.New("not enough available replicas in endpoint deployment")
	}

	// Check that deployment is ready
	for _, condition := range r.DeploymentEndpoint.Status.Conditions {
		if condition.Status != "True" {
			return errors.New("endpoint deployment is not ready")
		}
	}

	return nil
}

// ReconcileHPAEndpoint reconcile the endpoint's HPA and report the configuration
// back to the noobaa core
func (r *Reconciler) ReconcileHPAEndpoint() error {
	// Wait for the the endpoint deployment to become ready
	// only if HPA was not created yet

	if err := r.awaitEndpointDeploymentPods(); err != nil {
		return err
	}

	if err := r.reconcileAutoscaler(); err != nil {
		return err
	}
	return r.updateNoobaaEndpoint()

}

func (r *Reconciler) updateNoobaaEndpoint() error {

	min, max := r.getEndpointMinMaxCount()

	region := ""
	if r.NooBaa.Spec.Region != nil {
		region = *r.NooBaa.Spec.Region
	}

	return r.NBClient.UpdateEndpointGroupAPI(nb.UpdateEndpointGroupParams{
		GroupName: fmt.Sprint(r.NooBaa.UID),
		IsRemote:  r.JoinSecret != nil,
		Region:    region,
		EndpointRange: nb.IntRange{
			Min: min,
			Max: max,
		},
	})
}

// RegisterToCluster registers the noobaa client with the noobaa cluster
func (r *Reconciler) RegisterToCluster() error {
	// Skip if joining another NooBaa
	if r.JoinSecret != nil {
		return nil
	}

	return r.NBClient.RegisterToCluster()
}

// ReconcileDefaultNamespaceStore checks if the default NSFS pvc exists or not
// and attempts to create default NSFS namespacestore using NSFS pvc which in turn uses
// spectrum scale storage class.
func (r *Reconciler) ReconcileDefaultNamespaceStore() error {
	// Skip if joining another NooBaa
	if r.JoinSecret != nil {
		return nil
	}

	log := r.Logger.WithField("func", "ReconcileDefaultNamespaceStore")

	if r.DefaultNsfsPvc.UID == "" {
		log.Infof("PVC %s does not  exist. skipping Reconcile %s", r.DefaultNsfsPvc.Name, r.DefaultNamespaceStore.Name)
		return nil
	}

	util.KubeCheck(r.DefaultNamespaceStore)

	if r.DefaultNamespaceStore.UID != "" {
		log.Infof("NamespaceStore %s already exists. skipping Reconcile", r.DefaultNamespaceStore.Name)
		return nil
	}

	r.DefaultNamespaceStore.Spec.Type = nbv1.NSStoreTypeNSFS
	r.DefaultNamespaceStore.Spec.NSFS = &nbv1.NSFSSpec{}
	r.DefaultNamespaceStore.Spec.NSFS.PvcName = r.DefaultNsfsPvc.Name
	r.DefaultNamespaceStore.Spec.NSFS.SubPath = ""

	r.Own(r.DefaultNamespaceStore)

	if err := r.Client.Create(r.Ctx, r.DefaultNamespaceStore); err != nil {
		log.Errorf("got error on DefaultNamespaceStore creation. error: %v", err)
		return err
	}
	return nil
}

// ReconcileDefaultNsfsPvc checks if the noobaa is running on Fusion HCI with
// spectrum scale and attempts to create default PVC for nsfs using spectrum scale
// storage class.
func (r *Reconciler) ReconcileDefaultNsfsPvc() error {
	// Skip if joining another NooBaa
	if r.JoinSecret != nil {
		return nil
	}

	// Check if ODF is installed on Fusion HCI cluster with spectrum scale.
	if !util.IsFusionHCIWithScale() {
		return nil
	}
	r.Logger.Info("IBM Fusion HCI with Spectrum Scale detected.")
	log := r.Logger.WithField("func", "ReconcileDefaultNsfsPvc")

	util.KubeCheck(r.DefaultNsfsPvc)

	if r.DefaultNsfsPvc.UID != "" {
		log.Infof("DefaultNsfsPvc %s already exists. skipping Reconcile", r.DefaultNsfsPvc.Name)
		return nil
	}

	if r.NooBaa.Spec.ManualDefaultBackingStore {
		r.Logger.Info("ManualDefaultBackingStore is true, Skip Reconciling default nsfs pvc")
		return nil
	}

	var sc = "ibm-spectrum-scale-csi-storageclass-version2"
	defaultPVCSize := int64(30) * 1024 * 1024 * 1024 // 30GB
	r.DefaultNsfsPvc.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}
	r.DefaultNsfsPvc.Spec.Resources.Requests.Storage()
	r.DefaultNsfsPvc.Spec.Resources.Requests[corev1.ResourceStorage] = *resource.NewQuantity(defaultPVCSize, resource.BinarySI)
	r.DefaultNsfsPvc.Spec.StorageClassName = &sc

	r.Own(r.DefaultNsfsPvc)

	if err := r.Client.Create(r.Ctx, r.DefaultNsfsPvc); err != nil {
		log.Errorf("got error on DefaultNsfsPvc creation. error: %v", err)
		return err
	}
	return nil
}

// ReconcileDefaultBackingStore attempts to get credentials to cloud storage using the cloud-credentials operator
// and use it for the default backing store
func (r *Reconciler) ReconcileDefaultBackingStore() error {
	r.defaultBackingStoreCreationDeadline = time.Time{}
	// Skip if joining another NooBaa
	if r.JoinSecret != nil {
		return nil
	}

	log := r.Logger.WithField("func", "ReconcileDefaultBackingStore")

	// Check if ODF is installed on Fusion HCI cluster with spectrum scale.
	if util.IsFusionHCIWithScale() {
		r.Logger.Info("IBM Fusion HCI with Spectrum Scale detected. Not creating Default Backing Store.")
		return nil
	}

	util.KubeCheck(r.DefaultBackingStore)
	// backing store already exists - we can skip
	// TODO: check if there are any changes to reconcile
	if r.DefaultBackingStore.UID != "" {
		log.Infof("Backing store %s already exists. skipping ReconcileCloudCredentials", r.DefaultBackingStore.Name)
		return nil
	}
	// If default backing store is disabled
	if r.NooBaa.Spec.ManualDefaultBackingStore {
		r.Logger.Info("ManualDefaultBackingStore is true, Skip Reconciling Backing Store Creation")
		return nil
	}
	if r.CephObjectStoreUser.UID != "" {
		log.Infof("CephObjectStoreUser %q created. Creating default backing store on ceph objectstore", r.CephObjectStoreUser.Name)
		if err := r.prepareCephBackingStore(); err != nil {
			return err
		}
	} else if r.AWSCloudCreds.UID != "" {
		log.Infof("CredentialsRequest %q created. Creating default backing store on AWS objectstore", r.AWSCloudCreds.Name)
		if err := r.prepareAWSBackingStore(); err != nil {
			return err
		}
	} else if r.AzureCloudCreds.UID != "" {
		log.Infof("CredentialsRequest %q created. Creating default backing store on Azure objectstore", r.AzureCloudCreds.Name)
		if err := r.prepareAzureBackingStore(); err != nil {
			return err
		}
	} else if r.GCPCloudCreds.UID != "" {
		log.Infof("CredentialsRequest %q created.  creating default backing store on GCP objectstore", r.GCPCloudCreds.Name)
		if err := r.prepareGCPBackingStore(); err != nil {
			return err
		}
	} else if r.IBMCosBucketCreds.UID != "" {
		log.Infof("IBM objectstore credentials %q created. Creating default backing store on IBM objectstore", r.IBMCosBucketCreds.Name)
		if err := r.prepareIBMBackingStore(); err != nil {
			return err
		}
	} else {
		creationDeadline := r.NooBaa.CreationTimestamp.Add(2 * time.Minute)
		if time.Now().Before(creationDeadline) {
			// Passing the age threshold emits no event. Ensure creation is
			// attempted again even if the rest of configuration succeeds.
			r.defaultBackingStoreCreationDeadline = creationDeadline
			return nil
		}
		if err := r.preparePVPoolBackingStore(); err != nil {
			return err
		}
	}

	r.Own(r.DefaultBackingStore)
	if err := r.Client.Create(r.Ctx, r.DefaultBackingStore); err != nil {
		log.Errorf("got error on DefaultBackingStore creation. error: %v", err)
		return err
	}
	return nil
}

func (r *Reconciler) preparePVPoolBackingStore() error {

	// create backing store
	defaultPVSize := int64(50) * 1024 * 1024 * 1024 // 50GB
	existingVolumes := 0
	if r.DefaultBackingStore.Spec.PVPool != nil {
		existingVolumes = r.DefaultBackingStore.Spec.PVPool.NumVolumes
	}
	r.DefaultBackingStore.Spec.Type = nbv1.StoreTypePVPool
	r.DefaultBackingStore.Spec.PVPool = &nbv1.PVPoolSpec{}
	r.DefaultBackingStore.Spec.PVPool.NumVolumes = getPVPoolNumVolumes(r.NooBaa, existingVolumes)
	r.DefaultBackingStore.Spec.PVPool.VolumeResources = &corev1.VolumeResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceStorage: *resource.NewQuantity(defaultPVSize, resource.BinarySI),
		},
	}
	if r.NooBaa.Spec.PVPoolDefaultStorageClass != nil {
		r.DefaultBackingStore.Spec.PVPool.StorageClass = *r.NooBaa.Spec.PVPoolDefaultStorageClass
	} else {
		storageClassName, err := findLocalStorageClass()
		if err != nil {
			r.Logger.Errorf("got error finding a default/local storage class. error: %v", err)
			return err
		}
		r.DefaultBackingStore.Spec.PVPool.StorageClass = storageClassName
	}
	return nil
}

func (r *Reconciler) defaultBSCreationTimedout(timestampCreation time.Time) bool {
	minutesSinceCreation := time.Since(timestampCreation).Minutes()
	return minutesSinceCreation > float64(minutesToWaitForDefaultBSCreation)
}

func (r *Reconciler) fallbackToPVPoolWithEvent(backingStoreType nbv1.StoreType, secretName string) error {
	message := fmt.Sprintf("Failed to create default backingstore with type %s by %d minutes, "+
		"fallback to create %s backingstore",
		backingStoreType, minutesToWaitForDefaultBSCreation, nbv1.StoreTypePVPool)
	additionalInfoForLogs := fmt.Sprintf(" (could not get Secret %s).", secretName)
	r.Logger.Info(message + additionalInfoForLogs)
	r.Recorder.Eventf(r.NooBaa, nil, corev1.EventTypeWarning, "DefaultBackingStoreFailure", "DefaultBackingStoreFailure", message)
	if err := r.preparePVPoolBackingStore(); err != nil {
		return err
	}
	return nil
}

func (r *Reconciler) prepareAWSBackingStore() error {
	// after we have cloud credential request, wait for credentials secret
	secretName := r.AWSCloudCreds.Spec.SecretRef.Name
	cloudCredsSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: r.AWSCloudCreds.Spec.SecretRef.Namespace,
		},
	}

	util.KubeCheck(cloudCredsSecret)
	if cloudCredsSecret.UID == "" {
		// TODO: we need to figure out why secret is not created, and react accordingly
		// e.g. maybe we are running on azure but our CredentialsRequest is for AWS
		r.Logger.Infof("Secret %q was not created yet by cloud-credentials operator. retry on next reconcile..", secretName)

		// in case we have a cred request but we do not get a secret
		if r.defaultBSCreationTimedout(r.AWSCloudCreds.CreationTimestamp.Time) {
			return r.fallbackToPVPoolWithEvent(nbv1.StoreTypeAWSS3, secretName)
		}
		return fmt.Errorf("cloud credentials secret %q is not ready yet", secretName)
	}
	r.Logger.Infof("Secret %s was created successfully by cloud-credentials operator", secretName)

	// create the actual S3 bucket
	region, err := util.GetAWSRegion()
	if err != nil {
		r.Recorder.Eventf(r.NooBaa, nil, corev1.EventTypeWarning, "DefaultBackingStoreFailure", "DefaultBackingStoreFailure",
			"Failed to get AWSRegion. using	 us-east-1 as the default region. %q", err)
		region = "us-east-1"
	}
	r.Logger.Infof("identified aws region %s", region)
	awsHTTPClient := &http.Client{
		Transport: util.GlobalCARefreshingTransport,
		Timeout:   10 * time.Second,
	}
	var s3Config aws.Config
	if r.IsAWSSTSCluster { // handle STS case first
		// get credentials
		if len(cloudCredsSecret.StringData[credentialsKey]) == 0 {
			return fmt.Errorf("invalid secret for aws sts credentials (should contain %s under data)",
				credentialsKey)
		}
		data := cloudCredsSecret.StringData[credentialsKey]
		info, err := r.getInfoFromAwsStsSecret(data)
		if err != nil {
			return fmt.Errorf("could not get the credentials from the aws sts secret %v", err)
		}
		roleARNInput := info["role_arn"]
		webIdentityTokenPathInput := info["web_identity_token_file"]
		r.Logger.Info("Initiating a Session with AWS")
		// STS uses regional endpoints by default when Region is set (v2 UseGlobalEndpoint defaults to false).
		stsClient := sts.NewFromConfig(aws.Config{
			Region:     region,
			HTTPClient: awsHTTPClient,
		})
		r.Logger.Infof("AssumeRoleWithWebIdentityInput, roleARN = %s webIdentityTokenPath = %s, ",
			roleARNInput, webIdentityTokenPathInput)
		webIdentityTokenPathOutput, err := os.ReadFile(webIdentityTokenPathInput)
		if err != nil {
			return fmt.Errorf("could not read WebIdentityToken from path %s, %v",
				webIdentityTokenPathInput, err)
		}
		WebIdentityToken := string(webIdentityTokenPathOutput)
		input := &sts.AssumeRoleWithWebIdentityInput{
			RoleArn:          aws.String(roleARNInput),
			RoleSessionName:  aws.String(r.AWSSTSRoleSessionName),
			WebIdentityToken: aws.String(WebIdentityToken),
		}
		result, err := stsClient.AssumeRoleWithWebIdentity(context.TODO(), input)
		if err != nil {
			return fmt.Errorf("could not use AWS AssumeRoleWithWebIdentity with role name %s and web identity token file %s, %v",
				roleARNInput, webIdentityTokenPathInput, err)
		}
		s3Config = aws.Config{
			Credentials: credentials.NewStaticCredentialsProvider(
				*result.Credentials.AccessKeyId,
				*result.Credentials.SecretAccessKey,
				*result.Credentials.SessionToken,
			),
			HTTPClient: awsHTTPClient,
			Region:     region,
		}
	} else { // handle AWS long-lived credentials (not STS)
		s3Config = aws.Config{
			Credentials: credentials.NewStaticCredentialsProvider(
				cloudCredsSecret.StringData["aws_access_key_id"],
				cloudCredsSecret.StringData["aws_secret_access_key"],
				"",
			),
			HTTPClient: awsHTTPClient,
			Region:     region,
		}
	}

	bucketName := r.DefaultBackingStore.Spec.AWSS3.TargetBucket
	if err := r.createS3BucketForBackingStore(s3Config, bucketName, false); err != nil {
		return err
	}

	// create backing store
	r.DefaultBackingStore.Spec.Type = nbv1.StoreTypeAWSS3
	r.DefaultBackingStore.Spec.AWSS3.Secret.Name = cloudCredsSecret.Name
	r.DefaultBackingStore.Spec.AWSS3.Secret.Namespace = cloudCredsSecret.Namespace
	r.DefaultBackingStore.Spec.AWSS3.Region = region
	return nil
}

func (r *Reconciler) prepareAzureBackingStore() error {
	// after we have cloud credential request, wait for credentials secret
	secretName := r.AzureCloudCreds.Spec.SecretRef.Name
	cloudCredsSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: r.AzureCloudCreds.Spec.SecretRef.Namespace,
		},
	}

	util.KubeCheck(cloudCredsSecret)
	if cloudCredsSecret.UID == "" {
		// TODO: we need to figure out why secret is not created, and react accordingly
		// e.g. maybe we are running on AWS but our CredentialsRequest is for Azure
		r.Logger.Infof("Secret %q was not created yet by cloud-credentials operator. retry on next reconcile..", secretName)

		// in case we have a cred request but we do not get a secret
		if r.defaultBSCreationTimedout(r.AzureCloudCreds.CreationTimestamp.Time) {
			return r.fallbackToPVPoolWithEvent(nbv1.StoreTypeAzureBlob, secretName)
		}
		return fmt.Errorf("cloud credentials secret %q is not ready yet", secretName)
	}
	r.Logger.Infof("Secret %s was created successfully by cloud-credentials operator", secretName)
	util.SecretResetStringDataFromData(r.AzureContainerCreds)

	util.KubeCheck(r.AzureContainerCreds)
	if r.AzureContainerCreds.UID == "" {
		// AzureContainerCreds does not exist. create one
		r.Logger.Info("Creating AzureContainerCreds secret")
		r.AzureContainerCreds.StringData = map[string]string{}
		r.AzureContainerCreds.StringData = cloudCredsSecret.StringData
		if r.IsAzureSTSCluster {
			// User-provided STS fields on default backing store; ClientId required, others optional on spec.
			az := r.DefaultBackingStore.Spec.AzureBlob
			r.AzureContainerCreds.StringData["azure_client_id"] = *az.ClientId
			r.AzureContainerCreds.StringData["azure_tenant_id"] = derefAzureBlobString(az.TenantId)
			r.AzureContainerCreds.StringData["azure_subscription_id"] = derefAzureBlobString(az.SubscriptionId)
			r.AzureContainerCreds.StringData["azure_resourcegroup"] = derefAzureBlobString(az.ResourcegroupId)
		}
		r.Own(r.AzureContainerCreds)
		if err := r.Client.Create(r.Ctx, r.AzureContainerCreds); err != nil {
			return fmt.Errorf("got error on AzureContainerCreds creation. error: %v", err)
		}
	}
	r.Logger.Infof("Secret %s was created successfully", r.AzureContainerCreds.Name)

	var azureGroupName = r.AzureContainerCreds.StringData["azure_resourcegroup"]

	if r.AzureContainerCreds.StringData["AccountName"] == "" {
		var azureAccountName = strings.ToLower(randname.GenerateWithPrefix("noobaaaccount", 5))
		_, err := r.CreateStorageAccount(azureAccountName, azureGroupName)
		if err != nil {
			return err
		}
		r.Logger.Infof("Azure backingStore storage account %s was created successfully", azureAccountName)
		r.AzureContainerCreds.StringData["AccountName"] = azureAccountName
	}

	if r.AzureContainerCreds.StringData["AccountKey"] == "" {
		var azureAccountName = r.AzureContainerCreds.StringData["AccountName"]
		key, err := r.getAccountPrimaryKey(azureAccountName, azureGroupName)
		if err != nil {
			return err
		}
		r.AzureContainerCreds.StringData["AccountKey"] = key
	}
	azureContainerName := r.AzureContainerCreds.StringData["targetBlobContainer"]
	if azureContainerName == "" {
		azureContainerName = strings.ToLower(randname.GenerateWithPrefix("noobaacontainer", 5))
		_, err := r.CreateContainer(r.AzureContainerCreds.StringData["AccountName"], azureGroupName, azureContainerName)
		if err != nil {
			return err
		}
		r.Logger.Infof("Azure backingStore target BlobContainer %s was created successfully", azureContainerName)
		r.AzureContainerCreds.StringData["targetBlobContainer"] = azureContainerName
	}

	if errUpdate := r.Client.Update(r.Ctx, r.AzureContainerCreds); errUpdate != nil {
		return fmt.Errorf("got error on AzureContainerCreds update. error: %v", errUpdate)
	}

	// create common backingstore for Azure STS and non STS deployments
	r.DefaultBackingStore.Spec.AzureBlob.Secret = corev1.SecretReference{
		Name:      r.AzureContainerCreds.Name,
		Namespace: r.AzureContainerCreds.Namespace,
	}
	r.DefaultBackingStore.Spec.Type = nbv1.StoreTypeAzureBlob
	r.DefaultBackingStore.Spec.AzureBlob.TargetBlobContainer = azureContainerName
	return nil
}

func (r *Reconciler) prepareGCPBackingStore() error {
	secretName := r.GCPCloudCreds.Spec.SecretRef.Name
	cloudCredsSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: r.GCPCloudCreds.Spec.SecretRef.Namespace,
		},
	}

	util.KubeCheck(cloudCredsSecret)
	if cloudCredsSecret.UID == "" {
		// TODO: we need to figure out why secret is not created, and react accordingly
		// e.g. maybe we are running on AWS but our CredentialsRequest is for GCP
		r.Logger.Infof("Secret %q was not created yet by cloud-credentials operator. retry on next reconcile..", secretName)

		// in case we have a cred request but we do not get a secret
		if r.defaultBSCreationTimedout(r.GCPCloudCreds.CreationTimestamp.Time) {
			return r.fallbackToPVPoolWithEvent(nbv1.StoreTypeGoogleCloudStorage, secretName)

		}
		return fmt.Errorf("cloud credentials secret %q is not ready yet", secretName)
	}
	r.Logger.Infof("Secret %s was created successfully by cloud-credentials operator", secretName)

	util.KubeCheck(r.GCPBucketCreds)
	if r.GCPBucketCreds.UID == "" {
		r.GCPBucketCreds.StringData = cloudCredsSecret.StringData
		r.Own(r.GCPBucketCreds)
		if err := r.Client.Create(r.Ctx, r.GCPBucketCreds); err != nil {
			return fmt.Errorf("got error on GCPBucketCreds creation. error: %v", err)
		}
	}
	credsJSON := cloudCredsSecret.StringData["service_account.json"]
	if credsJSON == "" {
		return fmt.Errorf("cloud credentials secret %q is missing service_account.json", secretName)
	}
	isExternalAccount, serviceAccountEmail, err := util.ParseGoogleCredentials(credsJSON)
	if err != nil {
		return fmt.Errorf("failed to parse GCP credentials from secret %q: %w", secretName, err)
	}
	if r.GCPBucketCreds.StringData == nil {
		r.Logger.Infof("Secret %q does not contain a map of StringData yet. retry on next reconcile...", secretName)
		return fmt.Errorf("cloud credentials secret %q is not ready yet (does not contain a map of StringData yet)", secretName)
	}
	if isExternalAccount {
		delete(r.GCPBucketCreds.StringData, util.GoogleServiceAccountPrivateKeyJson)
		r.GCPBucketCreds.StringData[util.GoogleCredentialsJson] = credsJSON
	} else {
		delete(r.GCPBucketCreds.StringData, util.GoogleCredentialsJson)
		r.GCPBucketCreds.StringData[util.GoogleServiceAccountPrivateKeyJson] = credsJSON
	}

	var bucketName string
	if isExternalAccount {
		projectID, err := util.GcpProjectIDFromServiceAccountEmail(serviceAccountEmail)
		if err != nil {
			return err
		}
		bucketName, err = r.createGCPBucketWithCredentialsJSON(credsJSON, projectID)
		if err != nil {
			return err
		}
	} else {
		authJSON := &gcpAuthJSON{}
		err := json.Unmarshal([]byte(credsJSON), authJSON)
		if err != nil {
			return fmt.Errorf("failed to parse service_account credentials: %w", err)
		}
		bucketName, err = r.createGCPBucketWithCredentialsJSON(credsJSON, authJSON.ProjectID)
		if err != nil {
			return err
		}
	}

	if errUpdate := r.Client.Update(r.Ctx, r.GCPBucketCreds); errUpdate != nil {
		return fmt.Errorf("got error on GCPBucketCreds update. error: %v", errUpdate)
	}
	// create backing store
	r.DefaultBackingStore.Spec.Type = nbv1.StoreTypeGoogleCloudStorage
	r.DefaultBackingStore.Spec.GoogleCloudStorage = &nbv1.GoogleCloudStorageSpec{
		TargetBucket: bucketName,
		Secret: corev1.SecretReference{
			Name:      r.GCPBucketCreds.Name,
			Namespace: r.GCPBucketCreds.Namespace,
		},
	}
	return nil
}

func (r *Reconciler) prepareIBMBackingStore() error {
	r.Logger.Info("Preparing backing store in IBM Cloud")
	secretName := r.IBMCosBucketCreds.Name

	var (
		endpoint string
		location string
	)

	util.KubeCheck(r.IBMCosBucketCreds)
	if r.IBMCosBucketCreds.UID == "" {
		r.Logger.Errorf("Cloud credentials secret %q is not ready yet", secretName)

		// in case it takes too long to have the secret
		if r.defaultBSCreationTimedout(r.IBMCosBucketCreds.CreationTimestamp.Time) {
			return r.fallbackToPVPoolWithEvent(nbv1.StoreTypeIBMCos, secretName)
		}
		return fmt.Errorf("Cloud credentials secret %q is not ready yet", secretName)
	}

	if val, ok := r.IBMCosBucketCreds.StringData["IBM_COS_Endpoint"]; ok {
		// Use the endpoint provided in the secret
		endpoint = val
		r.Logger.Infof("Endpoint provided in secret: %q", endpoint)
		if val, ok := r.IBMCosBucketCreds.StringData["IBM_COS_Location"]; ok {
			location = val
			r.Logger.Infof("Location provided in secret: %q", location)
		}
	} else {
		// Endpoint not provided in the secret, construct one based on the cluster's region
		// https://cloud.ibm.com/docs/cloud-object-storage?topic=cloud-object-storage-endpoints#endpoints
		region, err := util.GetIBMRegion()
		if err != nil {
			r.Logger.Errorf("Failed to get IBM Region. %q", err)
			return fmt.Errorf("Failed to get IBM Region")
		}
		r.Logger.Infof("Constructing endpoint for region: %q", region)
		// https://cloud.ibm.com/docs/cloud-object-storage?topic=cloud-object-storage-classes#classes-locationconstraint
		endpoint = fmt.Sprintf(ibmEndpoint, region)
		location = fmt.Sprintf(ibmLocation, region)
	}

	// AWS SDK v1 defaulted schemeless endpoints to https. v2 BaseEndpoint
	// requires a full URI, and url.Parse alone accepts hosts without a scheme.
	if !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}
	if _, err := url.Parse(endpoint); err != nil {
		r.Logger.Errorf("Invalid formate URL %q", endpoint)
		return fmt.Errorf("Invalid formate URL %q", endpoint)
	}

	r.Logger.Infof("IBM COS Endpoint: %s   LocationConstraint: %s", endpoint, location)

	var accessKeyID string
	if val, ok := r.IBMCosBucketCreds.StringData["IBM_COS_ACCESS_KEY_ID"]; ok {
		accessKeyID = val
	} else {
		r.Logger.Errorf("Missing IBM_COS_ACCESS_KEY_ID in the secret")
		return fmt.Errorf("Missing IBM_COS_ACCESS_KEY_ID in the secret")
	}

	var secretAccessKey string
	if val, ok := r.IBMCosBucketCreds.StringData["IBM_COS_SECRET_ACCESS_KEY"]; ok {
		secretAccessKey = val
	} else {
		r.Logger.Errorf("Missing IBM_COS_SECRET_ACCESS_KEY in the secret")
		return fmt.Errorf("Missing IBM_COS_SECRET_ACCESS_KEY in the secret")
	}

	bucketName := r.generateBackingStoreTargetName()
	r.Logger.Infof("IBM COS Bucket Name: %s", bucketName)

	s3Config := aws.Config{
		BaseEndpoint: aws.String(endpoint),
		Credentials: credentials.NewStaticCredentialsProvider(
			accessKeyID,
			secretAccessKey,
			"",
		),
		HTTPClient: &http.Client{
			Transport: util.GlobalCARefreshingTransport,
			Timeout:   10 * time.Second,
		},
		Region: location,
		// Keep WhenRequired so a future switch to config.LoadDefaultConfig does not
		// enable CRC32/aws-chunked checksums that break S3-compatible endpoints.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	}
	if err := r.createS3BucketForBackingStore(s3Config, bucketName, true); err != nil {
		return err
	}
	r.Logger.Infof("Created bucket: %s", bucketName)

	// create backing store
	r.DefaultBackingStore.Spec.Type = nbv1.StoreTypeIBMCos
	r.DefaultBackingStore.Spec.IBMCos = &nbv1.IBMCosSpec{
		TargetBucket: bucketName,
		Secret: corev1.SecretReference{
			Name:      secretName,
			Namespace: r.IBMCosBucketCreds.Namespace,
		},
		Endpoint:         endpoint,
		SignatureVersion: nbv1.S3SignatureVersionV2,
	}
	return nil
}

func (r *Reconciler) createGCPBucketWithCredentialsJSON(credentialsJSON, projectID string) (string, error) {
	bucketName := strings.ToLower(randname.GenerateWithPrefix("noobaabucket", 5))
	ctx := context.Background()
	gcpclient, err := storage.NewClient(ctx, option.WithAuthCredentialsJSON(option.ServiceAccount, []byte(credentialsJSON)))
	if err != nil {
		r.Logger.Errorf("got error creating GCP storage client. error: %v", err)
		return "", err
	}
	if err := r.createGCPBucketForBackingStore(gcpclient, projectID, bucketName); err != nil {
		return "", err
	}
	return bucketName, nil
}

func (r *Reconciler) createGCPBucketForBackingStore(client *storage.Client, projectID, bucketName string) error {
	// [START create_bucket]
	ctx := context.Background()

	ctx, cancel := context.WithTimeout(ctx, time.Second*30)
	defer cancel()
	if err := client.Bucket(bucketName).Create(ctx, projectID, nil); err != nil {
		r.Logger.Errorf("got error when trying to create bucket %s. error: %v", bucketName, err)
		return err
	}
	// [END create_bucket]
	return nil
}

func (r *Reconciler) prepareCephBackingStore() error {
	objectStoreUserName := r.CephObjectStoreUser.Name
	util.KubeCheck(r.CephObjectStoreUser)
	if r.CephObjectStoreUser.UID == "" || r.CephObjectStoreUser.Status.Phase != "Ready" {
		r.Logger.Infof("Ceph objectstore user %q is not ready. retry on next reconcile..", objectStoreUserName)

		// in case it takes too long to have CephObjectStoreUser
		if r.defaultBSCreationTimedout(r.CephObjectStoreUser.CreationTimestamp.Time) {
			return r.fallbackToPVPoolWithEvent(nbv1.StoreTypeS3Compatible, objectStoreUserName)
		}
		return fmt.Errorf("Ceph objectstore user %q is not ready", objectStoreUserName)
	}

	secretName := r.CephObjectStoreUser.Status.Info["secretName"]
	if secretName == "" {
		return util.NewPersistentError("InvalidCephObjectStoreUser",
			"Ceph objectstore user is ready but a secret name was not provided")
	}

	// get access\secret keys from user secret
	cephObjectStoreUserSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: options.Namespace,
		},
	}
	util.KubeCheck(cephObjectStoreUserSecret)
	if cephObjectStoreUserSecret.UID == "" {
		r.Logger.Infof("Ceph objectstore user secret %q was not created yet. retry on next reconcile..", secretName)

		// in case it takes too long to have cephObjectStoreUserSecret
		if r.defaultBSCreationTimedout(cephObjectStoreUserSecret.CreationTimestamp.Time) {
			return r.fallbackToPVPoolWithEvent(nbv1.StoreTypeS3Compatible, secretName)
		}
		return fmt.Errorf("Ceph objectstore user secret %q is not ready yet", secretName)
	}

	endpoint := cephObjectStoreUserSecret.StringData["Endpoint"]
	// AWS SDK v1 defaulted schemeless endpoints to https. v2 BaseEndpoint
	// requires a full URI.
	if !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}
	r.Logger.Infof("Will connect to RGW at %q", endpoint)

	region := "us-east-1"
	client := &http.Client{
		Transport: util.InsecureHTTPTransport,
		Timeout:   10 * time.Second,
	}
	if r.ApplyCAsToPods != "" {
		client.Transport = util.GlobalCARefreshingTransport
	}

	s3Config := aws.Config{
		Credentials: credentials.NewStaticCredentialsProvider(
			cephObjectStoreUserSecret.StringData["AccessKey"],
			cephObjectStoreUserSecret.StringData["SecretKey"],
			"",
		),
		BaseEndpoint: aws.String(endpoint),
		Region:       region,
		HTTPClient:   client,
		// Keep WhenRequired so a future switch to config.LoadDefaultConfig does not
		// enable CRC32/aws-chunked checksums that break S3-compatible endpoints.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	}

	bucketName := r.generateBackingStoreTargetName()
	if err := r.createS3BucketForBackingStore(s3Config, bucketName, true); err != nil {
		return err
	}

	// create backing store
	if r.DefaultBackingStore.Annotations == nil {
		r.DefaultBackingStore.Annotations = map[string]string{}
	}
	r.DefaultBackingStore.Annotations["rgw"] = ""
	r.DefaultBackingStore.Spec.Type = nbv1.StoreTypeS3Compatible
	r.DefaultBackingStore.Spec.S3Compatible = &nbv1.S3CompatibleSpec{
		Secret:           corev1.SecretReference{Name: secretName, Namespace: options.Namespace},
		TargetBucket:     bucketName,
		Endpoint:         endpoint,
		SignatureVersion: nbv1.S3SignatureVersionV4,
	}

	return nil
}

func (r *Reconciler) generateBackingStoreTargetName() string {
	tsMilli := strconv.FormatInt(time.Now().UnixNano()/int64(time.Millisecond), 10)
	name := "nb." + tsMilli
	if r.RouteMgmt.Spec.Host != "" {
		suffix := ""
		hostItems := strings.Split(r.RouteMgmt.Spec.Host, ".")
		for i := len(hostItems) - 1; i >= 0; i-- {
			hostItem := strings.Trim(hostItems[i], "-.")
			if len(name)+1+len(hostItem)+1+len(suffix) > 63 {
				break
			}
			suffix = hostItem + "." + suffix
		}
		name += "." + suffix
	}
	// make sure the name is ended with a valid charecter
	name = strings.Trim(name, "-.")

	// if for some reason the bucket name is not valid then fallback to nb.timestamp
	if !util.IsValidS3BucketName(name) {
		oldName := name
		name = "nb." + tsMilli
		logrus.Warnf("generated bucket name (%s) is invalid. falling back to (%s)", oldName, name)
	}
	return name
}

// ReconcileDefaultBucketClass creates the default bucket class
func (r *Reconciler) ReconcileDefaultBucketClass() error {
	// Skip if joining another NooBaa
	if r.JoinSecret != nil {
		return nil
	}

	util.KubeCheck(r.DefaultBucketClass)
	if r.DefaultBucketClass.UID != "" {
		return nil
	}

	if util.KubeCheck(r.DefaultNamespaceStore) {
		r.DefaultBucketClass.Spec.NamespacePolicy = &nbv1.NamespacePolicy{
			Type: nbv1.NSBucketClassTypeSingle,
			Single: &nbv1.SingleNamespacePolicy{
				Resource: r.DefaultNamespaceStore.Name,
			},
		}
	} else {
		r.DefaultBucketClass.Spec.PlacementPolicy = &nbv1.PlacementPolicy{
			Tiers: []nbv1.Tier{{
				BackingStores: []nbv1.BackingStoreName{
					r.DefaultBackingStore.Name,
				},
			}},
		}
	}

	r.Own(r.DefaultBucketClass)

	err := r.Client.Create(r.Ctx, r.DefaultBucketClass)
	if err != nil {
		return err
	}

	return nil
}

// ReconcileOBCStorageClass reconciles default OBC storage class for the system
func (r *Reconciler) ReconcileOBCStorageClass() error {
	// Skip if joining another NooBaa
	if r.JoinSecret != nil {
		return nil
	}

	util.KubeCheck(r.OBCStorageClass)
	if r.OBCStorageClass.UID != "" {
		return nil
	}

	r.OBCStorageClass.Parameters = map[string]string{
		"bucketclass": r.DefaultBucketClass.Name,
	}

	err := r.Client.Create(r.Ctx, r.OBCStorageClass)
	if err != nil {
		return err
	}

	return nil
}

// getInfoFromAwsStsSecret would return map with keys of role_arn and web_identity_token_file and their values
// After decoding this field should see structure:
// [default]
// sts_regional_endpoints = regional
// role_arn = arn:aws:iam::>account-id>:role/<role-name>
// web_identity_token_file = /var/run/secrets/openshift/serviceaccount/token
func (r *Reconciler) getInfoFromAwsStsSecret(data string) (map[string]string, error) {
	lines := strings.Split(data, "\n")

	result := make(map[string]string)
	lines = lines[2:]
	for _, pair := range lines {
		kv := strings.Split(pair, " =")
		if len(kv) != 2 {
			r.Logger.Errorf("invalid key-value pair: %s", pair)
		}
		key := strings.TrimSpace(kv[0])
		value := strings.TrimSpace(kv[1])
		result[key] = value
	}
	return result, nil
}

func (r *Reconciler) createS3BucketForBackingStore(s3Config aws.Config, bucketName string, usePathStyle bool) error {
	s3Client := s3.NewFromConfig(s3Config, func(o *s3.Options) {
		o.UsePathStyle = usePathStyle
	})

	r.Logger.Infof("creating bucket %s", bucketName)
	// AWS SDK v1 auto-populated LocationConstraint from the session region for
	// non-us-east-1 CreateBucket calls. v2 does not, so set it explicitly.
	bucketInput := &s3.CreateBucketInput{Bucket: &bucketName}
	if s3Config.Region != "" && s3Config.Region != "us-east-1" {
		bucketInput.CreateBucketConfiguration = &s3types.CreateBucketConfiguration{
			LocationConstraint: s3types.BucketLocationConstraint(s3Config.Region),
		}
	}
	createBucketOutput, err := s3Client.CreateBucket(context.TODO(), bucketInput)
	if err != nil {
		var alreadyOwned *s3types.BucketAlreadyOwnedByYou
		if errors.As(err, &alreadyOwned) {
			r.Logger.Infof("bucket was already created. continuing")
		} else {
			r.Logger.Errorf("got error when trying to create bucket %s. error: %v", bucketName, err)
			return err
		}
	} else {
		r.Logger.Infof("Successfully created bucket %s. result = %v", bucketName, createBucketOutput)
	}
	return nil
}

// ReconcilePrometheusRule reconciles prometheus rule
func (r *Reconciler) ReconcilePrometheusRule() error {
	// Skip if joining another NooBaa
	if r.JoinSecret != nil {
		return nil
	}

	return r.ReconcileObjectOptional(r.PrometheusRule, r.SetDesiredPrometheusRule)
}

// SetDesiredPrometheusRule sets the rules from the bundle, so alert changes also reach existing rules
func (r *Reconciler) SetDesiredPrometheusRule() error {
	desired := util.KubeObject(bundle.File_deploy_internal_prometheus_rules_yaml).(*monitoringv1.PrometheusRule)
	r.PrometheusRule.Spec = desired.Spec
	return nil
}

// ApplyMonitoringLabels function adds the name of the resource that manages
// noobaa, as a label on the noobaa metrics
func (r *Reconciler) ApplyMonitoringLabels(serviceMonitor *monitoringv1.ServiceMonitor) {
	if r.NooBaa.Spec.Labels != nil {
		if monitoringLabels, ok := r.NooBaa.Spec.Labels["monitoring"]; ok {
			if managedBy, ok := monitoringLabels["noobaa.io/managedBy"]; ok {
				relabelConfig := monitoringv1.RelabelConfig{
					TargetLabel: "managedBy",
					Replacement: &managedBy,
				}
				serviceMonitor.Spec.Endpoints[0].RelabelConfigs = append(
					serviceMonitor.Spec.Endpoints[0].RelabelConfigs, relabelConfig)
			} else {
				r.Logger.Info("noobaa.io/managedBy not specified in monitoring labels")
			}
		} else {
			r.Logger.Info("monitoring labels not specified")
		}
	}
}

// ReconcileServiceMonitors reconciles service monitors
func (r *Reconciler) ReconcileServiceMonitors() error {
	// Skip if joining another NooBaa
	if r.JoinSecret != nil {
		return nil
	}

	r.ApplyMonitoringLabels(r.ServiceMonitorMgmt)

	if err := r.ReconcileObjectOptional(r.ServiceMonitorMgmt, r.setDesiredServiceMonitorMgmt); err != nil {
		return err
	}
	if err := r.ReconcileObjectOptional(r.ServiceMonitorS3, r.setDesiredServiceMonitorS3); err != nil {
		return err
	}
	r.ApplyMonitoringLabels(r.ServiceMonitorBgWorkers)
	if err := r.ReconcileObjectOptional(r.ServiceMonitorBgWorkers, r.setDesiredServiceMonitorBgWorkers); err != nil {
		return err
	}
	return nil
}

// setDesiredServiceMonitorBgWorkers scrapes BG worker metrics over HTTPS.
// The process serves them at / with the bg-workers serving certificate.
func (r *Reconciler) setDesiredServiceMonitorBgWorkers() error {
	for i := range r.ServiceMonitorBgWorkers.Spec.Endpoints {
		r.ServiceMonitorBgWorkers.Spec.Endpoints[i].Path = "/"
	}
	r.setServiceMonitorEndpointsToHTTPS(r.ServiceMonitorBgWorkers.Spec.Endpoints, "metrics-https")
	r.setServiceMonitorAuthorization(r.ServiceMonitorBgWorkers.Spec.Endpoints)
	r.setServiceMonitorTLSConfig(r.ServiceMonitorBgWorkers.Spec.Endpoints, r.ServiceBgWorkers.Name)
	r.setServiceMonitorKeepReadyPodRelabel(r.ServiceMonitorBgWorkers.Spec.Endpoints)
	return nil
}

// setDesiredServiceMonitorMgmt set authorization and TLS config for management ServiceMonitor
func (r *Reconciler) setDesiredServiceMonitorMgmt() error {
	r.setServiceMonitorEndpointsToHTTPS(r.ServiceMonitorMgmt.Spec.Endpoints, "mgmt-https")
	r.setServiceMonitorAuthorization(r.ServiceMonitorMgmt.Spec.Endpoints)
	r.setServiceMonitorTLSConfig(r.ServiceMonitorMgmt.Spec.Endpoints, r.ServiceMgmt.Name)
	r.setServiceMonitorKeepReadyPodRelabel(r.ServiceMonitorMgmt.Spec.Endpoints)
	return nil
}

// setDesiredServiceMonitorS3 set authorization and TLS config for s3 ServiceMonitor
func (r *Reconciler) setDesiredServiceMonitorS3() error {
	r.setServiceMonitorEndpointsToHTTPS(r.ServiceMonitorS3.Spec.Endpoints, "metrics-https")
	r.setServiceMonitorAuthorization(r.ServiceMonitorS3.Spec.Endpoints)
	r.setServiceMonitorTLSConfig(r.ServiceMonitorS3.Spec.Endpoints, r.ServiceS3.Name)
	return nil
}

// setServiceMonitorEndpointsToHTTPS updates all endpoints to use the given HTTPS
// port name and sets the scheme to "https", ensuring upgrades from HTTP work correctly.
func (r *Reconciler) setServiceMonitorEndpointsToHTTPS(endpoints []monitoringv1.Endpoint, portName string) {
	schemeHTTPS := monitoringv1.SchemeHTTPS
	for i := range endpoints {
		endpoints[i].Port = portName
		endpoints[i].Scheme = &schemeHTTPS
	}
}

// setServiceMonitorAuthorization set authorization to both management and s3 ServiceMonitor
func (r *Reconciler) setServiceMonitorAuthorization(endpoints []monitoringv1.Endpoint) {
	for i := range endpoints {
		endpoints[i].Authorization = &monitoringv1.SafeAuthorization{
			Type: "Bearer",
			Credentials: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: r.SecretMetricsAuth.Name,
				},
				Key: metricsAuthKey,
			},
		}
	}
}

// setServiceMonitorKeepReadyPodRelabel adds a keep-on-pod-ready relabel to each endpoint
// if missing. Core HA standbys stay Running but never Ready and do not serve /metrics.
func (r *Reconciler) setServiceMonitorKeepReadyPodRelabel(endpoints []monitoringv1.Endpoint) {
	keep := monitoringv1.RelabelConfig{
		SourceLabels: []monitoringv1.LabelName{podReadyMetaLabel},
		Action:       keepReadyRelabelAction,
		Regex:        keepReadyRelabelRegex,
	}
	for i := range endpoints {
		found := false
		for _, c := range endpoints[i].RelabelConfigs {
			if strings.EqualFold(c.Action, keepReadyRelabelAction) &&
				c.Regex == keepReadyRelabelRegex &&
				len(c.SourceLabels) == 1 &&
				string(c.SourceLabels[0]) == podReadyMetaLabel {
				found = true
				break
			}
		}
		if !found {
			endpoints[i].RelabelConfigs = append([]monitoringv1.RelabelConfig{keep}, endpoints[i].RelabelConfigs...)
		}
	}
}

// setServiceMonitorTLSConfig sets the TLS config on each endpoint with the correct
// serverName derived from the service name and namespace.
func (r *Reconciler) setServiceMonitorTLSConfig(endpoints []monitoringv1.Endpoint, serviceName string) {
	serverName := serviceName + "." + r.Request.Namespace + ".svc"
	for i := range endpoints {
		if endpoints[i].TLSConfig == nil {
			endpoints[i].TLSConfig = &monitoringv1.TLSConfig{}
		}
		endpoints[i].TLSConfig.CAFile = serviceMonitorCAFile
		endpoints[i].TLSConfig.ServerName = &serverName
	}
}

// ReconcileReadSystem calls read_system on noobaa server and stores the result
func (r *Reconciler) ReconcileReadSystem() error {
	// Skip if joining another NooBaa
	if r.JoinSecret != nil {
		return nil
	}

	// update noobaa-core version in reconciler struct
	systemInfo, err := r.NBClient.ReadSystemAPI()
	if err != nil {
		r.Logger.Errorf("failed to read system info: %v", err)
		return err
	}
	r.SystemInfo = &systemInfo
	r.Logger.Infof("updating noobaa-core version to %s", systemInfo.Version)
	r.CoreVersion = systemInfo.Version

	// creates namespace stores if sync is needed on upgrade
	if len(systemInfo.NamespaceResources) > 0 {
		if err := r.ReconcileNamespaceStores(systemInfo.NamespaceResources); err != nil {
			r.Logger.Infof("got error on ReconcileNamespaceStores, %+v", err)
			return err
		}
	}

	// update backingstores, namespacestores and bucketclass mode
	r.UpdateBackingStoresPhase(systemInfo.Pools)
	r.UpdateNamespaceStoresPhase(systemInfo.NamespaceResources)
	r.UpdateBucketClassesPhase(systemInfo.Buckets)

	return nil
}

// UpdateBackingStoresPhase updates newPhase of backingstore after readSystem
func (r *Reconciler) UpdateBackingStoresPhase(pools []nb.PoolInfo) {

	bsList := &nbv1.BackingStoreList{
		TypeMeta: metav1.TypeMeta{Kind: "BackingStoreList"},
	}
	if !util.KubeList(bsList, &client.ListOptions{Namespace: options.Namespace}) {
		logrus.Errorf("not found: Backing Store list")
	}
	for i := range bsList.Items {
		bs := &bsList.Items[i]
		for _, pool := range pools {
			if pool.Name == bs.Name && bs.Status.Mode.ModeCode != pool.Mode {
				bs.Status.Mode.ModeCode = pool.Mode
				bs.Status.Mode.TimeStamp = fmt.Sprint(time.Now())
				r.NooBaa.Status.ObservedGeneration = r.NooBaa.Generation
				err := r.Client.Status().Update(r.Ctx, bs)
				if err != nil {
					logrus.Errorf("got error when trying to update status of backingstore %v. %v", bs.Name, err)
				}
			}
		}
	}
}

// UpdateNamespaceStoresPhase updates newPhase of namespace resource after readSystem
func (r *Reconciler) UpdateNamespaceStoresPhase(namespaceResources []nb.NamespaceResourceInfo) {

	nssList := &nbv1.NamespaceStoreList{
		TypeMeta: metav1.TypeMeta{Kind: "NamespaceStoreList"},
	}
	if !util.KubeList(nssList, &client.ListOptions{Namespace: options.Namespace}) {
		logrus.Errorf("not found: Namespace Store list")
	}
	for i := range nssList.Items {
		nss := &nssList.Items[i]
		for _, namespaceResource := range namespaceResources {
			if namespaceResource.Name == nss.Name && nss.Status.Mode.ModeCode != namespaceResource.Mode {
				nss.Status.Mode.ModeCode = namespaceResource.Mode
				nss.Status.Mode.TimeStamp = fmt.Sprint(time.Now())
				r.NooBaa.Status.ObservedGeneration = r.NooBaa.Generation
				err := r.Client.Status().Update(r.Ctx, nss)
				if err != nil {
					logrus.Errorf("got error when trying to update status of namespacestore %v. %v", nss.Name, err)
				}
			}
		}
	}
}

// UpdateBucketClassesPhase updates newPhase of bucketclass after readSystem
func (r *Reconciler) UpdateBucketClassesPhase(Buckets []nb.BucketInfo) {

	bucketclassList := &nbv1.BucketClassList{
		TypeMeta: metav1.TypeMeta{Kind: "BucketClassList"},
	}
	if !util.KubeList(bucketclassList, &client.ListOptions{Namespace: options.Namespace}) {
		logrus.Errorf("not found: Backing Store list")
	}
	for i := range bucketclassList.Items {
		bc := &bucketclassList.Items[i]
		for _, bucket := range Buckets {

			// in case of a namespace bucket, we might not have bucket.Tiering. skip
			if bucket.Tiering == nil {
				continue
			}

			bucketTieringPolicyName := ""
			if bucket.BucketClaim != nil {
				bucketTieringPolicyName = bucket.BucketClaim.BucketClass
			}
			if bc.Name == bucketTieringPolicyName && bucket.Tiering.Mode != bc.Status.Mode {
				bc.Status.Mode = bucket.Tiering.Mode
				r.NooBaa.Status.ObservedGeneration = r.NooBaa.Generation
				err := r.Client.Status().Update(r.Ctx, bc)
				if err != nil {
					logrus.Errorf("got error when trying to update status of bucket class %v. %v ", bc.Name, err)
				}

			}
		}
	}
}

// ReconcileDeploymentEndpointStatus creates/updates the endpoints deployment
func (r *Reconciler) ReconcileDeploymentEndpointStatus() error {
	if !util.KubeCheck(r.DeploymentEndpoint) {
		return fmt.Errorf("Could not load endpoint deployment")
	}
	if r.DeploymentEndpoint.Status.ReadyReplicas == 0 {
		return fmt.Errorf("First endpoint is not ready yet")
	}

	podSpec := &r.DeploymentEndpoint.Spec.Template.Spec
	virtualHosts := []string{}
	for i := range podSpec.Containers {
		c := &podSpec.Containers[i]
		if c.Name == "endpoint" {
			for j := range c.Env {
				e := c.Env[j]
				if e.Name == "VIRTUAL_HOSTS" {
					virtualHosts = append(virtualHosts, strings.Fields(e.Value)...)
				}
			}
		}
	}

	r.NooBaa.Status.Endpoints = &nbv1.EndpointsStatus{
		ReadyCount:   r.DeploymentEndpoint.Status.ReadyReplicas,
		VirtualHosts: virtualHosts,
	}

	return nil
}

// ReconcileNamespaceStores syncs between core namespace resources with namespace bucketclasses
func (r *Reconciler) ReconcileNamespaceStores(namespaceResources []nb.NamespaceResourceInfo) error {
	r.Logger.Infof("ReconcileNamespaceStores: %+v", namespaceResources)

	for _, nsr := range namespaceResources {
		r.Logger.Infof("ReconcileNamespaceStores: nsr: %+v", nsr)
		nsStore := &nbv1.NamespaceStore{
			TypeMeta: metav1.TypeMeta{Kind: "NamespaceStore"},
			ObjectMeta: metav1.ObjectMeta{
				Name:      nsr.Name,
				Namespace: options.Namespace,
			},
		}
		if !util.KubeCheck(nsStore) {
			namespaceResourceOperatorInfo, err := r.NBClient.ReadNamespaceResourceOperatorInfoAPI(nb.ReadNamespaceResourceParams{Name: nsr.Name})
			if err != nil {
				logrus.Warnf(`❌ Failed to read NamespaceStore secrets: %s`, err)
				continue
			}
			if !namespaceResourceOperatorInfo.NeedK8sSync {
				continue
			}

			o := util.KubeObject(bundle.File_deploy_internal_secret_empty_yaml)
			secret := o.(*corev1.Secret)
			secret.Namespace = options.Namespace
			secret.Data = nil
			secret.StringData = map[string]string{}

			switch nsr.EndpointType {
			case "AWS":
				nsStore.Spec.Type = nbv1.NSStoreTypeAWSS3
				secret.StringData["AWS_ACCESS_KEY_ID"] = nsr.Identity
				secret.StringData["AWS_SECRET_ACCESS_KEY"] = namespaceResourceOperatorInfo.SecretKey
				secret.Name = fmt.Sprintf("namespace-store-%s-%s", nbv1.NSStoreTypeAWSS3, nsr.Name)
				nsStore.Spec.AWSS3 = &nbv1.AWSS3Spec{
					TargetBucket: nsr.TargetBucket,
					Secret: corev1.SecretReference{
						Name:      secret.Name,
						Namespace: secret.Namespace,
					},
				}
			case "AZURE":
				nsStore.Spec.Type = nbv1.NSStoreTypeAzureBlob
				secret.StringData["AccountName"] = nsr.Identity
				secret.StringData["AccountKey"] = namespaceResourceOperatorInfo.SecretKey
				secret.Name = fmt.Sprintf("namespace-store-%s-%s", nbv1.NSStoreTypeAzureBlob, nsr.Name)
				nsStore.Spec.AzureBlob = &nbv1.AzureBlobSpec{
					TargetBlobContainer: nsr.TargetBucket,
					Secret: corev1.SecretReference{
						Name:      secret.Name,
						Namespace: secret.Namespace,
					},
				}
			case "S3_COMPATIBLE":
				nsStore.Spec.Type = nbv1.NSStoreTypeS3Compatible
				secret.Name = fmt.Sprintf("namespace-store-%s-%s", nbv1.NSStoreTypeS3Compatible, nsr.Name)
				secret.StringData["AWS_ACCESS_KEY_ID"] = nsr.Identity
				secret.StringData["AWS_SECRET_ACCESS_KEY"] = namespaceResourceOperatorInfo.SecretKey

				var sig nbv1.S3SignatureVersion
				if nsr.AuthMethod == nb.CloudAuthMethodAwsV4 {
					sig = nbv1.S3SignatureVersionV4
				}
				if nsr.AuthMethod == nb.CloudAuthMethodAwsV2 {
					sig = nbv1.S3SignatureVersionV2
				}
				nsStore.Spec.S3Compatible = &nbv1.S3CompatibleSpec{
					TargetBucket: nsr.TargetBucket,
					Endpoint:     nsr.Endpoint,
					Secret: corev1.SecretReference{
						Name:      secret.Name,
						Namespace: secret.Namespace,
					},
					SignatureVersion: sig,
				}
			case "IBM_COS":
				nsStore.Spec.Type = nbv1.NSStoreTypeIBMCos
				secret.Name = fmt.Sprintf("namespace-store-%s-%s", nbv1.NSStoreTypeIBMCos, nsr.Name)
				secret.StringData["AWS_ACCESS_KEY_ID"] = nsr.Identity
				secret.StringData["AWS_SECRET_ACCESS_KEY"] = namespaceResourceOperatorInfo.SecretKey

				var sig nbv1.S3SignatureVersion
				if nsr.AuthMethod == nb.CloudAuthMethodAwsV4 {
					sig = nbv1.S3SignatureVersionV4
				}
				if nsr.AuthMethod == nb.CloudAuthMethodAwsV2 {
					sig = nbv1.S3SignatureVersionV2
				}
				nsStore.Spec.IBMCos = &nbv1.IBMCosSpec{
					TargetBucket: nsr.TargetBucket,
					Endpoint:     nsr.Endpoint,
					Secret: corev1.SecretReference{
						Name:      secret.Name,
						Namespace: secret.Namespace,
					},
					SignatureVersion: sig,
				}
			default:
				logrus.Errorf(`❌ Could not create NamespaceStore %q invalid endpoint type %q`, nsStore.Name, nsr.EndpointType)
				continue
			}

			// Create namespace store CR
			util.Panic(controllerutil.SetControllerReference(r.NooBaa, nsStore, scheme.Scheme))
			if !util.KubeCreateFailExisting(nsStore) {
				logrus.Errorf(`❌ Could not create NamespaceStore %q in Namespace %q (conflict)`, nsStore.Name, nsStore.Namespace)
				continue
			}

			if !util.KubeCheck(secret) {
				// Create secret
				util.Panic(controllerutil.SetControllerReference(nsStore, secret, scheme.Scheme))
				if !util.KubeCreateFailExisting(secret) {
					logrus.Errorf(`❌ Could not create Secret %q in Namespace %q (conflict)`, secret.Name, secret.Namespace)
					continue
				}
			}
			err = r.NBClient.SetNamespaceStoreInfo(nb.NamespaceStoreInfo{
				Name:      nsr.Name,
				Namespace: options.Namespace,
			})
			if err != nil {
				logrus.Infof("couldn't update namespace store info for namespace resource %q in namespace %q", nsr.Name, options.Namespace)
			}
		}
	}
	return nil
}

// derefAzureBlobString returns *p, or "" when p is nil (optional AzureBlob STS fields on spec).
func derefAzureBlobString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// lastAdmissionTLSSpec caches the most recently applied APIServerSecurity spec
// so that we only trigger a TLS reload when the settings actually change.
var lastAdmissionTLSSpec *nbv1.TLSSecuritySpec

// reconcileAdmissionTLSConf signals the in-process admission webhook server to
// reload its TLS configuration when the NooBaa CR's APIServerSecurity TLS
// settings have changed.
func (r *Reconciler) reconcileAdmissionTLSConf() error {
	if v, ok := os.LookupEnv("ENABLE_NOOBAA_ADMISSION"); !ok || v != "true" {
		return nil
	}

	spec := r.NooBaa.Spec.Security.APIServerSecurity
	if reflect.DeepEqual(spec, lastAdmissionTLSSpec) {
		return nil
	}

	if OnAdmissionTLSChanged != nil {
		if err := OnAdmissionTLSChanged(); err != nil {
			return err
		}
	}

	lastAdmissionTLSSpec = spec.DeepCopy()
	return nil
}

// reconcileEndpointRBAC creates Endpoint scc, role, rolebinding and service account
/*
func (r *Reconciler) reconcileEndpointRBAC() error {
	return r.reconcileRbac(
		bundle.File_deploy_scc_endpoint_yaml,
		bundle.File_deploy_service_account_endpoint_yaml,
		bundle.File_deploy_role_endpoint_yaml,
		bundle.File_deploy_role_binding_endpoint_yaml)
}
*/
