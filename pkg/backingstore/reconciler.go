package backingstore

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"strings"
	"time"

	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	"github.com/noobaa/noobaa-operator/v5/pkg/bundle"
	"github.com/noobaa/noobaa-operator/v5/pkg/constants"
	"github.com/noobaa/noobaa-operator/v5/pkg/nb"
	"github.com/noobaa/noobaa-operator/v5/pkg/options"
	"github.com/noobaa/noobaa-operator/v5/pkg/system"
	"github.com/noobaa/noobaa-operator/v5/pkg/util"
	"github.com/noobaa/noobaa-operator/v5/pkg/validations"

	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// ModeInfo holds local information for a backing store mode.
type ModeInfo struct {
	Phase    nbv1.BackingStorePhase
	Severity string
}

var bsModeInfoMap map[string]ModeInfo

func init() {
	bsModeInfoMap = modeInfoMap()
}

func modeInfoMap() map[string]ModeInfo {
	return map[string]ModeInfo{
		"INITIALIZING":        {nbv1.BackingStorePhaseCreating, corev1.EventTypeNormal},
		"DELETING":            {nbv1.BackingStorePhaseReady, corev1.EventTypeNormal},
		"SCALING":             {nbv1.BackingStorePhaseReady, corev1.EventTypeNormal},
		"MOST_NODES_ISSUES":   {nbv1.BackingStorePhaseReady, corev1.EventTypeWarning},
		"MANY_NODES_ISSUES":   {nbv1.BackingStorePhaseReady, corev1.EventTypeWarning},
		"MOST_STORAGE_ISSUES": {nbv1.BackingStorePhaseReady, corev1.EventTypeWarning},
		"MANY_STORAGE_ISSUES": {nbv1.BackingStorePhaseReady, corev1.EventTypeWarning},
		"MANY_NODES_OFFLINE":  {nbv1.BackingStorePhaseReady, corev1.EventTypeWarning},
		"LOW_CAPACITY":        {nbv1.BackingStorePhaseReady, corev1.EventTypeWarning},
		"OPTIMAL":             {nbv1.BackingStorePhaseReady, corev1.EventTypeNormal},
		"HAS_NO_NODES":        {nbv1.BackingStorePhaseRejected, corev1.EventTypeWarning},
		"ALL_NODES_OFFLINE":   {nbv1.BackingStorePhaseRejected, corev1.EventTypeWarning},
		"NO_CAPACITY":         {nbv1.BackingStorePhaseRejected, corev1.EventTypeWarning},
		"IO_ERRORS":           {nbv1.BackingStorePhaseRejected, corev1.EventTypeWarning},
		"STORAGE_NOT_EXIST":   {nbv1.BackingStorePhaseRejected, corev1.EventTypeWarning},
		"AUTH_FAILED":         {nbv1.BackingStorePhaseRejected, corev1.EventTypeWarning},
	}
}

// Reconciler is the context for loading or reconciling a noobaa system
type Reconciler struct {
	Request  types.NamespacedName
	Client   client.Client
	Scheme   *runtime.Scheme
	Ctx      context.Context
	Logger   *logrus.Entry
	Recorder events.EventRecorder
	NBClient nb.Client

	BackingStore     *nbv1.BackingStore
	NooBaa           *nbv1.NooBaa
	Secret           *corev1.Secret
	PodAgentTemplate *corev1.Pod
	PvcAgentTemplate *corev1.PersistentVolumeClaim
	ServiceAccount   *corev1.ServiceAccount
	CoreAppConfig    *corev1.ConfigMap

	SystemInfo             *nb.SystemInfo
	ExternalConnectionInfo *nb.ExternalConnectionInfo
	PoolInfo               *nb.PoolInfo
	HostsInfo              *[]nb.HostInfo

	AddExternalConnectionParams    *nb.AddExternalConnectionParams
	CreateCloudPoolParams          *nb.CreateCloudPoolParams
	CreateHostsPoolParams          *nb.CreateHostsPoolParams
	UpdateHostsPoolParams          *nb.UpdateHostsPoolParams
	UpdateExternalConnectionParams *nb.UpdateExternalConnectionParams
}

// Own sets the object owner references to the backingstore
func (r *Reconciler) Own(obj metav1.Object) {
	util.Panic(controllerutil.SetControllerReference(r.BackingStore, obj, r.Scheme))
}

// NewReconciler initializes a reconciler to be used for loading or reconciling a backing store
func NewReconciler(
	req types.NamespacedName,
	client client.Client,
	scheme *runtime.Scheme,
	recorder events.EventRecorder,
) *Reconciler {

	r := &Reconciler{
		Request:          req,
		Client:           client,
		Scheme:           scheme,
		Recorder:         recorder,
		Ctx:              context.TODO(),
		Logger:           logrus.WithField("backingstore", req.Namespace+"/"+req.Name),
		BackingStore:     util.KubeObject(bundle.File_deploy_crds_noobaa_io_v1alpha1_backingstore_cr_yaml).(*nbv1.BackingStore),
		NooBaa:           util.KubeObject(bundle.File_deploy_crds_noobaa_io_v1alpha1_noobaa_cr_yaml).(*nbv1.NooBaa),
		Secret:           util.KubeObject(bundle.File_deploy_internal_secret_empty_yaml).(*corev1.Secret),
		ServiceAccount:   util.KubeObject(bundle.File_deploy_service_account_yaml).(*corev1.ServiceAccount),
		CoreAppConfig:    util.KubeObject(bundle.File_deploy_internal_configmap_empty_yaml).(*corev1.ConfigMap),
		PodAgentTemplate: util.KubeObject(bundle.File_deploy_internal_pod_agent_yaml).(*corev1.Pod),
		PvcAgentTemplate: util.KubeObject(bundle.File_deploy_internal_pvc_agent_yaml).(*corev1.PersistentVolumeClaim),
	}

	// Set Namespace
	r.BackingStore.Namespace = r.Request.Namespace
	r.NooBaa.Namespace = r.Request.Namespace
	r.ServiceAccount.Namespace = r.Request.Namespace
	r.CoreAppConfig.Namespace = r.Request.Namespace

	// Set Names
	r.BackingStore.Name = r.Request.Name
	r.NooBaa.Name = options.SystemName
	r.ServiceAccount.Name = options.SystemName
	r.CoreAppConfig.Name = "noobaa-config"

	// Set secret names to empty
	r.Secret.Namespace = ""
	r.Secret.Name = ""

	return r
}

// Reconcile reads that state of the cluster for a System object,
// and makes changes based on the state read and what is in the System.Spec.
// The Controller will requeue the Request to be processed again if the returned error is non-nil or
// Result.Requeue is true, otherwise upon completion it will remove the work from the queue.
func (r *Reconciler) Reconcile() (reconcile.Result, error) {
	log := r.Logger
	log.Infof("Start BackingStore Reconcile ...")

	systemFound := system.CheckSystem(r.NooBaa)

	if !util.KubeCheck(r.BackingStore) {
		log.Infof("❌ BackingStore %q not found.", r.BackingStore.Name)
		return reconcile.Result{}, nil // final state
	}

	if err := r.LoadBackingStoreSecret(); err != nil {
		return r.completeReconcile(err)
	}

	if ts := r.BackingStore.DeletionTimestamp; ts != nil {
		log.Infof("BackingStore %q was deleted on %v.", r.BackingStore.Name, ts)
		err := r.ReconcileDeletion(systemFound)
		return r.completeReconcile(err)
	}

	if !systemFound {
		log.Infof("NooBaa not found or already deleted. Skip reconcile.")
		return r.completeReconcile(nil)
	}

	if r.BackingStore.Annotations != nil &&
		r.BackingStore.Annotations[constants.PauseReconcile] == "true" {
		log.Infof("BackingStore %q reconciliation paused. Skipping reconcile.", r.BackingStore.Name)
		return reconcile.Result{RequeueAfter: 5 * time.Second}, nil
	}

	if util.EnsureCommonMetaFields(r.BackingStore, nbv1.Finalizer) {
		if !util.KubeUpdate(r.BackingStore) {
			err := fmt.Errorf("❌ BackingStore %q failed to add mandatory meta fields", r.BackingStore.Name)
			return r.completeReconcile(err)
		}
	}

	err := r.ReconcilePhases()
	result, completeErr := r.completeReconcile(err)
	// Preserve retries already scheduled for actual reconcile or status errors.
	if err == nil && completeErr == nil && result.RequeueAfter == 0 &&
		r.BackingStore.Spec.Type == nbv1.StoreTypePVPool &&
		r.PoolInfo != nil && r.PoolInfo.Mode == "INITIALIZING" {
		// Agents can register before core finishes initializing the pool, and that
		// later health change may not notify the operator. Retry to refresh the
		// mode so the BackingStore does not stay Creating until an unrelated event.
		result.RequeueAfter = 10 * time.Second
		// Reduce core API polling for pools that remain initializing for a long
		// time. Use the resource age so the backoff survives operator restarts.
		if time.Since(r.BackingStore.CreationTimestamp.Time) >= 10*time.Minute {
			result.RequeueAfter = 2 * time.Minute
		}
	}
	return result, completeErr
}

