/*
Copyright 2021 The Kubernetes Authors.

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

package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v12"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"

	"go.uber.org/mock/gomock"

	v1 "k8s.io/api/core/v1"
	discovery_v1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	cloudprovider "k8s.io/cloud-provider"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/cloud-provider-azure/internal/testutil/fixture"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/backendaddresspoolclient/mock_backendaddresspoolclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/interfaceclient/mock_interfaceclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/loadbalancerclient/mock_loadbalancerclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/virtualmachineclient/mock_virtualmachineclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/virtualmachinescalesetclient/mock_virtualmachinescalesetclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/virtualmachinescalesetvmclient/mock_virtualmachinescalesetvmclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/consts"
	"sigs.k8s.io/cloud-provider-azure/pkg/log"
	"sigs.k8s.io/cloud-provider-azure/pkg/provider/config"
	"sigs.k8s.io/cloud-provider-azure/pkg/util/deepcopy"
	utilsets "sigs.k8s.io/cloud-provider-azure/pkg/util/sets"
)

func TestEnsureHostsInPoolNodeIP(t *testing.T) {
	const currentSvcUID = "current-service-uid"

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	nodes := []*v1.Node{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "master",
				Labels: map[string]string{consts.ControlPlaneNodeRoleLabel: "true"},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "vmss-0",
			},
			Status: v1.NodeStatus{
				Addresses: []v1.NodeAddress{
					{
						Type:    v1.NodeInternalIP,
						Address: "10.0.0.2",
					},
					{
						Type:    v1.NodeInternalIP,
						Address: "2001::2",
					},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "vmss-1",
			},
			Status: v1.NodeStatus{
				Addresses: []v1.NodeAddress{
					{
						Type:    v1.NodeInternalIP,
						Address: "10.0.0.1",
					},
					{
						Type:    v1.NodeInternalIP,
						Address: "2001::1",
					},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "vmss-2",
			},
			Status: v1.NodeStatus{
				Addresses: []v1.NodeAddress{
					{
						Type:    v1.NodeInternalIP,
						Address: "10.0.0.4",
					},
					{
						Type:    v1.NodeInternalIP,
						Address: "2001::4",
					},
				},
			},
		},
	}

	staleEndpointSlice := getTestEndpointSlice("eps", "default", "svc-1", "vmss-0", "vmss-1")
	staleEndpointSlice.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "v1", Kind: "Service", Name: "svc-1", UID: "other-service-uid",
	}}
	emptyEndpointSlice := getTestEndpointSlice("eps", "default", "svc-1")
	emptyEndpointSlice.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "v1", Kind: "Service", Name: "svc-1", UID: currentSvcUID,
	}}
	expectedAllNodesBackendPool := &armnetwork.BackendAddressPool{
		Name: ptr.To("default-svc-1"),
		Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
			VirtualNetwork: &armnetwork.SubResource{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet")},
			LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{
				{
					Name: ptr.To("vmss-0"),
					Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
						IPAddress: ptr.To("10.0.0.2"),
					},
				},
				{
					Name: ptr.To("vmss-1"),
					Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
						IPAddress: ptr.To("10.0.0.1"),
					},
				},
				{
					Name: ptr.To("vmss-2"),
					Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
						IPAddress: ptr.To("10.0.0.4"),
					},
				},
			},
		},
	}

	testcases := []struct {
		desc                string
		backendPool         *armnetwork.BackendAddressPool
		multiSLBConfigs     []config.MultipleStandardLoadBalancerConfiguration
		local               bool
		notFound            bool
		skip                bool
		cache               bool
		namespace           string
		endpointSlice       *discovery_v1.EndpointSlice
		expectedBackendPool *armnetwork.BackendAddressPool
	}{
		{
			desc: "IPv4",
			backendPool: &armnetwork.BackendAddressPool{
				Name: ptr.To("kubernetes"),
				Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
					LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{
						{
							Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
								IPAddress: ptr.To("10.0.0.1"),
							},
						},
						{
							Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
								IPAddress: ptr.To("10.0.0.3"),
							},
						},
					},
				},
			},
			expectedBackendPool: &armnetwork.BackendAddressPool{
				Name: ptr.To("kubernetes"),
				Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
					VirtualNetwork: &armnetwork.SubResource{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet")},
					LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{
						{
							Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
								IPAddress: ptr.To("10.0.0.1"),
							},
						},
						{
							Name: ptr.To("vmss-0"),
							Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
								IPAddress: ptr.To("10.0.0.2"),
							},
						},
						{
							Name: ptr.To("vmss-2"),
							Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
								IPAddress: ptr.To("10.0.0.4"),
							},
						},
					},
				},
			},
		},
		{
			desc: "IPv6",
			backendPool: &armnetwork.BackendAddressPool{
				Name: ptr.To("kubernetes-IPv6"),
				Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
					LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{
						{
							Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
								IPAddress: ptr.To("2001::1"),
							},
						},
					},
				},
			},
			expectedBackendPool: &armnetwork.BackendAddressPool{
				Name: ptr.To("kubernetes-IPv6"),
				Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
					VirtualNetwork: &armnetwork.SubResource{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet")},
					LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{
						{
							Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
								IPAddress: ptr.To("2001::1"),
							},
						},
						{
							Name: ptr.To("vmss-0"),
							Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
								IPAddress: ptr.To("2001::2"),
							},
						},
						{
							Name: ptr.To("vmss-2"),
							Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
								IPAddress: ptr.To("2001::4"),
							},
						},
					},
				},
			},
		},
		{
			desc: "should skip NIC-based backend pool when using multi-slb",
			backendPool: &armnetwork.BackendAddressPool{
				Name: ptr.To("kubernetes"),
				Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
					LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{
						{
							Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
								IPAddress: ptr.To(""),
							},
						},
					},
				},
			},
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "kubernetes",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveNodes: utilsets.NewString("vmss-2"),
					},
				},
			},
			expectedBackendPool: &armnetwork.BackendAddressPool{
				Name: ptr.To("kubernetes"),
				Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
					LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{
						{
							Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
								IPAddress: ptr.To(""),
							},
						},
					},
				},
			},
			skip: true,
		},
		{
			desc: "should add correct nodes to the pool and remove unwanted ones when using multi-slb",
			backendPool: &armnetwork.BackendAddressPool{
				Name: ptr.To("kubernetes"),
				Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
					LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{
						{
							Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
								IPAddress: ptr.To("10.0.0.1"),
							},
						},
						{
							Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
								IPAddress: ptr.To("10.0.0.3"),
							},
						},
					},
				},
			},
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "kubernetes",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveNodes: utilsets.NewString("vmss-2"),
					},
				},
			},
			expectedBackendPool: &armnetwork.BackendAddressPool{
				Name: ptr.To("kubernetes"),
				Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
					VirtualNetwork: &armnetwork.SubResource{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet")},
					LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{
						{
							Name: ptr.To("vmss-2"),
							Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
								IPAddress: ptr.To("10.0.0.4"),
							},
						},
					},
				},
			},
		},
		{
			desc:     "local service without service info",
			local:    true,
			notFound: true,
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "kubernetes",
				},
			},
		},
		{
			desc:  "local service with another load balancer",
			local: true,
			skip:  true,
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "kubernetes",
				},
			},
		},
		{
			desc:  "local service with its endpoint slice in cache",
			local: true,
			backendPool: &armnetwork.BackendAddressPool{
				Name: ptr.To("default-svc-1"),
				Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
					LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{},
				},
			},
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "kubernetes",
				},
			},
			expectedBackendPool: &armnetwork.BackendAddressPool{
				Name: ptr.To("default-svc-1"),
				Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
					VirtualNetwork: &armnetwork.SubResource{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet")},
					LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{
						{
							Name: ptr.To("vmss-0"),
							Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
								IPAddress: ptr.To("10.0.0.2"),
							},
						},
						{
							Name: ptr.To("vmss-1"),
							Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
								IPAddress: ptr.To("10.0.0.1"),
							},
						},
					},
				},
			},
			cache: true,
		},
		{
			desc:  "local service in another namespace",
			local: true,
			backendPool: &armnetwork.BackendAddressPool{
				Name: ptr.To("another-svc-1"),
				Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
					LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{},
				},
			},
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "kubernetes",
				},
			},
			expectedBackendPool: &armnetwork.BackendAddressPool{
				Name: ptr.To("another-svc-1"),
				Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
					VirtualNetwork: &armnetwork.SubResource{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet")},
					LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{
						{
							Name: ptr.To("vmss-0"),
							Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
								IPAddress: ptr.To("10.0.0.2"),
							},
						},
						{
							Name: ptr.To("vmss-2"),
							Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
								IPAddress: ptr.To("10.0.0.4"),
							},
						},
					},
				},
			},
			cache:     true,
			namespace: "another",
		},
		{
			desc:  "local service adds all eligible nodes when no matching EndpointSlices are cached",
			local: true,
			backendPool: &armnetwork.BackendAddressPool{
				Name:       ptr.To("default-svc-1"),
				Properties: &armnetwork.BackendAddressPoolPropertiesFormat{},
			},
			multiSLBConfigs:     []config.MultipleStandardLoadBalancerConfiguration{{Name: "kubernetes"}},
			expectedBackendPool: expectedAllNodesBackendPool,
		},
		{
			desc:  "local service adds all eligible nodes when the only cached EndpointSlice matching its namespace and name has a Service owner UID different from the current Service UID",
			local: true,
			cache: true,
			backendPool: &armnetwork.BackendAddressPool{
				Name:       ptr.To("default-svc-1"),
				Properties: &armnetwork.BackendAddressPoolPropertiesFormat{},
			},
			multiSLBConfigs:     []config.MultipleStandardLoadBalancerConfiguration{{Name: "kubernetes"}},
			endpointSlice:       staleEndpointSlice,
			expectedBackendPool: expectedAllNodesBackendPool,
		},
		{
			desc:  "local service removes backend node IPs when its cached EndpointSlice has zero endpoints",
			local: true,
			cache: true,
			backendPool: &armnetwork.BackendAddressPool{
				Name: ptr.To("default-svc-1"),
				Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
					LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{
						{
							Name: ptr.To("vmss-0"),
							Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
								IPAddress: ptr.To("10.0.0.2"),
							},
						},
					},
				},
			},
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{{Name: "kubernetes"}},
			endpointSlice:   emptyEndpointSlice,
			expectedBackendPool: &armnetwork.BackendAddressPool{
				Name: ptr.To("default-svc-1"),
				Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
					VirtualNetwork:               &armnetwork.SubResource{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet")},
					LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{},
				},
			},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			az := GetTestCloud(ctrl)
			az.LoadBalancerSKU = consts.LoadBalancerSKUStandard
			az.nodePrivateIPToNodeNameMap = map[string]string{
				"10.0.0.2": "vmss-0",
				"2001::2":  "vmss-0",
				"10.0.0.1": "vmss-1",
				"2001::1":  "vmss-1",
				"10.0.0.4": "vmss-2",
				"2001::4":  "vmss-2",
			}
			bi := newBackendPoolTypeNodeIP(az)

			if len(tc.multiSLBConfigs) > 0 {
				az.MultipleStandardLoadBalancerConfigurations = tc.multiSLBConfigs
				az.LoadBalancerSKU = consts.LoadBalancerSKUStandard
				az.nodePrivateIPToNodeNameMap = map[string]string{
					"10.0.0.2": "vmss-0",
					"2001::2":  "vmss-0",
					"10.0.0.1": "vmss-1",
					"2001::1":  "vmss-1",
					"10.0.0.4": "vmss-2",
					"2001::4":  "vmss-2",
				}
			}

			backendpoolClient := az.NetworkClientFactory.GetBackendAddressPoolClient().(*mock_backendaddresspoolclient.MockInterface)
			if !tc.notFound && !tc.skip {
				backendpoolClient.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
			}
			if !tc.notFound {
				az.localServiceNameToServiceInfoMap.Store("default/svc-1", &serviceInfo{lbName: "kubernetes"})
			}
			if tc.skip {
				az.localServiceNameToServiceInfoMap.Store("default/svc-1", &serviceInfo{lbName: "lb"})
			}

			var kubeClient *fake.Clientset
			eps := tc.endpointSlice
			if eps == nil {
				eps = getTestEndpointSlice("eps", "default", "svc-1", "vmss-0", "vmss-1")
			}
			epsInAnotherNamespace := getTestEndpointSlice("eps", "another", "svc-1", "vmss-0", "vmss-2")
			if !tc.cache {
				kubeClient = fake.NewSimpleClientset(eps)
			} else {
				kubeClient = fake.NewSimpleClientset()
				az.endpointSlicesCache.Store("default/eps", eps)
				az.endpointSlicesCache.Store("another/eps", epsInAnotherNamespace)
			}
			az.KubeClient = kubeClient
			az.nodePrivateIPs = map[string]*utilsets.IgnoreCaseSet{
				"vmss-0": utilsets.NewString("1.2.3.4"),
				"vmss-1": utilsets.NewString("5.6.7.8"),
			}

			namespace := tc.namespace
			if namespace == "" {
				namespace = metav1.NamespaceDefault
			}
			serviceFixture := fixture.NewFixture().Kubernetes().Service().
				WithNamespace(namespace).
				WithName("svc-1").
				WithUID(currentSvcUID).
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol)
			if tc.local {
				serviceFixture.WithExternalTrafficPolicy(v1.ServiceExternalTrafficPolicyLocal)
			}
			service := serviceFixture.Build()
			err := bi.EnsureHostsInPool(context.Background(), &service, nodes, "", "", "kubernetes", "kubernetes", tc.backendPool)
			assert.NoError(t, err)
			if tc.expectedBackendPool != nil {
				assert.Equal(t, *tc.expectedBackendPool, *tc.backendPool)
			} else {
				assert.Nil(t, tc.backendPool)
			}
		})
	}
}

func TestCleanupUnusedBackendPools(t *testing.T) {
	for _, tc := range []struct {
		name          string
		nic           bool
		detachFail    bool
		stillAttached bool
		deleteFail    bool
		refreshFail   bool
		shared        bool
		staleGetFail  bool
		wantPools     int
		wantErr       bool
	}{
		{name: "nodeIP removes obsolete IPv6 pool", wantPools: 1},
		{name: "nodeIPConfiguration detaches only IPv6", nic: true, wantPools: 1},
		{name: "detach failure skips deletion", nic: true, detachFail: true, wantPools: 2},
		{name: "IP configurations left after detach skip deletion", nic: true, stillAttached: true, wantPools: 2},
		{name: "deletion failure keeps the pool", deleteFail: true, wantPools: 2},
		{name: "refresh failure after deletion returns an error", refreshFail: true, wantErr: true},
		{name: "refresh failure before any change skips the pool", staleGetFail: true, wantPools: 2},
		{name: "another Service acquired the pool since the cached read", shared: true, wantPools: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			az := GetTestCloud(ctrl)
			az.LoadBalancerBackendPoolConfigurationType = consts.LoadBalancerBackendPoolConfigurationTypeNodeIP
			svc := getTestService("test", v1.ProtocolTCP, nil, false, 80)
			ids := az.getBackendPoolIDs("cluster", "lb")
			v4 := &armnetwork.BackendAddressPool{Name: ptr.To("cluster"), ID: ptr.To(ids[false]), Properties: &armnetwork.BackendAddressPoolPropertiesFormat{}}
			v6 := &armnetwork.BackendAddressPool{Name: ptr.To("cluster-IPv6"), ID: ptr.To(ids[true]), Properties: &armnetwork.BackendAddressPoolPropertiesFormat{}}
			newLB := func(pools ...*armnetwork.BackendAddressPool) *armnetwork.LoadBalancer {
				return &armnetwork.LoadBalancer{Name: ptr.To("lb"), Properties: &armnetwork.LoadBalancerPropertiesFormat{BackendAddressPools: pools}}
			}
			lb := newLB(v4, v6)
			client := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
			mockGet := func(result *armnetwork.LoadBalancer) {
				client.EXPECT().Get(gomock.Any(), "rg", "lb", gomock.Any()).Return(result, nil)
			}
			attemptDelete := !tc.shared && !tc.staleGetFail && !tc.detachFail && !tc.stillAttached
			if tc.nic {
				az.LoadBalancerBackendPoolConfigurationType = consts.LoadBalancerBackendPoolConfigurationTypeNodeIPConfiguration
				vmSet := NewMockVMSet(ctrl)
				az.VMSet = vmSet
				v6.Properties.BackendIPConfigurations = []*armnetwork.InterfaceIPConfiguration{{ID: ptr.To("nic-v6")}}
				detach := vmSet.EXPECT().EnsureBackendPoolDeleted(gomock.Any(), &svc, []string{ids[true]}, gomock.Any(), []*armnetwork.BackendAddressPool{v6}, true)
				switch {
				case tc.detachFail:
					detach.Return(false, errors.New("detach failed"))
					mockGet(newLB(v4, v6))
				case tc.stillAttached:
					detach.Return(false, nil)
					mockGet(newLB(v4, v6))
				default:
					detach.Return(true, nil)
					detached := *v6
					detached.Properties = &armnetwork.BackendAddressPoolPropertiesFormat{}
					mockGet(newLB(v4, &detached))
				}
			}
			if tc.shared {
				latest := newLB(v4, v6)
				latest.Properties.LoadBalancingRules = []*armnetwork.LoadBalancingRule{{Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
					BackendAddressPools: []*armnetwork.SubResource{{ID: ptr.To(strings.ToUpper(ids[true]))}},
				}}}
				mockGet(latest)
			}
			if tc.staleGetFail {
				client.EXPECT().Get(gomock.Any(), "rg", "lb", gomock.Any()).Return(nil, errors.New("get failed"))
			}
			if attemptDelete {
				pools := az.NetworkClientFactory.GetBackendAddressPoolClient().(*mock_backendaddresspoolclient.MockInterface)
				deleteCall := pools.EXPECT().Delete(gomock.Any(), "rg", "lb", "cluster-IPv6")
				switch {
				case tc.deleteFail:
					deleteCall.Return(errors.New("delete failed"))
					mockGet(newLB(v4, v6))
				case tc.refreshFail:
					deleteCall.Return(nil)
					client.EXPECT().Get(gomock.Any(), "rg", "lb", gomock.Any()).Return(nil, errors.New("get failed"))
				default:
					deleteCall.Return(nil)
					mockGet(newLB(v4))
				}
			}
			got, err := az.cleanupUnusedBackendPools(context.Background(), "cluster", &svc, lb, true, !tc.shared && !tc.staleGetFail)
			if tc.wantErr {
				var stale staleLBError
				assert.ErrorAs(t, err, &stale)
				return
			}
			if !assert.NoError(t, err) {
				return
			}
			var names []string
			for _, bp := range got.Properties.BackendAddressPools {
				names = append(names, *bp.Name)
			}
			assert.Equal(t, []string{"cluster", "cluster-IPv6"}[:tc.wantPools], names)
			if tc.stillAttached || tc.detachFail || tc.deleteFail || tc.shared {
				hosts := NewMockBackendPool(ctrl)
				az.LoadBalancerBackendPool = hosts
				hosts.EXPECT().EnsureHostsInPool(gomock.Any(), &svc, gomock.Any(), ids[false], "", "cluster", "lb", gomock.Any())
				if tc.shared {
					hosts.EXPECT().EnsureHostsInPool(gomock.Any(), &svc, gomock.Any(), ids[true], "", "cluster", "lb", gomock.Any())
				}
				_, err = az.reconcileBackendPoolHosts(context.Background(), got, []*armnetwork.LoadBalancer{got}, &svc, nil, "cluster", "", ids)
				assert.NoError(t, err)
			}
			if tc.wantPools == 1 {
				// The pool is gone, so a second pass is a no-op.
				again, err := az.cleanupUnusedBackendPools(context.Background(), "cluster", &svc, got, true, false)
				assert.NoError(t, err)
				assert.Same(t, got, again)
			}
		})
	}
}

func TestCleanupRetainsProtectedBackendPools(t *testing.T) {
	az := GetTestCloud(gomock.NewController(t))
	az.LoadBalancerBackendPoolConfigurationType = consts.LoadBalancerBackendPoolConfigurationTypeNodeIP
	svc := getTestService("test", v1.ProtocolTCP, nil, false, 80)
	id := az.getBackendPoolIDs("cluster", "lb")[true]
	ref := &armnetwork.SubResource{ID: &id}
	for _, tc := range []struct {
		name string
		set  func(*armnetwork.LoadBalancerPropertiesFormat, *armnetwork.BackendAddressPool)
	}{
		{"foreign pool ID", func(_ *armnetwork.LoadBalancerPropertiesFormat, bp *armnetwork.BackendAddressPool) {
			bp.ID = ptr.To(az.getBackendPoolIDs("cluster", "other")[true])
		}},
		{"outbound rule", func(p *armnetwork.LoadBalancerPropertiesFormat, _ *armnetwork.BackendAddressPool) {
			p.OutboundRules = []*armnetwork.OutboundRule{{Properties: &armnetwork.OutboundRulePropertiesFormat{BackendAddressPool: ref}}}
		}},
		{"inbound NAT rule", func(p *armnetwork.LoadBalancerPropertiesFormat, _ *armnetwork.BackendAddressPool) {
			p.InboundNatRules = []*armnetwork.InboundNatRule{{Properties: &armnetwork.InboundNatRulePropertiesFormat{BackendAddressPool: ref}}}
		}},
		{"reverse reference", func(_ *armnetwork.LoadBalancerPropertiesFormat, bp *armnetwork.BackendAddressPool) {
			bp.Properties.LoadBalancingRules = []*armnetwork.SubResource{{ID: ptr.To("other-rule")}}
		}},
		{"preconfigured pool", func(_ *armnetwork.LoadBalancerPropertiesFormat, _ *armnetwork.BackendAddressPool) {
			az.PreConfiguredBackendPoolLoadBalancerTypes = consts.PreConfiguredBackendPoolLoadBalancerTypesAll
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			az.PreConfiguredBackendPoolLoadBalancerTypes = ""
			pool := &armnetwork.BackendAddressPool{Name: ptr.To("cluster-IPv6"), ID: &id, Properties: &armnetwork.BackendAddressPoolPropertiesFormat{}}
			lb := &armnetwork.LoadBalancer{Name: ptr.To("lb"), Properties: &armnetwork.LoadBalancerPropertiesFormat{BackendAddressPools: []*armnetwork.BackendAddressPool{pool}}}
			tc.set(lb.Properties, pool)
			got, err := az.cleanupUnusedBackendPools(context.Background(), "cluster", &svc, lb, true, true)
			assert.NoError(t, err)
			assert.Same(t, lb, got)
		})
	}
}

func TestIsLBBackendPoolsExisting(t *testing.T) {
	testcases := []struct {
		desc               string
		lbBackendPoolNames map[bool]string
		bpName             *string
		expectedFound      bool
		expectedIsIPv6     bool
	}{
		{
			desc: "IPv4 backendpool exists",
			lbBackendPoolNames: map[bool]string{
				false: "bp",
				true:  "bp-IPv6",
			},
			bpName:         ptr.To("bp"),
			expectedFound:  true,
			expectedIsIPv6: false,
		},
		{
			desc: "IPv6 backendpool exists",
			lbBackendPoolNames: map[bool]string{
				false: "bp",
				true:  "bp-IPv6",
			},
			bpName:         ptr.To("bp-IPv6"),
			expectedFound:  true,
			expectedIsIPv6: true,
		},
		{
			desc: "backendpool not exists",
			lbBackendPoolNames: map[bool]string{
				false: "bp",
				true:  "bp-IPv6",
			},
			bpName:         ptr.To("bp0"),
			expectedFound:  false,
			expectedIsIPv6: false,
		},
	}
	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			found, isIPv6 := isLBBackendPoolsExisting(tc.lbBackendPoolNames, tc.bpName)
			assert.Equal(t, tc.expectedFound, found)
			assert.Equal(t, tc.expectedIsIPv6, isIPv6)
		})
	}
}

func TestReconcileBackendPoolsNodeIPConfig(t *testing.T) {
	ctrl := gomock.NewController(t)
	az := GetTestCloud(ctrl)

	lb := buildDefaultTestLB(testClusterName, []string{
		"/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/k8s-agentpool1-00000000-nic-1/ipConfigurations/ipconfig1",
		"/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/k8s-agentpool2-00000000-nic-1/ipConfigurations/ipconfig1",
	})

	mockVMSet := NewMockVMSet(ctrl)
	mockVMSet.EXPECT().GetNodeNameByIPConfigurationID(gomock.Any(), "/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/k8s-agentpool1-00000000-nic-1/ipConfigurations/ipconfig1").Return("k8s-agentpool1-00000000", "", nil)
	mockVMSet.EXPECT().GetNodeNameByIPConfigurationID(gomock.Any(), "/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/k8s-agentpool2-00000000-nic-1/ipConfigurations/ipconfig1").Return("k8s-agentpool2-00000000", "", nil)
	mockVMSet.EXPECT().EnsureBackendPoolDeleted(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(true, nil)
	mockVMSet.EXPECT().GetPrimaryVMSetName().Return("k8s-agentpool1-00000000")

	mockLBClient := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
	mockLBClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&armnetwork.LoadBalancer{}, nil)

	az.VMSet = mockVMSet
	az.nodeInformerSynced = func() bool { return true }
	az.excludeLoadBalancerNodes = utilsets.NewString("k8s-agentpool1-00000000")

	bc := newBackendPoolTypeNodeIPConfig(az)
	svc := fixture.NewFixture().Kubernetes().Service().WithIPFamilies(v1.IPv4Protocol).Build()
	_, _, _, err := bc.ReconcileBackendPools(context.TODO(), testClusterName, &svc, &lb)
	assert.NoError(t, err)
	ctrl.Finish()

	ctrl = gomock.NewController(t)
	lb = armnetwork.LoadBalancer{
		Name:       ptr.To(testClusterName),
		Properties: &armnetwork.LoadBalancerPropertiesFormat{},
	}
	az = GetTestCloud(ctrl)
	az.PreConfiguredBackendPoolLoadBalancerTypes = consts.PreConfiguredBackendPoolLoadBalancerTypesAll
	bc = newBackendPoolTypeNodeIPConfig(az)
	preConfigured, changed, updatedLB, err := bc.ReconcileBackendPools(context.TODO(), testClusterName, &svc, &lb)
	assert.NoError(t, err)
	assert.False(t, preConfigured)
	assert.Equal(t, lb, *updatedLB)
	assert.True(t, changed)
	ctrl.Finish()
}

func TestReconcileBackendPoolsNodeIPConfigRemoveIPConfig(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const (
		excludedNodeName          = "k8s-agentpool1-00000000"
		nonExcludedNodeName       = "k8s-agentpool2-00000000"
		nicIDPrefix               = "/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/"
		excludedIPConfigID        = nicIDPrefix + excludedNodeName + "-nic-1/ipConfigurations/ipconfig1"
		detachedNICIPConfigID     = nicIDPrefix + "detached/ipConfigurations/ipconfig1"
		nonExcludedNodeIPConfigID = nicIDPrefix + nonExcludedNodeName + "-nic-1/ipConfigurations/ipconfig1"
		missingVMIPConfigID       = nicIDPrefix + "k8s-agentpool3-00000000-nic-1/ipConfigurations/ipconfig1"
		missingNICIPConfigID      = nicIDPrefix + "missing/ipConfigurations/ipconfig1"
	)
	lb := buildDefaultTestLB(testClusterName, []string{
		excludedIPConfigID, detachedNICIPConfigID, nonExcludedNodeIPConfigID, missingVMIPConfigID, missingNICIPConfigID,
	})

	mockVMSet := NewMockVMSet(ctrl)
	mockVMSet.EXPECT().GetNodeNameByIPConfigurationID(gomock.Any(), excludedIPConfigID).Return(excludedNodeName, "", nil)
	mockVMSet.EXPECT().GetNodeNameByIPConfigurationID(gomock.Any(), detachedNICIPConfigID).Return("", "", fmt.Errorf("lookup: %w", errNICNotAttachedToVM))
	mockVMSet.EXPECT().GetNodeNameByIPConfigurationID(gomock.Any(), nonExcludedNodeIPConfigID).Return(nonExcludedNodeName, "", nil)
	mockVMSet.EXPECT().GetNodeNameByIPConfigurationID(gomock.Any(), missingVMIPConfigID).Return("", "", fmt.Errorf("VM lookup: %w", cloudprovider.InstanceNotFound))
	mockVMSet.EXPECT().GetNodeNameByIPConfigurationID(gomock.Any(), missingNICIPConfigID).Return("", "", fmt.Errorf("NIC lookup: %w", errNICNotFound))
	mockVMSet.EXPECT().GetPrimaryVMSetName().Return("k8s-agentpool1-00000000")

	az := GetTestCloud(ctrl)
	az.VMSet = mockVMSet
	az.nodeInformerSynced = func() bool { return true }
	az.excludeLoadBalancerNodes = utilsets.NewString(excludedNodeName)
	backendPoolID := az.getBackendPoolID(testClusterName, testClusterName)
	wantPools := []*armnetwork.BackendAddressPool{{
		ID: ptr.To(backendPoolID),
		Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
			BackendIPConfigurations: []*armnetwork.InterfaceIPConfiguration{
				{ID: ptr.To(missingVMIPConfigID)},
				{ID: ptr.To(excludedIPConfigID)},
			},
		},
	}}
	mockVMSet.EXPECT().EnsureBackendPoolDeleted(gomock.Any(), gomock.Any(), []string{backendPoolID}, gomock.Any(), wantPools, false).Return(false, nil)

	bc := newBackendPoolTypeNodeIPConfig(az)
	svc := fixture.NewFixture().Kubernetes().Service().WithIPFamilies(v1.IPv4Protocol).Build()
	var logs strings.Builder
	ctx := log.NewContext(t.Context(), funcr.New(func(_, message string) { fmt.Fprintln(&logs, message) }, funcr.Options{Verbosity: 2}))
	_, _, updatedLB, err := bc.ReconcileBackendPools(ctx, testClusterName, &svc, &lb)
	assert.NoError(t, err)
	assert.Equal(t, lb, *updatedLB)
	assert.Regexp(t, "vm not found for ipConfID.*"+missingVMIPConfigID, logs.String())
	assert.Regexp(t, "Skipped backend IP configuration because its NIC was not found.*"+missingNICIPConfigID, logs.String())
	assert.Regexp(t, "Skipped backend IP configuration because its NIC is not attached to a VM.*"+detachedNICIPConfigID, logs.String())
}

func TestReconcileBackendPoolsNodeIPConfigCleanup(t *testing.T) {
	k8sFx := fixture.NewFixture().Kubernetes()

	const (
		excludedNodeName      = "excluded-node"
		excludedIPConfigID    = "excluded"
		excludedIPv6ConfigID  = "excluded-ipv6"
		eligibleIPv4ConfigID  = "other-eligible-worker-ipv4"
		missingVMIPConfigID   = "missing-vm"
		detachedNICIPConfigID = "detached-nic"
		missingNICIPConfigID  = "missing-nic"
		noNodeNameIPConfigID  = "no-node-name"
		lookupErrorIPConfigID = "lookup-error"
		cacheErrorIPConfigID  = "cache-error"
	)
	type pool struct {
		name        string
		ipConfigIDs []string
	}
	poolProperties := func(ids []string) *armnetwork.BackendAddressPoolPropertiesFormat {
		props := &armnetwork.BackendAddressPoolPropertiesFormat{}
		for _, id := range ids {
			props.BackendIPConfigurations = append(props.BackendIPConfigurations, &armnetwork.InterfaceIPConfiguration{ID: ptr.To(id)})
		}
		return props
	}
	lookupErr := errors.New("error")
	cacheErr := errors.New("VM cache lookup failed")
	nodeLookupByIPConfigID := map[string]struct {
		nodeName string
		err      error
	}{
		excludedIPConfigID:    {nodeName: excludedNodeName},
		excludedIPv6ConfigID:  {nodeName: excludedNodeName},
		eligibleIPv4ConfigID:  {nodeName: "other-eligible-worker"},
		missingVMIPConfigID:   {err: cloudprovider.InstanceNotFound},
		detachedNICIPConfigID: {err: errNICNotAttachedToVM},
		missingNICIPConfigID:  {err: errNICNotFound},
		noNodeNameIPConfigID:  {},
		lookupErrorIPConfigID: {nodeName: "k8s-agentpool1-00000000", err: lookupErr},
		cacheErrorIPConfigID:  {err: cacheErr},
	}
	ipv4Service := k8sFx.Service().WithIPFamilies(v1.IPv4Protocol).Build()
	dualStackService := k8sFx.Service().WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).Build()
	ipv4Pool := pool{name: testClusterName, ipConfigIDs: []string{excludedIPConfigID}}
	ipv6Pool := pool{name: getBackendPoolName(testClusterName, consts.IPVersionIPv6), ipConfigIDs: []string{detachedNICIPConfigID, missingNICIPConfigID}}

	for _, tc := range []struct {
		name        string
		service     v1.Service
		pools       []pool
		wantCleanup []pool
		wantErr     error
	}{
		{
			name:        "only the excluded node is found: keep it and request removal of the missing VM's IP configuration",
			service:     ipv4Service,
			pools:       []pool{{name: testClusterName, ipConfigIDs: []string{missingVMIPConfigID, detachedNICIPConfigID, missingNICIPConfigID, noNodeNameIPConfigID, excludedIPConfigID}}},
			wantCleanup: []pool{{name: testClusterName, ipConfigIDs: []string{missingVMIPConfigID}}},
		},
		{
			name:    "IPv4 pool listed first: no cleanup when IPv4 has only an excluded node and IPv6 references a detached NIC and a missing NIC",
			service: dualStackService,
			pools:   []pool{ipv4Pool, ipv6Pool},
		},
		{
			name:    "IPv6 pool listed first: no cleanup when IPv4 has only an excluded node and IPv6 references a detached NIC and a missing NIC",
			service: dualStackService,
			pools:   []pool{ipv6Pool, ipv4Pool},
		},
		{
			name:    "only IPv4 has another eligible node: request removal of the excluded node's IPv4 membership and the missing VM's IPv6 entry",
			service: dualStackService,
			pools: []pool{
				{name: ipv4Pool.name, ipConfigIDs: []string{excludedIPConfigID, eligibleIPv4ConfigID}},
				{name: ipv6Pool.name, ipConfigIDs: []string{excludedIPv6ConfigID, missingVMIPConfigID, missingNICIPConfigID}},
			},
			wantCleanup: []pool{
				{name: ipv4Pool.name, ipConfigIDs: []string{excludedIPConfigID}},
				{name: ipv6Pool.name, ipConfigIDs: []string{missingVMIPConfigID}},
			},
		},
		{
			name:    "first node lookup fails: return the error without cleanup",
			service: ipv4Service,
			pools:   []pool{{name: testClusterName, ipConfigIDs: []string{lookupErrorIPConfigID}}},
			wantErr: lookupErr,
		},
		{
			name:    "node lookup fails after a missing VM and a detached NIC: return the error without partial cleanup",
			service: ipv4Service,
			pools:   []pool{{name: testClusterName, ipConfigIDs: []string{missingVMIPConfigID, detachedNICIPConfigID, cacheErrorIPConfigID}}},
			wantErr: cacheErr,
		},
		{
			name:    "IPv4 lookup fails after IPv6 selected a missing VM: return the error without cleaning up either pool",
			service: dualStackService,
			pools: []pool{
				{name: testClusterName, ipConfigIDs: []string{lookupErrorIPConfigID}},
				{name: ipv6Pool.name, ipConfigIDs: []string{missingVMIPConfigID}},
			},
			wantErr: lookupErr,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			az := GetTestCloud(ctrl)
			vmSet := NewMockVMSet(ctrl)
			az.VMSet = vmSet
			az.excludeLoadBalancerNodes = utilsets.NewString(excludedNodeName)
			vmSet.EXPECT().GetPrimaryVMSetName().Return("vmss")

			lb := &armnetwork.LoadBalancer{Name: ptr.To(testClusterName), Properties: &armnetwork.LoadBalancerPropertiesFormat{}}
			for _, p := range tc.pools {
				lb.Properties.BackendAddressPools = append(lb.Properties.BackendAddressPools, &armnetwork.BackendAddressPool{
					Name: ptr.To(p.name), Properties: poolProperties(p.ipConfigIDs),
				})
				for _, id := range p.ipConfigIDs {
					lookup, ok := nodeLookupByIPConfigID[id]
					if !ok {
						t.Fatalf("no node lookup defined for IP configuration %q", id)
					}
					vmSet.EXPECT().GetNodeNameByIPConfigurationID(gomock.Any(), id).Return(lookup.nodeName, "", lookup.err)
				}
			}
			for _, p := range tc.wantCleanup {
				poolID := az.getBackendPoolID(testClusterName, p.name)
				pool := &armnetwork.BackendAddressPool{ID: ptr.To(poolID), Properties: poolProperties(p.ipConfigIDs)}
				vmSet.EXPECT().EnsureBackendPoolDeleted(gomock.Any(), gomock.Any(), []string{poolID}, gomock.Any(), []*armnetwork.BackendAddressPool{pool}, false).Return(false, nil)
			}

			_, poolAddedToLB, updatedLB, err := newBackendPoolTypeNodeIPConfig(az).ReconcileBackendPools(t.Context(), testClusterName, &tc.service, lb)
			assert.ErrorIs(t, err, tc.wantErr)
			if tc.wantErr == nil && assert.NotNil(t, updatedLB) {
				assert.False(t, poolAddedToLB, "all requested backend pools already exist")
				assert.Len(t, updatedLB.Properties.BackendAddressPools, len(tc.pools))
				returnedIPConfigIDsByPool := make(map[string][]string)
				for _, bp := range updatedLB.Properties.BackendAddressPools {
					name := ptr.Deref(bp.Name, "")
					for _, ipConfig := range bp.Properties.BackendIPConfigurations {
						returnedIPConfigIDsByPool[name] = append(returnedIPConfigIDsByPool[name], ptr.Deref(ipConfig.ID, ""))
					}
				}
				for _, p := range tc.pools {
					assert.ElementsMatch(t, p.ipConfigIDs, returnedIPConfigIDsByPool[p.name], "backend pool %q should retain its IP configuration IDs", p.name)
				}
			}
		})
	}
}

func TestReconcileBackendPoolsNodeIPConfigDualStackCleanup(t *testing.T) {
	k8sFx := fixture.NewFixture().Kubernetes()

	const (
		poolIDPrefix       = "/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/" + testClusterName + "/backendAddressPools/"
		ipv4ServicePoolID  = poolIDPrefix + testClusterName
		ipv6ServicePoolID  = ipv4ServicePoolID + "-" + consts.IPVersionIPv6String
		ipv4OutboundPoolID = poolIDPrefix + "aksOutboundBackendPool"
		ipv6OutboundPoolID = ipv4OutboundPoolID + "-" + consts.IPVersionIPv6String

		excludedWorkerNIC      = "excluded-worker-nic"
		otherEligibleWorker    = "other-eligible-worker"
		otherEligibleWorkerNIC = otherEligibleWorker + "-nic"
		nicForMissingVM        = "missing-vm-nic"
		missingNIC             = "missing-nic"
	)

	dualStackService := k8sFx.Service().WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).Build()
	for _, tc := range []struct {
		name                     string
		service                  v1.Service
		nicsInIPv4Pool           []string
		nicsInIPv6Pool           []string
		extraNICConfigs          []*armnetwork.InterfaceIPConfiguration
		wantPoolIDsOnIPv4Config  []string
		wantPoolIDsOnIPv6Config  []string
		wantSecondaryIPv4PoolIDs []string
	}{
		{
			name:                    "only IPv4 has another eligible worker: remove the excluded worker from the IPv4 pool and keep it in the IPv6 pool",
			service:                 dualStackService,
			nicsInIPv4Pool:          []string{excludedWorkerNIC, otherEligibleWorkerNIC},
			nicsInIPv6Pool:          []string{excludedWorkerNIC, nicForMissingVM, missingNIC},
			wantPoolIDsOnIPv4Config: []string{ipv4OutboundPoolID},
			wantPoolIDsOnIPv6Config: []string{ipv6ServicePoolID, ipv6OutboundPoolID},
		},
		{
			name:                    "only IPv6 has another eligible worker: remove the excluded worker from the IPv6 pool and keep it in the IPv4 pool",
			service:                 dualStackService,
			nicsInIPv4Pool:          []string{excludedWorkerNIC, nicForMissingVM, missingNIC},
			nicsInIPv6Pool:          []string{excludedWorkerNIC, otherEligibleWorkerNIC},
			wantPoolIDsOnIPv4Config: []string{ipv4ServicePoolID, ipv4OutboundPoolID},
			wantPoolIDsOnIPv6Config: []string{ipv6OutboundPoolID},
		},
		{
			name:                    "both pools have another eligible worker: remove the excluded worker from both Service pools",
			service:                 dualStackService,
			nicsInIPv4Pool:          []string{excludedWorkerNIC, otherEligibleWorkerNIC},
			nicsInIPv6Pool:          []string{excludedWorkerNIC, otherEligibleWorkerNIC},
			wantPoolIDsOnIPv4Config: []string{ipv4OutboundPoolID},
			wantPoolIDsOnIPv6Config: []string{ipv6OutboundPoolID},
		},
		{
			name:           "IPv4-only Service: remove the shared pools from the primary IPv4 and secondary IPv6 configurations",
			service:        k8sFx.Service().WithIPFamilies(v1.IPv4Protocol).Build(),
			nicsInIPv4Pool: []string{excludedWorkerNIC, otherEligibleWorkerNIC},
			nicsInIPv6Pool: []string{excludedWorkerNIC, otherEligibleWorkerNIC},
			extraNICConfigs: []*armnetwork.InterfaceIPConfiguration{{
				Name: ptr.To("secondary-ipv4"),
				Properties: &armnetwork.InterfaceIPConfigurationPropertiesFormat{
					Primary:                         ptr.To(false),
					PrivateIPAddressVersion:         ptr.To(armnetwork.IPVersionIPv4),
					LoadBalancerBackendAddressPools: []*armnetwork.BackendAddressPool{{ID: ptr.To(ipv4ServicePoolID)}},
				},
			}},
			wantPoolIDsOnIPv4Config:  []string{ipv4OutboundPoolID},
			wantPoolIDsOnIPv6Config:  []string{ipv6OutboundPoolID},
			wantSecondaryIPv4PoolIDs: []string{ipv4ServicePoolID},
		},
	} {
		for _, firstListedFamily := range []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol} {
			t.Run(tc.name+"/LB lists the "+string(firstListedFamily)+" pool first", func(t *testing.T) {
				reconcile := func(t *testing.T, az *Cloud, excludedNICID string) {
					t.Helper()
					nics := az.ComputeClientFactory.GetInterfaceClient().(*mock_interfaceclient.MockInterface)
					vms := az.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
					notFound := &azcore.ResponseError{StatusCode: http.StatusNotFound}
					nics.EXPECT().Get(gomock.Any(), az.ResourceGroup, otherEligibleWorkerNIC, nil).Return(buildTestNICWithVMName(otherEligibleWorker), nil).AnyTimes()
					vms.EXPECT().Get(gomock.Any(), az.ResourceGroup, otherEligibleWorker, nil).Return(&armcompute.VirtualMachine{}, nil).AnyTimes()
					listedNICs := slices.Concat(tc.nicsInIPv4Pool, tc.nicsInIPv6Pool)
					if slices.Contains(listedNICs, nicForMissingVM) {
						nics.EXPECT().Get(gomock.Any(), az.ResourceGroup, nicForMissingVM, nil).Return(buildTestNICWithVMName("missing-vm"), nil).MinTimes(1)
						vms.EXPECT().Get(gomock.Any(), az.ResourceGroup, "missing-vm", nil).Return(nil, notFound).MinTimes(1)
					}
					if slices.Contains(listedNICs, missingNIC) {
						nics.EXPECT().Get(gomock.Any(), az.ResourceGroup, missingNIC, nil).Return(nil, notFound).MinTimes(1)
					}

					pool := func(name, id, ipConfigPath string, nicNames []string) *armnetwork.BackendAddressPool {
						p := &armnetwork.BackendAddressPool{Name: ptr.To(name), ID: ptr.To(id), Properties: &armnetwork.BackendAddressPoolPropertiesFormat{}}
						for _, nicName := range nicNames {
							nicID := excludedNICID
							if nicName != excludedWorkerNIC {
								nicID = getNetworkInterfaceID(az.SubscriptionID, az.ResourceGroup, nicName)
							}
							ipConfigID := nicID + ipConfigPath
							p.Properties.BackendIPConfigurations = append(p.Properties.BackendIPConfigurations, &armnetwork.InterfaceIPConfiguration{ID: ptr.To(ipConfigID)})
						}
						return p
					}
					ipv4 := pool(testClusterName, ipv4ServicePoolID, "/ipConfigurations/ipconfig1", tc.nicsInIPv4Pool)
					// ARM IDs are case-insensitive; a spelling difference must not cause another update.
					ipv6 := pool(getBackendPoolName(testClusterName, true), ipv6ServicePoolID, "/ipconfigurations/ipconfigv6", tc.nicsInIPv6Pool)
					pools := []*armnetwork.BackendAddressPool{ipv4, ipv6}
					if firstListedFamily == v1.IPv6Protocol {
						pools = []*armnetwork.BackendAddressPool{ipv6, ipv4}
					}
					lb := &armnetwork.LoadBalancer{Name: ptr.To(testClusterName), Properties: &armnetwork.LoadBalancerPropertiesFormat{BackendAddressPools: pools}}
					lbClient := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
					lbClient.EXPECT().Get(gomock.Any(), az.ResourceGroup, testClusterName, nil).Return(lb, nil).Times(1)

					_, poolAdded, _, err := newBackendPoolTypeNodeIPConfig(az).ReconcileBackendPools(t.Context(), testClusterName, &tc.service, lb)
					assert.NoError(t, err)
					assert.False(t, poolAdded)
				}
				checkPoolMemberships := func(t *testing.T, poolIDsByConfig map[string][]string) {
					t.Helper()
					assert.ElementsMatch(t, tc.wantPoolIDsOnIPv4Config, poolIDsByConfig["ipconfig1"], "pool IDs on the excluded worker's IPv4 configuration")
					assert.ElementsMatch(t, tc.wantPoolIDsOnIPv6Config, poolIDsByConfig["ipconfigv6"], "pool IDs on the excluded worker's IPv6 configuration")
				}

				t.Run("availability set updates the NIC", func(t *testing.T) {
					const excludedWorker = "excluded-worker"
					az := GetTestCloud(gomock.NewController(t)) // Uses the availability-set implementation.
					az.LoadBalancerSKU = consts.LoadBalancerSKUStandard
					az.excludeLoadBalancerNodes = utilsets.NewString(excludedWorker)
					nicID := getNetworkInterfaceID(az.SubscriptionID, az.ResourceGroup, excludedWorkerNIC)
					vm := buildDefaultTestVirtualMachine(az.getAvailabilitySetID(az.ResourceGroup, az.PrimaryAvailabilitySetName), []string{nicID})
					vmClient := az.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
					vmClient.EXPECT().Get(gomock.Any(), az.ResourceGroup, excludedWorker, nil).Return(vm, nil).AnyTimes()

					currentNIC := buildDefaultTestInterface(true, []string{ipv4ServicePoolID, ipv4OutboundPoolID})
					currentNIC.ID, currentNIC.Name = ptr.To(nicID), ptr.To(excludedWorkerNIC)
					currentNIC.Properties.VirtualMachine = buildTestNICWithVMName(excludedWorker).Properties.VirtualMachine
					currentNIC.Properties.IPConfigurations[0].Name = ptr.To("ipconfig1")
					ipv6Config := buildDefaultTestInterface(false, []string{ipv6ServicePoolID, ipv6OutboundPoolID}).Properties.IPConfigurations[0]
					ipv6Config.Name = ptr.To("ipconfigv6")
					currentNIC.Properties.IPConfigurations = append(currentNIC.Properties.IPConfigurations, ipv6Config)
					currentNIC.Properties.IPConfigurations = append(currentNIC.Properties.IPConfigurations, tc.extraNICConfigs...)

					nicClient := az.ComputeClientFactory.GetInterfaceClient().(*mock_interfaceclient.MockInterface)
					nicClient.EXPECT().Get(gomock.Any(), az.ResourceGroup, excludedWorkerNIC, nil).
						DoAndReturn(func(context.Context, string, string, *string) (*armnetwork.Interface, error) {
							return deepcopy.Copy(currentNIC).(*armnetwork.Interface), nil
						}).AnyTimes()
					var writes atomic.Int32
					nicClient.EXPECT().CreateOrUpdate(gomock.Any(), az.ResourceGroup, excludedWorkerNIC, gomock.Any()).
						DoAndReturn(func(_ context.Context, _, _ string, updated armnetwork.Interface) (*armnetwork.Interface, error) {
							writes.Add(1)
							poolIDsByConfig := make(map[string][]string)
							for _, config := range updated.Properties.IPConfigurations {
								for _, pool := range config.Properties.LoadBalancerBackendAddressPools {
									poolIDsByConfig[*config.Name] = append(poolIDsByConfig[*config.Name], *pool.ID)
								}
							}
							checkPoolMemberships(t, poolIDsByConfig)
							assert.ElementsMatch(t, tc.wantSecondaryIPv4PoolIDs, poolIDsByConfig["secondary-ipv4"], "pool IDs on the excluded worker's secondary IPv4 configuration")
							return &updated, nil
						}).AnyTimes()

					reconcile(t, az, nicID)
					assert.EqualValues(t, 1, writes.Load(), "NIC updates to the excluded worker")
				})

				t.Run("Uniform VMSS updates the VM instance", func(t *testing.T) {
					const excludedWorker = "worker-000000"
					az := GetTestCloud(gomock.NewController(t))
					az.LoadBalancerSKU = consts.LoadBalancerSKUStandard
					az.VMType = consts.VMTypeVMSS
					az.DisableAvailabilitySetNodes = true
					az.excludeLoadBalancerNodes = utilsets.NewString(excludedWorker)
					vmSet, err := newScaleSet(az)
					if err != nil {
						t.Fatal(err)
					}
					az.VMSet = vmSet

					vmssClient := az.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
					vmssClient.EXPECT().List(gomock.Any(), az.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{buildTestVMSS(testVMSSName, "worker-")}, nil).AnyTimes()
					instances, _, _ := buildTestVirtualMachineEnv(az, testVMSSName, "", 0, []string{excludedWorker}, "Succeeded", true)
					currentInstance := instances[0]
					initialConfigs := currentInstance.Properties.NetworkProfileConfiguration.NetworkInterfaceConfigurations[0].Properties.IPConfigurations
					initialConfigs[0].Properties.LoadBalancerBackendAddressPools = []*armcompute.SubResource{{ID: ptr.To(ipv4ServicePoolID)}, {ID: ptr.To(ipv4OutboundPoolID)}}
					initialConfigs[1].Properties.LoadBalancerBackendAddressPools = []*armcompute.SubResource{{ID: ptr.To(ipv6ServicePoolID)}, {ID: ptr.To(ipv6OutboundPoolID)}}

					instanceClient := az.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
					instanceClient.EXPECT().ListVMInstanceView(gomock.Any(), az.ResourceGroup, testVMSSName).
						DoAndReturn(func(context.Context, string, string) ([]*armcompute.VirtualMachineScaleSetVM, error) {
							return []*armcompute.VirtualMachineScaleSetVM{deepcopy.Copy(currentInstance).(*armcompute.VirtualMachineScaleSetVM)}, nil
						}).AnyTimes()
					var writes atomic.Int32
					instanceClient.EXPECT().BeginUpdate(gomock.Any(), az.ResourceGroup, testVMSSName, "0", gomock.Any(), gomock.Any()).
						DoAndReturn(func(_ context.Context, _, _, _ string, updated armcompute.VirtualMachineScaleSetVM, _ *armcompute.VirtualMachineScaleSetVMsClientBeginUpdateOptions) (*runtime.Poller[armcompute.VirtualMachineScaleSetVMsClientUpdateResponse], error) {
							writes.Add(1)
							poolIDsByConfig := make(map[string][]string)
							for _, config := range updated.Properties.NetworkProfileConfiguration.NetworkInterfaceConfigurations[0].Properties.IPConfigurations {
								for _, pool := range config.Properties.LoadBalancerBackendAddressPools {
									poolIDsByConfig[*config.Name] = append(poolIDsByConfig[*config.Name], *pool.ID)
								}
							}
							checkPoolMemberships(t, poolIDsByConfig)
							return nil, nil
						}).AnyTimes()

					nicID := *currentInstance.Properties.NetworkProfile.NetworkInterfaces[0].ID
					reconcile(t, az, nicID)
					assert.EqualValues(t, 1, writes.Load(), "VMSS instance updates to the excluded worker")
				})
			})
		}
	}
}

func TestReconcileBackendPoolsNodeIPConfigPreConfigured(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	lb := buildDefaultTestLB(testClusterName, []string{
		"/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/k8s-agentpool1-00000000-nic-1/ipConfigurations/ipconfig1",
		"/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/k8s-agentpool2-00000000-nic-1/ipConfigurations/ipconfig1",
	})

	mockVMSet := NewMockVMSet(ctrl)
	mockVMSet.EXPECT().GetNodeNameByIPConfigurationID(gomock.Any(), gomock.Any()).Times(0)
	mockVMSet.EXPECT().EnsureBackendPoolDeleted(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	mockVMSet.EXPECT().GetPrimaryVMSetName().Return("k8s-agentpool1-00000000")

	az := GetTestCloud(ctrl)
	az.VMSet = mockVMSet
	az.PreConfiguredBackendPoolLoadBalancerTypes = consts.PreConfiguredBackendPoolLoadBalancerTypesAll

	svc := fixture.NewFixture().Kubernetes().Service().WithIPFamilies(v1.IPv4Protocol).Build()
	bc := newBackendPoolTypeNodeIPConfig(az)
	preConfigured, changed, updatedLB, err := bc.ReconcileBackendPools(context.TODO(), testClusterName, &svc, &lb)
	assert.True(t, preConfigured)
	assert.False(t, changed)
	assert.Equal(t, lb, *updatedLB)
	assert.NoError(t, err)
}

func TestReconcileBackendPoolsNodeIPToIPConfig(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	az := GetTestCloud(ctrl)

	lb := buildLBWithVMIPs(testClusterName, []string{"10.0.0.1", "10.0.0.2"})
	mockBPClient := az.NetworkClientFactory.GetBackendAddressPoolClient().(*mock_backendaddresspoolclient.MockInterface)
	mockBPClient.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, fmt.Errorf("create or update LB backend pool error"))
	mockLBClient := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
	mockLBClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)

	bc := newBackendPoolTypeNodeIPConfig(az)
	svc := fixture.NewFixture().Kubernetes().Service().WithIPFamilies(v1.IPv4Protocol).Build()
	_, _, _, err := bc.ReconcileBackendPools(context.TODO(), testClusterName, &svc, lb)
	assert.Contains(t, err.Error(), "create or update LB backend pool error")

	lb = buildLBWithVMIPs(testClusterName, []string{"10.0.0.1", "10.0.0.2"})
	mockBPClient.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
	_, _, updatedLB, err := bc.ReconcileBackendPools(context.TODO(), testClusterName, &svc, lb)
	assert.NoError(t, err)
	assert.Nil(t, updatedLB)
	assert.Empty(t, (lb.Properties.BackendAddressPools)[0].Properties.LoadBalancerBackendAddresses)
}

func TestReconcileBackendPoolsNodeIP(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	lb := buildLBWithVMIPs("kubernetes", []string{"10.0.0.1", "10.0.0.2"})
	nodes := []*v1.Node{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "vmss-0",
			},
			Status: v1.NodeStatus{
				Addresses: []v1.NodeAddress{
					{
						Type:    v1.NodeInternalIP,
						Address: "10.0.0.1",
					},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "vmss-1",
			},
			Status: v1.NodeStatus{
				Addresses: []v1.NodeAddress{
					{
						Type:    v1.NodeInternalIP,
						Address: "10.0.0.2",
					},
				},
			},
		},
	}

	bp := armnetwork.BackendAddressPool{
		Name: ptr.To("kubernetes"),
		Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
			VirtualNetwork: &armnetwork.SubResource{
				ID: ptr.To("vnet"),
			},
			LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{
				{
					Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
						IPAddress: ptr.To("10.0.0.2"),
					},
				},
			},
		},
	}

	az := GetTestCloud(ctrl)
	az.LoadBalancerBackendPoolConfigurationType = consts.LoadBalancerBackendPoolConfigurationTypeNodeIP
	az.KubeClient = fake.NewSimpleClientset(nodes[0], nodes[1])
	az.excludeLoadBalancerNodes = utilsets.NewString("vmss-0")
	az.nodePrivateIPs["vmss-0"] = utilsets.NewString("10.0.0.1")

	lbClient := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
	bpClient := az.NetworkClientFactory.GetBackendAddressPoolClient().(*mock_backendaddresspoolclient.MockInterface)
	bpClient.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), bp).Return(nil, nil)
	lbClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&armnetwork.LoadBalancer{}, nil)

	bi := newBackendPoolTypeNodeIP(az)

	service := fixture.NewFixture().Kubernetes().Service().WithIPFamilies(v1.IPv4Protocol).Build()

	_, _, updatedLB, err := bi.ReconcileBackendPools(context.TODO(), "kubernetes", &service, lb)
	assert.Equal(t, armnetwork.LoadBalancer{}, *updatedLB)
	assert.NoError(t, err)

	lb = &armnetwork.LoadBalancer{
		Name:       ptr.To(testClusterName),
		Properties: &armnetwork.LoadBalancerPropertiesFormat{},
	}
	az = GetTestCloud(ctrl)
	az.PreConfiguredBackendPoolLoadBalancerTypes = consts.PreConfiguredBackendPoolLoadBalancerTypesAll
	bi = newBackendPoolTypeNodeIP(az)
	preConfigured, changed, updatedLB, err := bi.ReconcileBackendPools(context.TODO(), testClusterName, &service, lb)
	assert.NoError(t, err)
	assert.False(t, preConfigured)
	assert.Equal(t, lb, updatedLB)
	assert.True(t, changed)
}

func TestReconcileBackendPoolsNodeIPEmptyPool(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	az := GetTestCloud(ctrl)

	lb := buildLBWithVMIPs("kubernetes", []string{})

	mockVMSet := NewMockVMSet(ctrl)
	mockVMSet.EXPECT().EnsureBackendPoolDeleted(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(true, nil)
	mockVMSet.EXPECT().GetPrimaryVMSetName().Return("k8s-agentpool1-00000000")

	mockLBClient := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
	mockLBClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&armnetwork.LoadBalancer{}, nil)

	az.LoadBalancerBackendPoolConfigurationType = consts.LoadBalancerBackendPoolConfigurationTypeNodeIP
	az.VMSet = mockVMSet
	bi := newBackendPoolTypeNodeIP(az)

	service := fixture.NewFixture().Kubernetes().Service().WithIPFamilies(v1.IPv4Protocol).Build()

	_, _, updatedLB, err := bi.ReconcileBackendPools(context.TODO(), "kubernetes", &service, lb)
	assert.Equal(t, armnetwork.LoadBalancer{}, *updatedLB)
	assert.NoError(t, err)
}

func TestReconcileBackendPoolsNodeIPPreConfigured(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	lb := buildLBWithVMIPs("kubernetes", []string{"10.0.0.1", "10.0.0.2"})
	az := GetTestCloud(ctrl)
	az.PreConfiguredBackendPoolLoadBalancerTypes = consts.PreConfiguredBackendPoolLoadBalancerTypesAll

	mockVMSet := NewMockVMSet(ctrl)
	mockVMSet.EXPECT().GetNodeNameByIPConfigurationID(gomock.Any(), gomock.Any()).Times(0)
	mockVMSet.EXPECT().EnsureBackendPoolDeleted(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	mockVMSet.EXPECT().GetPrimaryVMSetName().Return("k8s-agentpool1-00000000").AnyTimes()
	az.VMSet = mockVMSet

	service := fixture.NewFixture().Kubernetes().Service().WithIPFamilies(v1.IPv4Protocol).Build()
	bi := newBackendPoolTypeNodeIP(az)
	preConfigured, changed, updatedLB, err := bi.ReconcileBackendPools(context.TODO(), "kubernetes", &service, lb)
	assert.True(t, preConfigured)
	assert.False(t, changed)
	assert.Equal(t, lb, updatedLB)
	assert.NoError(t, err)
}

func TestReconcileBackendPoolsNodeIPConfigToIP(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	lb := buildDefaultTestLB(testClusterName, []string{
		"/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/k8s-agentpool1-00000000-nic-1/ipConfigurations/ipconfig1",
		"/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/k8s-agentpool2-00000000-nic-1/ipConfigurations/ipconfig1",
	})
	mockVMSet := NewMockVMSet(ctrl)
	mockVMSet.EXPECT().EnsureBackendPoolDeleted(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(false, fmt.Errorf("delete LB backend pool error"))
	mockVMSet.EXPECT().GetPrimaryVMSetName().Return("k8s-agentpool1-00000000").AnyTimes()

	az := GetTestCloud(ctrl)
	az.VMSet = mockVMSet
	bi := newBackendPoolTypeNodeIP(az)
	svc := fixture.NewFixture().Kubernetes().Service().WithIPFamilies(v1.IPv4Protocol).Build()
	_, _, _, err := bi.ReconcileBackendPools(context.TODO(), testClusterName, &svc, &lb)
	assert.Contains(t, err.Error(), "delete LB backend pool error")

	lb = buildDefaultTestLB(testClusterName, []string{
		"/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/k8s-agentpool1-00000000-nic-1/ipConfigurations/ipconfig1",
		"/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/k8s-agentpool2-00000000-nic-1/ipConfigurations/ipconfig1",
	})
	mockVMSet.EXPECT().EnsureBackendPoolDeleted(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(false, nil)
	mockLBClient := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
	mockLBClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&armnetwork.LoadBalancer{}, nil)
	_, _, updatedLB, err := bi.ReconcileBackendPools(context.TODO(), testClusterName, &svc, &lb)
	assert.NoError(t, err)
	assert.Equal(t, armnetwork.LoadBalancer{}, *updatedLB)
	assert.Empty(t, (lb.Properties.BackendAddressPools)[0].Properties.LoadBalancerBackendAddresses)
}

func TestReconcileBackendPoolsNodeIPConfigToIPWithMigrationAPI(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	az := GetTestCloud(ctrl)

	lb := buildDefaultTestLB(testClusterName, []string{
		"/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/k8s-agentpool1-00000000-nic-1/ipConfigurations/ipconfig1",
		"/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/k8s-agentpool2-00000000-nic-1/ipConfigurations/ipconfig1",
	})

	mockVMSet := NewMockVMSet(ctrl)
	mockVMSet.EXPECT().EnsureBackendPoolDeleted(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(true, nil)
	mockVMSet.EXPECT().GetPrimaryVMSetName().Return("k8s-agentpool1-00000000").AnyTimes()

	mockLBClient := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
	mockBPClient := az.NetworkClientFactory.GetBackendAddressPoolClient().(*mock_backendaddresspoolclient.MockInterface)
	mockLBClient.EXPECT().MigrateToIPBased(gomock.Any(), gomock.Any(), "testCluster", &armnetwork.LoadBalancersClientMigrateToIPBasedOptions{
		Parameters: &armnetwork.MigrateLoadBalancerToIPBasedRequest{
			Pools: to.SliceOfPtrs("testCluster")},
	}).Return(armnetwork.LoadBalancersClientMigrateToIPBasedResponse{}, &azcore.ResponseError{ErrorCode: "error"})
	az.VMSet = mockVMSet
	az.EnableMigrateToIPBasedBackendPoolAPI = true
	az.LoadBalancerSKU = "standard"
	az.MultipleStandardLoadBalancerConfigurations = []config.MultipleStandardLoadBalancerConfiguration{{Name: "kubernetes"}}

	bi := newBackendPoolTypeNodeIP(az)
	svc := fixture.NewFixture().Kubernetes().Service().WithIPFamilies(v1.IPv4Protocol).Build()
	_, _, _, err := bi.ReconcileBackendPools(context.TODO(), testClusterName, &svc, &lb)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "error")

	mockLBClient.EXPECT().MigrateToIPBased(gomock.Any(), gomock.Any(), "testCluster", &armnetwork.LoadBalancersClientMigrateToIPBasedOptions{
		Parameters: &armnetwork.MigrateLoadBalancerToIPBasedRequest{
			Pools: to.SliceOfPtrs("testCluster")},
	}).Return(armnetwork.LoadBalancersClientMigrateToIPBasedResponse{}, nil)
	bps := buildLBWithVMIPs(testClusterName, []string{"1.2.3.4", "2.3.4.5"}).Properties.BackendAddressPools
	mockBPClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return((bps)[0], nil)
	mockLBClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&armnetwork.LoadBalancer{}, nil)
	_, _, updatedLB, err := bi.ReconcileBackendPools(context.TODO(), testClusterName, &svc, &lb)
	assert.NoError(t, err)
	assert.Equal(t, armnetwork.LoadBalancer{}, *updatedLB)
}

func buildTestLoadBalancerBackendPoolWithIPs(name string, ips []string) *armnetwork.BackendAddressPool {
	backendPool := &armnetwork.BackendAddressPool{
		Name: &name,
		Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
			LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{},
		},
	}
	for _, ip := range ips {
		ip := ip
		backendPool.Properties.LoadBalancerBackendAddresses = append(backendPool.Properties.LoadBalancerBackendAddresses, &armnetwork.LoadBalancerBackendAddress{
			Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
				IPAddress: &ip,
			},
		})
	}

	return backendPool
}

func TestRemoveNodeIPAddressFromBackendPool(t *testing.T) {
	for _, tc := range []struct {
		description                           string
		removeAll, useMultiSLB                bool
		unwantedIPs, existingIPs, expectedIPs []string
		isNodeIP                              bool
	}{
		{
			description: "removeNodeIPAddressFromBackendPool should remove the unwanted IP addresses from the backend pool",
			unwantedIPs: []string{"1.2.3.4", "4.3.2.1"},
			existingIPs: []string{"1.2.3.4", "5.6.7.8", "4.3.2.1", ""},
			expectedIPs: []string{"5.6.7.8", ""},
		},
		{
			description: "removeNodeIPAddressFromBackendPool should not make the backend pool empty",
			unwantedIPs: []string{"1.2.3.4", "4.3.2.1"},
			existingIPs: []string{"1.2.3.4", "4.3.2.1"},
			expectedIPs: []string{"1.2.3.4", "4.3.2.1"},
		},
		{
			description: "removeNodeIPAddressFromBackendPool should make the backend pool empty for multi-SLB",
			unwantedIPs: []string{"1.2.3.4", "4.3.2.1"},
			existingIPs: []string{"1.2.3.4", "4.3.2.1"},
			useMultiSLB: true,
			expectedIPs: []string{},
		},
		{
			description: "removeNodeIPAddressFromBackendPool should remove all the IP addresses from the backend pool",
			removeAll:   true,
			unwantedIPs: []string{"1.2.3.4", "4.3.2.1"},
			existingIPs: []string{"1.2.3.4", "4.3.2.1", ""},
			expectedIPs: []string{""},
		},
		{
			description: "removeNodeIPAddressFromBackendPool should skip non-IP based backend addresses when isNodeIP is false",
			unwantedIPs: []string{"1.2.3.4"},
			existingIPs: []string{"1.2.3.4", ""},
			expectedIPs: []string{""},
		},
		{
			description: "removeNodeIPAddressFromBackendPool should remove non-IP based backend addresses when isNodeIP is true",
			unwantedIPs: []string{"1.2.3.4"},
			existingIPs: []string{"1.2.3.4", ""},
			expectedIPs: []string{},
			useMultiSLB: true,
			isNodeIP:    true,
		},
	} {
		t.Run(tc.description, func(t *testing.T) {
			backendPool := buildTestLoadBalancerBackendPoolWithIPs("kubernetes", tc.existingIPs)
			expectedBackendPool := buildTestLoadBalancerBackendPoolWithIPs("kubernetes", tc.expectedIPs)

			removeNodeIPAddressesFromBackendPool(backendPool, tc.unwantedIPs, tc.removeAll, tc.useMultiSLB, tc.isNodeIP)
			assert.Equal(t, expectedBackendPool, backendPool)
		})
	}
}
func TestAddNodeIPAddressesToBackendPoolDeduplicates(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	for _, tc := range []struct {
		name            string
		existingIPs     []string
		inputIPs        []string
		expectedIPs     []string
		expectedChanged bool
	}{
		{
			name:            "with duplicate IPs on empty pool",
			existingIPs:     nil,
			inputIPs:        []string{"10.0.0.1", "10.0.0.1", "10.0.0.2"},
			expectedIPs:     []string{"10.0.0.1", "10.0.0.2"},
			expectedChanged: true,
		},
		{
			name:            "with duplicate IPs and pre-existing addresses",
			existingIPs:     []string{"10.0.0.1"},
			inputIPs:        []string{"10.0.0.2", "10.0.0.2", "10.0.0.1"},
			expectedIPs:     []string{"10.0.0.1", "10.0.0.2"},
			expectedChanged: true,
		},
		{
			name:            "with all duplicate IPs already in pool",
			existingIPs:     []string{"10.0.0.1", "10.0.0.2"},
			inputIPs:        []string{"10.0.0.1", "10.0.0.1", "10.0.0.2"},
			expectedIPs:     []string{"10.0.0.1", "10.0.0.2"},
			expectedChanged: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cloud := GetTestCloud(ctrl)
			cloud.nodePrivateIPToNodeNameMap = map[string]string{
				"10.0.0.1": "node1",
				"10.0.0.2": "node2",
			}

			bp := buildTestLoadBalancerBackendPoolWithIPs("test-pool", tc.existingIPs)
			changed := cloud.addNodeIPAddressesToBackendPool(bp, tc.inputIPs)
			assert.Equal(t, tc.expectedChanged, changed)

			var actualIPs []string
			for _, addr := range bp.Properties.LoadBalancerBackendAddresses {
				actualIPs = append(actualIPs, ptr.Deref(addr.Properties.IPAddress, ""))
			}
			assert.Equal(t, tc.expectedIPs, actualIPs)
		})
	}
}

func TestGetBackendPoolNodeNamesWithMissingNodeNames(t *testing.T) {
	az := &Cloud{
		nodePrivateIPToNodeNameMap: map[string]string{"10.0.0.1": "node1"},
	}
	bp := buildTestLoadBalancerBackendPoolWithIPs(testClusterName, []string{"10.0.0.1", "10.0.0.2"})
	bi := &backendPoolTypeNodeIP{az}
	assert.ElementsMatch(t, []string{"node1", ""}, bi.getBackendPoolNodeNames(bp))
}

func TestAddNodeIPAddressesToBackendPoolWithMissingNodeNames(t *testing.T) {
	az := &Cloud{
		nodePrivateIPToNodeNameMap: map[string]string{"10.0.0.1": "Node1"},
	}
	bp := buildTestLoadBalancerBackendPoolWithIPs(testClusterName, nil)
	assert.True(t, az.addNodeIPAddressesToBackendPool(bp, []string{"10.0.0.1", "10.0.0.2"}))
	addresses := bp.Properties.LoadBalancerBackendAddresses
	if !assert.Len(t, addresses, 2) {
		return
	}
	assert.Equal(t, "Node1", ptr.Deref(addresses[0].Name, ""))
	assert.Equal(t, "10.0.0.1", ptr.Deref(addresses[0].Properties.IPAddress, ""))
	assert.NotNil(t, addresses[1].Name)
	assert.Equal(t, "", ptr.Deref(addresses[1].Name, ""))
	assert.Equal(t, "10.0.0.2", ptr.Deref(addresses[1].Properties.IPAddress, ""))
}

func TestGetBackendPrivateIPsNodeIPConfig(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	lb := buildDefaultTestLB(testClusterName, []string{"ipconfig1", "ipconfig2"})
	mockVMSet := NewMockVMSet(ctrl)
	mockVMSet.EXPECT().GetNodeNameByIPConfigurationID(gomock.Any(), "ipconfig1").Return("node1", "", nil)
	mockVMSet.EXPECT().GetNodeNameByIPConfigurationID(gomock.Any(), "ipconfig2").Return("node2", "", nil)

	az := GetTestCloud(ctrl)
	az.nodePrivateIPs = map[string]*utilsets.IgnoreCaseSet{
		"node1": utilsets.NewString("1.2.3.4", "fe80::1"),
	}
	az.VMSet = mockVMSet
	bc := newBackendPoolTypeNodeIPConfig(az)
	svc := fixture.NewFixture().Kubernetes().Service().Build()
	ipv4, ipv6 := bc.GetBackendPrivateIPs(context.TODO(), testClusterName, &svc, &lb)
	assert.Equal(t, []string{"1.2.3.4"}, ipv4)
	assert.Equal(t, []string{"fe80::1"}, ipv6)
}

func TestGetBackendPrivateIPsNodeIP(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	svc := fixture.NewFixture().Kubernetes().Service().Build()
	testcases := []struct {
		desc         string
		lb           *armnetwork.LoadBalancer
		expectedIPv4 []string
		expectedIPv6 []string
	}{
		{
			"normal",
			buildLBWithVMIPs(testClusterName, []string{"1.2.3.4", "fe80::1"}),
			[]string{"1.2.3.4"},
			[]string{"fe80::1"},
		},
		{
			"some invalid IPs",
			buildLBWithVMIPs(testClusterName, []string{"1.2.3.4.5", "fe80::1"}),
			[]string{},
			[]string{"fe80::1"},
		},
		{
			"no IPs",
			buildLBWithVMIPs(testClusterName, []string{}),
			[]string{},
			[]string{},
		},
	}
	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			az := GetTestCloud(ctrl)
			az.VMSet = NewMockVMSet(ctrl)
			bi := newBackendPoolTypeNodeIP(az)
			ipv4, ipv6 := bi.GetBackendPrivateIPs(context.TODO(), testClusterName, &svc, tc.lb)
			assert.Equal(t, tc.expectedIPv4, ipv4)
			assert.Equal(t, tc.expectedIPv6, ipv6)
		})
	}
}

func TestGetBackendIPConfigurationsToBeDeleted(t *testing.T) {
	for _, tc := range []struct {
		description                         string
		bipConfigNotFound, bipConfigExclude []*armnetwork.InterfaceIPConfiguration
		skippedIPConfigCount                int
		expected                            map[string]bool
	}{
		{
			description: "should ignore excluded IP configurations if the backend pool will be empty after removing IP configurations of not found vms",
			bipConfigNotFound: []*armnetwork.InterfaceIPConfiguration{
				{ID: ptr.To("ipconfig1")},
				{ID: ptr.To("ipconfig2")},
			},
			bipConfigExclude: []*armnetwork.InterfaceIPConfiguration{
				{ID: ptr.To("ipconfig3")},
			},
			expected: map[string]bool{
				"ipconfig1": true,
				"ipconfig2": true,
			},
		},
		{
			description: "should remove both not found and excluded vms",
			bipConfigNotFound: []*armnetwork.InterfaceIPConfiguration{
				{ID: ptr.To("ipconfig1")},
			},
			bipConfigExclude: []*armnetwork.InterfaceIPConfiguration{
				{ID: ptr.To("ipconfig3")},
			},
			expected: map[string]bool{
				"ipconfig1": true,
				"ipconfig3": true,
			},
		},
		{
			description: "should remove all not found vms even if the backend pool will be empty",
			bipConfigNotFound: []*armnetwork.InterfaceIPConfiguration{
				{ID: ptr.To("ipconfig1")},
				{ID: ptr.To("ipconfig2")},
				{ID: ptr.To("ipconfig3")},
			},
			bipConfigExclude: []*armnetwork.InterfaceIPConfiguration{
				{ID: ptr.To("ipconfig4")},
			},
			expected: map[string]bool{
				"ipconfig1": true,
				"ipconfig2": true,
				"ipconfig3": true,
			},
		},
		{
			description:          "should return only the IP configuration for the VM that was not found when one NIC is skipped and the remaining node is excluded",
			bipConfigNotFound:    []*armnetwork.InterfaceIPConfiguration{{ID: ptr.To("ipconfig1")}},
			bipConfigExclude:     []*armnetwork.InterfaceIPConfiguration{{ID: ptr.To("ipconfig3")}},
			skippedIPConfigCount: 1,
			expected:             map[string]bool{"ipconfig1": true},
		},
		{
			description:          "should return only the excluded node's IP configuration for removal when one NIC is skipped and a non-excluded node remains",
			bipConfigExclude:     []*armnetwork.InterfaceIPConfiguration{{ID: ptr.To("ipconfig2")}},
			skippedIPConfigCount: 1,
			expected:             map[string]bool{"ipconfig2": true},
		},
		{
			description: "should return no IP configurations for removal when one NIC is skipped and both remaining nodes are excluded",
			bipConfigExclude: []*armnetwork.InterfaceIPConfiguration{
				{ID: ptr.To("ipconfig2")},
				{ID: ptr.To("ipconfig3")},
			},
			skippedIPConfigCount: 1,
			expected:             map[string]bool{},
		},
	} {
		bp := armnetwork.BackendAddressPool{
			Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
				BackendIPConfigurations: []*armnetwork.InterfaceIPConfiguration{
					{ID: ptr.To("ipconfig1")},
					{ID: ptr.To("ipconfig2")},
					{ID: ptr.To("ipconfig3")},
				},
			},
		}

		ipConfigs := getBackendIPConfigurationsToBeDeleted(bp, tc.bipConfigNotFound, tc.bipConfigExclude, tc.skippedIPConfigCount)
		actual := make(map[string]bool)
		for _, ipConfig := range ipConfigs {
			actual[*ipConfig.ID] = true
		}
		assert.Equal(t, tc.expected, actual, tc.description)
	}
}

func TestGroupNICRemovalsByPoolIDs(t *testing.T) {
	poolWithSelectedIPConfigs := func(poolID, configName string, nicIDs ...string) *armnetwork.BackendAddressPool {
		props := &armnetwork.BackendAddressPoolPropertiesFormat{}
		for _, nicID := range nicIDs {
			props.BackendIPConfigurations = append(props.BackendIPConfigurations, &armnetwork.InterfaceIPConfiguration{
				ID: ptr.To(nicID + "/ipConfigurations/" + configName),
			})
		}
		return &armnetwork.BackendAddressPool{ID: ptr.To(poolID), Properties: props}
	}

	t.Run("remove worker 1 from IPv4, workers 2 and 3 from IPv4 and IPv6 together, and worker 4 from IPv6", func(t *testing.T) {
		// Workers 1 and 4 have same-named NICs in different resource groups.
		worker1NICID := getNetworkInterfaceID("sub", "rg-1", "worker-nic")
		worker2NICID := getNetworkInterfaceID("sub", "rg-1", "worker-2-nic")
		worker3NICID := getNetworkInterfaceID("sub", "rg-1", "worker-3-nic")
		worker4NICID := getNetworkInterfaceID("sub", "rg-2", "worker-nic")

		got := groupNICRemovalsByPoolIDs([]*armnetwork.BackendAddressPool{
			poolWithSelectedIPConfigs("service-ipv4", "ipconfig1", worker1NICID, worker2NICID, worker3NICID),
			poolWithSelectedIPConfigs("service-ipv6", "ipconfigv6", worker2NICID, worker3NICID, worker4NICID),
		})
		assert.ElementsMatch(t, [][]*armnetwork.BackendAddressPool{
			{poolWithSelectedIPConfigs("service-ipv4", "ipconfig1", worker1NICID)},
			{
				poolWithSelectedIPConfigs("service-ipv4", "ipconfig1", worker2NICID, worker3NICID),
				poolWithSelectedIPConfigs("service-ipv6", "ipconfigv6", worker2NICID, worker3NICID),
			},
			{poolWithSelectedIPConfigs("service-ipv6", "ipconfigv6", worker4NICID)},
		}, got)
	})

	t.Run("Uniform VMSS instances with the same NIC name: remove instance 1 from IPv4 and IPv6, and instance 2 from IPv6 only", func(t *testing.T) {
		const vmssID = "/subscriptions/sub/resourceGroups/rg-1/providers/Microsoft.Compute/virtualMachineScaleSets/vmss-1"
		worker1NICID := vmssID + "/virtualMachines/1/networkInterfaces/worker-nic"
		worker2NICID := vmssID + "/virtualMachines/2/networkInterfaces/worker-nic"

		got := groupNICRemovalsByPoolIDs([]*armnetwork.BackendAddressPool{
			poolWithSelectedIPConfigs("service-ipv4", "ipconfig1", worker1NICID),
			poolWithSelectedIPConfigs("service-ipv6", "ipconfigv6", worker1NICID, worker2NICID),
		})
		assert.ElementsMatch(t, [][]*armnetwork.BackendAddressPool{
			{
				poolWithSelectedIPConfigs("service-ipv4", "ipconfig1", worker1NICID),
				poolWithSelectedIPConfigs("service-ipv6", "ipconfigv6", worker1NICID),
			},
			{poolWithSelectedIPConfigs("service-ipv6", "ipconfigv6", worker2NICID)},
		}, got)
	})
}
