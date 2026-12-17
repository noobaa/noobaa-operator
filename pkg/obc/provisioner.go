package obc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	"github.com/noobaa/noobaa-operator/v5/pkg/bucketclass"
	"github.com/noobaa/noobaa-operator/v5/pkg/nb"
	"github.com/noobaa/noobaa-operator/v5/pkg/options"
	"github.com/noobaa/noobaa-operator/v5/pkg/system"
	"github.com/noobaa/noobaa-operator/v5/pkg/util"

	"github.com/kube-object-storage/lib-bucket-provisioner/pkg/provisioner"
	obAPI "github.com/kube-object-storage/lib-bucket-provisioner/pkg/provisioner/api"
	obErrors "github.com/kube-object-storage/lib-bucket-provisioner/pkg/provisioner/api/errors"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type externalDNSService string

const (
	allNamespaces                                = ""
	externalDNSServiceS3      externalDNSService = "s3"
	externalDNSServiceVectors externalDNSService = "vectors"
)

var excludeBucketTaggingLabelKeysSet = map[string]struct{}{
	"app":                {},
	"noobaa-domain":      {},
	"bucket-provisioner": {},
	// labels that are related to provider-consumer setup
	"remote-obc-name":       {},
	"remote-obc-namespace":  {},
	"remote-obc-uid":        {},
	"storage-consumer-name": {},
	"storage-consumer-uuid": {},
}

// Provisioner implements lib-bucket-provisioner callbacks
type Provisioner struct {
	client    client.Client
	scheme    *runtime.Scheme
	recorder  events.EventRecorder
	Logger    *logrus.Entry
	Namespace string
}

// RunProvisioner will run OBC provisioner
func RunProvisioner(client client.Client, scheme *runtime.Scheme, recorder events.EventRecorder) error {

	provisionerName := options.ObjectBucketProvisionerName()
	log := logrus.WithField("provisioner", provisionerName)
	log.Info("OBC Provisioner - start..")

	config := util.KubeConfig()

	p := &Provisioner{
		client:    client,
		scheme:    scheme,
		recorder:  recorder,
		Logger:    log,
		Namespace: options.Namespace,
	}

	// Create and run the s3 provisioner controller.
	// It implements the Provisioner interface expected by the bucket
	// provisioning lib.
	libProv, err := provisioner.NewProvisioner(config, provisionerName, p, allNamespaces)
	if err != nil {
		log.Error(err, "failed to create noobaa provisioner")
		return err
	}

	errStrings := libProv.SetLabels(map[string]string{
		"app":           "noobaa",
		"noobaa-domain": options.SubDomainNS(),
	})
	if errStrings != nil {
		util.Panic(fmt.Errorf("SetLabels errors: %+v", errStrings))
	}

	log.Info("running noobaa provisioner ", provisionerName)
	stopChan := make(chan struct{})
	go func() {
		util.Panic(libProv.Run(stopChan))
	}()

	return nil
}

// GenerateUserID implements lib-bucket-provisioner callback to generate a user ID
func (p Provisioner) GenerateUserID(obc *nbv1.ObjectBucketClaim, ob *nbv1.ObjectBucket) (string, error) {
	// We do not implement this
	return "", nil
}

// Provision implements lib-bucket-provisioner callback to create a new bucket.
// The lib only exposes the OBC phase, so failures are also reported as a Warning event on the OBC
// to make the real reason visible in `kubectl describe obc`.
func (p *Provisioner) Provision(bucketOptions *obAPI.BucketOptions) (*nbv1.ObjectBucket, error) {
	ob, err := p.provision(bucketOptions)
	if err != nil && bucketOptions != nil && bucketOptions.ObjectBucketClaim != nil && p.recorder != nil {
		p.recorder.Eventf(bucketOptions.ObjectBucketClaim, nil, "Warning", "ProvisioningFailed", "Provision", "%v", err)
	}
	return ob, err
}

func (p *Provisioner) provision(bucketOptions *obAPI.BucketOptions) (*nbv1.ObjectBucket, error) {

	log := p.Logger
	log.Infof("Provision: got request to provision bucket %q", bucketOptions.BucketName)

	err := ValidateOBC(bucketOptions.ObjectBucketClaim, false)
	if err != nil {
		return nil, err
	}

	r, err := NewBucketRequest(p, nil, bucketOptions)
	if err != nil {
		return nil, err
	}

	if r.SysClient.NooBaa.DeletionTimestamp != nil {
		finalizersArray := r.SysClient.NooBaa.GetFinalizers()
		if util.Contains(finalizersArray, nbv1.GracefulFinalizer) {
			msg := "NooBaa is in deleting state, new requests will be ignored"
			log.Error(msg)
			return nil, obErrors.NewBucketExistsError(msg)
		}
	}
	// TODO: we need to better handle the case that a bucket was created, but Provision failed
	// right now we will fail on create bucket when Provision is called the second time
	err = r.CreateAndUpdateBucket(p, bucketOptions)
	if err != nil {
		return nil, err
	}

	// create account and give permissions for bucket
	err = r.CreateAccount()
	if err != nil {
		return nil, err
	}

	// TODO: tagging is not yet supported for vector buckets
	if r.BucketClass != nil && r.BucketClass.Spec.VectorPolicy != nil {
		log.Infof("Provision: skipping UpdateBucketTagging for vector bucket %q — not yet supported", r.BucketName)
	} else {
		err = UpdateBucketTagging(r.SysClient, r.OBC)
		if err != nil {
			logrus.Warnf("failed executing UpdateBucketTagging on bucket: %v, %v", r.BucketName, err)
		}
	}
	return r.OB, nil
}