func (r *Reconciler) completeReconcile(err error) (reconcile.Result, error) {
	log := r.Logger
	res := reconcile.Result{}

	if err != nil {
		if perr, isPERR := err.(*util.PersistentError); isPERR {
			r.SetPhase(nbv1.BackingStorePhaseRejected, perr.Reason, perr.Message)
			log.Errorf("❌ Persistent Error: %s", err)
			if r.Recorder != nil {
				r.Recorder.Eventf(r.BackingStore, nil, corev1.EventTypeWarning, perr.Reason, perr.Reason, perr.Message)
			}
		} else {
			res.RequeueAfter = 3 * time.Second
			// leave current phase as is
			r.SetPhase("", "TemporaryError", err.Error())
			log.Warnf("⏳ Temporary Error: %s", err)
		}
	} else {
		mode := r.BackingStore.Status.Mode.ModeCode
		phaseInfo, exist := bsModeInfoMap[mode]

		if exist {
			if phaseInfo.Phase != r.BackingStore.Status.Phase {
				phaseName := fmt.Sprintf("BackingStorePhase%s", phaseInfo.Phase)
				desc := fmt.Sprintf("Backing store mode: %s", mode)
				r.SetPhase(phaseInfo.Phase, desc, phaseName)
				if r.Recorder != nil {
					r.Recorder.Eventf(r.BackingStore, nil, phaseInfo.Severity, phaseName, phaseName, desc)
				}
			}
		} else {
			// We will get here in case we do not have a mapping inside bsModeInfoMap
			// The default phase that was chosen was phase ready
			r.SetPhase(
				nbv1.BackingStorePhaseReady,
				"BackingStorePhaseReady",
				"noobaa operator completed reconcile - backing store is ready",
			)
			log.Infof("✅ Done")
		}
	}

	err = r.UpdateStatus()
	// if updateStatus will fail to update the CR for any reason we will continue to requeue the reconcile
	// until the spec status will reflect the actual status of the backingstore
	if err != nil {
		res.RequeueAfter = 3 * time.Second
		log.Warnf("⏳ Temporary Error: %s", err)
	}
	return res, nil
}

// ReconcilePhases runs the reconcile flow and populates System.Status.
func (r *Reconciler) ReconcilePhases() error {

	if err := r.ReconcilePhaseVerifying(); err != nil {
		return err
	}
	if err := r.ReconcilePhaseConnecting(); err != nil {
		return err
	}
	if err := r.ReconcilePhaseCreating(); err != nil {
		return err
	}

	return nil
}

// LoadBackingStoreSecret loads the secret to the reconciler struct
func (r *Reconciler) LoadBackingStoreSecret() error {
	if util.IsAWSSTSClusterBS(r.BackingStore) {
		return nil
	}

	secretRef, err := util.GetBackingStoreSecret(r.BackingStore)
	if err != nil {
		return err
	}

	if secretRef != nil {
		r.Secret.Name = secretRef.Name
		r.Secret.Namespace = secretRef.Namespace

		if r.Secret.Name == "" {
			if r.BackingStore.Spec.Type != nbv1.StoreTypePVPool {
				return util.NewPersistentError("EmptySecretName",
					"BackingStore Secret reference has an empty name")
			}
			r.Secret.Name = fmt.Sprintf("backing-store-%s-%s", nbv1.StoreTypePVPool, r.BackingStore.Name)
			r.Secret.Namespace = r.BackingStore.Namespace
			r.Secret.StringData = map[string]string{}
			r.Secret.Data = nil

			if !util.KubeCheck(r.Secret) {
				r.Own(r.Secret)
				if !util.KubeCreateFailExisting(r.Secret) {
					return util.NewPersistentError("EmptySecretName",
						fmt.Sprintf("Could not create Secret %q in Namespace %q (conflict)", r.Secret.Name, r.Secret.Namespace))
				}
			}
		} else {
			// check the existence of another secret in the system that contains the same credentials,
			// if found, point this BS secret reference to it.
			// so if the user will update the credentials, it will trigger updateExternalConnection in all the Backingstores
			secret, err := util.GetSecretFromSecretReference(secretRef)
			if err != nil {
				return nil
			}
			if secret != nil {
				suggestedSecret := util.CheckForIdenticalSecretsCreds(secret, string(r.BackingStore.Spec.Type))
				if suggestedSecret != nil {
					secretRef.Name = suggestedSecret.Name
					secretRef.Namespace = suggestedSecret.Namespace
					err := util.SetBackingStoreSecretRef(r.BackingStore, secretRef)
					if err != nil {
						return err
					}
					if !util.KubeUpdate(r.BackingStore) {
						return fmt.Errorf("failed to update Backingstore: %q secret reference", r.BackingStore.Name)
					}
					secret = suggestedSecret
				}
				if util.IsOwnedByNoobaa(secret.OwnerReferences) {
					err = util.SetOwnerReference(r.BackingStore, secret, r.Scheme)
					if _, isAlreadyOwnedErr := err.(*controllerutil.AlreadyOwnedError); !isAlreadyOwnedErr {
						if err == nil {
							if !util.KubeUpdate(secret) {
								return fmt.Errorf("failed to update secret: %q owner reference", r.BackingStore.Name)
							}
						} else {
							return err
						}
					}
				}
			}
		}
	}

	util.KubeCheck(r.Secret)
	return nil
}

// SetPhase updates the status phase and conditions
func (r *Reconciler) SetPhase(phase nbv1.BackingStorePhase, reason string, message string) {

	c := &r.BackingStore.Status.Conditions

	if phase == "" {
		r.Logger.Infof("SetPhase: temporary error during phase %q", r.BackingStore.Status.Phase)
		util.SetProgressingCondition(c, reason, message)
		return
	}

	r.Logger.Infof("SetPhase: %s", phase)
	r.BackingStore.Status.Phase = phase
	switch phase {
	case nbv1.BackingStorePhaseReady:
		util.SetAvailableCondition(c, reason, message)
	case nbv1.BackingStorePhaseRejected:
		util.SetErrorCondition(c, reason, message)
	default:
		util.SetProgressingCondition(c, reason, message)
	}
}

// UpdateStatus updates the backing store status in kubernetes from the memory
func (r *Reconciler) UpdateStatus() error {
	err := r.Client.Status().Update(r.Ctx, r.BackingStore)
	if err != nil {
		r.Logger.Errorf("UpdateStatus: %s", err)
		return err
	}
	r.Logger.Infof("UpdateStatus: Done")
	return nil
}

