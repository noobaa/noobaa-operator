package system

import (
	"fmt"
	"net/url"
	"path"
	"strings"

	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	"github.com/noobaa/noobaa-operator/v5/pkg/nb"
	"github.com/noobaa/noobaa-operator/v5/pkg/util"
	routev1 "github.com/openshift/api/route/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ReconcilePhaseConnecting runs the reconcile phase
func (r *Reconciler) ReconcilePhaseConnecting() error {

	r.SetPhase(
		nbv1.SystemPhaseConnecting,
		"SystemPhaseConnecting",
		"noobaa operator started phase 3/4 - \"Connecting\"",
	)

	if r.JoinSecret == nil {
		r.CheckServiceStatus(r.ServiceMgmt, r.RouteMgmt, &r.NooBaa.Status.Services.ServiceMgmt, "mgmt-https")
	}

	// wait for at least one ready core pod (HA: only the leader becomes Ready; standbys stay not Ready)
	if r.CoreApp.Spec.Replicas == nil {
		return fmt.Errorf("noobaa core statefulset replicas is nil, cannot proceed")
	} else if r.CoreApp.Status.ReadyReplicas < 1 {
		return fmt.Errorf("waiting for noobaa core pod to be ready, currently ready replicas: %d, expected: at least 1 (%d configured)",
			r.CoreApp.Status.ReadyReplicas, *r.CoreApp.Spec.Replicas)
	}

	// Wait until BG matches Spec (0==0 is OK during upgrade hold). Catches CrashLoop/ImagePull
	// when Spec asks for pods, without blocking mid-cutover when Spec is intentionally 0.
	if err := r.waitForBgWorkersReady(); err != nil {
		return err
	}
	if err := r.waitForBgExecutorsReady(); err != nil {
		return err
	}

	if err := r.InitNBClient(); err != nil {
		return err
	}

	r.CheckServiceStatus(r.ServiceS3, r.RouteS3, &r.NooBaa.Status.Services.ServiceS3, "s3-https")
	r.CheckServiceStatus(r.ServiceSts, r.RouteSts, &r.NooBaa.Status.Services.ServiceSts, "sts-https")
	r.CheckServiceStatus(r.ServiceIam, r.RouteIam, &r.NooBaa.Status.Services.ServiceIam, "iam-https")
	r.CheckServiceStatus(r.ServiceVectors, r.RouteVectors, &r.NooBaa.Status.Services.ServiceVectors, "vectors-https")

	return nil

	// if len(r.NooBaa.Status.Services.ServiceMgmt.PodPorts) != 0 {
	// 	podPort := r.NooBaa.Status.Services.ServiceMgmt.PodPorts[0]
	// 	podIP := podPort[strings.Index(podPort, "://")+3 : strings.LastIndex(podPort, ":")]
	// 	r.NBClient = nb.NewClient(&nb.APIRouterPodPort{
	// 		ServiceMgmt: r.ServiceMgmt,
	// 		PodIP:       podIP,
	// 	})
	// 	r.NBClient.SetAuthToken(r.SecretOp.StringData["auth_token"])
	// 	return nil
	// }
}

// CheckServiceStatus populates the status of a service by detecting all of its addresses
func (r *Reconciler) CheckServiceStatus(srv *corev1.Service, route *routev1.Route, status *nbv1.ServiceStatus, portName string) {

	log := r.Logger.WithField("func", "CheckServiceStatus").WithField("service", srv.Name)
	*status = nbv1.ServiceStatus{}
	servicePort := nb.FindPortByName(srv, portName)
	proto := "http"
	if strings.HasSuffix(portName, "https") {
		proto = "https"
	}

	// Node IP:Port
	// Pod IP:Port
	pods := corev1.PodList{}
	podsListOptions := &client.ListOptions{
		Namespace:     r.Request.Namespace,
		LabelSelector: labels.SelectorFromSet(srv.Spec.Selector),
	}
	err := r.Client.List(r.Ctx, &pods, podsListOptions)
	if err == nil {
		for _, pod := range pods.Items {
			if pod.Status.Phase == corev1.PodRunning {
				if pod.Status.HostIP != "" {
					status.NodePorts = append(
						status.NodePorts,
						util.GetFormattedEndpoint(proto, pod.Status.HostIP, servicePort.NodePort),
					)
				}
				if pod.Status.PodIP != "" {
					portNumber, ok := podTargetPortNumber(&pod, servicePort.TargetPort)
					if ok {
						status.PodPorts = append(
							status.PodPorts,
							util.GetFormattedEndpoint(proto, pod.Status.PodIP, portNumber),
						)
					} else {
						log.Warnf("Could not resolve target port %q for pod %s", servicePort.TargetPort.String(), pod.Name)
					}
				}
			}
		}
	}

	// Cluster IP:Port (of the service)
	if srv.Spec.ClusterIP != "" {
		status.InternalIP = append(
			status.InternalIP,
			util.GetFormattedEndpoint(proto, srv.Spec.ClusterIP, servicePort.Port),
		)
		status.InternalDNS = append(
			status.InternalDNS,
			fmt.Sprintf("%s://%s.%s.svc:%d", proto, srv.Name, srv.Namespace, servicePort.Port),
		)
	}

	// Routes IP:Port (of the service) {
	if route.Spec.Host != "" {
		status.ExternalDNS = append(
			status.ExternalDNS,
			util.GetFormattedEndpoint(proto, route.Spec.Host, servicePort.Port),
		)
	}

	// LoadBalancer IP:Port (of the service)
	if srv.Status.LoadBalancer.Ingress != nil {
		for _, lb := range srv.Status.LoadBalancer.Ingress {
			if lb.IP != "" {
				status.ExternalIP = append(
					status.ExternalIP,
					util.GetFormattedEndpoint(proto, lb.IP, servicePort.Port),
				)
			}
			if lb.Hostname != "" {
				status.ExternalDNS = append(
					status.ExternalDNS,
					fmt.Sprintf("%s://%s:%d", proto, lb.Hostname, servicePort.Port),
				)
			}
		}
	}

	// External IP:Port (of the service)
	if srv.Spec.ExternalIPs != nil {
		for _, ip := range srv.Spec.ExternalIPs {
			status.ExternalIP = append(
				status.ExternalIP,
				util.GetFormattedEndpoint(proto, ip, servicePort.Port),
			)
		}
	}

	log.Infof("Collected addresses: %+v", status)
}

// waitForBgWorkersReady waits until bg-workers ReadyReplicas meets Spec.Replicas.
// Spec 0 (upgrade hold) with ReadyReplicas 0 is success.
func (r *Reconciler) waitForBgWorkersReady() error {
	util.KubeCheck(r.BgWorkersApp)
	return errIfNotReadyAgainstSpec("noobaa-bg-workers",
		r.BgWorkersApp.Spec.Replicas, r.BgWorkersApp.Status.ReadyReplicas)
}

// waitForBgExecutorsReady waits until bg-executors ReadyReplicas meets Spec.Replicas when enabled.
// Spec 0 (upgrade hold or scaled off) with ReadyReplicas 0 is success.
func (r *Reconciler) waitForBgExecutorsReady() error {
	if !util.IsBgExecutorsEnabled() {
		return nil
	}
	util.KubeCheck(r.BgExecutorsApp)
	return errIfNotReadyAgainstSpec("noobaa-bg-executors",
		r.BgExecutorsApp.Spec.Replicas, r.BgExecutorsApp.Status.ReadyReplicas)
}

func specReplicasOrZero(replicas *int32) int32 {
	if replicas == nil {
		return 0
	}
	return *replicas
}

func errIfNotReadyAgainstSpec(name string, specReplicas *int32, readyReplicas int32) error {
	desired := specReplicasOrZero(specReplicas)
	if readyReplicas < desired {
		return fmt.Errorf("waiting for %s to be ready, currently ready replicas: %d, expected: %d",
			name, readyReplicas, desired)
	}
	return nil
}

// InitNBClient initialize the noobaa client for making calls to the server.
func (r *Reconciler) InitNBClient() error {
	if r.JoinSecret == nil {
		r.NBClient = nb.NewClient(&nb.APIRouterServicePort{
			ServiceMgmt: r.ServiceMgmt,
		})

	} else {
		addr := r.JoinSecret.StringData["mgmt_addr"]
		u, err := url.Parse(addr)
		// The URL's Parse method "may not necessarily return an error, due to parsing ambiguities"
		if err != nil {
			return err
		}
		u.Path = path.Join(u.Path, "rpc")
		addr = u.String()
		r.NBClient = nb.NewClient(&nb.SimpleRouter{
			Address: addr,
		})
	}

	// Check that the server is indeed serving the API already
	// we use the read_auth call here because it's an API that always answers
	// even when auth_token is empty.
	_, err := r.NBClient.ReadAuthAPI()
	return err
}

// podTargetPortNumber resolves a service targetPort to the numeric container port on a pod.
func podTargetPortNumber(pod *corev1.Pod, targetPort intstr.IntOrString) (int32, bool) {
	if targetPort.Type == intstr.Int {
		return targetPort.IntVal, true
	}
	for i := range pod.Spec.Containers {
		for _, port := range pod.Spec.Containers[i].Ports {
			if port.Name == targetPort.StrVal {
				return port.ContainerPort, true
			}
		}
	}
	return 0, false
}
