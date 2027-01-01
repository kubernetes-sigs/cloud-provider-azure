/*
Copyright 2025 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package servicegateway

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/watch"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	watchtools "k8s.io/client-go/tools/watch"

	"sigs.k8s.io/cloud-provider-azure/pkg/consts"
	"sigs.k8s.io/cloud-provider-azure/tests/e2e/utils"
)

// loadBalancerCleanupFinalizer mirrors the upstream service controller's finalizer; the
// difftracker adds it alongside its own so EnsureLoadBalancerDeleted is always invoked.
const (
	serviceGatewayCleanupFinalizer = "servicegateway.azure.com/service-cleanup"
	loadBalancerCleanupFinalizer   = "service.kubernetes.io/load-balancer-cleanup"
)

// A Service can flip between LoadBalancer and ClusterIP at runtime. When it leaves
// LoadBalancer the upstream controller must call EnsureLoadBalancerDeleted (tearing down the
// Azure LB/PIP, deregistering from the Service Gateway, and dropping our finalizers); when it
// returns to LoadBalancer the resources must be re-provisioned against the same Service UID.
// This exercises the deprovision-without-delete and reprovision-on-same-object paths, which the
// create/delete lifecycle specs do not cover.
var _ = Describe("SLB - Service Type Transition", Label(slbTestLabel), func() {
	basename := "slb-type-transition-test"
	serviceName := "type-transition-service"

	var (
		cs clientset.Interface
		ns *v1.Namespace
	)

	BeforeEach(func() {
		var err error
		cs, err = utils.CreateKubeClientSet()
		Expect(err).NotTo(HaveOccurred())

		ns, err = utils.CreateTestingNamespace(basename, cs)
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		if cs != nil && ns != nil {
			Expect(utils.DeleteNamespace(cs, ns.Name)).To(Succeed())

			By("Waiting for Azure cleanup")
			eventuallyAzureCleanup(2 * time.Minute)

			By("Verifying Service Gateway cleanup")
			verifyServiceGatewayCleanup()

			By("Verifying Address Locations cleanup")
			verifyAddressLocationsCleanup()
		}
		cs = nil
		ns = nil
	})

	It("should deprovision on LoadBalancer->ClusterIP and reprovision on ClusterIP->LoadBalancer", func() {
		const (
			numPods          = 6
			servicePort      = int32(8080)
			targetPort       = 8080
			provisionTimeout = 90 * time.Second
			deleteTimeout    = 90 * time.Second
		)

		serviceLabels := map[string]string{"app": serviceName}

		By("Creating backend pods")
		for i := 0; i < numPods; i++ {
			pod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("%s-pod-%d", serviceName, i),
					Namespace: ns.Name,
					Labels:    serviceLabels,
				},
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Name:            "test-app",
							Image:           utils.AgnhostImage,
							ImagePullPolicy: v1.PullIfNotPresent,
							Args:            []string{"netexec", fmt.Sprintf("--http-port=%d", targetPort)},
						},
					},
				},
			}
			_, err := cs.CoreV1().Pods(ns.Name).Create(context.TODO(), pod, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
		}

		By("Waiting for pods to be ready")
		Expect(utils.WaitPodsToBeReady(cs, ns.Name)).To(Succeed())

		By("Creating a LoadBalancer service")
		// ExternalTrafficPolicy is intentionally left at the default (Cluster) so the
		// LoadBalancer->ClusterIP transition only has to clear the type, not also the policy.
		service := &v1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      serviceName,
				Namespace: ns.Name,
			},
			Spec: v1.ServiceSpec{
				Type:     v1.ServiceTypeLoadBalancer,
				Selector: serviceLabels,
				Ports: []v1.ServicePort{
					{
						Port:       servicePort,
						TargetPort: intstr.FromInt(targetPort),
						Protocol:   v1.ProtocolTCP,
					},
				},
			},
		}
		createdService, err := cs.CoreV1().Services(ns.Name).Create(context.TODO(), service, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		serviceUID := string(createdService.UID)
		utils.Logf("LoadBalancer service created with UID: %s", serviceUID)

		By("Waiting for Azure to provision the LoadBalancer")
		eventuallyServiceReconciled(cs, ns.Name, serviceUID, numPods, provisionTimeout)

		By("Verifying both ServiceGateway and LoadBalancer finalizers are present")
		Eventually(func() ([]string, error) {
			return getServiceFinalizers(cs, ns.Name, serviceName)
		}, 30*time.Second, defaultPollInterval).Should(
			And(
				ContainElement(serviceGatewayCleanupFinalizer),
				ContainElement(loadBalancerCleanupFinalizer),
			),
			"a provisioned LoadBalancer should carry both cleanup finalizers")

		By("Transitioning the service from LoadBalancer to ClusterIP")
		Eventually(func() error {
			svc, getErr := cs.CoreV1().Services(ns.Name).Get(context.TODO(), serviceName, metav1.GetOptions{})
			if getErr != nil {
				return getErr
			}
			svc.Spec.Type = v1.ServiceTypeClusterIP
			// LoadBalancer-only fields must be cleared or the API server rejects the update.
			svc.Spec.ExternalTrafficPolicy = ""
			svc.Spec.HealthCheckNodePort = 0
			for i := range svc.Spec.Ports {
				svc.Spec.Ports[i].NodePort = 0
			}
			_, updErr := cs.CoreV1().Services(ns.Name).Update(context.TODO(), svc, metav1.UpdateOptions{})
			return updErr
		}, 30*time.Second, 2*time.Second).Should(Succeed(),
			"LoadBalancer->ClusterIP update should eventually apply")
		utils.Logf("Service type changed to ClusterIP")

		By("Waiting for Azure resources to be deprovisioned")
		eventuallyServiceDeleted(serviceUID, deleteTimeout)

		By("Verifying the Service Gateway finalizers are dropped while the ClusterIP service remains")
		Eventually(func() ([]string, error) {
			return getServiceFinalizers(cs, ns.Name, serviceName)
		}, 60*time.Second, defaultPollInterval).Should(
			And(
				Not(ContainElement(serviceGatewayCleanupFinalizer)),
				Not(ContainElement(loadBalancerCleanupFinalizer)),
			),
			"a ClusterIP service should not retain LoadBalancer cleanup finalizers")
		clusterIPSvc, err := cs.CoreV1().Services(ns.Name).Get(context.TODO(), serviceName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred(), "the service object must survive the ClusterIP transition")
		Expect(clusterIPSvc.Spec.Type).To(Equal(v1.ServiceTypeClusterIP))

		By("Transitioning the service back from ClusterIP to LoadBalancer")
		Eventually(func() error {
			svc, getErr := cs.CoreV1().Services(ns.Name).Get(context.TODO(), serviceName, metav1.GetOptions{})
			if getErr != nil {
				return getErr
			}
			svc.Spec.Type = v1.ServiceTypeLoadBalancer
			_, updErr := cs.CoreV1().Services(ns.Name).Update(context.TODO(), svc, metav1.UpdateOptions{})
			return updErr
		}, 30*time.Second, 2*time.Second).Should(Succeed(),
			"ClusterIP->LoadBalancer update should eventually apply")
		utils.Logf("Service type changed back to LoadBalancer")

		By("Waiting for Azure to re-provision the LoadBalancer against the same UID")
		eventuallyServiceReconciled(cs, ns.Name, serviceUID, numPods, provisionTimeout)

		By("Verifying the cleanup finalizers are re-added")
		Eventually(func() ([]string, error) {
			return getServiceFinalizers(cs, ns.Name, serviceName)
		}, 30*time.Second, defaultPollInterval).Should(
			And(
				ContainElement(serviceGatewayCleanupFinalizer),
				ContainElement(loadBalancerCleanupFinalizer),
			),
			"a re-provisioned LoadBalancer should regain both cleanup finalizers")

		utils.Logf("\n✓ Service type transition test passed: LoadBalancer → ClusterIP → LoadBalancer")
	})

	It("should preserve endpoints on a rapid LoadBalancer->ClusterIP->LoadBalancer toggle (recreate-during-deletion)", func() {
		// When the Service flips back to LoadBalancer while the delete is still in flight, the engine
		// replays the create as a recreate. The recreated LoadBalancer must come up with its backend
		// pods, not an empty pool. Unlike the sequential transition above, this test does NOT wait for
		// the deletion to finish before flipping back, so it exercises the RecreateAfterDeletion path.
		// It can never fail spuriously: the endpoints must end up registered regardless of which path
		// is taken.
		const (
			rapidService     = "rapid-toggle-service"
			numPods          = 4
			servicePort      = int32(8080)
			targetPort       = 8080
			provisionTimeout = 120 * time.Second
		)
		labels := map[string]string{"app": rapidService}

		By("Creating backend pods")
		for i := 0; i < numPods; i++ {
			pod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-pod-%d", rapidService, i), Namespace: ns.Name, Labels: labels},
				Spec: v1.PodSpec{Containers: []v1.Container{{
					Name:            "test-app",
					Image:           utils.AgnhostImage,
					ImagePullPolicy: v1.PullIfNotPresent,
					Args:            []string{"netexec", fmt.Sprintf("--http-port=%d", targetPort)},
				}}},
			}
			_, err := cs.CoreV1().Pods(ns.Name).Create(context.TODO(), pod, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(utils.WaitPodsToBeReady(cs, ns.Name)).To(Succeed())

		By("Creating a LoadBalancer service and waiting for it to register its pods")
		svc := &v1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: rapidService, Namespace: ns.Name},
			Spec: v1.ServiceSpec{
				Type:     v1.ServiceTypeLoadBalancer,
				Selector: labels,
				Ports:    []v1.ServicePort{{Port: servicePort, TargetPort: intstr.FromInt(targetPort), Protocol: v1.ProtocolTCP}},
			},
		}
		created, err := cs.CoreV1().Services(ns.Name).Create(context.TODO(), svc, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		serviceUID := string(created.UID)
		eventuallyServiceReconciled(cs, ns.Name, serviceUID, numPods, provisionTimeout)

		By("Flipping LoadBalancer->ClusterIP and immediately back to LoadBalancer (no settle wait)")
		Eventually(func() error {
			s, getErr := cs.CoreV1().Services(ns.Name).Get(context.TODO(), rapidService, metav1.GetOptions{})
			if getErr != nil {
				return getErr
			}
			s.Spec.Type = v1.ServiceTypeClusterIP
			s.Spec.ExternalTrafficPolicy = ""
			s.Spec.HealthCheckNodePort = 0
			for i := range s.Spec.Ports {
				s.Spec.Ports[i].NodePort = 0
			}
			_, updErr := cs.CoreV1().Services(ns.Name).Update(context.TODO(), s, metav1.UpdateOptions{})
			return updErr
		}, 30*time.Second, 1*time.Second).Should(Succeed(), "LoadBalancer->ClusterIP update should apply")

		// Flip straight back without waiting for the async deletion to finish.
		Eventually(func() error {
			s, getErr := cs.CoreV1().Services(ns.Name).Get(context.TODO(), rapidService, metav1.GetOptions{})
			if getErr != nil {
				return getErr
			}
			s.Spec.Type = v1.ServiceTypeLoadBalancer
			_, updErr := cs.CoreV1().Services(ns.Name).Update(context.TODO(), s, metav1.UpdateOptions{})
			return updErr
		}, 30*time.Second, 1*time.Second).Should(Succeed(), "ClusterIP->LoadBalancer update should apply")
		utils.Logf("Rapid toggle applied; verifying the recreated LoadBalancer keeps its backend pods")

		By("Verifying the recreated LoadBalancer registers all backend pods (not an empty pool)")
		eventuallyServiceReconciled(cs, ns.Name, serviceUID, numPods, provisionTimeout)

		By("Verifying the recreated LoadBalancer regained both cleanup finalizers")
		Eventually(func() ([]string, error) {
			return getServiceFinalizers(cs, ns.Name, rapidService)
		}, 30*time.Second, defaultPollInterval).Should(
			And(
				ContainElement(serviceGatewayCleanupFinalizer),
				ContainElement(loadBalancerCleanupFinalizer),
			),
			"a rapidly recreated LoadBalancer must regain both cleanup finalizers")

		utils.Logf("\n✓ Rapid LoadBalancer→ClusterIP→LoadBalancer toggle preserved all %d endpoints", numPods)
	})

	It("should withdraw a deleted Public IP's address from a rejected Service whose create raced a LoadBalancer->ClusterIP->LoadBalancer round trip", func(ctx SpecContext) {
		// A queued create can be canceled even after both finalizers appear. Once Azure has
		// allocated the IP, the create can outlive the round trip and publish it. The rejected
		// timeout prevents recreation, so cleanup must withdraw that publication.
		const (
			numFillers     = 30
			numTargets     = 4
			numPods        = 2
			targetPort     = 8080
			settleTimeout  = 10 * time.Minute
			cleanupTimeout = 15 * time.Minute
		)
		backendLabels := map[string]string{"app": "round-trip-backend"}

		By("Creating backend pods")
		for i := 0; i < numPods; i++ {
			pod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("round-trip-backend-%d", i), Namespace: ns.Name, Labels: backendLabels},
				Spec: v1.PodSpec{Containers: []v1.Container{{
					Name:            "test-app",
					Image:           utils.AgnhostImage,
					ImagePullPolicy: v1.PullIfNotPresent,
					Args:            []string{"netexec", fmt.Sprintf("--http-port=%d", targetPort)},
				}}},
			}
			_, err := cs.CoreV1().Pods(ns.Name).Create(context.TODO(), pod, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(utils.WaitPodsToBeReady(cs, ns.Name)).To(Succeed())

		By(fmt.Sprintf("Creating %d filler and then %d target LoadBalancer services in one burst", numFillers, numTargets))
		uids := map[string]string{}
		var fillers, targets []string
		createService := func(name string, port int32) {
			svc := &v1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name},
				Spec: v1.ServiceSpec{
					Type:     v1.ServiceTypeLoadBalancer,
					Selector: backendLabels,
					Ports:    []v1.ServicePort{{Port: port, TargetPort: intstr.FromInt(targetPort), Protocol: v1.ProtocolTCP}},
				},
			}
			created, err := cs.CoreV1().Services(ns.Name).Create(context.TODO(), svc, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
			uids[name] = string(created.UID)
		}
		for i := 0; i < numFillers; i++ {
			name := fmt.Sprintf("filler-%d", i)
			createService(name, int32(9000+i))
			fillers = append(fillers, name)
		}
		for i := 0; i < numTargets; i++ {
			name := fmt.Sprintf("target-%d", i)
			createService(name, int32(8100+i))
			targets = append(targets, name)
		}
		// The container's AfterEach allows only a short Azure drain, which this many load balancers exceed.
		defer func() {
			By("Deleting every service and waiting for the Azure cleanup")
			for name := range uids {
				err := cs.CoreV1().Services(ns.Name).Delete(context.TODO(), name, metav1.DeleteOptions{})
				Expect(err == nil || apierrors.IsNotFound(err)).To(BeTrue(), "delete service %s: %v", name, err)
			}
			eventuallyAzureCleanup(cleanupTimeout)
		}()

		By("Transitioning each target after Azure allocates its IP and before ingress publication")
		published := make([]string, len(targets))
		var wg sync.WaitGroup
		for i, name := range targets {
			wg.Go(func() {
				defer GinkgoRecover()
				published[i] = raceInboundCreation(ctx, cs, ns.Name, name, uids[name], settleTimeout)
			})
		}
		wg.Wait()

		By("Waiting for every filler to be provisioned")
		services := cs.CoreV1().Services(ns.Name)
		Eventually(ctx, func() error {
			list, err := services.List(ctx, metav1.ListOptions{})
			if err != nil {
				return err
			}
			ready := make(map[string]bool)
			for i := range list.Items {
				svc := &list.Items[i]
				if string(svc.UID) == uids[svc.Name] {
					ready[svc.Name] = slices.ContainsFunc(svc.Status.LoadBalancer.Ingress, func(in v1.LoadBalancerIngress) bool {
						return in.IP != ""
					})
				}
			}
			for _, name := range fillers {
				if !ready[name] {
					return fmt.Errorf("filler %s has no ingress IP yet", name)
				}
			}
			return nil
		}, settleTimeout, defaultPollInterval).Should(Succeed())

		By("Verifying no target advertises an address that its own Public IP does not back")
		out, err := runAz("network", "public-ip", "list", "--resource-group", resourceGroupName, "--output", "json")
		Expect(err).NotTo(HaveOccurred())
		var pips []AzurePublicIP
		Expect(json.Unmarshal(out, &pips)).To(Succeed())
		Expect(pips).NotTo(BeNil(), "expected an Azure Public IP list")
		byName := make(map[string]string, len(pips))
		for _, pip := range pips {
			byName[strings.ToLower(pip.Name)] = pip.IPAddress
		}
		var stale []string
		raced := 0
		for i, name := range targets {
			backing, exists := byName[inboundServiceName(uids[name])+"-pip"]
			svc, err := services.Get(ctx, name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(string(svc.UID)).To(Equal(uids[name]))
			Expect(svc.Spec.Type).To(Equal(v1.ServiceTypeLoadBalancer))
			Expect(svc.Annotations[consts.ServiceAnnotationLoadBalancerIdleTimeout]).To(Equal("abc"))
			Expect(svc.Finalizers).NotTo(ContainElement(serviceGatewayCleanupFinalizer))
			for _, ingress := range svc.Status.LoadBalancer.Ingress {
				if ingress.IP != "" && !ipEqual(ingress.IP, backing) {
					stale = append(stale, fmt.Sprintf("%s advertises %s, its Public IP has %q", name, ingress.IP, backing))
				}
			}
			if published[i] != "" && !exists {
				utils.Logf("Target %s published %s after the round trip, then its Public IP was deleted", name, published[i])
				raced++
			}
		}
		Expect(stale).To(BeEmpty(), "a target must not advertise an address that no Public IP of its own backs")
		Expect(raced).To(BeNumerically(">", 0),
			"no target published an address after the round trip and then lost its Public IP, so the race was not reproduced")

		utils.Logf("\n✓ %d/%d targets raced the round trip and none kept advertising a deleted Public IP", raced, numTargets)
	})

	// A create adds both finalizers before any Azure resource exists. If the CCM stops in that window
	// and the Service leaves LoadBalancer meanwhile, the restarted CCM must still release its
	// finalizer; otherwise deleting the Service hangs until a later restart.
	It("should release the ServiceGateway finalizer of a Service that left LoadBalancer while the CCM was down", func() {
		if !IsCCMClusterConfigured() {
			Skip(fmt.Sprintf("Skipping: %s environment variable not set", CCMKubeconfigEnvVar))
		}
		ccmClient, err := NewCCMClusterClient()
		Expect(err).NotTo(HaveOccurred())

		By("Creating the state a stopped create leaves behind on a Service retyped to ClusterIP")
		strandedService := "stranded-finalizer-service"
		_, err = cs.CoreV1().Services(ns.Name).Create(context.TODO(), &v1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:       strandedService,
				Finalizers: []string{serviceGatewayCleanupFinalizer, loadBalancerCleanupFinalizer},
			},
			Spec: v1.ServiceSpec{
				Type:     v1.ServiceTypeClusterIP,
				Selector: map[string]string{"app": strandedService},
				Ports:    []v1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(8080)}},
			},
		}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		By("Restarting the CCM")
		Expect(ccmClient.CrashCCMAndWaitForRecovery(context.TODO(), GetCCMRecoveryTimeout())).To(Succeed())

		By("Verifying the restarted CCM released its finalizer while the Service is alive")
		Eventually(func() ([]string, error) {
			return getServiceFinalizers(cs, ns.Name, strandedService)
		}, 3*time.Minute, defaultPollInterval).ShouldNot(ContainElement(serviceGatewayCleanupFinalizer))

		By("Verifying the Service deletes without waiting for another restart")
		Expect(cs.CoreV1().Services(ns.Name).Delete(context.TODO(), strandedService, metav1.DeleteOptions{})).To(Succeed())
		Eventually(func() bool {
			_, getErr := cs.CoreV1().Services(ns.Name).Get(context.TODO(), strandedService, metav1.GetOptions{})
			return apierrors.IsNotFound(getErr)
		}, 1*time.Minute, defaultPollInterval).Should(BeTrue())
	})
})

// getServiceFinalizers returns the finalizers currently set on the named service.
func getServiceFinalizers(cs clientset.Interface, namespace, name string) ([]string, error) {
	svc, err := cs.CoreV1().Services(namespace).Get(context.TODO(), name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return svc.Finalizers, nil
}

func raceInboundCreation(ctx context.Context, cs clientset.Interface, namespace, name, uid string, timeout time.Duration) string {
	services := cs.CoreV1().Services(namespace)
	get := func() (*v1.Service, error) {
		svc, err := services.Get(ctx, name, metav1.GetOptions{})
		if err == nil && string(svc.UID) != uid {
			return nil, StopTrying("target " + name + " was replaced")
		}
		return svc, err
	}
	pipName := inboundServiceName(uid) + "-pip"
	var allocated string
	Eventually(ctx, func() error {
		svc, err := get()
		if err != nil {
			return err
		}
		if !slices.Contains(svc.Finalizers, serviceGatewayCleanupFinalizer) ||
			!slices.Contains(svc.Finalizers, loadBalancerCleanupFinalizer) {
			return fmt.Errorf("target %s has not started provisioning", name)
		}
		pip, err := getAzurePublicIP(pipName)
		if err != nil {
			return err
		}
		if !strings.EqualFold(pip.Name, pipName) || pip.IPAddress == "" {
			return fmt.Errorf("waiting for allocation of %s", pipName)
		}
		allocated = pip.IPAddress
		return nil
	}, timeout, time.Second).Should(Succeed(), "allocate Public IP for %s", name)

	update := func(mutate func(*v1.Service)) *v1.Service {
		var updated *v1.Service
		Eventually(ctx, func() error {
			svc, err := get()
			if err != nil {
				return err
			}
			mutate(svc)
			updated, err = services.Update(ctx, svc, metav1.UpdateOptions{})
			return err
		}, 30*time.Second, 250*time.Millisecond).Should(Succeed(), "update service %s", name)
		return updated
	}

	// Recheck ingress on conflict: publication can win before the ClusterIP update.
	var beforePublication bool
	update(func(svc *v1.Service) {
		beforePublication = len(svc.Status.LoadBalancer.Ingress) == 0
		if svc.Annotations == nil {
			svc.Annotations = map[string]string{}
		}
		svc.Annotations[consts.ServiceAnnotationLoadBalancerIdleTimeout] = "abc"
		svc.Spec.Type = v1.ServiceTypeClusterIP
		svc.Spec.ExternalTrafficPolicy = ""
		svc.Spec.HealthCheckNodePort = 0
		for i := range svc.Spec.Ports {
			svc.Spec.Ports[i].NodePort = 0
		}
	})

	Eventually(ctx, func() (bool, error) {
		events, err := cs.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{
			FieldSelector: fields.OneTermEqualSelector("involvedObject.uid", uid).String(),
		})
		if err != nil {
			return false, err
		}
		return slices.ContainsFunc(events.Items, func(e v1.Event) bool {
			return e.InvolvedObject.Kind == "Service" && string(e.InvolvedObject.UID) == uid &&
				e.Type == v1.EventTypeNormal && e.Reason == "DeletedLoadBalancer"
		}), nil
	}, 2*time.Minute, 250*time.Millisecond).Should(BeTrue(), "controller should delete the load balancer for %s", name)

	back := update(func(svc *v1.Service) {
		svc.Spec.Type = v1.ServiceTypeLoadBalancer
	})
	watchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ip, err := watchRoundTripIngress(watchCtx, cs, back, allocated)
	Expect(err).NotTo(HaveOccurred(), "watch target %s through cleanup", name)
	if !beforePublication {
		return ""
	}
	return ip
}

// Replay every change after the return to LoadBalancer. A poll can miss an IP published
// and withdrawn between two reads, and an earlier publication is not evidence of this race.
func watchRoundTripIngress(ctx context.Context, cs clientset.Interface, back *v1.Service, allocated string) (string, error) {
	if !slices.Contains(back.Finalizers, serviceGatewayCleanupFinalizer) {
		return "", nil
	}
	client := &cache.ListWatch{
		WatchFuncWithContext: func(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
			opts.FieldSelector = fields.OneTermEqualSelector("metadata.name", back.Name).String()
			return cs.CoreV1().Services(back.Namespace).Watch(ctx, opts)
		},
	}
	emptyOnReturn := len(back.Status.LoadBalancer.Ingress) == 0
	var published string
	_, err := watchtools.Until(ctx, back.ResourceVersion, client, func(event watch.Event) (bool, error) {
		if event.Type == watch.Error {
			return false, apierrors.FromObject(event.Object)
		}
		svc, ok := event.Object.(*v1.Service)
		if !ok || event.Type == watch.Deleted || svc.UID != back.UID {
			return false, fmt.Errorf("target %s was deleted or replaced", back.Name)
		}
		if svc.Spec.Type != v1.ServiceTypeLoadBalancer {
			return false, fmt.Errorf("target %s left LoadBalancer during cleanup", back.Name)
		}
		if emptyOnReturn && slices.ContainsFunc(svc.Status.LoadBalancer.Ingress, func(in v1.LoadBalancerIngress) bool {
			return ipEqual(in.IP, allocated)
		}) {
			published = allocated
		}
		return !slices.Contains(svc.Finalizers, serviceGatewayCleanupFinalizer), nil
	})
	return published, err
}

func TestWatchRoundTripIngress(t *testing.T) {
	const ip = "203.0.113.10"
	for _, tc := range []struct {
		name      string
		initial   string
		published string
		replaced  bool
		want      string
	}{
		{name: "brief publication followed by withdrawal", published: ip, want: ip},
		{name: "already published on return", initial: ip, published: ip},
		{name: "wrong address", published: "203.0.113.11"},
		{name: "cleanup without publication"},
		{name: "replacement cannot satisfy the race", published: ip, replaced: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			back := &v1.Service{ObjectMeta: metav1.ObjectMeta{
				Namespace: "test", Name: "target", UID: "original", ResourceVersion: "10",
				Finalizers: []string{serviceGatewayCleanupFinalizer},
			}, Spec: v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer}}
			if tc.initial != "" {
				back.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: tc.initial}}
			}
			w := watch.NewRaceFreeFake()
			if tc.published != "" {
				svc := back.DeepCopy()
				svc.ResourceVersion = "11"
				svc.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: tc.published}}
				if tc.replaced {
					svc.UID = "replacement"
				}
				w.Modify(svc)
			}
			clean := back.DeepCopy()
			clean.ResourceVersion = "12"
			clean.Status.LoadBalancer.Ingress = nil
			w.Modify(clean)
			done := clean.DeepCopy()
			done.ResourceVersion = "13"
			done.Finalizers = nil
			w.Modify(done)

			cs := fake.NewSimpleClientset()
			cs.PrependWatchReactor("services", func(a k8stesting.Action) (bool, watch.Interface, error) {
				opts := a.(k8stesting.WatchAction).GetWatchRestrictions()
				if opts.ResourceVersion != back.ResourceVersion || opts.Fields.String() != "metadata.name=target" {
					t.Errorf("unexpected watch: %+v", opts)
				}
				return true, w, nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			got, err := watchRoundTripIngress(ctx, cs, back, ip)
			g := NewWithT(t)
			if tc.replaced {
				g.Expect(err).To(MatchError(ContainSubstring("deleted or replaced")))
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
			g.Expect(got).To(Equal(tc.want))
		})
	}
}