// ReconcilePhaseVerifying checks that we have the system and secret needed to reconcile
func (r *Reconciler) ReconcilePhaseVerifying() error {

	r.SetPhase(
		nbv1.BackingStorePhaseVerifying,
		"BackingStorePhaseVerifying",
		"noobaa operator started phase 1/3 - \"Verifying\"",
	)

	err := validations.ValidateBackingStore(*r.BackingStore)
	if err != nil {
		return reconcileBackingStoreValidationError(r.BackingStore, err)
	}

	if r.NooBaa.UID == "" {
		return util.NewPersistentError("MissingSystem",
			fmt.Sprintf("NooBaa system %q not found or deleted", r.NooBaa.Name))
	}

	if r.Secret.Name != "" && r.Secret.UID == "" {
		if time.Since(r.BackingStore.CreationTimestamp.Time) < 5*time.Minute {
			return fmt.Errorf("BackingStore Secret %q not found, but not rejecting the young as it might be in process", r.Secret.Name)
		}
		return util.NewPersistentError("MissingSecret",
			fmt.Sprintf("BackingStore Secret %q not found or deleted", r.Secret.Name))
	}

	return nil
}

// reconcileBackingStoreValidationError keeps a missing PV-pool PriorityClass distinct
// from other validation failures. A failed API read stays retryable.
func reconcileBackingStoreValidationError(bs *nbv1.BackingStore, err error) error {
	if util.IsPriorityClassNotFound(err) {
		className := ""
		if bs.Spec.PVPool != nil {
			className = bs.Spec.PVPool.PriorityClassName
		}
		return util.NewPersistentError("InvalidPriorityClass",
			fmt.Sprintf("Invalid pvPool.priorityClassName %q for BackingStore %q: %v",
				className, bs.Name, err))
	}
	if util.IsPriorityClassLookupError(err) {
		return err
	}
	return util.NewPersistentError("BackingStoreValidationError", err.Error())
}

// ReconcilePhaseConnecting checks that we have the system and secret needed to reconcile
func (r *Reconciler) ReconcilePhaseConnecting() error {

	r.SetPhase(
		nbv1.BackingStorePhaseConnecting,
		"BackingStorePhaseConnecting",
		"noobaa operator started phase 2/3 - \"Connecting\"",
	)

	if err := r.ReadSystemInfo(); err != nil {
		return err
	}

	return nil
}

// ReconcilePhaseCreating checks that we have the system and secret needed to reconcile
func (r *Reconciler) ReconcilePhaseCreating() error {

	r.SetPhase(
		nbv1.BackingStorePhaseCreating,
		"BackingStorePhaseCreating",
		"noobaa operator started phase 3/3 - \"Creating\"",
	)

	if err := r.ReconcileExternalConnection(); err != nil {
		return err
	}
	if err := r.ReconcilePool(); err != nil {
		return err
	}

	return nil
}

// finalizeCore runs when the backing store is being deleted
// Handles NooBaa core side of the store deletion
func (r *Reconciler) finalizeCore() error {

	if err := r.ReadSystemInfo(); err != nil && !util.IsPersistentError(err) {
		return err
	}

	if r.PoolInfo != nil {
		internalPoolName := ""
		for i := range r.SystemInfo.Pools {
			pool := &r.SystemInfo.Pools[i]
			if pool.Name == "backingstores" {
				internalPoolName = pool.Name
				break
			}
		}
		for i := range r.SystemInfo.Accounts {
			account := &r.SystemInfo.Accounts[i]
			if account.DefaultResource == r.PoolInfo.Name {
				err := r.NBClient.UpdateAccountS3Access(nb.UpdateAccountS3AccessParams{
					Email:           account.Email,
					S3Access:        account.HasS3Access,
					DefaultResource: &internalPoolName,
				})
				if err != nil {
					return err
				}
			}
		}
		err := r.NBClient.DeletePoolAPI(nb.DeletePoolParams{Name: r.PoolInfo.Name})
		if err != nil {
			if rpcErr, isRPCErr := err.(*nb.RPCError); isRPCErr {
				if rpcErr.RPCCode == "DEFAULT_RESOURCE" {
					return util.NewPersistentError("DefaultResource",
						fmt.Sprintf("DeletePoolAPI cannot complete because pool %q is an account default resource", r.PoolInfo.Name))
				}
				if rpcErr.RPCCode == "IN_USE" {
					return fmt.Errorf("DeletePoolAPI cannot complete because pool %q has buckets attached", r.PoolInfo.Name)
				}
			}
			return err
		}
	}

	if r.ExternalConnectionInfo != nil {
		// TODO we cannot assume we are the only one using this connection...
		err := r.NBClient.DeleteExternalConnectionAPI(nb.DeleteExternalConnectionParams{Name: r.ExternalConnectionInfo.Name})
		if err != nil {
			if rpcErr, isRPCErr := err.(*nb.RPCError); isRPCErr {
				if rpcErr.RPCCode != "IN_USE" {
					return err
				}
				r.Logger.Warnf("DeleteExternalConnection cannot complete because it is IN_USE %q", r.ExternalConnectionInfo.Name)
			} else {
				return err
			}
		}
	}

	// success
	return nil
}

// ReconcileDeletion handles the deletion of a backing-store using the noobaa api
func (r *Reconciler) ReconcileDeletion(systemFound bool) error {

	// Set the phase to let users know the operator has noticed the deletion request
	if r.BackingStore.Status.Phase != nbv1.BackingStorePhaseDeleting {
		r.SetPhase(
			nbv1.BackingStorePhaseDeleting,
			"BackingStorePhaseDeleting",
			"noobaa operator started deletion",
		)
		err := r.UpdateStatus()
		if err != nil {
			return err
		}
	}

	// Notify the NooBaa core if the system is running
	if systemFound {
		if err := r.finalizeCore(); err != nil {
			return err
		}
	}

	// Release the k8s volumes used
	if r.BackingStore.Spec.Type == nbv1.StoreTypePVPool {
		err := r.deletePvPool()
		if err != nil {
			return err
		}
	}

	r.Logger.Infof("BackingStore %q remove finalizer", r.BackingStore.Name)
	return r.FinalizeDeletion()
}

// FinalizeDeletion removed the finalizer and updates in order to let the backing-store get reclaimed by kubernetes
func (r *Reconciler) FinalizeDeletion() error {
	util.RemoveFinalizer(r.BackingStore, nbv1.Finalizer)
	if !util.KubeUpdate(r.BackingStore) {
		return fmt.Errorf("BackingStore %q failed to remove finalizer %q", r.BackingStore.Name, nbv1.Finalizer)
	}
	return nil
}

