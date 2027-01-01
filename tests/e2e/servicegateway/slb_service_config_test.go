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
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/rand"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"

	"sigs.k8s.io/cloud-provider-azure/pkg/consts"
	"sigs.k8s.io/cloud-provider-azure/tests/e2e/utils"
)

type nicNSGRule struct {
	Name                       string   `json:"name"`
	Description                string   `json:"description"`
	Access                     string   `json:"access"`
	Direction                  string   `json:"direction"`
	Protocol                   string   `json:"protocol"`
	Priority                   int32    `json:"priority"`
	SourceAddressPrefix        string   `json:"sourceAddressPrefix"`
	SourceAddressPrefixes      []string `json:"sourceAddressPrefixes"`
	DestinationAddressPrefix   string   `json:"destinationAddressPrefix"`
	DestinationAddressPrefixes []string `json:"destinationAddressPrefixes"`
	SourcePortRange            string   `json:"sourcePortRange"`
	SourcePortRanges           []string `json:"sourcePortRanges"`
	DestinationPortRange       string   `json:"destinationPortRange"`
	DestinationPortRanges      []string `json:"destinationPortRanges"`
}

type nicNSG struct {
	ID    string            `json:"id"`
	Tags  map[string]string `json:"tags"`
	Rules []nicNSGRule      `json:"rules"`
	State string            `json:"state"`
	NICs  []struct {
		ID string `json:"id"`
	} `json:"nics"`
}

func readNICNSGs() ([]nicNSG, error) {
	query := fmt.Sprintf("[?starts_with(name,'%s')].{id:id,tags:tags,rules:securityRules,state:provisioningState,nics:networkInterfaces}", consts.ServiceGatewayNSGNamePrefix)
	output, err := runAz("network", "nsg", "list", "--subscription", subscriptionID,
		"--resource-group", resourceGroupName, "--query", query, "--output", "json")
	if err != nil {
		return nil, err
	}
	var groups []nicNSG
	if err := json.Unmarshal(output, &groups); err != nil {
		return nil, fmt.Errorf("decode managed NIC NSGs: %w", err)
	}
	return groups, nil
}

func nicNSGValues(single string, multiple []string) []string {
	values := slices.Clone(multiple)
	if single != "" {
		values = append(values, single)
	}
	for i, value := range values {
		if prefix, err := netip.ParsePrefix(value); err == nil {
			values[i] = prefix.Masked().String()
		} else if address, err := netip.ParseAddr(value); err == nil {
			values[i] = address.Unmap().String()
		}
	}
	slices.Sort(values)
	return slices.Compact(values)
}

func nicNSGServiceRules(group nicNSG, uid string) []nicNSGRule {
	var rules []nicNSGRule
	for _, rule := range group.Rules {
		if rule.Description == consts.ServiceGatewayNSGServiceDescriptionPrefix+inboundServiceName(uid) {
			rules = append(rules, rule)
		}
	}
	return rules
}

func nicNSGPolicyErr(group nicNSG, uid, source string, addresses []string, port int32) error {
	rules := nicNSGServiceRules(group, uid)
	if len(rules) != 2 {
		return fmt.Errorf("NSG %s has %d service rules, want one allow and one deny", group.ID, len(rules))
	}
	var allow, deny int32
	for _, rule := range rules {
		if rule.Direction != "Inbound" || rule.Protocol != "Tcp" ||
			!slices.Equal(nicNSGValues(rule.SourcePortRange, rule.SourcePortRanges), []string{"*"}) ||
			!slices.Equal(nicNSGValues(rule.DestinationPortRange, rule.DestinationPortRanges), []string{strconv.Itoa(int(port))}) ||
			!slices.Equal(nicNSGValues(rule.DestinationAddressPrefix, rule.DestinationAddressPrefixes), nicNSGValues("", addresses)) {
			return fmt.Errorf("NSG %s rule %s does not match the backend tuples", group.ID, rule.Name)
		}
		sources := nicNSGValues(rule.SourceAddressPrefix, rule.SourceAddressPrefixes)
		switch {
		case rule.Access == "Allow" && slices.Equal(sources, nicNSGValues("", strings.Split(source, ","))):
			allow = rule.Priority
		case rule.Access == "Deny" && slices.Equal(sources, []string{"*"}):
			deny = rule.Priority
		default:
			return fmt.Errorf("NSG %s rule %s has unexpected source policy", group.ID, rule.Name)
		}
	}
	if allow == 0 || deny <= allow {
		return fmt.Errorf("NSG %s does not allow selected sources before denying other sources", group.ID)
	}
	return nil
}

func checkNICNSGPolicies(uid, source string, addresses map[string][]string, port int32) (map[string]string, error) {
	groups, err := readNICNSGs()
	if err != nil {
		return nil, err
	}
	found := make(map[string]string)
	for _, group := range groups {
		if len(nicNSGServiceRules(group, uid)) == 0 {
			continue
		}
		node := group.Tags[consts.ServiceGatewayNSGNodeTag]
		if _, wanted := addresses[node]; !wanted || found[node] != "" {
			return nil, fmt.Errorf("unexpected or duplicate NSG for node %s", node)
		}
		if group.State != "Succeeded" || len(group.NICs) != 1 ||
			group.Tags[consts.ServiceGatewayNSGOwnerTag] == "" || group.Tags[consts.ServiceGatewayNSGNICTag] == "" {
			return nil, fmt.Errorf("NSG %s has incomplete ownership, provisioning or NIC association", group.ID)
		}
		if err := nicNSGPolicyErr(group, uid, source, addresses[node], port); err != nil {
			return nil, err
		}
		output, err := runAz("rest", "--method", "get", "--url",
			fmt.Sprintf("https://management.azure.com%s?api-version=2018-10-01", group.NICs[0].ID),
			"--query", "properties.networkSecurityGroup.id", "--output", "json")
		if err != nil {
			return nil, err
		}
		var associated string
		if err := json.Unmarshal(output, &associated); err != nil {
			return nil, fmt.Errorf("decode NIC NSG association: %w", err)
		}
		if !strings.EqualFold(associated, group.ID) {
			return nil, fmt.Errorf("NIC %s is associated with %s, want %s", group.NICs[0].ID, associated, group.ID)
		}
		found[node] = group.ID
	}
	if len(found) != len(addresses) {
		return nil, fmt.Errorf("found %d protected NICs, want %d", len(found), len(addresses))
	}
	return found, nil
}

