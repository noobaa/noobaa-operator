package system

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/libopenstorage/secrets"
	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	"github.com/noobaa/noobaa-operator/v5/pkg/bundle"
	"github.com/noobaa/noobaa-operator/v5/pkg/leaderelect"
	"github.com/noobaa/noobaa-operator/v5/pkg/options"
	"github.com/noobaa/noobaa-operator/v5/pkg/util"
	"github.com/noobaa/noobaa-operator/v5/pkg/util/kms"
	routev1 "github.com/openshift/api/route/v1"
	secv1 "github.com/openshift/api/security/v1"
	cloudcredsv1 "github.com/openshift/cloud-credential-operator/pkg/apis/cloudcredential/v1"
	conditionsv1 "github.com/openshift/custom-resource-status/conditions/v1"
	"github.com/robfig/cron/v3"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/sirupsen/logrus"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	roleARNEnvVar           string = "ROLEARN"
	trueStr                 string = "true"
	falseStr                string = "false"
	notificationsVolume     string = "notif-vol"
	postgresSecretMountPath string = "/etc/postgres-secret"
	clientIDEnvVar          string = "CLIENTID"
	tenantIDEnvVar          string = "TENANTID"
	subscriptionIDEnvVar    string = "SUBSCRIPTIONID"
	resourcegroupIDEnvVar   string = "RESOURCEGROUP"
	azureRegionEnvVar       string = "AZUREREGION"
	// GCP WIF (STS)
	gcpProjectNumberEnvVar       string = "PROJECT_NUMBER"
	gcpPoolIdEnvVar              string = "POOL_ID"
	gcpProviderIdEnvVar          string = "PROVIDER_ID"
	gcpServiceAccountEmailEnvVar string = "SERVICE_ACCOUNT_EMAIL"

	// coreConfigMapHashAnnotation is set on the core configmap and on core,
	// endpoint, and BG workers pod templates so a ConfigMap change rolls those pods.
	coreConfigMapHashAnnotation = "noobaa.io/configmap-hash"
)

// ReconcilePhaseCreating runs the reconcile phase
func (r *Reconciler) ReconcilePhaseCreating() error {

	r.SetPhase(
		nbv1.SystemPhaseCreating,
		"SystemPhaseCreating",
		"noobaa operator started phase 2/4 - \"Creating\"",
	)

	if err := r.ReconcileObject(r.ServiceAccount, r.SetDesiredServiceAccount); err != nil {
		return err
	}
	if err := r.ReconcilePhaseCreatingForMainClusters(); err != nil {
		return err
	}
	if err := r.ReconcileObject(r.ServiceS3, r.SetDesiredServiceS3); err != nil {
		return err
	}
	// reconcile noobaa-s3 route only if routes are enabled
	if !r.NooBaa.Spec.DisableRoutes {
		if err := r.ReconcileObjectOptional(r.RouteS3, r.SetDesiredRouteS3); err != nil {
			return err
		}
	}
	if err := r.ReconcileObject(r.ServiceSts, r.SetDesiredServiceSts); err != nil {
		return err
	}
	// reconcile noobaa-sts route only if routes are enabled
	if !r.NooBaa.Spec.DisableRoutes {
		if err := r.ReconcileObjectOptional(r.RouteSts, nil); err != nil {
			return err
		}
	}
	if err := r.ReconcileObject(r.ServiceIam, r.SetDesiredServiceIam); err != nil {
		return err
	}
	// reconcile noobaa-iam route only if routes are enabled
	if !r.NooBaa.Spec.DisableRoutes {
		if err := r.ReconcileObjectOptional(r.RouteIam, r.SetDesiredRouteIam); err != nil {
			return err
		}
	}
	if err := r.ReconcileObject(r.ServiceVectors, r.SetDesiredServiceVectors); err != nil {
		return err
	}
	// reconcile noobaa-vectors route only if routes are enabled
	if !r.NooBaa.Spec.DisableRoutes {
		if err := r.ReconcileObjectOptional(r.RouteVectors, r.SetDesiredRouteVectors); err != nil {
			return err
		}
	}
	// reconcile the tables Service and Route only while the S3 Tables Developer Preview
	// is enabled through the NooBaa CR annotation; otherwise remove them.
	if err := r.ReconcileS3TablesServiceAndRoute(); err != nil {
		return err
	}
	// the credentials that are created by cloud-credentials-operator sometimes take time
	// to be valid (requests sometimes returns InvalidAccessKeyId for 1-2 minutes)
	// creating the credential request as early as possible to try and avoid it
	if err := r.ReconcileBackingStoreCredentials(); err != nil {
		r.Logger.Errorf("failed to create CredentialsRequest. will retry in phase 4. error: %v", err)
		return err
	}
	if err := r.ReconcileObjectOptional(r.ServiceSyslog, r.SetDesiredServiceSyslog); err != nil {
		return err
	}

	if err := r.ReconcileNetworkPolicies(); err != nil {
		r.Logger.Warnf("ReconcileNetworkPolicies: %v (will retry next cycle)", err)
	}

	return nil
}

// ReconcilePhaseCreatingForMainClusters reconcile all object for full deployment clusters
func (r *Reconciler) ReconcilePhaseCreatingForMainClusters() error {
	// Skip if joining another NooBaa
	if r.JoinSecret != nil {
		return nil
	}

	if r.shouldReconcileCNPGCluster() {
		if err := r.ReconcileCNPGCluster(); err != nil {
			return err
		}
	} else {
		r.Logger.Infof("noobaa spec has no db spec. will use a standalone DB and not a cluster")
	}

	// reconcile the core app config
	if err := r.ReconcileObject(r.CoreAppConfig, r.SetDesiredCoreAppConfig); err != nil {
		return err
	}

	newLevel := util.OperatorLogLevel(r.CoreAppConfig.Data["OPERATOR_LOG_LEVEL"])
	if logrus.GetLevel() != newLevel {
		r.Logger.Warnf("Setting operator log level to %s", newLevel)
		util.InitLogger(newLevel)
	}

	// A failure to discover OAuth endpoints should not fail the entire reconcile phase.
	oAuthEndpoints, err := util.DiscoverOAuthEndpoints()
	if err != nil {
		r.Logger.Warnf("Discovery of OAuth endpoints failed, got: %v", err)
	}
	r.OAuthEndpoints = oAuthEndpoints

	if err := r.ReconcileObject(r.SecretServer, nil); err != nil {
		return err
	}
	if r.shouldReconcileStandaloneDB() {
		if err := r.ReconcileObject(r.SecretDB, nil); err != nil {
			return err
		}
	}
	if err := r.ReconcileRootSecret(); err != nil {
		return err
	}

	// create the db only if postgres secret is not given
	if r.shouldReconcileStandaloneDB() {
		if err := r.ReconcileDB(); err != nil {
			return err
		}

		if err := r.ReconcileObject(r.ServiceDbPg, r.SetDesiredServiceDBForPostgres); err != nil {
			return err
		}
	}
	// create bucket logging pvc if not provided by user for 'Guaranteed' logging in ODF env
	if r.NooBaa.Spec.BucketLogging.LoggingType == nbv1.BucketLoggingTypeGuaranteed {
		if err := r.ReconcileODFPersistentLoggingPVC(
			"BucketLoggingPVC",
			"InvalidBucketLoggingConfiguration",
			"'Guaranteed' BucketLogging requires a Persistent Volume Claim (PVC) with ReadWriteMany (RWX) access mode. Please specify the 'BucketLoggingPVC' to ensure guaranteed logging",
			r.NooBaa.Spec.BucketLogging.BucketLoggingPVC,
			r.BucketLoggingPVC); err != nil {
			return err
		}
	}

	// create notification log pvc if bucket notifications is enabled and pvc was not set explicitly
	if r.NooBaa.Spec.BucketNotifications.Enabled {
		if err := r.ReconcileODFPersistentLoggingPVC(
			"bucketNotifications.pvc",
			"InvalidBucketNotificationConfiguration",
			"Bucket notifications requires a Persistent Volume Claim (PVC) with ReadWriteMany (RWX) access mode. Please specify the 'bucketNotifications.pvc'.",
			r.NooBaa.Spec.BucketNotifications.PVC,
			r.BucketNotificationsPVC); err != nil {
			return err
		}
	}

	util.KubeCreateOptional(util.KubeObject(bundle.File_deploy_scc_core_yaml).(*secv1.SecurityContextConstraints))
	util.KubeCreateOptional(util.KubeObject(bundle.File_deploy_scc_agent_yaml).(*secv1.SecurityContextConstraints))
	if err := r.ReconcileObject(r.ServiceMgmt, r.SetDesiredServiceMgmt); err != nil {
		return err
	}

	if err := r.ReconcileObject(r.ServiceBgWorkers, r.SetDesiredServiceBgWorkers); err != nil {
		return err
	}

	if err := r.ReconcileObject(r.CoreLease, r.SetDesiredCoreLease); err != nil {
		return err
	}

	// before reconciling the core, check if the image was changed so an upgrade is needed.
	// if upgrade is needed, stop the core and endpoints pods to allow the upgrade_manager in noobaa-core to run without interruptions
	if util.KubeCheckQuiet(r.CoreApp) {
		if r.NooBaa.Status.ActualImage != r.CoreApp.Spec.Template.Spec.Containers[0].Image {
			numRunningPods, err := r.stopNoobaaPodsAndGetNumRunningPods()
			if err != nil {
				return fmt.Errorf("got error stopping noobaa-core and noobaa-endpoint pods. error: %v", err)
			}
			// wait for the endpoints to be stopped
			if numRunningPods != 0 {
				return fmt.Errorf("waiting for noobaa-core and noobaa-endpoint pods to be terminated before upgrade. %d pods are still running", numRunningPods)
			}
		}
	}

	if err := r.ensureParallelCoreStatefulSet(); err != nil {
		return err
	}

	if err := r.ReconcileObject(r.CoreApp, r.SetDesiredCoreApp); err != nil {
		return err
	}
	// OnDelete: operator must delete outdated pods (see restartStaleCorePods).
	if err := r.restartStaleCorePods(); err != nil {
		return err
	}

	if err := r.ReconcileObject(r.BgWorkersApp, r.SetDesiredBgWorkersApp); err != nil {
		return err
	}

	// bg-executors are opt-in (ENABLE_BG_EXECUTORS on the operator, noobaa install --enable-bg-executors)
	if util.IsBgExecutorsEnabled() {
		if err := r.reconcileBgExecutorsRBAC(); err != nil {
			return err
		}
		if err := r.ReconcileObject(r.BgExecutorsApp, r.SetDesiredBgExecutorsApp); err != nil {
			return err
		}
	}

	// Management Route is opt-in (mcg-FIND-012): create only when routes are
	// enabled and ExposeManagementRoute is true; otherwise remove an owned Route.
	if err := r.ReconcileRouteMgmt(); err != nil {
		return err
	}

	return nil
}

// ReconcileRouteMgmt creates the public management Route when opted in, or deletes
// an owned RouteMgmt when exposure is disabled (default) or DisableRoutes is set.
func (r *Reconciler) ReconcileRouteMgmt() error {
	if !r.NooBaa.Spec.DisableRoutes && r.NooBaa.Spec.ExposeManagementRoute {
		return r.ReconcileObjectOptional(r.RouteMgmt, nil)
	}
	return r.deleteOwnedRouteMgmt()
}

