package validations

import (
	"fmt"
	"net"

	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	"github.com/noobaa/noobaa-operator/v5/pkg/util"
	"k8s.io/apimachinery/pkg/api/equality"
)

// ValidateNoobaaDeletion check the existence of AllowNoobaaDeletion in Noobaa CR
func ValidateNoobaaDeletion(nb nbv1.NooBaa) error {
	if !nb.Spec.CleanupPolicy.AllowNoobaaDeletion {
		return util.ValidationError{
			Msg: "Noobaa cleanup policy is not set, blocking Noobaa deletion",
		}
	}
	return nil
}

// ValidateNoobaaUpdate validates that the updated Noobaa CR is valid.
// PriorityClass existence is checked only when spec changes, so finalizer removal
// is not rejected after a referenced PriorityClass has been deleted.
func ValidateNoobaaUpdate(nb, oldNb nbv1.NooBaa) error {
	// Validate database changes while allowing unrelated updates to legacy CRs,
	// including the cleanup-policy and finalizer updates needed for deletion.
	if !equality.Semantic.DeepEqual(nb.Spec.DBSpec, oldNb.Spec.DBSpec) ||
		!equality.Semantic.DeepEqual(nb.Spec.ExternalPgSecret, oldNb.Spec.ExternalPgSecret) ||
		!equality.Semantic.DeepEqual(nb.Spec.JoinSecret, oldNb.Spec.JoinSecret) {
		if err := util.ValidateNoobaaDBConfiguration(nb); err != nil {
			return err
		}
	}
	if err := validateNoobaaAutoscalerConfig(nb); err != nil {
		return err
	}
	if err := validateNoobaaLoadbalancerSourceSubnets(nb); err != nil {
		return err
	}
	if !equality.Semantic.DeepEqual(nb.Spec, oldNb.Spec) {
		if err := ValidatePriorityClasses(nb); err != nil {
			return err
		}
	}
	return validateTLSSecurity(nb)
}

// ValidateNoobaaCreation validates that the created Noobaa CR is valid
func ValidateNoobaaCreation(nb nbv1.NooBaa) error {
	if err := util.ValidateNoobaaDBConfiguration(nb); err != nil {
		return err
	}
	if err := validateNoobaaAutoscalerConfig(nb); err != nil {
		return err
	}
	if err := validateNoobaaLoadbalancerSourceSubnets(nb); err != nil {
		return err
	}
	if err := ValidatePriorityClasses(nb); err != nil {
		return err
	}
	return validateTLSSecurity(nb)
}

// ValidatePriorityClasses validates that referenced PriorityClasses exist in the cluster
func ValidatePriorityClasses(nb nbv1.NooBaa) error {
	specs := []struct {
		fieldName string
		className string
	}{
		{"corePriorityClassName", nb.Spec.CorePriorityClassName},
		{"dbPriorityClassName", nb.Spec.DBPriorityClassName},
		{"endpointPriorityClassName", nb.Spec.EndpointPriorityClassName},
	}

	for _, s := range specs {
		if s.className == "" {
			continue
		}
		err := util.CheckPriorityClassExists(util.Context(), s.className)
		if err == nil {
			continue
		}
		if util.IsPriorityClassNotFound(err) {
			return util.ValidationError{
				Msg: fmt.Sprintf("Invalid %s %q: %v", s.fieldName, s.className, err),
				Err: err,
			}
		}
		return err
	}

	return nil
}

func validateTLSSecurity(nb nbv1.NooBaa) error {
	if nb.Spec.Security.APIServerSecurity == nil {
		return nil
	}
	if err := util.ValidateTLSSpec(nb.Spec.Security.APIServerSecurity); err != nil {
		return util.ValidationError{Msg: err.Error()}
	}
	return nil
}

// validateNoobaaLoadbalancerSourceSubnets validates that the Noobaa CR has
// a valid loadbalancer source subnet
func validateNoobaaLoadbalancerSourceSubnets(nb nbv1.NooBaa) error {
	for _, subnet := range nb.Spec.LoadBalancerSourceSubnets.S3 {
		if err := validateCIDR(subnet); err != nil {
			return util.ValidationError{
				Msg: fmt.Sprintf("Invalid S3 loadbalancer source subnet %s: %s", subnet, err),
			}
		}
	}

	for _, subnet := range nb.Spec.LoadBalancerSourceSubnets.STS {
		if err := validateCIDR(subnet); err != nil {
			return util.ValidationError{
				Msg: fmt.Sprintf("Invalid STS loadbalancer source subnet %s: %s", subnet, err),
			}
		}
	}

	for _, subnet := range nb.Spec.LoadBalancerSourceSubnets.Vectors {
		if err := validateCIDR(subnet); err != nil {
			return util.ValidationError{
				Msg: fmt.Sprintf("Invalid Vectors loadbalancer source subnet %s: %s", subnet, err),
			}
		}
	}

	return nil
}

func validateCIDR(cidr string) error {
	_, _, err := net.ParseCIDR(cidr)
	if err != nil {
		return err
	}

	return nil
}

func validateNoobaaAutoscalerConfig(nb nbv1.NooBaa) error {
	if (nb.Spec.Autoscaler.AutoscalerType == nbv1.AutoscalerTypeKeda ||
		nb.Spec.Autoscaler.AutoscalerType == nbv1.AutoscalerTypeHPAV2) &&
		nb.Spec.Autoscaler.PrometheusNamespace == "" {
		return util.ValidationError{
			Msg: fmt.Sprintf("Autoscaler %s missing prometheusNamespace property", nb.Spec.Autoscaler.AutoscalerType),
		}
	}
	return nil
}