// Grant implements lib-bucket-provisioner callback to use an existing bucket
func (p *Provisioner) Grant(bucketOptions *obAPI.BucketOptions) (*nbv1.ObjectBucket, error) {

	log := p.Logger
	log.Infof("Grant: got request to grant access to bucket %q", bucketOptions.BucketName)

	r, err := NewBucketRequest(p, nil, bucketOptions)
	if err != nil {
		return nil, err
	}

	if r.SysClient.NooBaa.DeletionTimestamp != nil {
		finalizersArray := r.SysClient.NooBaa.GetFinalizers()
		if util.Contains(finalizersArray, nbv1.GracefulFinalizer) {
			msg := "NooBaa is in deleting state, new requests will be ignored"
			log.Error(msg)
			return nil, obErrors.NewBucketExistsError(msg)
		}
	}

	// create account and give permissions for bucket
	err = r.CreateAccount()
	if err != nil {
		return nil, err
	}

	return r.OB, nil
}

// Delete implements lib-bucket-provisioner callback to delete a bucket
func (p *Provisioner) Delete(ob *nbv1.ObjectBucket) error {

	log := p.Logger

	r, err := NewBucketRequest(p, ob, nil)
	if err != nil {
		return err
	}

	log.Infof("Delete: got request to delete bucket %q and account %q", r.BucketName, r.AccountName)

	if ob.Spec.ReclaimPolicy != nil && *ob.Spec.ReclaimPolicy != corev1.PersistentVolumeReclaimDelete {
		// if reclaim policy is not delete, just warn and continue with deletion.
		// we still want to delete because this could be part of resources cleanup after failed provisioning
		log.Warnf("got delete request but reclaim policy is not Delete. assuming this is cleanup after error. ob.Spec.ReclaimPolicy=%q", *ob.Spec.ReclaimPolicy)
	}

	err = r.DeleteBucket()
	if err != nil {
		return err
	}

	err = r.DeleteAccount()
	if err != nil {
		return err
	}

	return nil
}

// Revoke implements lib-bucket-provisioner callback to stop using an existing bucket
func (p *Provisioner) Revoke(ob *nbv1.ObjectBucket) error {

	log := p.Logger

	r, err := NewBucketRequest(p, ob, nil)
	if err != nil {
		return err
	}

	log.Infof("Revoke: got request to revoke access to bucket %q for account %q", r.BucketName, r.AccountName)

	err = r.DeleteAccount()
	if err != nil {
		return err
	}

	return nil
}

// Update implements lib-bucket-provisioner callback to stop using an existing bucket additional config of OBC.
// Failures are also reported as a Warning event on the OBC (referenced by the OB claimRef), since the lib
// only logs them and requeues.
func (p *Provisioner) Update(ob *nbv1.ObjectBucket) error {
	err := p.update(ob)
	if err != nil && ob != nil && ob.Spec.ClaimRef != nil && p.recorder != nil {
		p.recorder.Eventf(ob.Spec.ClaimRef, nil, "Warning", "UpdateFailed", "Update", "%v", err)
	}
	return err
}

func (p *Provisioner) update(ob *nbv1.ObjectBucket) error {
	log := p.Logger
	log.Infof("Update: got request to Update bucket %q", ob.Name)

	err := ValidateOB(ob, false)
	if err != nil {
		return err
	}

	r, err := NewBucketRequest(p, ob, nil)
	if err != nil {
		return err
	}

	// TODO: add support for updating vector buckets (quota, tagging)
	if r.BucketClass != nil && r.BucketClass.Spec.VectorPolicy != nil {
		log.Infof("Update: vector bucket update is currently unsupported, skipping")
		return nil
	}

	if r.BucketClass != nil {
		if _, err = GetQuotaConfig(r.BucketName, &r.BucketClass.Spec, r.OB.Spec.Endpoint.AdditionalConfigData, log); err != nil {
			return err
		}
	}

	if err = r.updateReplicationPolicy(ob); err != nil {
		return err
	}

	if err = r.UpdateBucket(); err != nil {
		return err
	}

	return nil
}