// deleteOwnedRouteMgmt deletes RouteMgmt only when it exists and is controller-owned
// by this NooBaa system. Unrelated resources that share the name are left intact.
func (r *Reconciler) deleteOwnedRouteMgmt() error {
	if !util.KubeCheckQuiet(r.RouteMgmt) {
		return nil
	}
	owner := metav1.GetControllerOf(r.RouteMgmt)
	if owner == nil || owner.UID != r.NooBaa.UID {
		return nil
	}
	if err := r.Client.Delete(r.Ctx, r.RouteMgmt); err != nil && !errors.IsNotFound(err) {
		return err
	}
	return nil
}

// SetDesiredServiceAccount updates the ServiceAccount as desired for reconciling
func (r *Reconciler) SetDesiredServiceAccount() error {
	if r.ServiceAccount.Annotations == nil {
		r.ServiceAccount.Annotations = map[string]string{}
	}
	r.ServiceAccount.Annotations["serviceaccounts.openshift.io/oauth-redirectreference.noobaa-mgmt"] =
		`{"kind":"OAuthRedirectReference","apiVersion":"v1","reference":{"kind":"Route","name":"` + r.RouteMgmt.Name + `"}}`
	return nil
}

// SetDesiredServiceMgmt updates the ServiceMgmt as desired for reconciling
func (r *Reconciler) SetDesiredServiceMgmt() error {
	r.ServiceMgmt.Spec.Selector["noobaa-mgmt"] = r.Request.Name
	r.ServiceMgmt.Labels["noobaa-mgmt-svc"] = "true"
	desired := util.KubeObject(bundle.File_deploy_internal_service_mgmt_yaml).(*corev1.Service)
	r.ServiceMgmt.Spec.Ports = desiredServicePorts(r.ServiceMgmt.Spec.Ports, desired.Spec.Ports)
	return nil
}

// SetDesiredServiceSyslog updates the ServiceSyslog as desired for reconciling
func (r *Reconciler) SetDesiredServiceSyslog() error {
	// Upgrade from pre-bg-workers (e.g. 6.0): drop noobaa-mgmt selector; syslog now targets bg-workers.
	delete(r.ServiceSyslog.Spec.Selector, "noobaa-mgmt")
	r.ServiceSyslog.Spec.Selector["noobaa-bg-workers"] = r.Request.Name
	r.ServiceSyslog.Labels["noobaa-syslog-svc"] = "true"
	return nil
}

// SetDesiredServiceS3 updates the ServiceS3 as desired for reconciling
func (r *Reconciler) SetDesiredServiceS3() error {
	if r.NooBaa.Spec.DisableLoadBalancerService {
		r.ServiceS3.Spec.Type = corev1.ServiceTypeClusterIP
		r.ServiceS3.Spec.LoadBalancerSourceRanges = []string{}
	} else {
		// It is here in case disableLoadBalancerService is removed from the crd or changed to false
		r.ServiceS3.Spec.Type = corev1.ServiceTypeLoadBalancer
		r.ServiceS3.Spec.LoadBalancerSourceRanges = r.NooBaa.Spec.LoadBalancerSourceSubnets.S3
	}
	r.ServiceS3.Spec.Selector["noobaa-s3"] = r.Request.Name
	r.ServiceS3.Labels["noobaa-s3-svc"] = "true"
	desired := util.KubeObject(bundle.File_deploy_internal_service_s3_yaml).(*corev1.Service)
	r.ServiceS3.Spec.Ports = desiredServicePorts(r.ServiceS3.Spec.Ports, desired.Spec.Ports)
	return nil
}

// SetDesiredServiceS3 updates the ServiceS3 as desired for reconciling
func (r *Reconciler) SetDesiredServiceVectors() error {
	if r.NooBaa.Spec.DisableLoadBalancerService {
		r.ServiceVectors.Spec.Type = corev1.ServiceTypeClusterIP
		r.ServiceVectors.Spec.LoadBalancerSourceRanges = []string{}
	} else {
		// It is here in case disableLoadBalancerService is removed from the crd or changed to false
		r.ServiceVectors.Spec.Type = corev1.ServiceTypeLoadBalancer
		r.ServiceVectors.Spec.LoadBalancerSourceRanges = r.NooBaa.Spec.LoadBalancerSourceSubnets.Vectors
	}
	r.ServiceVectors.Spec.Selector["noobaa-s3"] = r.Request.Name
	return nil
}

// desiredServicePorts returns the bundle ports of a service with the nodePorts
// allocated to the live ports with the same name, so an update does not change them.
// It also sets the defaults that the API server sets, so an unchanged service is not updated.
func desiredServicePorts(live, bundlePorts []corev1.ServicePort) []corev1.ServicePort {
	ports := make([]corev1.ServicePort, len(bundlePorts))
	for i, p := range bundlePorts {
		if p.Protocol == "" {
			p.Protocol = corev1.ProtocolTCP
		}
		if p.TargetPort.Type == intstr.Int && p.TargetPort.IntVal == 0 {
			p.TargetPort = intstr.FromInt32(p.Port)
		}
		for _, lp := range live {
			if lp.Name == p.Name {
				p.NodePort = lp.NodePort
			}
		}
		ports[i] = p
	}
	return ports
}

// SetDesiredRouteS3 updates the RouteS3 as desired for reconciling
func (r *Reconciler) SetDesiredRouteS3() error {
	r.RouteS3.Spec.TLS.InsecureEdgeTerminationPolicy = "Allow"
	if r.NooBaa.Spec.DenyHTTP {
		r.RouteS3.Spec.TLS.InsecureEdgeTerminationPolicy = "None"
	}
	return nil
}

// SetDesiredRouteVectors updates the RouteVectors as desired for reconciling
func (r *Reconciler) SetDesiredRouteVectors() error {
	r.RouteVectors.Spec.TLS.InsecureEdgeTerminationPolicy = "Allow"
	if r.NooBaa.Spec.DenyHTTP {
		r.RouteVectors.Spec.TLS.InsecureEdgeTerminationPolicy = "None"
	}
	return nil
}

// IsS3TablesEnabled returns true when the S3 Tables Developer Preview is enabled
// through the NooBaa CR annotation noobaa.io/enable_s3_tables_dev_preview.
func (r *Reconciler) IsS3TablesEnabled() bool {
	val, exists := util.GetAnnotationValue(r.NooBaa.Annotations, nbv1.EnableS3TablesDevPreview)
	return exists && strings.ToLower(val) == trueStr
}

// ReconcileS3TablesServiceAndRoute reconciles the tables Service and Route while the
// S3 Tables Developer Preview annotation is set, and removes them when it is cleared.
// Removing the annotation deletes only the Service and Route; table-bucket records,
// catalog collections and backing buckets are left intact (§3.7, §11).
func (r *Reconciler) ReconcileS3TablesServiceAndRoute() error {
	if r.IsS3TablesEnabled() {
		if err := r.ReconcileObject(r.ServiceTables, r.SetDesiredServiceTables); err != nil {
			return err
		}
		// reconcile the tables route only if routes are enabled
		if !r.NooBaa.Spec.DisableRoutes {
			if err := r.ReconcileObjectOptional(r.RouteTables, r.SetDesiredRouteTables); err != nil {
				return err
			}
		}
		return nil
	}
	// annotation not set - remove the Service and Route this system owns, if they exist.
	if err := r.deleteOwnedS3TablesObject(r.RouteTables); err != nil {
		return err
	}
	if err := r.deleteOwnedS3TablesObject(r.ServiceTables); err != nil {
		return err
	}
	return nil
}

// deleteOwnedS3TablesObject deletes obj only when it exists and is controller-owned by this
// NooBaa system. This runs on every reconcile where the preview annotation is absent, including
// installations that never enabled it, so it must never remove an unrelated resource that happens
// to share the name. It deletes through r.Client.Delete rather than util.KubeDelete, which polls
// until the object is gone (stalling the reconcile) and masks/panics on unexpected errors. A
// failed deletion is returned as an error so the reconcile retries rather than treating the
// leftover resource as removed; an already-absent object is not an error.
func (r *Reconciler) deleteOwnedS3TablesObject(obj client.Object) error {
	if !util.KubeCheckQuiet(obj) {
		return nil // does not exist - nothing to delete
	}
	owner := metav1.GetControllerOf(obj)
	if owner == nil || owner.UID != r.NooBaa.UID {
		return nil // not owned by this NooBaa system - leave it intact
	}
	if err := r.Client.Delete(r.Ctx, obj); err != nil && !errors.IsNotFound(err) {
		return err
	}
	return nil
}

// SetDesiredServiceTables updates the ServiceTables as desired for reconciling.
// Unlike the vector service, there is no loadBalancerSourceSubnets entry (§11).
func (r *Reconciler) SetDesiredServiceTables() error {
	if r.NooBaa.Spec.DisableLoadBalancerService {
		r.ServiceTables.Spec.Type = corev1.ServiceTypeClusterIP
		r.ServiceTables.Spec.LoadBalancerSourceRanges = []string{}
	} else {
		// It is here in case disableLoadBalancerService is removed from the crd or changed to false
		r.ServiceTables.Spec.Type = corev1.ServiceTypeLoadBalancer
	}
	r.ServiceTables.Spec.Selector["noobaa-s3"] = r.Request.Name
	return nil
}

// SetDesiredRouteTables updates the RouteTables as desired for reconciling
func (r *Reconciler) SetDesiredRouteTables() error {
	// A live Route (e.g. one adopted during reconcile) may have no TLS block. Initialize it with
	// the reencrypt termination this feature requires before setting the insecure-edge policy, so a
	// nil Spec.TLS never panics; any existing TLS configuration is preserved.
	if r.RouteTables.Spec.TLS == nil {
		r.RouteTables.Spec.TLS = &routev1.TLSConfig{Termination: routev1.TLSTerminationReencrypt}
	}
	r.RouteTables.Spec.TLS.InsecureEdgeTerminationPolicy = routev1.InsecureEdgeTerminationPolicyAllow
	if r.NooBaa.Spec.DenyHTTP {
		r.RouteTables.Spec.TLS.InsecureEdgeTerminationPolicy = routev1.InsecureEdgeTerminationPolicyNone
	}
	return nil
}

// setDesiredS3TablesEnv sets CONFIG_JS_S3_TABLES_ENABLED=true on the container while
// the S3 Tables Developer Preview annotation is set, and removes it when cleared, so
// core and endpoints never disagree on the feature flag (§3.7).
func (r *Reconciler) setDesiredS3TablesEnv(c *corev1.Container) {
	const envName = "CONFIG_JS_S3_TABLES_ENABLED"
	if r.IsS3TablesEnabled() {
		if envVar := util.GetEnvVariable(&c.Env, envName); envVar != nil {
			envVar.Value = trueStr
			envVar.ValueFrom = nil
		} else {
			c.Env = append(c.Env, corev1.EnvVar{Name: envName, Value: trueStr})
		}
		return
	}
	for i := range c.Env {
		if c.Env[i].Name == envName {
			c.Env = append(c.Env[:i], c.Env[i+1:]...)
			return
		}
	}
}