// ReadSystemInfo loads the information from the noobaa system api,
// and prepares the structures to reconcile
func (r *Reconciler) ReadSystemInfo() error {

	sysClient, err := system.Connect(false)
	if err != nil {
		return err
	}
	r.NBClient = sysClient.NBClient

	systemInfo, err := r.NBClient.ReadSystemAPI()
	if err != nil {
		return err
	}
	r.SystemInfo = &systemInfo

	// Check if pool exists
	for i := range r.SystemInfo.Pools {
		p := &r.SystemInfo.Pools[i]
		if p.Name == r.BackingStore.Name {
			r.PoolInfo = p
			break
		}
	}

	pool := r.PoolInfo
	if r.BackingStore.Spec.Type == nbv1.StoreTypePVPool {
		if pool != nil && pool.ResourceType != "HOSTS" {
			return util.NewPersistentError("InvalidBackingStore", fmt.Sprintf(
				"BackingStore %q w/existing pool %+v has unexpected resource type %+v",
				r.BackingStore.Name, pool, pool.ResourceType,
			))
		}

		var volumeSize int64
		pvPool := r.BackingStore.Spec.PVPool
		if pvPool.VolumeResources != nil {
			qty := pvPool.VolumeResources.Requests[corev1.ResourceName(corev1.ResourceStorage)]
			volumeSize = qty.Value()
		} else {
			volumeSize = int64(defaultVolumeSize)
		}

		if pool == nil {
			r.CreateHostsPoolParams = &nb.CreateHostsPoolParams{
				Name:       r.BackingStore.Name,
				IsManaged:  true,
				HostCount:  int(pvPool.NumVolumes),
				HostConfig: nb.PoolHostsInfo{VolumeSize: volumeSize},
				Backingstore: &nb.BackingStoreInfo{
					Name:      r.BackingStore.Name,
					Namespace: r.NooBaa.Namespace,
				},
			}
			r.HostsInfo = &[]nb.HostInfo{}
		} else {
			hostsInfo, err := r.NBClient.ListHostsAPI(nb.ListHostsParams{Query: nb.ListHostsQuery{Pools: []string{r.BackingStore.Name}}})
			if err != nil {
				return err
			}

			if len(hostsInfo.Hosts) > pvPool.NumVolumes { // scaling down - not supported
				return util.NewPersistentError("InvalidBackingStore",
					"Scaling down the number of nodes is not currently supported")
			}
			if pvPool.NumVolumes != int(pool.Hosts.ConfiguredCount) {
				r.UpdateHostsPoolParams = &nb.UpdateHostsPoolParams{ // update core
					Name: r.BackingStore.Name,
				}
			}
			r.HostsInfo = &hostsInfo.Hosts
		}

		return nil
	}

	if pool != nil && pool.ResourceType != "CLOUD" {
		return util.NewPersistentError("InvalidBackingStore", fmt.Sprintf(
			"BackingStore %q w/existing pool %+v has unexpected resource type %+v",
			r.BackingStore.Name, pool, pool.ResourceType,
		))
	}

	conn, err := r.MakeExternalConnectionParams()
	if err != nil {
		return err
	}

	// Check that noobaa-core uses the same connection as the pool
	// Due to noobaa/noobaa-core#5750 the identity (access-key) is not returned in the api call so just warn for now
	// TODO Improve handling of this condition
	if pool != nil {
		if pool.CloudInfo == nil ||
			pool.CloudInfo.EndpointType != conn.EndpointType ||
			pool.CloudInfo.Endpoint != conn.Endpoint ||
			pool.CloudInfo.Identity != string(conn.Identity) {
			r.Logger.Warnf("using existing pool but connection mismatch %+v pool %+v %+v", conn, pool, pool.CloudInfo)
			r.UpdateExternalConnectionParams = &nb.UpdateExternalConnectionParams{
				Name:               conn.Name,
				Identity:           conn.Identity,
				Secret:             conn.Secret,
				AzureLogAccessKeys: conn.AzureLogAccessKeys,
				Region:             conn.Region,
			}
		}
	}

	// Reuse an existing connection if match is found.
	// EndpointType and Identity are checked first so that EndpointsEquivalent is
	// only called for candidates that could plausibly match, avoiding errors from
	// unrelated connections with malformed endpoint URLs.
	for i := range r.SystemInfo.Accounts {
		account := &r.SystemInfo.Accounts[i]
		for j := range account.ExternalConnections.Connections {
			c := &account.ExternalConnections.Connections[j]
			if c.EndpointType != conn.EndpointType || c.Identity != string(conn.Identity) {
				continue
			}
			endpointsMatch, err := validations.EndpointsEquivalent(c.Endpoint, conn.Endpoint)
			if err != nil {
				return err
			}
			if endpointsMatch {
				r.ExternalConnectionInfo = c
				conn.Name = c.Name
			}
		}
	}

	r.AddExternalConnectionParams = conn

	targetBucket, err := util.GetBackingStoreTargetBucket(r.BackingStore)
	if err != nil {
		return err
	}

	r.CreateCloudPoolParams = &nb.CreateCloudPoolParams{
		Name:         r.BackingStore.Name,
		Connection:   conn.Name,
		TargetBucket: targetBucket,
		Backingstore: &nb.BackingStoreInfo{
			Name:      r.BackingStore.Name,
			Namespace: r.NooBaa.Namespace,
		},
	}

	return nil
}

