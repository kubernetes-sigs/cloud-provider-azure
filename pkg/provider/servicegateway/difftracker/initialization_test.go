/*
Copyright 2026 The Kubernetes Authors.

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

package difftracker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v12"
	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"
	v1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	"k8s.io/component-base/metrics/testutil"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/loadbalancerclient/mock_loadbalancerclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/mock_azclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/natgatewayclient/mock_natgatewayclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/publicipaddressclient/mock_publicipaddressclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/securitygroupclient/mock_securitygroupclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/servicegatewayclient/mock_servicegatewayclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/consts"
	utilsets "sigs.k8s.io/cloud-provider-azure/pkg/util/sets"
)

func TestNewIgnoreCaseSetFromSlice_Duplicates(t *testing.T) {
	items := []string{"service1", "SERVICE1", "service1", "service2"}
	set := newIgnoreCaseSetFromSlice(items)

	// Should deduplicate case-insensitively
	assert.Equal(t, 2, set.Len())
	assert.True(t, set.Has("service1"))
	assert.True(t, set.Has("service2"))
}

func TestExtractInboundConfigFromService_MixedTargetPorts(t *testing.T) {
	service := createTestService("mixed-service", []servicePort{
		{name: "http", port: 80, targetPort: intstr.FromInt(8080), protocol: "TCP"},
		{name: "https", port: 443, targetPort: intstr.IntOrString{}, protocol: "TCP"},       // Unset
		{name: "dns", port: 53, targetPort: intstr.FromString("dns-port"), protocol: "UDP"}, // Named
	})

	config := ExtractInboundConfigFromService(service)

	assert.NotNil(t, config)
	assert.Len(t, config.FrontendPorts, 3)
	assert.Len(t, config.BackendPorts, 3)

	// HTTP: should use TargetPort
	assert.Equal(t, int32(80), config.FrontendPorts[0].Port)
	assert.Equal(t, int32(8080), config.BackendPorts[0].Port)

	// HTTPS: should fall back to Port
	assert.Equal(t, int32(443), config.FrontendPorts[1].Port)
	assert.Equal(t, int32(443), config.BackendPorts[1].Port)

	// DNS: named port should fall back to Port
	assert.Equal(t, int32(53), config.FrontendPorts[2].Port)
	assert.Equal(t, int32(53), config.BackendPorts[2].Port)
	assert.Equal(t, "UDP", config.FrontendPorts[2].Protocol)
}

func TestBuildInboundServiceResources_MismatchedPortCounts(t *testing.T) {
	// Frontend has more ports than backend (edge case)
	config := &InboundConfig{
		FrontendPorts: []PortMapping{
			{Port: 80, Protocol: "TCP"},
			{Port: 443, Protocol: "TCP"},
			{Port: 8080, Protocol: "TCP"},
		},
		BackendPorts: []PortMapping{
			{Port: 8000, Protocol: "TCP"},
			{Port: 8443, Protocol: "TCP"},
		},
	}

	dtConfig := Config{
		SubscriptionID:             "test-sub",
		ResourceGroup:              "test-rg",
		Location:                   "eastus",
		ServiceGatewayResourceName: "test-sgw",
	}

	_, lb, _, err := buildInboundServiceResources("test-service", config, dtConfig)
	assert.NoError(t, err)

	// Should create 3 rules
	assert.Len(t, lb.Properties.LoadBalancingRules, 3)

	// First two should use backend ports
	assert.Equal(t, int32(80), *lb.Properties.LoadBalancingRules[0].Properties.FrontendPort)
	assert.Equal(t, int32(8000), *lb.Properties.LoadBalancingRules[0].Properties.BackendPort)

	assert.Equal(t, int32(443), *lb.Properties.LoadBalancingRules[1].Properties.FrontendPort)
	assert.Equal(t, int32(8443), *lb.Properties.LoadBalancingRules[1].Properties.BackendPort)

	// Third should fall back to frontend port
	assert.Equal(t, int32(8080), *lb.Properties.LoadBalancingRules[2].Properties.FrontendPort)
	assert.Equal(t, int32(8080), *lb.Properties.LoadBalancingRules[2].Properties.BackendPort)
}

func TestBuildInboundServiceResources_EmptyConfig(t *testing.T) {
	config := &InboundConfig{
		FrontendPorts: []PortMapping{},
		BackendPorts:  []PortMapping{},
	}

	dtConfig := Config{
		SubscriptionID:             "test-sub",
		ResourceGroup:              "test-rg",
		Location:                   "eastus",
		ServiceGatewayResourceName: "test-sgw",
	}

	_, lb, _, err := buildInboundServiceResources("test-service", config, dtConfig)
	assert.NoError(t, err)

	// Should create LB with no rules (empty config is valid)
	assert.Empty(t, lb.Properties.LoadBalancingRules)
	assert.Len(t, lb.Properties.BackendAddressPools, 1)
}

func TestBuildInboundServiceResources_LongServiceName(t *testing.T) {
	// Test with a very long ServiceGateway service name.
	longServiceName := "very-long-service-uid-that-exceeds-normal-length-abcdef123456789012345678901234567890"

	config := &InboundConfig{
		FrontendPorts: []PortMapping{{Port: 80, Protocol: "TCP"}},
		BackendPorts:  []PortMapping{{Port: 8080, Protocol: "TCP"}},
	}

	dtConfig := Config{
		SubscriptionID:             "test-sub",
		ResourceGroup:              "test-rg",
		Location:                   "eastus",
		ServiceGatewayResourceName: "test-sgw",
	}

	pip, lb, _, err := buildInboundServiceResources(longServiceName, config, dtConfig)
	assert.NoError(t, err)

	// Should handle long UIDs without truncation
	assert.Equal(t, longServiceName, *lb.Name)
	assert.Equal(t, longServiceName+"-pip", *pip.Name)
	assert.Equal(t, longServiceName, *lb.Properties.BackendAddressPools[0].Name)
}

func TestBuildOutboundServiceResources_NilConfig(t *testing.T) {
	// OutboundConfig is currently not used but test nil handling
	dtConfig := Config{
		SubscriptionID:             "test-sub",
		ResourceGroup:              "test-rg",
		Location:                   "westus",
		ServiceGatewayResourceName: "test-sgw",
	}

	pips, natGw, servicesDTO := buildOutboundServiceResources("egress-123", nil, dtConfig)
	pip := pips[0]

	// Should create resources even with nil config
	assert.NotNil(t, pip)
	assert.NotNil(t, natGw)
	assert.NotNil(t, servicesDTO)
	assert.Equal(t, "egress-123-pip", *pip.Name)
	assert.Equal(t, "egress-123", *natGw.Name)
}

func TestBuildInboundServiceResources_MultipleConfigs(t *testing.T) {
	// Test that multiple invocations produce independent resources
	config1 := &InboundConfig{
		FrontendPorts: []PortMapping{{Port: 80, Protocol: "TCP"}},
		BackendPorts:  []PortMapping{{Port: 8080, Protocol: "TCP"}},
	}

	config2 := &InboundConfig{
		FrontendPorts: []PortMapping{{Port: 443, Protocol: "TCP"}},
		BackendPorts:  []PortMapping{{Port: 8443, Protocol: "TCP"}},
	}

	dtConfig := Config{
		SubscriptionID:             "test-sub",
		ResourceGroup:              "test-rg",
		Location:                   "eastus",
		ServiceGatewayResourceName: "test-sgw",
	}

	pip1, lb1, _, err := buildInboundServiceResources("service-1", config1, dtConfig)
	assert.NoError(t, err)
	pip2, lb2, _, err := buildInboundServiceResources("service-2", config2, dtConfig)
	assert.NoError(t, err)

	// Should produce different resources
	assert.NotEqual(t, *pip1.Name, *pip2.Name)
	assert.NotEqual(t, *lb1.Name, *lb2.Name)

	// Each should have correct config
	assert.Equal(t, int32(80), *lb1.Properties.LoadBalancingRules[0].Properties.FrontendPort)
	assert.Equal(t, int32(443), *lb2.Properties.LoadBalancingRules[0].Properties.FrontendPort)
}

// TestNewIgnoreCaseSetFromSlice_IsOrderIndependent pins that membership does not depend on the
// order of the input slice. The previous name claimed the constructor "preserves order", which it
// neither does nor is asserted here - the set is backed by a map and has no defined iteration order.
func TestNewIgnoreCaseSetFromSlice_IsOrderIndependent(t *testing.T) {
	// Order must not matter for set membership.
	items1 := []string{"a", "b", "c"}
	items2 := []string{"c", "b", "a"}

	set1 := newIgnoreCaseSetFromSlice(items1)
	set2 := newIgnoreCaseSetFromSlice(items2)

	// Both should contain same elements
	assert.Equal(t, set1.Len(), set2.Len())
	for _, item := range items1 {
		assert.True(t, set1.Has(item))
		assert.True(t, set2.Has(item))
	}
}

// Helper types and functions for tests

type servicePort struct {
	name       string
	port       int32
	targetPort intstr.IntOrString
	protocol   string
}

func createTestService(name string, ports []servicePort) *v1.Service {
	v1Ports := make([]v1.ServicePort, len(ports))
	for i, p := range ports {
		protocol := v1.ProtocolTCP
		if p.protocol == "UDP" {
			protocol = v1.ProtocolUDP
		}
		v1Ports[i] = v1.ServicePort{
			Name:       p.name,
			Port:       p.port,
			TargetPort: p.targetPort,
			Protocol:   protocol,
		}
	}

	return &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
		},
		Spec: v1.ServiceSpec{
			Ports: v1Ports,
		},
	}
}

// newK8sStateForSeeders returns an empty K8sState suitable for the processK8s* seeders.
func newK8sStateForSeeders(trackedServices ...string) K8sState {
	services := utilsets.NewString()
	for _, uid := range trackedServices {
		services.Insert(inboundServiceName(uid))
	}
	return K8sState{
		Services: services,
		Egresses: utilsets.NewString(),
		Nodes:    make(map[string]Node),
	}
}

// newServiceOwnedEndpointSlice builds an EndpointSlice owned by the given Service UID;
// newServiceOwnedEndpointSlice records the Kubernetes Service UID in its owner reference.
func newServiceOwnedEndpointSlice(name, namespace, svcUID string, addrType discoveryv1.AddressType, endpoints []discoveryv1.Endpoint) *discoveryv1.EndpointSlice {
	return &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			OwnerReferences: []metav1.OwnerReference{
				{Kind: "Service", Name: name, UID: types.UID(svcUID)},
			},
		},
		AddressType: addrType,
		Endpoints:   endpoints,
	}
}

// newEgressPod builds an egress-labeled pod for the processK8sEgresses seeder. hostIP is the
// node's IP that the runtime egress path uses as the location key (pod.Status.HostIP).
func newEgressPod(name, namespace, egressVal, nodeName, podIP, hostIP string, phase v1.PodPhase) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{consts.PodLabelServiceEgressGateway: egressVal},
		},
		Spec:   v1.PodSpec{NodeName: nodeName},
		Status: v1.PodStatus{Phase: phase, PodIP: podIP, HostIP: hostIP},
	}
}

// podIPTracked reports whether any node in K8s state tracks a pod at the given IP.
func podIPTracked(k8s *K8sState, podIP string) bool {
	for _, node := range k8s.Nodes {
		if _, ok := node.Pods[podIP]; ok {
			return true
		}
	}
	return false
}

// TestProcessK8sEndpoints_SkipsNotReadyEndpoints verifies the cold-start seeder excludes
// EndpointSlice endpoints whose Conditions.Ready==false (a nil Ready is treated as ready),
// matching the runtime informer filter in azure_local_services.go. Without this, a CCM restart
// would import not-ready pod IPs as LoadBalancer backends that the runtime diff can never remove.
func TestProcessK8sEndpoints_SkipsNotReadyEndpoints(t *testing.T) {
	const (
		svcUID     = "svc-unready"
		nodeName   = "node-1"
		nodeIP     = "10.0.0.5"
		readyIP    = "10.244.0.10"
		notReadyIP = "10.244.0.11"
	)

	k8s := newK8sStateForSeeders(svcUID)
	nodeNameToIPMap := map[string][]string{nodeName: {nodeIP}}

	eps := newServiceOwnedEndpointSlice("eps-1", "default", svcUID, discoveryv1.AddressTypeIPv4, []discoveryv1.Endpoint{
		{
			Addresses:  []string{readyIP},
			NodeName:   ptr.To(nodeName),
			Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)},
		},
		{
			Addresses:  []string{notReadyIP},
			NodeName:   ptr.To(nodeName),
			Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(false)},
		},
	})
	kube := fake.NewSimpleClientset(eps)

	_, err := processK8sEndpoints(context.Background(), kube, &k8s, nodeNameToIPMap)
	assert.NoError(t, err)

	assert.True(t, podIPTracked(&k8s, readyIP),
		"a ready endpoint must be imported into K8s state at init")
	assert.False(t, podIPTracked(&k8s, notReadyIP),
		"an endpoint with Conditions.Ready==false must not be imported into K8s state at init")
}

func TestInitOutboundRefCount_AllowsSameRawServiceUIDAndEgressLabel(t *testing.T) {
	const (
		collideID = "collide-id"
		nodeName  = "node-1"
		nodeIP    = "10.0.0.21"
		podIP     = "10.244.3.3"
	)

	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "svc-collide",
			Namespace: "default",
			UID:       types.UID(collideID),
		},
		Spec: v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
	}
	pod := newEgressPod("pod-collide", "default", collideID, nodeName, podIP, nodeIP, v1.PodRunning)
	control := newEgressPod("pod-control", "default", "ordinary-egress", nodeName, "10.244.3.4", nodeIP, v1.PodRunning)
	kube := fake.NewSimpleClientset(svc, pod, control)

	k8s := newK8sStateForSeeders()

	// The same raw identity must seed separate inbound and outbound state.
	_, _, err := processK8sServices(context.Background(), kube, &k8s)
	assert.NoError(t, err)
	_, err = processK8sEgresses(context.Background(), kube, &k8s)
	assert.NoError(t, err)
	member := k8s.Nodes[nodeIP].Pods[podIP]
	member.InboundIdentities = utilsets.NewString(inboundServiceName(collideID))
	k8s.Nodes[nodeIP].Pods[podIP] = member

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	nrp := NRPState{
		LoadBalancers: utilsets.NewString(),
		NATGateways:   utilsets.NewString(),
		Locations:     map[string]NRPLocation{},
	}
	cfg := Config{
		SubscriptionID:             "sub",
		ResourceGroup:              "rg",
		Location:                   "loc",
		ServiceGatewayResourceName: "sgw",
		VNetName:                   "vnet",
	}
	factory := mock_azclient.NewMockClientFactory(ctrl)
	dt, err := New(logr.Discard(), k8s, nrp, cfg, factory, factory, &nsgTestCloud{}, kube)
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	count, ok := dt.outboundIdentityPodRefCount.Load(outboundServiceName(collideID))
	assert.True(t, ok)
	assert.Equal(t, 1, count)
	assert.True(t, dt.K8sResources.Egresses.Has(outboundServiceName(collideID)))
	member = dt.K8sResources.Nodes[nodeIP].Pods[podIP]
	assert.Equal(t, outboundServiceName(collideID), member.PublicOutboundIdentity)
	assert.Equal(t, "default/pod-collide", member.OutboundPodKey)
	assert.True(t, member.InboundIdentities.Has(inboundServiceName(collideID)), "inbound membership must survive")
	v, ok := dt.outboundIdentityPodRefCount.Load(outboundServiceName("ordinary-egress"))
	assert.True(t, ok)
	assert.Equal(t, 1, v, "ordinary egress pods still seed their ref-count")
	res := dt.DeletePod(outboundServiceName(collideID), nodeIP, []string{podIP}, "default", "pod-collide", "")
	assert.True(t, res.IsLastPod)
	assert.True(t, podIPTracked(&dt.K8sResources, podIP), "an egress delete must leave inbound membership intact")
	assert.True(t, dt.K8sResources.Services.Has(inboundServiceName(collideID)))
	assert.Contains(t, dt.pendingServiceDeletions, outboundServiceName(collideID))
}

func TestInitPreservesRegisteredOutboundOwner(t *testing.T) {
	const uid, other, hostIP, podIP = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "other-inbound", "10.0.0.1", "10.244.0.5"
	inboundName, outboundName, otherName := inboundServiceName(uid), outboundServiceName(uid), inboundServiceName(other)
	k8s := newK8sStateForSeeders()
	k8s.Services.Insert(inboundName, otherName)
	k8s.Egresses.Insert(outboundName)
	k8s.Nodes[hostIP] = Node{Pods: map[string]Pod{
		podIP: {
			InboundIdentities: utilsets.NewString(inboundName, otherName), PublicOutboundIdentity: outboundName,
			OutboundPodKey: "ns/egress", OutboundPodUID: "pod-uid",
		},
		"10.244.0.9": {InboundIdentities: utilsets.NewString(inboundName)},
	}}
	nrp := NRPState{
		LoadBalancers: utilsets.NewString(otherName), NATGateways: utilsets.NewString(outboundName),
		Locations:             map[string]NRPLocation{},
		OutboundNATGatewayIDs: map[string]string{outboundName: byoNATGatewayARMID(uid)},
	}
	ctrl := gomock.NewController(t)
	factory := mock_azclient.NewMockClientFactory(ctrl)
	dt, err := New(logr.Discard(), k8s, nrp, testConfig(), factory, factory, &nsgTestCloud{}, fake.NewSimpleClientset())
	if !assert.NoError(t, err) {
		return
	}
	assert.True(t, dt.K8sResources.Services.Has(inboundName), "inbound desired state is independent of outbound registration")
	assert.True(t, dt.K8sResources.Services.Has(otherName))
	assert.True(t, dt.K8sResources.Egresses.Has(outboundName))
	member := dt.K8sResources.Nodes[hostIP].Pods[podIP]
	assert.Equal(t, outboundName, member.PublicOutboundIdentity)
	assert.Equal(t, "pod-uid", member.OutboundPodUID)
	assert.True(t, member.InboundIdentities.Has(inboundName))
	assert.True(t, member.InboundIdentities.Has(otherName))
	assert.Contains(t, dt.K8sResources.Nodes[hostIP].Pods, "10.244.0.9")
	count, ok := dt.outboundIdentityPodRefCount.Load(outboundName)
	assert.True(t, ok)
	assert.Equal(t, 1, count)
	assert.Equal(t, byoNATGatewayARMID(uid), dt.byoNATGatewayID(outboundName))
	assert.True(t, dt.GetSyncLoadBalancerServices().Additions.Has(inboundName))
	assert.Zero(t, dt.GetSyncNRPNATGateways().Removals.Len())
}

// TestRecoverStuckFinalizers_KeepsFinalizerWhenAzureResourceExists verifies that a service whose
// PIP/LB was created in Azure but never registered with ServiceGateway (a crash between LB-create and
// SGW-register) keeps its cleanup finalizer during recovery. NRPResources does not list it, but the
// Azure LB enumeration does, so the finalizer is preserved as the anchor and the orphan cleanup
// deletes the resource and removes the finalizer in the correct order.
func TestRecoverStuckFinalizers_KeepsFinalizerWhenAzureResourceExists(t *testing.T) {
	uid := "uid-crashwindow"
	delTime := metav1.Now()
	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: "svc-crash", Namespace: "default", UID: types.UID(uid),
			DeletionTimestamp: &delTime,
			Finalizers:        []string{ServiceGatewayServiceCleanupFinalizer},
		},
		Spec: v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
	}
	kube := fake.NewSimpleClientset(svc)
	dt := newTestDiffTracker()
	dt.kubeClient = kube
	// NRPResources does NOT have the UID (registration never completed) - the crash window.
	services := &v1.ServiceList{Items: []v1.Service{*svc}}

	// A real Azure LB exists for the UID even though it is absent from NRPResources.
	recoverStuckFinalizers(context.Background(), dt, services, nil, nil, utilsets.NewString(inboundServiceName(uid)), nil)

	got, err := kube.CoreV1().Services("default").Get(context.Background(), "svc-crash", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.True(t, hasServiceGatewayFinalizer(got),
		"finalizer must be kept while a real Azure resource exists so cleanup can remove it after deleting the resource")
}

// TestRecoverStuckFinalizers_KeepsFinalizerWhenOnlyPIPExists covers the PIP-only crash window: the
// Public IP was created but the LB was not, so the UID is absent from both NRPResources and the LB
// enumeration, yet the {uid}-pip Public IP exists in Azure. The finalizer must still be preserved.
func TestRecoverStuckFinalizers_KeepsFinalizerWhenOnlyPIPExists(t *testing.T) {
	uid := "uid-pip-only"
	delTime := metav1.Now()
	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: "svc-pip", Namespace: "default", UID: types.UID(uid),
			DeletionTimestamp: &delTime,
			Finalizers:        []string{ServiceGatewayServiceCleanupFinalizer},
		},
		Spec: v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
	}
	kube := fake.NewSimpleClientset(svc)
	dt := newTestDiffTracker()
	dt.kubeClient = kube
	services := &v1.ServiceList{Items: []v1.Service{*svc}}

	// The PIP exists in Azure but its static address has not been allocated yet (nil IPAddress) - the
	// crash-after-PIP-create window. Existence must still be recognized (by name, via
	// pipNamesInAzureFromList) so the Service finalizer is preserved for orphan cleanup.
	azurePIPs := []*armnetwork.PublicIPAddress{{Name: ptr.To(PublicIPName(inboundServiceName(uid)))}}
	recoverStuckFinalizers(context.Background(), dt, services, nil, nil, utilsets.NewString(), pipNamesInAzureFromList(azurePIPs))

	got, err := kube.CoreV1().Services("default").Get(context.Background(), "svc-pip", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.True(t, hasServiceGatewayFinalizer(got),
		"finalizer must be kept while a real Azure Public IP exists for the service")
}

// TestPIPNamesInAzureFromList_IncludesAddressLessPIP verifies the PIP existence oracle counts a PIP
// whose static address has not been allocated yet (nil IPAddress, or nil Properties). Ignoring it
// would leak an address-less PIP and prematurely strip its
// Service finalizer (the crash-after-PIP-create window).
func TestPIPNamesInAzureFromList_IncludesAddressLessPIP(t *testing.T) {
	pips := []*armnetwork.PublicIPAddress{
		{Name: ptr.To("alloc-pip"), Properties: &armnetwork.PublicIPAddressPropertiesFormat{IPAddress: ptr.To("1.2.3.4")}},
		{Name: ptr.To("pending-pip"), Properties: &armnetwork.PublicIPAddressPropertiesFormat{}}, // address not allocated yet
		{Name: ptr.To("nilprops-pip")},                              // no Properties at all
		{Properties: &armnetwork.PublicIPAddressPropertiesFormat{}}, // no Name -> skipped
	}

	names := pipNamesInAzureFromList(pips)

	assert.True(t, names.Has("alloc-pip"), "an allocated PIP must be counted as existing")
	assert.True(t, names.Has("pending-pip"), "an address-less PIP must be counted as existing")
	assert.True(t, names.Has("nilprops-pip"), "a PIP with nil Properties must be counted as existing")
	assert.Equal(t, 3, names.Len(), "a nameless PIP must be skipped")
}

// TestRecoverStuckFinalizers_RemovesFinalizerWhenNoAzureResource verifies the complementary case: a
// stuck finalizer with no Azure resource anywhere (not in ServiceGateway, not in the Azure LB/NAT/PIP
// enumeration) is removed directly, since there is nothing to clean up.
func TestRecoverStuckFinalizers_RemovesFinalizerWhenNoAzureResource(t *testing.T) {
	uid := "uid-noresource"
	delTime := metav1.Now()
	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: "svc-clean", Namespace: "default", UID: types.UID(uid),
			DeletionTimestamp: &delTime,
			Finalizers:        []string{ServiceGatewayServiceCleanupFinalizer},
		},
		Spec: v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
	}
	named := svc.DeepCopy()
	named.Name, named.UID = "named", "uid-named"
	named.Annotations = map[string]string{consts.ServiceAnnotationPIPNameDualStack[false]: "customer-ip"}
	kube := fake.NewSimpleClientset(svc, named)
	dt := newTestDiffTracker()
	dt.kubeClient = kube
	services := &v1.ServiceList{Items: []v1.Service{*svc, *named}}

	retries := recoverStuckFinalizers(context.Background(), dt, services, nil, nil, utilsets.NewString(), utilsets.NewString("customer-ip"))
	assert.Empty(t, retries)
	assert.Empty(t, dt.pendingServiceOps)

	for _, service := range services.Items {
		got, err := kube.CoreV1().Services(service.Namespace).Get(context.Background(), service.Name, metav1.GetOptions{})
		if assert.NoError(t, err) {
			assert.False(t, hasServiceGatewayFinalizer(got), "a named reference alone does not require Azure cleanup")
		}
	}
}

// TestRecoverStuckFinalizers_SeedsAllDualStackAddresses verifies that a Terminating dual-stack egress
// pod recovered at cold start is seeded with EVERY IP family, so its drain-gated finalizer is held
// until both families leave NRP (a single-address seed would release the finalizer while the secondary
// family is still mapped).
func TestRecoverStuckFinalizers_SeedsAllDualStackAddresses(t *testing.T) {
	delTime := metav1.Now()
	const v4, v6, hostIP = "10.244.9.1", "fd00::9", "10.0.0.60"
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "ds-terminating",
			Namespace:         "default",
			UID:               types.UID("uid-ds-term"),
			DeletionTimestamp: &delTime,
			Finalizers:        []string{ServiceGatewayPodCleanupFinalizer},
			Labels:            map[string]string{consts.PodLabelServiceEgressGateway: "corp-egress"},
		},
		Status: v1.PodStatus{HostIP: hostIP, PodIP: v4, PodIPs: []v1.PodIP{{IP: v4}, {IP: v6}}},
	}
	kube := fake.NewSimpleClientset(pod)
	dt := newTestDiffTracker()
	dt.kubeClient = kube

	egressPods := &v1.PodList{Items: []v1.Pod{*pod}}
	recoverStuckFinalizers(context.Background(), dt, nil, egressPods, nil, utilsets.NewString(), nil)

	entry := dt.pendingPodDeletions["default/ds-terminating"]
	if assert.NotNil(t, entry, "a Terminating dual-stack egress pod must be seeded for drain-gated finalizer removal") {
		assert.ElementsMatch(t, []string{v4, v6}, entry.Addresses,
			"recovery must seed every IP family so the finalizer waits for both to drain")
		assert.Equal(t, outboundServiceName("corp-egress"), entry.ServiceName)
	}
}

func TestRecoverStuckFinalizers_NoIPPodUsesServiceDrainVerification(t *testing.T) {
	delTime := metav1.Now()
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "no-ip-terminating",
			Namespace:         "default",
			UID:               types.UID("uid-no-ip"),
			DeletionTimestamp: &delTime,
			Finalizers:        []string{ServiceGatewayPodCleanupFinalizer},
			Labels:            map[string]string{consts.PodLabelServiceEgressGateway: "corp-egress"},
		},
		Status: v1.PodStatus{Phase: v1.PodFailed},
	}
	kube := fake.NewSimpleClientset(pod)
	dt := newTestDiffTracker()
	dt.kubeClient = kube
	dt.NRPResources.Locations["10.0.0.1"] = NRPLocation{
		Addresses: map[string]NRPAddress{
			"10.244.9.1": {Services: utilsets.NewString("corp-egress")},
		},
	}

	egressPods := &v1.PodList{Items: []v1.Pod{*pod}}
	recoverStuckFinalizers(context.Background(), dt, nil, egressPods, nil, utilsets.NewString(), nil)

	got, err := kube.CoreV1().Pods("default").Get(context.Background(), "no-ip-terminating", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Contains(t, got.Finalizers, ServiceGatewayPodCleanupFinalizer,
		"restart recovery must not release a no-IP pod while NRP still has an unbacked service address")
	entry := dt.pendingPodDeletions["default/no-ip-terminating"]
	if assert.NotNil(t, entry) {
		assert.True(t, entry.VerifyServiceDrain)
		assert.Empty(t, entry.Addresses)
		assert.Equal(t, outboundServiceName("corp-egress"), entry.ServiceName)
	}
}

func TestInitializeFromCluster_CompletesAfterAllAdditionsAreRejected(t *testing.T) {
	const uid = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	for _, scenario := range []string{"reserved egress", "rejected inbound only", "empty control"} {
		t.Run(scenario, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			m := newOutboundMocks(ctrl)
			nsg := mock_securitygroupclient.NewMockInterface(ctrl)
			m.factory.EXPECT().GetSecurityGroupClient().Return(nsg).AnyTimes()
			nsg.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()
			lb := mock_loadbalancerclient.NewMockInterface(ctrl)
			m.factory.EXPECT().GetLoadBalancerClient().Return(lb).AnyTimes()
			m.sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return([]*armnetwork.ServiceGatewayService{{
				Name: ptr.To(DefaultOutboundNATGatewayName),
				Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{
					ServiceType: ptr.To(armnetwork.ServiceTypeOutbound), IsDefault: ptr.To(true),
				},
			}}, nil).AnyTimes()
			m.sgw.EXPECT().GetAddressLocations(gomock.Any(), "rg", "sgw").Return(nil, nil).AnyTimes()
			lb.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()
			m.nat.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()
			m.pip.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()
			var objects []runtime.Object
			if scenario != "empty control" {
				service := newInboundService(uid)
				service.Annotations = map[string]string{consts.ServiceAnnotationLoadBalancerInternal: consts.TrueAnnotationValue}
				objects = append(objects, service)
			}
			if scenario == "reserved egress" {
				pod := newEgressPod("reserved", "default", "default", "node", "10.244.0.5", "10.0.0.1", v1.PodRunning)
				pod.Annotations = map[string]string{consts.PodAnnotationServiceEgressGatewayResourceGroup: "byo-rg"}
				node := &v1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: "node"},
					Status:     v1.NodeStatus{Addresses: []v1.NodeAddress{{Type: v1.NodeInternalIP, Address: "10.0.0.1"}}},
				}
				objects = append(objects, pod, node)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			dt, err := InitializeFromCluster(ctx, testConfig(), m.factory, m.factory, &nsgTestCloud{}, fake.NewSimpleClientset(objects...))
			if dt != nil {
				defer cleanupOnError(dt)
			}
			if !assert.NoError(t, err, "no undispatched addition may leave initialization waiting without work") {
				return
			}
			assert.True(t, dt.InitialSyncDone)
			assert.Empty(t, dt.pendingServiceOps)
			assert.False(t, dt.K8sResources.Egresses.Has(outboundServiceName("default")))
			assert.Equal(t, scenario != "empty control", dt.K8sResources.Services.Has(inboundServiceName(uid)))
		})
	}
}

func TestInitializeFromCluster_SeparatesInboundAndOutboundPodFinalizers(t *testing.T) {
	const identity = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	inboundName, outboundName := inboundServiceName(identity), outboundServiceName(identity)
	for _, tc := range []struct {
		name, egress                  string
		keepIP, backend, retryRemoval bool
		outboundOwner                 bool
	}{
		{name: "same raw identity without IPs", egress: identity, backend: true},
		{name: "retained IP", egress: identity, keepIP: true, backend: true},
		{name: "distinct identity", egress: "other-egress", backend: true},
		{name: "no inbound backend", egress: identity},
		{name: "finalizer removal retry", egress: identity, backend: true, retryRemoval: true},
		{name: "registered inbound and outbound both survive", egress: identity, backend: true, outboundOwner: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			m := newOutboundMocks(ctrl)
			nsg := mock_securitygroupclient.NewMockInterface(ctrl)
			m.factory.EXPECT().GetSecurityGroupClient().Return(nsg).AnyTimes()
			nsg.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()
			lb := mock_loadbalancerclient.NewMockInterface(ctrl)
			m.factory.EXPECT().GetLoadBalancerClient().Return(lb).AnyTimes()
			registered := &armnetwork.ServiceGatewayService{
				Name:       ptr.To(inboundName),
				Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{ServiceType: ptr.To(armnetwork.ServiceTypeInbound)},
			}
			loadBalancers := []*armnetwork.LoadBalancer{{Name: ptr.To(inboundName)}}
			registeredServices := []*armnetwork.ServiceGatewayService{registered}
			serviceNames := []*string{ptr.To(inboundName)}
			if tc.outboundOwner {
				registeredServices = append(registeredServices, &armnetwork.ServiceGatewayService{
					Name: ptr.To(outboundName),
					Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{
						ServiceType:        ptr.To(armnetwork.ServiceTypeOutbound),
						PublicNatGatewayID: ptr.To(byoNATGatewayARMID(identity)),
					},
				})
				serviceNames = append(serviceNames, ptr.To(outboundName))
			}
			m.sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return(registeredServices, nil).AnyTimes()
			var locations []*armnetwork.ServiceGatewayAddressLocationResponse
			if tc.backend {
				locations = []*armnetwork.ServiceGatewayAddressLocationResponse{{
					AddressLocation: ptr.To("10.0.0.1"),
					Addresses:       []*armnetwork.ServiceGatewayAddress{{Address: ptr.To("10.244.0.10"), Services: serviceNames}},
				}}
			}
			m.sgw.EXPECT().GetAddressLocations(gomock.Any(), "rg", "sgw").Return(locations, nil).AnyTimes()
			lb.EXPECT().List(gomock.Any(), "rg").Return(loadBalancers, nil).AnyTimes()
			m.nat.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()
			m.pip.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()
			service := &v1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "inbound", Namespace: "ns", UID: types.UID(identity)},
				Spec:       v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer, Ports: []v1.ServicePort{{Port: 80, Protocol: v1.ProtocolTCP}}},
			}
			node := &v1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "node"},
				Status:     v1.NodeStatus{Addresses: []v1.NodeAddress{{Type: v1.NodeInternalIP, Address: "10.0.0.1"}}},
			}
			slice := &discoveryv1.EndpointSlice{
				ObjectMeta: metav1.ObjectMeta{
					Name: "inbound-backends", Namespace: "ns",
					Labels:          map[string]string{discoveryv1.LabelServiceName: service.Name},
					OwnerReferences: []metav1.OwnerReference{{Kind: "Service", Name: service.Name, UID: service.UID}},
				},
				AddressType: discoveryv1.AddressTypeIPv4,
			}
			if tc.backend {
				slice.Endpoints = []discoveryv1.Endpoint{{
					NodeName: ptr.To(node.Name), Addresses: []string{"10.244.0.10"},
					Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)},
				}}
			}
			pod := newTestPod("ns", "colliding", tc.egress, "", "", v1.PodFailed, ptr.To(metav1.Now()))
			pod.UID, pod.Spec.NodeName = "pod-uid", node.Name
			pod.Finalizers = []string{ServiceGatewayPodCleanupFinalizer}
			if tc.keepIP {
				pod.Status.HostIP, pod.Status.PodIP = "10.0.0.1", "10.244.0.5"
			}
			kube := fake.NewSimpleClientset(service, node, slice, pod)
			if tc.outboundOwner {
				active := newTestPod("ns", "active", identity, "10.0.0.1", "10.244.0.10", v1.PodRunning, nil)
				active.Spec.NodeName = node.Name
				active.UID = "active-uid"
				_, err := kube.CoreV1().Pods("ns").Create(context.Background(), active, metav1.CreateOptions{})
				if !assert.NoError(t, err) {
					return
				}
			}
			var updates atomic.Int32
			kube.PrependReactor("update", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				if updates.Add(1) == 1 && tc.retryRemoval {
					return true, nil, apierrors.NewServiceUnavailable("retry finalizer removal")
				}
				return false, nil, nil
			})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			dt, err := InitializeFromCluster(ctx, testConfig(), m.factory, m.factory, &nsgTestCloud{}, kube)
			if dt != nil {
				defer cleanupOnError(dt)
			}
			if !assert.NoError(t, err) {
				return
			}
			current, err := kube.CoreV1().Pods("ns").Get(ctx, pod.Name, metav1.GetOptions{})
			if !assert.NoError(t, err) {
				return
			}
			assert.False(t, hasPodFinalizer(current))
			assert.True(t, dt.NRPResources.LoadBalancers.Has(inboundName))
			assert.Empty(t, dt.pendingPodDeletions)
			if tc.backend {
				member := dt.K8sResources.Nodes["10.0.0.1"].Pods["10.244.0.10"]
				assert.True(t, member.InboundIdentities.Has(inboundName))
				assert.True(t, dt.NRPResources.Locations["10.0.0.1"].Addresses["10.244.0.10"].Services.Has(inboundName))
				if tc.outboundOwner {
					assert.Equal(t, outboundName, member.PublicOutboundIdentity)
					assert.Equal(t, byoNATGatewayARMID(identity), dt.byoNATGatewayID(outboundName))
				}
			}
			if tc.retryRemoval {
				assert.GreaterOrEqual(t, updates.Load(), int32(2))
			}
		})
	}
}

func TestRecoverStuckFinalizers_PreservesExistingOutboundDrain(t *testing.T) {
	const identity = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing=%t", existing), func(t *testing.T) {
			pod := newTestPod("ns", "colliding", identity, "", "", v1.PodFailed, ptr.To(metav1.Now()))
			pod.UID = "pod-uid"
			pod.Finalizers = []string{ServiceGatewayPodCleanupFinalizer}
			kube := fake.NewSimpleClientset(pod)
			dt := newTestDiffTracker()
			dt.kubeClient = kube
			dt.NRPResources.LoadBalancers.Insert(inboundServiceName(identity))
			prior := &PendingPodDeletion{
				Namespace: pod.Namespace, Name: pod.Name, UID: string(pod.UID),
				ServiceName: outboundServiceName("previous-egress"), Addresses: []string{"10.244.0.5"}, IsLastPod: true,
			}
			if existing {
				dt.pendingPodDeletions["ns/colliding"] = prior
			} else {
				dt.NRPResources.NATGateways.Insert(outboundServiceName(identity))
			}
			recoverStuckFinalizers(context.Background(), dt, nil, &v1.PodList{Items: []v1.Pod{*pod}}, nil, nil, nil)
			pending := dt.pendingPodDeletions["ns/colliding"]
			if assert.NotNil(t, pending) {
				assert.Equal(t, string(pod.UID), pending.UID)
				assert.True(t, pending.RecoveredAtStartup)
				if existing {
					cleanup, found := pending.cleanupFor(outboundServiceName("previous-egress"))
					assert.True(t, found)
					assert.True(t, cleanup.WaitForServiceDeletion)
					assert.Equal(t, []string{"10.244.0.5"}, cleanup.Addresses)
				} else {
					assert.True(t, pending.VerifyServiceDrain)
				}
			}
			for _, action := range kube.Actions() {
				assert.NotEqual(t, "update", action.GetVerb(), "a genuine drain must not release the finalizer")
			}
			assert.Empty(t, dt.locationsUpdaterTrigger, "recovery must not trigger before initialization accounting starts")
		})
	}
}

func TestRecoverStuckFinalizers_UnfilteredUnlabelledPodSweep(t *testing.T) {
	ctx := context.Background()
	now := metav1.Now()
	empty := ""

	tests := []struct {
		name      string
		label     *string
		deleting  bool
		nrpHolds  bool
		wantDrain bool
	}{
		{name: "c1 label removed live", deleting: false, nrpHolds: true, wantDrain: true},
		{name: "c2 label empty live", label: &empty, deleting: false, nrpHolds: true, wantDrain: true},
		{name: "c3 deleting then label removed", deleting: true, nrpHolds: true, wantDrain: true},
		{name: "c4 deleting then label empty", label: &empty, deleting: true, nrpHolds: true, wantDrain: true},
		{name: "removed label without NRP", deleting: false},
		{name: "empty label without NRP", label: &empty, deleting: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := unlabelledFinalizerPod(tt.label, "uid-p", "10.244.0.7")
			if tt.deleting {
				pod.DeletionTimestamp = &now
			}
			kube := fake.NewSimpleClientset(pod)
			dt := newTestDiffTracker()
			dt.kubeClient = kube
			if tt.nrpHolds {
				dt.NRPResources.NATGateways.Insert("egress-a-natgw")
				dt.NRPResources.Locations["10.0.0.1"] = NRPLocation{
					Addresses: map[string]NRPAddress{
						"10.244.0.7": {Services: utilsets.NewString("egress-a-natgw")},
					},
				}
			}

			RegisterMetrics()
			read := func() (recovered, scheduled float64) {
				r, err := testutil.GetCounterMetricValue(finalizersRecoveredTotal)
				assert.NoError(t, err)
				s, err := testutil.GetCounterMetricValue(finalizersRecoveryScheduledTotal)
				assert.NoError(t, err)
				return r, s
			}
			r0, s0 := read()

			var egressPods *v1.PodList
			if tt.label != nil {
				egressPods = &v1.PodList{Items: []v1.Pod{*pod.DeepCopy()}}
			}
			recoverStuckFinalizers(ctx, dt, nil, egressPods, nil, utilsets.NewString(), nil)

			r1, s1 := read()
			if tt.wantDrain {
				assert.Equal(t, 1.0, s1-s0, "a drain handed to tracking is scheduled")
				assert.Zero(t, r1-r0, "a drain handed to tracking is not yet recovered")
			} else {
				assert.Equal(t, 1.0, r1-r0, "a direct release is recovered")
				assert.Zero(t, s1-s0, "a direct release is not scheduled")
			}

			got, err := kube.CoreV1().Pods("ns").Get(ctx, "p", metav1.GetOptions{})
			assert.NoError(t, err)
			if tt.wantDrain {
				assert.Contains(t, got.Finalizers, ServiceGatewayPodCleanupFinalizer,
					"startup recovery must drain unlabelled pod addresses before release")
				if assert.Contains(t, dt.pendingPodDeletions, "ns/p") {
					assert.True(t, dt.pendingPodDeletions["ns/p"].RecoveredAtStartup,
						"a startup-scheduled drain must close the recovery gap once released")
				}
				dt.podInformerAddPod(pod)
				if assert.Contains(t, dt.pendingPodDeletions, "ns/p") {
					assert.True(t, dt.pendingPodDeletions["ns/p"].RecoveredAtStartup,
						"the informer's initial Add must keep the startup recovery mark")
				}
				dt.NRPResources.Locations["10.0.0.1"] = NRPLocation{Addresses: map[string]NRPAddress{}}
				dt.CheckPendingPodDeletions(ctx)
				completeEgressCleanup(t, dt, "egress-a-natgw")
				r2, _ := read()
				assert.Equal(t, 1.0, r2-r1, "the drained release closes the recovery gap")
				got, err = kube.CoreV1().Pods("ns").Get(ctx, "p", metav1.GetOptions{})
				assert.NoError(t, err)
			}
			assert.NotContains(t, got.Finalizers, ServiceGatewayPodCleanupFinalizer)
			assert.Contains(t, got.Finalizers, "example.com/keep",
				"only this controller's finalizer should be removed")
		})
	}
}

func TestBeginInitialization_DefersTriggersBufferedByStartupRecovery(t *testing.T) {
	ctx := context.Background()
	pod := unlabelledFinalizerPod(nil, "uid-p")
	kube := fake.NewSimpleClientset(pod)
	failed := false
	kube.PrependReactor("update", "pods", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		if !failed {
			failed = true
			return true, nil, apierrors.NewServiceUnavailable("apiserver busy")
		}
		return false, nil, nil
	})
	dt := newTestDiffTracker()
	dt.kubeClient = kube

	recoverStuckFinalizers(ctx, dt, nil, nil, nil, utilsets.NewString(), nil)
	dt.triggerServiceUpdater()
	assert.Len(t, dt.locationsUpdaterTrigger, 1, "the retry queued by startup recovery nudges the updater")

	dt.mu.Lock()
	deferredLocations, deferredService := dt.beginInitializationLocked()
	dt.mu.Unlock()

	assert.True(t, deferredLocations)
	assert.True(t, deferredService)
	assert.Empty(t, dt.locationsUpdaterTrigger, "updaters must not see a recovery trigger before startup reconciliation is queued")
	assert.Empty(t, dt.serviceUpdaterTrigger)
	assert.Zero(t, atomic.LoadInt32(&dt.pendingUpdaterTriggers))

	dt.triggerLocationsUpdater()
	assert.Equal(t, int32(1), atomic.LoadInt32(&dt.pendingUpdaterTriggers), "a re-sent trigger is tracked")
	<-dt.locationsUpdaterTrigger
	assert.True(t, dt.CheckPendingPodDeletions(ctx), "the first acknowledged pass reaches the injected API failure")
	atomic.AddInt32(&dt.pendingUpdaterTriggers, -1)
	dt.checkInitializationComplete()
	select {
	case <-dt.initCompletionChecker:
		t.Fatal("initialization completed before the queued finalizer retry succeeded")
	default:
	}
	dt.triggerLocationsUpdater()
	<-dt.locationsUpdaterTrigger
	assert.False(t, dt.CheckPendingPodDeletions(ctx))
	atomic.AddInt32(&dt.pendingUpdaterTriggers, -1)
	dt.checkInitializationComplete()
	select {
	case <-dt.initCompletionChecker:
	default:
		t.Fatal("initialization must complete once the re-sent trigger is processed")
	}
	got, err := kube.CoreV1().Pods("ns").Get(ctx, "p", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.NotContains(t, got.Finalizers, ServiceGatewayPodCleanupFinalizer)
}

func TestRecoverStuckFinalizers_UnlabelledPodSweepPaginates(t *testing.T) {
	ctx := context.Background()
	labelled := unlabelledFinalizerPod(nil, "uid-l", "10.244.0.6")
	labelled.Name = "labelled"
	labelled.Labels = map[string]string{consts.PodLabelServiceEgressGateway: "egress-a"}
	unlabelled := unlabelledFinalizerPod(nil, "uid-p", "10.244.0.7")
	unrelated := unlabelledFinalizerPod(nil, "uid-u", "10.244.0.8")
	unrelated.Name = "unrelated"
	unrelated.Finalizers = nil
	kube := fake.NewSimpleClientset(labelled, unlabelled, unrelated)
	var calls []metav1.ListOptions
	kube.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		opts := action.(k8stesting.ListActionImpl).GetListOptions()
		calls = append(calls, opts)
		if opts.Continue == "" {
			return true, &v1.PodList{ListMeta: metav1.ListMeta{Continue: "t1"}, Items: []v1.Pod{*labelled, *unrelated}}, nil
		}
		return true, &v1.PodList{Items: []v1.Pod{*unlabelled}}, nil
	})
	dt := newTestDiffTracker()
	dt.kubeClient = kube
	dt.NRPResources.NATGateways.Insert("egress-a-natgw")
	dt.NRPResources.Locations["10.0.0.1"] = NRPLocation{Addresses: map[string]NRPAddress{
		"10.244.0.7": {Services: utilsets.NewString("egress-a-natgw")},
	}}

	RegisterMetrics()
	recovered0, err := testutil.GetCounterMetricValue(finalizersRecoveredTotal)
	assert.NoError(t, err)
	scheduled0, err := testutil.GetCounterMetricValue(finalizersRecoveryScheduledTotal)
	assert.NoError(t, err)

	recoverStuckFinalizers(ctx, dt, nil, nil, nil, utilsets.NewString(), nil)

	recovered1, err := testutil.GetCounterMetricValue(finalizersRecoveredTotal)
	assert.NoError(t, err)
	scheduled1, err := testutil.GetCounterMetricValue(finalizersRecoveryScheduledTotal)
	assert.NoError(t, err)
	assert.Equal(t, 1.0, scheduled1-scheduled0, "only the unlabelled pod with our finalizer is recovered")
	assert.Zero(t, recovered1-recovered0, "labelled pods and pods without our finalizer are not counted")

	if assert.Len(t, calls, 2) {
		assert.Equal(t, int64(500), calls[0].Limit)
		assert.Equal(t, "t1", calls[1].Continue)
	}
	if pending := dt.pendingPodDeletions["ns/p"]; assert.NotNil(t, pending, "a pod on a later page must be recovered") {
		assert.True(t, pending.RecoveredAtStartup)
	}
	assert.NotContains(t, dt.pendingPodDeletions, "ns/labelled", "labelled pods are left to the egress recovery path")
}

func TestRecoverUnlabelledPodsRetriesIncompleteLists(t *testing.T) {
	for _, laterPage := range []bool{false, true} {
		t.Run(fmt.Sprintf("later_page=%t", laterPage), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			pod := unlabelledFinalizerPod(nil, "uid-p")
			kube := fake.NewSimpleClientset(pod)
			var options []metav1.ListOptions
			kube.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
				opts := action.(k8stesting.ListActionImpl).GetListOptions()
				options = append(options, opts)
				if len(options) == 1 && laterPage {
					return true, &v1.PodList{ListMeta: metav1.ListMeta{Continue: "next"}}, nil
				}
				if len(options) == 1 || laterPage && len(options) == 2 {
					return true, nil, apierrors.NewServiceUnavailable("transient list failure")
				}
				return false, nil, nil
			})
			dt := newTestDiffTracker()
			dt.kubeClient = kube
			pending, direct := recoverUnlabelledPodFinalizers(ctx, dt)
			assert.NoError(t, ctx.Err())
			assert.Equal(t, 1, pending)
			assert.Zero(t, direct)
			if laterPage {
				assert.Len(t, options, 3)
				assert.Equal(t, "next", options[1].Continue)
			} else {
				assert.Len(t, options, 2)
			}
			assert.Empty(t, options[len(options)-1].Continue, "an incomplete scan restarts from the first page")
			for _, opts := range options {
				assert.Equal(t, int64(500), opts.Limit)
				assert.Empty(t, opts.LabelSelector)
			}
			got, err := kube.CoreV1().Pods("ns").Get(ctx, "p", metav1.GetOptions{})
			assert.NoError(t, err)
			assert.True(t, hasPodFinalizer(got), "an unknown no-IP observation awaits a serialized location pass")
			assert.False(t, dt.CheckPendingPodDeletions(ctx))
			got, err = kube.CoreV1().Pods("ns").Get(ctx, "p", metav1.GetOptions{})
			assert.NoError(t, err)
			assert.False(t, hasPodFinalizer(got))
			assert.Contains(t, got.Finalizers, "example.com/keep")
		})
	}
}

func TestRecoverUnlabelledPodsKeepsListedAddresses(t *testing.T) {
	const service = "egress-a-natgw"
	for _, tt := range []struct {
		name        string
		clearIPs    bool
		mapped      bool
		replacement bool
		wantHeld    bool
	}{
		{name: "lost IPs", clearIPs: true, mapped: true, wantHeld: true},
		{name: "stable status", mapped: true, wantHeld: true},
		{name: "no mapping", clearIPs: true},
		{name: "replacement", clearIPs: true, mapped: true, replacement: true, wantHeld: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			listed := unlabelledFinalizerPod(nil, "uid-p", "10.244.0.7")
			listed.DeletionTimestamp = ptr.To(metav1.Now())
			current := listed.DeepCopy()
			if tt.clearIPs {
				current.Status.PodIP, current.Status.PodIPs = "", nil
			}
			if tt.replacement {
				current.UID = "uid-new"
			}
			kube := fake.NewSimpleClientset(current)
			kube.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, &v1.PodList{Items: []v1.Pod{*listed.DeepCopy()}}, nil
			})
			dt := newTestDiffTracker()
			dt.kubeClient = kube
			if tt.mapped {
				dt.NRPResources.NATGateways.Insert(service)
				dt.NRPResources.Locations["10.0.0.1"] = NRPLocation{Addresses: map[string]NRPAddress{
					"10.244.0.7": {Services: utilsets.NewString(service)},
				}}
			}
			recoverUnlabelledPodFinalizers(ctx, dt)
			got, err := kube.CoreV1().Pods("ns").Get(ctx, "p", metav1.GetOptions{})
			if !assert.NoError(t, err) {
				return
			}
			assert.Equal(t, tt.wantHeld, hasPodFinalizer(got))
			assert.Contains(t, got.Finalizers, "example.com/keep")
			if tt.mapped && !tt.replacement {
				pending := dt.pendingPodDeletions["ns/p"]
				if assert.NotNil(t, pending) {
					assert.Contains(t, pending.Addresses, "10.244.0.7")
					assert.True(t, pending.waitsForService(service))
				}
			}
		})
	}
}

func TestRecoverUnlabelledPodsStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pod := unlabelledFinalizerPod(nil, "uid-p")
	kube := fake.NewSimpleClientset(pod)
	calls := 0
	kube.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		calls++
		cancel()
		return true, nil, apierrors.NewServiceUnavailable("list unavailable")
	})
	dt := newTestDiffTracker()
	dt.kubeClient = kube
	pending, direct := recoverUnlabelledPodFinalizers(ctx, dt)
	assert.Zero(t, pending+direct)
	assert.Equal(t, 1, calls)
	assert.ErrorIs(t, ctx.Err(), context.Canceled)
	assert.Empty(t, dt.pendingPodDeletions)
	assert.Empty(t, dt.podFinalizerGuards)
}

func TestRecoverUnlabelledPodsDoesNotPublishAfterCancellation(t *testing.T) {
	const service = "egress-a-natgw"
	for _, cancelAt := range []int{0, 2, 3} {
		t.Run(fmt.Sprintf("cancel_at_GET=%d", cancelAt), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			listed := unlabelledFinalizerPod(nil, "uid-p", "10.244.0.7")
			current := listed.DeepCopy()
			current.Labels[consts.PodLabelServiceEgressGateway] = "egress-a"
			kube := fake.NewSimpleClientset(current)
			dt := newTestDiffTracker()
			dt.kubeClient = kube
			dt.NRPResources.NATGateways.Insert(service)
			dt.K8sResources.Egresses.Insert(service)
			dt.pendingServiceOps[service] = &ServiceOperationState{
				ServiceName: service, Config: NewOutboundServiceConfig(service, nil), State: StateCreated,
			}
			kube.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, &v1.PodList{Items: []v1.Pod{*listed.DeepCopy()}}, nil
			})
			gets := 0
			kube.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				gets++
				if gets == 1 {
					return true, nil, apierrors.NewServiceUnavailable("read unavailable")
				}
				if cancelAt != 0 && gets == cancelAt {
					cancel()
				}
				return true, current.DeepCopy(), nil
			})
			recovered, released := recoverUnlabelledPodFinalizers(ctx, dt)
			assert.Equal(t, 1, recovered)
			assert.Zero(t, released)
			if cancelAt != 0 {
				cancel()
				assert.True(t, dt.CheckPendingPodDeletions(ctx), "cancellation must leave the unresolved work owned")
				assert.Empty(t, dt.K8sResources.Nodes)
				assert.Empty(t, dt.pendingPods)
			} else {
				assert.False(t, dt.CheckPendingPodDeletions(ctx))
				assert.Equal(t, service, dt.K8sResources.Nodes["10.0.0.1"].Pods["10.244.0.7"].PublicOutboundIdentity)
			}
			assert.Empty(t, dt.podFinalizerGuards)
		})
	}
}

func TestRecoverUnlabelledPodsCancellationReleasesGuardWait(t *testing.T) {
	const service = "egress-a-natgw"
	for _, tt := range []struct {
		name           string
		cancelFollowup bool
		deleting       bool
	}{
		{name: "live control"},
		{name: "live cancellation", cancelFollowup: true},
		{name: "deleting control", deleting: true},
		{name: "deleting cancellation", cancelFollowup: true, deleting: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			listed := unlabelledFinalizerPod(nil, "uid-p", "10.244.0.7")
			current := listed.DeepCopy()
			current.Labels[consts.PodLabelServiceEgressGateway] = "egress-a"
			if tt.deleting {
				current.DeletionTimestamp = ptr.To(metav1.Now())
			}
			kube := fake.NewSimpleClientset(current)
			dt := newTestDiffTracker()
			dt.kubeClient = kube
			dt.NRPResources.NATGateways.Insert(service)
			dt.K8sResources.Egresses.Insert(service)
			dt.pendingServiceOps[service] = &ServiceOperationState{
				ServiceName: service, Config: NewOutboundServiceConfig(service, nil), State: StateCreated,
			}
			kube.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, &v1.PodList{Items: []v1.Pod{*listed.DeepCopy()}}, nil
			})
			var gets atomic.Int32
			var recovering atomic.Bool
			recovering.Store(true)
			guardHeld := make(chan func(), 1)
			kube.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				n := gets.Add(1)
				if n == 1 {
					return true, nil, apierrors.NewServiceUnavailable("read unavailable")
				}
				if n == 2 && recovering.Load() {
					unlock, err := dt.lockPodFinalizer(context.Background(), "ns/p")
					if err != nil {
						return true, nil, err
					}
					guardHeld <- unlock
				}
				return true, current.DeepCopy(), nil
			})
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer recovering.Store(false)
				recoverUnlabelledPodFinalizers(ctx, dt)
			}()
			var unlock func()
			var once sync.Once
			release := func() {
				if unlock != nil {
					once.Do(unlock)
				}
			}
			defer func() {
				cancel()
				release()
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					t.Error("recovery did not stop after releasing the held guard")
				}
			}()
			select {
			case unlock = <-guardHeld:
				if !assert.Eventually(t, func() bool {
					dt.mu.Lock()
					defer dt.mu.Unlock()
					guard := dt.podFinalizerGuards["ns/p"]
					return guard != nil && guard.users >= 2
				}, 3*time.Second, time.Millisecond, "follow-up never reached its guard wait") {
					return
				}
				if tt.cancelFollowup {
					cancel()
					select {
					case <-done:
					case <-time.After(time.Second):
						t.Error("cancelled recovery must not wait for an unrelated holder to release its Pod guard")
					}
				}
				release()
			case <-done:
				// Deferring the failed lookup to its existing retry owner needs no follow-up wait.
			case <-time.After(3 * time.Second):
				t.Fatal("recovery neither returned nor attempted its follow-up")
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("recovery did not finish")
			}
			if tt.cancelFollowup {
				cancel()
			} else {
				assert.False(t, dt.CheckPendingPodDeletions(ctx))
				if tt.deleting {
					pending := dt.pendingPodDeletions["ns/p"]
					if assert.NotNil(t, pending) {
						assert.True(t, pending.waitsForService(service))
					}
					assert.Equal(t, StateDeletionPending, dt.pendingServiceOps[service].State)
				} else {
					assert.Equal(t, service, dt.K8sResources.Nodes["10.0.0.1"].Pods["10.244.0.7"].PublicOutboundIdentity)
				}
			}
			assert.Empty(t, dt.podFinalizerGuards)
		})
	}
}

func TestRecoverUnlabelledPodsWaitsForUnknownDrain(t *testing.T) {
	const service = "egress-a-natgw"
	for _, state := range []string{
		"unbacked outbound", "no NRP mapping", "desired same location", "buffered same location",
		"desired different location", "buffered different location", "inbound mapping",
		"reserved mapping", "unregistered outbound", "unowned address",
	} {
		t.Run(state, func(t *testing.T) {
			ctx := context.Background()
			pod := unlabelledFinalizerPod(nil, "uid-p")
			pod.DeletionTimestamp = ptr.To(metav1.Now())
			kube := fake.NewSimpleClientset(pod)
			dt := newTestDiffTracker()
			dt.kubeClient = kube
			dt.NRPResources.NATGateways.Insert(service)
			dt.pendingServiceOps[service] = &ServiceOperationState{
				ServiceName: service, Config: NewOutboundServiceConfig(service, nil), State: StateCreated,
			}
			mappedService := service
			switch state {
			case "inbound mapping":
				mappedService = "inbound-uid-lb"
				dt.NRPResources.LoadBalancers.Insert(mappedService)
			case "reserved mapping":
				mappedService = "default-natgw"
				dt.NRPResources.NATGateways.Insert(mappedService)
			case "unregistered outbound":
				dt.NRPResources.NATGateways.Delete(service)
			}
			if state != "no NRP mapping" {
				services := utilsets.NewString(mappedService)
				if state == "unowned address" {
					services = nil
				}
				dt.NRPResources.Locations["10.0.0.1"] = NRPLocation{Addresses: map[string]NRPAddress{
					"10.244.0.7": {Services: services},
				}}
			}
			location := "10.0.0.1"
			if strings.Contains(state, "different location") {
				location = "10.0.0.2"
			}
			if strings.HasPrefix(state, "desired") {
				dt.K8sResources.Egresses.Insert(service)
				dt.K8sResources.Nodes[location] = Node{Pods: map[string]Pod{
					"10.244.0.7": {InboundIdentities: utilsets.NewString(), PublicOutboundIdentity: service, OutboundPodKey: "ns/q", OutboundPodUID: "uid-q"},
				}}
				dt.outboundIdentityPodRefCount.Store(service, 1)
			}
			if strings.HasPrefix(state, "buffered") {
				dt.pendingPods[service] = []PendingPodUpdate{
					{PodKey: "ns/q", PodUID: "uid-q", Location: location, Address: "10.244.0.7"},
				}
			}
			wantHeld := state == "unbacked outbound" || strings.Contains(state, "different location")
			recovered, released := recoverUnlabelledPodFinalizers(ctx, dt)
			got, err := kube.CoreV1().Pods("ns").Get(ctx, "p", metav1.GetOptions{})
			if !assert.NoError(t, err) {
				return
			}
			assert.True(t, hasPodFinalizer(got), "cached absence alone cannot exclude an outstanding publication")
			assert.Contains(t, got.Finalizers, "example.com/keep")
			assert.Equal(t, StateCreated, dt.pendingServiceOps[service].State, "unknown ownership must not guess a gateway deletion target")
			assert.Equal(t, 1, recovered)
			assert.Zero(t, released)
			assert.True(t, dt.checkPendingPodDeletions(ctx, false), "a failed location pass is not an acknowledgment")
			got, err = kube.CoreV1().Pods("ns").Get(ctx, "p", metav1.GetOptions{})
			assert.NoError(t, err)
			assert.True(t, hasPodFinalizer(got))
			assert.Equal(t, wantHeld, dt.CheckPendingPodDeletions(ctx))
			if wantHeld {
				dt.UpdateLocationsAddresses(dt.GetSyncLocationsAddresses())
				assert.False(t, dt.CheckPendingPodDeletions(ctx))
				assert.Equal(t, StateCreated, dt.pendingServiceOps[service].State)
			}
			got, err = kube.CoreV1().Pods("ns").Get(ctx, "p", metav1.GetOptions{})
			assert.NoError(t, err)
			assert.False(t, hasPodFinalizer(got))
			assert.Empty(t, dt.pendingPodDeletions)
			assert.Empty(t, dt.podFinalizerGuards)
		})
	}
}

func TestRecoverUnlabelledPodsKeepsChangedIntentEvidence(t *testing.T) {
	const a, b = "egress-a-natgw", "egress-b-natgw"
	for _, state := range []string{
		"live B without IPs", "unlabelled", "finalizer removed", "gone", "replacement", "restored A", "restored A before sync",
	} {
		t.Run(state, func(t *testing.T) {
			ctx := context.Background()
			observed := unlabelledFinalizerPod(nil, "uid-old", "10.244.0.7")
			current := observed.DeepCopy()
			switch state {
			case "live B without IPs", "replacement":
				current.Labels[consts.PodLabelServiceEgressGateway] = "egress-b"
				current.Status.HostIP, current.Status.PodIP, current.Status.PodIPs = "", "", nil
				if state == "replacement" {
					current.UID = "uid-new"
				}
			case "finalizer removed":
				current.Finalizers = []string{"example.com/keep"}
			case "restored A", "restored A before sync":
				current.Labels[consts.PodLabelServiceEgressGateway] = "egress-a"
			}
			kube := fake.NewSimpleClientset()
			if state != "gone" {
				_, err := kube.CoreV1().Pods("ns").Create(ctx, current, metav1.CreateOptions{})
				if !assert.NoError(t, err) {
					return
				}
			}
			kube.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, &v1.PodList{Items: []v1.Pod{*observed.DeepCopy()}}, nil
			})
			dt := newTestDiffTracker()
			dt.kubeClient = kube
			dt.NRPResources.NATGateways.Insert(a, b)
			dt.K8sResources.Egresses.Insert(a, b)
			for _, service := range []string{a, b} {
				dt.pendingServiceOps[service] = &ServiceOperationState{
					ServiceName: service, Config: NewOutboundServiceConfig(service, nil), State: StateCreated,
				}
			}
			dt.K8sResources.Nodes["10.0.0.1"] = Node{Pods: map[string]Pod{
				"10.244.0.7": {InboundIdentities: utilsets.NewString(), PublicOutboundIdentity: a, OutboundPodKey: "ns/p", OutboundPodUID: "uid-old"},
			}}
			dt.outboundIdentityPodRefCount.Store(a, 1)
			if state != "restored A before sync" {
				dt.NRPResources.Locations["10.0.0.1"] = NRPLocation{Addresses: map[string]NRPAddress{
					"10.244.0.7": {Services: utilsets.NewString(a)},
				}}
			}
			recovered, directCleaned := recoverUnlabelledPodFinalizers(ctx, dt)
			if state != "gone" {
				dt.podInformerAddPod(current)
				dt.reconcileEgressPodUpdate(current, current)
				got, err := kube.CoreV1().Pods("ns").Get(ctx, "p", metav1.GetOptions{})
				assert.NoError(t, err)
				assert.Equal(t, current.UID, got.UID)
				assert.Equal(t, state != "finalizer removed", hasPodFinalizer(got))
				assert.Contains(t, got.Finalizers, "example.com/keep")
			}
			desired := dt.K8sResources.Nodes["10.0.0.1"].Pods["10.244.0.7"].PublicOutboundIdentity == a
			if state == "restored A" || state == "restored A before sync" {
				assert.True(t, desired)
				assert.Equal(t, StateCreated, dt.pendingServiceOps[a].State)
				assert.Zero(t, recovered)
				assert.Zero(t, directCleaned, "a retained live finalizer was not removed")
				assert.Empty(t, dt.pendingPodDeletions)
			} else {
				assert.False(t, desired)
				assert.Equal(t, StateDeletionPending, dt.pendingServiceOps[a].State)
			}
		})
	}
}

func TestRecoverStuckFinalizersMergesMatchingUIDRecord(t *testing.T) {
	const service = "egress-a-natgw"
	ctx := context.Background()
	pod := unlabelledFinalizerPod(nil, "uid-current")
	pod.DeletionTimestamp = ptr.To(metav1.Now())
	old := pod.DeepCopy()
	old.Labels[consts.PodLabelServiceEgressGateway] = "egress-a"
	old.Status.HostIP = ""
	kube := fake.NewSimpleClientset(pod)
	dt := newTestDiffTracker()
	dt.kubeClient = kube
	dt.setBYONATGatewayID(service, byoNATGatewayARMID("external-a"))
	dt.pendingPodDeletions["ns/p"] = &PendingPodDeletion{
		Namespace: "ns", Name: "p", UID: "uid-old", ServiceName: "old-natgw", IsLastPod: true,
		OtherUIDs: map[string]*PendingPodDeletion{
			"uid-current": {Namespace: "ns", Name: "p", UID: "uid-current", ResolutionPending: true},
		},
	}
	recoverStuckFinalizers(ctx, dt, nil, &v1.PodList{Items: []v1.Pod{*old}}, nil, nil, nil)
	pending := dt.pendingPodDeletions["ns/p"].forUID("uid-current")
	if !assert.NotNil(t, pending) {
		return
	}
	assert.True(t, pending.waitsForService(service))
	got, err := kube.CoreV1().Pods("ns").Get(ctx, "p", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.True(t, hasPodFinalizer(got))
	assert.Equal(t, byoNATGatewayARMID("external-a"), dt.byoNATGatewayID(service))
	completeEgressCleanup(t, dt, service)
	got, err = kube.CoreV1().Pods("ns").Get(ctx, "p", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.False(t, hasPodFinalizer(got))
}

func TestRecoverStuckFinalizersMergesLabelRemovalBetweenLists(t *testing.T) {
	const a, b = "egress-a-natgw", "egress-b-natgw"
	for _, unregisteredBYO := range []bool{false, true} {
		t.Run(fmt.Sprintf("unregistered_BYO=%t", unregisteredBYO), func(t *testing.T) {
			ctx := context.Background()
			pod := unlabelledFinalizerPod(nil, "uid-p", "10.244.0.7")
			pod.DeletionTimestamp = ptr.To(metav1.Now())
			old := pod.DeepCopy()
			old.Labels[consts.PodLabelServiceEgressGateway] = "egress-a"
			kube := fake.NewSimpleClientset(pod)
			dt := newTestDiffTracker()
			dt.kubeClient = kube
			dt.NRPResources.NATGateways.Insert(b)
			services := utilsets.NewString(b)
			if unregisteredBYO {
				dt.setBYONATGatewayID(a, byoNATGatewayARMID("external-a"))
				old.Status.HostIP, old.Status.PodIP, old.Status.PodIPs = "", "", nil
			} else {
				dt.NRPResources.NATGateways.Insert(a)
				services.Insert(a)
			}
			dt.NRPResources.Locations["10.0.0.1"] = NRPLocation{Addresses: map[string]NRPAddress{
				"10.244.0.7": {Services: services},
			}}
			recoverStuckFinalizers(ctx, dt, nil, &v1.PodList{Items: []v1.Pod{*old}}, nil, nil, nil)
			pending := dt.pendingPodDeletions["ns/p"]
			if !assert.NotNil(t, pending) {
				return
			}
			assert.True(t, pending.waitsForService(a))
			assert.True(t, pending.waitsForService(b))
			if unregisteredBYO {
				assert.True(t, pending.ServiceCleanup[a].VerifyServiceDrain)
				assert.Equal(t, byoNATGatewayARMID("external-a"), dt.byoNATGatewayID(a))
			}
			completeEgressCleanup(t, dt, a)
			got, err := kube.CoreV1().Pods("ns").Get(ctx, "p", metav1.GetOptions{})
			assert.NoError(t, err)
			assert.True(t, hasPodFinalizer(got), "the older filtered snapshot cannot erase B's work")
			dt.NRPResources.Locations = make(map[string]NRPLocation)
			completeEgressCleanup(t, dt, b)
			got, err = kube.CoreV1().Pods("ns").Get(ctx, "p", metav1.GetOptions{})
			assert.NoError(t, err)
			assert.False(t, hasPodFinalizer(got))
		})
	}
}

// TestCheckInitializationComplete_ParkedOpDoesNotBlockCompletion verifies that
// checkInitializationCompleteLocked does NOT count a transient-failure-parked op (RetriesExhausted=true,
// CreationFailedTerminal=false) as pending. Such an op self-heals in the background (retryGate cooldown
// re-arm), so it must not hold initial sync open: the real caller waits on a no-timeout context, and a
// single un-provisionable service would otherwise stall the whole cloud-provider init.
func TestCheckInitializationComplete_ParkedOpDoesNotBlockCompletion(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "svc-init-parked"

	// Set up the initialization state the engine uses during cold start.
	atomic.StoreInt32(&dt.isInitializing, 1)
	dt.initCompletionChecker = make(chan struct{})

	// Retry-exhausted parked op: retryGate skips it and it is not terminal, but it must not block init.
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName:            serviceName,
		Config:                 NewInboundServiceConfig(serviceName, makeInboundConfig(80)),
		State:                  StateCreationInProgress,
		RetryCount:             maxServiceRetries,
		RetriesExhausted:       true,
		CreationFailedTerminal: false,
		NextRetryAt:            time.Now().Add(time.Hour),
	}

	dt.checkInitializationComplete()
	select {
	case <-dt.initCompletionChecker:
	default:
		t.Fatal("init must complete when the only pending op is retry-exhausted parked")
	}
	assert.Equal(t, int32(0), atomic.LoadInt32(&dt.isInitializing), "isInitializing must be cleared on completion")

	// WaitForInitialSync therefore returns successfully rather than draining its context.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	assert.NoError(t, dt.WaitForInitialSync(ctx), "WaitForInitialSync must complete despite the parked op")
}

// TestShouldTriggerInitialLocationSync checks that an already-tracked NRP service forces the initial
// location sync even when additions are present and may all terminal-park (so their
// OnServiceCreationComplete callbacks never fire).
func TestShouldTriggerInitialLocationSync(t *testing.T) {
	// Additions present (onlyExisting=false), no deletions or recovered items, but a service already
	// tracked in NRP must still force the sync.
	assert.True(t, shouldTriggerInitialLocationSync(false, false, false, true),
		"an existing NRP service must trigger the initial sync even when every addition may park")

	// No signal at all: nothing to sync.
	assert.False(t, shouldTriggerInitialLocationSync(false, false, false, false),
		"no deletions, additions, recovered items, or existing NRP services means no initial sync")

	// The pre-existing sufficient conditions each still trigger on their own.
	assert.True(t, shouldTriggerInitialLocationSync(true, false, false, false), "deletions must trigger")
	assert.True(t, shouldTriggerInitialLocationSync(false, true, false, false), "no additions (only existing services) must trigger")
	assert.True(t, shouldTriggerInitialLocationSync(false, false, true, false), "recovered finalizer items must trigger")
}

// TestCheckInitializationComplete_InProgressOpBlocksCompletion verifies the other direction: an op that is
// genuinely still in flight (not parked, not created) keeps initial sync open.
func TestCheckInitializationComplete_InProgressOpBlocksCompletion(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "svc-init-inflight"

	atomic.StoreInt32(&dt.isInitializing, 1)
	dt.initCompletionChecker = make(chan struct{})

	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName,
		Config:      NewInboundServiceConfig(serviceName, makeInboundConfig(80)),
		State:       StateCreationInProgress,
	}

	dt.checkInitializationComplete()
	select {
	case <-dt.initCompletionChecker:
		t.Fatal("init must not complete while a genuinely in-flight op remains pending")
	default:
	}
	assert.Equal(t, int32(1), atomic.LoadInt32(&dt.isInitializing), "isInitializing must stay set while work is pending")
}

func TestCheckInitializationComplete_PendingFrontendBackoff(t *testing.T) {
	const name = "retry-lb"
	for _, scenario := range []string{"create", "update", "in flight", "not attempted", "deletion", "confirmed frontend"} {
		t.Run(scenario, func(t *testing.T) {
			dt := initializingDiffTracker()
			op := &ServiceOperationState{
				ServiceName: name, Config: NewInboundServiceConfig(name, makeInboundConfig(80)), State: StateUpdateInProgress,
				publicIP: &publicIPBinding{pendingAddress: "203.0.113.7"}, RetryCount: 1, NextRetryAt: time.Now().Add(time.Minute),
			}
			switch scenario {
			case "create":
				op.State = StateNotStarted
			case "in flight":
				op.InFlightConfig = &op.Config
			case "not attempted":
				op.RetryCount, op.NextRetryAt = 0, time.Time{}
			case "deletion":
				op.State = StateDeletionInProgress
			case "confirmed frontend":
				op.publicIP = &publicIPBinding{address: "203.0.113.7"}
			}
			dt.pendingServiceOps[name] = op
			dt.checkInitializationComplete()
			assert.Equal(t, scenario == "create" || scenario == "update", atomic.LoadInt32(&dt.isInitializing) == 0)
			assert.Same(t, op, dt.pendingServiceOps[name])
		})
	}
}

func TestCheckInitializationComplete_RejectedCreationDoesNotBlockCompletion(t *testing.T) {
	const serviceName = "egress-rejected"
	initializing := func(op *ServiceOperationState) *DiffTracker {
		dt := newTestDiffTracker()
		atomic.StoreInt32(&dt.isInitializing, 1)
		dt.initCompletionChecker = make(chan struct{})
		dt.pendingServiceOps[serviceName] = op
		return dt
	}
	initDone := func(dt *DiffTracker) bool {
		dt.checkInitializationComplete()
		select {
		case <-dt.initCompletionChecker:
			return true
		default:
			return false
		}
	}

	for _, tc := range []struct {
		name         string
		err          error
		wasRejected  bool
		wantRejected bool
	}{
		{name: "a rejection", err: egressRejectedError{errors.New("NAT Gateway does not exist")}, wantRejected: true},
		{name: "a wrapped rejection", err: fmt.Errorf("attempt: %w", egressRejectedError{errors.New("access denied")}), wantRejected: true},
		{name: "no member remains", err: fmt.Errorf("%w: %q", errNoEgressMember, serviceName), wantRejected: true},
		{name: "a pod read was forbidden, not absent", err: apierrors.NewForbidden(v1.Resource("pods"), "pod", errors.New("denied"))},
		{name: "a transient failure", err: errors.New("ARM failure")},
		{name: "a transient failure after a rejection", err: errors.New("ARM failure"), wasRejected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dt := initializing(&ServiceOperationState{ServiceName: serviceName, Config: NewOutboundServiceConfig(serviceName, nil), State: StateCreationInProgress,
				CreationRejected: tc.wasRejected})

			dt.OnServiceCreationComplete(serviceName, false, tc.err)
			op := dt.pendingServiceOps[serviceName]
			assert.Equal(t, StateNotStarted, op.State, "the creation is retried")
			assert.True(t, op.NextRetryAt.After(time.Now()), "with backoff")
			assert.Equal(t, tc.wantRejected, op.CreationRejected)

			newTestServiceUpdater(dt).processBatch()
			assert.Zero(t, atomic.LoadInt32(&dt.pendingUpdaterTriggers))
			assert.Equal(t, tc.wantRejected, initDone(dt), "only rejected configurations and confirmed member absence may defer creation")
		})
	}

	t.Run("a dispatched retry holds the initial sync open while it runs", func(t *testing.T) {
		dt := initializing(&ServiceOperationState{ServiceName: serviceName, Config: NewOutboundServiceConfig(serviceName, nil),
			State: StateCreationInProgress, CreationRejected: true})
		assert.False(t, initDone(dt))
	})

	t.Run("success, a retry reset and a re-creation after deletion clear the rejection", func(t *testing.T) {
		dt := newTestDiffTracker()
		dt.pendingServiceOps[serviceName] = &ServiceOperationState{ServiceName: serviceName, Config: NewOutboundServiceConfig(serviceName, nil),
			State: StateCreationInProgress, CreationRejected: true}
		dt.OnServiceCreationComplete(serviceName, true, nil)
		assert.False(t, dt.pendingServiceOps[serviceName].CreationRejected, "success")

		op := &ServiceOperationState{CreationRejected: true}
		resetRetryStateLocked(op)
		assert.False(t, op.CreationRejected, "retry reset")

		dt.pendingServiceOps[serviceName] = &ServiceOperationState{ServiceName: serviceName, Config: NewOutboundServiceConfig(serviceName, nil),
			State: StateDeletionInProgress, CreationRejected: true, RecreateAfterDeletion: true}
		dt.OnServiceCreationComplete(serviceName, true, nil)
		assert.Equal(t, StateNotStarted, dt.pendingServiceOps[serviceName].State, "re-created")
		assert.False(t, dt.pendingServiceOps[serviceName].CreationRejected, "re-creation after a deletion")
	})
}

// TestEgressRefCount_Robust verifies the outbound (NAT Gateway) ref-count lifecycle:
//
//   - Two AddPod calls for the same egress identity and pod (an informer Add followed by an Update
//     that re-delivers the same egress label) are idempotent: the ref-count stays at 1.
//   - Removing the last pod marks the service for deletion exactly once (StateDeletionPending) and
//     drops the ref-count entry to 0.
//   - A subsequent stale DeletePod is a no-op and the ref-count never goes negative.
func TestEgressRefCount_Robust(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "egress-refcount"
	const node = "10.0.0.1"
	const podIP = "10.244.0.9"

	// Outbound service already exists in NRP (the AddPod no-tracking-yet path).
	dt.NRPResources.NATGateways.Insert(serviceName)

	// First AddPod registers the pod and bumps the counter to 1.
	dt.AddPod(serviceName, "ns/pod-a", node, podIP)
	v, ok := dt.outboundIdentityPodRefCount.Load(strings.ToLower(serviceName))
	if assert.True(t, ok, "first AddPod must register the egress identity in the ref-counter") {
		assert.Equal(t, 1, v.(int), "first AddPod must set the ref-count to 1")
	}

	// Second AddPod for the SAME identity + SAME pod must be idempotent: counter stays at 1.
	dt.AddPod(serviceName, "ns/pod-a", node, podIP)
	v, _ = dt.outboundIdentityPodRefCount.Load(strings.ToLower(serviceName))
	assert.Equal(t, 1, v.(int),
		"duplicate AddPod for the same egress identity + pod must be idempotent (ref-count stays at 1)")

	// Removing the last pod must report IsLastPod=true and drop the counter entry to 0
	// (the sync.Map key is removed on counter==1 by decrementOutboundRefCount).
	res := dt.DeletePod(serviceName, node, []string{podIP}, "ns", "pod-a", "")
	assert.True(t, res.IsLastPod, "removing the only pod must report IsLastPod=true exactly once")
	_, stillExists := dt.outboundIdentityPodRefCount.Load(strings.ToLower(serviceName))
	assert.False(t, stillExists,
		"last-pod removal must delete the ref-count key (counter went 1 → 0)")

	// The teardown path must run EXACTLY ONCE — the service is marked for deletion.
	op := dt.pendingServiceOps[serviceName]
	if assert.NotNil(t, op, "last-pod removal must synthesize a deletion-tracking entry") {
		assert.Equal(t, StateDeletionPending, op.State,
			"last-pod removal must mark the service StateDeletionPending exactly once")
	}
	_, queued := dt.pendingServiceDeletions[serviceName]
	assert.True(t, queued, "last-pod removal must enqueue PendingServiceDeletion exactly once")

	// A stale duplicate DeletePod must be a no-op (the pod is no longer in live state) and
	// must not drive the counter negative. We can also call AddPod again as the same pod
	// (synthesizing a same-name replacement) and re-delete it without a negative counter.
	dup := dt.DeletePod(serviceName, node, []string{podIP}, "ns", "pod-a", "")
	assert.False(t, dup.IsLastPod, "stale duplicate DeletePod must be a no-op (IsLastPod=false)")
	if v, ok := dt.outboundIdentityPodRefCount.Load(strings.ToLower(serviceName)); ok {
		if cnt, _ := v.(int); cnt < 0 {
			t.Fatalf("egress ref-count went negative after duplicate delete: %d", cnt)
		}
	}
}

// TestProcessK8sEgresses_SkipsTerminatedPhases verifies the cold-start seeder imports only egress
// pods in Running/Pending phase (matching podInformerAddPod): a Succeeded/Failed pod keeps its
// PodIP/HostIP until GC, so without the filter a restart programs a stale NRP address.
func TestProcessK8sEgresses_SkipsTerminatedPhases(t *testing.T) {
	const (
		egressVal   = "corp-egress"
		nodeName    = "node-1"
		hostIP      = "10.0.0.30"
		runningIP   = "10.244.5.1"
		pendingIP   = "10.244.5.2"
		succeededIP = "10.244.5.3"
		failedIP    = "10.244.5.4"
	)

	k8s := newK8sStateForSeeders()
	kube := fake.NewSimpleClientset(
		newEgressPod("pod-running", "default", egressVal, nodeName, runningIP, hostIP, v1.PodRunning),
		newEgressPod("pod-pending", "default", egressVal, nodeName, pendingIP, hostIP, v1.PodPending),
		newEgressPod("pod-succeeded", "default", egressVal, nodeName, succeededIP, hostIP, v1.PodSucceeded),
		newEgressPod("pod-failed", "default", egressVal, nodeName, failedIP, hostIP, v1.PodFailed),
	)

	_, err := processK8sEgresses(context.Background(), kube, &k8s)
	assert.NoError(t, err)

	assert.True(t, podIPTracked(&k8s, runningIP), "a Running egress pod must be imported")
	assert.True(t, podIPTracked(&k8s, pendingIP), "a Pending egress pod must be imported")
	assert.False(t, podIPTracked(&k8s, succeededIP), "a Succeeded egress pod must not be imported")
	assert.False(t, podIPTracked(&k8s, failedIP), "a Failed egress pod must not be imported")
}

func TestProcessK8sEgresses_RejectsReservedLabels(t *testing.T) {
	for _, label := range []string{"default", "DEFAULT", "default-natgw", "DEFAULT-NATGW"} {
		t.Run(label, func(t *testing.T) {
			k8s := newK8sStateForSeeders()
			kube := fake.NewSimpleClientset(
				newEgressPod("reserved", "default", label, "node-1", "10.244.5.1", "10.0.0.30", v1.PodRunning),
				newEgressPod("ordinary", "default", "team-natgw", "node-1", "10.244.5.2", "10.0.0.30", v1.PodRunning),
			)
			_, err := processK8sEgresses(context.Background(), kube, &k8s)
			assert.NoError(t, err)
			assert.False(t, podIPTracked(&k8s, "10.244.5.1"))
			assert.True(t, podIPTracked(&k8s, "10.244.5.2"))
			assert.ElementsMatch(t, []string{outboundServiceName("team-natgw")}, k8s.Egresses.UnsortedList())
		})
	}
}

// TestProcessK8sEgresses_SkipsMalformedIPs verifies the cold-start seeder rejects egress pods with a
// malformed HostIP/PodIP (matching podInformerAddPod), which would otherwise make NRP reject the batch.
func TestProcessK8sEgresses_SkipsMalformedIPs(t *testing.T) {
	const (
		egressVal = "corp-egress"
		nodeName  = "node-1"
		goodHost  = "10.0.0.40"
		goodPodIP = "10.244.6.1"
	)

	k8s := newK8sStateForSeeders()
	kube := fake.NewSimpleClientset(
		newEgressPod("pod-good", "default", egressVal, nodeName, goodPodIP, goodHost, v1.PodRunning),
		newEgressPod("pod-bad-podip", "default", egressVal, nodeName, "not-an-ip", goodHost, v1.PodRunning),
		newEgressPod("pod-bad-hostip", "default", egressVal, nodeName, "10.244.6.3", "bad-host", v1.PodRunning),
	)

	_, err := processK8sEgresses(context.Background(), kube, &k8s)
	assert.NoError(t, err)

	assert.True(t, podIPTracked(&k8s, goodPodIP), "an egress pod with valid IPs must be imported")
	assert.False(t, podIPTracked(&k8s, "10.244.6.3"), "an egress pod with a malformed HostIP must be skipped")
	assert.False(t, podIPTracked(&k8s, "not-an-ip"), "an egress pod with a malformed PodIP must be skipped")
}

// TestProcessK8sEgresses_ImportsAllDualStackAddresses verifies the cold-start seeder registers every
// IP family of a dual-stack egress pod (Status.PodIPs), so the secondary family's egress is restored
// after a CCM restart instead of being silently dropped.
func TestProcessK8sEgresses_ImportsAllDualStackAddresses(t *testing.T) {
	const (
		egressVal = "corp-egress"
		nodeName  = "node-1"
		hostIP    = "10.0.0.50"
		v6Host    = "fd00::50"
		v4        = "10.244.7.1"
		v6        = "fd00::7"
	)

	pod := newEgressPod("pod-dualstack", "default", egressVal, nodeName, v4, hostIP, v1.PodRunning)
	pod.Status.PodIPs = []v1.PodIP{{IP: v4}, {IP: v6}}
	pod.Status.HostIPs = []v1.HostIP{{IP: hostIP}, {IP: v6Host}}

	k8s := newK8sStateForSeeders()
	kube := fake.NewSimpleClientset(pod)

	_, err := processK8sEgresses(context.Background(), kube, &k8s)
	assert.NoError(t, err)

	assert.True(t, podIPTracked(&k8s, v4), "the primary (IPv4) egress address must be imported")
	assert.True(t, podIPTracked(&k8s, v6), "the secondary (IPv6) egress address must be imported")
	// The IPv6 address must be filed under the IPv6 node location, never under the IPv4 HostIP.
	assert.NotContains(t, k8s.Nodes[hostIP].Pods, v6, "the IPv6 address must not be filed under the IPv4 node location")
	assert.Contains(t, k8s.Nodes[v6Host].Pods, v6, "the IPv6 address must be filed under the IPv6 node location")
}

// TestPodEgressAddresses verifies the egress address extractor prefers Status.PodIPs (all IP
// families) and falls back to the single Status.PodIP, skipping empty entries.
func TestPodEgressAddresses(t *testing.T) {
	tests := []struct {
		name string
		pod  *v1.Pod
		want []string
	}{
		{
			name: "dual-stack uses every PodIPs entry",
			pod:  &v1.Pod{Status: v1.PodStatus{PodIP: "10.0.0.1", PodIPs: []v1.PodIP{{IP: "10.0.0.1"}, {IP: "fd00::1"}}}},
			want: []string{"10.0.0.1", "fd00::1"},
		},
		{
			name: "single-stack uses the sole PodIPs entry",
			pod:  &v1.Pod{Status: v1.PodStatus{PodIP: "10.0.0.1", PodIPs: []v1.PodIP{{IP: "10.0.0.1"}}}},
			want: []string{"10.0.0.1"},
		},
		{
			name: "falls back to PodIP when PodIPs is empty",
			pod:  &v1.Pod{Status: v1.PodStatus{PodIP: "10.0.0.1"}},
			want: []string{"10.0.0.1"},
		},
		{
			name: "no addresses when both are empty",
			pod:  &v1.Pod{Status: v1.PodStatus{}},
			want: nil,
		},
		{
			name: "canonicalizes IPv6 representation (uppercase/expanded to lowercase/compressed)",
			pod:  &v1.Pod{Status: v1.PodStatus{PodIPs: []v1.PodIP{{IP: "10.0.0.1"}, {IP: "FD00:0:0:0:0:0:0:1"}}}},
			want: []string{"10.0.0.1", "fd00::1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, PodEgressAddresses(tt.pod))
		})
	}
}

// TestPodNodeLocationsByFamily_CanonicalizesRepresentation verifies node locations are keyed by the
// canonical IP form, so NRP's uppercase/expanded IPv6 and the pod's lowercase/compressed form are a
// single key (avoiding a duplicate location across a CCM restart).
func TestPodNodeLocationsByFamily_CanonicalizesRepresentation(t *testing.T) {
	pod := &v1.Pod{Status: v1.PodStatus{
		HostIP:  "10.0.0.1",
		HostIPs: []v1.HostIP{{IP: "10.0.0.1"}, {IP: "FD61:4620:4C96:C887:0:0:0:4"}},
	}}
	got := PodNodeLocationsByFamily(pod)
	assert.Equal(t, "10.0.0.1", got[false])
	assert.Equal(t, "fd61:4620:4c96:c887::4", got[true], "the IPv6 node location must be canonical")
}

// TestProcessK8sEndpoints_SkipsMalformedAddresses verifies the cold-start seeder rejects malformed
// EndpointSlice addresses, which would otherwise poison the AddressLocations payload and block sync.
func TestProcessK8sEndpoints_SkipsMalformedAddresses(t *testing.T) {
	const (
		svcUID = "svc-malformed-eps"
		node   = "node-1"
		nodeIP = "10.0.0.41"
		goodIP = "10.244.7.1"
		badIP  = "not-an-ip"
	)

	k8s := newK8sStateForSeeders(svcUID)
	nodeNameToIPMap := map[string][]string{node: {nodeIP}}

	eps := newServiceOwnedEndpointSlice("eps-1", "default", svcUID, discoveryv1.AddressTypeIPv4, []discoveryv1.Endpoint{
		{
			Addresses:  []string{goodIP, badIP},
			NodeName:   ptr.To(node),
			Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)},
		},
	})
	kube := fake.NewSimpleClientset(eps)

	_, err := processK8sEndpoints(context.Background(), kube, &k8s, nodeNameToIPMap)
	assert.NoError(t, err)

	assert.True(t, podIPTracked(&k8s, goodIP), "a valid endpoint address must be imported")
	assert.False(t, podIPTracked(&k8s, badIP), "a malformed endpoint address must be skipped")
}

// TestReconcileServices_AppliesRuntimeAdmissionOnStartup pins that the startup path applies the
// same admission gate as the runtime path.
//
// Startup's only structural criterion is Spec.Type == LoadBalancer, so without an explicit gate a
// Service that ReconcileInboundService rejects - notably one requesting an internal load balancer -
// is admitted after a CCM restart and provisioned with Scope="Public". A Service claimed by another
// LoadBalancerClass, which the upstream controller never hands to a cloud provider, would likewise
// be provisioned by both controllers.
func TestReconcileServices_AppliesRuntimeAdmissionOnStartup(t *testing.T) {
	const (
		internalUID = "11111111-1111-1111-1111-111111111111"
		classedUID  = "22222222-2222-2222-2222-222222222222"
		okUID       = "33333333-3333-3333-3333-333333333333"
	)

	ports := []v1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(8080), Protocol: v1.ProtocolTCP}}
	foreignClass := "example.com/other-controller"

	serviceNameToService := map[string]*v1.Service{
		internalUID: {
			ObjectMeta: metav1.ObjectMeta{
				Name: "internal", Namespace: "ns", UID: types.UID(internalUID),
				Annotations: map[string]string{consts.ServiceAnnotationLoadBalancerInternal: "True"},
			},
			Spec: v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer, Ports: ports},
		},
		classedUID: {
			ObjectMeta: metav1.ObjectMeta{Name: "classed", Namespace: "ns", UID: types.UID(classedUID)},
			Spec: v1.ServiceSpec{
				Type: v1.ServiceTypeLoadBalancer, Ports: ports, LoadBalancerClass: &foreignClass,
			},
		},
		okUID: {
			ObjectMeta: metav1.ObjectMeta{Name: "ok", Namespace: "ns", UID: types.UID(okUID)},
			Spec:       v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer, Ports: ports},
		},
	}

	dt := newTestDiffTracker()
	syncOps := &SyncDiffTrackerReturnType{
		LoadBalancerUpdates: SyncServicesReturnType{
			Additions: newIgnoreCaseSetFromSlice([]string{internalUID, classedUID, okUID}),
		},
		NATGatewayUpdates: SyncServicesReturnType{Additions: utilsets.NewString()},
	}

	dt.reconcileServices(syncOps, serviceNameToService)

	dt.mu.Lock()
	defer dt.mu.Unlock()
	assert.NotContains(t, dt.pendingServiceOps, internalUID,
		"an internal-LB Service rejected at runtime must not be provisioned as public on restart")
	assert.NotContains(t, dt.pendingServiceOps, classedUID,
		"a Service owned by another LoadBalancerClass must not be claimed on restart")
	assert.Contains(t, dt.pendingServiceOps, okUID,
		"a supported Service must still be provisioned on restart")
}

// TestRecoverServiceExternalIPs_SnapshotsNRPStateUnderLock pins that the NRP LoadBalancer set is
// read under dt.mu.
//
// recoverServiceExternalIPs runs after WaitForInitialSync, so the ServiceUpdater and
// LocationsUpdater goroutines are already live and mutate NRPResources.LoadBalancers under dt.mu.
// IgnoreCaseSet wraps a map, so an unsynchronised read there is not a tolerable data race but a
// fatal "concurrent map read and map write" that recover() cannot catch, killing the CCM during
// startup recovery. Run with -race.
func TestRecoverServiceExternalIPs_SnapshotsNRPStateUnderLock(t *testing.T) {
	dt := newTestDiffTracker()
	dt.config = testConfig()
	dt.kubeClient = fake.NewSimpleClientset()

	serviceNameToService := make(map[string]*v1.Service)
	for i := 0; i < 50; i++ {
		uid := fmt.Sprintf("svc-%d", i)
		serviceNameToService[uid] = &v1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: uid, Namespace: "ns", UID: types.UID(uid)},
			Spec:       v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
		}
		dt.NRPResources.LoadBalancers.Insert(uid)
	}

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			// Exactly what the ServiceUpdater does on every create/delete completion.
			dt.UpdateNRPLoadBalancers(SyncServicesReturnType{
				Additions: newIgnoreCaseSetFromSlice([]string{fmt.Sprintf("churn-%d", i)}),
				Removals:  newIgnoreCaseSetFromSlice([]string{fmt.Sprintf("churn-%d", i-1)}),
			})
		}
	}()

	for i := 0; i < 20; i++ {
		recoverServiceExternalIPs(context.Background(), dt, serviceNameToService, nil)
	}

	close(stop)
	<-done

	dt.mu.Lock()
	stillTracked := dt.NRPResources.LoadBalancers.Has("svc-0")
	dt.mu.Unlock()
	assert.True(t, stillTracked, "recovery must only read the NRP LoadBalancer set, never mutate it")
}

func TestCleanupOrphanedPublicIPs_KeepsUnownedPublicIPs(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	factory := mock_azclient.NewMockClientFactory(ctrl)
	client := mock_publicipaddressclient.NewMockInterface(ctrl)
	factory.EXPECT().GetPublicIPAddressClient().Return(client).AnyTimes()
	client.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	dt := newTestDiffTracker()
	dt.config = testConfig()
	dt.networkClientFactory = factory

	assert.NoError(t, dt.cleanupOrphanedPublicIPs(context.Background(), []*armnetwork.PublicIPAddress{
		nil,
		{},
		{Name: ptr.To("payments-natgw-pip")},
		{Name: ptr.To("payments-natgw-pip-v6")},
		{Name: ptr.To("11111111-1111-1111-1111-111111111111-lb-pip")},
		{Name: ptr.To("old-outbound-natgw-pip"), Tags: map[string]*string{"k8s-azure-egress-identity": ptr.To("old-outbound")}},
		{Name: ptr.To("old-inbound-lb-pip"), Tags: map[string]*string{"k8s-azure-service-uid": ptr.To("old-inbound")}},
		{Name: ptr.To("unknown-marker-natgw-pip"), Tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("unknown")}},
		{Name: ptr.To("uppercase-natgw-pip"), Tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("TRUE")}},
	}))
}

// TestCleanupOrphanedPublicIPs_KeepsPIPForServiceStillDesiredInKubernetes checks
// that a desired Service's detached Public IP after partial creation is not an orphan,
// even if admission or exhausted retries prevent it from reaching NRP during initialization.
func TestCleanupOrphanedPublicIPs_KeepsPIPForServiceStillDesiredInKubernetes(t *testing.T) {
	const (
		desiredServiceName = "11111111-1111-1111-1111-111111111111-lb"
		egressName         = "team-egress-natgw"
		orphanServiceName  = "22222222-2222-2222-2222-222222222222-lb"
	)

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockFactory := mock_azclient.NewMockClientFactory(ctrl)
	mockPIP := mock_publicipaddressclient.NewMockInterface(ctrl)
	mockFactory.EXPECT().GetPublicIPAddressClient().Return(mockPIP).AnyTimes()

	// The sweep deletes in parallel through a worker pool, so the recorder must be locked.
	var deletedMu sync.Mutex
	var deleted []string
	mockPIP.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _, name string) error {
			deletedMu.Lock()
			defer deletedMu.Unlock()
			deleted = append(deleted, name)
			return nil
		}).AnyTimes()

	dt := newTestDiffTracker()
	dt.config = testConfig()
	dt.networkClientFactory = mockFactory
	// Both are desired in Kubernetes but neither has reached NRP yet.
	dt.K8sResources.Services.Insert(desiredServiceName)
	dt.K8sResources.Egresses.Insert(egressName)

	detached := func(identity string) *armnetwork.PublicIPAddress {
		return &armnetwork.PublicIPAddress{
			Name:       ptr.To(PublicIPName(identity)),
			Etag:       ptr.To(`W/"pip-version"`),
			Tags:       managedResourceTags(),
			Properties: &armnetwork.PublicIPAddressPropertiesFormat{},
		}
	}
	orphan := detached(orphanServiceName)
	mockPIP.EXPECT().Get(gomock.Any(), "rg", PublicIPName(orphanServiceName), nil).Return(orphan, nil).Times(1)

	assert.NoError(t, dt.cleanupOrphanedPublicIPs(context.Background(), []*armnetwork.PublicIPAddress{
		detached(desiredServiceName),
		detached(egressName),
		orphan,
	}))

	assert.NotContains(t, deleted, PublicIPName(desiredServiceName),
		"the Public IP of a Service Kubernetes still wants must not be deleted as an orphan")
	assert.NotContains(t, deleted, PublicIPName(egressName),
		"the Public IP of an egress identity Kubernetes still wants must not be deleted as an orphan")
	assert.Contains(t, deleted, PublicIPName(orphanServiceName),
		"a Public IP desired by neither Kubernetes nor NRP must still be cleaned up")
}

func TestCleanupOrphanedPublicIPs_SweepsEveryUnusedManagedAddress(t *testing.T) {
	run := func(t *testing.T, pips []*armnetwork.PublicIPAddress) []string {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockFactory := mock_azclient.NewMockClientFactory(ctrl)
		mockPIP := mock_publicipaddressclient.NewMockInterface(ctrl)
		mockFactory.EXPECT().GetPublicIPAddressClient().Return(mockPIP).AnyTimes()
		for _, pip := range pips {
			mockPIP.EXPECT().Get(gomock.Any(), "rg", derefString(pip.Name), nil).Return(pip, nil).MaxTimes(1)
		}

		// The sweep deletes in parallel through a worker pool, so the recorder must be locked.
		var deletedMu sync.Mutex
		var deleted []string
		mockPIP.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, _, name string) error {
				deletedMu.Lock()
				defer deletedMu.Unlock()
				deleted = append(deleted, name)
				return nil
			}).AnyTimes()

		dt := newTestDiffTracker()
		dt.config = testConfig()
		dt.networkClientFactory = mockFactory
		assert.NoError(t, dt.cleanupOrphanedPublicIPs(context.Background(), pips))
		return deleted
	}

	detached := func(name string) *armnetwork.PublicIPAddress {
		return &armnetwork.PublicIPAddress{
			Name:       ptr.To(name),
			Etag:       ptr.To(`W/"pip-version"`),
			Tags:       managedResourceTags(),
			Properties: &armnetwork.PublicIPAddressPropertiesFormat{},
		}
	}

	const managedOrphan = "22222222-2222-2222-2222-222222222222-lb-pip"
	inbound := detached(managedOrphan)
	inbound.Tags = map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To(consts.ServiceGatewayManagedTagValue)}
	foreignCluster := detached("33333333-3333-3333-3333-333333333333-lb-pip")
	foreignCluster.Tags[consts.ClusterNameKey] = ptr.To("other")
	attached := detached("attached-natgw-pip")
	attached.Properties.IPConfiguration = &armnetwork.IPConfiguration{ID: ptr.To("/ipConfigurations/attached")}

	deleted := run(t, []*armnetwork.PublicIPAddress{
		detached("team-egress-natgw-pip"),
		detached("team-egress-natgw-pip-v6"),
		inbound,
		foreignCluster,
		detached(PublicIPName(DefaultOutboundNATGatewayName)),
		detached(PublicIPNameV6(DefaultOutboundNATGatewayName)),
		detached("not-one-of-ours"),
		{Name: ptr.To("legacy-pip")},
		{Name: ptr.To("foreign-natgw-pip-v6"), Tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("unknown")}},
		attached,
	})

	assert.Contains(t, deleted, managedOrphan,
		"a managed Service address desired by neither Kubernetes nor NRP must be cleaned up")
	assert.Contains(t, deleted, "team-egress-natgw-pip",
		"an unused egress address is a leak: its NAT Gateway is already gone, so nothing else deletes it")
	assert.Contains(t, deleted, "team-egress-natgw-pip-v6",
		"the IPv6 half of an egress identity leaks the same way as the IPv4 half")
	assert.NotContains(t, deleted, PublicIPName(DefaultOutboundNATGatewayName),
		"the cluster's default egress address is RP-owned and must never be deleted")
	assert.NotContains(t, deleted, "not-one-of-ours",
		"a name that does not follow the controller's convention must be left alone")
	assert.ElementsMatch(t, []string{"team-egress-natgw-pip", "team-egress-natgw-pip-v6", managedOrphan}, deleted)
}

func TestCleanupOrphanedPublicIPs_RechecksOwnership(t *testing.T) {
	const identity = "payments-natgw"
	for _, tc := range []struct {
		name       string
		live       *armnetwork.PublicIPAddress
		readErr    error
		deleteErr  error
		wantDelete bool
		wantError  bool
	}{
		{name: "still owned", live: &armnetwork.PublicIPAddress{Etag: ptr.To(`W/"pip-version"`), Tags: managedResourceTags()}, wantDelete: true},
		{name: "owned without ETag", live: &armnetwork.PublicIPAddress{Tags: managedResourceTags()}, wantError: true},
		{name: "tag removed", live: &armnetwork.PublicIPAddress{}},
		{name: "marker changed", live: &armnetwork.PublicIPAddress{Tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("unknown")}}},
		{name: "marker revoked", live: &armnetwork.PublicIPAddress{Tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("false")}}},
		{name: "only old identity tag remains", live: &armnetwork.PublicIPAddress{Tags: map[string]*string{"k8s-azure-egress-identity": ptr.To(identity)}}},
		{name: "already absent", readErr: notFoundError()},
		{name: "read failed", readErr: errors.New("PIP read failed"), wantError: true},
		{name: "nil successful read", wantError: true},
		{name: "delete failed", live: &armnetwork.PublicIPAddress{Etag: ptr.To(`W/"pip-version"`), Tags: managedResourceTags()},
			deleteErr: errors.New("PIP delete failed"), wantDelete: true, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			factory := mock_azclient.NewMockClientFactory(ctrl)
			client := mock_publicipaddressclient.NewMockInterface(ctrl)
			factory.EXPECT().GetPublicIPAddressClient().Return(client).AnyTimes()
			client.EXPECT().Get(gomock.Any(), "rg", PublicIPName(identity), nil).Return(tc.live, tc.readErr).Times(1)
			if tc.wantDelete {
				client.EXPECT().Delete(gomock.Any(), "rg", PublicIPName(identity)).Return(tc.deleteErr).Times(1)
			}
			dt := newTestDiffTracker()
			dt.config = testConfig()
			dt.networkClientFactory = factory
			err := dt.cleanupOrphanedPublicIPs(context.Background(), []*armnetwork.PublicIPAddress{{
				Name: ptr.To(PublicIPName(identity)), Tags: managedResourceTags(),
			}})
			if tc.wantError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCleanupOrphanedPublicIPs_ConflictWaitsForAnotherPass(t *testing.T) {
	const identity = "payments-natgw"
	conflict := &azcore.ResponseError{
		StatusCode: http.StatusPreconditionFailed, ErrorCode: "PreconditionFailed",
		RawResponse: &http.Response{StatusCode: http.StatusPreconditionFailed, Request: &http.Request{Method: http.MethodDelete}},
	}
	for _, tc := range []struct {
		name        string
		managedType string
		retryError  error
	}{
		{name: "same marker with a new version", managedType: consts.ServiceGatewayManagedTagValue},
		{name: "revoked marker is preserved", managedType: "false"},
		{name: "second conflict is reported", managedType: consts.ServiceGatewayManagedTagValue, retryError: conflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			factory := mock_azclient.NewMockClientFactory(ctrl)
			client := mock_publicipaddressclient.NewMockInterface(ctrl)
			factory.EXPECT().GetPublicIPAddressClient().Return(client).AnyTimes()
			pip := &armnetwork.PublicIPAddress{
				Name: ptr.To(PublicIPName(identity)), Etag: ptr.To(`W/"v1"`), Tags: managedResourceTags(),
			}
			fresh := &armnetwork.PublicIPAddress{
				Name: pip.Name, Etag: ptr.To(`W/"v2"`), Tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To(tc.managedType)},
			}
			gets := 0
			firstRead := client.EXPECT().Get(gomock.Any(), "rg", PublicIPName(identity), nil).
				DoAndReturn(func(context.Context, string, string, *string) (*armnetwork.PublicIPAddress, error) {
					gets++
					return pip, nil
				}).Times(1)
			firstDelete := client.EXPECT().Delete(gomock.Any(), "rg", PublicIPName(identity)).Return(conflict).After(firstRead)
			refresh := client.EXPECT().Get(gomock.Any(), "rg", PublicIPName(identity), nil).
				DoAndReturn(func(context.Context, string, string, *string) (*armnetwork.PublicIPAddress, error) {
					gets++
					return fresh, nil
				}).After(firstDelete)
			if tc.managedType == consts.ServiceGatewayManagedTagValue {
				client.EXPECT().Delete(gomock.Any(), "rg", PublicIPName(identity)).Return(tc.retryError).After(refresh).Times(1)
			}
			dt := newTestDiffTracker()
			dt.config, dt.networkClientFactory = testConfig(), factory
			err := dt.cleanupOrphanedPublicIPs(context.Background(), []*armnetwork.PublicIPAddress{pip})
			assert.Error(t, err)
			assert.Equal(t, 1, gets, "a sweep must not perform an immediate ownership refresh")
			assert.Empty(t, dt.pendingServiceOps)
			assert.Empty(t, dt.serviceUpdaterTrigger)

			err = dt.cleanupOrphanedPublicIPs(context.Background(), []*armnetwork.PublicIPAddress{pip})
			assert.Equal(t, 2, gets)
			if tc.retryError != nil {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestRecoverStuckFinalizers_CountsRemovalSeparatelyFromScheduling pins that startup recovery
// reports what it actually did.
//
// finalizers_recovered_total previously incremented on paths that left the finalizer in place -- a
// Service handed to the diff, a pod enqueued for drain -- while the one path that genuinely removed
// a pod finalizer incremented nothing. An operator watching it for recovery progress was therefore
// misled in both directions. Scheduled work now has its own counter, and a removal that fails is
// counted so the resulting Terminating object is detectable.
func TestRecoverStuckFinalizers_CountsRemovalSeparatelyFromScheduling(t *testing.T) {
	RegisterMetrics()

	read := func() (recovered, scheduled, svcFailed float64) {
		r, err := testutil.GetCounterMetricValue(finalizersRecoveredTotal)
		assert.NoError(t, err)
		s, err := testutil.GetCounterMetricValue(finalizersRecoveryScheduledTotal)
		assert.NoError(t, err)
		f, err := testutil.GetCounterMetricValue(serviceFinalizerRemoveFailedTotal)
		assert.NoError(t, err)
		return r, s, f
	}

	deleting := metav1.NewTime(time.Now())
	svcScheduled := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: "svc-with-azure", Namespace: "ns", UID: types.UID("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"),
			DeletionTimestamp: &deleting, Finalizers: []string{ServiceGatewayServiceCleanupFinalizer},
		},
		Spec: v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
	}

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	dt := newProviderDiffTracker(t, ctrl, fake.NewSimpleClientset(svcScheduled))

	t.Run("a Service left to the diff counts as scheduled, not recovered", func(t *testing.T) {
		r0, s0, _ := read()
		// Its LoadBalancer still exists in Azure, so recovery must defer to the diff.
		recoverStuckFinalizers(context.Background(), dt,
			&v1.ServiceList{Items: []v1.Service{*svcScheduled}}, nil, nil,
			utilsets.NewString(ServiceName(svcScheduled)), utilsets.NewString())
		r1, s1, _ := read()
		assert.Equal(t, float64(0), r1-r0, "the finalizer is still on the Service; it was not recovered")
		assert.Equal(t, float64(1), s1-s0, "handing it to the diff must be counted as scheduled work")
	})

	t.Run("a failed direct removal is counted", func(t *testing.T) {
		kube := fake.NewSimpleClientset(svcScheduled)
		kube.PrependReactor("update", "services", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewInternalError(fmt.Errorf("transient apiserver failure"))
		})
		failing := newProviderDiffTracker(t, ctrl, kube)

		r0, s0, f0 := read()
		// No Azure resource anywhere, so recovery takes the direct-removal path -- which fails.
		pending := recoverStuckFinalizers(context.Background(), failing,
			&v1.ServiceList{Items: []v1.Service{*svcScheduled}}, nil, nil,
			utilsets.NewString(), utilsets.NewString())
		r1, s1, f1 := read()
		assert.Equal(t, float64(1), f1-f0, "a failed Service finalizer removal must be counted")
		assert.Equal(t, float64(1), s1-s0, "the failed removal remains scheduled for retry")
		assert.Equal(t, float64(0), r1-r0, "a failed removal must not be reported as a recovery")
		assert.Equal(t, []v1.ObjectReference{{Namespace: svcScheduled.Namespace, Name: svcScheduled.Name, UID: svcScheduled.UID}}, pending)
	})
}

func TestInitializeFromCluster_RetriesServiceFinalizersWithoutBlockingStartup(t *testing.T) {
	for _, tt := range []struct {
		name        string
		verb        string
		stopUpdater bool
		cancel      bool
	}{
		{name: "GET recovers", verb: "get"},
		{name: "UPDATE recovers", verb: "update"},
		{name: "updater stops during retry", verb: "update", stopUpdater: true},
		{name: "runtime context is cancelled", verb: "get", cancel: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mockFactory := mock_azclient.NewMockClientFactory(ctrl)
			mockSGW := mock_servicegatewayclient.NewMockInterface(ctrl)
			mockLB := mock_loadbalancerclient.NewMockInterface(ctrl)
			mockNAT := mock_natgatewayclient.NewMockInterface(ctrl)
			mockPIP := mock_publicipaddressclient.NewMockInterface(ctrl)
			mockNSG := mock_securitygroupclient.NewMockInterface(ctrl)
			mockFactory.EXPECT().GetSecurityGroupClient().Return(mockNSG).AnyTimes()
			mockNSG.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()

			mockFactory.EXPECT().GetServiceGatewayClient().Return(mockSGW).AnyTimes()
			mockFactory.EXPECT().GetLoadBalancerClient().Return(mockLB).AnyTimes()
			mockFactory.EXPECT().GetNatGatewayClient().Return(mockNAT).AnyTimes()
			mockFactory.EXPECT().GetPublicIPAddressClient().Return(mockPIP).AnyTimes()
			mockSGW.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return(nil, nil).AnyTimes()
			mockSGW.EXPECT().GetAddressLocations(gomock.Any(), "rg", "sgw").Return(nil, nil).AnyTimes()
			mockSGW.EXPECT().UpdateAddressLocations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			mockLB.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()
			mockNAT.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()
			mockPIP.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()

			svc := &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns", Name: "retyped", UID: "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa",
					Finalizers: []string{ServiceGatewayServiceCleanupFinalizer, "service.kubernetes.io/load-balancer-cleanup", "example.com/keep"},
				},
				Spec: v1.ServiceSpec{Type: v1.ServiceTypeClusterIP},
			}
			kube := fake.NewSimpleClientset(svc)
			var available atomic.Bool
			var failed atomic.Int32
			releaseRetry := make(chan struct{})
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseRetry) }) }
			defer release()
			kube.PrependReactor(tt.verb, "services", func(_ k8stesting.Action) (bool, runtime.Object, error) {
				if !available.Load() {
					calls := failed.Add(1)
					if tt.stopUpdater && calls > int32(finalizerRetryBackoff.Steps) {
						<-releaseRetry
					}
					return true, nil, apierrors.NewServiceUnavailable("apiserver unavailable")
				}
				return false, nil, nil
			})

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			dt, err := InitializeFromCluster(ctx, testConfig(), mockFactory, mockFactory, &nsgTestCloud{}, kube)
			if !assert.NoError(t, err) || !assert.NotNil(t, dt) {
				return
			}
			t.Cleanup(func() {
				available.Store(true)
				cancel()
				dt.serviceUpdater.Stop()
				dt.locationsUpdater.Stop()
			})
			assert.True(t, dt.InitialSyncDone)
			assert.GreaterOrEqual(t, failed.Load(), int32(finalizerRetryBackoff.Steps))
			got, err := kube.Tracker().Get(v1.SchemeGroupVersion.WithResource("services"), "ns", "retyped")
			if !assert.NoError(t, err) {
				return
			}
			assert.Contains(t, got.(*v1.Service).Finalizers, ServiceGatewayServiceCleanupFinalizer)

			if tt.stopUpdater || tt.cancel {
				if !assert.Eventually(t, func() bool {
					return failed.Load() > int32(finalizerRetryBackoff.Steps)
				}, 3*time.Second, 5*time.Millisecond) {
					return
				}
				if tt.cancel {
					cancel()
				}
				stopped := make(chan struct{})
				go func() {
					dt.serviceUpdater.Stop()
					close(stopped)
				}()
				if tt.stopUpdater {
					select {
					case <-dt.serviceUpdater.ctx.Done():
					case <-time.After(time.Second):
						t.Fatal("Stop did not cancel its context")
					}
					select {
					case <-stopped:
						t.Error("Stop returned before its finalizer retry exited")
					case <-time.After(100 * time.Millisecond):
					}
					release()
				}
				select {
				case <-stopped:
				case <-time.After(time.Second):
					t.Fatal("stopping the updater did not stop its finalizer retry")
				}
				calls := failed.Load()
				time.Sleep(200 * time.Millisecond)
				assert.Equal(t, calls, failed.Load(), "cleanup must not issue requests after Stop returns")
				return
			}

			available.Store(true)
			assert.Eventually(t, func() bool {
				got, err := kube.CoreV1().Services("ns").Get(ctx, "retyped", metav1.GetOptions{})
				return err == nil && len(got.Finalizers) == 1 && got.Finalizers[0] == "example.com/keep"
			}, 5*time.Second, 10*time.Millisecond, "cleanup must recover without a restart or another Service event")
		})
	}
}

// TestRecoverStuckFinalizers_RecoversServiceRetypedAwayFromLoadBalancer pins that recovery keys on
// our finalizer rather than spec.type. A LoadBalancer switched to ClusterIP and then deleted still
// needs its finalizer stripped; gating on the type skips it on every restart, so the namespace stays
// Terminating. The LoadBalancer case is the control.
func TestRecoverStuckFinalizers_RecoversServiceRetypedAwayFromLoadBalancer(t *testing.T) {
	delTime := metav1.Now()
	newStuck := func(name, uid string, svcType v1.ServiceType) *v1.Service {
		return &v1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: "default", UID: types.UID(uid),
				DeletionTimestamp: &delTime,
				Finalizers:        []string{ServiceGatewayServiceCleanupFinalizer},
			},
			Spec: v1.ServiceSpec{Type: svcType},
		}
	}
	retyped := newStuck("was-lb", "uid-retyped", v1.ServiceTypeClusterIP)
	stillLB := newStuck("still-lb", "uid-lb", v1.ServiceTypeLoadBalancer)

	kube := fake.NewSimpleClientset(retyped, stillLB)
	dt := newTestDiffTracker()
	dt.kubeClient = kube
	services := &v1.ServiceList{Items: []v1.Service{*retyped, *stillLB}}

	// No Azure resource exists for either, so recovery should strip both finalizers directly.
	recoverStuckFinalizers(context.Background(), dt, services, nil, nil, utilsets.NewString(), nil)

	got, err := kube.CoreV1().Services("default").Get(context.Background(), "was-lb", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.False(t, hasServiceGatewayFinalizer(got),
		"a Terminating Service retyped away from LoadBalancer must still have its finalizer recovered, or its namespace never deletes")

	gotLB, err := kube.CoreV1().Services("default").Get(context.Background(), "still-lb", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.False(t, hasServiceGatewayFinalizer(gotLB), "control: a LoadBalancer Service recovers as before")
}

// TestRecoverStuckFinalizers_RecoversAliveServiceRetypedAwayFromLoadBalancer pins that a live Service
// retyped away from LoadBalancer, or claimed by another LoadBalancerClass, is recovered too. It is not desired, so without this its finalizer,
// added by a create the CCM never finished, is only released after it is deleted and the CCM restarts.
// A live LoadBalancer Service is the control: its finalizer is owned by the normal lifecycle.
func TestRecoverStuckFinalizers_RecoversAliveServiceRetypedAwayFromLoadBalancer(t *testing.T) {
	newLive := func(name, uid string, svcType v1.ServiceType) *v1.Service {
		return &v1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: "default", UID: types.UID(uid),
				Finalizers: []string{ServiceGatewayServiceCleanupFinalizer},
			},
			Spec: v1.ServiceSpec{Type: svcType},
		}
	}
	retyped := newLive("retyped", "uid-retyped", v1.ServiceTypeClusterIP)
	retypedWithLB := newLive("retyped-lb", "uid-retyped-lb", v1.ServiceTypeClusterIP)
	foreignClass := newLive("foreign-class", "uid-foreign-class", v1.ServiceTypeLoadBalancer)
	foreignClass.Spec.LoadBalancerClass = ptr.To("example.com/other-controller")
	liveLB := newLive("live-lb", "uid-live-lb", v1.ServiceTypeLoadBalancer)

	kube := fake.NewSimpleClientset(retyped, retypedWithLB, foreignClass, liveLB)
	dt := newTestDiffTracker()
	dt.kubeClient = kube
	services := &v1.ServiceList{Items: []v1.Service{*retyped, *retypedWithLB, *foreignClass, *liveLB}}

	pending := recoverStuckFinalizers(context.Background(), dt, services, nil, nil, utilsets.NewString(ServiceName(retypedWithLB)), nil)
	assert.Empty(t, pending, "existing Azure resources must stay on the normal cleanup path")

	get := func(name string) *v1.Service {
		svc, err := kube.CoreV1().Services("default").Get(context.Background(), name, metav1.GetOptions{})
		assert.NoError(t, err)
		return svc
	}
	assert.False(t, hasServiceGatewayFinalizer(get("retyped")), "a retyped Service with no Azure resource must be released")
	assert.True(t, hasServiceGatewayFinalizer(get("retyped-lb")), "the finalizer anchors the cleanup of an existing load balancer")
	assert.Contains(t, dt.recoveredServiceFinalizers, ServiceName(retypedWithLB))
	assert.False(t, hasServiceGatewayFinalizer(get("foreign-class")), "a Service claimed by another LoadBalancerClass is not desired either")
	assert.True(t, hasServiceGatewayFinalizer(get("live-lb")), "control: a live LoadBalancer Service is not recovered")
	assert.NotContains(t, dt.recoveredServiceFinalizers, ServiceName(liveLB))
}

// TestProcessK8sServices_ExcludesServicesNotOwnedByServiceGateway pins that ownership is decided
// where desired state is built. A Service claimed by another LoadBalancerClass, or one admission
// rejects, is neither an addition nor a removal once its LoadBalancer already exists, so admitting
// it here would keep it synced forever. The ordinary Service is the control.
func TestProcessK8sServices_ExcludesServicesNotOwnedByServiceGateway(t *testing.T) {
	newLB := func(name, uid string, mutate func(*v1.Service)) *v1.Service {
		svc := &v1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(uid)},
			Spec: v1.ServiceSpec{
				Type:  v1.ServiceTypeLoadBalancer,
				Ports: []v1.ServicePort{{Port: 80, Protocol: v1.ProtocolTCP}},
			},
		}
		if mutate != nil {
			mutate(svc)
		}
		return svc
	}

	owned := newLB("owned", "uid-owned", nil)
	foreignClass := newLB("foreign", "uid-foreign", func(s *v1.Service) {
		s.Spec.LoadBalancerClass = ptr.To("example.com/other-controller")
	})
	internal := newLB("internal", "uid-internal", func(s *v1.Service) {
		s.Annotations = map[string]string{consts.ServiceAnnotationLoadBalancerInternal: "true"}
	})

	kube := fake.NewSimpleClientset(owned, foreignClass, internal)
	k8s := &K8sState{Services: utilsets.NewString(), Egresses: utilsets.NewString(), Nodes: map[string]Node{}}

	_, serviceNameToService, err := processK8sServices(context.Background(), kube, k8s)
	assert.NoError(t, err)

	assert.True(t, k8s.Services.Has(inboundServiceName("uid-owned")), "control: a Service ServiceGateway owns must stay desired")
	assert.Contains(t, serviceNameToService, inboundServiceName("uid-owned"))

	assert.False(t, k8s.Services.Has(inboundServiceName("uid-foreign")),
		"a Service claimed by another LoadBalancerClass must not be desired, or ServiceGateway keeps syncing it forever")

	// An admission rejection is a mutated spec on a Service that may already be serving. Excluding
	// it would make the diff read it as removed and destroy its live LoadBalancer and Public IP on
	// the next restart, which is not what the runtime path does with the same Service.
	assert.True(t, k8s.Services.Has(inboundServiceName("uid-internal")),
		"a Service inbound admission rejects must stay desired so its live Azure resources are not deleted")
	assert.Contains(t, serviceNameToService, inboundServiceName("uid-internal"),
		"reconcileServices needs the Service object to re-apply admission and decline to provision it")
}

// TestProcessK8sServices_ForeignServiceBecomesRemoval pins that an existing LoadBalancer for a
// Service that is no longer ours is relinquished by the diff rather than kept in sync.
func TestProcessK8sServices_ForeignServiceBecomesRemoval(t *testing.T) {
	foreign := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "foreign", Namespace: "default", UID: types.UID("uid-foreign")},
		Spec: v1.ServiceSpec{
			Type:              v1.ServiceTypeLoadBalancer,
			LoadBalancerClass: ptr.To("example.com/other-controller"),
			Ports:             []v1.ServicePort{{Port: 80, Protocol: v1.ProtocolTCP}},
		},
	}
	kube := fake.NewSimpleClientset(foreign)

	dt := newTestDiffTracker()
	// A LoadBalancer from before the class was set.
	dt.NRPResources.LoadBalancers.Insert("uid-foreign")

	_, _, err := processK8sServices(context.Background(), kube, &dt.K8sResources)
	assert.NoError(t, err)

	sync := dt.GetSyncLoadBalancerServices()
	assert.True(t, sync.Removals.Has("uid-foreign"),
		"a ServiceGateway LoadBalancer for a Service now owned by another controller must be relinquished")
	assert.False(t, sync.Additions.Has("uid-foreign"), "it must not be re-provisioned either")
}

// TestFetchServiceGatewayServices_MatchesServiceTypeCaseInsensitively pins how NRP service types are
// parsed. A service dropped here is absent from NRPState while still present in Azure, which is what
// scheduleOrphanedResourceDeletions treats as an orphan, so an unrecognized type costs the live
// resource. Canonical names must match the service type; unknown or inconsistent data fails
// initialization rather than proceeding on a partial view.
func TestFetchServiceGatewayServices_MatchesServiceTypeCaseInsensitively(t *testing.T) {
	svc := func(name, serviceType string) *armnetwork.ServiceGatewayService {
		return &armnetwork.ServiceGatewayService{
			Name:       ptr.To(name),
			Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{ServiceType: ptr.To(armnetwork.ServiceType(serviceType))},
		}
	}

	cases := []struct {
		name            string
		services        []*armnetwork.ServiceGatewayService
		wantLB, wantNAT []string
		wantErr         bool
	}{
		{"canonical", []*armnetwork.ServiceGatewayService{svc("svc-lb", "Inbound"), svc("svc-natgw", "Outbound")},
			[]string{"svc-lb"}, []string{"svc-natgw"}, false},
		{"lowercase type", []*armnetwork.ServiceGatewayService{svc("svc-lb", "inbound"), svc("svc-natgw", "outbound")},
			[]string{"svc-lb"}, []string{"svc-natgw"}, false},
		{"mixed case name", []*armnetwork.ServiceGatewayService{svc("SVC-LB", "Inbound"), svc("SVC-NATGW", "Outbound")},
			[]string{"svc-lb"}, []string{"svc-natgw"}, false},
		{"ambiguous non-default type", []*armnetwork.ServiceGatewayService{svc("svc-lb", "InboundOutbound")},
			nil, nil, true},
		{"wrong name kind", []*armnetwork.ServiceGatewayService{svc("svc-lb", "Outbound")},
			nil, nil, true},
		{"old name is unsupported", []*armnetwork.ServiceGatewayService{svc("old-name", "Inbound")},
			nil, nil, true},
		{"combined RP default remains protected", []*armnetwork.ServiceGatewayService{svc(DefaultOutboundNATGatewayName, "InboundOutbound")},
			[]string{DefaultOutboundNATGatewayName}, nil, false},
		{"unknown type fails initialization", []*armnetwork.ServiceGatewayService{svc("weird", "Sideways")},
			nil, nil, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			mockFactory := mock_azclient.NewMockClientFactory(ctrl)
			mockSGW := mock_servicegatewayclient.NewMockInterface(ctrl)
			mockFactory.EXPECT().GetServiceGatewayClient().Return(mockSGW).AnyTimes()
			mockSGW.EXPECT().GetServices(gomock.Any(), gomock.Any(), gomock.Any()).Return(tc.services, nil).AnyTimes()

			nrp := &NRPState{LoadBalancers: utilsets.NewString(), NATGateways: utilsets.NewString()}
			err := fetchServiceGatewayServices(context.Background(), testConfig(), mockFactory, nrp)

			if tc.wantErr {
				assert.Error(t, err, "an unrecognized service type must not yield a silently partial NRP view")
				return
			}
			assert.NoError(t, err)
			for _, name := range tc.wantLB {
				assert.True(t, nrp.LoadBalancers.Has(name), "expected %q tracked as a LoadBalancer", name)
			}
			for _, name := range tc.wantNAT {
				assert.True(t, nrp.NATGateways.Has(name), "expected %q tracked as a NAT Gateway", name)
			}
		})
	}
}

// TestRecoverServiceExternalIPs_RetriesTransientStatusFailure pins that the one pass which recovers a
// Service's External IP retries a transient apiserver error instead of swallowing it. Nothing
// re-drives the write afterwards, so a single swallowed failure leaves the Service with an empty
// ingress until the next CCM restart even though its Azure resources exist.
func TestRecoverServiceExternalIPs_RetriesTransientStatusFailure(t *testing.T) {
	const uid = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default", UID: types.UID(uid)},
		Spec:       v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
	}

	kube := fake.NewSimpleClientset(svc)
	var attempts atomic.Int32
	kube.PrependReactor("update", "services/status", func(k8stesting.Action) (bool, runtime.Object, error) {
		if attempts.Add(1) == 1 {
			return true, nil, errors.New("apiserver unavailable")
		}
		return false, nil, nil
	})

	dt := newTestDiffTracker()
	dt.config = testConfig()
	dt.kubeClient = kube
	dt.NRPResources.LoadBalancers.Insert(inboundServiceName(uid))

	recoverServiceExternalIPs(context.Background(), dt,
		map[string]*v1.Service{inboundServiceName(uid): svc},
		map[string]*publicIPBinding{inboundServiceName(uid): {address: "20.30.40.50"}})

	assert.Greater(t, attempts.Load(), int32(1),
		"a transient failure must be retried, not swallowed")
	got, err := kube.CoreV1().Services("default").Get(context.Background(), "web", metav1.GetOptions{})
	assert.NoError(t, err)
	if assert.Len(t, got.Status.LoadBalancer.Ingress, 1, "the External IP must be recovered") {
		assert.Equal(t, "20.30.40.50", got.Status.LoadBalancer.Ingress[0].IP)
	}
}

func TestStartupPublicIPRemembersUnattachedPrefixWithoutPublishingIt(t *testing.T) {
	svc := newInboundService("partial")
	name := ServiceName(svc)
	dt := newTestDiffTracker()
	dt.config = testConfig()
	pip, _, _, err := buildInboundServiceResources(name, &InboundConfig{PIPPrefixID: testPrefixID}, dt.config)
	assert.NoError(t, err)
	pip.Properties.IPAddress = ptr.To("203.0.113.1")
	pip.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
	dt.startupPublicIPs = dt.startupInboundPublicIPs(context.Background(), map[string]*v1.Service{name: svc}, nil, []*armnetwork.PublicIPAddress{&pip})
	c := makeInboundConfig(80)
	c.PIPPrefixID = testPrefixID + "-different"
	assert.Error(t, dt.AddService(NewInboundServiceConfig(name, c)))
	assert.Nil(t, dt.pendingServiceOps[name])
	c.PIPPrefixID = ""
	if !assert.NoError(t, dt.AddService(NewInboundServiceConfig(name, c))) {
		return
	}
	op := dt.pendingServiceOps[name]
	if !assert.NotNil(t, op) {
		return
	}
	if assert.NotNil(t, op.publicIP) {
		assert.Empty(t, op.publicIP.address)
		assert.Equal(t, testPrefixID, derefString(op.publicIP.prefixID))
	}
	assert.Equal(t, StateNotStarted, op.State)
	assert.False(t, dt.NRPResources.LoadBalancers.Has(name))
}

func TestStartupRejectedAllocationStaysRejectedOnResync(t *testing.T) {
	const name = "partial-lb"
	for _, scenario := range []string{"no prefix", "different prefix", "IP tag clear", "unregistered frontend",
		"detached name", "detached address", "missing from list", "unsettled allocation", "conflicting owner", "allocation gone"} {
		t.Run(scenario, func(t *testing.T) {
			svc := nsgKubeService(name, "40.0.0.0/8")
			svc.Annotations[consts.ServiceAnnotationPIPPrefixIDDualStack[false]] = testPrefixID
			ctrl := gomock.NewController(t)
			m := newOutboundMocks(ctrl)
			lbs := mock_loadbalancerclient.NewMockInterface(ctrl)
			m.factory.EXPECT().GetLoadBalancerClient().Return(lbs).AnyTimes()
			dt := newTestDiffTracker()
			dt.config, dt.networkClientFactory, dt.kubeClient = testConfig(), m.factory, fake.NewSimpleClientset(svc)
			dt.K8sResources.Services.Insert(name)
			pip := userPIP(PublicIPName(name), "203.0.113.1")
			pip.Tags = managedResourceTags()
			inventory := []*armnetwork.PublicIPAddress{pip}
			listed := map[string]*armnetwork.LoadBalancer{}
			switch scenario {
			case "different prefix":
				pip.Properties.PublicIPPrefix = &armnetwork.SubResource{ID: ptr.To(testPrefixID + "-other")}
			case "IP tag clear":
				delete(svc.Annotations, consts.ServiceAnnotationPIPPrefixIDDualStack[false])
				svc.Annotations[consts.ServiceAnnotationIPTagsForPublicIP] = ""
				pip.Properties.IPTags = ipTagsFromMap(map[string]string{"FirstPartyUsage": "/Prod"})
			case "detached name", "unregistered frontend", "missing from list":
				delete(svc.Annotations, consts.ServiceAnnotationPIPPrefixIDDualStack[false])
				svc.Annotations[consts.ServiceAnnotationPIPNameDualStack[false]] = "different"
				switch scenario {
				case "unregistered frontend":
					attachTestPublicIP(pip, name, dt.config)
					listed[name] = servingLB(t, name, *pip.ID, dt.config)
				case "missing from list":
					svc.Finalizers = []string{ServiceGatewayServiceCleanupFinalizer}
					inventory = nil
					m.pip.EXPECT().Get(gomock.Any(), "rg", *pip.Name, nil).Return(pip, nil)
				}
			case "detached address":
				delete(svc.Annotations, consts.ServiceAnnotationPIPPrefixIDDualStack[false])
				svc.Spec.LoadBalancerIP = "203.0.113.2"
			case "unsettled allocation":
				pip.Properties.PublicIPPrefix = &armnetwork.SubResource{ID: ptr.To(testPrefixID)}
				pip.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateUpdating)
			case "conflicting owner":
				pip.Properties.PublicIPPrefix = &armnetwork.SubResource{ID: ptr.To(testPrefixID)}
				pip.Tags[consts.ServiceTagKey] = ptr.To("test/another")
			}
			services := map[string]*v1.Service{name: svc}
			dt.startupPublicIPs = dt.startupInboundPublicIPs(context.Background(), services, listed, inventory)
			dt.reconcileServices(dt.GetSyncOperations(), services)
			dt.prepareNICPolicyInitialization(services, listed, nil)
			dt.startupPublicIPs = nil
			assert.Nil(t, dt.pendingServiceOps[name])
			assert.True(t, dt.K8sResources.Services.Has(name))
			assert.False(t, dt.mayHaveNICPolicies)

			if lb := listed[name]; lb != nil {
				lbs.EXPECT().Get(gomock.Any(), "rg", name, nil).Return(lb, nil).Times(2)
			} else {
				lbs.EXPECT().Get(gomock.Any(), "rg", name, nil).Return(nil, notFoundError())
			}
			if scenario == "allocation gone" {
				m.pip.EXPECT().Get(gomock.Any(), "rg", *pip.Name, nil).Return(nil, notFoundError())
				assert.NoError(t, dt.ReconcileInboundService(svc))
				assert.NotNil(t, dt.pendingServiceOps[name])
				return
			}
			m.pip.EXPECT().Get(gomock.Any(), "rg", *pip.Name, nil).Return(pip, nil)
			assert.Error(t, dt.ReconcileInboundService(svc))
			assert.Nil(t, dt.pendingServiceOps[name])
			assert.False(t, dt.mayHaveNICPolicies)
			assert.Empty(t, dt.serviceUpdaterTrigger)
			assert.Zero(t, statusWrites(dt.kubeClient.(*fake.Clientset)))

			if scenario == "unregistered frontend" {
				delete(svc.Annotations, consts.ServiceAnnotationPIPNameDualStack[false])
				m.pip.EXPECT().Get(gomock.Any(), "rg", *pip.Name, nil).Return(pip, nil)
				assert.NoError(t, dt.ReconcileInboundService(svc))
				op := dt.pendingServiceOps[name]
				if assert.NotNil(t, op) && assert.NotNil(t, op.publicIP) {
					assert.Equal(t, StateNotStarted, op.State)
					assert.Equal(t, *pip.ID, op.publicIP.id)
				}
				svc.Annotations[consts.ServiceAnnotationPIPNameDualStack[false]] = "different"
				assert.Error(t, dt.ReconcileInboundService(svc))
			}
		})
	}
}

func TestStartupRejectedAllocationStillGetsCleanedUp(t *testing.T) {
	const name = "partial-lb"
	for _, scenario := range []string{"delete", "retype", "missing IP", "foreign owner", "replacement UID"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			svc := nsgKubeService(name, "20.0.0.0/8")
			svc.Finalizers = []string{ServiceGatewayServiceCleanupFinalizer}
			svc.Annotations[consts.ServiceAnnotationPIPPrefixIDDualStack[false]] = testPrefixID
			pip := userPIP(PublicIPName(name), "203.0.113.1")
			pip.Tags = managedResourceTags()
			pip.Etag = ptr.To("current")
			if scenario == "foreign owner" {
				pip.Tags[consts.ServiceTagKey] = ptr.To("other/service")
			}
			dt := newTestDiffTracker()
			dt.config = testConfig()
			dt.K8sResources.Services.Insert(name)
			services := map[string]*v1.Service{name: svc}
			dt.startupPublicIPs = dt.startupInboundPublicIPs(ctx, services, nil, []*armnetwork.PublicIPAddress{pip})
			dt.reconcileServices(dt.GetSyncOperations(), services)
			dt.startupPublicIPs = nil
			assert.Empty(t, dt.pendingServiceOps)
			assert.Empty(t, dt.serviceUpdaterTrigger)

			if scenario == "retype" {
				svc.Spec.Type = v1.ServiceTypeClusterIP
			} else {
				svc.DeletionTimestamp = ptr.To(metav1.Now())
			}
			live := svc.DeepCopy()
			if scenario == "replacement UID" {
				live.UID, live.DeletionTimestamp = "replacement", nil
			}
			kube := fake.NewSimpleClientset(live)
			factory, ips := publicIPTestFactory(gomock.NewController(t))
			dt.kubeClient, dt.networkClientFactory = kube, factory
			provider := NewLoadBalancer(dt)
			assert.NoError(t, provider.EnsureLoadBalancerDeleted(ctx, "cluster", svc))
			if !assert.NotEmpty(t, dt.serviceUpdaterTrigger) {
				return
			}
			op := dt.pendingServiceOps[name]
			if !assert.NotNil(t, op) {
				return
			}
			assert.False(t, op.IsOrphan)
			assert.Equal(t, StateDeletionInProgress, op.State)
			if scenario == "missing IP" {
				ips.EXPECT().Get(gomock.Any(), "rg", *pip.Name, nil).Return(nil, notFoundError())
			} else {
				ips.EXPECT().Get(gomock.Any(), "rg", *pip.Name, nil).Return(pip, nil)
				if scenario != "foreign owner" {
					ips.EXPECT().Delete(gomock.Any(), "rg", *pip.Name).Return(nil)
				}
			}
			worker := NewServiceUpdater(ctx, dt, dt.OnServiceCreationComplete, dt.serviceUpdaterTrigger)
			defer worker.Stop()
			worker.processBatch()
			worker.wg.Wait()
			assert.False(t, dt.IsServiceTracked(name))
			assert.Zero(t, serviceLists(kube))
			after, err := kube.CoreV1().Services(live.Namespace).Get(ctx, live.Name, metav1.GetOptions{})
			if assert.NoError(t, err) {
				assert.Equal(t, live.UID, after.UID)
				assert.Equal(t, scenario == "replacement UID", hasServiceGatewayFinalizer(after))
			}
		})
	}
}

func TestStartupDetachedPublicIPSelection(t *testing.T) {
	const name = "partial-lb"
	for _, scenario := range []string{"same name", "same address", "unmarked default", "foreign default"} {
		t.Run(scenario, func(t *testing.T) {
			svc := nsgKubeService(name, "20.0.0.0/8")
			dt := newTestDiffTracker()
			dt.config = testConfig()
			pip := userPIP(PublicIPName(name), "203.0.113.1")
			pip.Tags = managedResourceTags()
			switch scenario {
			case "same name":
				svc.Annotations[consts.ServiceAnnotationPIPNameDualStack[false]] = strings.ToUpper(*pip.Name)
			case "same address":
				svc.Spec.LoadBalancerIP = *pip.Properties.IPAddress
			case "unmarked default", "foreign default":
				svc.Annotations[consts.ServiceAnnotationPIPNameDualStack[false]] = "other"
				if scenario == "unmarked default" {
					pip.Tags = nil
				} else {
					pip.Tags[consts.ServiceTagKey] = ptr.To("other/service")
				}
			}
			services := map[string]*v1.Service{name: svc}
			dt.startupPublicIPs = dt.startupInboundPublicIPs(context.Background(), services, nil, []*armnetwork.PublicIPAddress{pip})
			if scenario == "same name" || scenario == "same address" {
				binding := dt.startupPublicIPs[name]
				if assert.NotNil(t, binding) {
					assert.Empty(t, binding.address, "a detached allocation is not a serving frontend")
				}
			} else {
				assert.NotContains(t, dt.startupPublicIPs, name)
			}
			dt.K8sResources.Services.Insert(name)
			dt.reconcileServices(dt.GetSyncOperations(), services)
			if op := dt.pendingServiceOps[name]; assert.NotNil(t, op) {
				assert.Equal(t, StateNotStarted, op.State)
			}
		})
	}
}

func TestStartupAllocationEditBeforeFirstDispatch(t *testing.T) {
	const name = "pending-lb"
	for _, edit := range []string{"prefix", "selector"} {
		t.Run(edit, func(t *testing.T) {
			svc := nsgKubeService(name, "20.0.0.0/8")
			ctrl := gomock.NewController(t)
			m := newOutboundMocks(ctrl)
			lbs := mock_loadbalancerclient.NewMockInterface(ctrl)
			m.factory.EXPECT().GetLoadBalancerClient().Return(lbs).AnyTimes()
			dt := newTestDiffTracker()
			dt.config, dt.networkClientFactory = testConfig(), m.factory
			dt.K8sResources.Services.Insert(name)
			pip := userPIP(PublicIPName(name), "203.0.113.1")
			pip.Tags = managedResourceTags()
			services := map[string]*v1.Service{name: svc}
			dt.startupPublicIPs = dt.startupInboundPublicIPs(context.Background(), services, nil, []*armnetwork.PublicIPAddress{pip})
			dt.reconcileServices(dt.GetSyncOperations(), services)
			dt.startupPublicIPs = nil
			op := dt.pendingServiceOps[name]
			if !assert.NotNil(t, op) {
				return
			}
			accepted := op.Config.InboundConfig
			if edit == "prefix" {
				svc.Annotations[consts.ServiceAnnotationPIPPrefixIDDualStack[false]] = testPrefixID
			} else {
				svc.Annotations[consts.ServiceAnnotationPIPNameDualStack[false]] = "other"
			}
			svc.Annotations[consts.ServiceAnnotationAllowedIPRanges] = "40.0.0.0/8"
			lbs.EXPECT().Get(gomock.Any(), "rg", name, nil).Return(nil, notFoundError()).Times(2)
			gomock.InOrder(
				m.pip.EXPECT().Get(gomock.Any(), "rg", *pip.Name, nil).Return(pip, nil),
				m.pip.EXPECT().Get(gomock.Any(), "rg", *pip.Name, nil).Return(nil, notFoundError()),
			)
			assert.Error(t, dt.ReconcileInboundService(svc))
			assert.Same(t, accepted, op.Config.InboundConfig)
			assert.NoError(t, dt.ReconcileInboundService(svc), "the request is valid once the allocation is gone")
			if edit == "prefix" {
				assert.Equal(t, testPrefixID, op.Config.InboundConfig.PIPPrefixID)
			} else {
				assert.Equal(t, "other", op.Config.InboundConfig.PIPName)
			}
			assert.Equal(t, "40.0.0.0/8", op.Config.InboundConfig.AllowedIPRanges[0].String())
		})
	}
}

func TestStartupFailedLBRequiresRepairBeforeIngress(t *testing.T) {
	const name, address = "partial-lb", "203.0.113.7"
	for _, scenario := range []string{"registered", "interrupted create", "detached reference", "resync", "different selector", "no finalizer", "wrong ingress"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			svc := nsgKubeService(name, "20.0.0.0/8")
			svc.Finalizers = []string{ServiceGatewayServiceCleanupFinalizer}
			delete(svc.Annotations, consts.ServiceAnnotationAllowedIPRanges)
			pip := userPIP(PublicIPName(name), address)
			pip.Tags = managedResourceTags()
			pip.Tags[consts.ServiceTagKey] = ptr.To(svc.Namespace + "/" + svc.Name)
			registered := scenario != "interrupted create" && scenario != "detached reference"
			switch scenario {
			case "detached reference":
				pip = userPIP("mine", address)
				svc.Spec.LoadBalancerIP = address
			case "different selector":
				svc.Annotations[consts.ServiceAnnotationPIPNameDualStack[false]] = "another"
			case "no finalizer":
				svc.Finalizers = nil
			case "wrong ingress":
				svc.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: "203.0.113.8"}}
			}
			ctrl := gomock.NewController(t)
			m := newOutboundMocks(ctrl)
			lbs := mock_loadbalancerclient.NewMockInterface(ctrl)
			m.factory.EXPECT().GetLoadBalancerClient().Return(lbs).AnyTimes()
			dt := newTestDiffTracker()
			kube := fake.NewSimpleClientset(svc)
			dt.config, dt.networkClientFactory, dt.kubeClient = testConfig(), m.factory, kube
			dt.K8sResources.Services.Insert(name)
			if registered {
				dt.NRPResources.LoadBalancers.Insert(name)
				attachTestPublicIP(pip, name, dt.config)
			}
			failed := servingLB(t, name, *pip.ID, dt.config)
			failed.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateFailed)
			services := map[string]*v1.Service{name: svc}
			listed := map[string]*armnetwork.LoadBalancer{name: failed}
			inventory := []*armnetwork.PublicIPAddress{pip}
			if scenario == "resync" {
				inventory = nil
			}
			bindings := dt.startupInboundPublicIPs(ctx, services, listed, inventory)
			dt.startupPublicIPs = bindings
			dt.reconcileServices(dt.GetSyncOperations(), services)
			dt.prepareNICPolicyInitialization(services, listed, nil)
			dt.startupPublicIPs = nil
			recoverServiceExternalIPs(ctx, dt, services, bindings)
			assert.Zero(t, statusWrites(kube))
			lbs.EXPECT().Get(gomock.Any(), "rg", name, nil).Return(failed, nil).AnyTimes()
			m.pip.EXPECT().Get(gomock.Any(), "rg", *pip.Name, nil).DoAndReturn(
				func(context.Context, string, string, *string) (*armnetwork.PublicIPAddress, error) {
					return nsgCopy(pip), nil
				}).AnyTimes()
			if scenario == "different selector" || scenario == "no finalizer" || scenario == "wrong ingress" {
				assert.Error(t, dt.ReconcileInboundService(svc))
				assert.Empty(t, dt.pendingServiceOps)
				return
			}
			if scenario == "resync" {
				assert.Empty(t, dt.pendingServiceOps)
				assert.NoError(t, dt.ReconcileInboundService(svc))
			}
			op := dt.pendingServiceOps[name]
			if !assert.NotNil(t, op) || !assert.NotNil(t, op.publicIP) {
				return
			}
			assert.Empty(t, op.publicIP.address)
			assert.Nil(t, op.LastAppliedConfig)
			assert.NotEqual(t, StateCreated, op.State)
			lbs.EXPECT().CreateOrUpdate(gomock.Any(), "rg", name, gomock.Any()).DoAndReturn(
				func(_ context.Context, _, _ string, value armnetwork.LoadBalancer) (*armnetwork.LoadBalancer, error) {
					assert.Equal(t, failed.Etag, value.Etag)
					assert.Equal(t, *pip.ID, *value.Properties.FrontendIPConfigurations[0].Properties.PublicIPAddress.ID)
					assert.Zero(t, statusWrites(kube))
					attachTestPublicIP(pip, name, dt.config)
					value.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
					return &value, nil
				})
			if !registered {
				m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil)
			}
			worker := NewServiceUpdater(ctx, dt, dt.OnServiceCreationComplete, dt.serviceUpdaterTrigger)
			defer worker.Stop()
			worker.processBatch()
			worker.wg.Wait()
			assert.Equal(t, StateCreated, op.State)
			assert.NotNil(t, op.LastAppliedConfig)
			after, err := kube.CoreV1().Services(svc.Namespace).Get(ctx, svc.Name, metav1.GetOptions{})
			assert.NoError(t, err)
			assert.Equal(t, address, ingressIP(after))
			assert.Equal(t, 1, statusWrites(kube))
		})
	}
}

func TestRecoverServiceExternalIPs_RetriesUnverifiedFrontend(t *testing.T) {
	const name, address = "svc-lb", "20.0.0.7"
	svc := newInboundService("svc")
	svc.Annotations = map[string]string{consts.ServiceAnnotationPIPNameDualStack[false]: "mine", consts.ServiceAnnotationLoadBalancerResourceGroup: "other"}
	ctrl := gomock.NewController(t)
	m := newOutboundMocks(ctrl)
	lbs := mock_loadbalancerclient.NewMockInterface(ctrl)
	m.factory.EXPECT().GetLoadBalancerClient().Return(lbs).AnyTimes()
	dt := newTestDiffTracker()
	dt.config, dt.networkClientFactory, dt.kubeClient = testConfig(), m.factory, fake.NewSimpleClientset(svc)
	dt.NRPResources.LoadBalancers.Insert(name)
	pip := userPIP("mine", address)
	pip.ID = ptr.To(publicIPAddressID("sub", "other", "mine"))
	attachTestPublicIP(pip, name, dt.config)
	lb := servingLB(t, name, *pip.ID, dt.config)
	listed := map[string]*armnetwork.LoadBalancer{name: lb}
	services := map[string]*v1.Service{name: svc}
	m.pip.EXPECT().Get(gomock.Any(), "other", "mine", nil).Return(nil, errors.New("temporary outage"))
	dt.startupPublicIPs = dt.startupInboundPublicIPs(context.Background(), services, listed, nil)
	dt.prepareNICPolicyInitialization(services, listed, nil)
	recoverServiceExternalIPs(context.Background(), dt, services, dt.startupPublicIPs)
	dt.startupPublicIPs = nil
	assert.Nil(t, dt.pendingServiceOps[name])
	assert.Zero(t, statusWrites(dt.kubeClient.(*fake.Clientset)))

	lbs.EXPECT().Get(gomock.Any(), "rg", name, nil).Return(lb, nil).AnyTimes()
	m.pip.EXPECT().Get(gomock.Any(), "other", "mine", nil).Return(pip, nil).AnyTimes()
	lbs.EXPECT().CreateOrUpdate(gomock.Any(), "rg", name, gomock.Any()).Return(lb, nil).MaxTimes(1)
	cached := svc.DeepCopy()
	cached.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: address}}
	dt.SetServiceLister(serviceListerWith(t, cached))
	assert.NoError(t, dt.ReconcileInboundService(cached))
	worker := NewServiceUpdater(context.Background(), dt, dt.OnServiceCreationComplete, dt.serviceUpdaterTrigger)
	t.Cleanup(worker.Stop)
	worker.processBatch()
	worker.wg.Wait()
	live, err := dt.kubeClient.CoreV1().Services(svc.Namespace).Get(context.Background(), svc.Name, metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, address, ingressIP(live), "an unchanged resync must restore ingress after startup could not verify it")
}

func TestRecoverServiceExternalIPs_UsesThePublicIPOfTheLoadBalancer(t *testing.T) {
	const uid = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	name := inboundServiceName(uid)
	pipID := func(rg, name string) string { return publicIPAddressID("sub", rg, name) }
	for _, tc := range []struct {
		name     string
		frontend string
		want     string
	}{
		{name: "the Public IP named after the Service", frontend: pipID("rg", PublicIPName(name)), want: "20.0.0.1"},
		{name: "a chosen Public IP in the cluster resource group", frontend: pipID("RG", "Mine"), want: "20.0.0.7"},
		{name: "a chosen Public IP in another resource group", frontend: pipID("other", "theirs"), want: "20.0.0.9"},
		{name: "no load balancer"},
		{name: "wrong subscription", frontend: publicIPAddressID("wrong", "rg", "mine")},
		{name: "malformed frontend", frontend: "mine"},
		{name: "a Public IP that cannot be read", frontend: pipID("other", "gone")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &v1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default", UID: types.UID(uid),
					// A choice the load balancer does not use must not decide the address.
					Annotations: map[string]string{consts.ServiceAnnotationPIPNameDualStack[false]: "other-choice"}},
				Spec: v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer, LoadBalancerIP: "20.0.0.99",
					Ports: []v1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(8080), Protocol: v1.ProtocolTCP}}},
			}
			kube := fake.NewSimpleClientset(svc)
			dt := newTestDiffTracker()
			dt.config = testConfig()
			dt.kubeClient = kube
			services := map[string]*v1.Service{name: svc}
			lbs := map[string]*armnetwork.LoadBalancer{}
			if tc.frontend != "" {
				lbs[name] = servingLB(t, name, tc.frontend, dt.config)
			}
			m := newOutboundMocks(gomock.NewController(t))
			dt.networkClientFactory = m.factory
			dt.NRPResources.LoadBalancers.Insert(name)
			local := []*armnetwork.PublicIPAddress{userPIP(PublicIPName(name), "20.0.0.1"), userPIP("mine", "20.0.0.7"), userPIP("theirs", "20.0.0.8")}
			local[0].Tags = managedResourceTags()
			for _, pip := range local {
				attachTestPublicIP(pip, name, dt.config)
			}
			switch tc.frontend {
			case pipID("other", "theirs"):
				external := userPIP("theirs", "20.0.0.9")
				external.ID = ptr.To(tc.frontend)
				attachTestPublicIP(external, name, dt.config)
				m.pip.EXPECT().Get(gomock.Any(), "other", "theirs", nil).Return(external, nil).Times(1)
			case pipID("other", "gone"):
				m.pip.EXPECT().Get(gomock.Any(), "other", "gone", nil).Return(nil, notFoundError()).Times(1)
			}
			bindings := dt.startupInboundPublicIPs(context.Background(), services, lbs, local)
			recoverServiceExternalIPs(context.Background(), dt, services, bindings)

			got, err := kube.CoreV1().Services("default").Get(context.Background(), "web", metav1.GetOptions{})
			assert.NoError(t, err)
			if tc.want == "" {
				assert.Empty(t, got.Status.LoadBalancer.Ingress)
				return
			}
			if assert.Len(t, got.Status.LoadBalancer.Ingress, 1) {
				assert.Equal(t, tc.want, got.Status.LoadBalancer.Ingress[0].IP)
			}
		})
	}
}

// TestScheduleOrphanedResourceDeletions_SkipsNonUUIDLoadBalancers pins the guard that keeps startup
// from deleting LoadBalancers this controller never created. Managed LoadBalancers are named after
// the Service UID, so anything else in the resource group belongs to someone else - the cluster's
// own "kubernetes" LoadBalancers among them.
func TestScheduleOrphanedResourceDeletions_SkipsNonUUIDLoadBalancers(t *testing.T) {
	const orphanUUID = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	orphanName := inboundServiceName(orphanUUID)
	dt := newTestDiffTracker()

	azureLBs := utilsets.NewString("kubernetes", "kubernetes-internal", "customer-lb", orphanUUID, orphanName)
	scheduleOrphanedResourceDeletions(dt, azureLBs, utilsets.NewString(), utilsets.NewString())

	dt.mu.Lock()
	defer dt.mu.Unlock()
	for _, name := range []string{"kubernetes", "kubernetes-internal", "customer-lb", orphanUUID} {
		_, scheduled := dt.pendingServiceOps[name]
		assert.False(t, scheduled, "%q is not a managed LoadBalancer and must never be scheduled for deletion", name)
	}
	_, scheduled := dt.pendingServiceOps[orphanName]
	assert.True(t, scheduled, "control: a canonical inbound orphan must still be collected")
}

// TestParseLocationAddresses_ReadsAddressesAndServices pins that the startup NRP snapshot is
// actually parsed. Every other test stubs the locations call out, so a parser that silently returned
// nothing would leave the diff engine comparing against an empty NRP view.
func TestParseLocationAddresses_ReadsAddressesAndServices(t *testing.T) {
	location := armnetwork.ServiceGatewayAddressLocation{
		AddressLocation: ptr.To("10.0.0.1"),
		Addresses: []*armnetwork.ServiceGatewayAddress{
			{Address: ptr.To("10.244.0.5"), Services: []*string{ptr.To("svc-a"), ptr.To("svc-b")}},
			{Address: ptr.To("10.244.0.6")},
			{Address: nil},
		},
	}

	got := parseLocationAddresses(location)

	assert.Len(t, got, 2, "addresses with no value must be skipped, the rest parsed")
	if assert.Contains(t, got, "10.244.0.5") {
		assert.True(t, got["10.244.0.5"].Services.Has("svc-a"))
		assert.True(t, got["10.244.0.5"].Services.Has("svc-b"))
	}
	if assert.Contains(t, got, "10.244.0.6") {
		assert.Zero(t, got["10.244.0.6"].Services.Len(), "an address with no services parses to an empty set")
	}
}

// TestOutboundIPFamiliesLocked_FollowsClusterAddressFamilies pins that egress families are decided
// from the cluster's Nodes. There is no outbound update path, so this decision is made once per NAT
// Gateway and cannot be corrected later; deriving it from one identity's pods would be wrong
// because a dual-stack cluster can run single-stack pods.
func TestOutboundIPFamiliesLocked_FollowsClusterAddressFamilies(t *testing.T) {
	node := func(name string, ips ...string) *v1.Node {
		addrs := make([]v1.NodeAddress, 0, len(ips))
		for _, ip := range ips {
			addrs = append(addrs, v1.NodeAddress{Type: v1.NodeInternalIP, Address: ip})
		}
		return &v1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Status:     v1.NodeStatus{Addresses: addrs},
		}
	}
	families := func(t *testing.T, nodes ...*v1.Node) []string {
		t.Helper()
		dt := newTestDiffTracker()
		if len(nodes) > 0 {
			setTestNodeLister(t, dt, nodes...)
		}
		dt.mu.Lock()
		defer dt.mu.Unlock()
		return dt.outboundIPFamiliesLocked()
	}

	assert.Equal(t, []string{"IPv4", "IPv6"},
		families(t, node("dual", "10.0.0.1", "fd00::1")),
		"a dual-stack node means IPv6 pods can exist, so the gateway needs an IPv6 public path")

	assert.Equal(t, []string{"IPv4"},
		families(t, node("v4", "10.0.0.1")),
		"an IPv4-only cluster must not be charged for an unused IPv6 address")

	assert.Equal(t, []string{"IPv4", "IPv6"},
		families(t, node("v4", "10.0.0.1"), node("dual", "10.0.0.2", "fd00::2")),
		"a mixed node pool still requires an IPv6 path for the pods that get one")

	assert.Equal(t, []string{"IPv4"}, families(t),
		"with no Node lister the safe answer is today's IPv4-only behaviour")
}

// TestClusterProvidesIPv6Locked_CachesPositiveResult pins that the Node walk happens at most once
// per process. It runs under dt.mu on the outbound create path, so repeating an O(nodes) scan for
// every new egress identity would put cluster-sized work inside the engine's global lock.
func TestClusterProvidesIPv6Locked_CachesPositiveResult(t *testing.T) {
	dualNode := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "dual"},
		Status: v1.NodeStatus{Addresses: []v1.NodeAddress{
			{Type: v1.NodeInternalIP, Address: "10.0.0.1"},
			{Type: v1.NodeInternalIP, Address: "fd00::1"},
		}},
	}

	dt := newTestDiffTracker()
	setTestNodeLister(t, dt, dualNode)

	dt.mu.Lock()
	first := dt.clusterProvidesIPv6Locked()
	dt.mu.Unlock()
	assert.True(t, first)

	// Drop the lister entirely. Without the cache the answer would flip to false.
	dt.SetNodeLister(nil)
	dt.mu.Lock()
	second := dt.clusterProvidesIPv6Locked()
	dt.mu.Unlock()
	assert.True(t, second, "an observed IPv6 cluster must not need a second Node walk")

	// CONTROL: a tracker that never saw IPv6 still answers false, so the cache is not a blanket true.
	fresh := newTestDiffTracker()
	fresh.mu.Lock()
	defer fresh.mu.Unlock()
	assert.False(t, fresh.clusterProvidesIPv6Locked())
}

// TestReconcileServices_OutboundAdditionsCarryClusterIPFamilies pins that the startup create path
// decides egress address families exactly as the runtime pod path does. Outbound has no update
// path, so a NAT Gateway created during reconciliation without them stays single-stack for its
// whole life and no restart repairs it.
//
// The startup case deliberately runs with NO Node lister, because that is production: the lister is
// published only after InitializeFromCluster returns. The seed from the Node list initialization
// already fetched is what has to carry the decision, and the unseeded case is the control that
// proves it.
func TestReconcileServices_OutboundAdditionsCarryClusterIPFamilies(t *testing.T) {
	dualNode := func() *v1.Node {
		return &v1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "dual"},
			Status: v1.NodeStatus{Addresses: []v1.NodeAddress{
				{Type: v1.NodeInternalIP, Address: "10.0.0.1"},
				{Type: v1.NodeInternalIP, Address: "fd00::1"},
			}},
		}
	}
	dualNodeIPs := map[string][]string{"dual": {"10.0.0.1", "fd00::1"}}

	const serviceName = "team-egress"

	familiesOf := func(t *testing.T, dt *DiffTracker) (families []string, natHasV6 bool, pipCount int) {
		t.Helper()
		dt.mu.Lock()
		op := dt.pendingServiceOps[serviceName]
		dt.mu.Unlock()
		if op == nil {
			t.Fatalf("no pending service operation was created")
		}
		if op.Config.OutboundConfig != nil {
			families = op.Config.OutboundConfig.IPFamilies
		}
		pips, nat, _ := buildOutboundServiceResources(serviceName, op.Config.OutboundConfig, dt.config)
		return families, len(nat.Properties.PublicIPAddressesV6) > 0, len(pips)
	}

	startupReconcile := func(dt *DiffTracker) {
		dt.reconcileServices(&SyncDiffTrackerReturnType{
			LoadBalancerUpdates: SyncServicesReturnType{
				Additions: utilsets.NewString(), Removals: utilsets.NewString(),
			},
			NATGatewayUpdates: SyncServicesReturnType{
				Additions: utilsets.NewString(serviceName), Removals: utilsets.NewString(),
			},
		}, map[string]*v1.Service{})
	}

	// Reference: the runtime pod path, which does have a Node lister.
	runtimeTracker := newTestDiffTracker()
	setTestNodeLister(t, runtimeTracker, dualNode())
	runtimeTracker.addPod(serviceName, "ns/pod-1", "pod-uid-1", "loc-1", "10.244.0.5")
	runtimeFamilies, runtimeHasV6, runtimePIPs := familiesOf(t, runtimeTracker)

	assert.Equal(t, []string{"IPv4", "IPv6"}, runtimeFamilies)
	assert.True(t, runtimeHasV6)
	assert.Equal(t, 2, runtimePIPs)

	// Startup, as production runs it: no Node lister, families carried by the seed.
	seeded := newTestDiffTracker()
	seeded.seedClusterAddressFamilies(dualNodeIPs)
	startupReconcile(seeded)
	seededFamilies, seededHasV6, seededPIPs := familiesOf(t, seeded)

	assert.Equal(t, runtimeFamilies, seededFamilies,
		"startup reconciliation must derive the same families as the pod path")
	assert.Equal(t, runtimeHasV6, seededHasV6,
		"a NAT Gateway created at startup must get the same IPv6 public path")
	assert.Equal(t, runtimePIPs, seededPIPs,
		"a NAT Gateway created at startup must get the same Public IPs")

	// CONTROL: without the seed the same call sees no Nodes at all and falls back to IPv4-only, so
	// the assertions above are carried by the seed and not by an unrelated default.
	unseeded := newTestDiffTracker()
	startupReconcile(unseeded)
	unseededFamilies, unseededHasV6, unseededPIPs := familiesOf(t, unseeded)

	assert.Equal(t, []string{"IPv4"}, unseededFamilies)
	assert.False(t, unseededHasV6)
	assert.Equal(t, 1, unseededPIPs)
}

// TestSeedClusterAddressFamilies_OnlyIPv6NodeAddressesCount pins the seed's parsing: an IPv4-only
// cluster must not be charged for an IPv6 address, and an IPv4-mapped IPv6 form is not IPv6.
func TestSeedClusterAddressFamilies_OnlyIPv6NodeAddressesCount(t *testing.T) {
	seeded := func(nodeIPs map[string][]string) bool {
		dt := newTestDiffTracker()
		dt.seedClusterAddressFamilies(nodeIPs)
		return dt.clusterHasIPv6.Load()
	}

	assert.True(t, seeded(map[string][]string{"a": {"10.0.0.1"}, "b": {"10.0.0.2", "fd00::2"}}),
		"one dual-stack node in a mixed pool still means IPv6 pods can exist")
	assert.False(t, seeded(map[string][]string{"a": {"10.0.0.1"}, "b": {"10.0.0.2"}}),
		"an IPv4-only cluster must not be charged for an unused IPv6 address")
	assert.False(t, seeded(map[string][]string{"a": {"::ffff:10.0.0.1"}}),
		"an IPv4-mapped address is an IPv4 address")
	assert.False(t, seeded(map[string][]string{"a": {"not-an-ip"}}))
	assert.False(t, seeded(nil))
}

func TestInitializeFromCluster_RecoveryRetryDoesNotSkipInitialSync(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mockFactory := mock_azclient.NewMockClientFactory(ctrl)
	mockSGW := mock_servicegatewayclient.NewMockInterface(ctrl)
	mockLB := mock_loadbalancerclient.NewMockInterface(ctrl)
	mockNAT := mock_natgatewayclient.NewMockInterface(ctrl)
	mockPIP := mock_publicipaddressclient.NewMockInterface(ctrl)
	mockNSG := mock_securitygroupclient.NewMockInterface(ctrl)
	mockFactory.EXPECT().GetSecurityGroupClient().Return(mockNSG).AnyTimes()
	mockNSG.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()
	mockFactory.EXPECT().GetServiceGatewayClient().Return(mockSGW).AnyTimes()
	mockFactory.EXPECT().GetLoadBalancerClient().Return(mockLB).AnyTimes()
	mockFactory.EXPECT().GetNatGatewayClient().Return(mockNAT).AnyTimes()
	mockFactory.EXPECT().GetPublicIPAddressClient().Return(mockPIP).AnyTimes()
	mockSGW.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return(nil, nil).AnyTimes()
	mockSGW.EXPECT().GetAddressLocations(gomock.Any(), "rg", "sgw").Return(nil, nil).AnyTimes()
	mockSGW.EXPECT().UpdateAddressLocations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	mockSGW.EXPECT().UpdateServices(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	mockLB.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()
	mockNAT.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()
	mockPIP.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()

	pod := unlabelledFinalizerPod(nil, "uid-p")
	kube := fake.NewSimpleClientset(pod)
	failed := false
	kube.PrependReactor("update", "pods", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		if !failed {
			failed = true
			return true, nil, apierrors.NewServiceUnavailable("apiserver busy")
		}
		return false, nil, nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dt, err := InitializeFromCluster(ctx, testConfig(), mockFactory, mockFactory, &nsgTestCloud{}, kube)
	assert.NoError(t, err)
	if dt == nil {
		t.Fatal("InitializeFromCluster returned no tracker")
	}
	got, err := kube.CoreV1().Pods("ns").Get(ctx, "p", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.NotContains(t, got.Finalizers, ServiceGatewayPodCleanupFinalizer,
		"the retried release completes during the initial sync")
	assert.Contains(t, got.Finalizers, "example.com/keep")
	assert.Zero(t, atomic.LoadInt32(&dt.pendingUpdaterTriggers))
	dt.mu.Lock()
	assert.Empty(t, dt.pendingPodDeletions)
	dt.mu.Unlock()
}

func TestInitializeFromClusterRetainsServingServiceAfterRejectedUpdate(t *testing.T) {
	const serviceUID = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const location, podA, podB = "10.0.0.1", "10.244.0.10", "10.244.0.11"
	for _, scenario := range []struct {
		name        string
		rejection   string
		restart     bool
		changedPort bool
	}{
		{name: "supported restart", restart: true},
		{name: "rejected affinity without restart", rejection: "UnsupportedSessionAffinity"},
		{name: "rejected affinity after restart", rejection: "UnsupportedSessionAffinity", restart: true},
		{name: "rejected port change after restart", rejection: "UnsupportedSessionAffinity", restart: true, changedPort: true},
		{name: "invalid sources after restart", rejection: consts.ServiceGatewayInvalidSourceRangesReason, restart: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			ctrl := gomock.NewController(t)
			m := newOutboundMocks(ctrl)
			lbs := mock_loadbalancerclient.NewMockInterface(ctrl)
			nsgs := mock_securitygroupclient.NewMockInterface(ctrl)
			m.factory.EXPECT().GetLoadBalancerClient().Return(lbs).AnyTimes()
			m.factory.EXPECT().GetSecurityGroupClient().Return(nsgs).AnyTimes()
			nsgs.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()

			service := newInboundService(serviceUID)
			service.Spec.SessionAffinity = v1.ServiceAffinityNone
			service.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol}
			service.Spec.Ports[0].TargetPort = intstr.FromInt32(8080)
			service.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: "203.0.113.10"}}
			identity := ServiceName(service)
			node := &v1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "node"},
				Status:     v1.NodeStatus{Addresses: []v1.NodeAddress{{Type: v1.NodeInternalIP, Address: location}}},
			}
			endpoint := func(address string) discoveryv1.Endpoint {
				return discoveryv1.Endpoint{
					Addresses: []string{address}, NodeName: ptr.To(node.Name),
					Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)},
				}
			}
			slice := newServiceOwnedEndpointSlice("backends", service.Namespace, serviceUID,
				discoveryv1.AddressTypeIPv4, []discoveryv1.Endpoint{endpoint(podA)})
			slice.Labels = map[string]string{discoveryv1.LabelServiceName: service.Name}
			slice.OwnerReferences[0].Name = service.Name
			slice.ResourceVersion = "1"
			kube := fake.NewSimpleClientset(service, node, slice)
			accepted, err := AdmitInboundService(service)
			if !assert.NoError(t, err) {
				return
			}
			pip, lb, _, err := buildInboundServiceResources(identity, accepted, testConfig())
			if !assert.NoError(t, err) {
				return
			}
			lb.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
			pip.Properties.IPAddress = ptr.To("203.0.113.10")
			attachTestPublicIP(&pip, identity, testConfig())
			m.sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return([]*armnetwork.ServiceGatewayService{{
				Name: ptr.To(identity), Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{
					ServiceType: ptr.To(armnetwork.ServiceTypeInbound),
				},
			}}, nil).AnyTimes()
			m.sgw.EXPECT().GetAddressLocations(gomock.Any(), "rg", "sgw").Return(
				[]*armnetwork.ServiceGatewayAddressLocationResponse{{
					AddressLocation: ptr.To(location),
					Addresses: []*armnetwork.ServiceGatewayAddress{{
						Address: ptr.To(podA), Services: []*string{ptr.To(identity)},
					}},
				}}, nil).AnyTimes()
			lbs.EXPECT().List(gomock.Any(), "rg").Return([]*armnetwork.LoadBalancer{&lb}, nil).AnyTimes()
			m.nat.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()
			m.pip.EXPECT().List(gomock.Any(), "rg").Return([]*armnetwork.PublicIPAddress{&pip}, nil).AnyTimes()
			var lbWrites atomic.Int32
			lbs.EXPECT().CreateOrUpdate(gomock.Any(), "rg", identity, gomock.Any()).
				DoAndReturn(func(context.Context, string, string, armnetwork.LoadBalancer) (*armnetwork.LoadBalancer, error) {
					lbWrites.Add(1)
					return nil, fmt.Errorf("a rejected update must not rewrite the serving LB")
				}).AnyTimes()
			var publishedB atomic.Bool
			m.sgw.EXPECT().UpdateAddressLocations(gomock.Any(), "rg", "sgw", gomock.Any()).
				DoAndReturn(func(_ context.Context, _, _ string, request armnetwork.ServiceGatewayUpdateAddressLocationsRequest) error {
					for _, entry := range request.AddressLocations {
						for _, address := range entry.Addresses {
							if ptr.Deref(address.Address, "") == podB {
								for _, ref := range address.Services {
									if ptr.Deref(ref, "") == identity {
										publishedB.Store(true)
									}
								}
							}
						}
					}
					return nil
				}).AnyTimes()
			initialize := func() *DiffTracker {
				tracker, initErr := InitializeFromCluster(ctx, testConfig(), m.factory, m.factory, &nsgTestCloud{}, kube)
				if !assert.NoError(t, initErr) || !assert.NotNil(t, tracker) {
					t.FailNow()
				}
				cleanupOnError(tracker)
				setTestNodeLister(t, tracker, node)
				assert.True(t, tracker.InitialSyncDone)
				assert.True(t, tracker.NRPResources.Locations[location].Addresses[podA].Services.Has(identity))
				return tracker
			}
			tracker := initialize()
			originalOperation := tracker.pendingServiceOps[identity]
			assert.NotNil(t, originalOperation)
			if scenario.rejection != "" {
				service = service.DeepCopy()
				if scenario.rejection == consts.ServiceGatewayInvalidSourceRangesReason {
					service.Annotations = map[string]string{consts.ServiceAnnotationAllowedIPRanges: "not-an-address"}
				} else {
					service.Spec.SessionAffinity = v1.ServiceAffinityClientIP
				}
				if scenario.changedPort {
					service.Spec.Ports[0].TargetPort = intstr.FromInt32(9090)
				}
				_, err = kube.CoreV1().Services(service.Namespace).Update(ctx, service, metav1.UpdateOptions{})
				assert.NoError(t, err)
				var rejected *InboundConfigValidationError
				if assert.ErrorAs(t, tracker.ReconcileInboundService(service), &rejected) {
					assert.Equal(t, scenario.rejection, rejected.Reason)
				}
				assert.Same(t, originalOperation, tracker.pendingServiceOps[identity])
			}
			if scenario.restart {
				tracker = initialize()
			}
			if scenario.rejection != "" {
				var rejected *InboundConfigValidationError
				if assert.ErrorAs(t, tracker.ReconcileInboundService(service), &rejected) {
					assert.Equal(t, scenario.rejection, rejected.Reason)
				}
			}
			if op := tracker.pendingServiceOps[identity]; assert.NotNil(t, op) {
				assert.Equal(t, StateCreated, op.State)
				assert.Equal(t, accepted.FrontendPorts, op.Config.InboundConfig.FrontendPorts)
				assert.Equal(t, accepted.BackendPorts, op.Config.InboundConfig.BackendPorts)
				assert.Nil(t, op.Config.InboundConfig.AllowedIPRanges)
				if scenario.rejection != "" && scenario.restart {
					if assert.NotNil(t, op.LastAppliedConfig) {
						assert.Equal(t, accepted.BackendPorts, op.LastAppliedConfig.InboundConfig.BackendPorts)
					}
				}
			}
			worker := &LocationsUpdater{diffTracker: tracker, ctx: ctx, logger: tracker.logger}
			withB := slice.DeepCopy()
			withB.ResourceVersion = "2"
			withB.Endpoints = append(withB.Endpoints, endpoint(podB))
			_, err = kube.DiscoveryV1().EndpointSlices(service.Namespace).Update(ctx, withB, metav1.UpdateOptions{})
			assert.NoError(t, err)
			tracker.ReconcileEndpointSlice(slice, withB)
			worker.process(ctx)
			assert.True(t, tracker.NRPResources.Locations[location].Addresses[podA].Services.Has(identity))
			assert.True(t, tracker.NRPResources.Locations[location].Addresses[podB].Services.Has(identity),
				"the serving LB must publish replacement Pod B despite a rejected spec")

			onlyB := withB.DeepCopy()
			onlyB.ResourceVersion = "3"
			onlyB.Endpoints = []discoveryv1.Endpoint{endpoint(podB)}
			_, err = kube.DiscoveryV1().EndpointSlices(service.Namespace).Update(ctx, onlyB, metav1.UpdateOptions{})
			assert.NoError(t, err)
			tracker.ReconcileEndpointSlice(withB, onlyB)
			worker.process(ctx)
			assert.False(t, tracker.NRPResources.Locations[location].Addresses[podA].Services.Has(identity))
			assert.True(t, tracker.NRPResources.Locations[location].Addresses[podB].Services.Has(identity),
				"withdrawing A must not leave the serving LB without its ready replacement")
			assert.True(t, publishedB.Load(), "B must reach the actual SGW update request")
			assert.True(t, tracker.NRPResources.LoadBalancers.Has(identity))
			assert.Zero(t, lbWrites.Load())
			if scenario.changedPort {
				service.Spec.SessionAffinity = v1.ServiceAffinityNone
				assert.NoError(t, tracker.ReconcileInboundService(service))
				op := tracker.pendingServiceOps[identity]
				assert.Equal(t, StateUpdateInProgress, op.State)
				assert.Equal(t, int32(9090), op.Config.InboundConfig.BackendPorts[0].Port)
				if assert.NotNil(t, op.LastAppliedConfig) {
					assert.Equal(t, int32(8080), op.LastAppliedConfig.InboundConfig.BackendPorts[0].Port)
				}
			}
		})
	}
}

func TestInitializeFromClusterRecoversServingNICPolicyAfterRejectedUpdate(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		sources     string
		location    string
		podA        string
		podB        string
		publicIP    string
		allowed     string
		denied      string
		family      v1.IPFamily
		addressType discoveryv1.AddressType
		remove      bool
		denyOnly    bool
		orphan      bool
	}{
		{"rejected replacement", "20.0.0.0/8", "10.0.0.1", "10.1.0.1", "10.1.0.2", "203.0.113.1", "20.1.2.3", "40.1.2.3", v1.IPv4Protocol, discoveryv1.AddressTypeIPv4, false, false, false},
		{"rejected prefix change", "20.0.0.0/8", "10.0.0.1", "10.1.0.1", "10.1.0.2", "203.0.113.1", "20.1.2.3", "40.1.2.3", v1.IPv4Protocol, discoveryv1.AddressTypeIPv4, false, false, false},
		{"rejected IP tag clear", "20.0.0.0/8", "10.0.0.1", "10.1.0.1", "10.1.0.2", "203.0.113.1", "20.1.2.3", "40.1.2.3", v1.IPv4Protocol, discoveryv1.AddressTypeIPv4, false, false, false},
		{"rejected health probe", "20.0.0.0/8", "10.0.0.1", "10.1.0.1", "10.1.0.2", "203.0.113.1", "20.1.2.3", "40.1.2.3", v1.IPv4Protocol, discoveryv1.AddressTypeIPv4, false, false, false},
		{"rejected frontend port", "20.0.0.0/8", "10.0.0.1", "10.1.0.1", "10.1.0.2", "203.0.113.1", "20.1.2.3", "40.1.2.3", v1.IPv4Protocol, discoveryv1.AddressTypeIPv4, true, false, false},
		{"rejected private link", "20.0.0.0/8", "10.0.0.1", "10.1.0.1", "10.1.0.2", "203.0.113.1", "20.1.2.3", "40.1.2.3", v1.IPv4Protocol, discoveryv1.AddressTypeIPv4, true, false, false},
		{"rejected BYO removal", "20.0.0.0/8", "10.0.0.1", "10.1.0.1", "10.1.0.2", "203.0.113.1", "20.1.2.3", "40.1.2.3", v1.IPv4Protocol, discoveryv1.AddressTypeIPv4, false, false, false},
		{"rejected BYO group change", "20.0.0.0/8", "10.0.0.1", "10.1.0.1", "10.1.0.2", "203.0.113.1", "20.1.2.3", "40.1.2.3", v1.IPv4Protocol, discoveryv1.AddressTypeIPv4, false, false, false},
		{"BYO lookup fails until drain", "20.0.0.0/8", "10.0.0.1", "10.1.0.1", "10.1.0.2", "203.0.113.1", "20.1.2.3", "40.1.2.3", v1.IPv4Protocol, discoveryv1.AddressTypeIPv4, false, false, false},
		{"updating LB with rejected affinity", "20.0.0.0/8", "10.0.0.1", "10.1.0.1", "10.1.0.2", "203.0.113.1", "20.1.2.3", "40.1.2.3", v1.IPv4Protocol, discoveryv1.AddressTypeIPv4, false, false, false},
		{"rejected removal", "20.0.0.0/8", "10.0.0.1", "10.1.0.1", "10.1.0.2", "203.0.113.1", "20.1.2.3", "40.1.2.3", v1.IPv4Protocol, discoveryv1.AddressTypeIPv4, true, false, false},
		{"deny-only policy", "2001:db8::/32", "10.0.0.1", "10.1.0.1", "10.1.0.2", "203.0.113.1", "20.1.2.3", "40.1.2.3", v1.IPv4Protocol, discoveryv1.AddressTypeIPv4, false, true, false},
		{"IPv6 policy", "2001:db8:20::/64", "fd00::1", "fd01::1", "fd01::2", "2001:db8:ffff::1", "2001:db8:20::1", "2001:db8:40::1", v1.IPv6Protocol, discoveryv1.AddressTypeIPv6, false, false, false},
		{"orphan policy", "20.0.0.0/8", "10.0.0.1", "10.1.0.1", "10.1.0.2", "203.0.113.1", "20.1.2.3", "40.1.2.3", v1.IPv4Protocol, discoveryv1.AddressTypeIPv4, false, false, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			service := nsgKubeService("svc-lb", scenario.sources)
			drainFirst := scenario.name == "BYO lookup fails until drain"
			updating := scenario.name == "updating LB with rejected affinity"
			external := drainFirst || scenario.name == "rejected BYO group change"
			service.Spec.IPFamilies = []v1.IPFamily{scenario.family}
			if !drainFirst {
				service.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: scenario.publicIP}}
			}
			seed, cloud, node := newNSGTestTracker(t, service)
			seed.pendingServiceOps["svc-lb"].RetainedBackendPorts = []PortMapping{{Port: 9090, Protocol: "TCP"}}
			addNSGTestBackend(seed, "svc-lb", scenario.location, scenario.podA, "")
			seed.UpdateLocationsAddresses(nsgTestLocationSync(seed, prepareNSGTest(t, seed)))
			endpoint := func(address string) discoveryv1.Endpoint {
				return discoveryv1.Endpoint{
					Addresses: []string{address}, NodeName: ptr.To(node.Name),
					Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)},
				}
			}
			slice := newServiceOwnedEndpointSlice("backends", service.Namespace, string(service.UID),
				scenario.addressType, []discoveryv1.Endpoint{endpoint(scenario.podA)})
			_, err := seed.kubeClient.DiscoveryV1().EndpointSlices(service.Namespace).Create(ctx, slice, metav1.CreateOptions{})
			assert.NoError(t, err)
			accepted, err := AdmitInboundService(service)
			assert.NoError(t, err)
			pip, lb, _, err := buildInboundServiceResources("svc-lb", accepted, seed.config)
			assert.NoError(t, err)
			lb.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
			pip.Properties.IPAddress = ptr.To(scenario.publicIP)
			attachTestPublicIP(&pip, "svc-lb", seed.config)
			service = service.DeepCopy()
			switch scenario.name {
			case "rejected IP tag clear":
				pip.Properties.IPTags = ipTagsFromMap(map[string]string{"FirstPartyUsage": "/Prod"})
				service.Annotations[consts.ServiceAnnotationIPTagsForPublicIP] = ""
			case "rejected health probe":
				service.Annotations[consts.ServiceAnnotationLoadBalancerHealthProbeRequestPath] = "/healthz"
			case "rejected frontend port":
				service.Spec.Ports[0].Port = 65535
			case "rejected private link":
				service.Annotations[consts.ServiceAnnotationPLSCreation] = "true"
			case "rejected BYO removal", "rejected BYO group change", "BYO lookup fails until drain":
				group := "network-rg"
				if external {
					group = "external-rg"
					service.Spec.LoadBalancerIP = scenario.publicIP
				}
				pip.Name, pip.Tags = ptr.To("customer-ip"), nil
				pip.ID = ptr.To(publicIPAddressID("network-sub", group, *pip.Name))
				lb.Properties.FrontendIPConfigurations[0].Properties.PublicIPAddress.ID = pip.ID
			case "rejected prefix change":
				const prefix = "/subscriptions/network-sub/resourceGroups/network-rg/providers/Microsoft.Network/publicIPPrefixes/original"
				pip.Properties.PublicIPPrefix = &armnetwork.SubResource{ID: ptr.To(prefix)}
				service.Annotations[consts.ServiceAnnotationPIPPrefixIDDualStack[false]] = prefix + "-other"
			default:
				service.Spec.SessionAffinity = v1.ServiceAffinityClientIP
			}
			service.Spec.Ports[0].TargetPort = intstr.FromInt32(10080)
			if scenario.remove {
				delete(service.Annotations, consts.ServiceAnnotationAllowedIPRanges)
			} else {
				service.Annotations[consts.ServiceAnnotationAllowedIPRanges] = "0.0.0.0/0,::/0"
			}
			_, err = seed.kubeClient.CoreV1().Services(service.Namespace).Update(ctx, service, metav1.UpdateOptions{})
			assert.NoError(t, err)
			ctrl := gomock.NewController(t)
			factory := seed.networkClientFactory.(*mock_azclient.MockClientFactory)
			gateway := mock_servicegatewayclient.NewMockInterface(ctrl)
			lbs := mock_loadbalancerclient.NewMockInterface(ctrl)
			nats := mock_natgatewayclient.NewMockInterface(ctrl)
			pips := mock_publicipaddressclient.NewMockInterface(ctrl)
			factory.EXPECT().GetServiceGatewayClient().Return(gateway).AnyTimes()
			factory.EXPECT().GetLoadBalancerClient().Return(lbs).AnyTimes()
			factory.EXPECT().GetNatGatewayClient().Return(nats).AnyTimes()
			factory.EXPECT().GetPublicIPAddressClient().Return(pips).AnyTimes()
			gateway.EXPECT().GetServices(gomock.Any(), "network-rg", "sgw").Return([]*armnetwork.ServiceGatewayService{{
				Name: ptr.To("svc-lb"), Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{
					ServiceType: ptr.To(armnetwork.ServiceTypeInbound),
				},
			}}, nil).AnyTimes()
			gateway.EXPECT().GetAddressLocations(gomock.Any(), "network-rg", "sgw").Return(
				[]*armnetwork.ServiceGatewayAddressLocationResponse{{
					AddressLocation: ptr.To(scenario.location),
					Addresses: []*armnetwork.ServiceGatewayAddress{{
						Address: ptr.To(scenario.podA), Services: []*string{ptr.To("svc-lb")},
					}},
				}}, nil).AnyTimes()
			listed := nsgCopy(&lb)
			if updating {
				listed.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateUpdating)
			}
			lbs.EXPECT().List(gomock.Any(), "network-rg").Return([]*armnetwork.LoadBalancer{listed}, nil).AnyTimes()
			lbs.EXPECT().Get(gomock.Any(), "network-rg", "svc-lb", nil).Return(&lb, nil).AnyTimes()
			nats.EXPECT().List(gomock.Any(), "network-rg").Return(nil, nil).AnyTimes()
			if external {
				pips.EXPECT().List(gomock.Any(), "network-rg").Return(nil, nil)
				if drainFirst {
					pips.EXPECT().Get(gomock.Any(), "external-rg", "customer-ip", nil).Return(nil, errors.New("temporarily unavailable")).Times(2)
					pips.EXPECT().Get(gomock.Any(), "external-rg", "customer-ip", nil).Return(&pip, nil).Times(2)
				} else {
					pips.EXPECT().Get(gomock.Any(), "external-rg", "customer-ip", nil).Return(&pip, nil)
				}
			} else {
				pips.EXPECT().List(gomock.Any(), "network-rg").Return([]*armnetwork.PublicIPAddress{&pip}, nil).AnyTimes()
				if updating || scenario.name == "rejected IP tag clear" {
					pips.EXPECT().Get(gomock.Any(), "network-rg", *pip.Name, nil).Return(&pip, nil)
				}
			}
			var lbWrites atomic.Int32
			lbs.EXPECT().CreateOrUpdate(gomock.Any(), "network-rg", "svc-lb", gomock.Any()).
				DoAndReturn(func(ctx context.Context, rg, name string, value armnetwork.LoadBalancer) (*armnetwork.LoadBalancer, error) {
					lbWrites.Add(1)
					return successfulLBWrite(ctx, rg, name, value)
				}).AnyTimes()
			var publishedB atomic.Bool
			gateway.EXPECT().UpdateAddressLocations(gomock.Any(), "network-rg", "sgw", gomock.Any()).
				DoAndReturn(func(_ context.Context, _, _ string, request armnetwork.ServiceGatewayUpdateAddressLocationsRequest) error {
					for _, entry := range request.AddressLocations {
						for _, address := range entry.Addresses {
							if ptr.Deref(address.Address, "") != scenario.podB || len(address.Services) == 0 {
								continue
							}
							cloud.mu.Lock()
							assert.Len(t, cloud.groups, 1, "publication requires the recovered policy on an actual NIC NSG")
							for _, group := range cloud.groups {
								if assert.NotNil(t, cloud.nic.Properties.NetworkSecurityGroup) {
									assert.Equal(t, *group.ID, *cloud.nic.Properties.NetworkSecurityGroup.ID)
								}
								for _, port := range []int32{8080, 9090} {
									allowed := armnetwork.SecurityRuleAccessAllow
									if scenario.denyOnly {
										allowed = armnetwork.SecurityRuleAccessDeny
									}
									assert.Equal(t, allowed, nsgTestAccess(t, group.Properties.SecurityRules, scenario.allowed, scenario.podB, port, armnetwork.SecurityRuleProtocolTCP))
									assert.Equal(t, armnetwork.SecurityRuleAccessDeny, nsgTestAccess(t, group.Properties.SecurityRules, scenario.denied, scenario.podB, port, armnetwork.SecurityRuleProtocolTCP))
								}
								assert.Equal(t, armnetwork.SecurityRuleAccessAllow, nsgTestAccess(t, group.Properties.SecurityRules, scenario.denied, scenario.podB, 10080, armnetwork.SecurityRuleProtocolTCP))
							}
							cloud.mu.Unlock()
							publishedB.Store(true)
						}
					}
					return nil
				}).AnyTimes()
			var replacementNIC *armnetwork.Interface
			if scenario.orphan {
				replacementNIC = nsgCopy(cloud.nic)
				replacementNIC.Etag = ptr.To("replacement-nic")
				replacementNIC.Properties.NetworkSecurityGroup = nil
				cloud.nic = nil
				for _, group := range cloud.groups {
					group.Properties.NetworkInterfaces = nil
				}
			}
			tracker, err := InitializeFromCluster(ctx, seed.config, factory, seed.computeClientFactory, seed.nodeProvider, seed.kubeClient)
			if !assert.NoError(t, err) || !assert.NotNil(t, tracker) {
				return
			}
			cleanupOnError(tracker)
			if scenario.orphan {
				assert.Zero(t, cloud.groupDeletes, "an orphan must retain the rejected Service's last durable policy")
				tracker, err = InitializeFromCluster(ctx, seed.config, factory, seed.computeClientFactory, seed.nodeProvider, seed.kubeClient)
				if !assert.NoError(t, err) || !assert.NotNil(t, tracker) {
					return
				}
				cleanupOnError(tracker)
				cloud.mu.Lock()
				assert.Zero(t, cloud.groupDeletes, "a second restart must recover the same policy")
				cloud.nic = replacementNIC
				cloud.mu.Unlock()
			}
			setTestNodeLister(t, tracker, node)
			var rejected *InboundConfigValidationError
			worker := &LocationsUpdater{diffTracker: tracker, ctx: ctx, logger: tracker.logger}
			if drainFirst || updating {
				assert.Nil(t, tracker.pendingServiceOps["svc-lb"])
				if drainFirst {
					assert.Error(t, tracker.ReconcileInboundService(service))
					replacement := slice.DeepCopy()
					replacement.ResourceVersion = "2"
					replacement.Endpoints = []discoveryv1.Endpoint{endpoint(scenario.podB)}
					tracker.ReconcileEndpointSlice(slice, replacement)
					worker.process(ctx)
					assert.False(t, publishedB.Load())
					assert.False(t, tracker.NRPResources.Locations[scenario.location].Addresses[scenario.podA].Services.Has("svc-lb"))
				}
				assert.ErrorAs(t, tracker.ReconcileInboundService(service), &rejected)
				assert.Empty(t, tracker.deferredServing)
				assert.Zero(t, statusWrites(tracker.kubeClient.(*fake.Clientset)))
			}
			op := tracker.pendingServiceOps["svc-lb"]
			if !assert.NotNil(t, op) {
				return
			}
			assert.Equal(t, StateCreated, op.State)
			assert.NotNil(t, op.LastAppliedConfig)
			assert.Equal(t, []string{string(scenario.family)}, op.Config.InboundConfig.IPFamilies)
			assert.Equal(t, []PortMapping{{Port: 8080, Protocol: "TCP"}}, op.Config.InboundConfig.BackendPorts)
			assert.NotNil(t, op.Config.InboundConfig.AllowedIPRanges)
			if scenario.denyOnly {
				assert.Empty(t, op.Config.InboundConfig.AllowedIPRanges)
			}
			assert.Contains(t, op.RetainedBackendPorts, PortMapping{Port: 9090, Protocol: "TCP"})
			assert.ErrorAs(t, tracker.ReconcileInboundService(service), &rejected)
			if drainFirst {
				cloud.groupError = errors.New("NSG update unavailable")
				worker.process(ctx)
				assert.False(t, publishedB.Load(), "verification alone must not bypass NIC preparation")
				cloud.groupError = nil
			} else {
				withB := slice.DeepCopy()
				withB.ResourceVersion = "2"
				withB.Endpoints = append(withB.Endpoints, endpoint(scenario.podB))
				tracker.ReconcileEndpointSlice(slice, withB)
				worker.process(ctx)
				assert.True(t, publishedB.Load(), "replacement publication must follow confirmation of the recovered policy")
				onlyB := withB.DeepCopy()
				onlyB.ResourceVersion = "3"
				onlyB.Endpoints = []discoveryv1.Endpoint{endpoint(scenario.podB)}
				tracker.ReconcileEndpointSlice(withB, onlyB)
			}
			worker.process(ctx)
			assert.True(t, publishedB.Load())
			assert.False(t, tracker.NRPResources.Locations[scenario.location].Addresses[scenario.podA].Services.Has("svc-lb"))
			assert.True(t, tracker.NRPResources.Locations[scenario.location].Addresses[scenario.podB].Services.Has("svc-lb"))
			assert.Zero(t, lbWrites.Load(), "recovering existing policy must not apply the rejected LB configuration")
			service.Spec.SessionAffinity = v1.ServiceAffinityNone
			delete(service.Annotations, consts.ServiceAnnotationPIPPrefixIDDualStack[false])
			delete(service.Annotations, consts.ServiceAnnotationIPTagsForPublicIP)
			delete(service.Annotations, consts.ServiceAnnotationLoadBalancerHealthProbeRequestPath)
			delete(service.Annotations, consts.ServiceAnnotationPLSCreation)
			if scenario.name == "rejected BYO removal" || external {
				service.Spec.LoadBalancerIP = ""
				service.Annotations[consts.ServiceAnnotationPIPNameDualStack[false]] = "customer-ip"
				if external {
					service.Annotations[consts.ServiceAnnotationLoadBalancerResourceGroup] = "external-rg"
				}
				assert.Equal(t, *pip.ID, op.publicIP.id)
			}
			service.Spec.Ports[0].Port = accepted.FrontendPorts[0].Port
			service.Spec.Ports[0].TargetPort = intstr.FromInt32(8080)
			if drainFirst {
				_, err = tracker.kubeClient.CoreV1().Services(service.Namespace).Update(ctx, service, metav1.UpdateOptions{})
				assert.NoError(t, err)
			}
			assert.NoError(t, tracker.ReconcileInboundService(service))
			assert.Equal(t, StateCreated, op.State, "a valid source-only correction must not rewrite the confirmed LB")
			if drainFirst {
				current, err := tracker.kubeClient.CoreV1().Services(service.Namespace).Get(ctx, service.Name, metav1.GetOptions{})
				assert.NoError(t, err)
				assert.Equal(t, scenario.publicIP, ingressIP(current))
				assert.Equal(t, 1, statusWrites(tracker.kubeClient.(*fake.Clientset)))
				assert.Zero(t, lbWrites.Load())
			}
			worker.process(ctx)
			for _, group := range cloud.groups {
				assert.Equal(t, armnetwork.SecurityRuleAccessAllow,
					nsgTestAccess(t, group.Properties.SecurityRules, scenario.denied, scenario.podB, 8080, armnetwork.SecurityRuleProtocolTCP))
			}
			if scenario.name == "rejected prefix change" {
				key := consts.ServiceAnnotationPIPPrefixIDDualStack[false]
				service.Annotations[key] = strings.ToUpper(*pip.Properties.PublicIPPrefix.ID)
				assert.NoError(t, tracker.ReconcileInboundService(service), "removing the annotation did not change the allocated prefix")
				service.Annotations[key] += "-other"
				assert.ErrorAs(t, tracker.ReconcileInboundService(service), &rejected)
			}
			if scenario.orphan {
				cloud.mu.Lock()
				cloud.nic = nil
				for _, group := range cloud.groups {
					group.Properties.NetworkInterfaces = nil
				}
				cloud.mu.Unlock()
				_, err = tracker.discoverNICPolicies(ctx, nil, map[string]*v1.Service{"svc-lb": service})
				assert.NoError(t, err)
				assert.Zero(t, cloud.groupDeletes, "published bindings still require their durable physical-owner evidence")
				tracker.UpdateEndpoints("svc-lb", map[string]string{scenario.podB: scenario.location}, nil)
				worker.process(ctx)
				assert.Empty(t, tracker.NRPResources.Locations)
				_, err = tracker.discoverNICPolicies(ctx, nil, map[string]*v1.Service{"svc-lb": service})
				assert.NoError(t, err)
				assert.Equal(t, 1, cloud.groupDeletes, "normal orphan cleanup resumes after admission and the withdrawal ACK")
			}
		})
	}
}

func TestDeferredServingRecoveryRechecksAllocationAndService(t *testing.T) {
	const name = "svc-lb"
	for _, scenario := range []string{
		"replacement selected", "address changed", "rules changed", "unverified IP tags", "UID replaced", "retyped",
		"corrected", "deleted during lookup", "cancelled during lookup",
	} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			svc := nsgKubeService(name, "")
			svc.Annotations = nil
			svc.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: "203.0.113.1"}}
			dt, _, _ := newNSGTestTracker(t, svc)
			addNSGTestBackend(dt, name, "10.0.0.1", "10.1.0.1", "")
			dt.UpdateLocationsAddresses(nsgTestLocationSync(dt, nil))
			accepted := dt.pendingServiceOps[name].Config.InboundConfig
			delete(dt.pendingServiceOps, name)
			pip, lb, _, err := buildInboundServiceResources(name, accepted, dt.config)
			assert.NoError(t, err)
			lb.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
			pip.Properties.IPAddress = ptr.To("203.0.113.1")
			attachTestPublicIP(&pip, name, dt.config)
			request := svc.DeepCopy()
			request.Annotations = map[string]string{consts.ServiceAnnotationPIPNameDualStack[false]: "replacement"}
			request.Spec.Ports[0].TargetPort = intstr.FromInt32(10080)
			switch scenario {
			case "address changed":
				request.Annotations = nil
			case "unverified IP tags":
				request.Annotations = map[string]string{consts.ServiceAnnotationIPTagsForPublicIP: ""}
				pip.Properties.IPTags = []*armnetwork.IPTag{nil}
			}
			dt.startupPublicIPs = map[string]*publicIPBinding{name: nil}
			dt.prepareNICPolicyInitialization(map[string]*v1.Service{name: request}, map[string]*armnetwork.LoadBalancer{name: &lb}, nil)
			dt.startupPublicIPs = nil
			assert.NotNil(t, dt.deferredServing[name])

			live := request.DeepCopy()
			switch scenario {
			case "replacement selected":
				pip.Name, pip.Tags = ptr.To("replacement"), nil
				pip.ID = ptr.To(publicIPAddressID("network-sub", "network-rg", *pip.Name))
				lb.Properties.FrontendIPConfigurations[0].Properties.PublicIPAddress.ID = pip.ID
			case "address changed":
				pip.Properties.IPAddress = ptr.To("203.0.113.2")
			case "rules changed":
				lb.Properties.LoadBalancingRules[0].Properties.BackendPort = ptr.To(int32(10080))
			case "UID replaced":
				live.UID = "other"
			case "retyped":
				live.Spec.Type = v1.ServiceTypeClusterIP
			case "corrected":
				live = svc
			}
			ctrl := gomock.NewController(t)
			factory := dt.networkClientFactory.(*mock_azclient.MockClientFactory)
			lbs := mock_loadbalancerclient.NewMockInterface(ctrl)
			pips := mock_publicipaddressclient.NewMockInterface(ctrl)
			factory.EXPECT().GetLoadBalancerClient().Return(lbs)
			factory.EXPECT().GetPublicIPAddressClient().Return(pips)
			lbs.EXPECT().Get(gomock.Any(), "network-rg", name, nil).Return(&lb, nil)
			pips.EXPECT().Get(gomock.Any(), "network-rg", *pip.Name, nil).Return(&pip, nil)
			kube := dt.kubeClient.(*fake.Clientset)
			kube.PrependReactor("get", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
				switch scenario {
				case "deleted during lookup":
					assert.NoError(t, dt.DeleteInboundService(svc))
				case "cancelled during lookup":
					cancel()
				}
				return true, live, nil
			})
			assert.Error(t, dt.reconcileInboundService(ctx, request))
			assert.Zero(t, statusWrites(kube))
			if scenario == "deleted during lookup" {
				assert.Empty(t, dt.deferredServing)
				assert.Equal(t, StateDeletionPending, dt.pendingServiceOps[name].State)
			} else {
				assert.Nil(t, dt.pendingServiceOps[name])
				assert.Empty(t, dt.serviceUpdaterTrigger)
			}
		})
	}
}

func TestDeferredServingIngressAfterCorrection(t *testing.T) {
	const name, address = "svc-lb", "203.0.113.7"
	for _, scenario := range []string{"revert", "port update", "retry status", "IP changed", "IP changed on conflict",
		"rejected again", "invalid frontend before revert", "deleted during lookup", "failed LB twice"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			svc := nsgKubeService(name, "")
			svc.Annotations = nil
			svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol}
			svc.Finalizers = []string{ServiceGatewayServiceCleanupFinalizer}
			svc.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{Hostname: "existing.example"}, {IP: "2001:db8::7"}}
			rejected := svc.DeepCopy()
			rejected.Annotations = map[string]string{consts.ServiceAnnotationLoadBalancerIdleTimeout: "abc"}
			dt, _, _ := newNSGTestTracker(t, svc)
			kube := dt.kubeClient.(*fake.Clientset)
			services := kube.CoreV1().Services(svc.Namespace)
			_, err := services.Update(ctx, rejected, metav1.UpdateOptions{})
			assert.NoError(t, err)
			accepted := dt.pendingServiceOps[name].Config.InboundConfig
			delete(dt.pendingServiceOps, name)
			dt.NRPResources.Locations["10.0.0.1"] = NRPLocation{Addresses: map[string]NRPAddress{"10.1.0.1": {Services: utilsets.NewString(name)}}}
			pip, lb, _, err := buildInboundServiceResources(name, accepted, dt.config)
			assert.NoError(t, err)
			lb.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
			pip.Properties.IPAddress = ptr.To(address)
			pip.Tags[consts.ServiceTagKey] = ptr.To(svc.Namespace + "/" + svc.Name)
			attachTestPublicIP(&pip, name, dt.config)
			dt.startupPublicIPs = map[string]*publicIPBinding{name: nil}
			dt.prepareNICPolicyInitialization(map[string]*v1.Service{name: rejected}, map[string]*armnetwork.LoadBalancer{name: &lb}, nil)
			dt.startupPublicIPs = nil
			ctrl := gomock.NewController(t)
			factory := dt.networkClientFactory.(*mock_azclient.MockClientFactory)
			lbs := mock_loadbalancerclient.NewMockInterface(ctrl)
			ips := mock_publicipaddressclient.NewMockInterface(ctrl)
			factory.EXPECT().GetLoadBalancerClient().Return(lbs).AnyTimes()
			factory.EXPECT().GetPublicIPAddressClient().Return(ips).AnyTimes()
			lbs.EXPECT().Get(gomock.Any(), "network-rg", name, nil).Return(&lb, nil).AnyTimes()
			ips.EXPECT().Get(gomock.Any(), "network-rg", *pip.Name, nil).Return(&pip, nil).AnyTimes()
			assert.Error(t, dt.ReconcileInboundService(rejected))
			op := dt.pendingServiceOps[name]
			if !assert.NotNil(t, op) || !assert.NotNil(t, op.LastAppliedConfig) {
				return
			}
			assert.Zero(t, statusWrites(kube))
			switch scenario {
			case "port update":
				svc.Spec.Ports[0].Port = 81
			case "invalid frontend before revert":
				invalid := svc.DeepCopy()
				invalid.Spec.Ports[0].Port = 65535
				_, err = services.Update(ctx, invalid, metav1.UpdateOptions{})
				assert.NoError(t, err)
				assert.ErrorContains(t, dt.ReconcileInboundService(invalid), "frontend port 65535")
				assert.Zero(t, statusWrites(kube))
			}
			_, err = services.Update(ctx, svc, metav1.UpdateOptions{})
			assert.NoError(t, err)
			switch scenario {
			case "retry status":
				failed := false
				kube.PrependReactor("update", "services/status", func(k8stesting.Action) (bool, runtime.Object, error) {
					if !failed {
						failed = true
						return true, nil, apierrors.NewServiceUnavailable("retry")
					}
					return false, nil, nil
				})
				assert.Error(t, dt.ReconcileInboundService(svc))
				assert.NotNil(t, op.LastAppliedConfig)
				assert.Equal(t, StateCreated, op.State)
			case "IP changed":
				pip.Properties.IPAddress = ptr.To("203.0.113.8")
			case "IP changed on conflict":
				kube.PrependReactor("update", "services/status", func(k8stesting.Action) (bool, runtime.Object, error) {
					if *pip.Properties.IPAddress == address {
						pip.Properties.IPAddress = ptr.To("203.0.113.8")
						return true, nil, apierrors.NewConflict(v1.Resource("services"), svc.Name, errors.New("changed"))
					}
					return false, nil, nil
				})
			case "failed LB twice":
				lb.Etag = ptr.To("failed")
				lb.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateFailed)
				lbs.EXPECT().CreateOrUpdate(gomock.Any(), "network-rg", name, gomock.Any()).DoAndReturn(successfulLBWrite).Times(2)
			case "rejected again":
				_, err = services.Update(ctx, rejected, metav1.UpdateOptions{})
				assert.NoError(t, err)
			case "deleted during lookup":
				kube.PrependReactor("get", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
					assert.NoError(t, dt.DeleteInboundService(svc))
					return false, nil, nil
				})
			}
			err = dt.ReconcileInboundService(svc)
			switch scenario {
			case "IP changed on conflict":
				assert.Error(t, err)
				assert.Equal(t, 1, statusWrites(kube))
				return
			case "IP changed", "rejected again", "deleted during lookup":
				assert.Error(t, err)
				assert.Zero(t, statusWrites(kube))
				return
			case "failed LB twice":
				worker := NewServiceUpdater(ctx, dt, dt.OnServiceCreationComplete, dt.serviceUpdaterTrigger)
				defer worker.Stop()
				for attempt := range 2 {
					assert.ErrorContains(t, err, "before restoring ingress")
					assert.Equal(t, StateUpdateInProgress, op.State)
					assert.Equal(t, address, op.publicIP.address, "cleanup still needs the previously verified address")
					assert.Zero(t, statusWrites(kube))
					worker.processBatch()
					worker.wg.Wait()
					assert.Equal(t, StateCreated, op.State)
					if attempt == 1 {
						lb.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
					}
					err = dt.ReconcileInboundService(svc)
				}
			}
			assert.NoError(t, err)
			current, err := services.Get(ctx, svc.Name, metav1.GetOptions{})
			assert.NoError(t, err)
			assert.Equal(t, append(svc.Status.LoadBalancer.Ingress, v1.LoadBalancerIngress{IP: address}), current.Status.LoadBalancer.Ingress)
			kube.ClearActions()
			assert.NoError(t, dt.ReconcileInboundService(svc))
			assert.Empty(t, kube.Actions(), "a successful correction must not repeat recovery")
		})
	}
}

func TestNICPolicyInitializationRejectsUnprovenServingRecovery(t *testing.T) {
	for _, scenario := range []string{
		"settled serving control", "public frontend without scope", "stale policy not published", "unregistered", "no published backends", "pending only", "missing LB",
		"updating LB", "failed LB", "missing provisioning state", "wrong LB identity", "wrong PIP identity", "unallocated PIP", "wrong PIP family",
		"incomplete rule", "floating IP", "non-default affinity", "conflicting source policies", "incomplete source coverage",
		"another controller", "reserved service", "no longer LoadBalancer",
	} {
		t.Run(scenario, func(t *testing.T) {
			service := nsgKubeService("svc-lb", "")
			service.Annotations = nil
			dt, _, _ := newNSGTestTracker(t, service)
			addNSGTestBackend(dt, "svc-lb", "10.0.0.1", "10.1.0.1", "")
			dt.UpdateLocationsAddresses(nsgTestLocationSync(dt, nil))
			delete(dt.pendingServiceOps, "svc-lb")
			inbound := ExtractInboundConfigFromService(service)
			_, lb, _, err := buildInboundServiceResources("svc-lb", inbound, dt.config)
			assert.NoError(t, err)
			lb.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
			lbs := map[string]*armnetwork.LoadBalancer{"svc-lb": &lb}
			dt.startupPublicIPs = map[string]*publicIPBinding{"svc-lb": {id: managedPublicIPID(PublicIPName("svc-lb"), dt.config), address: "203.0.113.1"}}
			policies := make(map[string][]nsgService)
			service.Spec.SessionAffinity = v1.ServiceAffinityClientIP
			switch scenario {
			case "public frontend without scope":
				lb.Properties.Scope = nil
			case "unregistered":
				dt.NRPResources.LoadBalancers.Delete("svc-lb")
				dt.NRPResources.Locations = make(map[string]NRPLocation)
			case "no published backends":
				dt.NRPResources.Locations = make(map[string]NRPLocation)
			case "pending only":
				dt.pendingLocationUpdates = dt.NRPResources.Locations
				dt.NRPResources.Locations = make(map[string]NRPLocation)
			case "missing LB":
				delete(lbs, "svc-lb")
			case "updating LB":
				lb.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateUpdating)
			case "failed LB":
				lb.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateFailed)
			case "missing provisioning state":
				lb.Properties.ProvisioningState = nil
			case "wrong LB identity":
				lb.ID = ptr.To(*lb.ID + "-other")
			case "wrong PIP identity":
				lb.Properties.FrontendIPConfigurations[0].Properties.PublicIPAddress.ID = ptr.To("other-pip")
			case "unallocated PIP":
				clear(dt.startupPublicIPs)
			case "wrong PIP family":
				dt.startupPublicIPs["svc-lb"].address = "2001:db8::1"
			case "incomplete rule":
				lb.Properties.LoadBalancingRules[0].Properties.BackendPort = nil
			case "floating IP":
				lb.Properties.LoadBalancingRules[0].Properties.EnableFloatingIP = ptr.To(true)
			case "non-default affinity":
				lb.Properties.LoadBalancingRules[0].Properties.LoadDistribution = ptr.To(armnetwork.LoadDistributionSourceIP)
			case "conflicting source policies", "incomplete source coverage", "stale policy not published":
				first, parseErr := parseNSGSourceRanges("20.0.0.0/8")
				assert.NoError(t, parseErr)
				second, parseErr := parseNSGSourceRanges("40.0.0.0/8")
				assert.NoError(t, parseErr)
				policies["svc-lb"] = []nsgService{{sources: first, addresses: []netip.Addr{netip.MustParseAddr("10.1.0.1")}}}
				switch scenario {
				case "conflicting source policies":
					policies["svc-lb"] = append(policies["svc-lb"], nsgService{sources: second, addresses: []netip.Addr{netip.MustParseAddr("10.1.0.1")}})
				case "incomplete source coverage":
					dt.NRPResources.Locations["10.0.0.1"].Addresses["10.1.0.9"] = NRPAddress{Services: utilsets.NewString("svc-lb")}
				default:
					policies["svc-lb"][0].addresses = []netip.Addr{netip.MustParseAddr("10.1.0.99")}
				}
			case "another controller":
				service.Spec.LoadBalancerClass = ptr.To("example.com/other")
			case "reserved service":
				dt.NRPResources.ReservedOutboundServices = utilsets.NewString("svc-lb")
			case "no longer LoadBalancer":
				service.Spec.Type = v1.ServiceTypeClusterIP
			}
			dt.prepareNICPolicyInitialization(map[string]*v1.Service{"svc-lb": service}, lbs, policies)
			recovered := scenario == "settled serving control" || scenario == "public frontend without scope" || scenario == "stale policy not published"
			assert.Equal(t, recovered, dt.pendingServiceOps["svc-lb"] != nil)
			assert.Equal(t, scenario == "unallocated PIP", dt.deferredServing["svc-lb"] != nil)
			addNSGTestBackend(dt, "svc-lb", "10.0.0.1", "10.1.0.2", "")
			mockNSGLocationUpdates(t, dt, func(context.Context, armnetwork.ServiceGatewayUpdateAddressLocationsRequest) error { return nil })
			worker := &LocationsUpdater{diffTracker: dt, ctx: context.Background(), logger: dt.logger}
			worker.process(context.Background())
			assert.Equal(t, recovered,
				dt.NRPResources.Locations["10.0.0.1"].Addresses["10.1.0.2"].Services.Has("svc-lb"),
				"an invalid or missing baseline cannot become publication permission")
		})
	}
}

func TestInitializeFromClusterTracksPhysicalNICIdentity(t *testing.T) {
	for _, scenario := range []string{
		"same NIC policy failure", "same NIC ETag change", "NIC ID casing", "NIC GUID casing", "new Node UID",
		"new NIC policy failure", "new NIC read failure", "new NIC association failure",
		"new NIC VM mismatch", "new NIC missing location",
		"new NIC confirmed", "new NIC pending publication", "new NIC withdrawal failure",
		"recreated NIC policy failure", "NIC replacement during policy write", "NIC recreation during policy write",
		"missing NIC GUID", "recreated NIC withdrawal failure", "new NIC confirmation failure",
		"new NIC confirmation response lost", "recreated NIC confirmation response lost",
	} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			service := nsgKubeService("svc-lb", "20.0.0.0/8")
			service.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: "203.0.113.1"}}
			seed, cloud, node := newNSGTestTracker(t, service)
			vmNIC := cloud.nic
			endpoint := discoveryv1.Endpoint{
				Addresses: []string{"10.1.0.1"}, NodeName: ptr.To(node.Name),
				Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)},
			}
			original := newServiceOwnedEndpointSlice("backends", service.Namespace, string(service.UID),
				discoveryv1.AddressTypeIPv4, []discoveryv1.Endpoint{endpoint})
			if scenario == "new NIC pending publication" {
				original.Endpoints = nil
			}
			_, err := seed.kubeClient.DiscoveryV1().EndpointSlices(service.Namespace).Create(ctx, original, metav1.CreateOptions{})
			assert.NoError(t, err)
			factory, gateway := nsgInitializationClients(t, seed, "svc-lb")
			lbs := factory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
			lbs.EXPECT().CreateOrUpdate(gomock.Any(), "network-rg", "svc-lb", gomock.Any()).
				DoAndReturn(func(_ context.Context, _, _ string, value armnetwork.LoadBalancer) (*armnetwork.LoadBalancer, error) {
					value.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
					return &value, nil
				}).AnyTimes()
			var requests []armnetwork.ServiceGatewayUpdateAddressLocationsRequest
			failNextRequest := false
			gateway.EXPECT().UpdateAddressLocations(gomock.Any(), "network-rg", "sgw", gomock.Any()).
				DoAndReturn(func(_ context.Context, _, _ string, request armnetwork.ServiceGatewayUpdateAddressLocationsRequest) error {
					requests = append(requests, nsgCopy(request))
					if failNextRequest {
						failNextRequest = false
						return fmt.Errorf("SGW response lost")
					}
					return nil
				}).AnyTimes()
			dt, err := InitializeFromCluster(ctx, seed.config, factory, seed.computeClientFactory, cloud, seed.kubeClient)
			if !assert.NoError(t, err) || !assert.NotNil(t, dt) {
				return
			}
			t.Cleanup(func() { cleanupOnError(dt) })
			if scenario != "new NIC pending publication" {
				assert.Eventually(t, func() bool {
					dt.mu.Lock()
					defer dt.mu.Unlock()
					return dt.NRPResources.Locations["10.0.0.1"].Addresses["10.1.0.1"].Services.Has("svc-lb")
				}, 5*time.Second, time.Millisecond, "startup must actually publish the protected backend")
			}
			cleanupOnError(dt)
			setTestNodeLister(t, dt, node)
			assert.NotNil(t, dt.pendingServiceOps["svc-lb"].LastAppliedConfig)
			for len(dt.locationsUpdaterTrigger) > 0 {
				<-dt.locationsUpdaterTrigger
			}
			worker := &LocationsUpdater{diffTracker: dt, ctx: ctx, logger: dt.logger}
			run := func() {
				t.Helper()
				select {
				case <-dt.locationsUpdaterTrigger:
				default:
					t.Fatal("work was not scheduled through the existing updater trigger")
				}
				worker.process(ctx)
			}
			if scenario == "new NIC pending publication" {
				ready := original.DeepCopy()
				ready.ResourceVersion = "2"
				ready.Endpoints = []discoveryv1.Endpoint{endpoint}
				dt.ReconcileEndpointSlice(original, ready)
				original = ready
				failNextRequest = true
				run()
				assert.False(t, dt.NRPResources.Locations["10.0.0.1"].Addresses["10.1.0.1"].Services.Has("svc-lb"))
				assert.True(t, dt.pendingLocationUpdates["10.0.0.1"].Addresses["10.1.0.1"].Services.Has("svc-lb"))
			}
			if !assert.NotNil(t, cloud.nic.Properties.NetworkSecurityGroup) {
				return
			}
			beforeRequests := len(requests)
			oldNICID := *cloud.nic.ID
			oldGUID := strings.ToLower(*cloud.nic.Properties.ResourceGUID)
			if scenario != "new Node UID" {
				service.Annotations[consts.ServiceAnnotationAllowedIPRanges] = "40.0.0.0/8"
				assert.NoError(t, dt.ReconcileInboundService(service))
			}
			replaceNIC := func(recreated bool) {
				cloud.mu.Lock()
				defer cloud.mu.Unlock()
				if !recreated {
					*vmNIC.ID = oldNICID + "-replacement"
				}
				for _, group := range cloud.groups {
					group.Properties.NetworkInterfaces = nil
				}
				cloud.nic = nsgCopy(cloud.nic)
				cloud.nic.ID = ptr.To(*vmNIC.ID)
				if !recreated {
					cloud.nic.Name = ptr.To("node-nic-replacement")
				}
				cloud.nic.Etag = ptr.To("replacement-etag")
				cloud.nic.Properties.ResourceGUID = ptr.To("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb")
				cloud.nic.Properties.NetworkSecurityGroup = nil
			}
			duringWrite := strings.Contains(scenario, "during policy write")
			recreated := strings.HasPrefix(scenario, "recreated NIC")
			withdrawalFailure := strings.Contains(scenario, "withdrawal failure")
			withNewBackend := duringWrite || scenario == "missing NIC GUID"
			if strings.HasPrefix(scenario, "new NIC") || recreated {
				replaceNIC(recreated)
			} else if duringWrite {
				var once sync.Once
				cloud.beforeWrite = func(context.Context) {
					once.Do(func() { replaceNIC(scenario == "NIC recreation during policy write") })
				}
			} else if scenario == "NIC ID casing" {
				casedID := oldNICID[:strings.LastIndex(oldNICID, "/")+1] + strings.ToUpper(ptr.Deref(cloud.nic.Name, ""))
				*vmNIC.ID = casedID
				cloud.nic.ID = ptr.To(casedID)
				cloud.nic.Name = ptr.To(strings.ToUpper(*cloud.nic.Name))
			} else if scenario == "NIC GUID casing" {
				cloud.nic.Properties.ResourceGUID = ptr.To(strings.ToUpper(*cloud.nic.Properties.ResourceGUID))
			} else if scenario == "same NIC ETag change" {
				cloud.nic.Etag = ptr.To("changed-etag")
			} else if scenario == "new Node UID" {
				replacement := node.DeepCopy()
				replacement.UID = "replacement-node"
				_, err = dt.kubeClient.CoreV1().Nodes().Update(ctx, replacement, metav1.UpdateOptions{})
				assert.NoError(t, err)
				setTestNodeLister(t, dt, replacement)
				dt.ReconcileNodeChange(node, replacement)
				node = replacement
			}
			replacementNIC := nsgCopy(cloud.nic)
			switch scenario {
			case "same NIC policy failure", "same NIC ETag change", "NIC ID casing", "NIC GUID casing",
				"new NIC policy failure", "new NIC pending publication", "recreated NIC policy failure":
				cloud.groupError = errors.New("NSG update failed")
			case "new NIC read failure":
				cloud.nic = nil
			case "new NIC association failure":
				cloud.nicError = errors.New("NIC association failed")
			case "new NIC VM mismatch":
				cloud.nic.Properties.VirtualMachine = nil
			case "new NIC missing location":
				*vmNIC.Location = ""
				cloud.nic.Location = nil
			case "missing NIC GUID":
				cloud.nic.Properties.ResourceGUID = nil
			case "new Node UID":
				cloud.nic.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateUpdating)
			case "new NIC withdrawal failure", "recreated NIC withdrawal failure":
				failNextRequest = true
			}
			updated := original.DeepCopy()
			updated.ResourceVersion = "3"
			if withNewBackend {
				replacement := endpoint
				replacement.Addresses = []string{"10.1.0.2"}
				updated.Endpoints = append(updated.Endpoints, replacement)
			}
			dt.ReconcileEndpointSlice(original, updated)
			run()
			unchangedNIC := scenario == "same NIC policy failure" || scenario == "same NIC ETag change" ||
				scenario == "NIC ID casing" || scenario == "NIC GUID casing" || scenario == "missing NIC GUID"
			published := dt.NRPResources.Locations["10.0.0.1"].Addresses["10.1.0.1"].Services.Has("svc-lb")
			if unchangedNIC {
				assert.True(t, published, "an unchanged NIC retains its previously protected membership")
				assert.Equal(t, beforeRequests, len(requests), "an ordinary policy failure must not withdraw the backend")
				assert.NotNil(t, cloud.nic.Properties.NetworkSecurityGroup)
			} else {
				assert.Greater(t, len(requests), beforeRequests, "replacement must send a real withdrawal")
				if len(requests) > beforeRequests {
					for _, location := range requests[len(requests)-1].AddressLocations {
						for _, address := range location.Addresses {
							assert.NotContains(t, address.Services, ptr.To("svc-lb"), "withdrawal must not reauthorize the replacement")
						}
					}
				}
				assert.Equal(t, withdrawalFailure, published,
					"only an unacknowledged withdrawal may retain the old ACK model")
				if withdrawalFailure {
					for _, resources := range []map[string]NRPLocation{dt.NRPResources.Locations, dt.pendingLocationUpdates} {
						if owner := resources["10.0.0.1"].nodeOwner; assert.NotNil(t, owner) {
							assert.True(t, owner.draining)
						}
					}
				}
			}
			if withNewBackend {
				assert.False(t, dt.NRPResources.Locations["10.0.0.1"].Addresses["10.1.0.2"].Services.Has("svc-lb"),
					"new membership requires a confirmed current NIC incarnation")
			}
			checkRetainedGeneration := func() {
				t.Helper()
				target, err := dt.targetFromID(*cloud.nic.ID)
				if !assert.NoError(t, err) {
					return
				}
				group := cloud.groups[dt.groupName(target)]
				if !assert.NotNil(t, group) {
					return
				}
				expected := ""
				if recreated {
					expected = oldGUID
				}
				assert.Equal(t, expected, nsgTagValue(group.Tags, consts.ServiceGatewayNSGConfirmedNICGUIDTag),
					"the prior durable owner must survive until the withdrawal ACK")
			}
			if withdrawalFailure {
				checkRetainedGeneration()
			}
			cloud.groupError, cloud.nicError, cloud.beforeWrite = nil, nil, nil
			if cloud.nic == nil {
				cloud.nic = replacementNIC
			}
			cloud.nic.Properties.VirtualMachine = replacementNIC.Properties.VirtualMachine
			cloud.nic.Location = replacementNIC.Location
			if scenario == "missing NIC GUID" {
				cloud.nic.Properties.ResourceGUID = replacementNIC.Properties.ResourceGUID
			}
			*vmNIC.Location = ptr.Deref(replacementNIC.Location, "")
			cloud.nic.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
			failNextRequest = false
			if withdrawalFailure {
				run()
				assert.False(t, dt.NRPResources.Locations["10.0.0.1"].Addresses["10.1.0.1"].Services.Has("svc-lb"),
					"the corrective withdrawal must ACK before replacement publication")
				checkRetainedGeneration()
			}
			if strings.Contains(scenario, "confirmation") {
				requestsBeforeFailure := len(requests)
				cloud.groupError = errors.New("generation confirmation failed")
				cloud.applyOnError = strings.Contains(scenario, "response lost")
				run()
				assert.Equal(t, requestsBeforeFailure, len(requests), "an unacknowledged generation stamp cannot authorize publication")
				assert.False(t, dt.NRPResources.Locations["10.0.0.1"].Addresses["10.1.0.1"].Services.Has("svc-lb"))
				cloud.groupError, cloud.applyOnError = nil, false
			}
			run()
			assert.True(t, dt.NRPResources.Locations["10.0.0.1"].Addresses["10.1.0.1"].Services.Has("svc-lb"),
				"confirmed replacement must resume through the existing retry, without an unrelated event")
			if withNewBackend {
				assert.True(t, dt.NRPResources.Locations["10.0.0.1"].Addresses["10.1.0.2"].Services.Has("svc-lb"),
					"the newly added backend must wait for protection on the current incarnation")
			}
			assert.NotNil(t, cloud.nic.Properties.NetworkSecurityGroup)
			target, err := dt.targetFromID(*cloud.nic.ID)
			assert.NoError(t, err)
			assert.Equal(t, strings.ToLower(*cloud.nic.Properties.ResourceGUID),
				nsgTagValue(cloud.groups[dt.groupName(target)].Tags, consts.ServiceGatewayNSGConfirmedNICGUIDTag))
			assert.Empty(t, dt.pendingLocationUpdates)
			assert.Empty(t, dt.dirtyNICPolicies)
			assert.Zero(t, cloud.groupDeletes, "NIC replacement does not move orphan deletion into runtime")
			readyOnly := node.DeepCopy()
			readyOnly.Status.Conditions = []v1.NodeCondition{{Type: v1.NodeReady, Status: v1.ConditionFalse}}
			dt.ReconcileNodeChange(node, readyOnly)
			assert.Empty(t, dt.dirtyNICPolicies, "Ready-only events must remain no-ops")
			assert.Empty(t, dt.locationsUpdaterTrigger)
		})
	}
}

func TestInitializeFromClusterRecoversNICIncarnation(t *testing.T) {
	for _, family := range []struct {
		name, location, address, replacement, vip, sources, updatedSources string
		ipFamily                                                           v1.IPFamily
		addressType                                                        discoveryv1.AddressType
	}{
		{"IPv4", "10.0.0.1", "10.1.0.1", "10.1.0.2", "203.0.113.1", "20.0.0.0/8", "40.0.0.0/8", v1.IPv4Protocol, discoveryv1.AddressTypeIPv4},
		{"IPv6", "fd00::1", "fd00:1::1", "fd00:1::2", "2001:db8::1", "2001:db8:1::/48", "2001:db8:2::/48", v1.IPv6Protocol, discoveryv1.AddressTypeIPv6},
	} {
		for _, scenario := range []string{"same NIC", "ETag only", "changed ARM ID", "legacy changed ARM ID", "recreated NIC", "failed withdrawal"} {
			t.Run(family.name+"/"+scenario, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				service := nsgKubeService("svc-lb", family.sources)
				service.Spec.IPFamilies = []v1.IPFamily{family.ipFamily}
				service.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: family.vip}}
				seed, cloud, node := newNSGTestTracker(t, service)
				vmNIC := cloud.nic
				slice := newServiceOwnedEndpointSlice("backends", service.Namespace, string(service.UID), family.addressType,
					[]discoveryv1.Endpoint{{Addresses: []string{family.address}, NodeName: ptr.To(node.Name),
						Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)}}})
				_, err := seed.kubeClient.DiscoveryV1().EndpointSlices(service.Namespace).Create(ctx, slice, metav1.CreateOptions{})
				assert.NoError(t, err)
				setTestNodeLister(t, seed, node)
				seed.ReconcileEndpointSlice(nil, slice)
				var requestsMu sync.Mutex
				var requests []armnetwork.ServiceGatewayUpdateAddressLocationsRequest
				failNext := false
				send := func(_ context.Context, request armnetwork.ServiceGatewayUpdateAddressLocationsRequest) error {
					requestsMu.Lock()
					defer requestsMu.Unlock()
					requests = append(requests, nsgCopy(request))
					if failNext {
						failNext = false
						return errors.New("withdrawal response lost")
					}
					for _, location := range request.AddressLocations {
						for _, address := range location.Addresses {
							if !slices.ContainsFunc(address.Services, func(uid *string) bool { return ptr.Deref(uid, "") == "svc-lb" }) {
								continue
							}
							cloud.mu.Lock()
							if assert.NotNil(t, cloud.nic.Properties.NetworkSecurityGroup) {
								target, err := seed.targetFromID(*cloud.nic.ID)
								assert.NoError(t, err)
								assert.Equal(t, strings.ToLower(*cloud.nic.Properties.ResourceGUID),
									nsgTagValue(cloud.groups[seed.groupName(target)].Tags, consts.ServiceGatewayNSGConfirmedNICGUIDTag),
									"published membership requires the current durable incarnation")
							}
							cloud.mu.Unlock()
						}
					}
					return nil
				}
				mockNSGLocationUpdates(t, seed, send)
				worker := &LocationsUpdater{diffTracker: seed, ctx: ctx, logger: seed.logger}
				worker.process(ctx)
				assert.True(t, seed.NRPResources.Locations[family.location].Addresses[family.address].Services.Has("svc-lb"))
				oldGUID := *cloud.nic.Properties.ResourceGUID
				if scenario == "legacy changed ARM ID" {
					for _, group := range cloud.groups {
						delete(group.Tags, consts.ServiceGatewayNSGConfirmedNICGUIDTag)
					}
				}
				currentService, err := seed.kubeClient.CoreV1().Services(service.Namespace).Get(ctx, service.Name, metav1.GetOptions{})
				assert.NoError(t, err)
				currentService.Annotations[consts.ServiceAnnotationAllowedIPRanges] = family.updatedSources
				service, err = seed.kubeClient.CoreV1().Services(service.Namespace).Update(ctx, currentService, metav1.UpdateOptions{})
				assert.NoError(t, err)
				replaced := scenario != "same NIC" && scenario != "ETag only"
				cloud.nic.Etag = ptr.To("changed-etag")
				if replaced {
					if scenario == "changed ARM ID" || scenario == "legacy changed ARM ID" {
						*vmNIC.ID += "-replacement"
					}
					cloud.nic = nsgCopy(cloud.nic)
					cloud.nic.ID = ptr.To(*vmNIC.ID)
					if scenario == "changed ARM ID" || scenario == "legacy changed ARM ID" {
						cloud.nic.Name = ptr.To("node-nic-replacement")
					}
					cloud.nic.Properties.ResourceGUID = ptr.To("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb")
					cloud.nic.Properties.NetworkSecurityGroup = nil
					for _, group := range cloud.groups {
						if scenario != "legacy changed ARM ID" {
							group.Properties.NetworkInterfaces = nil
						}
					}
				}
				if scenario == "failed withdrawal" {
					assert.NoError(t, seed.ReconcileInboundService(service))
					failNext = true
					worker.process(ctx)
					assert.True(t, seed.NRPResources.Locations[family.location].Addresses[family.address].Services.Has("svc-lb"))
					for _, group := range cloud.groups {
						assert.Equal(t, oldGUID, nsgTagValue(group.Tags, consts.ServiceGatewayNSGConfirmedNICGUIDTag))
					}
				}
				cloud.groupError = errors.New("NSG confirmation unavailable during restart")
				ctrl := gomock.NewController(t)
				clients := newOutboundMocks(ctrl)
				lbs := mock_loadbalancerclient.NewMockInterface(ctrl)
				clients.factory.EXPECT().GetLoadBalancerClient().Return(lbs).AnyTimes()
				clients.factory.EXPECT().GetSecurityGroupClient().Return(seed.networkClientFactory.GetSecurityGroupClient()).AnyTimes()
				inbound, err := AdmitInboundService(service)
				assert.NoError(t, err)
				pip, lb, _, err := buildInboundServiceResources("svc-lb", inbound, seed.config)
				assert.NoError(t, err)
				pip.Properties.IPAddress = ptr.To(family.vip)
				attachTestPublicIP(&pip, "svc-lb", seed.config)
				lb.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
				lbs.EXPECT().List(gomock.Any(), "network-rg").Return([]*armnetwork.LoadBalancer{&lb}, nil).AnyTimes()
				lbs.EXPECT().Get(gomock.Any(), "network-rg", "svc-lb", nil).Return(&lb, nil).AnyTimes()
				var lbWrites atomic.Int32
				lbs.EXPECT().CreateOrUpdate(gomock.Any(), "network-rg", "svc-lb", gomock.Any()).
					DoAndReturn(func(_ context.Context, _, _ string, value armnetwork.LoadBalancer) (*armnetwork.LoadBalancer, error) {
						lbWrites.Add(1)
						value.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
						return &value, nil
					}).AnyTimes()
				clients.nat.EXPECT().List(gomock.Any(), "network-rg").Return(nil, nil).AnyTimes()
				clients.pip.EXPECT().List(gomock.Any(), "network-rg").Return([]*armnetwork.PublicIPAddress{&pip}, nil).AnyTimes()
				clients.sgw.EXPECT().GetServices(gomock.Any(), "network-rg", "sgw").Return([]*armnetwork.ServiceGatewayService{{
					Name: ptr.To("svc-lb"), Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{ServiceType: ptr.To(armnetwork.ServiceTypeInbound)},
				}}, nil).AnyTimes()
				clients.sgw.EXPECT().GetAddressLocations(gomock.Any(), "network-rg", "sgw").Return([]*armnetwork.ServiceGatewayAddressLocationResponse{{
					AddressLocation: ptr.To(family.location), Addresses: []*armnetwork.ServiceGatewayAddress{{
						Address: ptr.To(family.address), Services: []*string{ptr.To("svc-lb")},
					}},
				}}, nil).AnyTimes()
				clients.sgw.EXPECT().UpdateAddressLocations(gomock.Any(), "network-rg", "sgw", gomock.Any()).
					DoAndReturn(func(ctx context.Context, _, _ string, request armnetwork.ServiceGatewayUpdateAddressLocationsRequest) error {
						return send(ctx, request)
					}).AnyTimes()
				start := func() *DiffTracker {
					t.Helper()
					tracker, err := InitializeFromCluster(ctx, seed.config, clients.factory, seed.computeClientFactory, cloud, seed.kubeClient)
					if !assert.NoError(t, err) || !assert.NotNil(t, tracker) {
						t.FailNow()
					}
					cleanupOnError(tracker)
					setTestNodeLister(t, tracker, node)
					return tracker
				}
				beforeRestart := len(requests)
				tracker := start()
				assert.Equal(t, !replaced, tracker.NRPResources.Locations[family.location].Addresses[family.address].Services.Has("svc-lb"),
					"restart must retain unchanged owners and withdraw changed incarnations despite NSG failures")
				assert.Greater(t, len(requests), beforeRestart)
				assert.Zero(t, cloud.groupDeletes, "startup must not erase the published owner's last durable evidence")
				cloud.groupError = nil
				worker = &LocationsUpdater{diffTracker: tracker, ctx: ctx, logger: tracker.logger}
				worker.process(ctx)
				serviceWorker := NewServiceUpdater(ctx, tracker, tracker.OnServiceCreationComplete, tracker.serviceUpdaterTrigger)
				serviceWorker.processBatch()
				serviceWorker.wg.Wait()
				serviceWorker.Stop()
				worker.process(ctx)
				assert.True(t, tracker.NRPResources.Locations[family.location].Addresses[family.address].Services.Has("svc-lb"))
				service.Spec.SessionAffinity = v1.ServiceAffinityClientIP
				_, err = seed.kubeClient.CoreV1().Services(service.Namespace).Update(ctx, service, metav1.UpdateOptions{})
				assert.NoError(t, err)
				beforeRejectedRestart := lbWrites.Load()
				tracker = start()
				worker = &LocationsUpdater{diffTracker: tracker, ctx: ctx, logger: tracker.logger}
				withReplacement := slice.DeepCopy()
				withReplacement.ResourceVersion = "2"
				withReplacement.Endpoints[0].Addresses = []string{family.replacement}
				tracker.ReconcileEndpointSlice(slice, withReplacement)
				worker.process(ctx)
				assert.False(t, tracker.NRPResources.Locations[family.location].Addresses[family.address].Services.Has("svc-lb"))
				assert.True(t, tracker.NRPResources.Locations[family.location].Addresses[family.replacement].Services.Has("svc-lb"),
					"a later rejected-spec restart must recover the current owner's policy, not an obsolete NIC's rules")
				assert.Equal(t, beforeRejectedRestart, lbWrites.Load())
				if scenario == "changed ARM ID" {
					assert.Equal(t, 1, cloud.groupDeletes, "a stale orphan can be deleted after another current owner is confirmed")
				}
			})
		}
	}
}

func TestNICPolicyInitializationRecoversHistoricalOwners(t *testing.T) {
	for _, tt := range []struct {
		name       string
		wantOwner  bool
		wantDrain  bool
		wantDelete int
	}{
		{"same NIC", true, false, 0},
		{"missing current GUID", true, false, 0},
		{"same NIC read failure", true, false, 0},
		{"changed NIC read failure", true, true, 0},
		{"recreated NIC relation failure", true, true, 0},
		{"current owner and stale footprint", true, false, 1},
		{"ambiguous historical owners", true, true, 0},
		{"legacy attached policy", true, false, 0},
		{"legacy unsettled policy", false, false, 0},
		{"legacy changed NIC", true, true, 0},
		{"legacy mismatched association", false, false, 0},
		{"legacy unsettled changed NIC", false, false, 0},
		{"first policy awaiting association", false, false, 0},
		{"first policy replaced NIC", false, false, 1},
		{"Node lookup failure", true, false, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			service := nsgKubeService("svc-lb", "20.0.0.0/8")
			if tt.name == "first policy awaiting association" || tt.name == "first policy replaced NIC" {
				delete(service.Annotations, consts.ServiceAnnotationAllowedIPRanges)
			}
			dt, cloud, node := newNSGTestTracker(t, service)
			vmNIC := cloud.nic
			setTestNodeLister(t, dt, node)
			addNSGTestBackend(dt, "svc-lb", "10.0.0.1", "10.1.0.1", "")
			mockNSGLocationUpdates(t, dt, func(context.Context, armnetwork.ServiceGatewayUpdateAddressLocationsRequest) error { return nil })
			worker := &LocationsUpdater{diffTracker: dt, ctx: ctx, logger: dt.logger}
			worker.process(ctx)
			assert.True(t, dt.NRPResources.Locations["10.0.0.1"].Addresses["10.1.0.1"].Services.Has("svc-lb"))
			if tt.name == "first policy awaiting association" || tt.name == "first policy replaced NIC" {
				service.Annotations[consts.ServiceAnnotationAllowedIPRanges] = "20.0.0.0/8"
				_, err := dt.kubeClient.CoreV1().Services(service.Namespace).Update(ctx, service, metav1.UpdateOptions{})
				assert.NoError(t, err)
				assert.NoError(t, dt.ReconcileInboundService(service))
				cloud.nicError = errors.New("first association was not applied")
				worker.process(ctx)
				assert.Nil(t, cloud.nic.Properties.NetworkSecurityGroup)
			}
			target, err := dt.targetFromID(*cloud.nic.ID)
			if !assert.NoError(t, err) {
				return
			}
			group := cloud.groups[dt.groupName(target)]
			if !assert.NotNil(t, group) {
				return
			}
			oldGUID := *cloud.nic.Properties.ResourceGUID
			if tt.name == "current owner and stale footprint" || tt.name == "ambiguous historical owners" {
				staleID := (*cloud.nic.ID)[:strings.LastIndex(*cloud.nic.ID, "/")+1] + "aaa-stale"
				staleTarget, err := dt.targetFromID(staleID)
				assert.NoError(t, err)
				stale, _, err := dt.desiredGroup(nil, staleTarget, node.Name, "eastus", nsgCopy(group.Properties.SecurityRules))
				assert.NoError(t, err)
				stale.Etag = ptr.To("stale-etag")
				stale.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
				stale.Tags[consts.ServiceGatewayNSGConfirmedNICGUIDTag] = ptr.To("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb")
				cloud.groups[*stale.Name] = &stale
			}
			switch tt.name {
			case "legacy changed NIC", "legacy mismatched association", "legacy unsettled changed NIC", "first policy replaced NIC":
				delete(group.Tags, consts.ServiceGatewayNSGConfirmedNICGUIDTag)
				*vmNIC.ID += "-replacement"
				cloud.nic = nsgCopy(cloud.nic)
				cloud.nic.ID, cloud.nic.Name = ptr.To(*vmNIC.ID), ptr.To("node-nic-replacement")
				cloud.nic.Properties.ResourceGUID = ptr.To("cccccccc-cccc-cccc-cccc-cccccccccccc")
				cloud.nic.Properties.NetworkSecurityGroup = nil
				if tt.name == "legacy mismatched association" {
					group.Properties.NetworkInterfaces = []*armnetwork.Interface{{ID: ptr.To(target.String() + "-unrelated")}}
				}
				if tt.name == "legacy unsettled changed NIC" {
					group.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateUpdating)
				}
			case "missing current GUID":
				cloud.nic.Properties.ResourceGUID = nil
			case "changed NIC read failure", "ambiguous historical owners":
				*vmNIC.ID += "-replacement"
				cloud.nic = nil
				for _, item := range cloud.groups {
					item.Properties.NetworkInterfaces = nil
				}
			case "same NIC read failure":
				cloud.nic = nil
			case "recreated NIC relation failure":
				cloud.nic.Properties.ResourceGUID = ptr.To("cccccccc-cccc-cccc-cccc-cccccccccccc")
				cloud.nic.Properties.VirtualMachine = nil
				cloud.nic.Properties.NetworkSecurityGroup = nil
				group.Properties.NetworkInterfaces = nil
			case "legacy attached policy", "legacy unsettled policy":
				delete(group.Tags, consts.ServiceGatewayNSGConfirmedNICGUIDTag)
				if tt.name == "legacy unsettled policy" {
					group.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateUpdating)
				}
			case "Node lookup failure":
				dt.kubeClient.(*fake.Clientset).PrependReactor("get", "nodes",
					func(k8stesting.Action) (bool, runtime.Object, error) {
						return true, nil, errors.New("Node API unavailable")
					})
			}
			for location, current := range dt.NRPResources.Locations {
				current.nodeOwner = nil
				dt.NRPResources.Locations[location] = current
			}
			assert.Empty(t, dt.pendingLocationUpdates)
			beforeGroupWrites, beforeNICWrites := cloud.groupWrites, cloud.nicWrites
			_, err = dt.discoverNICPolicies(ctx, map[string]*v1.Node{node.Name: node}, map[string]*v1.Service{"svc-lb": service})
			assert.NoError(t, err)
			owner := dt.NRPResources.Locations["10.0.0.1"].nodeOwner
			if !tt.wantOwner {
				assert.Nil(t, owner, "an unconfirmed policy is not historical publication authority")
			} else if assert.NotNil(t, owner, "confirmed physical ownership must survive initialization") {
				assert.Equal(t, tt.wantDrain, owner.draining, "only changed or ambiguous historical owners must drain")
				if tt.name == "ambiguous historical owners" {
					assert.Empty(t, owner.nicID, "conflicting history must not depend on inventory order")
					assert.Empty(t, owner.nicGUID)
				} else {
					assert.Equal(t, strings.ToLower(target.String()), owner.nicID)
					if tt.name == "legacy changed NIC" {
						assert.Empty(t, owner.nicGUID, "old ARM identity is drain evidence, not a learned current incarnation")
					} else {
						assert.Equal(t, oldGUID, owner.nicGUID)
					}
				}
			}
			assert.Equal(t, tt.wantDelete, cloud.groupDeletes, "preserve needed owner evidence; delete only a superseded orphan")
			assert.Equal(t, beforeGroupWrites, cloud.groupWrites, "owner discovery must not rewrite policy or its durable generation")
			assert.Equal(t, beforeNICWrites, cloud.nicWrites, "owner discovery must not repair associations")
		})
	}
}

func nsgInitializationClients(t *testing.T, seed *DiffTracker, serviceUIDs ...string) (*mock_azclient.MockClientFactory, *mock_servicegatewayclient.MockInterface) {
	t.Helper()
	ctrl := gomock.NewController(t)
	factory := seed.networkClientFactory.(*mock_azclient.MockClientFactory)
	gateway := mock_servicegatewayclient.NewMockInterface(ctrl)
	loadBalancers := mock_loadbalancerclient.NewMockInterface(ctrl)
	nats := mock_natgatewayclient.NewMockInterface(ctrl)
	publicIPs := mock_publicipaddressclient.NewMockInterface(ctrl)
	factory.EXPECT().GetServiceGatewayClient().Return(gateway).AnyTimes()
	factory.EXPECT().GetLoadBalancerClient().Return(loadBalancers).AnyTimes()
	factory.EXPECT().GetNatGatewayClient().Return(nats).AnyTimes()
	factory.EXPECT().GetPublicIPAddressClient().Return(publicIPs).AnyTimes()
	var services []*armnetwork.ServiceGatewayService
	var lbs []*armnetwork.LoadBalancer
	var pips []*armnetwork.PublicIPAddress
	for _, uid := range serviceUIDs {
		services = append(services, &armnetwork.ServiceGatewayService{
			Name: ptr.To(uid), Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{ServiceType: ptr.To(armnetwork.ServiceTypeInbound)},
		})
		pip, lb, _, err := buildInboundServiceResources(uid, &InboundConfig{
			FrontendPorts: []PortMapping{{Port: 80, Protocol: "TCP"}},
			BackendPorts:  []PortMapping{{Port: 8080, Protocol: "TCP"}},
		}, seed.config)
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		lb.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
		pip.Properties.IPAddress = ptr.To("203.0.113.1")
		attachTestPublicIP(&pip, uid, seed.config)
		lbs = append(lbs, &lb)
		pips = append(pips, &pip)
	}
	gateway.EXPECT().GetServices(gomock.Any(), "network-rg", "sgw").Return(services, nil).AnyTimes()
	gateway.EXPECT().GetAddressLocations(gomock.Any(), "network-rg", "sgw").Return(nil, nil).AnyTimes()
	loadBalancers.EXPECT().List(gomock.Any(), "network-rg").Return(lbs, nil).AnyTimes()
	loadBalancers.EXPECT().Get(gomock.Any(), "network-rg", gomock.Any(), nil).
		DoAndReturn(func(ctx context.Context, _, name string, _ *string) (*armnetwork.LoadBalancer, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			for _, lb := range lbs {
				if ptr.Deref(lb.Name, "") == name {
					return nsgCopy(lb), nil
				}
			}
			return nil, notFoundError()
		}).AnyTimes()
	nats.EXPECT().List(gomock.Any(), "network-rg").Return(nil, nil).AnyTimes()
	publicIPs.EXPECT().List(gomock.Any(), "network-rg").Return(pips, nil).AnyTimes()
	return factory, gateway
}

func TestInitializeFromClusterManagedNICNSGs(t *testing.T) {
	for _, scenario := range []string{"annotation absent", "slow NSG", "retry NSG", "invalid source policy"} {
		t.Run(scenario, func(t *testing.T) {
			service := nsgKubeService("svc-lb", "20.0.0.0/8")
			if scenario == "annotation absent" {
				service.Annotations = nil
			}
			service.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: "203.0.113.1"}}
			seed, cloud, node := newNSGTestTracker(t, service)
			if scenario == "invalid source policy" {
				service.Annotations[consts.ServiceAnnotationAllowedIPRanges] = ""
				_, err := seed.kubeClient.CoreV1().Services(service.Namespace).Update(context.Background(), service, metav1.UpdateOptions{})
				assert.NoError(t, err)
			}
			slice := newServiceOwnedEndpointSlice("endpoints", service.Namespace, string(service.UID), discoveryv1.AddressTypeIPv4,
				[]discoveryv1.Endpoint{{Addresses: []string{"10.1.0.1"}, NodeName: ptr.To(node.Name), Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)}}})
			_, err := seed.kubeClient.DiscoveryV1().EndpointSlices(service.Namespace).Create(context.Background(), slice, metav1.CreateOptions{})
			assert.NoError(t, err)

			factory, gateway := nsgInitializationClients(t, seed, "svc-lb")
			lbs := factory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
			lbs.EXPECT().CreateOrUpdate(gomock.Any(), "network-rg", "svc-lb", gomock.Any()).
				DoAndReturn(successfulLBWrite).AnyTimes()
			var publications atomic.Int32
			gateway.EXPECT().UpdateAddressLocations(gomock.Any(), "network-rg", "sgw", gomock.Any()).
				DoAndReturn(func(_ context.Context, _, _ string, request armnetwork.ServiceGatewayUpdateAddressLocationsRequest) error {
					if len(request.AddressLocations) == 0 {
						assert.Equal(t, "FullUpdate", string(ptr.Deref(request.Action, "")))
						return nil
					}
					if !assert.Len(t, request.AddressLocations, 1) {
						return fmt.Errorf("unexpected location count")
					}
					location := request.AddressLocations[0]
					assert.Equal(t, "10.0.0.1", ptr.Deref(location.AddressLocation, ""))
					if !assert.Len(t, location.Addresses, 1) {
						return fmt.Errorf("unexpected address count")
					}
					assert.Equal(t, "10.1.0.1", ptr.Deref(location.Addresses[0].Address, ""))
					assert.Equal(t, []*string{ptr.To("svc-lb")}, location.Addresses[0].Services)
					cloud.mu.Lock()
					defer cloud.mu.Unlock()
					if scenario == "annotation absent" {
						assert.Zero(t, cloud.nicWrites)
						assert.Empty(t, cloud.groups)
						publications.Add(1)
						return nil
					}
					assert.Equal(t, 1, cloud.nicWrites, "backend publication must follow NIC association")
					assert.Len(t, cloud.groups, 1)
					for _, group := range cloud.groups {
						assert.Equal(t, armnetwork.SecurityRuleAccessDeny,
							nsgTestAccess(t, group.Properties.SecurityRules, "40.1.2.3", "10.1.0.1", 8080, armnetwork.SecurityRuleProtocolTCP))
					}
					publications.Add(1)
					return nil
				}).AnyTimes()

			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			cloud.beforeWrite = func(ctx context.Context) {
				once.Do(func() { close(entered) })
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
			if scenario == "retry NSG" {
				cloud.groupError = errors.New("NSG temporarily unavailable")
				close(release)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			var tracker *DiffTracker
			var initErr error
			done := make(chan struct{})
			go func() {
				tracker, initErr = InitializeFromCluster(ctx, seed.config, factory, seed.computeClientFactory, seed.nodeProvider, seed.kubeClient)
				close(done)
			}()
			t.Cleanup(func() {
				cancel()
				<-done
				if tracker != nil {
					tracker.serviceUpdater.Stop()
					tracker.locationsUpdater.Stop()
				}
			})
			if scenario == "annotation absent" || scenario == "invalid source policy" {
				<-done
				assert.NoError(t, initErr)
				if assert.NotNil(t, tracker) {
					tracker.locationsUpdater.Stop()
				}
				cloud.mu.Lock()
				assert.Equal(t, 0, cloud.groupWrites)
				cloud.mu.Unlock()
				if scenario == "annotation absent" {
					assert.Equal(t, int32(1), publications.Load())
					if tracker != nil {
						tracker.mu.Lock()
						assert.Empty(t, tracker.dirtyNICPolicies)
						tracker.mu.Unlock()
					}
					for _, action := range seed.kubeClient.(*fake.Clientset).Actions() {
						assert.False(t, action.Matches("get", "nodes"), "unrestricted startup needs no per-node NSG pass")
					}
				} else {
					assert.Zero(t, publications.Load())
				}
				return
			}
			assert.Equal(t, int32(0), publications.Load())
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("LocationsUpdater did not attempt the source policy")
			}
			select {
			case <-done:
				assert.NoError(t, initErr, "controller startup must not wait on per-Service NSG work")
			case <-ctx.Done():
				t.Fatal("initialization did not release the normal controllers")
			}
			if scenario == "slow NSG" {
				close(release)
			} else {
				assert.Eventually(t, func() bool {
					cloud.mu.Lock()
					defer cloud.mu.Unlock()
					return cloud.groupWrites > 0
				}, 5*time.Second, time.Millisecond, "the first NSG attempt must fail before recovery")
				cloud.mu.Lock()
				assert.Equal(t, 0, cloud.nicWrites)
				assert.Equal(t, int32(0), publications.Load())
				cloud.groupError = nil
				cloud.mu.Unlock()
			}
			<-done
			assert.NoError(t, initErr)
			assert.NotNil(t, tracker)
			assert.Eventually(t, func() bool { return publications.Load() > 0 }, 5*time.Second, time.Millisecond)
		})
	}
}

func TestNICPolicyInitializationExtendsBaselineReconciliation(t *testing.T) {
	existing, added := nsgKubeService("existing-lb", "20.0.0.0/8"), nsgKubeService("added-lb", "40.0.0.0/8")
	existing.Spec.Ports[0].TargetPort = intstr.FromInt32(9090)
	dt, _, _ := newNSGTestTracker(t, existing, added)
	delete(dt.pendingServiceOps, "existing-lb")
	delete(dt.pendingServiceOps, "added-lb")
	dt.UpdateNRPLoadBalancers(SyncServicesReturnType{Removals: utilsets.NewString("added-lb")})
	services := map[string]*v1.Service{"existing-lb": existing, "added-lb": added}
	dt.reconcileServices(&SyncDiffTrackerReturnType{
		LoadBalancerUpdates: SyncServicesReturnType{Additions: utilsets.NewString("added-lb"), Removals: utilsets.NewString()},
		NATGatewayUpdates:   SyncServicesReturnType{Additions: utilsets.NewString(), Removals: utilsets.NewString()},
	}, services)
	assert.NotContains(t, dt.pendingServiceOps, "existing-lb", "the baseline function retains its additions-only contract")
	addedOperation := dt.pendingServiceOps["added-lb"]
	if !assert.NotNil(t, addedOperation) {
		return
	}
	state := addedOperation.State
	_, live, _, err := buildInboundServiceResources("existing-lb", &InboundConfig{
		FrontendPorts: []PortMapping{{Port: 80, Protocol: "TCP"}},
		BackendPorts:  []PortMapping{{Port: 8080, Protocol: "TCP"}},
	}, dt.config)
	assert.NoError(t, err)
	dt.prepareNICPolicyInitialization(services, map[string]*armnetwork.LoadBalancer{"existing-lb": &live}, nil)
	assert.Same(t, addedOperation, dt.pendingServiceOps["added-lb"], "the extension must not recreate the baseline operation")
	assert.Equal(t, state, addedOperation.State)
	assert.Equal(t, added.Namespace, addedOperation.Config.Namespace)
	assert.Equal(t, added.Name, addedOperation.Config.Name)
	recovered := dt.pendingServiceOps["existing-lb"]
	if !assert.NotNil(t, recovered) {
		return
	}
	assert.Nil(t, recovered.LastAppliedConfig)
	assert.Equal(t, []PortMapping{{Port: 8080, Protocol: "TCP"}}, recovered.RetainedBackendPorts)
	assert.Equal(t, existing.Namespace, recovered.Config.Namespace)
	assert.Equal(t, existing.Name, recovered.Config.Name)
	assert.NotNil(t, recovered.Config.InboundConfig.AllowedIPRanges)
	assert.True(t, dt.locationRecoveryPending)
}

func TestInitializeFromClusterConfirmsLBPortsBeforeProtectedPublication(t *testing.T) {
	service := nsgKubeService("svc-lb", "20.0.0.0/8")
	service.Spec.Ports[0].TargetPort = intstr.FromInt32(9090)
	service.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: "203.0.113.1"}}
	seed, cloud, node := newNSGTestTracker(t, service)
	slice := newServiceOwnedEndpointSlice("endpoints", service.Namespace, string(service.UID), discoveryv1.AddressTypeIPv4,
		[]discoveryv1.Endpoint{{Addresses: []string{"10.1.0.1"}, NodeName: ptr.To(node.Name), Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)}}})
	_, err := seed.kubeClient.DiscoveryV1().EndpointSlices(service.Namespace).Create(context.Background(), slice, metav1.CreateOptions{})
	assert.NoError(t, err)
	factory, gateway := nsgInitializationClients(t, seed, "svc-lb")
	lbs := factory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
	var livePort, publications atomic.Int32
	livePort.Store(8080)
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	lbs.EXPECT().CreateOrUpdate(gomock.Any(), "network-rg", "svc-lb", gomock.Any()).
		DoAndReturn(func(ctx context.Context, rg, name string, value armnetwork.LoadBalancer) (*armnetwork.LoadBalancer, error) {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if assert.Len(t, value.Properties.LoadBalancingRules, 1) {
				livePort.Store(*value.Properties.LoadBalancingRules[0].Properties.BackendPort)
			}
			return successfulLBWrite(ctx, rg, name, value)
		})
	gateway.EXPECT().UpdateAddressLocations(gomock.Any(), "network-rg", "sgw", gomock.Any()).
		DoAndReturn(func(_ context.Context, _, _ string, request armnetwork.ServiceGatewayUpdateAddressLocationsRequest) error {
			if len(request.AddressLocations) == 0 {
				assert.Equal(t, "FullUpdate", string(ptr.Deref(request.Action, "")))
				return nil
			}
			assert.Equal(t, int32(9090), livePort.Load())
			cloud.mu.Lock()
			defer cloud.mu.Unlock()
			if assert.Len(t, cloud.groups, 1) {
				for _, group := range cloud.groups {
					assert.Equal(t, armnetwork.SecurityRuleAccessDeny,
						nsgTestAccess(t, group.Properties.SecurityRules, "40.1.2.3", "10.1.0.1", livePort.Load(), armnetwork.SecurityRuleProtocolTCP))
				}
			}
			publications.Add(1)
			return nil
		}).AnyTimes()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var tracker *DiffTracker
	var initErr error
	done := make(chan struct{})
	go func() {
		tracker, initErr = InitializeFromCluster(ctx, seed.config, factory, seed.computeClientFactory, seed.nodeProvider, seed.kubeClient)
		close(done)
	}()
	t.Cleanup(func() {
		unblock()
		cancel()
		<-done
		if tracker != nil {
			tracker.serviceUpdater.Stop()
			tracker.locationsUpdater.Stop()
		}
	})
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("the recovered LB was not reconciled")
	}
	assert.Zero(t, publications.Load(), "desired port 9090 cannot authorize traffic while the live port is 8080")
	unblock()
	<-done
	assert.NoError(t, initErr)
	assert.Eventually(t, func() bool { return publications.Load() == 1 }, 5*time.Second, time.Millisecond)
}

func TestInitializeFromClusterRecoversReassignedNSGTupleAfterCorrectiveACK(t *testing.T) {
	old := nsgKubeService("old-lb", "20.0.0.0/8")
	seed, cloud, node := newNSGTestTracker(t, old)
	addNSGTestBackend(seed, "old-lb", "10.0.0.1", "10.1.0.1", "")
	prepareNSGTest(t, seed)
	operational := nsgTestExternalRule(103)
	for _, group := range cloud.groups {
		group.Properties.SecurityRules = append(group.Properties.SecurityRules, nsgCopy(operational))
	}
	assert.NoError(t, seed.kubeClient.CoreV1().Services(old.Namespace).Delete(context.Background(), old.Name, metav1.DeleteOptions{}))
	replacement := nsgKubeService("replacement-lb", "40.0.0.0/8")
	replacement.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: "203.0.113.2"}}
	_, err := seed.kubeClient.CoreV1().Services(replacement.Namespace).Create(context.Background(), replacement, metav1.CreateOptions{})
	assert.NoError(t, err)
	slice := newServiceOwnedEndpointSlice("endpoints", replacement.Namespace, string(replacement.UID), discoveryv1.AddressTypeIPv4,
		[]discoveryv1.Endpoint{{Addresses: []string{"10.1.0.1"}, NodeName: ptr.To(node.Name), Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)}}})
	_, err = seed.kubeClient.DiscoveryV1().EndpointSlices(replacement.Namespace).Create(context.Background(), slice, metav1.CreateOptions{})
	assert.NoError(t, err)
	factory, gateway := nsgInitializationClients(t, seed, "replacement-lb")
	lbs := factory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
	lbs.EXPECT().CreateOrUpdate(gomock.Any(), "network-rg", "replacement-lb", gomock.Any()).
		DoAndReturn(successfulLBWrite).AnyTimes()
	var recoveryCalls, publications atomic.Int32
	gateway.EXPECT().UpdateAddressLocations(gomock.Any(), "network-rg", "sgw", gomock.Any()).
		DoAndReturn(func(_ context.Context, _, _ string, request armnetwork.ServiceGatewayUpdateAddressLocationsRequest) error {
			cloud.mu.Lock()
			defer cloud.mu.Unlock()
			for _, group := range cloud.groups {
				assert.Contains(t, group.Properties.SecurityRules, operational, "recovery must preserve external rules before and after the corrective ACK")
			}
			if string(ptr.Deref(request.Action, "")) == "FullUpdate" {
				assert.Empty(t, request.AddressLocations)
				assert.Equal(t, 2, cloud.groupWrites, "old protection stays before a corrective ACK")
				if recoveryCalls.Add(1) == 1 {
					return context.DeadlineExceeded
				}
				return nil
			}
			assert.GreaterOrEqual(t, recoveryCalls.Load(), int32(2))
			for _, group := range cloud.groups {
				policies, err := decodeNSGServices(group.Properties.SecurityRules)
				assert.NoError(t, err)
				assert.NotContains(t, policies, "old-lb")
				assert.Contains(t, policies, "replacement-lb")
			}
			publications.Add(1)
			return nil
		}).AnyTimes()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tracker, err := InitializeFromCluster(ctx, seed.config, factory, seed.computeClientFactory, seed.nodeProvider, seed.kubeClient)
	if !assert.NoError(t, err) {
		return
	}
	t.Cleanup(func() {
		cancel()
		tracker.serviceUpdater.Stop()
		tracker.locationsUpdater.Stop()
	})
	assert.Eventually(t, func() bool { return publications.Load() == 1 }, 5*time.Second, time.Millisecond)
}

func TestInitializeFromClusterLeavesNSGConflictsToLiveReconciliation(t *testing.T) {
	first, second := nsgKubeService("first-lb", "20.0.0.0/8"), nsgKubeService("second-lb", "40.0.0.0/8")
	for _, service := range []*v1.Service{first, second} {
		service.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: "203.0.113.1"}}
	}
	seed, cloud, node := newNSGTestTracker(t, first, second)
	for _, service := range []*v1.Service{first, second} {
		slice := newServiceOwnedEndpointSlice(service.Name+"-endpoints", service.Namespace, string(service.UID), discoveryv1.AddressTypeIPv4,
			[]discoveryv1.Endpoint{{Addresses: []string{"10.1.0.1"}, NodeName: ptr.To(node.Name), Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)}}})
		_, err := seed.kubeClient.DiscoveryV1().EndpointSlices(service.Namespace).Create(context.Background(), slice, metav1.CreateOptions{})
		assert.NoError(t, err)
	}
	_, err := seed.kubeClient.CoreV1().Nodes().Create(context.Background(), &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "unrelated", UID: "unrelated"},
		Status:     v1.NodeStatus{Addresses: []v1.NodeAddress{{Type: v1.NodeInternalIP, Address: "10.0.0.2"}}},
	}, metav1.CreateOptions{})
	assert.NoError(t, err)
	factory, gateway := nsgInitializationClients(t, seed, "first-lb", "second-lb")
	lbs := factory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
	lbs.EXPECT().CreateOrUpdate(gomock.Any(), "network-rg", gomock.Any(), gomock.Any()).
		DoAndReturn(successfulLBWrite).AnyTimes()
	var publications atomic.Int32
	gateway.EXPECT().UpdateAddressLocations(gomock.Any(), "network-rg", "sgw", gomock.Any()).
		DoAndReturn(func(_ context.Context, _, _ string, request armnetwork.ServiceGatewayUpdateAddressLocationsRequest) error {
			if len(request.AddressLocations) > 0 {
				assert.Len(t, request.AddressLocations[0].Addresses[0].Services, 2)
				publications.Add(1)
			}
			return nil
		}).AnyTimes()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tracker, err := InitializeFromCluster(ctx, seed.config, factory, seed.computeClientFactory, seed.nodeProvider, seed.kubeClient)
	if !assert.NoError(t, err, "NSG conflicts must not prevent the normal controllers from starting") {
		return
	}
	t.Cleanup(func() {
		cancel()
		tracker.serviceUpdater.Stop()
		tracker.locationsUpdater.Stop()
	})
	recorder := record.NewFakeRecorder(20)
	tracker.SetEventRecorder(recorder)
	select {
	case event := <-recorder.Events:
		assert.Contains(t, event, consts.ServiceGatewaySourceRangeConflictReason)
	case <-ctx.Done():
		t.Fatal("source conflict was not reported")
	}
	assert.Zero(t, publications.Load())
	for _, service := range []*v1.Service{first, second} {
		service.Annotations = nil
		updated, err := seed.kubeClient.CoreV1().Services(service.Namespace).Update(ctx, service, metav1.UpdateOptions{})
		assert.NoError(t, err)
		assert.NoError(t, tracker.ReconcileInboundService(updated))
	}
	assert.Eventually(t, func() bool { return publications.Load() == 1 }, 5*time.Second, time.Millisecond)
	cloud.mu.Lock()
	assert.Zero(t, cloud.groupWrites, "corrected unrestricted Services need no managed NSG")
	cloud.mu.Unlock()
}

func TestInitializeFromClusterCleansOrphanedNICNSGs(t *testing.T) {
	for _, scenario := range []string{"missing NIC", "live NIC", "live detached NIC", "foreign NSG", "delete failure", "interrupted cleanup"} {
		t.Run(scenario, func(t *testing.T) {
			service := nsgKubeService("svc-lb", "20.0.0.0/8")
			seed, cloud, node := newNSGTestTracker(t, service)
			addNSGTestBackend(seed, "svc-lb", "10.0.0.1", "10.1.0.1", "")
			prepareNSGTest(t, seed)
			assert.NoError(t, seed.kubeClient.CoreV1().Nodes().Delete(context.Background(), node.Name, metav1.DeleteOptions{}))
			assert.NoError(t, seed.kubeClient.CoreV1().Services(service.Namespace).Delete(context.Background(), service.Name, metav1.DeleteOptions{}))
			if scenario != "live NIC" {
				for _, group := range cloud.groups {
					group.Properties.NetworkInterfaces = nil
				}
			}
			if scenario != "live NIC" && scenario != "live detached NIC" {
				cloud.nic = nil
			}
			if scenario == "live detached NIC" {
				cloud.nic.Properties.NetworkSecurityGroup = nil
			}
			if scenario == "foreign NSG" {
				for _, group := range cloud.groups {
					group.Tags[consts.ServiceGatewayNSGOwnerTag] = ptr.To("another-owner")
				}
			}
			if scenario == "delete failure" {
				cloud.groupDeleteError = errors.New("delete temporarily failed")
			}
			if scenario == "interrupted cleanup" {
				target, err := seed.targetFromID("/subscriptions/compute-sub/resourceGroups/node-rg/providers/Microsoft.Network/networkInterfaces/other-nic")
				assert.NoError(t, err)
				group, _, err := seed.desiredGroup(nil, target, "other-node", "eastus", nil)
				assert.NoError(t, err)
				group.Etag = ptr.To("other-nsg-etag")
				group.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
				cloud.groups[*group.Name] = &group
			}
			factory, gateway := nsgInitializationClients(t, seed)
			gateway.EXPECT().UpdateAddressLocations(gomock.Any(), "network-rg", "sgw", gomock.Any()).
				DoAndReturn(func(_ context.Context, _, _ string, request armnetwork.ServiceGatewayUpdateAddressLocationsRequest) error {
					assert.Equal(t, "FullUpdate", string(ptr.Deref(request.Action, "")))
					assert.Empty(t, request.AddressLocations)
					return nil
				}).AnyTimes()
			initialize := func(interrupt bool) (*DiffTracker, error) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				t.Cleanup(cancel)
				if interrupt {
					cloud.afterDelete = cancel
				}
				tracker, err := InitializeFromCluster(ctx, seed.config, factory, seed.computeClientFactory, seed.nodeProvider, seed.kubeClient)
				if tracker != nil {
					cancel()
					tracker.serviceUpdater.Stop()
					tracker.locationsUpdater.Stop()
				}
				return tracker, err
			}
			tracker, err := initialize(scenario == "interrupted cleanup")
			switch scenario {
			case "delete failure", "interrupted cleanup":
				assert.Error(t, err)
				assert.Nil(t, tracker)
				assert.Len(t, cloud.groups, 1)
				if scenario == "interrupted cleanup" {
					assert.ErrorIs(t, err, context.Canceled)
					assert.Equal(t, 1, cloud.groupDeletes, "one completed deletion survives interruption")
				}
				cloud.groupDeleteError, cloud.afterDelete = nil, nil
				tracker, err = initialize(false)
				assert.NoError(t, err)
				assert.NotNil(t, tracker)
				assert.Empty(t, cloud.groups, "the next initialization completes the remaining cleanup")
			case "live NIC", "live detached NIC":
				assert.NoError(t, err)
				assert.NotNil(t, tracker)
				assert.Len(t, cloud.groups, 1)
				assert.Zero(t, cloud.groupDeletes)
				cloud.nic = nil
				for _, group := range cloud.groups {
					group.Properties.NetworkInterfaces = nil
				}
				_, err = initialize(false)
				assert.NoError(t, err)
				assert.Empty(t, cloud.groups, "a later initialization cleans the now-missing NIC")
			case "foreign NSG":
				assert.NoError(t, err)
				assert.Len(t, cloud.groups, 1)
				assert.Zero(t, cloud.groupDeletes)
			default:
				assert.NoError(t, err)
				assert.NotNil(t, tracker)
				assert.Empty(t, cloud.groups)
			}
			deletions := cloud.groupDeletes
			_, err = initialize(false)
			assert.NoError(t, err)
			assert.Equal(t, deletions, cloud.groupDeletes, "repeated initialization is idempotent")
		})
	}
}

// TestInitializeFromCluster_SeedsClusterAddressFamiliesFromNodes pins the production wiring: the
// Node lister is published only after InitializeFromCluster returns, so initialization must take
// the cluster's address families from the Node list it fetches itself. Without this the startup
// create path provisions IPv4-only NAT Gateways on a dual-stack cluster, and outbound has no update
// path to correct them.
func TestInitializeFromCluster_SeedsClusterAddressFamiliesFromNodes(t *testing.T) {
	initWithNodes := func(t *testing.T, nodes ...*v1.Node) *DiffTracker {
		t.Helper()
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockFactory := mock_azclient.NewMockClientFactory(ctrl)
		mockSGW := mock_servicegatewayclient.NewMockInterface(ctrl)
		mockLB := mock_loadbalancerclient.NewMockInterface(ctrl)
		mockNAT := mock_natgatewayclient.NewMockInterface(ctrl)
		mockPIP := mock_publicipaddressclient.NewMockInterface(ctrl)
		mockNSG := mock_securitygroupclient.NewMockInterface(ctrl)

		mockFactory.EXPECT().GetServiceGatewayClient().Return(mockSGW).AnyTimes()
		mockFactory.EXPECT().GetLoadBalancerClient().Return(mockLB).AnyTimes()
		mockFactory.EXPECT().GetNatGatewayClient().Return(mockNAT).AnyTimes()
		mockFactory.EXPECT().GetPublicIPAddressClient().Return(mockPIP).AnyTimes()
		mockFactory.EXPECT().GetSecurityGroupClient().Return(mockNSG)
		mockNSG.EXPECT().List(gomock.Any(), "rg").Return(nil, nil)

		mockSGW.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return(nil, nil).AnyTimes()
		mockSGW.EXPECT().GetAddressLocations(gomock.Any(), "rg", "sgw").Return(nil, nil).AnyTimes()
		mockSGW.EXPECT().UpdateAddressLocations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		mockSGW.EXPECT().UpdateServices(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		mockLB.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()
		mockNAT.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()
		mockPIP.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()

		objects := make([]runtime.Object, 0, len(nodes))
		for _, node := range nodes {
			objects = append(objects, node)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		dt, err := InitializeFromCluster(ctx, testConfig(), mockFactory, mockFactory, &nsgTestCloud{}, fake.NewSimpleClientset(objects...))
		assert.NoError(t, err)
		if dt == nil {
			t.Fatal("InitializeFromCluster returned no tracker")
		}
		return dt
	}

	node := func(name string, ips ...string) *v1.Node {
		addrs := make([]v1.NodeAddress, 0, len(ips))
		for _, ip := range ips {
			addrs = append(addrs, v1.NodeAddress{Type: v1.NodeInternalIP, Address: ip})
		}
		return &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: v1.NodeStatus{Addresses: addrs}}
	}

	dual := initWithNodes(t, node("dual", "10.0.0.1", "fd00::1"))
	assert.Equal(t, map[string][]string{"dual": {"10.0.0.1", "fd00::1"}}, dual.startupNodeIPs)
	assert.True(t, dual.clusterHasIPv6.Load(),
		"a dual-stack cluster must be observed during init, while no Node lister exists yet")
	dual.mu.Lock()
	dualFamilies := dual.outboundIPFamiliesLocked()
	dual.mu.Unlock()
	assert.Equal(t, []string{"IPv4", "IPv6"}, dualFamilies)

	// CONTROL: an IPv4-only cluster reaches the opposite conclusion through the same code path, so
	// the assertion above is not satisfied by a default.
	v4Only := initWithNodes(t, node("v4", "10.0.0.1"))
	assert.False(t, v4Only.clusterHasIPv6.Load(),
		"an IPv4-only cluster must not be charged for an unused IPv6 address")
	v4Only.mu.Lock()
	v4Families := v4Only.outboundIPFamiliesLocked()
	v4Only.mu.Unlock()
	assert.Equal(t, []string{"IPv4"}, v4Families)
}

func TestFetchServiceGatewayServices_RecordsNATGatewaysAndSkipsDefault(t *testing.T) {
	natID := func(rg, name string) string {
		return "/subscriptions/sub/resourceGroups/" + rg + "/providers/Microsoft.Network/natGateways/" + name
	}
	outbound := func(name, natGatewayID string, isDefault bool) *armnetwork.ServiceGatewayService {
		return &armnetwork.ServiceGatewayService{Name: ptr.To(name), Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{
			ServiceType: ptr.To(armnetwork.ServiceTypeOutbound), PublicNatGatewayID: ptr.To(natGatewayID), IsDefault: ptr.To(isDefault)}}
	}
	for _, tc := range []struct {
		name, serviceName, resourceGroup, gatewayName string
		protectedNames                                []string
	}{
		{name: "managed default", serviceName: "default-natgw", resourceGroup: "rg", gatewayName: "default-natgw",
			protectedNames: []string{"default-natgw"}},
		{name: "BYO default", serviceName: "default-natgw", resourceGroup: "vnet-rg", gatewayName: "corp-nat",
			protectedNames: []string{"default-natgw"}},
		{name: "default identified by flag", serviceName: "custom-default", resourceGroup: "rg", gatewayName: "byo-nat",
			protectedNames: []string{"custom-default", "byo-nat"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			mockFactory := mock_azclient.NewMockClientFactory(ctrl)
			mockSGW := mock_servicegatewayclient.NewMockInterface(ctrl)
			mockFactory.EXPECT().GetServiceGatewayClient().Return(mockSGW).AnyTimes()
			mockSGW.EXPECT().GetServices(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*armnetwork.ServiceGatewayService{
				outbound(tc.serviceName, natID(tc.resourceGroup, tc.gatewayName), true),
				outbound("egress-a-natgw", natID("rg", "egress-a-natgw"), false),
				outbound("Byo-natgw", natID("vnet-rg", "byo"), false),
			}, nil)

			nrp := &NRPState{LoadBalancers: utilsets.NewString(), NATGateways: utilsets.NewString(), Locations: map[string]NRPLocation{}}
			assert.NoError(t, fetchServiceGatewayServices(context.Background(), testConfig(), mockFactory, nrp))
			assert.ElementsMatch(t, []string{"egress-a-natgw", "byo-natgw"}, nrp.NATGateways.UnsortedList())
			assert.Equal(t, map[string]string{"egress-a-natgw": natID("rg", "egress-a-natgw"), "byo-natgw": natID("vnet-rg", "byo")}, nrp.OutboundNATGatewayIDs)
			if assert.NotNil(t, nrp.ReservedOutboundServices) {
				assert.ElementsMatch(t, []string{tc.serviceName}, nrp.ReservedOutboundServices.UnsortedList())
			}
			if assert.NotNil(t, nrp.UnmanagedNATGateways) {
				assert.ElementsMatch(t, tc.protectedNames, nrp.UnmanagedNATGateways.UnsortedList())
			}

			k8s := newK8sStateForSeeders()
			k8s.Egresses.Insert(tc.serviceName, "byo-natgw", "new-natgw")
			dt, err := New(logr.Discard(), k8s, *nrp, testConfig(), mockFactory, mockFactory, &nsgTestCloud{}, fake.NewSimpleClientset())
			if !assert.NoError(t, err) {
				return
			}
			assert.False(t, dt.K8sResources.Egresses.Has(tc.serviceName))
			result := dt.GetSyncNRPNATGateways()
			assert.ElementsMatch(t, []string{"new-natgw"}, result.Additions.UnsortedList())
			assert.ElementsMatch(t, []string{"egress-a-natgw"}, result.Removals.UnsortedList())
			assert.Equal(t, natID("vnet-rg", "byo"), dt.byoNATGatewayID("byo-natgw"))
		})
	}
}

func TestFetchAzureNATGateways_MarksNATGatewaysNotCreatedByThisController(t *testing.T) {
	cfg := testConfig()
	pip := func(rg, name string) *armnetwork.SubResource {
		return &armnetwork.SubResource{ID: ptr.To("/subscriptions/sub/resourceGroups/" + rg + "/providers/Microsoft.Network/publicIPAddresses/" + name)}
	}
	nat := func(name string, tags map[string]*string, props armnetwork.NatGatewayPropertiesFormat) *armnetwork.NatGateway {
		return &armnetwork.NatGateway{Name: ptr.To(name), Tags: tags, Properties: &props}
	}
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mockFactory := mock_azclient.NewMockClientFactory(ctrl)
	mockNAT := mock_natgatewayclient.NewMockInterface(ctrl)
	mockFactory.EXPECT().GetNatGatewayClient().Return(mockNAT).AnyTimes()
	mockNAT.EXPECT().List(gomock.Any(), "rg").Return([]*armnetwork.NatGateway{
		nat("tagged", managedResourceTags(), armnetwork.NatGatewayPropertiesFormat{}),
		nat("untagged", nil, armnetwork.NatGatewayPropertiesFormat{PublicIPAddresses: []*armnetwork.SubResource{pip("RG", "Untagged-pip")},
			PublicIPAddressesV6: []*armnetwork.SubResource{pip("rg", "untagged-pip-v6")}}),
		nat("no-addresses", nil, armnetwork.NatGatewayPropertiesFormat{}),
		nat("unknown-marker", map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("x")}, armnetwork.NatGatewayPropertiesFormat{}),
		nat("empty-tag", map[string]*string{consts.ServiceGatewayManagedTagKey: nil}, armnetwork.NatGatewayPropertiesFormat{}),
		nat("old-identity", map[string]*string{"k8s-azure-egress-identity": ptr.To("old-identity")}, armnetwork.NatGatewayPropertiesFormat{}),
		nat("uppercase", map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("OUTBOUND")}, armnetwork.NatGatewayPropertiesFormat{}),
		nat("inbound", map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("inbound")}, armnetwork.NatGatewayPropertiesFormat{}),
		nat("foreign-address", nil, armnetwork.NatGatewayPropertiesFormat{PublicIPAddresses: []*armnetwork.SubResource{pip("rg", "corp-ip")}}),
	}, nil)

	nrp := &NRPState{}
	names, err := fetchAzureNATGateways(context.Background(), cfg, mockFactory, nrp)
	assert.NoError(t, err)
	assert.Equal(t, 9, names.Len(), "every NAT Gateway still counts as existing")
	if assert.NotNil(t, nrp.UnmanagedNATGateways) {
		assert.ElementsMatch(t, []string{"untagged", "no-addresses", "unknown-marker", "empty-tag", "old-identity", "uppercase", "inbound", "foreign-address"},
			nrp.UnmanagedNATGateways.UnsortedList())
	}
}

func TestNewTracksOnlyBYONATGateways(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	nrp := emptyNRPState()
	nrp.OutboundNATGatewayIDs = map[string]string{
		"managed":  "/subscriptions/sub/resourceGroups/RG/providers/Microsoft.Network/natGateways/managed",
		"byo":      "/subscriptions/sub/resourceGroups/vnet-rg/providers/Microsoft.Network/natGateways/byo",
		"othersub": "/subscriptions/other/resourceGroups/rg/providers/Microsoft.Network/natGateways/othersub",
	}
	cfg := testConfig()
	factory := mock_azclient.NewMockClientFactory(ctrl)
	dt, err := New(logr.Discard(), K8sState{Services: utilsets.NewString(), Egresses: utilsets.NewString(), Nodes: map[string]Node{}},
		nrp, cfg, factory, factory, &nsgTestCloud{}, fake.NewSimpleClientset())
	if !assert.NoError(t, err) {
		return
	}
	assert.Empty(t, dt.byoNATGatewayID("managed"))
	assert.Equal(t, nrp.OutboundNATGatewayIDs["byo"], dt.byoNATGatewayID("BYO"))
	assert.Empty(t, dt.byoNATGatewayID("othersub"), "a NAT Gateway in another subscription cannot be read or unlinked through this cluster's clients")
	assert.Nil(t, dt.NRPResources.OutboundNATGatewayIDs)
	assert.Len(t, nrp.OutboundNATGatewayIDs, 3, "the caller's startup snapshot must not be mutated")
}

func TestRecoverUnregisteredBYOLinks(t *testing.T) {
	cfg := testConfig()
	boom := errors.New("ARM unavailable")
	linked := byoNATGateway("recovery")
	linked.Properties.ServiceGateway = &armnetwork.SubResource{ID: ptr.To(cfg.ServiceGatewayResourceID())}
	unlinked := byoNATGateway("recovery")
	foreign := byoNATGateway("recovery")
	foreign.Properties.ServiceGateway = &armnetwork.SubResource{ID: ptr.To("another-service-gateway")}
	unknown := byoNATGateway("recovery")
	unknown.Properties = nil

	for _, tc := range []struct {
		name        string
		raw         string
		groups      []string
		gateway     *armnetwork.NatGateway
		readErr     error
		active      bool
		registered  bool
		noFinalizer bool
		wantReads   int
		wantTarget  bool
		wantErr     string
	}{
		{name: "linked departed member", groups: []string{byoNATGatewayRG}, gateway: linked, wantReads: 1, wantTarget: true},
		{name: "same target is read once", groups: []string{byoNATGatewayRG, byoNATGatewayRG}, gateway: linked, wantReads: 1, wantTarget: true},
		{name: "a reserved raw label does not discard a declared cleanup target", raw: "default-natgw", groups: []string{byoNATGatewayRG}, gateway: linked, wantReads: 1, wantTarget: true},
		{name: "active member without addresses keeps the gateway", groups: []string{byoNATGatewayRG}, active: true},
		{name: "registered identity is not rediscovered", groups: []string{byoNATGatewayRG}, registered: true},
		{name: "reserved identity", raw: "default", groups: []string{byoNATGatewayRG}},
		{name: "no finalizer means no cleanup claim", groups: []string{byoNATGatewayRG}, noFinalizer: true},
		{name: "managed selection", groups: []string{""}},
		{name: "invalid group", groups: []string{"invalid/rg"}},
		{name: "node group is not BYO", groups: []string{"RG"}},
		{name: "gateway already gone", groups: []string{byoNATGatewayRG}, readErr: notFoundError(), wantReads: 1},
		{name: "no backlink", groups: []string{byoNATGatewayRG}, gateway: unlinked, wantReads: 1},
		{name: "another gateway's backlink", groups: []string{byoNATGatewayRG}, gateway: foreign, wantReads: 1},
		{name: "read failure keeps recovery incomplete", groups: []string{byoNATGatewayRG}, readErr: boom, wantReads: 1, wantErr: "ARM unavailable"},
		{name: "unreadable properties keep recovery incomplete", groups: []string{byoNATGatewayRG}, gateway: unknown, wantReads: 1, wantErr: "cleanup link state is unknown"},
		{name: "permission refusal permits manual cleanup", groups: []string{byoNATGatewayRG}, readErr: &azcore.ResponseError{StatusCode: http.StatusForbidden}, wantReads: 1},
		{name: "conflicting linked targets are not guessed", groups: []string{byoNATGatewayRG, "another-rg"}, gateway: linked, wantReads: 2, wantErr: "conflicting unregistered BYO cleanup targets"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := tc.raw
			if raw == "" {
				raw = "recovery"
			}
			identity := outboundServiceName(raw)
			pods := &v1.PodList{}
			for i, group := range tc.groups {
				pod := egressTestPod(fmt.Sprintf("departed-%d", i), types.UID(fmt.Sprintf("uid-%d", i)), raw, group)
				pod.DeletionTimestamp = ptr.To(metav1.Now())
				if !tc.noFinalizer {
					pod.Finalizers = []string{ServiceGatewayPodCleanupFinalizer}
				}
				pods.Items = append(pods.Items, *pod)
			}
			if tc.active {
				pods.Items = append(pods.Items, *egressTestPod("active", "active-uid", strings.ToUpper(raw), byoNATGatewayRG))
			}
			m := newOutboundMocks(gomock.NewController(t))
			if tc.wantReads > 0 {
				m.nat.EXPECT().Get(gomock.Any(), gomock.Any(), raw, nil).
					DoAndReturn(func(_ context.Context, group, _ string, _ *string) (*armnetwork.NatGateway, error) {
						if tc.readErr != nil {
							return nil, tc.readErr
						}
						result := *tc.gateway
						result.ID = ptr.To(fmt.Sprintf(consts.NatGatewayIDTemplate, "sub", group, raw))
						result.Name = ptr.To(raw)
						return &result, nil
					}).Times(tc.wantReads)
			}
			dt := newTestDiffTracker()
			dt.config, dt.networkClientFactory = cfg, m.factory
			if tc.registered {
				dt.NRPResources.NATGateways.Insert(identity)
			}
			recovered, err := dt.recoverUnregisteredBYOLinks(context.Background(), pods)
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
				assert.Empty(t, recovered)
			} else {
				assert.NoError(t, err)
				if tc.wantTarget {
					assert.Equal(t, []string{identity}, recovered)
					assert.Equal(t, fmt.Sprintf(consts.NatGatewayIDTemplate, "sub", byoNATGatewayRG, raw), dt.byoNATGatewayID(identity))
				} else {
					assert.Empty(t, recovered)
					assert.Empty(t, dt.byoNATGatewayID(identity))
				}
			}
			assert.Empty(t, dt.pendingServiceOps)
			assert.Empty(t, dt.serviceUpdaterTrigger)
			assert.Empty(t, dt.locationsUpdaterTrigger)
		})
	}
}

func TestRecoverStuckFinalizers_UnregisteredBYOLinkOwnsFinalizer(t *testing.T) {
	for _, tc := range []struct {
		name       string
		registered bool
		noIPs      bool
		live       bool
		completed  bool
	}{
		{name: "unregistered"},
		{name: "unregistered without addresses", noIPs: true},
		{name: "completed unregistered member", completed: true},
		{name: "registered control", registered: true},
		{name: "live member is not recovered", live: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := byoPod("recovery", byoNATGatewayRG)
			identity := outboundServiceName("recovery")
			pod.Finalizers = []string{ServiceGatewayPodCleanupFinalizer}
			pod.Status.HostIP, pod.Status.PodIP = "10.0.0.1", "10.244.0.9"
			if tc.noIPs {
				pod.Status.HostIP, pod.Status.PodIP = "", ""
			}
			if tc.completed {
				pod.Status.Phase = v1.PodSucceeded
			} else if !tc.live {
				pod.DeletionTimestamp = ptr.To(metav1.Now())
			}
			dt := newTestDiffTracker()
			dt.kubeClient = fake.NewSimpleClientset(pod)
			dt.setBYONATGatewayID(identity, byoNATGatewayARMID("recovery"))
			if tc.registered {
				dt.NRPResources.NATGateways.Insert(identity)
			}
			recoverStuckFinalizers(context.Background(), dt, nil, &v1.PodList{Items: []v1.Pod{*pod}}, nil, nil, nil)
			pending := dt.pendingPodDeletions["ns/pod"]
			if tc.live {
				assert.Nil(t, pending)
			} else if assert.NotNil(t, pending) {
				assert.Equal(t, !tc.registered, pending.IsLastPod)
				assert.Equal(t, tc.noIPs, pending.VerifyServiceDrain)
				assert.True(t, pending.RecoveredAtStartup)
				assert.Equal(t, string(pod.UID), pending.UID)
			}
		})
	}
}

func TestInitializeFromClusterRecoversUnregisteredBYOLinks(t *testing.T) {
	for _, tc := range []struct {
		name           string
		registered     bool
		noAddresses    bool
		completed      bool
		dualStack      bool
		failUnlinkOnce bool
		recoveryErr    error
		noProperties   bool
		unlabelled     bool
		emptyLabel     bool
	}{
		{name: "successful link before failed registration"},
		{name: "addresses already cleared", noAddresses: true},
		{name: "completed member", completed: true},
		{name: "dual-stack member", dualStack: true},
		{name: "transient unlink is retried before release", failUnlinkOnce: true},
		{name: "registered restart control", registered: true},
		{name: "registered live label removed", registered: true, unlabelled: true},
		{name: "registered deleting empty label dual-stack", registered: true, unlabelled: true, emptyLabel: true, dualStack: true, failUnlinkOnce: true},
		{name: "failed discovery keeps the finalizer", recoveryErr: errors.New("discovery unavailable")},
		{name: "unknown link state keeps the finalizer", noProperties: true},
		{name: "permission refusal permits manual repair", recoveryErr: &azcore.ResponseError{StatusCode: http.StatusForbidden}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			const raw = "startup-egress"
			identity := outboundServiceName(raw)
			cfg := testConfig()
			pod := byoPod(raw, byoNATGatewayRG)
			pod.Finalizers = []string{ServiceGatewayPodCleanupFinalizer}
			pod.Spec.NodeName = "node"
			pod.Status.Phase = v1.PodRunning
			pod.Status.HostIP, pod.Status.PodIP = "10.0.0.1", "10.244.0.9"
			pod.Status.HostIPs = []v1.HostIP{{IP: pod.Status.HostIP}}
			pod.Status.PodIPs = []v1.PodIP{{IP: pod.Status.PodIP}}
			node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"},
				Status: v1.NodeStatus{Addresses: []v1.NodeAddress{{Type: v1.NodeInternalIP, Address: pod.Status.HostIP}}}}
			if tc.dualStack {
				pod.Status.HostIPs = append(pod.Status.HostIPs, v1.HostIP{IP: "fd00::1"})
				pod.Status.PodIPs = append(pod.Status.PodIPs, v1.PodIP{IP: "fd01::9"})
				node.Status.Addresses = append(node.Status.Addresses, v1.NodeAddress{Type: v1.NodeInternalIP, Address: "fd00::1"})
			}
			kube := fake.NewSimpleClientset(pod, node)
			ctrl := gomock.NewController(t)
			m := newOutboundMocks(ctrl)
			nsg := mock_securitygroupclient.NewMockInterface(ctrl)
			m.factory.EXPECT().GetSecurityGroupClient().Return(nsg).AnyTimes()
			nsg.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()
			lb := mock_loadbalancerclient.NewMockInterface(ctrl)
			m.factory.EXPECT().GetLoadBalancerClient().Return(lb).AnyTimes()
			lb.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()
			m.nat.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()
			m.pip.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()
			var locations []*armnetwork.ServiceGatewayAddressLocationResponse
			if tc.unlabelled {
				locations = []*armnetwork.ServiceGatewayAddressLocationResponse{{
					AddressLocation: ptr.To("10.0.0.1"),
					Addresses: []*armnetwork.ServiceGatewayAddress{{
						Address: ptr.To("10.244.0.9"), Services: []*string{ptr.To(identity)},
					}},
				}}
				if tc.dualStack {
					locations = append(locations, &armnetwork.ServiceGatewayAddressLocationResponse{
						AddressLocation: ptr.To("fd00::1"),
						Addresses: []*armnetwork.ServiceGatewayAddress{{
							Address: ptr.To("fd01::9"), Services: []*string{ptr.To(identity)},
						}},
					})
				}
				m.sgw.EXPECT().UpdateAddressLocations(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil).AnyTimes()
			}
			m.sgw.EXPECT().GetAddressLocations(gomock.Any(), "rg", "sgw").Return(locations, nil).AnyTimes()
			m.nat.EXPECT().Get(gomock.Any(), "rg", identity, nil).Return(nil, notFoundError()).AnyTimes()
			for _, name := range OutboundPublicIPNames(identity) {
				m.pip.EXPECT().Get(gomock.Any(), "rg", name, nil).Return(nil, notFoundError()).AnyTimes()
			}
			var mu sync.Mutex
			gateway := byoNATGateway(raw)
			var registration *armnetwork.ServiceGatewayService
			unlinkAttempts := 0
			recovering := false
			m.nat.EXPECT().Get(gomock.Any(), byoNATGatewayRG, raw, nil).
				DoAndReturn(func(context.Context, string, string, *string) (*armnetwork.NatGateway, error) {
					mu.Lock()
					defer mu.Unlock()
					if recovering && tc.recoveryErr != nil {
						return nil, tc.recoveryErr
					}
					result := *gateway
					properties := *gateway.Properties
					result.Properties = &properties
					if recovering && tc.noProperties {
						result.Properties = nil
					}
					return &result, nil
				}).AnyTimes()
			m.nat.EXPECT().CreateOrUpdate(gomock.Any(), byoNATGatewayRG, raw, gomock.Any()).
				DoAndReturn(func(_ context.Context, _, _ string, value armnetwork.NatGateway) (*armnetwork.NatGateway, error) {
					mu.Lock()
					defer mu.Unlock()
					if natGatewayServiceGatewayID(&value) == "" {
						unlinkAttempts++
						if !tc.registered || tc.unlabelled {
							current, err := kube.CoreV1().Pods("ns").Get(ctx, "pod", metav1.GetOptions{})
							assert.NoError(t, err)
							if current != nil {
								assert.True(t, hasPodFinalizer(current), "unlink must finish before finalizer release")
							}
						}
						if tc.failUnlinkOnce && unlinkAttempts == 1 {
							return nil, errors.New("temporary unlink failure")
						}
					}
					gateway = &value
					return &value, nil
				}).AnyTimes()
			m.sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").
				DoAndReturn(func(context.Context, string, string) ([]*armnetwork.ServiceGatewayService, error) {
					mu.Lock()
					defer mu.Unlock()
					if registration == nil {
						return nil, nil
					}
					result := *registration
					properties := *registration.Properties
					result.Properties = &properties
					return []*armnetwork.ServiceGatewayService{&result}, nil
				}).AnyTimes()
			registrationFailure := errors.New("registration did not apply")
			m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).
				DoAndReturn(func(_ context.Context, _, _ string, request armnetwork.ServiceGatewayUpdateServicesRequest) error {
					mu.Lock()
					defer mu.Unlock()
					entry := request.ServiceRequests[0]
					if ptr.Deref(entry.IsDelete, false) {
						registration = nil
						return nil
					}
					if derefString(entry.Service.Properties.PublicNatGatewayID) != "" && !tc.registered {
						return registrationFailure
					}
					registration = entry.Service
					return nil
				}).AnyTimes()
			before := newTestDiffTracker()
			before.config, before.kubeClient, before.networkClientFactory = cfg, kube, m.factory
			completion := &outboundCompletion{}
			outboundUpdater(before, completion).createOutboundService(identity, &OutboundConfig{}, "create", "ns", "pod")
			called, success, err := completion.result()
			assert.True(t, called)
			assert.Equal(t, tc.registered, success)
			if tc.registered {
				assert.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, registrationFailure)
			}
			assert.Equal(t, cfg.ServiceGatewayResourceID(), natGatewayServiceGatewayID(gateway))
			assert.Equal(t, byoNATGatewayARMID(raw), before.byoNATGatewayID(identity))
			if tc.completed {
				pod.Status.Phase = v1.PodSucceeded
			} else {
				pod.DeletionTimestamp = ptr.To(metav1.Now())
			}
			if tc.noAddresses {
				pod.Status.HostIP, pod.Status.PodIP = "", ""
				pod.Status.HostIPs, pod.Status.PodIPs = nil, nil
			}
			if tc.unlabelled {
				if tc.emptyLabel {
					pod.Labels[consts.PodLabelServiceEgressGateway] = ""
				} else {
					delete(pod.Labels, consts.PodLabelServiceEgressGateway)
					pod.DeletionTimestamp = nil
				}
			}
			if _, err := kube.CoreV1().Pods("ns").Update(ctx, pod, metav1.UpdateOptions{}); !assert.NoError(t, err) {
				return
			}
			mu.Lock()
			recovering = true
			mu.Unlock()
			restarted, err := InitializeFromCluster(ctx, cfg, m.factory, m.factory, &nsgTestCloud{}, kube)
			if restarted != nil {
				defer cleanupOnError(restarted)
			}
			if tc.noProperties || (tc.recoveryErr != nil && !isAccessDeniedOrLocked(tc.recoveryErr)) {
				assert.Error(t, err)
				current, getErr := kube.CoreV1().Pods("ns").Get(ctx, "pod", metav1.GetOptions{})
				assert.NoError(t, getErr)
				assert.True(t, hasPodFinalizer(current))
				mu.Lock()
				assert.Equal(t, cfg.ServiceGatewayResourceID(), natGatewayServiceGatewayID(gateway))
				assert.Zero(t, unlinkAttempts)
				mu.Unlock()
				return
			}
			if !assert.NoError(t, err) {
				return
			}
			current, err := kube.CoreV1().Pods("ns").Get(ctx, "pod", metav1.GetOptions{})
			assert.NoError(t, err)
			assert.False(t, hasPodFinalizer(current))
			mu.Lock()
			if tc.recoveryErr != nil {
				assert.Equal(t, cfg.ServiceGatewayResourceID(), natGatewayServiceGatewayID(gateway))
				assert.Zero(t, unlinkAttempts)
			} else {
				assert.Empty(t, natGatewayServiceGatewayID(gateway))
				assert.Equal(t, 1+wantedCalls(tc.failUnlinkOnce), unlinkAttempts)
			}
			mu.Unlock()
			assert.Empty(t, restarted.pendingServiceOps)
			assert.Empty(t, restarted.pendingPodDeletions)
			assert.Empty(t, restarted.byoNATGatewayID(identity))
			assert.True(t, restarted.InitialSyncDone)
		})
	}
}

func TestRestartedControllerOnlyUnlinksBYONATGateway(t *testing.T) {
	const identity = "byo"
	serviceName := outboundServiceName(identity)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	m := newOutboundMocks(ctrl)
	m.expectNoManagedOutboundResources(serviceName, 1)
	cfg := testConfig()
	registered := []*armnetwork.ServiceGatewayService{{Name: ptr.To(serviceName), Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{
		ServiceType: ptr.To(armnetwork.ServiceTypeOutbound), PublicNatGatewayID: ptr.To(byoNATGatewayARMID(identity))}}}
	m.sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return(registered, nil).Times(2)
	linked := byoNATGateway(identity)
	linked.Properties.ServiceGateway = &armnetwork.SubResource{ID: ptr.To(cfg.ServiceGatewayResourceID())}
	m.nat.EXPECT().Get(gomock.Any(), byoNATGatewayRG, identity, gomock.Any()).Return(linked, nil).Times(1)

	nrp := emptyNRPState()
	if !assert.NoError(t, fetchServiceGatewayServices(context.Background(), cfg, m.factory, &nrp)) {
		return
	}
	dt, err := New(logr.Discard(), K8sState{Services: utilsets.NewString(), Egresses: utilsets.NewString(), Nodes: map[string]Node{}},
		nrp, cfg, m.factory, m.factory, &nsgTestCloud{}, fake.NewSimpleClientset())
	if !assert.NoError(t, err) {
		return
	}

	cleared := false
	m.nat.EXPECT().CreateOrUpdate(gomock.Any(), byoNATGatewayRG, identity, gomock.Any()).
		DoAndReturn(func(_ context.Context, _, _ string, n armnetwork.NatGateway) (*armnetwork.NatGateway, error) {
			assert.Nil(t, n.Properties.ServiceGateway.ID, "the Service Gateway link must be cleared")
			assert.Len(t, n.Properties.PublicIPAddresses, 1, "the BYO NAT Gateway's addresses must be kept")
			cleared = true
			return &n, nil
		})
	m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil).AnyTimes()
	// No Delete expectations: deleting the BYO NAT Gateway or Public IPs fails the test.

	dt.pendingServiceOps[serviceName] = &ServiceOperationState{ServiceName: serviceName, Config: NewOutboundServiceConfig(serviceName, nil), State: StateDeletionInProgress}
	got := &outboundCompletion{}
	outboundUpdater(dt, got).deleteOutboundService(serviceName, "corr")

	_, success, completionErr := got.result()
	assert.True(t, success, "%v", completionErr)
	assert.True(t, cleared, "the BYO NAT Gateway must be unlinked")
	dt.OnServiceCreationComplete(serviceName, success, completionErr)
	assert.Empty(t, dt.byoNATGatewayID(serviceName))
}

// TestRestartedBetweenTheTwoUnlinkStepsLeavesTheBYOLink verifies that recovery cannot
// resolve the BYO NAT Gateway after its registration reference is cleared.
func TestRestartedBetweenTheTwoUnlinkStepsLeavesTheBYOLink(t *testing.T) {
	const identity = "byo-natgw"
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	m := newOutboundMocks(ctrl)
	cfg := testConfig()
	registered := []*armnetwork.ServiceGatewayService{{Name: ptr.To(identity), Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{
		ServiceType: ptr.To(armnetwork.ServiceTypeOutbound)}}}
	m.sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return(registered, nil).AnyTimes()
	m.nat.EXPECT().Get(gomock.Any(), "rg", identity, gomock.Any()).Return(nil, notFoundError()).AnyTimes()
	m.nat.EXPECT().Delete(gomock.Any(), "rg", identity).Return(nil).AnyTimes()
	for _, name := range OutboundPublicIPNames(identity) {
		m.pip.EXPECT().Get(gomock.Any(), "rg", name, nil).Return(nil, notFoundError()).Times(1)
	}
	m.pip.EXPECT().Delete(gomock.Any(), "rg", gomock.Any()).Times(0)
	m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil).AnyTimes()

	nrp := emptyNRPState()
	if !assert.NoError(t, fetchServiceGatewayServices(context.Background(), cfg, m.factory, &nrp)) {
		return
	}
	dt, err := New(logr.Discard(), K8sState{Services: utilsets.NewString(), Egresses: utilsets.NewString(), Nodes: map[string]Node{}},
		nrp, cfg, m.factory, m.factory, &nsgTestCloud{}, fake.NewSimpleClientset())
	if !assert.NoError(t, err) {
		return
	}
	assert.Empty(t, dt.byoNATGatewayID(identity), "nothing names its BYO NAT Gateway any more")

	dt.pendingServiceOps[identity] = &ServiceOperationState{ServiceName: identity, Config: NewOutboundServiceConfig(identity, nil), State: StateDeletionInProgress}
	got := &outboundCompletion{}
	outboundUpdater(dt, got).deleteOutboundService(identity, "corr")

	_, success, completionErr := got.result()
	assert.True(t, success, "%v", completionErr)
}

type initClients struct {
	factory       *mock_azclient.MockClientFactory
	provisionings atomic.Int32
}

// newInitClients returns a ServiceGateway holding only the RP-owned default NAT gateway, with
// lbs in the resource group, counting LB/PIP creations.
func newInitClients(t *testing.T, lbs []*armnetwork.LoadBalancer, onLBDelete func()) *initClients {
	t.Helper()
	ctrl := gomock.NewController(t)

	c := &initClients{factory: mock_azclient.NewMockClientFactory(ctrl)}
	mockSGW := mock_servicegatewayclient.NewMockInterface(ctrl)
	mockLB := mock_loadbalancerclient.NewMockInterface(ctrl)
	mockNAT := mock_natgatewayclient.NewMockInterface(ctrl)
	mockPIP := mock_publicipaddressclient.NewMockInterface(ctrl)
	mockNSG := mock_securitygroupclient.NewMockInterface(ctrl)
	c.factory.EXPECT().GetSecurityGroupClient().Return(mockNSG).AnyTimes()
	mockNSG.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()

	c.factory.EXPECT().GetServiceGatewayClient().Return(mockSGW).AnyTimes()
	c.factory.EXPECT().GetLoadBalancerClient().Return(mockLB).AnyTimes()
	c.factory.EXPECT().GetNatGatewayClient().Return(mockNAT).AnyTimes()
	c.factory.EXPECT().GetPublicIPAddressClient().Return(mockPIP).AnyTimes()

	mockSGW.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return([]*armnetwork.ServiceGatewayService{{
		Name:       ptr.To(DefaultOutboundNATGatewayName),
		Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{ServiceType: ptr.To(armnetwork.ServiceTypeOutbound), IsDefault: ptr.To(true)},
	}}, nil).AnyTimes()
	mockSGW.EXPECT().GetAddressLocations(gomock.Any(), "rg", "sgw").Return(nil, nil).AnyTimes()
	mockSGW.EXPECT().UpdateAddressLocations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	mockSGW.EXPECT().UpdateServices(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	mockLB.EXPECT().List(gomock.Any(), "rg").Return(lbs, nil).AnyTimes()
	for _, lb := range lbs {
		mockLB.EXPECT().Get(gomock.Any(), "rg", *lb.Name, nil).Return(lb, nil).AnyTimes()
	}
	mockLB.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, rg, name string, lb armnetwork.LoadBalancer) (*armnetwork.LoadBalancer, error) {
			c.provisionings.Add(1)
			return successfulLBWrite(ctx, rg, name, lb)
		}).AnyTimes()
	mockLB.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _, _ string) error {
			if onLBDelete != nil {
				onLBDelete()
			}
			return nil
		}).AnyTimes()
	mockNAT.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()
	mockPIP.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()
	mockPIP.EXPECT().Get(gomock.Any(), "rg", gomock.Any(), nil).Return(nil, notFoundError()).AnyTimes()
	mockPIP.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _, _ string, pip armnetwork.PublicIPAddress) (*armnetwork.PublicIPAddress, error) {
			c.provisionings.Add(1)
			return &pip, nil
		}).AnyTimes()
	mockPIP.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	return c
}

func internalLBService() *v1.Service {
	return &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "internal",
			Namespace:   "default",
			UID:         types.UID("11111111-1111-1111-1111-111111111111"),
			Annotations: map[string]string{consts.ServiceAnnotationLoadBalancerInternal: consts.TrueAnnotationValue},
		},
		Spec: v1.ServiceSpec{
			Type:  v1.ServiceTypeLoadBalancer,
			Ports: []v1.ServicePort{{Name: "http", Protocol: v1.ProtocolTCP, Port: 80}},
		},
	}
}

func withInitialSyncProgressInterval(t *testing.T, d time.Duration) {
	t.Helper()
	prev := initialSyncProgressInterval.Load()
	initialSyncProgressInterval.Store(int64(d))
	t.Cleanup(func() { initialSyncProgressInterval.Store(prev) })
}

type initResult struct {
	dt  *DiffTracker
	err error
}

func initializeAsync(ctx context.Context, clients *initClients, services ...*v1.Service) <-chan initResult {
	objects := make([]runtime.Object, 0, len(services))
	for _, svc := range services {
		objects = append(objects, svc)
	}
	result := make(chan initResult, 1)
	go func() {
		dt, err := InitializeFromCluster(ctx, testConfig(), clients.factory, clients.factory, &nsgTestCloud{}, fake.NewSimpleClientset(objects...))
		result <- initResult{dt: dt, err: err}
	}()
	return result
}

// TestInitializeFromCluster_CompletesWhenEveryAdditionIsDeclinedByAdmission pins that a declined
// addition, which is never dispatched, does not block startup. The periodic re-check is disabled.
func TestInitializeFromCluster_CompletesWhenEveryAdditionIsDeclinedByAdmission(t *testing.T) {
	withInitialSyncProgressInterval(t, time.Hour)
	clients := newInitClients(t, nil, nil)
	pls, probe := newInboundService("pls"), newInboundService("probe")
	pls.Name, probe.Name = "private-link", "health-probe"
	pls.Annotations = map[string]string{consts.ServiceAnnotationPLSCreation: "true"}
	probe.Annotations = map[string]string{consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProtocol): "http"}
	affinity, foreign := newInboundService("affinity"), newInboundService("foreign")
	affinity.Name, foreign.Name = "affinity", "foreign"
	affinity.Spec.SessionAffinity = v1.ServiceAffinityClientIP
	foreign.Spec.LoadBalancerClass = ptr.To("example.com/other")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	select {
	case r := <-initializeAsync(ctx, clients, internalLBService(), pls, probe, affinity, foreign):
		assert.NoError(t, r.err)
		if assert.NotNil(t, r.dt) {
			defer cleanupOnError(r.dt)
			assert.True(t, r.dt.InitialSyncDone)
			r.dt.mu.Lock()
			assert.True(t, r.dt.K8sResources.Services.Has(inboundServiceName("11111111-1111-1111-1111-111111111111")))
			assert.True(t, r.dt.K8sResources.Services.Has(ServiceName(pls)))
			assert.True(t, r.dt.K8sResources.Services.Has(ServiceName(probe)))
			assert.True(t, r.dt.K8sResources.Services.Has(ServiceName(affinity)))
			assert.False(t, r.dt.K8sResources.Services.Has(ServiceName(foreign)))
			assert.Empty(t, r.dt.pendingServiceOps)
			r.dt.mu.Unlock()
		}
		assert.Zero(t, clients.provisionings.Load())
	case <-time.After(10 * time.Second):
		t.Fatal("InitializeFromCluster did not complete")
	}
}

// TestInitializeFromCluster_WaitsForOrphanDeletionsWhenAdditionsAreDeclined pins that the
// completion check runs after orphan deletions are scheduled.
func TestInitializeFromCluster_WaitsForOrphanDeletionsWhenAdditionsAreDeclined(t *testing.T) {
	withInitialSyncProgressInterval(t, time.Hour)
	const orphan = "22222222-2222-2222-2222-222222222222-lb"

	deleting := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	lb := servingLB(t, orphan, managedPublicIPID(PublicIPName(orphan), testConfig()), testConfig())
	lb.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateFailed)
	clients := newInitClients(t, []*armnetwork.LoadBalancer{lb}, func() {
		once.Do(func() { close(deleting) })
		<-release
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	result := initializeAsync(ctx, clients, internalLBService())

	select {
	case <-deleting:
	case r := <-result:
		close(release)
		if r.dt != nil {
			defer cleanupOnError(r.dt)
		}
		t.Fatalf("InitializeFromCluster returned (err=%v) before the orphan deletion started", r.err)
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("the orphaned load balancer was never deleted")
	}

	select {
	case r := <-result:
		close(release)
		if r.dt != nil {
			defer cleanupOnError(r.dt)
		}
		t.Fatalf("InitializeFromCluster returned (err=%v) while an orphan deletion was in flight", r.err)
	case <-time.After(300 * time.Millisecond):
	}

	close(release)
	select {
	case r := <-result:
		if r.dt != nil {
			defer cleanupOnError(r.dt)
		}
		assert.NoError(t, r.err)
	case <-time.After(10 * time.Second):
		t.Fatal("InitializeFromCluster did not complete after the orphan deletion finished")
	}
}

func initializingDiffTracker() *DiffTracker {
	dt := newTestDiffTracker()
	dt.initCompletionChecker = make(chan struct{})
	atomic.StoreInt32(&dt.isInitializing, 1)
	return dt
}

// progressLog returns a logger that records what it logs. Only the waiting goroutine logs to it.
func progressLog() (logr.Logger, *[]string) {
	var logs []string
	return funcr.New(func(_, args string) { logs = append(logs, args) }, funcr.Options{}), &logs
}

func TestWaitForInitialSyncReportingProgress_AlreadyCompletedDoesNotLogStall(t *testing.T) {
	withInitialSyncProgressInterval(t, time.Hour)
	dt := initializingDiffTracker()
	dt.checkInitializationComplete()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	logger, logs := progressLog()
	assert.NoError(t, waitForInitialSyncReportingProgress(ctx, dt, logger))
	assert.Equal(t, int32(0), atomic.LoadInt32(&dt.isInitializing))
	logged := strings.Join(*logs, "\n")
	assert.NotContains(t, logged, "initial sync completed on the periodic re-check")
	assert.NotContains(t, logged, "initial sync has not completed")
}

func TestWaitForInitialSyncReportingProgress_CompletesMissedSignalOnTick(t *testing.T) {
	withInitialSyncProgressInterval(t, 20*time.Millisecond)
	dt := initializingDiffTracker()
	dt.pendingServiceOps["svc-lb"] = &ServiceOperationState{State: StateCreationInProgress}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var logs []string
	logger := funcr.New(func(_, args string) {
		logs = append(logs, args)
		if strings.Contains(args, "initial sync has not completed") {
			// Leave completion unsignaled so the next tick must detect it.
			dt.mu.Lock()
			delete(dt.pendingServiceOps, "svc-lb")
			dt.mu.Unlock()
		}
	}, funcr.Options{})
	assert.NoError(t, waitForInitialSyncReportingProgress(ctx, dt, logger))
	assert.Equal(t, int32(0), atomic.LoadInt32(&dt.isInitializing))
	logged := strings.Join(logs, "\n")
	assert.Contains(t, logged, "initial sync completed on the periodic re-check")
	assert.Contains(t, logged, "initial sync has not completed")
}

func TestWaitForInitialSyncReportingProgress_TickDoesNotCompleteOutstandingWork(t *testing.T) {
	withInitialSyncProgressInterval(t, 20*time.Millisecond)
	dt := initializingDiffTracker()
	dt.pendingServiceOps["svc-lb"] = &ServiceOperationState{State: StateCreationInProgress}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	logger, logs := progressLog()
	assert.Error(t, waitForInitialSyncReportingProgress(ctx, dt, logger))
	assert.Equal(t, int32(1), atomic.LoadInt32(&dt.isInitializing))
	logged := strings.Join(*logs, "\n")
	assert.Contains(t, logged, "initial sync has not completed", "a stalled sync must stay loud")
	assert.NotContains(t, logged, "initial sync completed on the periodic re-check")
}