// SetDesiredServiceSts updates the ServiceSts as desired for reconciling
func (r *Reconciler) SetDesiredServiceSts() error {
	if r.NooBaa.Spec.DisableLoadBalancerService {
		r.ServiceSts.Spec.Type = corev1.ServiceTypeClusterIP
		r.ServiceSts.Spec.LoadBalancerSourceRanges = []string{}
	} else {
		// It is here in case disableLoadBalancerService is removed from the crd or changed to false
		r.ServiceSts.Spec.Type = corev1.ServiceTypeLoadBalancer
		r.ServiceSts.Spec.LoadBalancerSourceRanges = r.NooBaa.Spec.LoadBalancerSourceSubnets.STS
	}
	r.ServiceSts.Spec.Selector["noobaa-s3"] = r.Request.Name
	// add the bundle annotations (serving cert) to existing services, and keep the ones set by others
	desired := util.KubeObject(bundle.File_deploy_internal_service_sts_yaml).(*corev1.Service)
	if r.ServiceSts.Annotations == nil {
		r.ServiceSts.Annotations = map[string]string{}
	}
	maps.Copy(r.ServiceSts.Annotations, desired.Annotations)
	return nil
}

// SetDesiredServiceIam updates the ServiceIam as desired for reconciling
func (r *Reconciler) SetDesiredServiceIam() error {
	if r.NooBaa.Spec.DisableLoadBalancerService {
		r.ServiceIam.Spec.Type = corev1.ServiceTypeClusterIP
		r.ServiceIam.Spec.LoadBalancerSourceRanges = []string{}
	} else {
		// It is here in case disableLoadBalancerService is removed from the crd or changed to false
		r.ServiceIam.Spec.Type = corev1.ServiceTypeLoadBalancer
		r.ServiceIam.Spec.LoadBalancerSourceRanges = r.NooBaa.Spec.LoadBalancerSourceSubnets.IAM
	}
	r.ServiceIam.Spec.Selector["noobaa-s3"] = r.Request.Name
	return nil
}

// SetDesiredRouteIam updates the RouteIam as desired for reconciling
func (r *Reconciler) SetDesiredRouteIam() error {
	if r.NooBaa.Spec.DenyHTTP {
		r.RouteIam.Spec.TLS.InsecureEdgeTerminationPolicy = "None"
	}
	return nil
}

// SetDesiredServiceDBForPostgres updates the postgres service
func (r *Reconciler) SetDesiredServiceDBForPostgres() error {
	r.ServiceDbPg.Spec.Selector["noobaa-db"] = "postgres"
	r.ServiceDbPg.Spec.Ports[0].Name = "postgres"
	r.ServiceDbPg.Spec.Ports[0].Port = 5432
	r.ServiceDbPg.Spec.Ports[0].TargetPort = intstr.FromInt(5432)
	return nil
}

// SetDesiredNooBaaDB updates the NooBaaDB as desired for reconciling
func (r *Reconciler) SetDesiredNooBaaDB() error {
	var NooBaaDBTemplate *appsv1.StatefulSet = nil

	var NooBaaDB = r.NooBaaPostgresDB
	if dbLabels, ok := r.NooBaa.Spec.Labels["db"]; ok {
		NooBaaDB.Spec.Template.Labels = dbLabels
	}
	if dbAnnotations, ok := r.NooBaa.Spec.Annotations["db"]; ok {
		NooBaaDB.Spec.Template.Annotations = dbAnnotations
	}
	NooBaaDB.Spec.Template.Labels["noobaa-db"] = "postgres"
	NooBaaDB.Spec.Selector.MatchLabels["noobaa-db"] = "postgres"
	NooBaaDB.Spec.ServiceName = r.ServiceDbPg.Name
	NooBaaDBTemplate = util.KubeObject(bundle.File_deploy_internal_statefulset_postgres_db_yaml).(*appsv1.StatefulSet)

	podSpec := &NooBaaDB.Spec.Template.Spec
	podSpec.ServiceAccountName = "noobaa-db"
	defaultUID := int64(10001)
	defaulfGID := int64(0)
	defaultFSGroup := int64(0)
	defaultFSGroupChangePolicy := corev1.FSGroupChangeOnRootMismatch

	podSpec.SecurityContext.RunAsUser = &defaultUID
	podSpec.SecurityContext.RunAsGroup = &defaulfGID
	podSpec.SecurityContext.FSGroup = &defaultFSGroup
	podSpec.SecurityContext.FSGroupChangePolicy = &defaultFSGroupChangePolicy
	// remove the init conatainer. It was used to workaround a hugepages issue, which was resolved in Postgres
	podSpec.InitContainers = nil

	for i := range podSpec.Containers {
		c := &podSpec.Containers[i]
		if c.Name == "db" {
			c.Image = GetDesiredDBImage(r.NooBaa, c.Image)
			if r.NooBaa.Spec.DBResources != nil {
				c.Resources = *r.NooBaa.Spec.DBResources
			}

			c.Lifecycle = &corev1.Lifecycle{
				PreStop: &corev1.LifecycleHandler{
					Exec: &corev1.ExecAction{
						Command: []string{"/bin/sh", "-c", "pg_ctl -D /var/lib/pgsql/data/userdata/ -w -t 60 -m fast stop"},
					},
				},
			}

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
	podSpec.PriorityClassName = r.NooBaa.Spec.DBPriorityClassName

	if NooBaaDB.UID == "" {
		for i := range NooBaaDB.Spec.VolumeClaimTemplates {
			pvc := &NooBaaDB.Spec.VolumeClaimTemplates[i]
			pvc.Namespace = NooBaaDB.Namespace
			r.Own(pvc)
			// unsetting BlockOwnerDeletion to avoid error when trying to own pvc:
			// "cannot set blockOwnerDeletion if an ownerReference refers to a resource you can't set finalizers on"
			pvc.OwnerReferences[0].BlockOwnerDeletion = nil
			switch pvc.Name {
			case "db":
				if r.NooBaa.Spec.DBStorageClass != nil {
					pvc.Spec.StorageClassName = r.NooBaa.Spec.DBStorageClass
				} else {
					storageClassName, err := findLocalStorageClass()
					if err != nil {
						r.Logger.Errorf("got error finding a default/local storage class. error: %v", err)
						return err
					}
					pvc.Spec.StorageClassName = &storageClassName
				}
				if r.NooBaa.Spec.DBVolumeResources != nil {
					pvc.Spec.Resources = *r.NooBaa.Spec.DBVolumeResources
				}
			}
		}

	} else {
		// upgrade path add new resources,
		// merge the volumes & volumeMounts from the template
		util.MergeVolumeList(&NooBaaDB.Spec.Template.Spec.Volumes, &NooBaaDBTemplate.Spec.Template.Spec.Volumes)
		for i := range NooBaaDB.Spec.Template.Spec.Containers {
			util.MergeVolumeMountList(&NooBaaDB.Spec.Template.Spec.Containers[i].VolumeMounts, &NooBaaDBTemplate.Spec.Template.Spec.Containers[i].VolumeMounts)
		}

		// when already exists we check that there is no update requested to the volumes
		// otherwise we report that volume update is unsupported
		for i := range NooBaaDB.Spec.VolumeClaimTemplates {
			pvc := &NooBaaDB.Spec.VolumeClaimTemplates[i]
			switch pvc.Name {
			case "db":
				currentClass := ""
				desiredClass := ""
				if pvc.Spec.StorageClassName != nil {
					currentClass = *pvc.Spec.StorageClassName
				}
				if r.NooBaa.Spec.DBStorageClass != nil {
					desiredClass = *r.NooBaa.Spec.DBStorageClass
					if desiredClass != currentClass {
						r.Logger.Infof("No match between desired DB storage class in noobaa %s and current class in pvc %s",
							desiredClass, currentClass)
						r.Recorder.Eventf(r.NooBaa, nil, corev1.EventTypeWarning, "DBStorageClassIsImmutable", "DBStorageClassIsImmutable",
							"spec.dbStorageClass is immutable and cannot be updated for volume %q in existing %s %q"+
								" since it requires volume recreate and migrate which is unsupported by the operator",
							pvc.Name, r.CoreApp.Kind, r.CoreApp.Name)
					}
				}
				if r.NooBaa.Spec.DBVolumeResources != nil &&
					!reflect.DeepEqual(pvc.Spec.Resources, *r.NooBaa.Spec.DBVolumeResources) {
					r.Logger.Infof("No match between DB volume resources")
					r.Recorder.Eventf(r.NooBaa, nil, corev1.EventTypeWarning, "DBVolumeResourcesIsImmutable", "DBVolumeResourcesIsImmutable",
						"spec.dbVolumeResources is immutable and cannot be updated for volume %q in existing %s %q"+
							" since it requires volume recreate and migrate which is unsupported by the operator",
						pvc.Name, r.CoreApp.Kind, r.CoreApp.Name)
				}
			}
		}
	}

	return nil
}

func (r *Reconciler) setDesiredCoreEnv(c *corev1.Container) {
	// Filter out NOOBAA_ROOT_SECRET from env vars to avoid exposing it in pod spec
	// it is set via mounting the secret as files
	// this will remove the leftover env var in case of an upgrade from older operator version (older than 4.21)
	// as we preserve env vars on updates by merging the arrays and not replacing them.

	if len(c.Env) > 0 {
		filtered := c.Env[:0]
		for _, env := range c.Env {
			if env.Name != "NOOBAA_ROOT_SECRET" {
				filtered = append(filtered, env)
			}
		}
		c.Env = filtered
	}

	for j := range c.Env {
		switch c.Env[j].Name {
		case "AGENT_PROFILE":
			c.Env[j].Value = r.SetDesiredAgentProfile(c.Env[j].Value)

		case "POSTGRES_HOST":
			if r.shouldReconcileStandaloneDB() {
				c.Env[j].Value = r.NooBaaPostgresDB.Name + "-0." + r.NooBaaPostgresDB.Spec.ServiceName + "." + r.NooBaaPostgresDB.Namespace + ".svc"
			} else {
				// CNPG and external-pg both ship the host via mounted secret;
				// clear the default so noobaa-core reads POSTGRES_HOST_PATH
				c.Env[j].Value = ""
				c.Env[j].ValueFrom = nil
			}

		case "POSTGRES_HOST_RO":
			if r.shouldReconcileCNPGCluster() {
				//RO host is not part of the cnpg app secret, so we're setting it here
				c.Env[j].Value = r.CNPGCluster.Name + "-ro"
			}

		case "DB_TYPE":
			c.Env[j].Value = "postgres"

		case "OAUTH_AUTHORIZATION_ENDPOINT":
			if r.OAuthEndpoints != nil {
				c.Env[j].Value = r.OAuthEndpoints.AuthorizationEndpoint
			}

		case "OAUTH_TOKEN_ENDPOINT":
			if r.OAuthEndpoints != nil {
				c.Env[j].Value = r.OAuthEndpoints.TokenEndpoint
			}
		case "POSTGRES_USER":
			c.Env[j].Value = ""
			if r.shouldReconcileStandaloneDB() {
				c.Env[j].ValueFrom = &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: r.SecretDB.Name,
						},
						Key: "user",
					},
				}
			} else if r.shouldReconcileCNPGCluster() {
				// clear env. it will be passed by mounting the secret
				c.Env[j].ValueFrom = nil
			}
		case "POSTGRES_PASSWORD":
			c.Env[j].Value = ""
			if r.shouldReconcileStandaloneDB() {
				c.Env[j].ValueFrom = &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: r.SecretDB.Name,
						},
						Key: "password",
					},
				}
			} else if r.shouldReconcileCNPGCluster() {
				// clear env. it will be passed by mounting the secret
				c.Env[j].ValueFrom = nil
			}
		case "POSTGRES_CONNECTION_STRING":
			// clear env. it will be passed by mounting the secret
			c.Env[j].Value = ""
			c.Env[j].ValueFrom = nil
		case "POSTGRES_SSL_REQUIRED":
			if r.NooBaa.Spec.ExternalPgSSLRequired || r.shouldReconcileCNPGCluster() {
				c.Env[j].Value = "true"
			}
		case "POSTGRES_SSL_UNAUTHORIZED":
			if r.NooBaa.Spec.ExternalPgSSLUnauthorized || r.shouldReconcileCNPGCluster() {
				c.Env[j].Value = "true"
			}
		case "POSTGRES_DBNAME_PATH":
			c.Env[j].Value = postgresSecretMountPath + "/dbname"
		case "POSTGRES_PASSWORD_PATH":
			c.Env[j].Value = postgresSecretMountPath + "/password"
		case "POSTGRES_PORT_PATH":
			c.Env[j].Value = postgresSecretMountPath + "/port"
		case "POSTGRES_USER_PATH":
			c.Env[j].Value = postgresSecretMountPath + "/username"
		case "POSTGRES_HOST_PATH":
			c.Env[j].Value = postgresSecretMountPath + "/host"
		case "POSTGRES_CONNECTION_STRING_PATH":
			c.Env[j].Value = ""
			c.Env[j].ValueFrom = nil
			if r.ExternalPgSecret != nil {
				c.Env[j].Value = postgresSecretMountPath + "/db_url"
			}

		case "NODE_EXTRA_CA_CERTS":
			c.Env[j].Value = r.ApplyCAsToPods
		case "GUARANTEED_LOGS_PATH":
			if r.NooBaa.Spec.BucketLogging.LoggingType == nbv1.BucketLoggingTypeGuaranteed {
				c.Env[j].Value = r.BucketLoggingVolumeMount
			} else {
				c.Env[j].Value = ""
			}
		case "RESTRICT_RESOURCE_DELETION":
			// check if provider mode is enabled and signal the core
			annotationValue, annotationExists := util.GetAnnotationValue(r.NooBaa.Annotations, "MulticloudObjectGatewayProviderMode")
			annotationBoolVal := false
			if annotationExists {
				annotationBoolVal = strings.ToLower(annotationValue) == trueStr
			}
			if annotationBoolVal {
				c.Env[j].Value = trueStr
			} else {
				c.Env[j].Value = falseStr
			}

		case "NOOBAA_CORE_LEASE_NAME":
			c.Env[j].Value = r.CoreLease.Name
		case "NOTIFICATION_LOG_DIR":
			notification_log_dir_value := ""
			if r.NooBaa.Spec.BucketNotifications.Enabled {
				notification_log_dir_value = "/var/logs/notifications"
			}
			c.Env[j].Value = notification_log_dir_value

		case "BG_ADDR":
			if r.ServiceBgWorkers != nil && r.ServiceBgWorkers.Name != "" {
				c.Env[j].Value = r.bgWorkersServiceAddr()
			}
		}
	}

	util.ApplyTLSEnvVars(&c.Env, r.NooBaa.Spec.Security.APIServerSecurity)

	r.setDesiredS3TablesEnv(c)
}