// MakeExternalConnectionParams translates the backing store spec and secret,
// to noobaa api structures to be used for creating/updating external connection and pool
func (r *Reconciler) MakeExternalConnectionParams() (*nb.AddExternalConnectionParams, error) {

	conn := &nb.AddExternalConnectionParams{
		Name: r.BackingStore.Name,
	}

	r.fixAlternateKeysNames()

	switch r.BackingStore.Spec.Type {

	case nbv1.StoreTypeAWSS3:
		if util.IsAWSSTSClusterBS(r.BackingStore) {
			conn.EndpointType = nb.EndpointTypeAwsSTS
			conn.AWSSTSARN = *r.BackingStore.Spec.AWSS3.AWSSTSRoleARN
		} else {
			conn.EndpointType = nb.EndpointTypeAws
			conn.Identity = nb.MaskedString(r.Secret.StringData["AWS_ACCESS_KEY_ID"])
			conn.Secret = nb.MaskedString(r.Secret.StringData["AWS_SECRET_ACCESS_KEY"])
		}
		awsS3 := r.BackingStore.Spec.AWSS3
		u := url.URL{
			Scheme: "https",
			Host:   "s3.amazonaws.com",
		}
		if awsS3.SSLDisabled {
			u.Scheme = "http"
		}
		if awsS3.Region != "" {
			u.Host = fmt.Sprintf("s3.%s.amazonaws.com", awsS3.Region)
			conn.Region = awsS3.Region
		}
		conn.Endpoint = u.String()

	case nbv1.StoreTypeS3Compatible:
		conn.EndpointType = nb.EndpointTypeS3Compat
		conn.Identity = nb.MaskedString(r.Secret.StringData["AWS_ACCESS_KEY_ID"])
		conn.Secret = nb.MaskedString(r.Secret.StringData["AWS_SECRET_ACCESS_KEY"])
		s3Compatible := r.BackingStore.Spec.S3Compatible
		switch s3Compatible.SignatureVersion {
		case nbv1.S3SignatureVersionV4:
			conn.AuthMethod = "AWS_V4"
		case nbv1.S3SignatureVersionV2:
			conn.AuthMethod = "AWS_V2"
		}
		if s3Compatible.Endpoint == "" {
			u := url.URL{
				Scheme: "https",
				Host:   "127.0.0.1:6443",
			}
			// if s3Compatible.SSLDisabled {
			// 	u.Scheme = "http"
			// 	u.Host = fmt.Sprintf("127.0.0.1:6001")
			// }
			conn.Endpoint = u.String()
		} else {
			match, err := regexp.MatchString(`^\w+://`, s3Compatible.Endpoint)
			if err != nil {
				return nil, util.NewPersistentError("InvalidEndpoint",
					fmt.Sprintf("Invalid endpoint url %q: %v", s3Compatible.Endpoint, err))
			}
			if !match {
				s3Compatible.Endpoint = "https://" + s3Compatible.Endpoint
				// if s3Options.SSLDisabled {
				// 	u.Scheme = "http"
				// }
			}
			u, err := url.Parse(s3Compatible.Endpoint)
			if err != nil {
				return nil, util.NewPersistentError("InvalidEndpoint",
					fmt.Sprintf("Invalid endpoint url %q: %v", s3Compatible.Endpoint, err))
			}
			if u.Scheme == "" {
				u.Scheme = "https"
				// if s3Options.SSLDisabled {
				// 	u.Scheme = "http"
				// }
			}
			conn.Endpoint = u.String()
		}

	case nbv1.StoreTypeIBMCos:
		conn.EndpointType = nb.EndpointTypeIBMCos
		conn.Identity = nb.MaskedString(r.Secret.StringData["IBM_COS_ACCESS_KEY_ID"])
		conn.Secret = nb.MaskedString(r.Secret.StringData["IBM_COS_SECRET_ACCESS_KEY"])
		IBMCos := r.BackingStore.Spec.IBMCos
		switch IBMCos.SignatureVersion {
		case nbv1.S3SignatureVersionV4:
			conn.AuthMethod = "AWS_V4"
		case nbv1.S3SignatureVersionV2:
			conn.AuthMethod = "AWS_V2"
		}
		if IBMCos.Endpoint == "" {
			u := url.URL{
				Scheme: "https",
				Host:   "127.0.0.1:6443",
			}
			// if IBMCos.SSLDisabled {
			// 	u.Scheme = "http"
			// 	u.Host = fmt.Sprintf("127.0.0.1:6001")
			// }
			conn.Endpoint = u.String()
		} else {
			match, err := regexp.MatchString(`^\w+://`, IBMCos.Endpoint)
			if err != nil {
				return nil, util.NewPersistentError("InvalidEndpoint",
					fmt.Sprintf("Invalid endpoint url %q: %v", IBMCos.Endpoint, err))
			}
			if !match {
				IBMCos.Endpoint = "https://" + IBMCos.Endpoint
				// if s3Options.SSLDisabled {
				// 	u.Scheme = "http"
				// }
			}
			u, err := url.Parse(IBMCos.Endpoint)
			if err != nil {
				return nil, util.NewPersistentError("InvalidEndpoint",
					fmt.Sprintf("Invalid endpoint url %q: %v", IBMCos.Endpoint, err))
			}
			if u.Scheme == "" {
				u.Scheme = "https"
				// if s3Options.SSLDisabled {
				// 	u.Scheme = "http"
				// }
			}
			conn.Endpoint = u.String()
		}

	case nbv1.StoreTypeAzureBlob:
		conn.Endpoint = "https://blob.core.windows.net"
		tenantID := r.Secret.StringData["TenantID"]
		conn.Identity = nb.MaskedString(r.Secret.StringData["AccountName"])
		if util.IsAzureSTSClusterBS(r.BackingStore) {
			conn.EndpointType = nb.EndpointTypeAzureSTS
			conn.AzureSTSCredentials = &nb.AzureSTSCredentials{
				ClientID: r.Secret.StringData["azure_client_id"],
				TenantID: r.Secret.StringData["azure_tenant_id"],
			}
		} else {
			conn.EndpointType = nb.EndpointTypeAzure
			conn.Secret = nb.MaskedString(r.Secret.StringData["AccountKey"])
		}

		appID := r.Secret.StringData["ApplicationID"]
		appSecret := r.Secret.StringData["ApplicationSecret"]
		logsAnalyticsWorkspaceID := r.Secret.StringData["LogsAnalyticsWorkspaceID"]

		if tenantID != "" && appID != "" && appSecret != "" && logsAnalyticsWorkspaceID != "" {
			conn.AzureLogAccessKeys = &nb.AzureLogAccessKeysParams{
				AzureTenantID:                 tenantID,
				AzureClientID:                 appID,
				AzureClientSecret:             appSecret,
				AzureLogsAnalyticsWorkspaceID: logsAnalyticsWorkspaceID,
			}
		}

	case nbv1.StoreTypeGoogleCloudStorage:
		conn.Endpoint = "https://www.googleapis.com"
		googleCredentialsJSON, err := util.GoogleCredentialsFromStoreSecret(r.Secret)
		if err != nil {
			return nil, util.NewPersistentError("InvalidGoogleSecret", fmt.Sprintf(
				"Invalid google credentials secret: %v", err,
			))
		}

		isGoogleExternalAccountJSON, identity, err := util.ParseGoogleCredentials(googleCredentialsJSON)
		if err != nil {
			return nil, util.NewPersistentError("InvalidGoogleSecret", fmt.Sprintf(
				"Invalid secret for google type %q: invalid GCP credentials JSON: %v",
				r.Secret.Name, err,
			))
		}
		if isGoogleExternalAccountJSON {
			conn.EndpointType = nb.EndpointTypeGoogleSTS
		} else {
			conn.EndpointType = nb.EndpointTypeGoogle
		}
		conn.Identity = nb.MaskedString(identity)
		conn.Secret = nb.MaskedString(googleCredentialsJSON)

	case nbv1.StoreTypePVPool:
		return nil, util.NewPersistentError("InvalidType",
			fmt.Sprintf("%q type does not have external connection params", r.BackingStore.Spec.Type))

	default:
		return nil, util.NewPersistentError("InvalidType",
			fmt.Sprintf("Invalid backing store type %q", r.BackingStore.Spec.Type))
	}
	if !util.IsAWSSTSClusterBS(r.BackingStore) {
		if !util.IsStringGraphicOrSpacesCharsOnly(string(conn.Identity)) || !util.IsStringGraphicOrSpacesCharsOnly(string(conn.Secret)) {
			return nil, util.NewPersistentError("InvalidSecret",
				fmt.Sprintf("Invalid secret containing non graphic characters (perhaps not base64 encoded?) %q", r.Secret.Name))
		}
	}

	return conn, nil
}

func (r *Reconciler) fixAlternateKeysNames() {
	keyNames := []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"}
	for _, key := range keyNames {
		if r.Secret.StringData[key] == "" {
			r.Secret.StringData[key] = util.MapAlternateKeysValue(r.Secret.StringData, key)
		}
	}
}

// ReconcileExternalConnection handles the external connection using noobaa api
func (r *Reconciler) ReconcileExternalConnection() error {

	if r.ExternalConnectionInfo != nil {
		return nil
	}

	if r.AddExternalConnectionParams == nil {
		return nil
	}

	checkConnectionParams := &nb.CheckExternalConnectionParams{
		Name:                r.AddExternalConnectionParams.Name,
		EndpointType:        r.AddExternalConnectionParams.EndpointType,
		Endpoint:            r.AddExternalConnectionParams.Endpoint,
		Region:              r.AddExternalConnectionParams.Region,
		Identity:            r.AddExternalConnectionParams.Identity,
		Secret:              r.AddExternalConnectionParams.Secret,
		AuthMethod:          r.AddExternalConnectionParams.AuthMethod,
		AWSSTSARN:           r.AddExternalConnectionParams.AWSSTSARN,
		AzureLogAccessKeys:  r.AddExternalConnectionParams.AzureLogAccessKeys,
		AzureSTSCredentials: r.AddExternalConnectionParams.AzureSTSCredentials,
	}

	if r.UpdateExternalConnectionParams != nil {
		checkConnectionParams.IgnoreNameAlreadyExist = true
		err := r.CheckExternalConnection(checkConnectionParams)
		if err != nil {
			return err
		}

		err = r.NBClient.UpdateExternalConnectionAPI(*r.UpdateExternalConnectionParams)
		if err != nil {
			return err
		}
		r.UpdateExternalConnectionParams = nil
		return nil
	}

	checkConnectionParams.IgnoreNameAlreadyExist = false
	err := r.CheckExternalConnection(checkConnectionParams)
	if err != nil {
		return err
	}

	err = r.NBClient.AddExternalConnectionAPI(*r.AddExternalConnectionParams)
	if err != nil {
		return err
	}

	return nil
}

// CheckExternalConnection checks an external connection using the noobaa api
func (r *Reconciler) CheckExternalConnection(connInfo *nb.CheckExternalConnectionParams) error {
	res, err := r.NBClient.CheckExternalConnectionAPI(*connInfo)
	if err != nil {
		return err
	}

	switch res.Status {

	case nb.ExternalConnectionSuccess:
		// good

	case nb.ExternalConnectionInvalidCredentials:
		if time.Since(r.BackingStore.CreationTimestamp.Time) < 5*time.Minute {
			r.Logger.Infof("got invalid credentials. sometimes access keys take time to propagate inside AWS. requeuing for 5 minutes")
			return fmt.Errorf("got InvalidCredentials. requeue again")
		}
		fallthrough
	case nb.ExternalConnectionInvalidEndpoint:
		if time.Since(r.BackingStore.CreationTimestamp.Time) < 5*time.Minute {
			r.Logger.Infof("got invalid endpoint. requeuing for 5 minutes to make sure it is not a temporary connection issue")
			return fmt.Errorf("got invalid endpoint. requeue again")
		}
		fallthrough
	case nb.ExternalConnectionTimeSkew:
		fallthrough
	case nb.ExternalConnectionNotSupported:
		return util.NewPersistentError(string(res.Status),
			fmt.Sprintf("BackingStore %q invalid external connection %q", r.BackingStore.Name, res.Status))
	case nb.ExternalConnectionTimeout:
		fallthrough
	case nb.ExternalConnectionUnknownFailure:
		fallthrough
	default:
		return fmt.Errorf("CheckExternalConnection Status=%s Error=%s Message=%s",
			res.Status, res.Error.Code, res.Error.Message)
	}

	return nil
}