// Inbound Service ports, shared backends, NIC source policies and Public IP configuration.
var _ = Describe("SLB - Service Config Edge Cases", Label(slbTestLabel), func() {
	basename := "slb-service-config-test"

	var (
		cs               clientset.Interface
		ns               *v1.Namespace
		sourcePolicyUIDs []string
	)

	BeforeEach(func() {
		var err error
		cs, err = utils.CreateKubeClientSet()
		Expect(err).NotTo(HaveOccurred())

		ns, err = utils.CreateTestingNamespace(basename, cs)
		Expect(err).NotTo(HaveOccurred())
		sourcePolicyUIDs = nil
	})

	AfterEach(func() {
		if cs != nil && ns != nil {
			Expect(utils.DeleteNamespace(cs, ns.Name)).To(Succeed())

			if len(sourcePolicyUIDs) > 0 {
				Eventually(func() error {
					groups, err := readNICNSGs()
					if err != nil {
						return err
					}
					for _, group := range groups {
						for _, uid := range sourcePolicyUIDs {
							if len(nicNSGServiceRules(group, uid)) != 0 {
								return fmt.Errorf("NSG %s still protects deleted service %s", group.ID, uid)
							}
						}
					}
					return nil
				}, 5*time.Minute, defaultPollInterval).Should(Succeed())
			}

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

	makeNetexecPod := func(name string, labels map[string]string, targetPort int) *v1.Pod {
		return &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name, Labels: labels},
			Spec: v1.PodSpec{
				Containers: []v1.Container{{
					Name:            "test-app",
					Image:           utils.AgnhostImage,
					ImagePullPolicy: v1.PullIfNotPresent,
					Args:            []string{"netexec", fmt.Sprintf("--http-port=%d", targetPort)},
				}},
			},
		}
	}

	serviceWarningCount := func(serviceUID, reason string) (int, error) {
		events, err := cs.CoreV1().Events(ns.Name).List(context.TODO(), metav1.ListOptions{})
		if err != nil {
			return 0, err
		}
		count := 0
		for _, e := range events.Items {
			if e.InvolvedObject.Kind == "Service" && string(e.InvolvedObject.UID) == serviceUID && e.Type == v1.EventTypeWarning && e.Reason == reason {
				count += int(max(1, e.Count))
			}
		}
		return count, nil
	}

	expectServiceEvent := func(serviceUID, reason string) {
		Eventually(func() (int, error) {
			return serviceWarningCount(serviceUID, reason)
		}, 2*time.Minute, 5*time.Second).Should(BeNumerically(">", 0), "expected a "+reason+" event")
	}

	expectTraffic := func(serviceUID, address, podName string, port int) {
		Eventually(func() (int, error) { return countRegisteredEndpoints(inboundServiceName(serviceUID)) }, 4*time.Minute, 10*time.Second).Should(Equal(1))
		Expect(verifyAllPodsReachable(address, port, []string{podName}, 4*time.Minute)).To(Succeed())
	}

	revertPublicIPSelection := func(name, uid, pipName string, revert func(map[string]string)) {
		rejections := func() (int, error) {
			return serviceWarningCount(uid, "ServiceGatewayConfigurationRejected")
		}
		before, err := rejections()
		Expect(err).NotTo(HaveOccurred())
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			svc, err := cs.CoreV1().Services(ns.Name).Get(context.TODO(), name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			revert(svc.Annotations)
			svc.Spec.Ports[0].Port = 81
			_, err = cs.CoreV1().Services(ns.Name).Update(context.TODO(), svc, metav1.UpdateOptions{})
			return err
		})).To(Succeed())
		expectOnlyLoadBalancerRule(uid, "rule-tcp-81")
		Expect(serviceUsesPublicIPErr(uid, publicIPID(pipName))).To(Succeed())
		Consistently(rejections, 30*time.Second, 10*time.Second).Should(Equal(before), "reverting the selection must not add another rejection")
	}

	updateAnnotations := func(name string, mutate func(map[string]string)) {
		Eventually(func() error {
			svc, err := cs.CoreV1().Services(ns.Name).Get(context.TODO(), name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			if svc.Annotations == nil {
				svc.Annotations = map[string]string{}
			}
			mutate(svc.Annotations)
			_, err = cs.CoreV1().Services(ns.Name).Update(context.TODO(), svc, metav1.UpdateOptions{})
			return err
		}, 30*time.Second, 2*time.Second).Should(Succeed())
	}

	It("should create one LB rule per port for a service with many distinct ports", func() {
		const (
			numPods    = 2
			numPorts   = 6
			basePort   = int32(8000)
			baseTarget = 9000
			waitTime   = 90 * time.Second
		)
		serviceName := "many-ports-service"
		labels := map[string]string{"app": serviceName}

		By(fmt.Sprintf("Creating %d pods", numPods))
		for i := 0; i < numPods; i++ {
			// Pods only need to be Ready to register as endpoints; LB rules come from the
			// Service spec, so the pods do not have to listen on every target port.
			_, err := cs.CoreV1().Pods(ns.Name).Create(context.TODO(), makeNetexecPod(fmt.Sprintf("%s-pod-%d", serviceName, i), labels, baseTarget), metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(utils.WaitPodsToBeReady(cs, ns.Name)).To(Succeed())

		By(fmt.Sprintf("Creating a service with %d distinct ports", numPorts))
		ports := make([]v1.ServicePort, 0, numPorts)
		wantPorts := make([]int32, 0, numPorts)
		for i := 0; i < numPorts; i++ {
			fePort := basePort + int32(i)
			ports = append(ports, v1.ServicePort{
				Name:       fmt.Sprintf("p%d", i),
				Port:       fePort,
				TargetPort: intstr.FromInt(baseTarget + i),
				Protocol:   v1.ProtocolTCP,
			})
			wantPorts = append(wantPorts, fePort)
		}
		service := &v1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: serviceName, Namespace: ns.Name},
			Spec: v1.ServiceSpec{
				Type:     v1.ServiceTypeLoadBalancer,
				Selector: labels,
				Ports:    ports,
			},
		}
		created, err := cs.CoreV1().Services(ns.Name).Create(context.TODO(), service, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		serviceUID := string(created.UID)

		By("Waiting for the service to provision and register its pods")
		eventuallyServiceReconciled(cs, ns.Name, serviceUID, numPods, waitTime)

		By(fmt.Sprintf("Verifying the LB has exactly %d rules, one per service port", numPorts))
		Eventually(func() ([]int32, error) {
			return getLoadBalancerFrontendPorts(serviceUID)
		}, 60*time.Second, 5*time.Second).Should(Equal(wantPorts),
			"the LB must have one rule per service port")

		utils.Logf("\n✓ Many-port service produced %d LB rules", numPorts)
	})

	DescribeTable("should keep the same managed Public IP when updating tags and DNS",
		func(changeIPTag bool) {
			var mutationEnabled bool
			if changeIPTag {
				if !IsCCMClusterConfigured() {
					Skip("CCM_KUBECONFIG is required to verify the IP tag mutation setting")
				}
				ccm, err := NewCCMClusterClient()
				Expect(err).NotTo(HaveOccurred())
				config, err := getCloudProviderConfig(context.TODO(), ccm)
				Expect(err).NotTo(HaveOccurred())
				mutationEnabled, _ = config["enableIPTagMutationForExistingPublicIP"].(bool)
			}

			const serviceName = "pip-settings-service"
			labels := map[string]string{"app": serviceName}
			dnsLabel := "sgwe2e-" + rand.String(8)

			_, err := cs.CoreV1().Pods(ns.Name).Create(context.TODO(), makeNetexecPod(serviceName+"-pod", labels, 8080), metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(utils.WaitPodsToBeReady(cs, ns.Name)).To(Succeed())

			By("Creating a service with Public IP tags, an IP tag and a DNS label")
			service := &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      serviceName,
					Namespace: ns.Name,
					Annotations: map[string]string{
						consts.ServiceAnnotationAzurePIPTags:      "sgw-e2e=first",
						consts.ServiceAnnotationDNSLabelName:      dnsLabel,
						consts.ServiceAnnotationIPTagsForPublicIP: "FirstPartyUsage=/Unprivileged",
					},
				},
				Spec: v1.ServiceSpec{
					Type:     v1.ServiceTypeLoadBalancer,
					Selector: labels,
					Ports:    []v1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromInt(8080), Protocol: v1.ProtocolTCP}},
				},
			}
			created, err := cs.CoreV1().Services(ns.Name).Create(context.TODO(), service, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
			serviceUID := string(created.UID)
			eventuallyServiceReconciled(cs, ns.Name, serviceUID, 1, 3*time.Minute)

			expectPublicIP := func(tagValue, label, ipTag string) string {
				var ip string
				Eventually(func() error {
					pip, err := getAzurePublicIP(inboundServiceName(serviceUID) + "-pip")
					if err != nil {
						return err
					}
					switch {
					case pip.Tags["sgw-e2e"] != tagValue:
						return fmt.Errorf("tag sgw-e2e=%q, want %q", pip.Tags["sgw-e2e"], tagValue)
					case pip.Tags[consts.ServiceGatewayManagedTagKey] != consts.ServiceGatewayManagedTagValue:
						return fmt.Errorf("Public IP %s is missing the managed tag", pip.Name)
					case pip.Tags[consts.ServiceTagKey] != ns.Name+"/"+serviceName:
						return fmt.Errorf("ownership tag k8s-azure-service=%q", pip.Tags[consts.ServiceTagKey])
					case pip.Tags[consts.ClusterNameKey] == "":
						return fmt.Errorf("ownership tag k8s-azure-cluster-name is missing")
					case pip.IPAddress == "":
						return fmt.Errorf("Public IP %s has no allocated address", pip.Name)
					case pip.DNSSettings == nil || pip.DNSSettings.DomainNameLabel != label:
						return fmt.Errorf("DNS label %+v, want %q", pip.DNSSettings, label)
					case len(pip.IPTags) != 1 || pip.IPTags[0].IPTagType != "FirstPartyUsage" || pip.IPTags[0].Tag != ipTag:
						return fmt.Errorf("IP tags %+v, want FirstPartyUsage=%s", pip.IPTags, ipTag)
					}
					ip = pip.IPAddress
					return nil
				}, 3*time.Minute, 10*time.Second).Should(Succeed())
				return ip
			}

			By("Verifying the Public IP carries the tags, the ownership tags, the IP tag and the DNS label")
			ip := expectPublicIP("first", dnsLabel, "/Unprivileged")

			By("Updating the Public IP tag and DNS label")
			updatedLabel := dnsLabel + "b"
			updateAnnotations(serviceName, func(a map[string]string) {
				a[consts.ServiceAnnotationAzurePIPTags] = "sgw-e2e=second"
				a[consts.ServiceAnnotationDNSLabelName] = updatedLabel
				if changeIPTag {
					a[consts.ServiceAnnotationIPTagsForPublicIP] = "FirstPartyUsage=/NonProd"
				} else {
					delete(a, consts.ServiceAnnotationIPTagsForPublicIP)
				}
			})

			if changeIPTag && !mutationEnabled {
				By("Rejecting the entire edit when IP tag mutation is disabled")
				expectServiceEvent(serviceUID, "ServiceGatewayConfigurationRejected")
				Expect(expectPublicIP("first", dnsLabel, "/Unprivileged")).To(Equal(ip))
				return
			}

			wantIPTag := "/Unprivileged"
			if changeIPTag {
				wantIPTag = "/NonProd"
			}
			Expect(expectPublicIP("second", updatedLabel, wantIPTag)).To(Equal(ip))
		},
		Entry("when the IP tag annotation is omitted", false),
		Entry("when changing FirstPartyUsage under the configured mutation policy", true),
	)

	It("should allocate the Public IP from a Public IP prefix and keep it when the prefix annotation changes", func() {
		const serviceName = "pip-prefix-service"
		labels := map[string]string{"app": serviceName}
		prefixName := "sgwe2e-prefix-" + rand.String(6)

		By("Creating a StandardV2 Public IP prefix")
		location, err := runAz("group", "show", "--name", resourceGroupName, "--query", "location", "--output", "tsv")
		Expect(err).NotTo(HaveOccurred())
		prefixID := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Network/publicIPPrefixes/%s", subscriptionID, resourceGroupName, prefixName)
		body := fmt.Sprintf(`{"location":%q,"sku":{"name":"StandardV2"},"properties":{"prefixLength":31,"publicIPAddressVersion":"IPv4"}}`, strings.TrimSpace(string(location)))
		_, err = runAz("rest", "--method", "put", "--url", "https://management.azure.com"+prefixID+"?api-version=2025-05-01", "--body", body)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			Eventually(func() error {
				_, err := runAz("rest", "--method", "delete", "--url", "https://management.azure.com"+prefixID+"?api-version=2025-05-01")
				return err
			}, 5*time.Minute, 15*time.Second).Should(Succeed(), "the test prefix must be deleted")
		})
		var prefixRange string
		Eventually(func() error {
			out, err := runAz("rest", "--method", "get", "--url", "https://management.azure.com"+prefixID+"?api-version=2025-05-01", "--query", "properties.ipPrefix", "--output", "tsv")
			prefixRange = strings.TrimSpace(string(out))
			if err == nil && prefixRange == "" {
				err = fmt.Errorf("prefix %s has no address range yet", prefixName)
			}
			return err
		}, 3*time.Minute, 10*time.Second).Should(Succeed())
		allocated, err := netip.ParsePrefix(prefixRange)
		Expect(err).NotTo(HaveOccurred())

		_, err = cs.CoreV1().Pods(ns.Name).Create(context.TODO(), makeNetexecPod(serviceName+"-pod", labels, 8080), metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(utils.WaitPodsToBeReady(cs, ns.Name)).To(Succeed())

		By("Creating a service that uses the prefix")
		service := &v1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:        serviceName,
				Namespace:   ns.Name,
				Annotations: map[string]string{consts.ServiceAnnotationPIPPrefixIDDualStack[false]: prefixID},
			},
			Spec: v1.ServiceSpec{
				Type:     v1.ServiceTypeLoadBalancer,
				Selector: labels,
				Ports:    []v1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromInt(8080), Protocol: v1.ProtocolTCP}},
			},
		}
		created, err := cs.CoreV1().Services(ns.Name).Create(context.TODO(), service, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		serviceUID := string(created.UID)
		eventuallyServiceReconciled(cs, ns.Name, serviceUID, 1, 3*time.Minute)

		By("Verifying the Public IP address comes from the prefix")
		pipName := inboundServiceName(serviceUID) + "-pip"
		pip, err := getAzurePublicIP(pipName)
		Expect(err).NotTo(HaveOccurred())
		ip, err := netip.ParseAddr(pip.IPAddress)
		Expect(err).NotTo(HaveOccurred())
		Expect(allocated.Contains(ip)).To(BeTrue(), "Public IP %s must come from prefix %s", ip, allocated)
		expectTraffic(serviceUID, ip.String(), serviceName+"-pod", 80)

		By("Pointing the annotation at another prefix")
		otherPrefixID := prefixID + "-other"
		Eventually(func() error {
			svc, err := cs.CoreV1().Services(ns.Name).Get(context.TODO(), serviceName, metav1.GetOptions{})
			if err != nil {
				return err
			}
			svc.Annotations[consts.ServiceAnnotationPIPPrefixIDDualStack[false]] = otherPrefixID
			_, err = cs.CoreV1().Services(ns.Name).Update(context.TODO(), svc, metav1.UpdateOptions{})
			return err
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		By("Verifying the change is rejected and the Public IP keeps its address")
		expectServiceEvent(serviceUID, "ServiceGatewayConfigurationRejected")
		pip, err = getAzurePublicIP(pipName)
		Expect(err).NotTo(HaveOccurred())
		Expect(pip.IPAddress).To(Equal(ip.String()))
		Expect(serviceUsesPublicIPErr(serviceUID, publicIPID(pipName))).To(Succeed())
		expectTraffic(serviceUID, ip.String(), serviceName+"-pod", 80)

		By("Restoring the original prefix and changing the port")
		revertPublicIPSelection(serviceName, serviceUID, pipName, func(a map[string]string) {
			a[consts.ServiceAnnotationPIPPrefixIDDualStack[false]] = prefixID
		})
		expectTraffic(serviceUID, ip.String(), serviceName+"-pod", 81)

		By("Deleting the Service and waiting for the allocated Public IP to be released")
		Expect(cs.CoreV1().Services(ns.Name).Delete(context.TODO(), serviceName, metav1.DeleteOptions{})).To(Succeed())
		eventuallyServiceDeleted(serviceUID, 3*time.Minute)

		utils.Logf("✓ Public IP %s was allocated from prefix %s and kept when the annotation changed", ip, allocated)
	})

	createService := func(name string, annotations map[string]string) string {
		service := &v1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name, Annotations: annotations},
			Spec: v1.ServiceSpec{
				Type:     v1.ServiceTypeLoadBalancer,
				Selector: map[string]string{"app": name},
				Ports:    []v1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromInt(8080), Protocol: v1.ProtocolTCP}},
			},
		}
		created, err := cs.CoreV1().Services(ns.Name).Create(context.TODO(), service, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		return string(created.UID)
	}

	// expectServiceOnPublicIP waits until the Service's load balancer uses the Public IP and the Service
	// status reports its address, and returns that address.
	expectServiceOnPublicIP := func(name, serviceUID, publicIPName string) string {
		var address string
		Eventually(func() error {
			if err := serviceUsesPublicIPErr(serviceUID, publicIPID(publicIPName)); err != nil {
				return err
			}
			pip, err := getAzurePublicIP(publicIPName)
			if err != nil {
				return err
			}
			svc, err := cs.CoreV1().Services(ns.Name).Get(context.TODO(), name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			if !strings.EqualFold(pip.ID, publicIPID(publicIPName)) || len(pip.Tags) != 0 {
				return fmt.Errorf("unexpected Public IP identity or tags: %s, %v", pip.ID, pip.Tags)
			}
			if len(svc.Status.LoadBalancer.Ingress) != 1 || svc.Status.LoadBalancer.Ingress[0].IP != pip.IPAddress {
				return fmt.Errorf("service %s ingress %+v, want %s", name, svc.Status.LoadBalancer.Ingress, pip.IPAddress)
			}
			address = pip.IPAddress
			return nil
		}, 10*time.Minute, 10*time.Second).Should(Succeed())
		return address
	}

	expectUserPublicIPUntouched := func(publicIPName string) {
		Eventually(func() error {
			pip, err := getAzurePublicIP(publicIPName)
			if err != nil {
				return err
			}
			if !strings.EqualFold(pip.ID, publicIPID(publicIPName)) || len(pip.Tags) != 0 {
				return fmt.Errorf("unexpected Public IP identity or tags after deletion: %s, %v", pip.ID, pip.Tags)
			}
			if pip.IPConfiguration != nil {
				return fmt.Errorf("the user's Public IP %s is still used by %s", publicIPName, pip.IPConfiguration.ID)
			}
			return nil
		}, 3*time.Minute, 10*time.Second).Should(Succeed())
	}

	It("should retain a named Public IP across equivalent updates and hand it off only after release", func() {
		const name, nextName = "byo-user", "byo-shared"
		pipName := "sgwe2e-user-" + rand.String(6)
		for _, app := range []string{name, nextName} {
			_, err := cs.CoreV1().Pods(ns.Name).Create(context.TODO(), makeNetexecPod(app+"-pod", map[string]string{"app": app}, 8080), metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(utils.WaitPodsToBeReady(cs, ns.Name)).To(Succeed())

		By("Waiting for a missing named Public IP without creating a fallback")
		uid := createService(name, map[string]string{consts.ServiceAnnotationPIPNameDualStack[false]: pipName})
		expectServiceEvent(uid, "PublicIPNotFound")
		Expect(azurePublicIPNamedAbsentErr(pipName)).To(Succeed())
		Expect(serviceDeletedErr(uid)).To(Succeed())
		svc, err := cs.CoreV1().Services(ns.Name).Get(context.TODO(), name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(svc.Status.LoadBalancer.Ingress).To(BeEmpty())

		By("Supplying the Public IP without editing the Service")
		id, address := createUserPublicIP(pipName, "StandardV2")
		Expect(expectServiceOnPublicIP(name, uid, pipName)).To(Equal(address))
		Expect(azurePublicIPAbsentErr(uid)).To(Succeed())
		expectTraffic(uid, address, name+"-pod", 80)

		By("Selecting the same address and changing the port")
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			svc, err := cs.CoreV1().Services(ns.Name).Get(context.TODO(), name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			delete(svc.Annotations, consts.ServiceAnnotationPIPNameDualStack[false])
			svc.Annotations[consts.ServiceAnnotationLoadBalancerIPDualStack[false]] = address
			svc.Spec.Ports[0].Port = 81
			_, err = cs.CoreV1().Services(ns.Name).Update(context.TODO(), svc, metav1.UpdateOptions{})
			return err
		})).To(Succeed())
		expectOnlyLoadBalancerRule(uid, "rule-tcp-81")
		Expect(expectServiceOnPublicIP(name, uid, pipName)).To(Equal(address))
		expectTraffic(uid, address, name+"-pod", 81)

		By("Keeping a second Service that names the same Public IP pending")
		nextUID := createService(nextName, map[string]string{consts.ServiceAnnotationPIPNameDualStack[false]: pipName})
		expectServiceEvent(nextUID, "SharedPublicIPNotSupported")
		Consistently(func() error {
			if err := serviceDeletedErr(nextUID); err != nil {
				return err
			}
			waiting, err := cs.CoreV1().Services(ns.Name).Get(context.TODO(), nextName, metav1.GetOptions{})
			if err != nil {
				return err
			}
			if len(waiting.Status.LoadBalancer.Ingress) != 0 {
				return fmt.Errorf("second Service has ingress while the Public IP is in use: %+v", waiting.Status.LoadBalancer.Ingress)
			}
			return serviceUsesPublicIPErr(uid, id)
		}, 45*time.Second, defaultPollInterval).Should(Succeed())
		expectTraffic(uid, address, name+"-pod", 81)

		By("Releasing the Public IP and waiting for the second Service without editing it")
		Expect(cs.CoreV1().Services(ns.Name).Delete(context.TODO(), name, metav1.DeleteOptions{})).To(Succeed())
		eventuallyServiceDeleted(uid, 3*time.Minute)
		Expect(expectServiceOnPublicIP(nextName, nextUID, pipName)).To(Equal(address))
		Expect(azurePublicIPAbsentErr(nextUID)).To(Succeed())
		expectTraffic(nextUID, address, nextName+"-pod", 80)

		By("Deleting the second Service without deleting the user's Public IP")
		Expect(cs.CoreV1().Services(ns.Name).Delete(context.TODO(), nextName, metav1.DeleteOptions{})).To(Succeed())
		eventuallyServiceDeleted(nextUID, 3*time.Minute)
		expectUserPublicIPUntouched(pipName)
	})

	It("should reject a Public IP change on an existing service and keep its current Public IP", func() {
		const serviceName = "byo-reject-change"
		userPIPName := "sgwe2e-user-" + rand.String(6)
		otherName := "sgwe2e-other-" + rand.String(6)
		_, userIP := createUserPublicIP(userPIPName, "StandardV2")
		createUserPublicIP(otherName, "StandardV2")

		_, err := cs.CoreV1().Pods(ns.Name).Create(context.TODO(), makeNetexecPod(serviceName+"-pod", map[string]string{"app": serviceName}, 8080), metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(utils.WaitPodsToBeReady(cs, ns.Name)).To(Succeed())

		By("Creating a service that chooses the user's Public IP by address")
		serviceUID := createService(serviceName, map[string]string{consts.ServiceAnnotationLoadBalancerIPDualStack[false]: userIP})
		Expect(expectServiceOnPublicIP(serviceName, serviceUID, userPIPName)).To(Equal(userIP))

		By("Probing traffic to the user's Public IP as the baseline")
		expectTraffic(serviceUID, userIP, serviceName+"-pod", 80)

		By("Choosing another user's Public IP by name")
		updateAnnotations(serviceName, func(a map[string]string) {
			delete(a, consts.ServiceAnnotationLoadBalancerIPDualStack[false])
			a[consts.ServiceAnnotationPIPNameDualStack[false]] = otherName
		})
		expectServiceEvent(serviceUID, "ServiceGatewayConfigurationRejected")
		Consistently(func() error {
			if err := serviceUsesPublicIPErr(serviceUID, publicIPID(userPIPName)); err != nil {
				return err
			}
			svc, err := cs.CoreV1().Services(ns.Name).Get(context.TODO(), serviceName, metav1.GetOptions{})
			if err != nil {
				return err
			}
			if len(svc.Status.LoadBalancer.Ingress) != 1 || svc.Status.LoadBalancer.Ingress[0].IP != userIP {
				return fmt.Errorf("service ingress %+v, want %s", svc.Status.LoadBalancer.Ingress, userIP)
			}
			n, err := countRegisteredEndpoints(inboundServiceName(serviceUID))
			if err != nil {
				return err
			}
			if n != 1 {
				return fmt.Errorf("registered endpoints = %d, want 1", n)
			}
			return nil
		}, 60*time.Second, 10*time.Second).Should(Succeed(), "the rejected change must keep the live load balancer on its current Public IP")
		expectUserPublicIPUntouched(otherName)
		expectTraffic(serviceUID, userIP, serviceName+"-pod", 80)

		By("Restoring the original Public IP and changing the port")
		revertPublicIPSelection(serviceName, serviceUID, userPIPName, func(a map[string]string) {
			delete(a, consts.ServiceAnnotationPIPNameDualStack[false])
			a[consts.ServiceAnnotationLoadBalancerIPDualStack[false]] = userIP
		})
		Expect(expectServiceOnPublicIP(serviceName, serviceUID, userPIPName)).To(Equal(userIP))
		expectTraffic(serviceUID, userIP, serviceName+"-pod", 81)

		By("Deleting the service")
		Expect(cs.CoreV1().Services(ns.Name).Delete(context.TODO(), serviceName, metav1.DeleteOptions{})).To(Succeed())
		eventuallyServiceDeleted(serviceUID, 3*time.Minute)

		By("Verifying the user's Public IPs are kept and free")
		expectUserPublicIPUntouched(userPIPName)
		expectUserPublicIPUntouched(otherName)

		utils.Logf("✓ The service kept Public IP %s when its choice changed", userIP)
	})

	It("should reject a user's Public IP it cannot use without changing it", func() {
		standardPIPName := "sgwe2e-standard-" + rand.String(6)
		userPIPName := "sgwe2e-user-" + rand.String(6)
		createUserPublicIP(standardPIPName, "Standard")
		createUserPublicIP(userPIPName, "StandardV2")

		By("Creating a service on a Standard Public IP and one that would tag the user's Public IP")
		standardUID := createService("byo-standard", map[string]string{consts.ServiceAnnotationPIPNameDualStack[false]: standardPIPName})
		taggedUID := createService("byo-tagged", map[string]string{
			consts.ServiceAnnotationPIPNameDualStack[false]: userPIPName,
			consts.ServiceAnnotationAzurePIPTags:            "sgw-e2e=first",
		})

		By("Verifying both services are rejected")
		expectServiceEvent(standardUID, "ServiceGatewayConfigurationRejected")
		expectServiceEvent(taggedUID, "ServiceGatewayConfigurationRejected")

		By("Verifying no load balancer was created and neither Public IP was changed")
		Consistently(func() error {
			for _, uid := range []string{standardUID, taggedUID} {
				if err := serviceDeletedErr(uid); err != nil {
					return err
				}
			}
			for _, name := range []string{standardPIPName, userPIPName} {
				pip, err := getAzurePublicIP(name)
				if err != nil {
					return err
				}
				if len(pip.Tags) != 0 || pip.IPConfiguration != nil {
					return fmt.Errorf("public IP %s was changed: tags %v, used by %+v", name, pip.Tags, pip.IPConfiguration)
				}
			}
			return nil
		}, 45*time.Second, defaultPollInterval).Should(Succeed())

		utils.Logf("✓ Unusable user Public IPs were rejected and left unchanged")
	})

	It("should let two services that select the same pods each register those pods", func() {
		const (
			numPods     = 3
			servicePort = int32(80)
			targetPort  = 8080
			waitTime    = 90 * time.Second
		)
		labels := map[string]string{"app": "shared-backend"}

		By(fmt.Sprintf("Creating %d shared pods", numPods))
		for i := 0; i < numPods; i++ {
			_, err := cs.CoreV1().Pods(ns.Name).Create(context.TODO(), makeNetexecPod(fmt.Sprintf("shared-pod-%d", i), labels, targetPort), metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(utils.WaitPodsToBeReady(cs, ns.Name)).To(Succeed())

		newSharedService := func(name string) string {
			svc := &v1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name},
				Spec: v1.ServiceSpec{
					Type:     v1.ServiceTypeLoadBalancer,
					Selector: labels,
					Ports: []v1.ServicePort{{
						Port:       servicePort,
						TargetPort: intstr.FromInt(targetPort),
						Protocol:   v1.ProtocolTCP,
					}},
				},
			}
			created, err := cs.CoreV1().Services(ns.Name).Create(context.TODO(), svc, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
			return string(created.UID)
		}

		By("Creating two LoadBalancer services that select the same pods")
		uidA := newSharedService("shared-svc-a")
		uidB := newSharedService("shared-svc-b")

		By("Verifying each service independently provisions and registers all shared pods")
		eventuallyServiceReconciled(cs, ns.Name, uidA, numPods, waitTime)
		eventuallyServiceReconciled(cs, ns.Name, uidB, numPods, waitTime)

		utils.Logf("\n✓ Shared-pod services each registered %d pods (UIDs %s, %s)", numPods, uidA, uidB)
	})

	Context("managed NIC source policies", Label("SLB-NIC-NSG"), func() {
		newService := func(name, source string, family v1.IPFamily, targetPort int32) *v1.Service {
			svc := &v1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name},
				Spec: v1.ServiceSpec{
					Type: v1.ServiceTypeLoadBalancer, Selector: map[string]string{"app": "nsg-backend"},
					IPFamilies: []v1.IPFamily{family},
					Ports:      []v1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(targetPort), Protocol: v1.ProtocolTCP}},
				},
			}
			if source != "" {
				svc.Annotations = map[string]string{consts.ServiceAnnotationAllowedIPRanges: source}
			}
			created, err := cs.CoreV1().Services(ns.Name).Create(context.Background(), svc, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
			sourcePolicyUIDs = append(sourcePolicyUIDs, string(created.UID))
			return created
		}

		updateService := func(name string, edit func(*v1.Service)) {
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				service, err := cs.CoreV1().Services(ns.Name).Get(context.Background(), name, metav1.GetOptions{})
				if err != nil {
					return err
				}
				edit(service)
				_, err = cs.CoreV1().Services(ns.Name).Update(context.Background(), service, metav1.UpdateOptions{})
				return err
			})).To(Succeed())
		}

		DescribeTable("should update and remove source policies on each backend NIC",
			func(family v1.IPFamily, initial, changed string) {
				ctx := context.Background()
				nodes, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
				Expect(err).NotTo(HaveOccurred())
				var selected []string
				for _, node := range nodes.Items {
					ready := false
					for _, condition := range node.Status.Conditions {
						ready = ready || condition.Type == v1.NodeReady && condition.Status == v1.ConditionTrue
					}
					for _, address := range node.Status.Addresses {
						ip, err := netip.ParseAddr(address.Address)
						if ready && !node.Spec.Unschedulable && address.Type == v1.NodeInternalIP && err == nil &&
							ip.Is6() == (family == v1.IPv6Protocol) {
							selected = append(selected, node.Name)
							break
						}
					}
				}
				if len(selected) < 2 {
					Skip(fmt.Sprintf("requires two Ready nodes with %s addresses", family))
				}
				selected = selected[:2]
				for i, node := range selected {
					pod := makeNetexecPod(fmt.Sprintf("nsg-pod-%d", i), map[string]string{"app": "nsg-backend"}, 8080)
					pod.Spec.NodeName = node
					_, err := cs.CoreV1().Pods(ns.Name).Create(ctx, pod, metav1.CreateOptions{})
					Expect(err).NotTo(HaveOccurred())
				}
				Expect(utils.WaitPodsToBeReady(cs, ns.Name)).To(Succeed())
				pods, err := cs.CoreV1().Pods(ns.Name).List(ctx, metav1.ListOptions{LabelSelector: "app=nsg-backend"})
				Expect(err).NotTo(HaveOccurred())
				addresses := make(map[string][]string)
				registered := make(map[string]struct{})
				for _, pod := range pods.Items {
					for _, address := range pod.Status.PodIPs {
						ip, err := netip.ParseAddr(address.IP)
						Expect(err).NotTo(HaveOccurred())
						if ip.Is6() == (family == v1.IPv6Protocol) {
							addresses[pod.Spec.NodeName] = append(addresses[pod.Spec.NodeName], ip.String())
							registered[ip.String()] = struct{}{}
						}
					}
				}
				if len(addresses) != len(selected) {
					Skip(fmt.Sprintf("requires %s Pod addresses on both nodes", family))
				}
				service := newService("source-policy", initial, family, 8080)
				uid := string(service.UID)
				By("Verifying source rules and the NIC-side associations before accepting membership")
				var ids map[string]string
				Eventually(func() error {
					found, err := checkNICNSGPolicies(uid, initial, addresses, 8080)
					if err == nil {
						ids = found
					}
					return err
				}, 5*time.Minute, defaultPollInterval).Should(Succeed())
				Eventually(func() error { return registeredAddressesMatchErr(inboundServiceName(uid), registered) },
					5*time.Minute, defaultPollInterval).Should(Succeed())

				By("Changing only the annotation, without endpoint changes")
				updateService(service.Name, func(svc *v1.Service) {
					svc.Annotations[consts.ServiceAnnotationAllowedIPRanges] = changed
				})
				Eventually(func() error {
					_, err := checkNICNSGPolicies(uid, changed, addresses, 8080)
					return err
				}, 5*time.Minute, defaultPollInterval).Should(Succeed())
				Expect(registeredAddressesMatchErr(inboundServiceName(uid), registered)).To(Succeed())

				By("Changing the backend port and retiring the old port's source rules")
				updateService(service.Name, func(svc *v1.Service) {
					svc.Spec.Ports[0].TargetPort = intstr.FromInt32(9090)
				})
				Eventually(func() error {
					rules, err := getLoadBalancerRules(uid)
					if err != nil {
						return err
					}
					if len(rules) != 1 || rules[0].BackendPort != 9090 {
						return fmt.Errorf("LB has not applied the new backend port")
					}
					_, err = checkNICNSGPolicies(uid, changed, addresses, 9090)
					return err
				}, 5*time.Minute, defaultPollInterval).Should(Succeed())

				By("Removing the restriction while keeping the NIC NSGs and backend memberships")
				updateService(service.Name, func(svc *v1.Service) {
					delete(svc.Annotations, consts.ServiceAnnotationAllowedIPRanges)
				})
				Eventually(func() error {
					groups, err := readNICNSGs()
					if err != nil {
						return err
					}
					for node, id := range ids {
						found := false
						for _, group := range groups {
							if strings.EqualFold(group.ID, id) {
								found = true
								if len(nicNSGServiceRules(group, uid)) != 0 || len(group.NICs) != 1 {
									return fmt.Errorf("NSG for node %s has not removed only the restriction", node)
								}
							}
						}
						if !found {
							return fmt.Errorf("NSG for live node %s was deleted", node)
						}
					}
					return registeredAddressesMatchErr(inboundServiceName(uid), registered)
				}, 5*time.Minute, defaultPollInterval).Should(Succeed())
			},
			Entry("IPv4", v1.IPv4Protocol, "20.0.0.0/8", "40.0.0.0/8"),
			Entry("IPv6", v1.IPv6Protocol, "2001:db8::/32", "2001:db9::/32"),
		)

		It("should reject overlapping backend policies and recover when their ports no longer overlap", func() {
			ctx := context.Background()
			_, err := cs.CoreV1().Pods(ns.Name).Create(ctx,
				makeNetexecPod("shared-nsg-pod", map[string]string{"app": "nsg-backend"}, 8080), metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(utils.WaitPodsToBeReady(cs, ns.Name)).To(Succeed())
			unrestricted := newService("unrestricted", "", v1.IPv4Protocol, 8080)
			eventuallyServiceReconciled(cs, ns.Name, string(unrestricted.UID), 1, 5*time.Minute)
			restricted := newService("restricted", "20.0.0.0/8", v1.IPv4Protocol, 8080)
			Eventually(func() (bool, error) {
				events, err := cs.CoreV1().Events(ns.Name).List(ctx, metav1.ListOptions{
					FieldSelector: fmt.Sprintf("involvedObject.uid=%s,reason=%s", restricted.UID, consts.ServiceGatewaySourceRangeConflictReason),
				})
				if err != nil {
					return false, err
				}
				return len(events.Items) > 0, nil
			}, 5*time.Minute, defaultPollInterval).Should(BeTrue())
			Consistently(func() (int, error) {
				return countRegisteredEndpoints(inboundServiceName(string(restricted.UID)))
			}, 20*time.Second, defaultPollInterval).Should(Equal(0))
			eventuallyServiceReconciled(cs, ns.Name, string(unrestricted.UID), 1, time.Minute)

			By("Correcting the overlap without a CCM restart")
			updateService(restricted.Name, func(svc *v1.Service) {
				svc.Spec.Ports[0].TargetPort = intstr.FromInt32(9090)
			})
			eventuallyServiceReconciled(cs, ns.Name, string(restricted.UID), 1, 5*time.Minute)
			pod, err := cs.CoreV1().Pods(ns.Name).Get(ctx, "shared-nsg-pod", metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			want := make(map[string][]string)
			for _, address := range pod.Status.PodIPs {
				ip, err := netip.ParseAddr(address.IP)
				Expect(err).NotTo(HaveOccurred())
				if ip.Is4() {
					want[pod.Spec.NodeName] = append(want[pod.Spec.NodeName], ip.String())
				}
			}
			Expect(want).To(HaveLen(1))
			Eventually(func() error {
				_, err := checkNICNSGPolicies(string(restricted.UID), "20.0.0.0/8", want, 9090)
				return err
			}, 5*time.Minute, defaultPollInterval).Should(Succeed())
			Expect(cs.CoreV1().Services(ns.Name).Delete(ctx, restricted.Name, metav1.DeleteOptions{})).To(Succeed())
			Eventually(func() error { return serviceDeletedErr(string(restricted.UID)) },
				5*time.Minute, defaultPollInterval).Should(Succeed())
			eventuallyServiceReconciled(cs, ns.Name, string(unrestricted.UID), 1, time.Minute)
		})
	})
})