// checks if the statefulset has parallel pod management policy
func hasParallelPodManagement(sts *appsv1.StatefulSet) bool {
	if sts.UID == "" {
		return false
	}
	return sts.Spec.PodManagementPolicy == appsv1.ParallelPodManagement
}

// How long to wait for the core StatefulSet to disappear after an orphan-propagation
// delete before returning a retryable reconcile error. Avoids util.KubeDelete's
// unbounded poll (and Panic) when finalizers leave the object terminating.
const coreStatefulSetDeleteWaitTimeout = 30 * time.Second

// ensures that the statefulset has parallel pod management policy
// PodManagementPolicy is immutable, so we need to delete the statefulset and create a new one
// can happen when upgrading from older operator versions
func (r *Reconciler) ensureParallelCoreStatefulSet() error {
	if !util.KubeCheckQuiet(r.CoreApp) {
		return nil
	}
	if hasParallelPodManagement(r.CoreApp) {
		return nil
	}

	if owner := metav1.GetControllerOf(r.CoreApp); owner != nil && owner.UID != r.NooBaa.UID {
		return fmt.Errorf(
			"%s StatefulSet is controlled by %s %s, not deleting it",
			r.CoreApp.Name, owner.Kind, owner.Name,
		)
	}

	current := r.CoreApp.Spec.PodManagementPolicy
	if current == "" {
		current = appsv1.OrderedReadyPodManagement
	}
	r.Logger.Infof(
		"upgrading %s StatefulSet to parallel pod startup (delete STS, keep pods, recreate) from %q",
		r.CoreApp.Name, current,
	)

	// Delete the StatefulSet and keep the pods. Use the reconcile context (bounded
	// wait below) instead of util.KubeDelete, which polls forever and can Panic.
	orphan := metav1.DeletePropagationOrphan
	if err := r.Client.Delete(r.Ctx, r.CoreApp, &client.DeleteOptions{PropagationPolicy: &orphan}); err != nil && !errors.IsNotFound(err) {
		return fmt.Errorf(
			"failed to delete %s StatefulSet for parallel pod startup upgrade (pods preserved): %w",
			r.CoreApp.Name, err,
		)
	}

	delCtx, cancel := context.WithTimeout(r.Ctx, coreStatefulSetDeleteWaitTimeout)
	defer cancel()
	err := wait.PollUntilContextCancel(delCtx, time.Second, true, func(ctx context.Context) (bool, error) {
		getErr := r.Client.Get(ctx, util.ObjectKey(r.CoreApp), r.CoreApp)
		if errors.IsNotFound(getErr) {
			return true, nil
		}
		if getErr != nil {
			return false, getErr
		}
		return false, nil
	})
	if err != nil {
		return fmt.Errorf(
			"waiting for %s StatefulSet deletion for parallel pod startup upgrade (will retry): %w",
			r.CoreApp.Name, err,
		)
	}

	clearStatefulSetServerFieldsForRecreate(r.CoreApp)
	return nil
}

// clearStatefulSetServerFieldsForRecreate removes server-owned metadata after the
// StatefulSet object was deleted. Without this, the next Create would reuse stale
// uid/resourceVersion from the deleted object.
func clearStatefulSetServerFieldsForRecreate(obj metav1.Object) {
	obj.SetResourceVersion("")
	obj.SetUID("")
	obj.SetGeneration(0)
	obj.SetCreationTimestamp(metav1.Time{})
	obj.SetDeletionTimestamp(nil)
	obj.SetDeletionGracePeriodSeconds(nil)
	obj.SetManagedFields(nil)
}

// SetDesiredCoreApp updates the CoreApp as desired for reconciling
func (r *Reconciler) SetDesiredCoreApp() error {
	if coreLabels, ok := r.NooBaa.Spec.Labels["core"]; ok {
		r.CoreApp.Spec.Template.Labels = coreLabels
	}
	if coreAnnotations, ok := r.NooBaa.Spec.Annotations["core"]; ok {
		r.CoreApp.Spec.Template.Annotations = coreAnnotations
	}
	r.CoreApp.Spec.Template.Labels["noobaa-core"] = r.Request.Name
	r.CoreApp.Spec.Template.Labels["noobaa-mgmt"] = r.Request.Name
	r.CoreApp.Spec.Selector.MatchLabels["noobaa-core"] = r.Request.Name
	r.CoreApp.Spec.ServiceName = r.ServiceMgmt.Name
	// Parallel startup so HA scale-down/recreate does not wait on NotReady standbys.
	r.CoreApp.Spec.PodManagementPolicy = appsv1.ParallelPodManagement
	// OnDelete avoids RollingUpdate stall on never-Ready HA standbys; see restartStaleCorePods.
	r.CoreApp.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{
		Type: appsv1.OnDeleteStatefulSetStrategyType,
	}

	podSpec := &r.CoreApp.Spec.Template.Spec
	terminationGracePeriodSeconds := r.coreTerminationGracePeriodSeconds()
	podSpec.TerminationGracePeriodSeconds = &terminationGracePeriodSeconds
	podSpec.ServiceAccountName = "noobaa-core"
	coreImageChanged := false

	desiredCoreReplicas := getDesiredCoreReplicas(r.NooBaa)
	r.CoreApp.Spec.Replicas = &desiredCoreReplicas

	// adding the missing Volumes from default podSpec
	podSpec.Volumes = r.DefaultCoreApp.Volumes

	// Upsert owned init containers from the default YAML so upgrades pick up
	// copy-leader-elect without wiping webhook-injected or other foreign inits
	// (KubeCheck loads the live STS over CoreApp).
	operatorImage := GetRunningOperatorImage()
	for i := range r.DefaultCoreApp.InitContainers {
		desired := *r.DefaultCoreApp.InitContainers[i].DeepCopy()
		if desired.Name == "copy-leader-elect" {
			desired.Image = operatorImage
		}
		found := false
		for j := range podSpec.InitContainers {
			if podSpec.InitContainers[j].Name == desired.Name {
				podSpec.InitContainers[j] = desired
				found = true
				break
			}
		}
		if !found {
			podSpec.InitContainers = append(podSpec.InitContainers, desired)
		}
	}

	// Upgrade cleanup: older core StatefulSets still had the noobaa-log-processor
	// sidecar. It now lives on bg-workers; remove any leftover container from the
	// existing core StatefulSet being reconciled.
	filtered := podSpec.Containers[:0]
	for i := range podSpec.Containers {
		if podSpec.Containers[i].Name == "noobaa-log-processor" {
			continue
		}
		filtered = append(filtered, podSpec.Containers[i])
	}
	clear(podSpec.Containers[len(filtered):])
	podSpec.Containers = filtered

	for i := range podSpec.Containers {
		c := &podSpec.Containers[i]

		if i < len(r.DefaultCoreApp.Containers) {
			// adding the missing VolumeMounts from default container
			c.VolumeMounts = r.DefaultCoreApp.Containers[i].VolumeMounts
			// adding the missing Env variable from default container
			util.MergeEnvArrays(&c.Env, &r.DefaultCoreApp.Containers[i].Env)
			// Sync Command so upgrades converge on the leader-elect wrap
			c.Command = append([]string(nil), r.DefaultCoreApp.Containers[i].Command...)
			// Sync container ports (drop legacy 8445 when BG is external)
			if len(r.DefaultCoreApp.Containers[i].Ports) > 0 {
				c.Ports = append([]corev1.ContainerPort(nil), r.DefaultCoreApp.Containers[i].Ports...)
			}
		}
		r.setDesiredCoreEnv(c)

		switch c.Name {
		case "core":

			if c.ReadinessProbe == nil {
				c.ReadinessProbe = &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						TCPSocket: &corev1.TCPSocketAction{
							Port: intstr.FromInt(8080),
						},
					},
					InitialDelaySeconds: 5,
					TimeoutSeconds:      2,
				}
			}

			if c.Image != r.NooBaa.Status.ActualImage {
				coreImageChanged = true
				c.Image = r.NooBaa.Status.ActualImage
			}
			r.setDesiredRootMasterKeyMounts(podSpec, c)

			util.ReflectEnvVariable(&c.Env, "HTTP_PROXY")
			util.ReflectEnvVariable(&c.Env, "HTTPS_PROXY")
			util.ReflectEnvVariable(&c.Env, "NO_PROXY")

			c.Resources = getCoreResources(r.NooBaa)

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

			// we want to check that the cm exists and also that it has data in it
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
					secretVolumeMounts := []corev1.VolumeMount{{
						Name:      notifSecret.Name,
						MountPath: "/etc/notif_connect/" + notifSecret.Name,
						ReadOnly:  true,
					}}
					util.MergeVolumeMountList(&c.VolumeMounts, &secretVolumeMounts)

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
	podSpec.Affinity = r.desiredCoreAffinity()
	podSpec.PriorityClassName = r.NooBaa.Spec.CorePriorityClassName

	if r.CoreApp.UID == "" {
		// generate info event for the first creation of noobaa
		if r.Recorder != nil {
			r.Recorder.Eventf(r.NooBaa, nil, corev1.EventTypeNormal,
				"NooBaaImage", "NooBaaImage", `Using NooBaa image %q for the creation of %q`, r.NooBaa.Status.ActualImage, r.NooBaa.Name)
		}
	} else {
		if coreImageChanged {
			// generate info event for the first creation of noobaa
			if r.Recorder != nil {
				r.Recorder.Eventf(r.NooBaa, nil, corev1.EventTypeNormal,
					"NooBaaImage", "NooBaaImage", `Updating NooBaa image to %q for %q`, r.NooBaa.Status.ActualImage, r.NooBaa.Name)
			}
		}

	}

	if r.CoreApp.Spec.Template.Annotations == nil {
		r.CoreApp.Spec.Template.Annotations = make(map[string]string)
	}

	r.CoreApp.Spec.Template.Annotations[coreConfigMapHashAnnotation] = r.CoreAppConfig.Annotations[coreConfigMapHashAnnotation]
	r.CoreApp.Spec.Template.Annotations[secv1.RequiredSCCAnnotation] = "noobaa-core"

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

	return nil
}

