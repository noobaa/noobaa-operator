// Package tenantpolicy deploys ValidatingAdmissionPolicies that restrict what tenants can do
// with BucketClasses and ObjectBucketClaims (CVE-2026-133354 mitigation).
//
// The policies are an interim mitigation and are expected to be removed once the operator
// enforces these rules itself.
package tenantpolicy

import (
	"fmt"
	"sort"
	"strings"

	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	"github.com/noobaa/noobaa-operator/v5/pkg/bundle"
	"github.com/noobaa/noobaa-operator/v5/pkg/util"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	// AllowlistConfigMapName is the administrator-owned ConfigMap used as the policies parameter
	AllowlistConfigMapName = "mcg-tenant-allowlist"

	// ManagedLabel marks the policy objects managed by the operator
	ManagedLabel = "noobaa.io/tenant-admission-policy"

	// BucketClassPolicyName is the name of the BucketClass policy and the prefix of its binding
	BucketClassPolicyName = "mcg-restrict-bucketclasses"

	// ObjectBucketClaimPolicyName is the name of the ObjectBucketClaim policy and the prefix of its binding
	ObjectBucketClaimPolicyName = "mcg-restrict-objectbucketclaims"
)

// Inputs are the values computed by the operator and rendered into the ObjectBucketClaim policy
type Inputs struct {
	// SafeBucketClasses are BucketClass names in the NooBaa namespace that tenants may use by default
	SafeBucketClasses map[string]bool
	// TenantBucketClasses are "<namespace>/<name>" of the BucketClasses outside the NooBaa namespace
	TenantBucketClasses map[string]bool
	// StorageClassBucketClass maps a NooBaa OBC StorageClass to its bucketclass parameter
	StorageClassBucketClass map[string]string
	// BrownfieldStorageClasses are NooBaa OBC StorageClasses that are restricted by default
	BrownfieldStorageClasses map[string]bool
}

// IsSafeBucketClass returns true for placement-only BucketClasses. Those create a new bucket on
// the system's own storage, like the default BucketClass. Namespace, vector and archive policies
// expose existing data in a NamespaceStore and a replication policy writes to another bucket.
func IsSafeBucketClass(bc *nbv1.BucketClass) bool {
	spec := &bc.Spec
	return spec.PlacementPolicy != nil &&
		spec.NamespacePolicy == nil &&
		spec.VectorPolicy == nil &&
		(spec.ArchivePolicy == nil || spec.ArchivePolicy.DeepArchiveResource == "") &&
		spec.ReplicationPolicy == ""
}

// ComputeInputs classifies the BucketClasses and StorageClasses for the policy
func ComputeInputs(
	namespace string,
	provisioner string,
	bucketClasses []nbv1.BucketClass,
	storageClasses []storagev1.StorageClass,
) *Inputs {
	in := &Inputs{
		SafeBucketClasses:        map[string]bool{},
		TenantBucketClasses:      map[string]bool{},
		StorageClassBucketClass:  map[string]string{},
		BrownfieldStorageClasses: map[string]bool{},
	}

	for i := range bucketClasses {
		bc := &bucketClasses[i]
		if !isValidName(bc.Name) || !isValidName(bc.Namespace) {
			continue
		}
		if bc.Namespace != namespace {
			in.TenantBucketClasses[bc.Namespace+"/"+bc.Name] = true
		} else if IsSafeBucketClass(bc) {
			in.SafeBucketClasses[bc.Name] = true
		}
	}

	for i := range storageClasses {
		sc := &storageClasses[i]
		if sc.Provisioner != provisioner || !isValidName(sc.Name) {
			continue
		}
		bucketClass := sc.Parameters["bucketclass"]
		if sc.Parameters["bucketName"] != "" || (bucketClass != "" && !isValidName(bucketClass)) {
			in.BrownfieldStorageClasses[sc.Name] = true
		} else if bucketClass != "" {
			in.StorageClassBucketClass[sc.Name] = bucketClass
		}
	}

	return in
}

// isValidName also guarantees the name is safe to embed in a single-quoted CEL string
func isValidName(name string) bool {
	return name != "" && len(validation.IsDNS1123Subdomain(name)) == 0
}