func TestNICNSGPolicyProjection(t *testing.T) {
	allow := nicNSGRule{
		Name: "allow", Description: consts.ServiceGatewayNSGServiceDescriptionPrefix + "svc-lb",
		Direction: "Inbound", Access: "Allow", Protocol: "Tcp", Priority: 100,
		SourceAddressPrefix: "2001:db8::/32", SourcePortRange: "*",
		DestinationAddressPrefixes: []string{"fd00::1", "fd00::2"}, DestinationPortRanges: []string{"8080"},
	}
	deny := allow
	deny.Name, deny.Access, deny.Priority, deny.SourceAddressPrefix = "deny", "Deny", 200, "*"
	for _, tt := range []struct {
		name   string
		change func(*nicNSG)
		valid  bool
	}{
		{name: "both rules", change: func(*nicNSG) {}, valid: true},
		{name: "IPv6 spelling and order", valid: true, change: func(group *nicNSG) {
			for i := range group.Rules {
				group.Rules[i].DestinationAddressPrefixes = []string{"FD00::2", "fd00::1"}
			}
		}},
		{name: "missing deny", change: func(group *nicNSG) { group.Rules = group.Rules[:1] }},
		{name: "legacy raw UID description", change: func(group *nicNSG) {
			for i := range group.Rules {
				group.Rules[i].Description = consts.ServiceGatewayNSGServiceDescriptionPrefix + "svc"
			}
		}},
		{name: "wrong priority", change: func(group *nicNSG) { group.Rules[1].Priority = 99 }},
		{name: "old source", change: func(group *nicNSG) { group.Rules[0].SourceAddressPrefix = "2001:db9::/32" }},
		{name: "old port", change: func(group *nicNSG) { group.Rules[1].DestinationPortRanges = []string{"9090"} }},
		{name: "extra address", change: func(group *nicNSG) { group.Rules[1].DestinationAddressPrefix = "fd00::3" }},
		{name: "wrong protocol", change: func(group *nicNSG) { group.Rules[1].Protocol = "Udp" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			group := nicNSG{ID: "nsg", Rules: []nicNSGRule{allow, deny}}
			tt.change(&group)
			err := nicNSGPolicyErr(group, "svc", "2001:db8::/32", []string{"fd00::1", "fd00::2"}, 8080)
			if (err == nil) != tt.valid {
				t.Fatalf("valid=%t, error=%v", tt.valid, err)
			}
		})
	}
}