// ReconcileBackingStoreCredentials creates a CredentialsRequest resource if necessary and returns
// the bucket name allowed for the credentials. nil is returned if cloud credentials are not supported
func (r *Reconciler) ReconcileBackingStoreCredentials() error {
	// Skip if joining another NooBaa
	r.Logger.Info("Reconciling Backing Store Credentials")
	if r.JoinSecret != nil {
		return nil
	}
	// If default backing store is disabled
	if r.NooBaa.Spec.ManualDefaultBackingStore {
		r.Logger.Info("ManualDefaultBackingStore is true, Skip Reconciling Backing Store Credentials")
		return nil
	}

	if util.IsAWSPlatform() {
		return r.ReconcileAWSCredentials()
	}
	if util.IsAzurePlatformNonGovernment() {
		return r.ReconcileAzureCredentials()
	}
	if util.IsGCPPlatform() {
		return r.ReconcileGCPCredentials()
	}
	if util.IsIBMPlatform() {
		return r.ReconcileIBMCredentials()
	}
	return r.ReconcileRGWCredentials()
}

// ReconcileRGWCredentials creates a ceph objectstore user if a ceph objectstore exists in the same namespace
func (r *Reconciler) ReconcileRGWCredentials() error {
	r.Logger.Info("Not running in AWS. will attempt to create a ceph objectstore user")
	util.KubeCheck(r.CephObjectStoreUser)
	if r.CephObjectStoreUser.UID != "" {
		return nil
	}

	// Try to list ceph object store users to validate that the CRD is installed in the cluster.
	cephObjectStoreUserList := &cephv1.CephObjectStoreUserList{}
	if !util.KubeList(cephObjectStoreUserList, &client.ListOptions{Namespace: options.Namespace}) {
		r.Logger.Info("failed to list ceph objectstore user, the scrd might not be installed in the cluster")
		return nil
	}

	// Try to list the ceph object stores.
	cephObjectStoreList := &cephv1.CephObjectStoreList{}
	if !util.KubeList(cephObjectStoreList, &client.ListOptions{Namespace: options.Namespace}) {
		r.Logger.Info("failed to list ceph objectstore to use as backing store")
		return nil
	}
	if len(cephObjectStoreList.Items) == 0 {
		r.Logger.Info("did not find any ceph objectstore to use as backing store")
		return nil
	}

	// Log all stores and take the first one for not.
	// TODO: need to decide what to do if multiple objectstores in one namespace
	r.Logger.Infof("found %d ceph objectstores: %v", len(cephObjectStoreList.Items), cephObjectStoreList.Items)
	storeName := cephObjectStoreList.Items[0].Name
	r.Logger.Infof("using objectstore %q as a default backing store", storeName)

	// create ceph objectstore user
	r.CephObjectStoreUser.Spec.Store = storeName
	r.Own(r.CephObjectStoreUser)
	err := r.Client.Create(r.Ctx, r.CephObjectStoreUser)
	if err != nil {
		r.Logger.Errorf("got error on CephObjectStoreUser creation. error: %v", err)
		return err
	}
	return nil
}

// ReconcileAWSCredentials creates a CredentialsRequest resource if cloud credentials operator is available
func (r *Reconciler) ReconcileAWSCredentials() error {
	// check if we have the env var ROLEARN that indicates that this is an OpenShift AWS STS cluster
	// cluster admin set this env (either in the UI in ARN details or via Subscription yaml) and set the mode to manual
	// olm will then copy the env from the subscription to the operator deployment (which is where your operator can pick it up from)
	roleARN := os.Getenv(roleARNEnvVar)
	r.Logger.Infof("Getting role ARN: %s = %s", roleARNEnvVar, roleARN)
	if roleARN != "" {
		if !arn.IsARN(roleARN) {
			r.Logger.Errorf("error with cloud credentials request, provided role ARN is invalid: %q", roleARN)
			return fmt.Errorf("provided role ARN is invalid: %q", roleARN)
		}
		r.IsAWSSTSCluster = true
	}

	arnPrefix := "arn:aws:s3:::"
	awsRegion, err := util.GetAWSRegion()
	if err != nil {
		r.Logger.Errorf("Got error from util.GetAWSRegion(). will use arnPrefix=%q. error=%v", arnPrefix, err)
	} else if awsRegion == "us-gov-east-1" || awsRegion == "us-gov-west-1" {
		arnPrefix = "arn:aws-us-gov:s3:::"
	} else if awsRegion == "cn-north-1" || awsRegion == "cn-northwest-1" {
		// China regions use arn:aws-cn per https://docs.amazonaws.cn/en_us/aws/latest/userguide/ARNs.html
		arnPrefix = "arn:aws-cn:s3:::"
	}
	r.Logger.Info("Running in AWS. will create a CredentialsRequest resource")
	var bucketName string
	err = r.Client.Get(r.Ctx, util.ObjectKey(r.AWSCloudCreds), r.AWSCloudCreds)
	if err == nil {
		// credential request already exist. get the bucket name
		codec := cloudcredsv1.Codec
		awsProviderSpec := &cloudcredsv1.AWSProviderSpec{}
		err = codec.DecodeProviderSpec(r.AWSCloudCreds.Spec.ProviderSpec, awsProviderSpec)
		if err != nil {
			r.Logger.Error("error decoding providerSpec from cloud credentials request")
			return err
		}
		bucketName = strings.TrimPrefix(awsProviderSpec.StatementEntries[0].Resource, arnPrefix)
		r.Logger.Infof("found existing credential request for bucket %s, role ARN: %s", bucketName, roleARN)
		// since AWSSTSRoleARN is *string we will add the adderss of the variable roleARN only if it is not empty
		if r.IsAWSSTSCluster {
			r.DefaultBackingStore.Spec.AWSS3 = &nbv1.AWSS3Spec{
				TargetBucket:  bucketName,
				AWSSTSRoleARN: &roleARN,
			}
		} else {
			r.DefaultBackingStore.Spec.AWSS3 = &nbv1.AWSS3Spec{
				TargetBucket: bucketName,
			}
		}
		return nil
	}
	if meta.IsNoMatchError(err) || runtime.IsNotRegisteredError(err) {
		// cloud credentials crd is missing. skip this stage
		return nil
	}
	if errors.IsNotFound(err) {
		// credential request does not exist. create one
		r.Logger.Info("Creating CredentialsRequest resource")
		bucketName = r.generateBackingStoreTargetName()
		codec := cloudcredsv1.Codec
		awsProviderSpec := &cloudcredsv1.AWSProviderSpec{}
		err = codec.DecodeProviderSpec(r.AWSCloudCreds.Spec.ProviderSpec, awsProviderSpec)
		if err != nil {
			r.Logger.Error("error decoding providerSpec from cloud credentials request")
			return err
		}
		// fix creds request according to bucket name
		awsProviderSpec.StatementEntries[0].Resource = arnPrefix + bucketName
		awsProviderSpec.StatementEntries[1].Resource = arnPrefix + bucketName + "/*"
		// add fields related to STS to creds request (role ARN)
		if r.IsAWSSTSCluster {
			awsProviderSpec.STSIAMRoleARN = roleARN
		}

		updatedProviderSpec, err := codec.EncodeProviderSpec(awsProviderSpec)
		if err != nil {
			r.Logger.Error("error encoding providerSpec for cloud credentials request")
			return err
		}
		r.AWSCloudCreds.Spec.ProviderSpec = updatedProviderSpec
		// add fields related to STS to creds request (path)
		if r.IsAWSSTSCluster {
			r.AWSCloudCreds.Spec.CloudTokenPath = r.webIdentityTokenPath
		}
		r.Own(r.AWSCloudCreds)
		err = r.Client.Create(r.Ctx, r.AWSCloudCreds)
		if err != nil {
			r.Logger.Errorf("got error when trying to create credentials request for bucket %s (STSIAMRoleARN %s). %v",
				bucketName, roleARN, err)
			return err
		}
		r.DefaultBackingStore.Spec.AWSS3 = &nbv1.AWSS3Spec{
			TargetBucket: bucketName,
		}
		return nil
	}
	return err
}