// ReconcilePool handles the pool using noobaa api
func (r *Reconciler) ReconcilePool() error {

	if !util.KubeCheck(r.CoreAppConfig) {
		r.Logger.Warnf("Could not find NooBaa config map")
	}

	// TODO we only support creation here, but not updates - just for pvpool
	if r.PoolInfo != nil {
		if r.BackingStore.Spec.Type == nbv1.StoreTypePVPool {
			if r.UpdateHostsPoolParams != nil {
				err := r.NBClient.UpdateHostsPoolAPI(*r.UpdateHostsPoolParams)
				if err != nil {
					return err
				}
			}
			return r.reconcilePvPool()
		}
		return nil
	}

	poolName := ""

	if r.CreateHostsPoolParams != nil {
		res, err := r.NBClient.CreateHostsPoolAPI(*r.CreateHostsPoolParams)
		if err != nil {
			if nbErr, ok := err.(*nb.RPCError); ok {
				if nbErr.RPCCode == "BAD_REQUEST" {
					msg := fmt.Sprintf("NooBaa BackingStore is in rejected phase due to %s", nbErr.Message)
					return util.NewPersistentError("SmallVolumeSize", msg)
				}
			}
			return err
		}
		if r.Secret.StringData["agent_config"] == "" {
			r.Secret.StringData["agent_config"] = res
			util.KubeUpdate(r.Secret)
		}
		err = r.NBClient.UpdateAllBucketsDefaultPool(nb.UpdateDefaultResourceParams{
			PoolName: r.CreateHostsPoolParams.Name,
		})
		if err != nil {
			return err
		}
		err = r.reconcilePvPool()
		if err != nil {
			return err
		}
		return nil
	}

	if r.CreateCloudPoolParams != nil {
		if r.BackingStore.Annotations != nil {
			if _, ok := r.BackingStore.Annotations["rgw"]; ok {
				cephCluster := &cephv1.CephCluster{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "ocs-storagecluster",
						Namespace: options.Namespace,
					},
				}
				if util.KubeCheck(cephCluster) {
					availCapacity := nb.UInt64ToBigInt(cephCluster.Status.CephStatus.Capacity.AvailableBytes)
					r.CreateCloudPoolParams.AvailableCapacity = &availCapacity
				}
			}
		}

		err := r.NBClient.CreateCloudPoolAPI(*r.CreateCloudPoolParams)
		if err != nil {
			return err
		}
		poolName = r.CreateCloudPoolParams.Name
	}

	if poolName != "" {
		err := r.NBClient.UpdateAllBucketsDefaultPool(nb.UpdateDefaultResourceParams{
			PoolName: poolName,
		})
		if err != nil {
			return err
		}
	}

	return nil
}

func (r *Reconciler) reconcilePvPool() error {
	if r.Secret.StringData == nil {
		return fmt.Errorf("reconcilePvPool: r.Secret.StringData is not initialized yet")
	}
	if r.Secret.StringData["agent_config"] == "" {
		res, err := r.NBClient.GetHostsPoolAgentConfigAPI(nb.GetHostsPoolAgentConfigParams{
			Name: r.BackingStore.Name,
		})
		if err != nil {
			return err
		}
		r.Secret.StringData["agent_config"] = res
		util.KubeUpdate(r.Secret)
	}
	podsList := &corev1.PodList{}
	pvcsList := &corev1.PersistentVolumeClaimList{}
	util.KubeList(podsList, client.InNamespace(options.Namespace), client.MatchingLabels{"pool": r.BackingStore.Name})
	util.KubeList(pvcsList, client.InNamespace(options.Namespace), client.MatchingLabels{"pool": r.BackingStore.Name})
	if len(pvcsList.Items) < r.BackingStore.Spec.PVPool.NumVolumes {
		err := r.reconcileMissingPvcs(pvcsList)
		if err != nil {
			return err
		}
		util.KubeList(pvcsList, client.InNamespace(options.Namespace), client.MatchingLabels{"pool": r.BackingStore.Name})
	}
	if len(podsList.Items) < len(pvcsList.Items) {
		err := r.reconcileMissingPods(podsList, pvcsList)
		if err != nil {
			return err
		}
	}
	if err := r.reconcileExistingPods(podsList); err != nil {
		return err
	}

	// Use the core snapshot after agent registration succeeds, rather than
	// waiting for a separate NooBaa system reconcile to refresh the stored mode.
	if r.PoolInfo != nil && r.BackingStore.Status.Mode.ModeCode != r.PoolInfo.Mode {
		r.BackingStore.Status.Mode.ModeCode = r.PoolInfo.Mode
		r.BackingStore.Status.Mode.TimeStamp = fmt.Sprint(time.Now())
	}
	return nil
}

func (r *Reconciler) reconcileMissingPods(podsList *corev1.PodList, pvcsList *corev1.PersistentVolumeClaimList) error {
	claimNames := []string{}
	for _, pod := range podsList.Items {
		claimNames = append(claimNames, pod.Spec.Volumes[1].PersistentVolumeClaim.ClaimName)
	}
	if err := r.updatePodTemplate(); err != nil {
		return err
	}
	for _, pvc := range pvcsList.Items {
		if !util.Contains(claimNames, pvc.Name) {
			i := strings.LastIndex(pvc.Name, "-")
			postfix := pvc.Name[i+1:]
			newPod := r.PodAgentTemplate.DeepCopy()
			newPod.Name = fmt.Sprintf("%s-%s-pod-%s", r.BackingStore.Name, options.SystemName, postfix)
			newPod.Namespace = options.Namespace
			newPod.Spec.Volumes[1].PersistentVolumeClaim.ClaimName = pvc.Name
			r.Own(newPod)
			util.KubeCreateSkipExisting(newPod)
		}
	}
	return nil
}

func (r *Reconciler) reconcileExistingPods(podsList *corev1.PodList) error {
	noneAttachingAgents := 0
	failedAttachingAgents := 0
	for _, pod := range podsList.Items {
		// check if pod need to be updated and deleted
		if r.needUpdate(&pod) {
			util.KubeDelete(&pod)
		} else if !r.isPodinNoobaa(&pod) {
			noneAttachingAgents++
			if time.Since(pod.CreationTimestamp.Time) > 10*time.Minute {
				failedAttachingAgents++
				r.Logger.Errorf("Pod %s didn't attach to noobaa system for more than 10 minutes", pod.Name)
			} else {
				r.Logger.Warnf("Pod %s didn't attach yet to noobaa system", pod.Name)
			}
		}
	}
	if len(podsList.Items) < r.BackingStore.Spec.PVPool.NumVolumes {
		return fmt.Errorf("BackingStore Still didn't start all the pods. %d from %d has started",
			len(podsList.Items), r.BackingStore.Spec.PVPool.NumVolumes)
	}
	attachedAgents := len(podsList.Items) - noneAttachingAgents
	if attachedAgents < r.BackingStore.Spec.PVPool.NumVolumes {
		if failedAttachingAgents == noneAttachingAgents {
			return util.NewPersistentError("Failed connecting all pods in backingstore for more than 10 minutes",
				fmt.Sprintf("Current failing: %d from requested: %d",
					failedAttachingAgents, r.BackingStore.Spec.PVPool.NumVolumes))
		}
		return fmt.Errorf("BackingStore Still didn't connect all requested pods. %d from %d are pending",
			noneAttachingAgents, r.BackingStore.Spec.PVPool.NumVolumes)
	}
	return nil
}