func celBoolMap(m map[string]bool) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, fmt.Sprintf("'%s': true", k))
	}
	sort.Strings(keys)
	return "{" + strings.Join(keys, ", ") + "}"
}

func celStringMap(m map[string]string) string {
	entries := make([]string, 0, len(m))
	for k, v := range m {
		entries = append(entries, fmt.Sprintf("'%s': '%s'", k, v))
	}
	sort.Strings(entries)
	return "{" + strings.Join(entries, ", ") + "}"
}

// OperatorUsername returns the username of the operator service account in the given namespace
func OperatorUsername(namespace string) string {
	sa := util.KubeObject(bundle.File_deploy_service_account_yaml).(*corev1.ServiceAccount)
	return "system:serviceaccount:" + namespace + ":" + sa.Name
}

// RenderBucketClassPolicy returns the desired BucketClass policy for the given NooBaa namespace
func RenderBucketClassPolicy(namespace string) (*admissionv1.ValidatingAdmissionPolicy, error) {
	vap := util.KubeObject(bundle.File_deploy_internal_vap_restrict_bucketclasses_yaml).(*admissionv1.ValidatingAdmissionPolicy)
	if err := setVariables(vap, map[string]string{
		"operatorUser": fmt.Sprintf("'%s'", OperatorUsername(namespace)),
	}); err != nil {
		return nil, err
	}
	return vap, nil
}

func setVariables(vap *admissionv1.ValidatingAdmissionPolicy, computed map[string]string) error {
	missing := map[string]bool{}
	for name := range computed {
		missing[name] = true
	}
	for i := range vap.Spec.Variables {
		v := &vap.Spec.Variables[i]
		if expr, ok := computed[v.Name]; ok {
			v.Expression = expr
			delete(missing, v.Name)
		}
	}
	if len(missing) != 0 {
		return fmt.Errorf("policy %s is missing variables %v", vap.Name, missing)
	}
	return nil
}

// RenderObjectBucketClaimPolicy returns the desired ObjectBucketClaim policy for the given inputs
func RenderObjectBucketClaimPolicy(in *Inputs) (*admissionv1.ValidatingAdmissionPolicy, error) {
	vap := util.KubeObject(bundle.File_deploy_internal_vap_restrict_objectbucketclaims_yaml).(*admissionv1.ValidatingAdmissionPolicy)
	if err := setVariables(vap, map[string]string{
		"safeBucketClasses":        celBoolMap(in.SafeBucketClasses),
		"tenantBucketClasses":      celBoolMap(in.TenantBucketClasses),
		"storageClassBucketClass":  celStringMap(in.StorageClassBucketClass),
		"brownfieldStorageClasses": celBoolMap(in.BrownfieldStorageClasses),
	}); err != nil {
		return nil, err
	}
	return vap, nil
}

// RenderBindings returns the desired policy bindings for the given NooBaa namespace
func RenderBindings(namespace string) []*admissionv1.ValidatingAdmissionPolicyBinding {
	bindings := []*admissionv1.ValidatingAdmissionPolicyBinding{
		util.KubeObject(bundle.File_deploy_internal_vap_binding_restrict_bucketclasses_yaml).(*admissionv1.ValidatingAdmissionPolicyBinding),
		util.KubeObject(bundle.File_deploy_internal_vap_binding_restrict_objectbucketclaims_yaml).(*admissionv1.ValidatingAdmissionPolicyBinding),
	}
	for _, b := range bindings {
		b.Spec.ParamRef.Namespace = namespace
		for i := range b.Spec.MatchResources.NamespaceSelector.MatchExpressions {
			b.Spec.MatchResources.NamespaceSelector.MatchExpressions[i].Values = []string{namespace}
		}
	}
	return bindings
}

// RenderAllowlist returns the initial allow-list ConfigMap for the given NooBaa namespace
func RenderAllowlist(namespace string) *corev1.ConfigMap {
	cm := util.KubeObject(bundle.File_deploy_internal_configmap_tenant_allowlist_yaml).(*corev1.ConfigMap)
	cm.Namespace = namespace
	return cm
}