// ReconcileAzureCredentials creates a CredentialsRequest resource if cloud credentials operator is available
func (r *Reconciler) ReconcileAzureCredentials() error {
	clientID := os.Getenv(clientIDEnvVar)
	if clientID != "" {
		r.IsAzureSTSCluster = true
	}
	resourcegroupID := os.Getenv(resourcegroupIDEnvVar)
	tenantID := os.Getenv(tenantIDEnvVar)
	subscriptionID := os.Getenv(subscriptionIDEnvVar)
	azureRegion := os.Getenv(azureRegionEnvVar)
	// The OCP console does not prompt for a region, and the Azure CCO documentation hardcoded region
	if azureRegion == "" {
		azureRegion = "centralus"
	}
	r.Logger.Infof("Getting Azure : %s = %s", clientIDEnvVar, clientID)

	r.Logger.Infof("Reconcile Azure STS with clientID: %s ", clientID)
	if !validateAzureSTSParams(clientID, resourcegroupID, tenantID, subscriptionID) {
		r.Logger.Errorf("One or more required param missing for Azure STS, clientID : %q", clientID)
		return fmt.Errorf("One or more required param missing for Azure STS, clientID: %q", clientID)
	}

	r.Logger.Info("Running in Azure. will create a CredentialsRequest resource")
	err := r.Client.Get(r.Ctx, util.ObjectKey(r.AzureCloudCreds), r.AzureCloudCreds)
	if err == nil {
		if r.IsAzureSTSCluster {
			r.DefaultBackingStore.Spec.AzureBlob = &nbv1.AzureBlobSpec{
				ClientId:        &clientID,
				TenantId:        &tenantID,
				SubscriptionId:  &subscriptionID,
				ResourcegroupId: &resourcegroupID,
			}
		} else {
			r.DefaultBackingStore.Spec.AzureBlob = &nbv1.AzureBlobSpec{}
		}
		return nil
	}

	if meta.IsNoMatchError(err) || runtime.IsNotRegisteredError(err) {
		return nil
	}
	if errors.IsNotFound(err) {
		// credential request does not exist. create one
		r.Logger.Info("Creating CredentialsRequest resource")

		codec := cloudcredsv1.Codec
		azureProviderSpec := &cloudcredsv1.AzureProviderSpec{}
		err = codec.DecodeProviderSpec(r.AzureCloudCreds.Spec.ProviderSpec, azureProviderSpec)
		if err != nil {
			r.Logger.Error("error decoding providerSpec from cloud credentials request")
			return err
		}
		// add fields related to STS to creds request
		if r.IsAzureSTSCluster {
			azureProviderSpec.AzureClientID = clientID
			azureProviderSpec.AzureTenantID = tenantID
			azureProviderSpec.AzureSubscriptionID = subscriptionID
			azureProviderSpec.AzureRegion = azureRegion
		}
		updatedProviderSpec, err := codec.EncodeProviderSpec(azureProviderSpec)
		if err != nil {
			r.Logger.Error("error encoding providerSpec for cloud credentials request")
			return err
		}
		r.AzureCloudCreds.Spec.ProviderSpec = updatedProviderSpec
		// add fields related to STS to creds request (path)
		if r.IsAzureSTSCluster {
			r.AzureCloudCreds.Spec.CloudTokenPath = r.webIdentityTokenPath
		}

		r.Own(r.AzureCloudCreds)
		err = r.Client.Create(r.Ctx, r.AzureCloudCreds)
		if err != nil {
			r.Logger.Errorf("got error when trying to create credentials request for azure. %v", err)
			return err
		}
		return nil
	}
	return err
}

// ReconcileGCPCredentials creates a CredentialsRequest resource if cloud credentials operator is available
func (r *Reconciler) ReconcileGCPCredentials() error {
	// check if we have the envs that indicates that this is an OpenShift GCP WIF (STS) cluster:
	// PROJECT_NUMBER, POOL_ID, PROVIDER_ID (all 3 of them create the AUDIENCE), and SERVICE_ACCOUNT_EMAIL
	// cluster admin set this env (either in the UI or via Subscription yaml) and set the mode to manual
	// olm will then copy the env from the subscription to the operator deployment (which is where your operator can pick it up from)
	projectNumber := os.Getenv(gcpProjectNumberEnvVar)
	poolId := os.Getenv(gcpPoolIdEnvVar)
	providerId := os.Getenv(gcpProviderIdEnvVar)
	serviceAccountEmail := os.Getenv(gcpServiceAccountEmailEnvVar)

	if projectNumber != "" || poolId != "" || providerId != "" || serviceAccountEmail != "" {
		r.Logger.Infof("GCP WIF (STS) cluster: %s=%s %s=%s %s=%s %s=%s",
			gcpProjectNumberEnvVar, projectNumber, gcpPoolIdEnvVar, poolId,
			gcpProviderIdEnvVar, providerId, gcpServiceAccountEmailEnvVar, serviceAccountEmail,
		)
		if err := util.ValidateGCPWIFParams(projectNumber, poolId, providerId, serviceAccountEmail); err != nil {
			r.Logger.Errorf("Invalid GCP WIF (STS) parameters: %v", err)
			return fmt.Errorf("invalid GCP WIF (STS) parameters: %w", err)
		}
		r.IsGCPSTSCluster = true
	}

	r.Logger.Info("Running on GCP. will create a CredentialsRequest resource")
	err := r.Client.Get(r.Ctx, util.ObjectKey(r.GCPCloudCreds), r.GCPCloudCreds)
	if err == nil || meta.IsNoMatchError(err) || runtime.IsNotRegisteredError(err) {
		return nil
	}
	if errors.IsNotFound(err) {
		// credential request does not exist. create one
		r.Logger.Info("Creating CredentialsRequest resource")
		if r.IsGCPSTSCluster {
			codec := cloudcredsv1.Codec
			gcpProviderSpec := &cloudcredsv1.GCPProviderSpec{}
			err = codec.DecodeProviderSpec(r.GCPCloudCreds.Spec.ProviderSpec, gcpProviderSpec)
			if err != nil {
				r.Logger.Error("error decoding providerSpec from cloud credentials request")
				return err
			}
			gcpProviderSpec.Audience = util.GoogleWIFAudience(projectNumber, poolId, providerId)
			gcpProviderSpec.ServiceAccountEmail = serviceAccountEmail
			updatedProviderSpec, err := codec.EncodeProviderSpec(gcpProviderSpec)
			if err != nil {
				r.Logger.Error("error encoding providerSpec for cloud credentials request")
				return err
			}
			r.GCPCloudCreds.Spec.ProviderSpec = updatedProviderSpec
			r.GCPCloudCreds.Spec.CloudTokenPath = r.webIdentityTokenPath
		}
		r.Own(r.GCPCloudCreds)
		err = r.Client.Create(r.Ctx, r.GCPCloudCreds)
		if err != nil {
			r.Logger.Errorf("got error when trying to create credentials request for GCP. %v", err)
			return err
		}
		return nil
	}
	return err
}

// ReconcileIBMCredentials sets IsIBMCloud to indicate operator is running in IBM Cloud
func (r *Reconciler) ReconcileIBMCredentials() error {
	// Currently IBM Cloud is not supported by cloud credential operator
	// In IBM Cloud, the COS Creds will be provided through Secret.
	r.Logger.Info("Running in IBM Cloud")
	util.KubeCheck(r.IBMCosBucketCreds)
	if r.IBMCosBucketCreds.UID == "" {
		r.Logger.Infof("%q secret is not present", r.IBMCosBucketCreds.Name)
		return nil
	}
	return nil
}

// SetDesiredAgentProfile updates the value of the AGENT_PROFILE env
func (r *Reconciler) SetDesiredAgentProfile(profileString string) string {
	agentProfile := map[string]interface{}{}
	err := json.Unmarshal([]byte(profileString), &agentProfile)
	if err != nil {
		r.Logger.Infof("SetDesiredAgentProfile: ignore non-json AGENT_PROFILE value %q: %v", profileString, err)
	}
	agentProfile["image"] = r.NooBaa.Status.ActualImage
	if r.NooBaa.Spec.PVPoolDefaultStorageClass != nil {
		agentProfile["storage_class"] = *r.NooBaa.Spec.PVPoolDefaultStorageClass
	} else {
		delete(agentProfile, "storage_class")
	}
	profileBytes, err := json.Marshal(agentProfile)
	util.Panic(err)
	return string(profileBytes)
}

func (r *Reconciler) setKMSConditionStatus(s corev1.ConditionStatus) {
	conditions := &r.NooBaa.Status.Conditions
	conditionsv1.SetStatusCondition(conditions, conditionsv1.Condition{
		LastHeartbeatTime: metav1.NewTime(time.Now()),
		Type:              nbv1.ConditionTypeKMSStatus,
		Status:            s,
	})
	r.Logger.Infof("setKMSConditionStatus %v", s)
}

func (r *Reconciler) reportKMSConditionStatus() {
	conditions := &r.NooBaa.Status.Conditions
	cond := conditionsv1.FindStatusCondition(*conditions, nbv1.ConditionTypeKMSStatus)
	if cond == nil {
		util.Logger().Printf("❌ Missing KMS status: %q\n", nbv1.ConditionTypeKMSStatus)
		return
	}

	st := cond.Status
	var kmsStatusBadge string
	if kms.StatusValid(st) {
		kmsStatusBadge = "✅"
	} else {
		kmsStatusBadge = "❌"
	}
	util.Logger().Printf("%v KMS status: %q\n", kmsStatusBadge, st)
}

func (r *Reconciler) setKMSConditionType(t string) {
	conditions := &r.NooBaa.Status.Conditions
	conditionsv1.SetStatusCondition(conditions, conditionsv1.Condition{
		LastHeartbeatTime: metav1.NewTime(time.Now()),
		Type:              nbv1.ConditionTypeKMSType,
		Status:            corev1.ConditionStatus(t),
	})
	r.Logger.Infof("setKMSConditionType %v", t)
}

// ReconcileRootSecret choose KMS for root secret key
func (r *Reconciler) ReconcileRootSecret() error {
	// External KMS Spec
	connectionDetails := r.NooBaa.Spec.Security.KeyManagementService.ConnectionDetails
	authTokenSecretName := r.NooBaa.Spec.Security.KeyManagementService.TokenSecretName

	k, err := kms.NewKMS(connectionDetails, authTokenSecretName, r.Request.Name, r.Request.Namespace, string(r.NooBaa.UID))
	if err != nil {
		r.Logger.Errorf("ReconcileRootSecret, NewKMS error %v", err)
		r.setKMSConditionStatus(nbv1.ConditionKMSInvalid)
		return err
	}
	r.setKMSConditionType(k.Type)

	conditionStatus := nbv1.ConditionKMSSync // default condition status
	if err := k.Get(); err != nil {
		if err != secrets.ErrInvalidSecretId {
			// Unknown get error
			r.Logger.Errorf("ReconcileRootSecret, KMS Get error %v", err)
			r.setKMSConditionStatus(nbv1.ConditionKMSErrorRead)
			return err
		}

		// the KMS root key was empty
		// Initialize external KMS with a randomly generated key
		err = k.Set(util.RandomBase64(32))
		if err != nil {
			r.Logger.Errorf("ReconcileRootSecret, KMS Set error %v", err)
			r.setKMSConditionStatus(nbv1.ConditionKMSErrorWrite)
			return err
		}
		// The key was set the first time - status init
		conditionStatus = nbv1.ConditionKMSInit
	}

	// Set the value from KMS
	err = k.Reconcile(r)
	if err != nil {
		r.Logger.Errorf("ReconcileRootSecret, KMS reconcile error %v", err)
		r.setKMSConditionStatus(nbv1.ConditionKMSErrorSecretReconcile)
		return err
	}

	r.setKMSConditionStatus(conditionStatus)

	if err := r.ReconcileKeyRotation(); err != nil {
		return err
	}

	return nil
}