// return true if update is required
func compareResourceList(template, container *corev1.ResourceList) bool {
	for _, res := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		if qty, ok := (*template)[res]; ok {
			if qty.Cmp((*container)[res]) != 0 {
				return true
			}
		}
	}
	return false
}

// return true if resources need to be updated
func (r *Reconciler) needUpdateResources(c *corev1.Container) bool {
	pvPool := r.BackingStore.Spec.PVPool
	if pvPool == nil || pvPool.VolumeResources == nil {
		return false
	}

	return compareResourceList(&pvPool.VolumeResources.Requests, &c.Resources.Requests) ||
		compareResourceList(&pvPool.VolumeResources.Limits, &c.Resources.Limits)
}

func (r *Reconciler) needUpdate(pod *corev1.Pod) bool {
	var c = &pod.Spec.Containers[0]
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"} {
		envVar := util.GetEnvVariable(&c.Env, name)
		val, ok := os.LookupEnv(name)
		if (envVar == nil && ok) || (envVar != nil && (!ok || envVar.Value != val)) {
			r.Logger.Warnf("Change in Env variables detected: os(%s) container(%v)", val, envVar)
			return true
		}
	}

	var pod_label = pod.Labels["backingstore"]
	var bs_label = r.BackingStore.Labels["backingstore"]
	if (bs_label != "") && (pod_label != bs_label) {
		r.Logger.Warnf("Backingstore lable has been modified to (%v) and it is different from pod lable: (%v)", bs_label, pod_label)
		return true
	}

	for _, name := range []string{"NOOBAA_LOG_LEVEL", "NOOBAA_LOG_COLOR", "ROLLBACK_N2N_TO_ICE"} {
		configMapValue := r.CoreAppConfig.Data[name]
		noobaaLogEnvVar := util.GetEnvVariable(&c.Env, name)

		if (noobaaLogEnvVar == nil && configMapValue != "") || (noobaaLogEnvVar != nil && configMapValue != noobaaLogEnvVar.Value) {
			r.Logger.Warnf("%s Env variable change detected: (%v) on the config map (%v)", name, noobaaLogEnvVar, configMapValue)
			return true
		}
	}

	if r.needUpdateN2NTLS(c) {
		return true
	}

	if c.Image != r.NooBaa.Status.ActualImage {
		r.Logger.Warnf("Change in Image detected: current image(%v) noobaa image(%v)", c.Image, r.NooBaa.Status.ActualImage)
		return true
	}

	if r.needUpdateResources(c) {
		r.Logger.Warnf("Change in backing store agent resources detected")
		return true
	}

	// if automountServiceAccountToken setting is different than the podAgentTemplate, return true
	if pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken != *r.PodAgentTemplate.Spec.AutomountServiceAccountToken {
		return true
	}

	podSecrets := pod.Spec.ImagePullSecrets
	noobaaSecret := r.NooBaa.Spec.ImagePullSecret
	if noobaaSecret == nil {
		sa := util.KubeObject(bundle.File_deploy_service_account_yaml).(*corev1.ServiceAccount)
		sa.Name = pod.Spec.ServiceAccountName
		sa.Namespace = options.Namespace
		if util.KubeCheck(sa) && !reflect.DeepEqual(sa.ImagePullSecrets, podSecrets) {
			r.Logger.Warnf("Change in Image Pull Secrets detected: SA(%v) Spec(%v)", sa.ImagePullSecrets, podSecrets)
			return true
		}
	} else if len(podSecrets) == 0 || !reflect.DeepEqual(noobaaSecret, podSecrets[0]) {
		r.Logger.Warnf("Change in Image Pull Secrets detected: NoobaaSecret(%v) Spec(%v)", noobaaSecret, podSecrets)
		return true
	}

	// In case noobaa CR was changed and a new toleration was added
	// we want that change to pass to the backingstore pod as well.
	// This change does not support removal of a toleration, in this case
	// the user will need to manually terminate the backingstore pod.
	podTolerations := pod.Spec.Tolerations
	noobaaTolerations := r.NooBaa.Spec.Tolerations
	for _, noobaaToleration := range noobaaTolerations {
		if !util.ContainsAny(podTolerations, noobaaToleration, util.IsTolerationSuperset) {
			r.Logger.Warnf("Change in Tolerations detected: missing/uncovered (%+v) pod(%+v)", noobaaToleration, podTolerations)
			return true
		}
	}

	// In case noobaa CR was changed and a new affinity was added
	// we want that change to pass to the backingstore pod as well.
	podAffinitiesPtr := pod.Spec.Affinity
	noobaaAffinitiesPtr := r.NooBaa.Spec.Affinity
	// There 4 cases
	//                                          noobaaAffinitiesPtr value
	//                  |         | nil                         | not nil                        |
	//                  | ------- | --------------------------- | ------------------------------ |
	// podAffinitiesPtr | nil     | false (nothing changed)     | true (affinity was added)      |
	// value            | not nil | true (affinity was deleted) | depends on the reference value |
	//                  | ------- | --------------------------- | ------------------------------ |
	if noobaaAffinitiesPtr != nil {
		noobaaAffinities := *noobaaAffinitiesPtr
		if podAffinitiesPtr == nil {
			return true
		}
		podAffinities := *noobaaAffinitiesPtr
		if podAffinities != noobaaAffinities {
			return true
		}
	} else {
		if podAffinitiesPtr != nil {
			return true
		}
	}

	desiredPriorityClassName := ""
	if r.BackingStore.Spec.PVPool != nil {
		desiredPriorityClassName = r.BackingStore.Spec.PVPool.PriorityClassName
	}
	if pod.Spec.PriorityClassName != desiredPriorityClassName {
		r.Logger.Warnf("Change in PriorityClassName detected")
		return true
	}

	return false
}

func (r *Reconciler) reconcileMissingPvcs(pvcsList *corev1.PersistentVolumeClaimList) error {
	r.updatePvcTemplate()
	for i := len(pvcsList.Items); i < r.BackingStore.Spec.PVPool.NumVolumes; i++ {
		postfix := util.RandomHex(4)
		pvcName := fmt.Sprintf("%s-%s-pvc-%s", r.BackingStore.Name, options.SystemName, postfix)
		newPvc := r.PvcAgentTemplate.DeepCopy()
		newPvc.Name = pvcName
		newPvc.Namespace = options.Namespace
		r.Own(newPvc)
		util.KubeCreateSkipExisting(newPvc)
	}
	return nil
}

func (r *Reconciler) isPodinNoobaa(pod *corev1.Pod) bool {
	for _, host := range *r.HostsInfo {
		if strings.HasPrefix(host.Name, pod.Name) {
			return true
		}
	}
	return false
}

// setDesiredN2NTLSEnv sets N2N_TLS_DISABLED on the agent container from the noobaa.io/disable_n2n_tls
// annotation on the NooBaa CR. Agents take part in N2N traffic, so they must use the same
// setting as the core and endpoints.
func (r *Reconciler) setDesiredN2NTLSEnv(c *corev1.Container) {
	util.SetN2NTLSDisabledEnv(&c.Env, util.IsN2NTLSDisabled(r.NooBaa.Annotations))
}

// needUpdateN2NTLS returns true when the agent container's N2N_TLS_DISABLED entries do not
// match the desired shape for the noobaa.io/disable_n2n_tls annotation on the NooBaa CR:
// no entry when unset/false, or a single literal "true" entry when set. Existing pods without
// the env var therefore do not restart while the annotation is absent.
func (r *Reconciler) needUpdateN2NTLS(c *corev1.Container) bool {
	desiredDisabled := util.IsN2NTLSDisabled(r.NooBaa.Annotations)
	if !util.HasDesiredN2NTLSEnv(c.Env, desiredDisabled) {
		r.Logger.Warnf("Change in %s detected: desiredDisabled(%v)", util.N2NTLSDisabledEnv, desiredDisabled)
		return true
	}
	return false
}

