package util

import (
	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

var _ = ginkgo.Describe("Predicates Suite", func() {
	ginkgo.Context("IgnoreIfNotInNamespace", func() {
		ginkgo.It("should return true if the object is in the same namespace", func() {
			ns := "test"
			obj := &nbv1.NooBaa{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
				},
			}

			funcs := IgnoreIfNotInNamespace(ns)

			gomega.Expect(funcs.CreateFunc(event.CreateEvent{Object: obj})).To(gomega.BeTrue())
			gomega.Expect(funcs.DeleteFunc(event.DeleteEvent{Object: obj})).To(gomega.BeTrue())
			gomega.Expect(funcs.UpdateFunc(event.UpdateEvent{ObjectNew: obj})).To(gomega.BeTrue())
			gomega.Expect(funcs.GenericFunc(event.GenericEvent{Object: obj})).To(gomega.BeTrue())
		})

		ginkgo.It("should return false if the object is in different namespace", func() {
			ns := "test"
			obj := &nbv1.NooBaa{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "random",
				},
			}

			funcs := IgnoreIfNotInNamespace(ns)

			gomega.Expect(funcs.CreateFunc(event.CreateEvent{Object: obj})).To(gomega.BeFalse())
			gomega.Expect(funcs.DeleteFunc(event.DeleteEvent{Object: obj})).To(gomega.BeFalse())
			gomega.Expect(funcs.UpdateFunc(event.UpdateEvent{ObjectNew: obj})).To(gomega.BeFalse())
			gomega.Expect(funcs.GenericFunc(event.GenericEvent{Object: obj})).To(gomega.BeFalse())
		})
	})

	ginkgo.Context("AnnotationPrefixChangedPredicate", func() {
		p := AnnotationPrefixChangedPredicate{Prefix: "noobaa.io/"}
		update := func(oldAnn, newAnn map[string]string) bool {
			return p.Update(event.UpdateEvent{
				ObjectOld: &nbv1.NooBaa{ObjectMeta: metav1.ObjectMeta{Annotations: oldAnn}},
				ObjectNew: &nbv1.NooBaa{ObjectMeta: metav1.ObjectMeta{Annotations: newAnn}},
			})
		}

		ginkgo.It("should allow update when a noobaa.io/ annotation is added", func() {
			gomega.Expect(update(nil, map[string]string{"noobaa.io/disable_n2n_tls": "true"})).To(gomega.BeTrue())
			gomega.Expect(update(map[string]string{"other": "x"},
				map[string]string{"other": "x", "noobaa.io/disable_n2n_tls": "true"})).To(gomega.BeTrue())
		})

		ginkgo.It("should allow update when a noobaa.io/ annotation value is changed", func() {
			gomega.Expect(update(map[string]string{"noobaa.io/disable_n2n_tls": "true"},
				map[string]string{"noobaa.io/disable_n2n_tls": "false"})).To(gomega.BeTrue())
		})

		ginkgo.It("should allow update when a noobaa.io/ annotation is removed", func() {
			gomega.Expect(update(map[string]string{"noobaa.io/disable_n2n_tls": "true", "other": "x"},
				map[string]string{"other": "x"})).To(gomega.BeTrue())
			gomega.Expect(update(map[string]string{"noobaa.io/disable_n2n_tls": "true"}, nil)).To(gomega.BeTrue())
		})

		ginkgo.It("should allow update when an empty-valued noobaa.io/ annotation is added", func() {
			gomega.Expect(update(nil, map[string]string{"noobaa.io/x": ""})).To(gomega.BeTrue())
		})

		ginkgo.It("should ignore changes to annotations without the noobaa.io/ prefix", func() {
			ann := map[string]string{"noobaa.io/disable_n2n_tls": "true"}
			gomega.Expect(update(ann, map[string]string{
				"noobaa.io/disable_n2n_tls":                        "true",
				"kubectl.kubernetes.io/last-applied-configuration": "{}",
				"MulticloudObjectGatewayProviderMode":              "true",
				"xnoobaa.io/other":                                 "true",
			})).To(gomega.BeFalse())
			gomega.Expect(update(map[string]string{"other": "a"}, map[string]string{"other": "b"})).To(gomega.BeFalse())
		})

		ginkgo.It("should not allow update when annotations are unchanged or nil", func() {
			ann := map[string]string{"noobaa.io/disable_n2n_tls": "true", "other": "x"}
			gomega.Expect(update(ann, map[string]string{"noobaa.io/disable_n2n_tls": "true", "other": "x"})).To(gomega.BeFalse())
			gomega.Expect(update(nil, nil)).To(gomega.BeFalse())
			gomega.Expect(update(nil, map[string]string{})).To(gomega.BeFalse())
			gomega.Expect(update(map[string]string{}, nil)).To(gomega.BeFalse())
		})

		ginkgo.It("should ignore update events with a nil ObjectOld or ObjectNew", func() {
			// Guard against malformed UpdateEvents where controller-runtime delivers a nil old or new object.
			obj := &nbv1.NooBaa{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"noobaa.io/x": "1"}}}
			gomega.Expect(p.Update(event.UpdateEvent{ObjectNew: obj})).To(gomega.BeFalse())
			gomega.Expect(p.Update(event.UpdateEvent{ObjectOld: obj})).To(gomega.BeFalse())
		})

		ginkgo.It("should follow the predicate.Funcs defaults for create, delete and generic", func() {
			obj := &nbv1.NooBaa{}
			gomega.Expect(p.Create(event.CreateEvent{Object: obj})).To(gomega.BeTrue())
			gomega.Expect(p.Delete(event.DeleteEvent{Object: obj})).To(gomega.BeTrue())
			gomega.Expect(p.Generic(event.GenericEvent{Object: obj})).To(gomega.BeTrue())
		})

		ginkgo.It("should allow the update through ComposePredicates", func() {
			composed := ComposePredicates(LabelsChangedPredicate{}, FinalizersChangedPredicate{}, p)
			gomega.Expect(composed.Update(event.UpdateEvent{
				ObjectOld: &nbv1.NooBaa{},
				ObjectNew: &nbv1.NooBaa{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"noobaa.io/disable_n2n_tls": "true"}}},
			})).To(gomega.BeTrue())
			gomega.Expect(composed.Update(event.UpdateEvent{
				ObjectOld: &nbv1.NooBaa{},
				ObjectNew: &nbv1.NooBaa{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"other": "true"}}},
			})).To(gomega.BeFalse())
		})
	})
})