// ReconcileKeyRotation checks if key rotation is enabled
// if so creates a cron job to run every time set
func (r *Reconciler) ReconcileKeyRotation() error {
	r.Logger.Infof("ReconcileKeyRotation, KMS Starting")

	if len(r.SecretRootMasterKey) > 0 {
		// key rotation not supported by the KMS backend
		r.Logger.Infof("ReconcileKeyRotation, KMS skip reconcile, disabled by configuration")
		return nil
	}

	enabledKeyRotation := r.NooBaa.Spec.Security.KeyManagementService.EnableKeyRotation
	if !enabledKeyRotation {
		r.Logger.Infof("ReconcileKeyRotation, KMS skip reconcile, single master root mode")
		return nil
	}
	scheduleCronSpec := r.NooBaa.Spec.Security.KeyManagementService.Schedule
	if len(scheduleCronSpec) == 0 {
		r.Logger.Infof("ReconcileKeyRotation, KMS default monthly rotation schedule")
		scheduleCronSpec = "0 0 1 * *" // “At 00:00 on day-of-month 1.”
	}

	schedule, err := cron.ParseStandard(scheduleCronSpec)
	if err != nil {
		r.Logger.Errorf("ReconcileKeyRotation, KMS rotation schedule parse error: %v", err)
		return err
	}
	lastTime := r.NooBaa.Status.LastKeyRotateTime.Time
	now := time.Now()
	if lastTime.IsZero() {
		r.Logger.Infof("ReconcileKeyRotation, KMS skip reconcile: initial set LastKeyRotateTime %v", now)
		r.NooBaa.Status.LastKeyRotateTime = metav1.Time{Time: now}
		return nil
	}
	nextSchedule := schedule.Next(lastTime)

	r.Logger.Infof("ReconcileKeyRotation, KMS rotation nextSchedule: %v", nextSchedule)
	if nextSchedule.After(now) {
		r.Logger.Infof("ReconcileKeyRotation, KMS skip reconcile, now %v before nextSchedule %v", now, nextSchedule)
		return nil
	}
	err = r.keyRotate()
	if err != nil {
		r.Logger.Errorf("ReconcileKeyRotation, KMS keyRotate error %v", err)
		return err
	}
	r.Logger.Infof("ReconcileKeyRotation, KMS Updating Last Key Rotate time: %v", now)
	r.NooBaa.Status.LastKeyRotateTime = metav1.Time{Time: now}

	return nil
}

// keyRotate sets new master root key
// and starts change propogation to the nooba pods
func (r *Reconciler) keyRotate() error {
	r.Logger.Infof("Key rotation started at %v", time.Now())
	if len(r.SecretRootMasterKey) > 0 {
		return fmt.Errorf("Master root key rotation is not supported by the KMS backend")
	}

	// KMS Spec
	connectionDetails := r.NooBaa.Spec.Security.KeyManagementService.ConnectionDetails
	authTokenSecretName := r.NooBaa.Spec.Security.KeyManagementService.TokenSecretName

	k, err := kms.NewKMS(connectionDetails, authTokenSecretName, r.Request.Name, r.Request.Namespace, string(r.NooBaa.UID))
	if err != nil {
		r.Logger.Errorf("keyRotate, NewKMS error %v", err)
		r.setKMSConditionStatus(nbv1.ConditionKMSInvalid)
		return err
	}

	err = k.Get()
	if err != nil {
		r.Logger.Errorf("keyRotate, KMS Get error %v", err)
		r.setKMSConditionStatus(nbv1.ConditionKMSErrorRead)
		return err
	}

	// Generate new random root key and set it in the KMS
	// Key - rotate begins
	err = k.Set(util.RandomBase64(32))
	if err != nil {
		r.Logger.Errorf("keyRotate, KMS Set error %v", err)
		r.setKMSConditionStatus(nbv1.ConditionKMSErrorWrite)
		return err
	}

	// Set the value from KMS
	// Set new root key with system reconciler
	// to propogate change to noobaa pods
	err = k.Reconcile(r)
	if err != nil {
		r.Logger.Errorf("keyRotate, KMS reconcile error %v", err)
		r.setKMSConditionStatus(nbv1.ConditionKMSErrorSecretReconcile)
		return err
	}

	r.setKMSConditionStatus(nbv1.ConditionKMSKeyRotate)

	return nil
}

// ReconcileSecretMap sets the root master key for rotating key / map
func (r *Reconciler) ReconcileSecretMap(data map[string]string) error {
	if data == nil {
		return fmt.Errorf("system Reconciler ReconcileSecretMap data is nil")
	}
	sixMonthAgo := time.Now().AddDate(0, -6, 0)
	r.Logger.Infof("ReconcileSecretMap: searching for keys older than %v", sixMonthAgo)
	// this will remove keys that are older than 6 months ago and will leave at least 50 keys
	numDeletedKeys, err := kms.RemoveOldKeysFromSecret(data, sixMonthAgo, 50)
	if err != nil {
		return fmt.Errorf("Failed removing old keys from secret %w", err)
	}
	if err := r.ReconcileObject(r.SecretRootMasterMap, func() error {
		if numDeletedKeys > 0 {
			r.Logger.Infof("ReconcileSecretMap: removed %d old keys from mounted secret", numDeletedKeys)
			r.SecretRootMasterMap.Data = nil
		}
		r.SecretRootMasterMap.StringData = data
		return nil
	}); err != nil {
		return err
	}
	return nil
}

// ReconcileSecretString sets the root master key for single string secret
func (r *Reconciler) ReconcileSecretString(data string) error {
	if len(data) == 0 {
		return fmt.Errorf("system Reconciler ReconcileSecretString data len is zero")
	}
	r.SecretRootMasterKey = data
	return nil
}

func (r *Reconciler) reconcileRbac(scc, sa, role, binding string) error {
	SCC := util.KubeObject(scc).(*secv1.SecurityContextConstraints)
	if ok := util.KubeApply(SCC); ok {
		r.Logger.Infof("ReconcileRbac: SCC %q", SCC.Name)
	}

	SA := util.KubeObject(sa).(*corev1.ServiceAccount)
	SA.Namespace = options.Namespace
	if err := r.ReconcileObject(SA, nil); err != nil {
		return err
	}
	Role := util.KubeObject(role).(*rbacv1.Role)
	Role.Namespace = options.Namespace
	if err := r.ReconcileObject(Role, nil); err != nil {
		return err
	}
	RoleBinding := util.KubeObject(binding).(*rbacv1.RoleBinding)
	RoleBinding.Namespace = options.Namespace
	if err := r.ReconcileObject(RoleBinding, nil); err != nil {
		return err
	}

	return nil
}

// reconcileBgExecutorsRBAC creates bg-executors scc, role, rolebinding and service account
func (r *Reconciler) reconcileBgExecutorsRBAC() error {
	return r.reconcileRbac(
		bundle.File_deploy_scc_bg_executors_yaml,
		bundle.File_deploy_service_account_bg_executors_yaml,
		bundle.File_deploy_role_bg_executors_yaml,
		bundle.File_deploy_role_binding_bg_executors_yaml)
}

// reconcileDBRBAC creates DB scc, role, rolebinding and service account
func (r *Reconciler) reconcileDBRBAC() error {
	return r.reconcileRbac(
		bundle.File_deploy_scc_db_yaml,
		bundle.File_deploy_service_account_db_yaml,
		bundle.File_deploy_role_db_yaml,
		bundle.File_deploy_role_binding_db_yaml)
}

// ReconcileDB choose between different types of DB
func (r *Reconciler) ReconcileDB() error {

	if r.NooBaa.Spec.ExternalPgSecret != nil {
		return nil
	}

	if err := r.reconcileDBRBAC(); err != nil {
		return err
	}

	// those are config maps required by the NooBaaPostgresDB StatefulSet,
	// if the configMap was not created at this step, NooBaaPostgresDB
	// would fail to start.

	isDBConfUpdated, reconcileDbError := r.ReconcileDBConfigMap(r.PostgresDBConf, r.SetDesiredPostgresDBConf)
	if reconcileDbError != nil {
		return reconcileDbError
	}

	result, reconcilePostgresError := r.reconcileObjectAndGetResult(r.NooBaaPostgresDB, r.SetDesiredNooBaaDB, false)
	if reconcilePostgresError != nil {
		return reconcilePostgresError
	}
	if !r.isObjectUpdated(result) && (isDBConfUpdated) {
		r.Logger.Warn("One of the db configMap was updated but not postgres db")
		restartError := r.RestartDbPods()
		if restartError != nil {
			r.Logger.Warn("Unable to restart db pods")
		}

	}
	return nil
}

// ReconcileDBConfigMap reconcile provided postgres db config map
func (r *Reconciler) ReconcileDBConfigMap(cm *corev1.ConfigMap, desiredFunc func() error) (bool, error) {
	r.Own(cm)
	result, error := r.reconcileObjectAndGetResult(cm, desiredFunc, false)
	if error != nil {
		return false, fmt.Errorf("could not update Postgres DB configMap %q in Namespace %q", cm.Name, cm.Namespace)
	}
	return r.isObjectUpdated(result), nil
}

// ReconcileODFPersistentLoggingPVC ensures a persistent logging pvc (either for bucket logging or bucket notificatoins)
// is properly configured. If needed and possible, allocate one from CephFS
func (r *Reconciler) ReconcileODFPersistentLoggingPVC(
	fieldName string,
	errorName string,
	errorText string,
	pvcName *string,
	pvc *corev1.PersistentVolumeClaim) error {

	log := r.Logger.WithField("func", "ReconcileODFPersistentLoggingPVC")

	// Return if persistent logging PVC already exists
	if pvcName != nil {
		pvc.Name = *pvcName
		log.Infof("PersistentLoggingPVC %s already exists and supports RWX access mode. Skipping ReconcileODFPersistentLoggingPVC.", *pvcName)
		return nil
	}

	util.KubeCheck(pvc)
	if pvc.UID != "" {
		log.Infof("Persistent logging PVC %s already exists. Skipping creation.", pvc.Name)
		return nil
	}

	if !r.preparePersistentLoggingPVC(pvc, fieldName) {
		return util.NewPersistentError(errorName, errorText)
	}
	r.Own(pvc)

	log.Infof("Persistent logging PVC %s does not exist. Creating...", pvc.Name)
	err := r.Client.Create(r.Ctx, pvc)
	if err != nil {
		return err
	}

	return nil

}

// prepare persistent logging pvc
func (r *Reconciler) preparePersistentLoggingPVC(pvc *corev1.PersistentVolumeClaim, fieldName string) bool {
	pvc.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}

	sc := &storagev1.StorageClass{
		TypeMeta:   metav1.TypeMeta{Kind: "StorageClass"},
		ObjectMeta: metav1.ObjectMeta{Name: "ocs-storagecluster-cephfs"},
	}

	// fallback to cephfs storageclass to create persistent logging pvc if running on ODF
	if util.KubeCheck(sc) {
		r.Logger.Infof("%s not provided, defaulting to 'cephfs' storage class %s to create persistent logging pvc", fieldName, sc.Name)
		pvc.Spec.StorageClassName = &sc.Name
		return true
	} else {
		return false
	}
}

// SetDesiredPostgresDBConf fill desired postgres db config map
func (r *Reconciler) SetDesiredPostgresDBConf() error {
	dbConfigYaml := util.KubeObject(bundle.File_deploy_internal_configmap_postgres_db_yaml).(*corev1.ConfigMap)
	r.PostgresDBConf.Data = dbConfigYaml.Data

	overrideField := "noobaa-postgres.conf"
	operator := r.NooBaa
	if operator.Spec.DBConf != nil {
		// If the user has specified a custom "dbConf" in the NooBaa CR then proceed to append that configuration
		// to the pre-defined configuration
		r.PostgresDBConf.Data[overrideField] = dbConfigYaml.Data[overrideField] + "\n" + *operator.Spec.DBConf
	}

	return nil
}

// RestartDbPods restart db pods
func (r *Reconciler) RestartDbPods() error {
	r.Logger.Warn("Restarting postgres db pods")

	dbPodList := &corev1.PodList{}
	dbPodSelector, _ := labels.Parse("noobaa-db=postgres")
	if !util.KubeList(dbPodList, &client.ListOptions{Namespace: options.Namespace, LabelSelector: dbPodSelector}) {
		return fmt.Errorf("failed to list db pods in Namespace %q", options.Namespace)
	}
	for _, pod := range dbPodList.Items {
		if pod.DeletionTimestamp == nil {
			util.KubeDeleteNoPolling(&pod)
		}
	}
	return nil
}

