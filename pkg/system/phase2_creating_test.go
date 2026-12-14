package system

import (
	"context"
	"testing"

	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	"github.com/noobaa/noobaa-operator/v5/pkg/bundle"
	"github.com/noobaa/noobaa-operator/v5/pkg/util"
	routev1 "github.com/openshift/api/route/v1"
	"github.com/sirupsen/logrus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestValidateAzureSTSParams(t *testing.T) {
	tests := []struct {
		name            string
		clientID        string
		resourcegroupID string
		tenantID        string
		subscriptionID  string
		wantOK          bool
	}{
		{
			name:   "none set",
			wantOK: true,
		},
		{
			name:            "all four non-empty",
			clientID:        "c",
			resourcegroupID: "rg",
			tenantID:        "t",
			subscriptionID:  "s",
			wantOK:          true,
		},
		{
			name:     "only clientID",
			clientID: "c",
			wantOK:   false,
		},
		{
			name:            "three of four",
			clientID:        "c",
			resourcegroupID: "rg",
			tenantID:        "t",
			wantOK:          false,
		},
		{
			name:            "two of four",
			clientID:        "c",
			resourcegroupID: "rg",
			wantOK:          false,
		},
		{
			name:            "whitespace-only strings count as set — all four",
			clientID:        " ",
			resourcegroupID: " ",
			tenantID:        " ",
			subscriptionID:  " ",
			wantOK:          true,
		},
		{
			name:     "one non-empty and rest empty",
			clientID: "x",
			wantOK:   false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := validateAzureSTSParams(tt.clientID, tt.resourcegroupID, tt.tenantID, tt.subscriptionID)
			if got != tt.wantOK {
				t.Errorf("validateAzureSTSParams() = %v, want %v", got, tt.wantOK)
			}
		})
	}
}

const routeMgmtTestNS = "route-mgmt-ns"

func newRouteMgmtTestReconciler(t *testing.T, expose, disableRoutes bool, objs ...client.Object) *Reconciler {
	t.Helper()
	nb := &nbv1.NooBaa{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "noobaa",
			Namespace: routeMgmtTestNS,
			UID:       "noobaa-uid",
		},
		Spec: nbv1.NooBaaSpec{
			ExposeManagementRoute: expose,
			DisableRoutes:         disableRoutes,
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(objs...).Build()
	prev := util.SetKubeClientForTest(c)
	t.Cleanup(func() { util.SetKubeClientForTest(prev) })

	route := util.KubeObject(bundle.File_deploy_internal_route_mgmt_yaml).(*routev1.Route)
	route.Namespace = routeMgmtTestNS
	route.Name = "noobaa-mgmt"

	return &Reconciler{
		Request:   types.NamespacedName{Name: nb.Name, Namespace: nb.Namespace},
		Client:    c,
		Scheme:    scheme.Scheme,
		Ctx:       context.TODO(),
		Logger:    logrus.WithField("test", t.Name()),
		NooBaa:    nb,
		RouteMgmt: route,
	}
}

func ownedRouteMgmt(name string, ownerUID types.UID) *routev1.Route {
	route := util.KubeObject(bundle.File_deploy_internal_route_mgmt_yaml).(*routev1.Route)
	route.Namespace = routeMgmtTestNS
	route.Name = name
	if ownerUID != "" {
		route.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: nbv1.SchemeGroupVersion.String(),
			Kind:       "NooBaa",
			Name:       "noobaa",
			UID:        ownerUID,
			Controller: boolPtr(true),
		}}
	}
	return route
}

func boolPtr(v bool) *bool { return &v }

func routeExists(t *testing.T, c client.Client, name string) bool {
	t.Helper()
	err := c.Get(context.TODO(), types.NamespacedName{Name: name, Namespace: routeMgmtTestNS}, &routev1.Route{})
	return err == nil
}

func TestReconcileRouteMgmt(t *testing.T) {
	t.Run("default false deletes owned route", func(t *testing.T) {
		existing := ownedRouteMgmt("noobaa-mgmt", "noobaa-uid")
		r := newRouteMgmtTestReconciler(t, false, false, existing)
		if err := r.ReconcileRouteMgmt(); err != nil {
			t.Fatalf("ReconcileRouteMgmt: %v", err)
		}
		if routeExists(t, r.Client, "noobaa-mgmt") {
			t.Fatal("expected owned RouteMgmt to be deleted when expose is false")
		}
	})

	t.Run("expose true reconciles route", func(t *testing.T) {
		r := newRouteMgmtTestReconciler(t, true, false)
		if err := r.ReconcileRouteMgmt(); err != nil {
			t.Fatalf("ReconcileRouteMgmt: %v", err)
		}
		if !routeExists(t, r.Client, "noobaa-mgmt") {
			t.Fatal("expected RouteMgmt to be created when expose is true")
		}
	})

	t.Run("disableRoutes wins over expose", func(t *testing.T) {
		existing := ownedRouteMgmt("noobaa-mgmt", "noobaa-uid")
		r := newRouteMgmtTestReconciler(t, true, true, existing)
		if err := r.ReconcileRouteMgmt(); err != nil {
			t.Fatalf("ReconcileRouteMgmt: %v", err)
		}
		if routeExists(t, r.Client, "noobaa-mgmt") {
			t.Fatal("expected RouteMgmt to be deleted when DisableRoutes is true")
		}
	})

	t.Run("does not delete unowned route", func(t *testing.T) {
		existing := ownedRouteMgmt("noobaa-mgmt", "other-uid")
		r := newRouteMgmtTestReconciler(t, false, false, existing)
		if err := r.ReconcileRouteMgmt(); err != nil {
			t.Fatalf("ReconcileRouteMgmt: %v", err)
		}
		if !routeExists(t, r.Client, "noobaa-mgmt") {
			t.Fatal("expected unowned RouteMgmt to be left intact")
		}
	})
}