func (r *Reconciler) updatePodTemplate() error {
	log := r.Logger.WithField("func", "updatePodTemplate")
	c := &r.PodAgentTemplate.Spec.Containers[0]
	for j := range c.Env {
		switch c.Env[j].Name {
		case "NOOBAA_LOG_LEVEL":
			c.Env[j].Value = r.CoreAppConfig.Data["NOOBAA_LOG_LEVEL"]
		case "NOOBAA_LOG_COLOR":
			c.Env[j].Value = r.CoreAppConfig.Data["NOOBAA_LOG_COLOR"]
		case "ROLLBACK_N2N_TO_ICE":
			c.Env[j].Value = r.CoreAppConfig.Data["ROLLBACK_N2N_TO_ICE"]
		}
	}
	util.ReflectEnvVariable(&c.Env, "HTTP_PROXY")
	util.ReflectEnvVariable(&c.Env, "HTTPS_PROXY")
	util.ReflectEnvVariable(&c.Env, "NO_PROXY")
	r.setDesiredN2NTLSEnv(c)

	c.Image = r.NooBaa.Status.ActualImage
	if r.NooBaa.Spec.ImagePullSecret == nil {
		r.PodAgentTemplate.Spec.ImagePullSecrets =
			[]corev1.LocalObjectReference{}
	} else {
		r.PodAgentTemplate.Spec.ImagePullSecrets =
			[]corev1.LocalObjectReference{*r.NooBaa.Spec.ImagePullSecret}
	}

	bs_label, ok := r.BackingStore.Labels["backingstore"]
	if !ok || bs_label == "" {
		bs_label = "noobaa"
	}

	r.PodAgentTemplate.Labels = map[string]string{
		"app":          "noobaa",
		"pool":         r.BackingStore.Name,
		"backingstore": bs_label,
	}
	if r.NooBaa.Spec.Tolerations != nil {
		r.PodAgentTemplate.Spec.Tolerations = r.NooBaa.Spec.Tolerations
	}
	if r.NooBaa.Spec.Affinity != nil {
		r.PodAgentTemplate.Spec.Affinity = &corev1.Affinity{
			NodeAffinity:    r.NooBaa.Spec.Affinity.NodeAffinity,
			PodAffinity:     r.NooBaa.Spec.Affinity.PodAffinity,
			PodAntiAffinity: r.NooBaa.Spec.Affinity.PodAntiAffinity,
		}
	}
	if r.BackingStore.Spec.PVPool != nil {
		r.PodAgentTemplate.Spec.PriorityClassName = r.BackingStore.Spec.PVPool.PriorityClassName
	}

	if !util.HasNodeInclusionPolicyInPodTopologySpread() {
		log.Info("TopologySpreadConstraints cannot be set because feature gate NodeInclusionPolicyInPodTopologySpread is not supported on this cluster version")
	} else {
		log.Info("Adding default TopologySpreadConstraints to backingstore pod")
		honor := corev1.NodeInclusionPolicyHonor
		topologySpreadConstraint := corev1.TopologySpreadConstraint{
			MaxSkew:           1,
			TopologyKey:       "kubernetes.io/hostname",
			WhenUnsatisfiable: corev1.ScheduleAnyway,
			NodeTaintsPolicy:  &honor,
			LabelSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"backingstore": bs_label,
				},
			},
		}
		r.PodAgentTemplate.Spec.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{topologySpreadConstraint}
	}

	// replace AGENT_CONFIG_SECRET_NAME with actual secret name
	for i, vol := range r.PodAgentTemplate.Spec.Volumes {
		if vol.Secret != nil && vol.Secret.SecretName == "AGENT_CONFIG_SECRET_NAME" {
			r.PodAgentTemplate.Spec.Volumes[i].Secret.SecretName = r.Secret.Name
		}
	}

	return r.updatePodResourcesTemplate(c)
}

func (r *Reconciler) updatePodResourcesTemplate(c *corev1.Container) error {
	profileDefaults := system.GetPVPoolResources(r.NooBaa)

	c.Resources.Requests = profileDefaults.Requests.DeepCopy()
	c.Resources.Limits = profileDefaults.Limits.DeepCopy()

	if pvPool := r.BackingStore.Spec.PVPool; pvPool != nil && pvPool.VolumeResources != nil {
		applyResourceOverrides(&c.Resources, pvPool.VolumeResources)
	}

	if err := validateResourceRequestsVsLimits(c.Resources); err != nil {
		return util.NewPersistentError("InvalidResources",
			fmt.Sprintf("BackingStore %q has invalid resources: %v", r.BackingStore.Name, err))
	}

	r.Logger.Infof("BackingStore %q PV pool resources — requests cpu:%v mem:%v, limits cpu:%v mem:%v",
		r.BackingStore.Name,
		c.Resources.Requests.Cpu(), c.Resources.Requests.Memory(),
		c.Resources.Limits.Cpu(), c.Resources.Limits.Memory())
	return nil
}

// validateResourceRequestsVsLimits checks that for each resource, request does not exceed limit.
func validateResourceRequestsVsLimits(res corev1.ResourceRequirements) error {
	for _, rName := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		req, hasReq := res.Requests[rName]
		lim, hasLim := res.Limits[rName]
		if hasReq && hasLim && req.Cmp(lim) > 0 {
			return fmt.Errorf("request %s (%s) exceeds limit (%s)", rName, req.String(), lim.String())
		}
	}
	return nil
}

func (r *Reconciler) updatePvcTemplate() {
	if r.BackingStore.Spec.PVPool.StorageClass != "" {
		r.PvcAgentTemplate.Spec.StorageClassName = &r.BackingStore.Spec.PVPool.StorageClass
	} else if r.NooBaa.Spec.PVPoolDefaultStorageClass != nil {
		r.PvcAgentTemplate.Spec.StorageClassName = r.NooBaa.Spec.PVPoolDefaultStorageClass
	}
	var volumeSize resource.Quantity
	pvPool := r.BackingStore.Spec.PVPool
	if pvPool.VolumeResources != nil {
		volumeSize = pvPool.VolumeResources.Requests[corev1.ResourceStorage]
	} else {
		volumeSize = *resource.NewQuantity(defaultVolumeSize, resource.BinarySI)
	}
	r.PvcAgentTemplate.Spec.Resources.Requests[corev1.ResourceStorage] = volumeSize
	r.PvcAgentTemplate.Labels = map[string]string{
		"app":  "noobaa",
		"pool": r.BackingStore.Name,
	}
}

func (r *Reconciler) deletePvPool() error {
	podsList := &corev1.PodList{}
	util.KubeList(podsList, client.InNamespace(options.Namespace), client.MatchingLabels{"pool": r.BackingStore.Name})
	util.KubeDeleteAllOf(&corev1.Pod{}, client.InNamespace(options.Namespace), client.MatchingLabels{"pool": r.BackingStore.Name})
	util.KubeDeleteAllOf(&corev1.PersistentVolumeClaim{}, client.InNamespace(options.Namespace), client.MatchingLabels{"pool": r.BackingStore.Name})
	return nil
}

// applyResourceOverrides overrides CPU and memory in dst with values from src
// when present. Used to apply user-specified PVPool.VolumeResources over profile defaults.
func applyResourceOverrides(dst *corev1.ResourceRequirements, src *corev1.VolumeResourceRequirements) {
	overrideList := func(dstList *corev1.ResourceList, srcList corev1.ResourceList) {
		if srcList == nil {
			return
		}
		if qty, ok := srcList[corev1.ResourceCPU]; ok {
			(*dstList)[corev1.ResourceCPU] = qty
		}
		if qty, ok := srcList[corev1.ResourceMemory]; ok {
			(*dstList)[corev1.ResourceMemory] = qty
		}
	}
	overrideList(&dst.Requests, src.Requests)
	overrideList(&dst.Limits, src.Limits)
}