func TestNICNSGPolicyProjectionMultipleSources(t *testing.T) {
	allow := nicNSGRule{
		Name: "allow", Description: consts.ServiceGatewayNSGServiceDescriptionPrefix + "svc-lb",
		Direction: "Inbound", Access: "Allow", Protocol: "Tcp", Priority: 500,
		SourceAddressPrefixes: []string{"20.1.2.3/32", "10.1.2.3/32"}, SourcePortRange: "*",
		DestinationAddressPrefix: "10.0.0.1", DestinationPortRange: "8080",
	}
	deny := allow
	deny.Name, deny.Access, deny.Priority = "deny", "Deny", 4095
	deny.SourceAddressPrefixes, deny.SourceAddressPrefix = nil, "*"
	group := nicNSG{ID: "nsg", Rules: []nicNSGRule{allow, deny}}
	g := NewWithT(t)
	g.Expect(nicNSGPolicyErr(group, "svc", "10.1.2.3/32,20.1.2.3/32", []string{"10.0.0.1"}, 8080)).To(Succeed())
	g.Expect(nicNSGPolicyErr(group, "svc", "10.1.2.3/32,30.1.2.3/32", []string{"10.0.0.1"}, 8080)).NotTo(Succeed())
}

func TestNICNSGAssociationReadAPIVersion(t *testing.T) {
	oldSubscription, oldGroup, oldVersion := subscriptionID, resourceGroupName, apiVersion
	subscriptionID, resourceGroupName, apiVersion = "sub", "rg", "2026-01-01"
	t.Cleanup(func() { subscriptionID, resourceGroupName, apiVersion = oldSubscription, oldGroup, oldVersion })
	for _, resource := range []string{
		"/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/nic",
		"/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/pool/virtualMachines/0/networkInterfaces/nic",
	} {
		t.Run(resource, func(t *testing.T) {
			allow := nicNSGRule{
				Name: "allow", Description: consts.ServiceGatewayNSGServiceDescriptionPrefix + "svc-lb",
				Direction: "Inbound", Access: "Allow", Protocol: "Tcp", Priority: 500,
				SourceAddressPrefix: "20.0.0.0/8", SourcePortRange: "*",
				DestinationAddressPrefix: "10.1.0.1", DestinationPortRange: "8080",
			}
			deny := allow
			deny.Name, deny.Access, deny.Priority, deny.SourceAddressPrefix = "deny", "Deny", 4095, "*"
			group := nicNSG{
				ID:    "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkSecurityGroups/sgw-nsg-test",
				State: "Succeeded", Rules: []nicNSGRule{allow, deny},
				Tags: map[string]string{
					consts.ServiceGatewayNSGNodeTag: "node", consts.ServiceGatewayNSGOwnerTag: "owner",
					consts.ServiceGatewayNSGNICTag: "nic",
				},
			}
			group.NICs = append(group.NICs, struct {
				ID string `json:"id"`
			}{ID: resource})
			g := NewWithT(t)
			model, err := json.Marshal([]nicNSG{group})
			g.Expect(err).NotTo(HaveOccurred())
			directory := t.TempDir()
			script := fmt.Sprintf(`#!/bin/sh
case "$*" in
    "network nsg list"*) printf '%%s\n' '%s' ;;
    *"https://management.azure.com%s?api-version=2018-10-01"*) printf '%%s\n' '"%s"' ;;
    *) echo "unsupported NIC read API" >&2; exit 9 ;;
esac
`, model, resource, group.ID)
			// #nosec G306 -- owner-only executable Azure CLI fixture.
			g.Expect(os.WriteFile(filepath.Join(directory, "az"), []byte(script), 0o700)).To(Succeed())
			t.Setenv("PATH", directory+string(os.PathListSeparator)+os.Getenv("PATH"))
			found, err := checkNICNSGPolicies("svc", "20.0.0.0/8", map[string][]string{"node": {"10.1.0.1"}}, 8080)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(found).To(Equal(map[string]string{"node": group.ID}))
		})
	}
}

func expectOnlyLoadBalancerRule(serviceUID, ruleName string) {
	Eventually(func() error {
		output, err := runAz("network", "lb", "show", "--resource-group", resourceGroupName, "--name", inboundServiceName(serviceUID), "--output", "json")
		if err != nil {
			return err
		}
		var lb AzureLoadBalancer
		if err := json.Unmarshal(output, &lb); err != nil {
			return err
		}
		if len(lb.LoadBalancingRules) != 1 || lb.LoadBalancingRules[0].Name != ruleName {
			return fmt.Errorf("load balancer rules %+v, want only %s", lb.LoadBalancingRules, ruleName)
		}
		return nil
	}, 4*time.Minute, 10*time.Second).Should(Succeed())
}
