package util

import (
	"reflect"
	"strings"

	"github.com/sirupsen/logrus"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// ComposePredicates will compose a variable number of predicte and return a predicate that
// will allow events that are allowed by any of the given predicates.
func ComposePredicates(predicates ...predicate.Predicate) predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			for _, p := range predicates {
				if p != nil && p.Create(e) {
					return true
				}
			}
			return false
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			for _, p := range predicates {
				if p != nil && p.Delete(e) {
					return true
				}
			}
			return false
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			for _, p := range predicates {
				if p != nil && p.Update(e) {
					return true
				}
			}
			return false
		},
		GenericFunc: func(e event.GenericEvent) bool {
			for _, p := range predicates {
				if p != nil && p.Generic(e) {
					return true
				}
			}
			return false
		},
	}
}

// LabelsChangedPredicate will only allow events that changed Metadata.Labels
type LabelsChangedPredicate struct {
	predicate.Funcs
}

// Update implements the update event trap for LabelsChangedPredicate
func (p LabelsChangedPredicate) Update(e event.UpdateEvent) bool {
	return e.ObjectOld != nil &&
		e.ObjectNew != nil &&
		!reflect.DeepEqual(e.ObjectOld.GetLabels(), e.ObjectNew.GetLabels())
}

// FinalizersChangedPredicate will only allow events that changed Metadata.Finalizers
type FinalizersChangedPredicate struct {
	predicate.Funcs
}

// Update implements the update event trap for FinalizersChangedPredicate
func (p FinalizersChangedPredicate) Update(e event.UpdateEvent) bool {
	return e.ObjectOld != nil &&
		e.ObjectNew != nil &&
		!reflect.DeepEqual(e.ObjectOld.GetFinalizers(), e.ObjectNew.GetFinalizers())
}

// AnnotationPrefixChangedPredicate will only allow update events that added, removed or changed
// the value of an annotation whose key starts with Prefix (e.g. "noobaa.io/").
// Like the other *ChangedPredicate types, it embeds predicate.Funcs so Create/Delete/Generic
// events are allowed (predicate.Funcs returns true when no func is set).
type AnnotationPrefixChangedPredicate struct {
	predicate.Funcs
	Prefix string
}

// Update implements the update event trap for AnnotationPrefixChangedPredicate
func (p AnnotationPrefixChangedPredicate) Update(e event.UpdateEvent) bool {
	if e.ObjectOld == nil || e.ObjectNew == nil {
		return false
	}
	return !reflect.DeepEqual(
		filterMapByKeyPrefix(e.ObjectOld.GetAnnotations(), p.Prefix),
		filterMapByKeyPrefix(e.ObjectNew.GetAnnotations(), p.Prefix),
	)
}

// filterMapByKeyPrefix returns a new map with only the entries whose key starts with prefix.
// It always returns a non-nil map so nil and empty inputs compare as equal.
func filterMapByKeyPrefix(m map[string]string, prefix string) map[string]string {
	filtered := map[string]string{}
	for k, v := range m {
		if strings.HasPrefix(k, prefix) {
			filtered[k] = v
		}
	}
	return filtered
}

// FilterForOwner will only allow events that owned by noobaa
type FilterForOwner struct {
	OwnerType runtime.Object
	Scheme    *runtime.Scheme
}

// Create implements the create event trap for FilterForOwner
func (p FilterForOwner) Create(e event.CreateEvent) bool {
	eventOwners := e.Object.GetOwnerReferences()
	return p.hasCorrectOwner(eventOwners)

}

// Delete implements the delete event trap for FilterForOwner
func (p FilterForOwner) Delete(e event.DeleteEvent) bool {
	eventOwners := e.Object.GetOwnerReferences()
	return p.hasCorrectOwner(eventOwners)
}

// Update implements the update event trap for FilterForOwner
func (p FilterForOwner) Update(e event.UpdateEvent) bool {
	newEventOwners := e.ObjectNew.GetOwnerReferences()
	return p.hasCorrectOwner(newEventOwners)

}

// Generic implements the generic event trap for FilterForOwner
func (p FilterForOwner) Generic(e event.GenericEvent) bool {
	eventOwners := e.Object.GetOwnerReferences()
	return p.hasCorrectOwner(eventOwners)
}

// hasCorrectOwner checks if one of the owners has a substring that represents an expected owner
func (p FilterForOwner) hasCorrectOwner(arr []v1.OwnerReference) bool {
	// actual owner reference
	var controllerRef *v1.OwnerReference = nil
	for _, r := range arr {
		if r.Controller != nil && *r.Controller {
			controllerRef = &r
			break
		}
	}
	if controllerRef == nil {
		return false
	}
	// expected owner reference kind
	kinds, _, err := p.Scheme.ObjectKinds(p.OwnerType)
	if err != nil || len(kinds) != 1 {
		return false
	}
	return controllerRef.Kind == kinds[0].Kind
}

// LogEventsPredicate will passthrough events while loging a message for each
type LogEventsPredicate struct {
}

// Create implements the create event trap for LogEventsPredicate
func (p LogEventsPredicate) Create(e event.CreateEvent) bool {
	if e.Object != nil {
		logrus.Infof("Create event detected for %s (%s), queuing Reconcile",
			e.Object.GetName(), e.Object.GetNamespace())
	}
	return true
}

// Delete implements the delete event trap for LogEventsPredicate
func (p LogEventsPredicate) Delete(e event.DeleteEvent) bool {
	if e.Object != nil {
		logrus.Infof("Delete event detected for %s (%s), queuing Reconcile",
			e.Object.GetName(), e.Object.GetNamespace())
	}
	return true
}

// Update implements the update event trap for LogEventsPredicate
func (p LogEventsPredicate) Update(e event.UpdateEvent) bool {
	if e.ObjectOld != nil {
		logrus.Debugf("Update event detected for %s (%s), queuing Reconcile",
			e.ObjectOld.GetName(), e.ObjectOld.GetNamespace())
	}
	return true
}

// Generic implements the generic event trap for LogEventsPredicate
func (p LogEventsPredicate) Generic(e event.GenericEvent) bool {
	if e.Object != nil {
		logrus.Debugf("Generic event detected for %s (%s), queuing Reconcile",
			e.Object.GetName(), e.Object.GetNamespace())
	}
	return true
}

// IgnoreIfNotInNamespace returns a predicate function that ignores the object
// if it is not in the given namespace
func IgnoreIfNotInNamespace(ns string) *predicate.Funcs {
	return &predicate.Funcs{
		CreateFunc: func(ce event.CreateEvent) bool {
			if ce.Object == nil {
				return false
			}

			return ce.Object.GetNamespace() == ns
		},
		DeleteFunc: func(de event.DeleteEvent) bool {
			if de.Object == nil {
				return false
			}

			return de.Object.GetNamespace() == ns
		},
		UpdateFunc: func(ue event.UpdateEvent) bool {
			if ue.ObjectNew == nil {
				return false
			}

			return ue.ObjectNew.GetNamespace() == ns
		},
		GenericFunc: func(ge event.GenericEvent) bool {
			if ge.Object == nil {
				return false
			}

			return ge.Object.GetNamespace() == ns
		},
	}
}