// UpdateBucketTagging is not handled by lib-bucket-provisioner and is a customized function to update bucket tagging with OBC labels
func UpdateBucketTagging(sysClient *system.Client, obc *nbv1.ObjectBucketClaim) error {
	if obc == nil || obc.Labels == nil {
		return fmt.Errorf("OBC is not provided or doesn't contain any label")
	}

	client := &http.Client{Transport: util.InsecureHTTPTransport}
	s3Status := &sysClient.NooBaa.Status.Services.ServiceS3
	s3Config := aws.Config{
		Credentials: credentials.NewStaticCredentialsProvider(
			sysClient.SecretAdmin.StringData["AWS_ACCESS_KEY_ID"],
			sysClient.SecretAdmin.StringData["AWS_SECRET_ACCESS_KEY"],
			"",
		),
		Region:       "us-east-1",
		BaseEndpoint: aws.String(s3Status.InternalDNS[0]),
		HTTPClient:   client,
		// PutBucketTagging is a RequireChecksum op, so the SDK sends x-amz-checksum-crc32
		// regardless of WhenRequired. That is fine: BaseEndpoint below is always the NooBaa
		// S3 service, and noobaa-core ignores both checksum headers for this op -- it has no
		// x-amz-checksum-* handling at all, and Content-MD5 is only length-checked in
		// util/http_utils.js, then used solely by the object-write paths, never by
		// endpoint/s3/ops/s3_put_bucket_tagging.js. aws-sdk-go v1 always attached Content-MD5
		// here, dropping it is intentional. Revisit only if core starts validating either
		// header, or if this client is ever pointed at a non-core S3 endpoint.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	}
	s3Client := s3.NewFromConfig(s3Config, func(o *s3.Options) {
		o.UsePathStyle = true
	})

	// convert labels to tagging array
	taggingArray := []s3types.Tag{}
	for key, value := range obc.Labels {
		if _, ok := excludeBucketTaggingLabelKeysSet[key]; ok {
			continue
		}
		keyPointer := key
		valuePointer := value
		taggingArray = append(taggingArray, s3types.Tag{Key: &keyPointer, Value: &valuePointer})
	}
	logrus.Infof("put bucket tagging on bucket: %s tagging: %+v ", obc.Spec.BucketName, taggingArray)
	if len(taggingArray) == 0 {
		return nil
	}
	_, err := s3Client.PutBucketTagging(context.TODO(), &s3.PutBucketTaggingInput{
		Bucket: &obc.Spec.BucketName,
		Tagging: &s3types.Tagging{
			TagSet: taggingArray,
		},
	})
	if err != nil {
		return err
	}

	return nil
}

// BucketRequest is the context of handling a single bucket request
type BucketRequest struct {
	Provisioner *Provisioner
	OB          *nbv1.ObjectBucket
	OBC         *nbv1.ObjectBucketClaim
	BucketName  string
	AccountName string
	SysClient   *system.Client
	BucketClass *nbv1.BucketClass
}

// NewBucketRequest initializes an obc bucket request
func NewBucketRequest(
	p *Provisioner,
	ob *nbv1.ObjectBucket,
	bucketOptions *obAPI.BucketOptions,
) (*BucketRequest, error) {

	sysClient, err := system.Connect(false)
	if err != nil {
		return nil, err
	}

	s3Hostname := sysClient.S3URL.Hostname()
	s3Port, err := strconv.Atoi(sysClient.S3URL.Port())
	if err != nil {
		return nil, fmt.Errorf("failed to parse s3 port %q. got error: %v", sysClient.S3URL, err)
	}

	vectorsHostname := sysClient.VectorsURL.Hostname()
	vectorsPort, err := strconv.Atoi(sysClient.VectorsURL.Port())
	if err != nil {
		return nil, fmt.Errorf("failed to parse vectors port %q. got error: %v", sysClient.VectorsURL, err)
	}

	r := &BucketRequest{
		Provisioner: p,
		OB:          ob,
		SysClient:   sysClient,
	}

	if r.OB == nil {
		r.OBC = bucketOptions.ObjectBucketClaim
		r.BucketName = bucketOptions.BucketName
		r.AccountName = fmt.Sprintf("obc-account.%s.%x@noobaa.io", r.BucketName, time.Now().Unix())

		bucketClassName := r.OBC.Spec.AdditionalConfig["bucketclass"]
		if bucketClassName == "" {
			bucketClassName = bucketOptions.Parameters["bucketclass"]
		}
		if bucketClassName == "" {
			return nil, fmt.Errorf("failed to find bucket class in OBC %s or storage class %s",
				r.OBC.Name,
				r.OBC.Spec.StorageClassName,
			)
		}

		bucketClass, exists := getBucketClass(r.OBC, bucketOptions, p.Namespace, util.KubeCheck)
		r.BucketClass = bucketClass
		if !exists {
			var msg string
			if bucketClass.GetName() == "" {
				msg = fmt.Sprintf(
					"failed to find bucket class name in OBC %s or storage class %s",
					r.OBC.Name,
					r.OBC.Spec.StorageClassName,
				)
			} else {
				msg = fmt.Sprintf("BucketClass %q not found in namespace %q", bucketClassName, p.Namespace)
			}

			p.recorder.Eventf(r.OBC, nil, "Warning", "MissingBucketClass", "MissingBucketClass", msg)
			return nil, errors.New(msg)
		}
		if r.BucketClass.Status.Phase != nbv1.BucketClassPhaseReady {
			msg := fmt.Sprintf("BucketClass %q is not ready", bucketClassName)
			p.recorder.Eventf(r.OBC, nil, "Warning", "BucketClassNotReady", "BucketClassNotReady", msg)
			return nil, errors.New(msg)
		}

		endpointHostname := s3Hostname
		endpointPort := s3Port
		if r.BucketClass.Spec.VectorPolicy != nil {
			endpointHostname = vectorsHostname
			endpointPort = vectorsPort
		}
		if util.IsRemoteObcAnnotation(r.OBC.Annotations) {
			extSvc := externalDNSServiceS3
			if r.BucketClass.Spec.VectorPolicy != nil {
				extSvc = externalDNSServiceVectors
			}
			extHost, extPort, externalErr := getExternalDNSDetails(sysClient.NooBaa, extSvc)
			if externalErr != nil {
				p.recorder.Eventf(r.OBC, nil, "Warning", "RemoteOBCExternalDNSUnavailable", "RemoteOBCExternalDNSUnavailable",
					fmt.Sprintf("using internal DNS details: %v", externalErr))
			} else {
				endpointHostname = extHost
				endpointPort = extPort
			}
		}

		additionalConfig := r.OBC.Spec.AdditionalConfig
		if additionalConfig == nil {
			additionalConfig = map[string]string{}
		}

		r.OB = &nbv1.ObjectBucket{
			Spec: nbv1.ObjectBucketSpec{
				Connection: &nbv1.ObjectBucketConnection{
					Endpoint: &nbv1.ObjectBucketEndpoint{
						BucketHost:           endpointHostname,
						BucketPort:           endpointPort,
						BucketName:           r.BucketName,
						AdditionalConfigData: additionalConfig,
					},
					AdditionalState: map[string]string{
						"account":               r.AccountName, // needed for delete flow
						"bucketclass":           bucketClassName,
						"bucketclassgeneration": fmt.Sprintf("%d", r.BucketClass.Generation),
					},
				},
			},
		}
	} else {
		if ob.Spec.Connection == nil || ob.Spec.Endpoint == nil {
			return nil, fmt.Errorf("ObjectBucket has no connection/endpoint info %+v", ob)
		}
		r.BucketName = ob.Spec.Endpoint.BucketName
		r.AccountName = ob.Spec.AdditionalState["account"]
		bucketClassName := ob.Spec.AdditionalState["bucketclass"]

		obcNamespace := ""
		if ob.Spec.ClaimRef != nil {
			obcNamespace = ob.Spec.ClaimRef.Namespace
		}
		bucketClass, exists := getBucketClassByName(bucketClassName, obcNamespace, p.Namespace, util.KubeCheck)
		if !exists {
			p.Logger.Warnf("BucketClass %q not found in namespace %q", bucketClassName, p.Namespace)
		}
		r.BucketClass = bucketClass
		if r.OB.Spec.Endpoint.AdditionalConfigData == nil {
			r.OB.Spec.Endpoint.AdditionalConfigData = map[string]string{}
		}
	}

	return r, nil
}

// CreateAndUpdateBucket creates the obc bucket and update
func (r *BucketRequest) CreateAndUpdateBucket(
	p *Provisioner,
	bucketOptions *obAPI.BucketOptions,
) error {

	log := r.Provisioner.Logger
	var err error

	if r.BucketClass != nil && r.BucketClass.Spec.VectorPolicy != nil {
		_, err = r.SysClient.NBClient.GetVectorBucketAPI(nb.GetVectorBucketParams{VectorBucketName: r.BucketName})
	} else {
		_, err = r.SysClient.NBClient.ReadBucketAPI(nb.ReadBucketParams{Name: r.BucketName})
	}
	if err == nil {
		msg := fmt.Sprintf("Bucket %q already exists", r.BucketName)
		log.Error(msg)
		return obErrors.NewBucketExistsError(msg)
	}
	if nbErr, ok := err.(*nb.RPCError); ok && nbErr.RPCCode != "NO_SUCH_BUCKET" {
		return err
	}

	if r.BucketClass == nil {
		return fmt.Errorf("BucketClass not loaded %#v", r)
	}

	if bucketType := r.OBC.Spec.AdditionalConfig["bucketType"]; bucketType == "vector" && r.BucketClass.Spec.VectorPolicy == nil {
		return fmt.Errorf("OBC %q specifies bucketType %q but BucketClass %q does not have a VectorPolicy",
			r.OBC.Name, bucketType, r.BucketClass.Name)
	}

	if r.BucketClass.Spec.VectorPolicy != nil {
		vectorParams := nb.CreateVectorBucketParams{
			VectorBucketName: r.BucketName,
			VectorDBType:     r.BucketClass.Spec.VectorPolicy.VectorDBType,
			NamespaceResource: &nb.NamespaceResourceFullConfig{
				Resource: r.BucketClass.Spec.VectorPolicy.Resource,
				Path:     r.OBC.Spec.AdditionalConfig["path"],
			},
			BucketClaim: &nb.BucketClaimInfo{
				BucketClass: r.BucketClass.Name,
				Namespace:   r.OBC.Namespace,
			},
		}
		_, err := r.SysClient.NBClient.CreateVectorBucketAPI(vectorParams)
		if err != nil {
			if nbErr, ok := err.(*nb.RPCError); ok && nbErr.RPCCode == "BUCKET_ALREADY_EXISTS" {
				msg := fmt.Sprintf("Vector bucket %q already exists", r.BucketName)
				log.Error(msg)
				return obErrors.NewBucketExistsError(msg)
			}
			return fmt.Errorf("Failed to create vector bucket %q with error: %v", r.BucketName, err)
		}
		log.Infof("✅ Successfully created vector bucket %q", r.BucketName)
		_, err = r.SysClient.NBClient.GetVectorBucketAPI(nb.GetVectorBucketParams{VectorBucketName: r.BucketName})
		if err != nil {
			return fmt.Errorf("Failed to read vector bucket %q after creation: %v", r.BucketName, err)
		}
		// TODO: add support for updating vector buckets (quota, tagging)
		return nil
	}

	// Reject an invalid strict quota before tiers or the bucket are created.
	if _, err = GetQuotaConfig(r.BucketName, &r.BucketClass.Spec, r.OB.Spec.Endpoint.AdditionalConfigData, log); err != nil {
		return err
	}

	log.Infof("Provisioner: replication policy %s", r.BucketClass.Spec.ReplicationPolicy)
	var replicationParams *nb.BucketReplicationParams
	replicationPolicy := r.BucketClass.Spec.ReplicationPolicy
	// if OBC has replication policy set it to replication policy instead of the bucketclass
	if r.OBC.Spec.AdditionalConfig["replicationPolicy"] != "" {
		replicationPolicy = r.OBC.Spec.AdditionalConfig["replicationPolicy"]
	}
	if replicationPolicy != "" {
		if replicationParams, _, err = PrepareReplicationParams(r.BucketName, replicationPolicy, false); err != nil {
			return err
		}
	}

	createBucketParams := &nb.CreateBucketParams{
		Name: r.BucketName,
		BucketClaim: &nb.BucketClaimInfo{
			BucketClass: r.BucketClass.Name,
			Namespace:   r.OBC.Namespace,
		},
	}
	if r.BucketClass.Spec.PlacementPolicy != nil {
		if r.OBC.Spec.AdditionalConfig["path"] != "" {
			return fmt.Errorf("Could not create OBC %q with inner path while missing namespace bucketclass", r.OBC.Name)
		}

		tierName, err := bucketclass.CreateTieringStructure(*r.BucketClass.Spec.PlacementPolicy, r.BucketName, r.SysClient.NBClient)
		if err != nil {
			return fmt.Errorf("CreateTieringStructure for PlacementPolicy failed to create policy %q with error: %v", tierName, err)
		}
		createBucketParams.Tiering = tierName
		if r.BucketClass.Spec.ArchivePolicy != nil {
			createBucketParams.ArchivePolicy = &nb.ArchivePolicyConfig{
				DeepArchiveResource: &nb.NamespaceResourceFullConfig{
					Resource: r.BucketClass.Spec.ArchivePolicy.DeepArchiveResource,
				},
			}
		}
	}

	// create NS bucket
	if r.BucketClass.Spec.NamespacePolicy != nil {
		path := r.OBC.Spec.AdditionalConfig["path"]
		if path == "" {
			path = r.BucketName
		}
		createBucketParams.Namespace = bucketclass.CreateNamespaceBucketInfoStructure(*r.BucketClass.Spec.NamespacePolicy, path)
	}

	err = r.SysClient.NBClient.CreateBucketAPI(*createBucketParams)

	if err != nil {
		if nbErr, ok := err.(*nb.RPCError); ok {
			if nbErr.RPCCode == "BUCKET_ALREADY_EXISTS" {
				msg := fmt.Sprintf("Bucket %q already exists", r.BucketName)
				log.Error(msg)
				return obErrors.NewBucketExistsError(msg)
			}
		}
		return fmt.Errorf("Failed to create bucket %q with error: %v", r.BucketName, err)
	}

	log.Infof("PutBucketReplicationAPI params: %v", replicationParams)

	// update replication policy
	if replicationParams != nil {
		err = r.SysClient.NBClient.PutBucketReplicationAPI(*replicationParams)
		if err != nil {
			return fmt.Errorf("Provisioner Failed to update replication on bucket %q with error: %v", r.BucketName, err)
		}
	}

	log.Infof("✅ Successfully created bucket %q", r.BucketName)

	return r.UpdateBucket()
}

// UpdateBucket update obc bucket
func (r *BucketRequest) UpdateBucket() error {

	log := r.Provisioner.Logger

	if r.BucketClass == nil {
		return r.LogAndGetError("BucketClass not loaded %#v", r)
	}

	bucket, err := r.SysClient.NBClient.ReadBucketAPI(nb.ReadBucketParams{Name: r.BucketName})
	if err != nil {
		return r.LogAndGetError("Bucket %q doesn't exist", r.BucketName)
	}

	quotaConfig, err := GetQuotaConfig(r.BucketName, &r.BucketClass.Spec, r.OB.Spec.Endpoint.AdditionalConfigData, log)
	if err != nil {
		return err
	}
	if quotaConfig.IsEqual(bucket.Quota) {
		r.Provisioner.Logger.Infof("UpdateBucket: no changes in quota config")
	} else {
		nb.WarnIfQuotaCappedByFree(r.BucketName, &bucket, nil, quotaConfig, func(format string, args ...interface{}) {
			log.Warnf("QUOTA_WARN: "+format, args...)
		})
		if err := nb.ValidateQuotaAgainstBucketUsage(&bucket, quotaConfig); err != nil {
			return err
		}
		createBucketParams := &nb.CreateBucketParams{
			Name:  r.BucketName,
			Quota: quotaConfig,
		}

		err = r.SysClient.NBClient.UpdateBucketAPI(*createBucketParams)
		if err != nil {
			return r.LogAndGetError("failed to update bucket %q with error: %v", r.BucketName, err)
		}
	}

	log.Infof("✅ Successfully update bucket %q", r.BucketName)
	return nil
}

// GetQuotaConfig Gets minimum QuotaConfig based on OBC config and BucketClass.
func GetQuotaConfig(bucketName string, BucketClassSpec *nbv1.BucketClassSpec, obAdditionalConfig map[string]string, log *logrus.Entry) (*nb.QuotaConfig, error) {
	var obMaxSize, obMaxObjects, bcMaxSize, bcMaxObjects string
	var minMaxSize, minMaxObjects int64

	// An OBC mode overrides the BucketClass mode. An empty mode leaves enforcement unchanged.
	obMode := ""
	if obAdditionalConfig != nil {
		obMaxSize = obAdditionalConfig["maxSize"]
		obMaxObjects = obAdditionalConfig["maxObjects"]
		obMode = obAdditionalConfig["mode"]
	}
	bcMode := ""
	if BucketClassSpec.Quota != nil {
		bcMaxSize = BucketClassSpec.Quota.MaxSize
		bcMaxObjects = BucketClassSpec.Quota.MaxObjects
		bcMode = BucketClassSpec.Quota.Mode
	}
	mode := bcMode
	if obMode != "" {
		mode = obMode
	}
	if mode != "" && mode != nb.QuotaModeStrict && mode != nb.QuotaModeAsync {
		return nil, fmt.Errorf("bucket %q GetQuotaConfig: quota mode must be strict or async", bucketName)
	}

	log.Debugf("getQuotaConfig: bucket %q, obMaxSize %q, obMaxObjects %q, bcMaxSize %q, bcMaxObjects %q, mode %q",
		bucketName, obMaxSize, obMaxObjects, bcMaxSize, bcMaxObjects, mode)

	quota := nb.QuotaConfig{}
	// In order to remove the bucket quota, returns empty quota config if bucketclass and ob have no quota config
	if bcMaxSize == "" && bcMaxObjects == "" && obMaxSize == "" && obMaxObjects == "" {
		if mode == nb.QuotaModeStrict {
			return nil, fmt.Errorf("bucket %q GetQuotaConfig: strict quota requires maxSize and/or maxObjects", bucketName)
		}
		return &quota, nil
	}

	//Parse bucketclass quota and transform to quotaConfig
	if bcMaxSize != "" {
		quantity, err := resource.ParseQuantity(bcMaxSize)
		if err != nil {
			return nil, fmt.Errorf("bucket %q GetQuotaConfig: parse bucketClass maxSize %q: %w", bucketName, bcMaxSize, err)
		}
		minMaxSize = quantity.Value()
	}
	if bcMaxObjects != "" {
		n, err := strconv.ParseInt(bcMaxObjects, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("bucket %q GetQuotaConfig: parse bucketClass maxObjects %q: %w", bucketName, bcMaxObjects, err)
		}
		minMaxObjects = n
	}

	//Parse obc quota transform to quotaConfig
	if obMaxSize != "" {
		quantity, err := resource.ParseQuantity(obMaxSize)
		if err != nil {
			return nil, fmt.Errorf("bucket %q GetQuotaConfig: parse OBC maxSize %q: %w", bucketName, obMaxSize, err)
		}
		obcMaxSizeInt := quantity.Value()
		if minMaxSize == 0 || obcMaxSizeInt < minMaxSize {
			minMaxSize = obcMaxSizeInt
		}
	}

	if obMaxObjects != "" {
		obcMaxObjectsInt, err := strconv.ParseInt(obMaxObjects, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("bucket %q GetQuotaConfig: parse OBC maxObjects %q: %w", bucketName, obMaxObjects, err)
		}
		if minMaxObjects == 0 || obcMaxObjectsInt < minMaxObjects {
			minMaxObjects = obcMaxObjectsInt
		}
	}

	if minMaxSize > 0 {
		f, u := nb.GetBytesAndUnits(minMaxSize, 2)
		quota.Size = &nb.SizeQuotaConfig{Value: f, Unit: u}
	}
	if minMaxObjects > 0 {
		quota.Quantity = &nb.QuantityQuotaConfig{Value: int(minMaxObjects)}
	}
	switch mode {
	case nb.QuotaModeStrict:
		if quota.Size == nil && quota.Quantity == nil {
			return nil, fmt.Errorf("bucket %q GetQuotaConfig: strict quota requires maxSize and/or maxObjects", bucketName)
		}
		quota.Mode = nb.QuotaModeStrict
	case nb.QuotaModeAsync:
		quota.Mode = nb.QuotaModeAsync
	}

	return &quota, nil
}

// LogAndGetError error handler. prints error message to log and returns error
func (r *BucketRequest) LogAndGetError(format string, a ...interface{}) error {
	log := r.Provisioner.Logger
	msg := fmt.Sprintf(format, a...)
	log.Error(msg)
	return errors.New(msg)
}

// CreateAccount creates the obc account
func (r *BucketRequest) CreateAccount() error {

	log := r.Provisioner.Logger
	var defaultResource string
	if r.BucketClass.Spec.PlacementPolicy != nil {
		defaultResource = r.BucketClass.Spec.PlacementPolicy.Tiers[0].BackingStores[0]
	}

	var nsfsAccountConfig *nbv1.AccountNsfsConfig
	// Validation is already performed as part of ValidateOBC before CreateAccount is ever called
	// ...but we revalidate to satisfy the linter.
	if r.OBC.Spec.AdditionalConfig["nsfsAccountConfig"] != "" {
		nsfsAccountConfig = &nbv1.AccountNsfsConfig{}
		err := json.Unmarshal([]byte(r.OBC.Spec.AdditionalConfig["nsfsAccountConfig"]), nsfsAccountConfig)
		if err != nil {
			return fmt.Errorf("failed to parse NSFS config %q: %w", r.OBC.Spec.AdditionalConfig["nsfsAccountConfig"], err)
		}
		// We prefer to make sure this account is only used for its appropriate NSFS operations
		nsfsAccountConfig.NewBucketsPath = ""
		nsfsAccountConfig.NsfsOnly = true
		// -1 is the default CLI value which we use to indicate that the UID/GID should not be set
		// 0 cannot be used since it is a valid GID/UID value
		var IDNullifier = -1
		if nsfsAccountConfig.UID == &IDNullifier {
			nsfsAccountConfig.UID = nil
			nsfsAccountConfig.GID = nil
		}
	}

	accountInfo, err := r.SysClient.NBClient.CreateAccountAPI(nb.CreateAccountParams{
		Name:  r.AccountName,
		Email: r.AccountName,
		// defaultResource is left as-is only because AllowBucketCreate is false
		DefaultResource: defaultResource,
		HasLogin:        false,
		S3Access:        true,
		// If this field is to be changed, DefaultResource above will need to be modified as well
		AllowBucketCreate: false,
		BucketClaimOwner:  r.BucketName,
		NsfsAccountConfig: nsfsAccountConfig,
	})
	if err != nil {
		return err
	}

	var accessKeys nb.S3AccessKeys
	// if we didn't get the access keys in the create_account reply we might be talking to an older noobaa version (prior to 5.1)
	// in that case try to get it using read account
	if len(accountInfo.AccessKeys) == 0 {
		log.Info("CreateAccountAPI did not return access keys. calling ReadAccountAPI to get keys..")
		readAccountReply, err := r.SysClient.NBClient.ReadAccountAPI(nb.ReadAccountParams{Email: r.AccountName})
		if err != nil {
			return err
		}
		accessKeys = readAccountReply.AccessKeys[0]
	} else {
		accessKeys = accountInfo.AccessKeys[0]
	}

	r.OB.Spec.Authentication = &nbv1.ObjectBucketAuthentication{
		AccessKeys: &nbv1.ObjectBucketAccessKeys{
			AccessKeyID:     string(accessKeys.AccessKey),
			SecretAccessKey: string(accessKeys.SecretKey),
		},
	}
	r.OB.Spec.AdditionalState["arn"] = accountInfo.ARN

	log.Infof("✅ Successfully created account %q with access to bucket %q", r.AccountName, r.BucketName)
	return nil
}

// DeleteAccount deletes the obc account
func (r *BucketRequest) DeleteAccount() error {

	log := r.Provisioner.Logger
	log.Infof("deleting account %q", r.AccountName)
	err := r.SysClient.NBClient.DeleteAccountAPI(nb.DeleteAccountParams{Email: r.AccountName})

	if err != nil {
		if nbErr, ok := err.(*nb.RPCError); ok && nbErr.RPCCode == "NO_SUCH_ACCOUNT" {
			log.Warnf("Account to delete was not found %q", r.AccountName)
		} else {
			return fmt.Errorf("failed to delete account %q. got error: %v", r.AccountName, err)
		}
	} else {
		log.Infof("✅ Successfully deleted account %q", r.AccountName)
	}

	return nil
}

// DeleteBucket deletes the obc bucket **including data**
func (r *BucketRequest) DeleteBucket() error {

	// TODO delete bucket data!!!
	var err error
	log := r.Provisioner.Logger
	log.Infof("deleting bucket %q", r.BucketName)
	isVector := (r.BucketClass != nil && r.BucketClass.Spec.VectorPolicy != nil) ||
		r.OB.Spec.Endpoint.AdditionalConfigData["bucketType"] == "vector"
	if isVector {
		err = r.SysClient.NBClient.DeleteVectorBucketAPI(nb.DeleteVectorBucketParams{VectorBucketName: r.BucketName})
	} else if r.BucketClass != nil && r.BucketClass.Spec.NamespacePolicy != nil {
		err = r.SysClient.NBClient.DeleteBucketAPI(nb.DeleteBucketParams{Name: r.BucketName})
	} else {
		err = r.SysClient.NBClient.DeleteBucketAndObjectsAPI(nb.DeleteBucketParams{Name: r.BucketName})
	}

	if err != nil {
		if nbErr, ok := err.(*nb.RPCError); ok && nbErr.RPCCode == "NO_SUCH_BUCKET" {
			log.Warnf("Bucket to delete was not found %q", r.BucketName)
		} else {
			return fmt.Errorf("failed to delete bucket %q. got error: %v", r.BucketName, err)
		}
	} else {
		log.Infof("✅ Successfully deleted bucket %q", r.BucketName)
	}

	return nil
}

// PrepareReplicationParams validates and prepare the replication params
func PrepareReplicationParams(bucketName string, replicationPolicy string, update bool) (*nb.BucketReplicationParams, *nb.DeleteBucketReplicationParams, error) {

	var replicationRules nb.ReplicationPolicy

	if replicationPolicy == "" && update {
		deleteReplicationParams := &nb.DeleteBucketReplicationParams{
			Name: bucketName,
		}
		return nil, deleteReplicationParams, nil
	}

	err := json.Unmarshal([]byte(replicationPolicy), &replicationRules)
	if err != nil {
		return nil, nil, fmt.Errorf("PrepareReplicationParams: Failed to parse replication json %q: %v", replicationRules, err)
	}

	replicationParams := &nb.BucketReplicationParams{
		Name:              bucketName,
		ReplicationPolicy: replicationRules,
	}

	return replicationParams, nil, nil
}

// updateReplicationPolicy validates and prepare the replication params
func (r *BucketRequest) updateReplicationPolicy(ob *nbv1.ObjectBucket) error {
	log := r.Provisioner.Logger
	newReplication := ob.Spec.Endpoint.AdditionalConfigData["replicationPolicy"]
	log.Infof("updateReplicationPolicy: new Replication %q detected on ob: %v", newReplication, ob.Name)

	updateReplicationParams, deleteReplicationParams, err := PrepareReplicationParams(r.BucketName, newReplication, true)
	if err != nil {
		return err
	}

	// delete bucket replication
	if deleteReplicationParams != nil {
		log.Infof("updateReplicationPolicy: deleting replication of bucket %q", ob.Name)
		err = r.SysClient.NBClient.DeleteBucketReplicationAPI(*deleteReplicationParams)
		if err != nil {
			return fmt.Errorf("Provisioner Failed to remove replication of bucket %q with error: %v", ob.Name, err)
		}
		return nil
	}

	// update replication policy
	if updateReplicationParams != nil {
		log.Infof("updateReplicationPolicy: updating replication on ob: %q replicationParams: %+v", ob.Name, updateReplicationParams)
		err = r.SysClient.NBClient.PutBucketReplicationAPI(*updateReplicationParams)
		if err != nil {
			return fmt.Errorf("Provisioner Failed to update replication on bucket %q with error: %v", ob.Name, err)
		}
	}
	log.Infof("updateReplicationPolicy: updated replication successfully")
	return nil
}

// getBucketClass extracts the bucket class name from an OBC (or StorageClass parameters)
// and delegates to getBucketClassByName. Used by the create/provision path where a full
// ObjectBucketClaim is available. On the update path (ObjectBucket only), callers should
// use getBucketClassByName directly with values from AdditionalState and ClaimRef.
func getBucketClass(
	obc *nbv1.ObjectBucketClaim,
	bucketOptions *obAPI.BucketOptions,
	provisionerNS string,
	checkExists func(client.Object) bool,
) (bc *nbv1.BucketClass, exists bool) {
	bucketClass := &nbv1.BucketClass{
		TypeMeta: metav1.TypeMeta{Kind: "BucketClass"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "",
			Namespace: "",
		},
	}

	if obc == nil {
		return bucketClass, false
	}

	bucketclassName := obc.Spec.AdditionalConfig["bucketclass"]
	if bucketclassName == "" && bucketOptions != nil {
		bucketclassName = bucketOptions.Parameters["bucketclass"]
	}
	return getBucketClassByName(bucketclassName, obc.Namespace, provisionerNS, checkExists)
}

// getBucketClassByName looks up a BucketClass by name in the OBC namespace first,
// then in the provisioner (NooBaa system) namespace.
//
// If bucketClassName is empty, returns exists=false.
// If found in obcNamespace, returns that BucketClass with exists=true.
// If found in provisionerNS, returns that BucketClass with exists=true.
// If not found, returns a BucketClass with namespace set to provisionerNS and exists=false.
func getBucketClassByName(
	bucketClassName, obcNamespace, provisionerNS string,
	checkExists func(client.Object) bool,
) (bc *nbv1.BucketClass, exists bool) {
	bucketClass := &nbv1.BucketClass{
		TypeMeta: metav1.TypeMeta{Kind: "BucketClass"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "",
			Namespace: "",
		},
	}

	if bucketClassName == "" {
		return bucketClass, false
	}

	bucketClass.SetName(bucketClassName)

	// Find the bucketclass in the same namespace as the OBC
	if obcNamespace != "" {
		bucketClass.SetNamespace(obcNamespace)
		if checkExists(bucketClass) {
			return bucketClass, true
		}
	}

	// Find the bucketclass in the provisioner namespace
	bucketClass.SetNamespace(provisionerNS)
	if checkExists(bucketClass) {
		return bucketClass, true
	}

	return bucketClass, false
}

// getExternalDNSDetails returns hostname and port for the ObjectBucket ConfigMap from NooBaa status ExternalDNS
func getExternalDNSDetails(nb *nbv1.NooBaa, svc externalDNSService) (string, int, error) {
	if nb == nil || nb.Status.Services == nil {
		return "", 0, fmt.Errorf("no services found in status")
	}
	var externalDNS []string
	switch svc {
	case externalDNSServiceS3:
		externalDNS = nb.Status.Services.ServiceS3.ExternalDNS
	case externalDNSServiceVectors:
		externalDNS = nb.Status.Services.ServiceVectors.ExternalDNS
	default:
		return "", 0, fmt.Errorf("unknown external DNS service %q", svc)
	}
	if len(externalDNS) == 0 {
		return "", 0, fmt.Errorf("no external %q service endpoint in status (Route or LoadBalancer)", svc)
	}
	// ExternalDNS order is defined in CheckServiceStatus:
	// append Route URL when route.Spec.Host is set, then append each LoadBalancer ingress hostname.
	// For status produced by that code, when both exist index 0 is always the Route URL;
	primaryExternalDNS := externalDNS[0]
	uri, err := url.ParseRequestURI(primaryExternalDNS)
	if err != nil {
		return "", 0, err
	}
	hostname := uri.Hostname()
	portStr := uri.Port()
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return "", 0, fmt.Errorf("failed to parse external DNS in %q service: port %q. got error: %v", svc, portStr, err)
	}
	return hostname, port, nil
}