// SetDesiredCoreAppConfig initiate the config map with predifined environment variables and their values
func (r *Reconciler) SetDesiredCoreAppConfig() error {
	// Reowning the ConfigMap, incase the CreateOrUpdate removed the OwnerRefernce
	r.Own(r.CoreAppConfig)

	// When adding a new env var, make sure to add it to the sts/deployment as well
	// see "NOOBAA_DISABLE_COMPRESSION" as an example
	DefaultConfigMapData := map[string]string{
		"NOOBAA_DISABLE_COMPRESSION":   "false",
		"DISABLE_DEV_RANDOM_SEED":      "true",
		"NOOBAA_LOG_LEVEL":             "default_level",
		"NOOBAA_LOG_COLOR":             "true",
		"ROLLBACK_N2N_TO_ICE":          "false",
		"NOOBAA_METRICS_AUTH_ENABLED":  "true",
		"NOOBAA_VERSION_AUTH_ENABLED":  "true",
		"ENDPOINT_SYSTEM_STORE_SOURCE": "core", // by default, load the system store in the endpoint from the core instead of the DB
		"OPERATOR_LOG_LEVEL":           "info",
		"NOOBAA_CORE_LEASE_DURATION":   "20s",
		"NOOBAA_CORE_RENEW_DEADLINE":   "10s",
		"NOOBAA_CORE_RETRY_PERIOD":     "3s",
		"NOOBAA_CORE_SHUTDOWN_GRACE":   "25s",
		"NOOBAA_CORE_LOST_GRACE":       "8s",
	}
	for key, value := range DefaultConfigMapData {
		if _, ok := r.CoreAppConfig.Data[key]; !ok {
			r.CoreAppConfig.Data[key] = value
		}
	}

	if r.CoreAppConfig.Annotations == nil {
		r.CoreAppConfig.Annotations = make(map[string]string)
	}
	// Exclude operator-only keys from the hash so that changing them
	// does not trigger a rolling restart of core/endpoint pods.
	operatorOnlyKeys := map[string]bool{"OPERATOR_LOG_LEVEL": true}
	coreData := make(map[string]string, len(r.CoreAppConfig.Data))
	for k, v := range r.CoreAppConfig.Data {
		if !operatorOnlyKeys[k] {
			coreData[k] = v
		}
	}
	r.CoreAppConfig.Annotations[coreConfigMapHashAnnotation] = util.GetCmDataHash(coreData)

	return nil
}

func isCoreHAEnabled(nooBaa *nbv1.NooBaa) bool {
	// Omitted/false keeps HA enabled; only an explicit disableCoreHA=true uses 1 replica.
	return !nooBaa.Spec.DisableCoreHA
}

func getDesiredCoreReplicas(nooBaa *nbv1.NooBaa) int32 {
	if isCoreHAEnabled(nooBaa) {
		return options.CoreHAReplicaCount
	}
	return 1
}

// desiredCoreAffinity returns pod affinity for noobaa-core.
// When Core HA is on, adds preferred anti-affinity for hostname so replicas prefer
// different nodes. if spec.affinity.topologyKey is set, adds preferred anti-affinity for that
// topology domain too.
func (r *Reconciler) desiredCoreAffinity() *corev1.Affinity {

	if r.NooBaa == nil {
		return nil
	}

	base := r.GetAffinity()
	if base != nil {
		base = base.DeepCopy()
	}

	if !isCoreHAEnabled(r.NooBaa) {
		return base
	}

	if base == nil {
		base = &corev1.Affinity{}
	}

	topologyKey := ""
	if r.NooBaa.Spec.Affinity != nil {
		topologyKey = r.NooBaa.Spec.Affinity.TopologyKey
	}

	peerLabels := map[string]string{"noobaa-core": r.Request.Name}
	//when core HA is enabled, always add preferred anti-affinity for hostname
	ensurePreferredAntiAffinity(base, peerLabels, corev1.LabelHostname)
	// if added by the user, also add the topology key to the preferred anti-affinity
	if topologyKey != "" && topologyKey != corev1.LabelHostname {
		ensurePreferredAntiAffinity(base, peerLabels, topologyKey)
	}
	return base
}

func ensurePreferredAntiAffinity(aff *corev1.Affinity, matchLabels map[string]string, topologyKey string) {
	term := corev1.WeightedPodAffinityTerm{
		Weight: 100,
		PodAffinityTerm: corev1.PodAffinityTerm{
			TopologyKey: topologyKey,
			LabelSelector: &metav1.LabelSelector{
				MatchLabels: maps.Clone(matchLabels),
			},
		},
	}
	if aff.PodAntiAffinity == nil {
		aff.PodAntiAffinity = &corev1.PodAntiAffinity{}
	}
	//don't add the same preferred anti-affinity again
	if hasEquivalentPreferredAntiAffinity(aff.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution, matchLabels, topologyKey) {
		return
	}
	//add the preferred anti-affinity to the affinity
	aff.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution = append(
		aff.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution, term)
}

func hasEquivalentPreferredAntiAffinity(terms []corev1.WeightedPodAffinityTerm, matchLabels map[string]string, topologyKey string) bool {
	for i := range terms {
		t := &terms[i]
		if t.PodAffinityTerm.TopologyKey != topologyKey {
			continue
		}
		if t.PodAffinityTerm.LabelSelector == nil {
			continue
		}
		selector := t.PodAffinityTerm.LabelSelector
		if len(selector.MatchExpressions) == 0 && maps.Equal(selector.MatchLabels, matchLabels) {
			return true
		}
	}
	return false
}

// coreTerminationGracePeriodSeconds returns how many seconds Kubernetes should
// give the core pod to shut down after it is told to stop. We size this from
// NOOBAA_CORE_SHUTDOWN_GRACE in noobaa-config, plus a little extra so
// leader-elect can finish stopping core and releasing the lease. If that
// config value is missing or invalid, we use the built-in default (40 seconds).
func (r *Reconciler) coreTerminationGracePeriodSeconds() int64 {
	shutdownGrace := time.Duration(0)
	if raw := strings.TrimSpace(r.CoreAppConfig.Data["NOOBAA_CORE_SHUTDOWN_GRACE"]); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			shutdownGrace = d
		}
	}
	return leaderelect.RecommendedTerminationGracePeriod(shutdownGrace)
}

// restartStaleCorePods deletes one outdated core pod per reconcile when the
// StatefulSet uses OnDelete. A pod is outdated if its config hash or
// controller revision does not match the desired StatefulSet. We only delete
// one at a time and skip if a delete is already in progress. also prefer deleting
// the standby pod over the leader pod, to minimize downtime.
func (r *Reconciler) restartStaleCorePods() error {
	if r.CoreApp.UID == "" {
		return nil
	}
	// Refresh status (UpdateRevision) after the STS reconcile.
	if !util.KubeCheckQuiet(r.CoreApp) {
		return nil
	}

	// Get the desired config hash and update revision.
	desiredHash := ""
	if r.CoreApp.Spec.Template.Annotations != nil {
		desiredHash = r.CoreApp.Spec.Template.Annotations[coreConfigMapHashAnnotation]
	}
	updateRevision := r.CoreApp.Status.UpdateRevision

	podList := &corev1.PodList{}
	if !util.KubeList(podList, client.InNamespace(r.Request.Namespace), client.MatchingLabels{"noobaa-core": r.Request.Name}) {
		return fmt.Errorf("failed listing core pods to restart stale revisions")
	}

	pod := pickStaleCorePodToDelete(podList.Items, desiredHash, updateRevision)
	if pod == nil {
		return nil
	}
	r.Logger.Warnf("deleting outdated core pod %q (OnDelete) desiredHash=%q updateRevision=%q",
		pod.Name, desiredHash, updateRevision)
	util.KubeDeleteNoPolling(pod)
	return nil
}

// pickStaleCorePodToDelete chooses one outdated pod to delete for an OnDelete roll.
// If any pod is already deleting, returns nil so we wait. Prefers a non-Ready
// (standby) stale pod over a Ready (leader) one when both are outdated.
func pickStaleCorePodToDelete(pods []corev1.Pod, desiredHash, updateRevision string) *corev1.Pod {
	var staleStandby, staleLeader *corev1.Pod
	for i := range pods {
		pod := &pods[i]
		// Only delete one outdated core pod at a time so HA can keep at least one core pod running to assume leadership.
		if pod.DeletionTimestamp != nil {
			return nil
		}
		if !isCorePodStale(pod, desiredHash, updateRevision) {
			continue
		}
		if isPodReady(pod) {
			if staleLeader == nil {
				staleLeader = pod
			}
			continue
		}
		if staleStandby == nil {
			staleStandby = pod
		}
	}
	if staleStandby != nil {
		return staleStandby
	}
	return staleLeader
}

// compares pod config hash and update revision to statefulset values to check if pod needs to be updated
func isCorePodStale(pod *corev1.Pod, desiredHash, updateRevision string) bool {
	if pod == nil {
		return false
	}
	if desiredHash != "" {
		podHash := ""
		if pod.Annotations != nil {
			podHash = pod.Annotations[coreConfigMapHashAnnotation]
		}
		if podHash != "" && podHash != desiredHash {
			return true
		}
	}
	if updateRevision == "" || pod.Labels == nil {
		return false
	}
	podRevision := pod.Labels[appsv1.ControllerRevisionHashLabelKey]
	return podRevision != "" && podRevision != updateRevision
}

// SetDesiredCoreLease updates the core Lease as desired for reconciling
func (r *Reconciler) SetDesiredCoreLease() error {
	if r.CoreLease.Labels == nil {
		r.CoreLease.Labels = map[string]string{}
	}
	r.CoreLease.Labels["app"] = "noobaa"
	r.CoreLease.Labels["noobaa-core-lease"] = r.Request.Name
	return nil
}

func findLocalStorageClass() (string, error) {
	lsoStorageClassNames := []string{}
	scList := &storagev1.StorageClassList{}
	util.KubeList(scList)
	for _, sc := range scList.Items {
		if sc.Annotations["storageclass.kubernetes.io/is-default-class"] == "true" {
			return sc.Name, nil
		}
		if sc.Provisioner == "kubernetes.io/no-provisioner" {
			lsoStorageClassNames = append(lsoStorageClassNames, sc.Name)
		}
	}
	if len(lsoStorageClassNames) == 0 {
		return "", fmt.Errorf("Error: found no LSO storage class and no storage class was marked as default")
	}
	if len(lsoStorageClassNames) > 1 {
		return "", fmt.Errorf("Error: found more than one LSO storage class and none was marked as default")
	}
	return lsoStorageClassNames[0], nil
}

// validateAzureSTSParams validates Azure STS parameters.
// If any one of the four parameters (clientID, resourcegroupID, tenantID, subscriptionID) is provided,
// all four must have valid (non-empty) values. Otherwise, workload identity authentication will fail.
// Returns true if either all parameters are provided or none are provided.
func validateAzureSTSParams(clientID, resourcegroupID, tenantID, subscriptionID string) bool {
	count := 0
	if clientID != "" {
		count++
	}
	if resourcegroupID != "" {
		count++
	}
	if tenantID != "" {
		count++
	}
	if subscriptionID != "" {
		count++
	}
	return count == 0 || count == 4
}
