/*
Copyright 2020 The Kubernetes Authors.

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
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v12"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	coordinationv1 "k8s.io/api/coordination/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	netutils "k8s.io/utils/net"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/cloud-provider-azure/internal/testutil/fixture"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/backendaddresspoolclient/mock_backendaddresspoolclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/loadbalancerclient/mock_loadbalancerclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/publicipaddressclient/mock_publicipaddressclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/securitygroupclient/mock_securitygroupclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/virtualmachinescalesetclient/mock_virtualmachinescalesetclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/cache"
	"sigs.k8s.io/cloud-provider-azure/pkg/consts"
	"sigs.k8s.io/cloud-provider-azure/pkg/provider/config"
	providererrors "sigs.k8s.io/cloud-provider-azure/pkg/provider/errors"
	"sigs.k8s.io/cloud-provider-azure/pkg/provider/privatelinkservice"
	"sigs.k8s.io/cloud-provider-azure/pkg/provider/securitygroup"
	"sigs.k8s.io/cloud-provider-azure/pkg/provider/subnet"
	"sigs.k8s.io/cloud-provider-azure/pkg/provider/zone"
	"sigs.k8s.io/cloud-provider-azure/pkg/util/deepcopy"
	"sigs.k8s.io/cloud-provider-azure/pkg/util/iputil"
	utilsets "sigs.k8s.io/cloud-provider-azure/pkg/util/sets"
)

// LBInUseRawError is the LoadBalancerInUseByVirtualMachineScaleSet raw error
const LBInUseRawError = `{
	"error": {
    	"code": "LoadBalancerInUseByVirtualMachineScaleSet",
    	"message": "Cannot delete load balancer /subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb since its child resources lb are in use by virtual machine scale set /subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss.",
    	"details": []
  	}
}`

const (
	expectedPIPID = "/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip1"
	rgprefix      = "/subscriptions/subscription/resourceGroups/rg"
	ipv6Suffix    = "-IPv6"
)

func TestExistsPip(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	fx := fixture.NewFixture()
	azureFx := fx.Azure()
	k8sFx := fx.Kubernetes()

	testcases := []struct {
		desc               string
		service            v1.Service
		expectedClientList func(client *mock_publicipaddressclient.MockInterface)
		expectedExist      bool
	}{
		{
			"IPv4 exists",
			k8sFx.Service().WithUID("service").WithIPFamilies(v1.IPv4Protocol).Build(),
			func(client *mock_publicipaddressclient.MockInterface) {
				pips := []*armnetwork.PublicIPAddress{
					ptr.To(azureFx.PublicIPAddress("testCluster-aservice").WithAddress("1.2.3.4").Build()),
				}
				client.EXPECT().List(gomock.Any(), "rg").Return(pips, nil)
			},
			true,
		},
		{
			"IPv4 not exists",
			k8sFx.Service().WithUID("service").WithIPFamilies(v1.IPv4Protocol).Build(),
			func(client *mock_publicipaddressclient.MockInterface) {
				client.EXPECT().List(gomock.Any(), "rg").Return([]*armnetwork.PublicIPAddress{}, nil).MaxTimes(2)
			},
			false,
		},
		{
			"IPv4 non-public LoadBalancer IP does not trigger Public IP list",
			k8sFx.Service().
				WithIPFamilies(v1.IPv4Protocol).
				WithLoadBalancerIP(v1.IPv4Protocol, "10.0.0.5").
				Build(),
			func(_ *mock_publicipaddressclient.MockInterface) {},
			false,
		},
		{
			"IPv6 exists",
			k8sFx.Service().WithUID("service").WithIPFamilies(v1.IPv6Protocol).Build(),
			func(client *mock_publicipaddressclient.MockInterface) {
				pips := []*armnetwork.PublicIPAddress{
					ptr.To(azureFx.PublicIPAddress("testCluster-aservice").WithAddress("fe::1").Build()),
				}
				client.EXPECT().List(gomock.Any(), "rg").Return(pips, nil)
			},
			true,
		},
		{
			"IPv6 not exists - should not have suffix",
			k8sFx.Service().WithUID("service").WithIPFamilies(v1.IPv6Protocol).Build(),
			func(client *mock_publicipaddressclient.MockInterface) {
				pips := []*armnetwork.PublicIPAddress{
					ptr.To(azureFx.PublicIPAddress("testCluster-aservice-IPv6").WithAddress("fe::1").Build()),
				}
				client.EXPECT().List(gomock.Any(), "rg").Return(pips, nil).MaxTimes(2)
			},
			false,
		},
		{
			"DualStack exists",
			k8sFx.Service().WithUID("service").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				Build(),
			func(client *mock_publicipaddressclient.MockInterface) {
				pips := []*armnetwork.PublicIPAddress{
					ptr.To(azureFx.PublicIPAddress("testCluster-aservice").WithAddress("1.2.3.4").Build()),
					ptr.To(azureFx.PublicIPAddress("testCluster-aservice-IPv6").WithAddress("fe::1").Build()),
				}
				client.EXPECT().List(gomock.Any(), "rg").Return(pips, nil)
			},
			true,
		},
		{
			"DualStack, IPv4 not exists",
			k8sFx.Service().WithUID("service").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				Build(),
			func(client *mock_publicipaddressclient.MockInterface) {
				pips := []*armnetwork.PublicIPAddress{
					ptr.To(azureFx.PublicIPAddress("testCluster-aservice-IPv6").WithAddress("fe::1").Build()),
				}
				client.EXPECT().List(gomock.Any(), "rg").Return(pips, nil).MaxTimes(2)
			},
			false,
		},
	}
	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			az := GetTestCloud(ctrl)
			service := tc.service
			mockPIPsClient := az.NetworkClientFactory.GetPublicIPAddressClient().(*mock_publicipaddressclient.MockInterface)
			tc.expectedClientList(mockPIPsClient)
			exist := az.existsPip(context.TODO(), "testCluster", &service)
			assert.Equal(t, tc.expectedExist, exist)
		})
	}
}

// TODO: Dualstack
func TestGetLoadBalancer(t *testing.T) {
	fx := fixture.NewFixture()
	azureFx := fx.Azure()
	k8sFx := fx.Kubernetes()

	lb1 := azureFx.LoadBalancer().WithName("testCluster").Build()
	lb2 := azureFx.LoadBalancer().WithName("testCluster").
		WithFrontends(azureFx.FrontendIPConfig("aservice").WithPublicIPID("testCluster-aservice").Build()).
		Build()
	lb3 := azureFx.LoadBalancer().WithName("testCluster-internal").
		WithFrontends(azureFx.FrontendIPConfig("aservice").WithPrivateIP("10.0.0.6").Build()).
		Build()

	tests := []struct {
		desc           string
		service        v1.Service
		existingLBs    []*armnetwork.LoadBalancer
		pipExists      bool
		expectedGotLB  bool
		expectedStatus *v1.LoadBalancerStatus
	}{
		{
			desc:           "GetLoadBalancer should return true when only public IP exists",
			service:        k8sFx.Service().WithUID("service").Build(),
			existingLBs:    []*armnetwork.LoadBalancer{lb1},
			pipExists:      true,
			expectedGotLB:  true,
			expectedStatus: nil,
		},
		{
			desc:           "GetLoadBalancer should return false when neither public IP nor LB exists",
			service:        k8sFx.Service().WithUID("service").Build(),
			existingLBs:    []*armnetwork.LoadBalancer{lb1},
			pipExists:      false,
			expectedGotLB:  false,
			expectedStatus: nil,
		},
		{
			desc:          "GetLoadBalancer should return true when external service finds external LB",
			service:       k8sFx.Service().WithUID("service").Build(),
			existingLBs:   []*armnetwork.LoadBalancer{lb2},
			pipExists:     true,
			expectedGotLB: true,
			expectedStatus: &v1.LoadBalancerStatus{
				Ingress: []v1.LoadBalancerIngress{
					{IP: "1.2.3.4"},
				},
			},
		},
		{
			desc:          "GetLoadBalancer should return true when internal service finds internal LB",
			service:       k8sFx.Service().WithUID("service").WithInternalEnabled().Build(),
			existingLBs:   []*armnetwork.LoadBalancer{lb3},
			expectedGotLB: true,
			expectedStatus: &v1.LoadBalancerStatus{
				Ingress: []v1.LoadBalancerIngress{
					{IP: "10.0.0.6"},
				},
			},
		},
		{
			desc:          "GetLoadBalancer should return true when external service finds previous internal LB",
			service:       k8sFx.Service().WithUID("service").Build(),
			existingLBs:   []*armnetwork.LoadBalancer{lb3},
			expectedGotLB: true,
			expectedStatus: &v1.LoadBalancerStatus{
				Ingress: []v1.LoadBalancerIngress{
					{IP: "10.0.0.6"},
				},
			},
		},
		{
			desc:          "GetLoadBalancer should return true when internal service finds previous external LB",
			service:       k8sFx.Service().WithUID("service").WithInternalEnabled().Build(),
			existingLBs:   []*armnetwork.LoadBalancer{lb2},
			pipExists:     true,
			expectedGotLB: true,
			expectedStatus: &v1.LoadBalancerStatus{
				Ingress: []v1.LoadBalancerIngress{
					{IP: "1.2.3.4"},
				},
			},
		},
	}

	for _, c := range tests {
		t.Run(c.desc, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			az := GetTestCloud(ctrl)
			mockPIPsClient := az.NetworkClientFactory.GetPublicIPAddressClient().(*mock_publicipaddressclient.MockInterface)
			if c.pipExists {
				mockPIPsClient.EXPECT().List(gomock.Any(), "rg").Return([]*armnetwork.PublicIPAddress{
					ptr.To(azureFx.PublicIPAddress("testCluster-aservice").WithAddress("1.2.3.4").Build()),
				}, nil)
			} else {
				mockPIPsClient.EXPECT().List(gomock.Any(), "rg").Return([]*armnetwork.PublicIPAddress{}, nil).MaxTimes(2)
			}
			mockLBsClient := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
			mockLBsClient.EXPECT().List(gomock.Any(), az.Config.ResourceGroup).Return(c.existingLBs, nil)

			service := c.service
			status, existsLB, err := az.GetLoadBalancer(context.TODO(), testClusterName, &service)
			assert.Nil(t, err)
			assert.Equal(t, c.expectedGotLB, existsLB)
			assert.Equal(t, c.expectedStatus, status)
		})
	}
}

func TestFindRule(t *testing.T) {
	azureFx := fixture.NewFixture().Azure()

	tests := []struct {
		msg          string
		existingRule []*armnetwork.LoadBalancingRule
		curRule      *armnetwork.LoadBalancingRule
		expected     bool
	}{
		{
			msg:      "empty existing rules should return false",
			expected: false,
		},
		{
			msg: "rule names don't match should return false",
			existingRule: []*armnetwork.LoadBalancingRule{
				azureFx.LoadBalancingRule("httpProbe1").WithFrontendPort(1).Build(),
			},
			curRule:  azureFx.LoadBalancingRule("httpProbe2").WithFrontendPort(1).Build(),
			expected: false,
		},
		{
			msg: "rule names match while protocols don't should return false",
			existingRule: []*armnetwork.LoadBalancingRule{
				azureFx.LoadBalancingRule("httpRule").WithProtocol(armnetwork.TransportProtocolTCP).Build(),
			},
			curRule:  azureFx.LoadBalancingRule("httpRule").WithProtocol(armnetwork.TransportProtocolUDP).Build(),
			expected: false,
		},
		{
			msg: "rule names match while EnableTCPResets don't should return false",
			existingRule: []*armnetwork.LoadBalancingRule{
				azureFx.LoadBalancingRule("httpRule").WithProtocol(armnetwork.TransportProtocolTCP).WithEnableTCPReset(true).Build(),
			},
			curRule:  azureFx.LoadBalancingRule("httpRule").WithProtocol(armnetwork.TransportProtocolTCP).WithEnableTCPReset(false).Build(),
			expected: false,
		},
		{
			msg: "rule names match while frontend ports don't should return false",
			existingRule: []*armnetwork.LoadBalancingRule{
				azureFx.LoadBalancingRule("httpProbe").WithFrontendPort(1).Build(),
			},
			curRule:  azureFx.LoadBalancingRule("httpProbe").WithFrontendPort(2).Build(),
			expected: false,
		},
		{
			msg: "rule names match while backend ports don't should return false",
			existingRule: []*armnetwork.LoadBalancingRule{
				azureFx.LoadBalancingRule("httpProbe").WithBackendPort(1).Build(),
			},
			curRule:  azureFx.LoadBalancingRule("httpProbe").WithBackendPort(2).Build(),
			expected: false,
		},
		{
			msg: "rule names match while idletimeout don't should return false",
			existingRule: []*armnetwork.LoadBalancingRule{
				azureFx.LoadBalancingRule("httpRule").WithIdleTimeoutInMinutes(1).Build(),
			},
			curRule:  azureFx.LoadBalancingRule("httpRule").WithIdleTimeoutInMinutes(2).Build(),
			expected: false,
		},
		{
			msg: "rule names match while idletimeout nil should return true",
			existingRule: []*armnetwork.LoadBalancingRule{
				azureFx.LoadBalancingRule("httpRule").Build(),
			},
			curRule:  azureFx.LoadBalancingRule("httpRule").WithIdleTimeoutInMinutes(2).Build(),
			expected: true,
		},
		{
			msg: "rule names match while LoadDistribution don't should return false",
			existingRule: []*armnetwork.LoadBalancingRule{
				azureFx.LoadBalancingRule("httpRule").WithLoadDistribution(armnetwork.LoadDistributionSourceIP).Build(),
			},
			curRule:  azureFx.LoadBalancingRule("httpRule").WithLoadDistribution(armnetwork.LoadDistributionDefault).Build(),
			expected: false,
		},
		{
			msg: "rule and probe names match should return true",
			existingRule: []*armnetwork.LoadBalancingRule{
				azureFx.LoadBalancingRule("probe1").WithProbeID("probe").Build(),
			},
			curRule:  azureFx.LoadBalancingRule("probe1").WithProbeID("probe").Build(),
			expected: true,
		},
		{
			msg: "rule names match while probe don't should return false",
			existingRule: []*armnetwork.LoadBalancingRule{
				azureFx.LoadBalancingRule("probe1").Build(),
			},
			curRule:  azureFx.LoadBalancingRule("probe1").WithProbeID("probe").Build(),
			expected: false,
		},
		{
			msg: "both rule names and LoadBalancingRulePropertiesFormats match should return true",
			existingRule: []*armnetwork.LoadBalancingRule{
				azureFx.LoadBalancingRule("matchName").
					WithBackendPort(2).
					WithFrontendPort(2).
					WithLoadDistribution(armnetwork.LoadDistributionSourceIP).
					Build(),
			},
			curRule: azureFx.LoadBalancingRule("matchName").
				WithBackendPort(2).
				WithFrontendPort(2).
				WithLoadDistribution(armnetwork.LoadDistributionSourceIP).
				Build(),
			expected: true,
		},
		{
			msg: "rule and FrontendIPConfiguration names match should return true",
			existingRule: []*armnetwork.LoadBalancingRule{
				azureFx.LoadBalancingRule("matchName").WithFrontendIPConfigID("FrontendIPConfiguration").Build(),
			},
			curRule:  azureFx.LoadBalancingRule("matchName").WithFrontendIPConfigID("frontendipconfiguration").Build(),
			expected: true,
		},
		{
			msg: "rule names match while FrontendIPConfiguration don't should return false",
			existingRule: []*armnetwork.LoadBalancingRule{
				azureFx.LoadBalancingRule("matchName").WithFrontendIPConfigID("FrontendIPConfiguration").Build(),
			},
			curRule:  azureFx.LoadBalancingRule("matchName").WithFrontendIPConfigID("frontendipconifguration").Build(),
			expected: false,
		},
		{
			msg: "rule and BackendAddressPool names match should return true",
			existingRule: []*armnetwork.LoadBalancingRule{
				azureFx.LoadBalancingRule("matchName").WithBackendAddressPoolID("BackendAddressPool").Build(),
			},
			curRule:  azureFx.LoadBalancingRule("matchName").WithBackendAddressPoolID("backendaddresspool").Build(),
			expected: true,
		},
		{
			msg: "rule and Probe names match should return true",
			existingRule: []*armnetwork.LoadBalancingRule{
				azureFx.LoadBalancingRule("matchName").WithProbeID("Probe").Build(),
			},
			curRule:  azureFx.LoadBalancingRule("matchName").WithProbeID("probe").Build(),
			expected: true,
		},
	}

	for _, test := range tests {
		t.Run(test.msg, func(t *testing.T) {
			findResult := findRule(test.existingRule, test.curRule, true)
			assert.Equal(t, test.expected, findResult)
		})
	}
}

func TestSubnet(t *testing.T) {
	k8sFx := fixture.NewFixture().Kubernetes()
	for i, c := range []struct {
		desc     string
		service  v1.Service
		expected *string
	}{
		{
			desc:     "No annotation should return nil",
			service:  k8sFx.Service().Build(),
			expected: nil,
		},
		{
			desc: "annotation with subnet but no ILB should return nil",
			service: k8sFx.Service().
				WithInternalSubnet("subnet").
				Build(),
			expected: nil,
		},
		{
			desc: "annotation with subnet but ILB=false should return nil",
			service: k8sFx.Service().
				WithInternalSubnet("subnet").
				WithAnnotation(consts.ServiceAnnotationLoadBalancerInternal, "false").
				Build(),
			expected: nil,
		},
		{
			desc: "annotation with empty subnet should return nil",
			service: k8sFx.Service().
				WithInternalEnabled().
				WithInternalSubnet("").
				Build(),
			expected: nil,
		},
		{
			desc: "annotation with subnet and ILB should return subnet",
			service: k8sFx.Service().
				WithInternalEnabled().
				WithInternalSubnet("subnet").
				Build(),
			expected: ptr.To("subnet"),
		},
		{
			desc: "trim surrounding whitespace from the internal subnet",
			service: k8sFx.Service().
				WithInternalEnabled().
				WithInternalSubnet(" \tsubnet \n").
				Build(),
			expected: ptr.To("subnet"),
		},
		{
			desc: "return nil for a whitespace-only internal subnet",
			service: k8sFx.Service().
				WithInternalEnabled().
				WithInternalSubnet(" \t\n ").
				Build(),
		},
	} {
		realValue := getInternalSubnet(&c.service)
		assert.Equal(t, c.expected, realValue, fmt.Sprintf("TestCase[%d]: %s", i, c.desc))
	}
}

func TestEnsureLoadBalancerDeleted(t *testing.T) {
	const vmCount = 8
	const availabilitySetCount = 4

	k8sFx := fixture.NewFixture().Kubernetes()

	tests := []struct {
		desc              string
		service           v1.Service
		isInternalSvc     bool
		expectCreateError bool
		wrongRGAtDelete   bool
		flipService       bool
	}{
		{
			desc: "external service then flipped to internal should be created and deleted successfully",
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("service1").
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				Build(),
			flipService: true,
		},
		{
			desc: "internal service then flipped to external should be created and deleted successfully",
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("service2").
				WithUID("service2").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithInternalEnabled().
				Build(),
			isInternalSvc: true,
			flipService:   true,
		},
		{
			desc: "external service should be created and deleted successfully",
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("service3").
				WithUID("service3").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				Build(),
		},
		{
			desc: "internal service should be created and deleted successfully",
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("service4").
				WithUID("service4").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithInternalEnabled().
				Build(),
			isInternalSvc: true,
		},
		{
			desc: "annotated service with same resourceGroup should be created and deleted successfully",
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("service5").
				WithUID("service5").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithLoadBalancerResourceGroup("rg").
				Build(),
		},
		{
			desc: "annotated service with different resourceGroup shouldn't be created but should be deleted successfully",
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("service6").
				WithUID("service6").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithLoadBalancerResourceGroup("random-rg").
				WithLoadBalancerIP(v1.IPv4Protocol, "1.2.3.4").
				Build(),
			expectCreateError: true,
		},
		{
			desc: "annotated service with different resourceGroup shouldn't be created but should be deleted successfully",
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("service7").
				WithUID("service7").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithLoadBalancerResourceGroup("random-rg").
				Build(),
			expectCreateError: true,
			wrongRGAtDelete:   true,
		},
	}

	for i, c := range tests {
		i := i
		c := c
		t.Run(c.desc, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			az := GetTestCloud(ctrl)
			mockLBBackendPool := az.LoadBalancerBackendPool.(*MockBackendPool)
			mockLBBackendPool.EXPECT().ReconcileBackendPools(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, _ string, _ *v1.Service, lb *armnetwork.LoadBalancer) (bool, bool, *armnetwork.LoadBalancer, error) {
				return false, false, lb, nil
			}).AnyTimes()
			mockLBBackendPool.EXPECT().EnsureHostsInPool(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			mockLBBackendPool.EXPECT().GetBackendPrivateIPs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

			clusterResources, expectedInterfaces, expectedVirtualMachines := getClusterResources(az, vmCount, availabilitySetCount)
			setMockEnv(az, expectedInterfaces, expectedVirtualMachines, 5)

			service := c.service
			if c.service.Annotations[consts.ServiceAnnotationLoadBalancerInternal] == "true" {
				validateTestSubnet(t, az, &service)
			}

			expectedLBs := make([]*armnetwork.LoadBalancer, 0)
			originalLB := setMockLBs(az, &expectedLBs, "service", 1, i+1, c.isInternalSvc)
			lbClient := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
			if c.flipService {
				flippedLB := testClusterName
				if !c.isInternalSvc {
					flippedLB += consts.InternalLoadBalancerNameSuffix
				}
				lbClient.EXPECT().Get(gomock.Any(), az.ResourceGroup, flippedLB, gomock.Any()).
					Return(nil, &azcore.ResponseError{StatusCode: http.StatusNotFound})
			}

			mockPLSRepo := privatelinkservice.NewMockRepository(ctrl)
			mockPLSRepo.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&armnetwork.PrivateLinkService{ID: to.Ptr(consts.PrivateLinkServiceNotExistID)}, nil).AnyTimes()
			az.plsRepo = mockPLSRepo

			// create the service first.
			lbStatus, err := az.EnsureLoadBalancer(context.TODO(), testClusterName, &service, clusterResources.nodes)
			if c.expectCreateError {
				assert.NotNil(t, err, "TestCase[%d]: %s", i, c.desc)
			} else {
				assert.Nil(t, err, "TestCase[%d]: %s", i, c.desc)
				assert.NotNil(t, lbStatus, "TestCase[%d]: %s", i, c.desc)
				result, rerr := az.NetworkClientFactory.GetLoadBalancerClient().List(context.TODO(), az.ResourceGroup)
				assert.Nil(t, rerr, "TestCase[%d]: %s", i, c.desc)
				assert.Equal(t, 1, len(result), "TestCase[%d]: %s", i, c.desc)
				assert.Equal(t, 1, len(result[0].Properties.LoadBalancingRules), "TestCase[%d]: %s", i, c.desc)
			}

			// finally, delete it.
			if c.wrongRGAtDelete {
				az.LoadBalancerResourceGroup = "nil"
			} else {
				lbClient.EXPECT().Delete(gomock.Any(), az.ResourceGroup, originalLB).Return(nil).Times(1)
			}
			if c.flipService {
				service = *flipServiceInternalAnnotation(&service)
			}
			expectedLBs = make([]*armnetwork.LoadBalancer, 0)
			setMockLBs(az, &expectedLBs, "service", 1, i+1, c.isInternalSvc)

			err = az.EnsureLoadBalancerDeleted(context.TODO(), testClusterName, &service)
			assert.Nil(t, err, "TestCase[%d]: %s", i, c.desc)
		})
	}
}

// Deleting a floating-IP-disabled deny-all Service removes its own backend node IPs from the
// deny-all rule, so a Service sharing those nodes needs them put back. Under multiple standard
// load balancers, finding those nodes means knowing which load balancer the other Service is on.
func TestEnsureLoadBalancerDeletedKeepsDenyAllDestinationsOnMultipleStandardLoadBalancers(t *testing.T) {
	const (
		clusterName = "kubernetes"
		nodeName    = "node1"
		nodeIP      = "10.0.0.1"
	)

	for _, tt := range []struct {
		name           string
		placementKnown bool
		internal       bool
	}{
		// The first two differ only by the recorded placement, so a failure in both points elsewhere.
		{name: "when the placement is already recorded", placementKnown: true},
		{name: "on the first delete after a restart", placementKnown: false},
		// The load balancer name carries a suffix that the configuration name does not.
		{name: "on the first delete after a restart, on an internal load balancer", internal: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			az := GetTestCloud(ctrl)
			az.LoadBalancerSKU = consts.LoadBalancerSKUStandard
			az.LoadBalancerBackendPool = newBackendPoolTypeNodeIP(az)
			az.MultipleStandardLoadBalancerConfigurations = []config.MultipleStandardLoadBalancerConfiguration{
				{Name: clusterName},
			}
			az.nodePrivateIPs = map[string]*utilsets.IgnoreCaseSet{nodeName: utilsets.NewString(nodeIP)}
			az.nodePrivateIPToNodeNameMap = map[string]string{nodeIP: nodeName}

			annotations := map[string]string{
				consts.ServiceAnnotationDenyAllExceptLoadBalancerSourceRanges: "true",
				consts.ServiceAnnotationDisableLoadBalancerFloatingIP:         "true",
				consts.ServiceAnnotationLoadBalancerConfigurations:            clusterName,
			}
			lbName := clusterName
			if tt.internal {
				annotations[consts.ServiceAnnotationLoadBalancerInternal] = "true"
				lbName += consts.InternalLoadBalancerNameSuffix
			}

			newService := func(name string, port int32) *v1.Service {
				return &v1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:        name,
						Namespace:   "default",
						UID:         types.UID("uid-" + name),
						Annotations: annotations,
					},
					Spec: v1.ServiceSpec{
						Type:                     v1.ServiceTypeLoadBalancer,
						LoadBalancerSourceRanges: []string{"198.51.100.0/24"},
						Ports: []v1.ServicePort{{
							Name:     "http",
							Port:     port,
							Protocol: v1.ProtocolTCP,
							NodePort: 30000 + port,
						}},
					},
				}
			}
			deleted := newService("svc-a", 18080)
			survivor := newService("svc-b", 18081)

			if tt.placementKnown {
				az.MultipleStandardLoadBalancerConfigurations[0].ActiveServices =
					utilsets.NewString("default/svc-a", "default/svc-b")
				az.MultipleStandardLoadBalancerConfigurations[0].ActiveNodes = utilsets.NewString(nodeName)
				az.multipleStandardLoadBalancerConfigurationsSynced = true
			}

			node := &v1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: nodeName},
				Status:     v1.NodeStatus{Addresses: []v1.NodeAddress{{Type: v1.NodeInternalIP, Address: nodeIP}}},
			}
			kubeClient := fake.NewSimpleClientset([]runtime.Object{deleted, survivor, node}...)
			az.KubeClient = kubeClient
			informerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
			az.serviceLister = informerFactory.Core().V1().Services().Lister()
			az.nodeLister = informerFactory.Core().V1().Nodes().Lister()
			informerFactory.Start(wait.NeverStop)
			informerFactory.WaitForCacheSync(wait.NeverStop)

			// One load balancer and one node, so both Services need that node's IP on the deny-all rule.
			loadBalancer := &armnetwork.LoadBalancer{
				Name:     ptr.To(lbName),
				Location: ptr.To(az.Location),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{Name: ptr.To(az.getLoadBalancerRuleName(deleted, v1.ProtocolTCP, 18080, false))},
						{Name: ptr.To(az.getLoadBalancerRuleName(survivor, v1.ProtocolTCP, 18081, false))},
					},
					BackendAddressPools: []*armnetwork.BackendAddressPool{{
						Name: ptr.To(clusterName),
						Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
							LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{{
								Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{IPAddress: ptr.To(nodeIP)},
							}},
						},
					}},
					FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{},
				},
			}

			denyAllRule := &armnetwork.SecurityRule{
				Name: ptr.To(securitygroup.GenerateDenyAllSecurityRuleName(iputil.IPv4)),
				Properties: &armnetwork.SecurityRulePropertiesFormat{
					Protocol:                   ptr.To(armnetwork.SecurityRuleProtocolAsterisk),
					Access:                     ptr.To(armnetwork.SecurityRuleAccessDeny),
					Direction:                  ptr.To(armnetwork.SecurityRuleDirectionInbound),
					Priority:                   ptr.To(int32(4095)),
					SourceAddressPrefix:        ptr.To("*"),
					SourcePortRange:            ptr.To("*"),
					DestinationPortRange:       ptr.To("*"),
					DestinationAddressPrefixes: []*string{ptr.To(nodeIP)},
				},
			}
			securityGroup := &armnetwork.SecurityGroup{
				Name: ptr.To(az.SecurityGroupName),
				Properties: &armnetwork.SecurityGroupPropertiesFormat{
					SecurityRules: []*armnetwork.SecurityRule{denyAllRule},
				},
			}

			securityGroupClient := az.NetworkClientFactory.GetSecurityGroupClient().(*mock_securitygroupclient.MockInterface)
			securityGroupClient.EXPECT().
				Get(gomock.Any(), az.ResourceGroup, az.SecurityGroupName).
				Return(securityGroup, nil).
				Times(1)
			securityGroupClient.EXPECT().
				CreateOrUpdate(gomock.Any(), az.ResourceGroup, az.SecurityGroupName, gomock.Any()).
				DoAndReturn(func(
					_ context.Context,
					_, _ string,
					properties armnetwork.SecurityGroup,
				) (*armnetwork.SecurityGroup, error) {
					var denyAllDestinations []string
					for _, rule := range properties.Properties.SecurityRules {
						if ptr.Deref(rule.Name, "") != securitygroup.GenerateDenyAllSecurityRuleName(iputil.IPv4) {
							continue
						}
						denyAllDestinations = append(denyAllDestinations, securitygroup.ListDestinationPrefixes(rule)...)
					}
					assert.Contains(t, denyAllDestinations, nodeIP,
						"svc-b is backed by %s and still denies all, so the rule must keep it", nodeIP)
					return nil, nil
				}).
				Times(1)

			loadBalancerClient := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
			loadBalancerClient.EXPECT().List(gomock.Any(), gomock.Any()).
				Return([]*armnetwork.LoadBalancer{loadBalancer}, nil).AnyTimes()
			loadBalancerClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(loadBalancer, nil).Times(1)
			loadBalancerClient.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(1)

			publicIPClient := az.NetworkClientFactory.GetPublicIPAddressClient().(*mock_publicipaddressclient.MockInterface)
			publicIPClient.EXPECT().List(gomock.Any(), gomock.Any()).
				Return([]*armnetwork.PublicIPAddress{}, nil).Times(1)

			err := az.EnsureLoadBalancerDeleted(context.TODO(), clusterName, deleted)
			assert.NoError(t, err)
		})
	}
}

func TestEnsureLoadBalancerDeletedWithOwnConflictingAdditionalIP(t *testing.T) {
	k8sFx := fixture.NewFixture().Kubernetes()

	const serviceIP = "1.2.3.4"

	ctrl := gomock.NewController(t)
	az := GetTestCloud(ctrl)
	mockLBBackendPool := az.LoadBalancerBackendPool.(*MockBackendPool)
	mockLBBackendPool.EXPECT().ReconcileBackendPools(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, _ string, _ *v1.Service, lb *armnetwork.LoadBalancer) (bool, bool, *armnetwork.LoadBalancer, error) {
		return false, false, lb, nil
	}).AnyTimes()
	mockLBBackendPool.EXPECT().EnsureHostsInPool(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	mockLBBackendPool.EXPECT().GetBackendPrivateIPs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

	clusterResources, expectedInterfaces, expectedVirtualMachines := getClusterResources(az, 1, 1)
	setMockEnv(az, expectedInterfaces, expectedVirtualMachines, 1)
	loadBalancerClient := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
	loadBalancerClient.EXPECT().
		Delete(gomock.Any(), az.ResourceGroup, testClusterName).
		Return(nil).
		Times(1)
	securityGroupClient := mock_securitygroupclient.NewMockInterface(ctrl)
	initialSecurityGroup := getTestSecurityGroup(az)
	var securityGroupAfterCreate *armnetwork.SecurityGroup
	var err error
	az.nsgRepo, err = securitygroup.NewSecurityGroupRepo(
		az.SecurityGroupResourceGroup,
		az.SecurityGroupName,
		az.NsgCacheTTLInSeconds,
		az.DisableAPICallCache,
		securityGroupClient,
	)
	assert.NoError(t, err)
	gomock.InOrder(
		securityGroupClient.EXPECT().
			Get(gomock.Any(), az.SecurityGroupResourceGroup, az.SecurityGroupName).
			Return(initialSecurityGroup, nil),
		securityGroupClient.EXPECT().
			CreateOrUpdate(gomock.Any(), az.SecurityGroupResourceGroup, az.SecurityGroupName, gomock.Any()).
			DoAndReturn(func(
				_ context.Context,
				_, _ string,
				properties armnetwork.SecurityGroup,
			) (*armnetwork.SecurityGroup, error) {
				if assert.Len(t, properties.Properties.SecurityRules, 1) {
					assert.Equal(t, []string{serviceIP}, securitygroup.ListDestinationPrefixes(properties.Properties.SecurityRules[0]))
				}
				securityGroupAfterCreate = &properties
				return &properties, nil
			}),
		securityGroupClient.EXPECT().
			Get(gomock.Any(), az.SecurityGroupResourceGroup, az.SecurityGroupName).
			DoAndReturn(func(context.Context, string, string) (*armnetwork.SecurityGroup, error) {
				return securityGroupAfterCreate, nil
			}),
		securityGroupClient.EXPECT().
			CreateOrUpdate(gomock.Any(), az.SecurityGroupResourceGroup, az.SecurityGroupName, gomock.Any()).
			DoAndReturn(func(
				_ context.Context,
				_, _ string,
				properties armnetwork.SecurityGroup,
			) (*armnetwork.SecurityGroup, error) {
				assert.Empty(t, properties.Properties.SecurityRules)
				return &properties, nil
			}),
	)

	service := k8sFx.Service().
		WithNamespace(metav1.NamespaceDefault).
		WithName("service1").
		WithUID("service1").
		WithIPFamilies(v1.IPv4Protocol).
		WithPorts(k8sFx.TCPPort(80)).
		Build()
	expectedLBs := make([]*armnetwork.LoadBalancer, 0)
	setMockLBs(az, &expectedLBs, "service", 1, 1, false)

	mockPLSRepo := privatelinkservice.NewMockRepository(ctrl)
	mockPLSRepo.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&armnetwork.PrivateLinkService{ID: to.Ptr(consts.PrivateLinkServiceNotExistID)}, nil).AnyTimes()
	az.plsRepo = mockPLSRepo

	status, err := az.EnsureLoadBalancer(context.TODO(), testClusterName, &service, clusterResources.nodes)
	assert.NoError(t, err)
	if !assert.NotNil(t, status) || !assert.Equal(t, []v1.LoadBalancerIngress{{IP: serviceIP}}, status.Ingress) {
		return
	}
	service.Status.LoadBalancer = *status.DeepCopy()
	service.Annotations[consts.ServiceAnnotationAdditionalPublicIPs] = serviceIP

	expectedLBs = make([]*armnetwork.LoadBalancer, 0)
	setMockLBs(az, &expectedLBs, "service", 1, 1, false)
	expectedLBs[0].Properties.FrontendIPConfigurations[0].Properties.PublicIPAddress.ID = ptr.To(
		"/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-aservice1",
	)
	status, err = az.EnsureLoadBalancer(context.TODO(), testClusterName, &service, clusterResources.nodes)
	assert.Nil(t, status)
	assert.ErrorContains(t, err, "conflict with frontends of managed load balancers")
	assert.Equal(t, []v1.LoadBalancerIngress{{IP: serviceIP}}, service.Status.LoadBalancer.Ingress)

	assert.NoError(t, az.EnsureLoadBalancerDeleted(context.TODO(), testClusterName, &service))
}

func TestEnsureLoadBalancerLock(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	az := GetTestCloud(ctrl)
	kubeClient := fake.NewSimpleClientset()
	kubeClient.PrependReactor(
		"get", "leases",
		func(_ k8stesting.Action) (handled bool, ret runtime.Object, err error) {
			return true, nil, errors.New("get lease failed")
		})
	az.KubeClient = kubeClient
	az.azureResourceLocker = NewAzureResourceLocker(
		az, "holder", "aks-managed-resource-locker", "kube-system", 900,
	)

	svc := fixture.NewFixture().Kubernetes().Service().
		WithNamespace(metav1.NamespaceDefault).
		WithName("service").
		Build()
	_, err := az.EnsureLoadBalancer(context.Background(), testClusterName, &svc, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "get lease failed")
	assert.Contains(t, err.Error(), "EnsureLoadBalancer failed due to fail to lock azure resources")

	kubeClient = fake.NewSimpleClientset(&coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "aks-managed-resource-locker",
			Namespace: "kube-system",
		},
		Spec: coordinationv1.LeaseSpec{
			LeaseDurationSeconds: ptr.To[int32](900),
		},
	})
	// update lease failed for the second time
	count := 0
	kubeClient.PrependReactor(
		"update", "leases",
		func(_ k8stesting.Action) (handled bool, ret runtime.Object, err error) {
			count++
			if count == 2 {
				return true, nil, errors.New("update lease failed")
			}
			return false, nil, nil
		})
	az.KubeClient = kubeClient
	az.azureResourceLocker = NewAzureResourceLocker(
		az, "holder", "aks-managed-resource-locker", "kube-system", 900,
	)
	mockLBClient := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
	mockLBClient.EXPECT().List(gomock.Any(), gomock.Any()).
		Return(nil, &azcore.ResponseError{ErrorCode: "list lb failed"})

	_, err = az.EnsureLoadBalancer(context.Background(), testClusterName, &svc, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "update lease failed")
	assert.Contains(t, err.Error(), "list lb failed")
}

func TestEnsureLoadBalancerDeletedLock(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	az := GetTestCloud(ctrl)
	kubeClient := fake.NewSimpleClientset()
	kubeClient.PrependReactor(
		"get", "leases",
		func(_ k8stesting.Action) (handled bool, ret runtime.Object, err error) {
			return true, nil, errors.New("get lease failed")
		})
	az.KubeClient = kubeClient
	az.azureResourceLocker = NewAzureResourceLocker(
		az, "holder", "aks-managed-resource-locker", "kube-system", 900,
	)

	svc := fixture.NewFixture().Kubernetes().Service().
		WithNamespace(metav1.NamespaceDefault).
		WithName("service").
		Build()
	err := az.EnsureLoadBalancerDeleted(context.Background(), testClusterName, &svc)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "get lease failed")
	assert.Contains(t, err.Error(), "EnsureLoadBalancerDeleted failed due to fail to lock azure resources")

	kubeClient = fake.NewSimpleClientset(&coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "aks-managed-resource-locker",
			Namespace: "kube-system",
		},
		Spec: coordinationv1.LeaseSpec{
			LeaseDurationSeconds: ptr.To[int32](900),
		},
	})
	// update lease failed for the second time
	count := 0
	kubeClient.PrependReactor(
		"update", "leases",
		func(_ k8stesting.Action) (handled bool, ret runtime.Object, err error) {
			count++
			if count == 2 {
				return true, nil, errors.New("update lease failed")
			}
			return false, nil, nil
		})
	az.KubeClient = kubeClient
	az.azureResourceLocker = NewAzureResourceLocker(
		az, "holder", "aks-managed-resource-locker", "kube-system", 900,
	)
	mockLBClient := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
	mockLBClient.EXPECT().List(gomock.Any(), gomock.Any()).
		Return(nil, &azcore.ResponseError{ErrorCode: "list lb failed"})

	err = az.EnsureLoadBalancerDeleted(context.Background(), testClusterName, &svc)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "update lease failed")
	assert.Contains(t, err.Error(), "list lb failed")
}

func TestServiceOwnsPublicIP(t *testing.T) {
	tests := []struct {
		desc                    string
		pip                     *armnetwork.PublicIPAddress
		clusterName             string
		serviceName             string
		serviceLBIP             string
		serviceLBName           string
		expectedOwns            bool
		expectedUserAssignedPIP bool
	}{
		{
			desc:         "false should be returned when pip is nil",
			clusterName:  "kubernetes",
			serviceName:  "nginx",
			expectedOwns: false,
		},
		{
			desc: "false should be returned when service name tag doesn't match",
			pip: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				Tags: map[string]*string{
					consts.ServiceTagKey: ptr.To("default/nginx"),
				},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPAddress: ptr.To("1.2.3.4"),
				},
			},
			serviceName:  "web",
			expectedOwns: false,
		},
		{
			desc: "true should be returned when service name tag matches and cluster name tag is not set",
			pip: &armnetwork.PublicIPAddress{
				Tags: map[string]*string{
					consts.ServiceTagKey: ptr.To("default/nginx"),
				},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPAddress: ptr.To("1.2.3.4"),
				},
			},
			clusterName:  "kubernetes",
			serviceName:  "nginx",
			expectedOwns: true,
		},
		{
			desc: "false should be returned when cluster name doesn't match",
			pip: &armnetwork.PublicIPAddress{
				Tags: map[string]*string{
					consts.ServiceTagKey:  ptr.To("default/nginx"),
					consts.ClusterNameKey: ptr.To("kubernetes"),
				},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPAddress: ptr.To("1.2.3.4"),
				},
			},
			clusterName:  "k8s",
			serviceName:  "nginx",
			expectedOwns: false,
		},
		{
			desc: "false should be returned when cluster name matches while service name doesn't match",
			pip: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				Tags: map[string]*string{
					consts.ServiceTagKey:  ptr.To("default/web"),
					consts.ClusterNameKey: ptr.To("kubernetes"),
				},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPAddress: ptr.To("1.2.3.4"),
				},
			},
			clusterName:  "kubernetes",
			serviceName:  "nginx",
			expectedOwns: false,
		},
		{
			desc: "true should be returned when both service name tag and cluster name match",
			pip: &armnetwork.PublicIPAddress{
				Tags: map[string]*string{
					consts.ServiceTagKey:  ptr.To("default/nginx"),
					consts.ClusterNameKey: ptr.To("kubernetes"),
				},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPAddress: ptr.To("1.2.3.4"),
				},
			},
			clusterName:  "kubernetes",
			serviceName:  "nginx",
			expectedOwns: true,
		},
		{
			desc: "false should be returned when the tag is empty and load balancer IP does not match",
			pip: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				Tags: map[string]*string{
					consts.ServiceTagKey:  ptr.To(""),
					consts.ClusterNameKey: ptr.To("kubernetes"),
				},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPAddress: ptr.To("1.2.3.4"),
				},
			},
			clusterName:             "kubernetes",
			serviceName:             "nginx",
			expectedOwns:            false,
			expectedUserAssignedPIP: true,
		},
		{
			desc: "true should be returned if there is a match among a multi-service tag",
			pip: &armnetwork.PublicIPAddress{
				Tags: map[string]*string{
					consts.ServiceTagKey:  ptr.To("default/nginx1,default/nginx2"),
					consts.ClusterNameKey: ptr.To("kubernetes"),
				},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPAddress: ptr.To("1.2.3.4"),
				},
			},
			clusterName:  "kubernetes",
			serviceName:  "nginx1",
			expectedOwns: true,
		},
		{
			desc: "false should be returned if there is not a match among a multi-service tag",
			pip: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				Tags: map[string]*string{
					consts.ServiceTagKey:  ptr.To("default/nginx1,default/nginx2"),
					consts.ClusterNameKey: ptr.To("kubernetes"),
				},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPAddress: ptr.To("1.2.3.4"),
				},
			},
			clusterName:  "kubernetes",
			serviceName:  "nginx3",
			expectedOwns: false,
		},
		{
			desc: "true should be returned if the load balancer IP is matched even if the svc name is not included in the tag",
			pip: &armnetwork.PublicIPAddress{
				Tags: map[string]*string{
					consts.ServiceTagKey:  ptr.To(""),
					consts.ClusterNameKey: ptr.To("kubernetes"),
				},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPAddress: ptr.To("1.2.3.4"),
				},
			},
			clusterName:             "kubernetes",
			serviceName:             "nginx3",
			serviceLBIP:             "1.2.3.4",
			expectedOwns:            true,
			expectedUserAssignedPIP: true,
		},
		{
			desc: "true should be returned if the load balancer IP is not matched but the svc name is included in the tag",
			pip: &armnetwork.PublicIPAddress{
				Tags: map[string]*string{
					consts.ServiceTagKey:  ptr.To("default/nginx1,default/nginx2"),
					consts.ClusterNameKey: ptr.To("kubernetes"),
				},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPAddress: ptr.To("1.2.3.4"),
				},
			},
			clusterName:  "kubernetes",
			serviceName:  "nginx1",
			serviceLBIP:  "1.1.1.1",
			expectedOwns: true,
		},
		{
			desc: "should be user-assigned pip if it has no tags",
			pip: &armnetwork.PublicIPAddress{
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPAddress: ptr.To("1.2.3.4"),
				},
			},
			serviceLBIP:             "1.2.3.4",
			expectedOwns:            true,
			expectedUserAssignedPIP: true,
		},
		{
			desc: "should be true if the pip name matches",
			pip: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPAddress: ptr.To("1.2.3.4"),
				},
			},
			serviceLBName:           "pip1",
			expectedOwns:            true,
			expectedUserAssignedPIP: true,
		},
		{
			desc: "should be true if the pip with tag matches the pip name",
			pip: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				Tags: map[string]*string{},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPAddress: ptr.To("1.2.3.4"),
				},
			},
			serviceLBName:           "pip1",
			expectedOwns:            true,
			expectedUserAssignedPIP: true,
		},
		{
			desc: "should be true if the pip with service tag matches the pip name",
			pip: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				Tags: map[string]*string{
					consts.ServiceTagKey: ptr.To("default/web"),
				},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPAddress: ptr.To("1.2.3.4"),
				},
			},
			serviceLBName: "pip1",
			expectedOwns:  true,
		},
		{
			desc: "should return true for failed PIPs with empty IP but matching service tags",
			pip: &armnetwork.PublicIPAddress{
				Name: ptr.To("failed-pip"),
				Tags: map[string]*string{
					consts.ServiceTagKey:  ptr.To("default/nginx"),
					consts.ClusterNameKey: ptr.To("kubernetes"),
				},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPAddress: ptr.To(""), // Empty IP address like failed PIPs
				},
			},
			clusterName:  "kubernetes",
			serviceName:  "nginx",
			expectedOwns: true, // Should be true for cleanup, but currently returns false
		},
		{
			desc: "should return false for failed PIPs with empty IP and non-matching service tags",
			pip: &armnetwork.PublicIPAddress{
				Name: ptr.To("failed-pip"),
				Tags: map[string]*string{
					consts.ServiceTagKey:  ptr.To("default/other-service"),
					consts.ClusterNameKey: ptr.To("kubernetes"),
				},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPAddress: ptr.To(""), // Empty IP address like failed PIPs
				},
			},
			clusterName:  "kubernetes",
			serviceName:  "nginx",
			expectedOwns: false,
		},
		{
			desc: "should return false for user-assigned PIPs with empty IP address and no service tags",
			pip: &armnetwork.PublicIPAddress{
				Name: ptr.To("user-pip"),
				Tags: map[string]*string{}, // No service tags, indicating user-created
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPAddress: ptr.To(""), // Empty IP address
				},
			},
			clusterName:             "kubernetes",
			serviceName:             "nginx",
			expectedOwns:            false, // Can't match without IP
			expectedUserAssignedPIP: true,  // Should still be identified as user-assigned
		},
		{
			desc: "should return true for system PIPs with nil Properties but matching service tags",
			pip: &armnetwork.PublicIPAddress{
				Name: ptr.To("system-pip"),
				Tags: map[string]*string{
					consts.ServiceTagKey:  ptr.To("default/nginx"),
					consts.ClusterNameKey: ptr.To("kubernetes"),
				},
				Properties: nil, // Nil properties like some failed PIPs
			},
			clusterName:  "kubernetes",
			serviceName:  "nginx",
			expectedOwns: true, // Should be owned based on tags
		},
	}

	for i, c := range tests {
		t.Run(c.desc, func(t *testing.T) {
			serviceFixture := fixture.NewFixture().Kubernetes().Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName(c.serviceName).
				WithIPFamilies(v1.IPv4Protocol)
			if c.serviceLBIP != "" {
				serviceFixture.WithLoadBalancerIP(v1.IPv4Protocol, c.serviceLBIP)
			}
			if c.serviceLBName != "" {
				serviceFixture.WithPIPName(v1.IPv4Protocol, c.serviceLBName)
			}
			service := serviceFixture.Build()
			owns, isUserAssignedPIP := serviceOwnsPublicIP(&service, c.pip, c.clusterName)
			assert.Equal(t, c.expectedOwns, owns, "TestCase[%d]: %s", i, c.desc)
			assert.Equal(t, c.expectedUserAssignedPIP, isUserAssignedPIP, "TestCase[%d]: %s", i, c.desc)
		})
	}
}

func TestGetPublicIPAddressResourceGroup(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	az := GetTestCloud(ctrl)

	for i, c := range []struct {
		desc        string
		annotations map[string]string
		expected    string
	}{
		{
			desc:     "no annotation",
			expected: "rg",
		},
		{
			desc:        "annotation with empty string resource group",
			annotations: map[string]string{consts.ServiceAnnotationLoadBalancerResourceGroup: ""},
			expected:    "rg",
		},
		{
			desc:        "annotation with non-empty resource group ",
			annotations: map[string]string{consts.ServiceAnnotationLoadBalancerResourceGroup: "rg2"},
			expected:    "rg2",
		},
		{
			desc:        "annotation with mixed-case resource group",
			annotations: map[string]string{consts.ServiceAnnotationLoadBalancerResourceGroup: "Frontend-RG"},
			expected:    "Frontend-RG",
		},
	} {
		t.Run(c.desc, func(t *testing.T) {
			s := &v1.Service{}
			s.Annotations = c.annotations
			realValue := az.getPublicIPAddressResourceGroup(s)
			assert.Equal(t, c.expected, realValue, "TestCase[%d]: %s", i, c.desc)
		})
	}
}

func TestLoadBalancerResourceNameValidation(t *testing.T) {
	annotationGroups := []struct {
		name        string
		annotations []string
	}{
		{
			name:        "load balancer resource group",
			annotations: []string{consts.ServiceAnnotationLoadBalancerResourceGroup},
		},
		{
			name:        "PLS resource group",
			annotations: []string{consts.ServiceAnnotationPLSResourceGroup},
		},
		{
			name:        "PLS name",
			annotations: []string{consts.ServiceAnnotationPLSName},
		},
		{
			name:        "internal subnet",
			annotations: []string{consts.ServiceAnnotationLoadBalancerInternalSubnet},
		},
		{
			name:        "PLS subnet",
			annotations: []string{consts.ServiceAnnotationPLSIpConfigurationSubnet},
		},
		{
			name: "all resource names",
			annotations: []string{
				consts.ServiceAnnotationLoadBalancerResourceGroup,
				consts.ServiceAnnotationPLSResourceGroup,
				consts.ServiceAnnotationPLSName,
				consts.ServiceAnnotationLoadBalancerInternalSubnet,
				consts.ServiceAnnotationPLSIpConfigurationSubnet,
			},
		},
	}
	tests := []struct {
		desc       string
		value      string
		staleValue string
		valid      bool
	}{
		{desc: "valid name reaches Azure lookup", value: "valid-name", staleValue: "name/child", valid: true},
		{desc: "invalid name is rejected before Azure lookup", value: "name/child", staleValue: "valid-name"},
	}
	for _, group := range annotationGroups {
		t.Run(group.name, func(t *testing.T) {
			for _, test := range tests {
				t.Run(test.desc, func(t *testing.T) {
					for _, operation := range []string{"EnsureLoadBalancer", "UpdateLoadBalancer"} {
						t.Run(operation, func(t *testing.T) {
							ctrl := gomock.NewController(t)
							az := GetTestCloud(ctrl)
							annotations := map[string]string{}
							for _, annotation := range group.annotations {
								annotations[annotation] = test.value
								if annotation == consts.ServiceAnnotationPLSResourceGroup || annotation == consts.ServiceAnnotationPLSName || annotation == consts.ServiceAnnotationPLSIpConfigurationSubnet {
									annotations[consts.ServiceAnnotationPLSCreation] = "true"
								}
								if annotation == consts.ServiceAnnotationLoadBalancerInternalSubnet {
									annotations[consts.ServiceAnnotationLoadBalancerInternal] = "true"
								}
							}
							service := fixture.NewFixture().Kubernetes().Service().
								WithNamespace(metav1.NamespaceDefault).
								WithName("test").
								WithAnnotations(annotations).
								Build()
							lookupErr := errors.New("Azure lookup error")
							if test.valid {
								// Stop at the first Azure lookup to prove valid names pass validation
								// without mocking the rest of reconciliation.
								mockLBClient := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
								mockLBClient.EXPECT().List(gomock.Any(), az.getLoadBalancerResourceGroup()).Return(nil, lookupErr)
							}

							ctx, cancel := context.WithCancel(context.Background())
							defer cancel()
							var err error
							switch operation {
							case "EnsureLoadBalancer":
								_, err = az.EnsureLoadBalancer(ctx, testClusterName, &service, nil)
							case "UpdateLoadBalancer":
								informerFactory := informers.NewSharedInformerFactory(fake.NewSimpleClientset(&service), 0)
								az.serviceLister = informerFactory.Core().V1().Services().Lister()
								informerFactory.Start(ctx.Done())
								informerFactory.WaitForCacheSync(ctx.Done())
								staleService := service.DeepCopy()
								for _, annotation := range group.annotations {
									staleService.Annotations[annotation] = test.staleValue
								}
								err = az.UpdateLoadBalancer(ctx, testClusterName, staleService, nil)
							}
							if test.valid {
								assert.ErrorIs(t, err, lookupErr)
							} else {
								for _, annotation := range group.annotations {
									assert.ErrorContains(t, err, fmt.Sprintf("%q", annotation))
								}
							}
						})
					}
				})
			}
		})
	}
}

func TestShouldReleaseExistingOwnedPublicIP(t *testing.T) {
	existingPipWithTag := armnetwork.PublicIPAddress{
		ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testPIP"),
		Name: ptr.To("testPIP"),
		Properties: &armnetwork.PublicIPAddressPropertiesFormat{
			PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv4),
			PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
			IPTags: []*armnetwork.IPTag{
				{
					IPTagType: ptr.To("tag1"),
					Tag:       ptr.To("tag1value"),
				},
			},
		},
	}
	existingPipWithTagIPv6Suffix := existingPipWithTag
	existingPipWithTagIPv6Suffix.Name = to.Ptr("testPIP-IPv6")

	existingPipWithNoPublicIPAddressFormatProperties := armnetwork.PublicIPAddress{
		ID:         ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testPIP"),
		Name:       ptr.To("testPIP"),
		Tags:       map[string]*string{consts.ServiceTagKey: ptr.To("default/test2")},
		Properties: nil,
	}

	tests := []struct {
		desc                  string
		desiredPipName        string
		existingPip           armnetwork.PublicIPAddress
		lbShouldExist         bool
		lbIsInternal          bool
		isUserAssignedPIP     bool
		serviceReferences     []string
		ipTagRequest          serviceIPTagRequest
		enableIPTagMutation   bool
		expectedShouldRelease bool
	}{
		{
			desc:                  "Everything matches, no release",
			existingPip:           existingPipWithTag,
			lbShouldExist:         true,
			lbIsInternal:          false,
			desiredPipName:        *existingPipWithTag.Name,
			expectedShouldRelease: false,
		},
		{
			desc:                  "nil tags (none-specified by annotation, some are present on object), no release",
			existingPip:           existingPipWithTag,
			lbShouldExist:         true,
			lbIsInternal:          false,
			desiredPipName:        *existingPipWithTag.Name,
			expectedShouldRelease: false,
		},
		{
			desc:                  "existing public ip with no format properties should not be released for IP tag changes",
			existingPip:           existingPipWithNoPublicIPAddressFormatProperties,
			lbShouldExist:         true,
			lbIsInternal:          false,
			desiredPipName:        *existingPipWithTag.Name,
			expectedShouldRelease: false,
		},
		{
			desc:                  "LB no longer desired, expect release",
			existingPip:           existingPipWithTag,
			lbShouldExist:         false,
			lbIsInternal:          false,
			desiredPipName:        *existingPipWithTag.Name,
			expectedShouldRelease: true,
		},
		{
			desc:                  "LB now internal, expect release",
			existingPip:           existingPipWithTag,
			lbShouldExist:         true,
			lbIsInternal:          true,
			desiredPipName:        *existingPipWithTag.Name,
			expectedShouldRelease: true,
		},
		{
			desc:                  "Alternate desired name, expect release",
			existingPip:           existingPipWithTag,
			lbShouldExist:         true,
			lbIsInternal:          false,
			desiredPipName:        "otherName",
			expectedShouldRelease: true,
		},
		{
			desc:           "IP tag mismatch with mutation enabled should NOT trigger release",
			existingPip:    existingPipWithTag,
			lbShouldExist:  true,
			lbIsInternal:   false,
			desiredPipName: *existingPipWithTag.Name,
			ipTagRequest: serviceIPTagRequest{
				IPTagsRequestedByAnnotation: true,
				IPTags: []*armnetwork.IPTag{
					{IPTagType: ptr.To("tag2"), Tag: ptr.To("tag2value")},
				},
			},
			enableIPTagMutation:   true,
			expectedShouldRelease: false,
		},
		{
			desc:           "IP tag mismatch with mutation disabled should trigger release",
			existingPip:    existingPipWithTag,
			lbShouldExist:  true,
			lbIsInternal:   false,
			desiredPipName: *existingPipWithTag.Name,
			ipTagRequest: serviceIPTagRequest{
				IPTagsRequestedByAnnotation: true,
				IPTags: []*armnetwork.IPTag{
					{IPTagType: ptr.To("tag2"), Tag: ptr.To("tag2value")},
				},
			},
			enableIPTagMutation:   false,
			expectedShouldRelease: true,
		},
		{
			// This test is for IPv6 PIP created with CCM v1.27.1 and CCM gets upgraded.
			// Such PIP should be recreated.
			desc:                  "matching except PIP name (with IPv6 suffix), expect release",
			existingPip:           existingPipWithTagIPv6Suffix,
			lbShouldExist:         true,
			lbIsInternal:          false,
			desiredPipName:        *existingPipWithTag.Name,
			expectedShouldRelease: true,
		},
		{
			desc:                  "should delete orphaned managed public IP",
			existingPip:           existingPipWithTag,
			lbShouldExist:         false,
			lbIsInternal:          false,
			desiredPipName:        *existingPipWithTag.Name,
			serviceReferences:     []string{},
			expectedShouldRelease: true,
		},
		{
			desc:              "should not delete managed public IP which has references",
			existingPip:       existingPipWithTag,
			lbShouldExist:     false,
			lbIsInternal:      false,
			desiredPipName:    *existingPipWithTag.Name,
			serviceReferences: []string{"svc1"},
		},
		{
			desc:              "should not delete orphaned unmanaged public IP",
			existingPip:       existingPipWithTag,
			lbShouldExist:     false,
			lbIsInternal:      false,
			desiredPipName:    *existingPipWithTag.Name,
			serviceReferences: []string{},
			isUserAssignedPIP: true,
		},
		{
			desc:              "shared PIP with multiple refs + IP tag mismatch + mutation disabled should NOT release",
			existingPip:       existingPipWithTag,
			lbShouldExist:     true,
			lbIsInternal:      false,
			desiredPipName:    *existingPipWithTag.Name,
			serviceReferences: []string{"svc1", "svc2"},
			ipTagRequest: serviceIPTagRequest{
				IPTagsRequestedByAnnotation: true,
				IPTags: []*armnetwork.IPTag{
					{IPTagType: ptr.To("tag2"), Tag: ptr.To("tag2value")},
				},
			},
			enableIPTagMutation:   false,
			expectedShouldRelease: false,
		},
	}

	for _, c := range tests {
		t.Run(c.desc, func(t *testing.T) {
			existingPip := c.existingPip
			actualShouldRelease := shouldReleaseExistingOwnedPublicIP(&existingPip, c.serviceReferences, c.lbShouldExist, c.lbIsInternal, c.isUserAssignedPIP, c.desiredPipName, c.ipTagRequest, c.enableIPTagMutation)
			assert.Equal(t, c.expectedShouldRelease, actualShouldRelease)
		})
	}
}

func TestGetIPTagMap(t *testing.T) {
	tests := []struct {
		desc     string
		input    string
		expected map[string]string
	}{
		{
			desc:     "empty map should be returned when service has blank annotations",
			input:    "",
			expected: map[string]string{},
		},
		{
			desc:  "a single tag should be returned when service has set one tag pair in the annotation",
			input: "tag1=tagvalue1",
			expected: map[string]string{
				"tag1": "tagvalue1",
			},
		},
		{
			desc:  "a single tag should be returned when service has set one tag pair in the annotation (and spaces are trimmed)",
			input: " tag1 = tagvalue1 ",
			expected: map[string]string{
				"tag1": "tagvalue1",
			},
		},
		{
			desc:  "a single tag should be returned when service has set two tag pairs in the annotation with the same key (last write wins - according to appearance order in the string)",
			input: "tag1=tagvalue1,tag1=tagvalue1new",
			expected: map[string]string{
				"tag1": "tagvalue1new",
			},
		},
		{
			desc:  "two tags should be returned when service has set two tag pairs in the annotation",
			input: "tag1=tagvalue1,tag2=tagvalue2",
			expected: map[string]string{
				"tag1": "tagvalue1",
				"tag2": "tagvalue2",
			},
		},
		{
			desc:  "two tags should be returned when service has set two tag pairs (and one malformation) in the annotation",
			input: "tag1=tagvalue1,tag2=tagvalue2,tag3malformed",
			expected: map[string]string{
				"tag1": "tagvalue1",
				"tag2": "tagvalue2",
			},
		},
		{
			// We may later decide not to support blank values.  The Azure contract is not entirely clear here.
			desc:  "two tags should be returned when service has set two tag pairs (and one has a blank value) in the annotation",
			input: "tag1=tagvalue1,tag2=",
			expected: map[string]string{
				"tag1": "tagvalue1",
				"tag2": "",
			},
		},
		{
			// We may later decide not to support blank keys.  The Azure contract is not entirely clear here.
			desc:  "two tags should be returned when service has set two tag pairs (and one has a blank key) in the annotation",
			input: "tag1=tagvalue1,=tag2value",
			expected: map[string]string{
				"tag1": "tagvalue1",
				"":     "tag2value",
			},
		},
	}

	for i, c := range tests {
		actual := getIPTagMap(c.input)
		assert.Equal(t, c.expected, actual, "TestCase[%d]: %s", i, c.desc)
	}
}

func TestConvertIPTagMapToSlice(t *testing.T) {
	tests := []struct {
		desc     string
		input    map[string]string
		expected []*armnetwork.IPTag
	}{
		{
			desc:     "nil slice should be returned when the map is nil",
			input:    nil,
			expected: nil,
		},
		{
			desc:     "empty slice should be returned when the map is empty",
			input:    map[string]string{},
			expected: []*armnetwork.IPTag{},
		},
		{
			desc: "one tag should be returned when the map has one tag",
			input: map[string]string{
				"tag1": "tag1value",
			},
			expected: []*armnetwork.IPTag{
				{
					IPTagType: ptr.To("tag1"),
					Tag:       ptr.To("tag1value"),
				},
			},
		},
		{
			desc: "two tags should be returned when the map has two tags",
			input: map[string]string{
				"tag1": "tag1value",
				"tag2": "tag2value",
			},
			expected: []*armnetwork.IPTag{
				{
					IPTagType: ptr.To("tag1"),
					Tag:       ptr.To("tag1value"),
				},
				{
					IPTagType: ptr.To("tag2"),
					Tag:       ptr.To("tag2value"),
				},
			},
		},
	}

	for i, c := range tests {
		actual := convertIPTagMapToSlice(c.input)

		// Sort output to provide stability of return from map for test comparison
		// The order doesn't matter at runtime.
		if actual != nil {
			sort.Slice(actual, func(i, j int) bool {
				ipTagSlice := actual
				return ptr.Deref(ipTagSlice[i].IPTagType, "") < ptr.Deref(ipTagSlice[j].IPTagType, "")
			})
		}
		if c.expected != nil {
			sort.Slice(c.expected, func(i, j int) bool {
				ipTagSlice := c.expected
				return ptr.Deref(ipTagSlice[i].IPTagType, "") < ptr.Deref(ipTagSlice[j].IPTagType, "")
			})
		}

		assert.Equal(t, c.expected, actual, "TestCase[%d]: %s", i, c.desc)
	}
}

func TestGetserviceIPTagRequestForPublicIP(t *testing.T) {
	tests := []struct {
		desc     string
		input    *v1.Service
		expected serviceIPTagRequest
	}{
		{
			desc:  "Annotation should be false when service is absent",
			input: nil,
			expected: serviceIPTagRequest{
				IPTagsRequestedByAnnotation: false,
				IPTags:                      nil,
			},
		},
		{
			desc: "Annotation should be false when service is present, without annotation",
			input: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{},
				},
			},
			expected: serviceIPTagRequest{
				IPTagsRequestedByAnnotation: false,
				IPTags:                      nil,
			},
		},
		{
			desc: "Annotation should be true, tags slice empty, when annotation blank",
			input: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						consts.ServiceAnnotationIPTagsForPublicIP: "",
					},
				},
			},
			expected: serviceIPTagRequest{
				IPTagsRequestedByAnnotation: true,
				IPTags:                      []*armnetwork.IPTag{},
			},
		},
		{
			desc: "two tags should be returned when service has set two tag pairs (and one malformation) in the annotation",
			input: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						consts.ServiceAnnotationIPTagsForPublicIP: "tag1=tag1value,tag2=tag2value,tag3malformed",
					},
				},
			},
			expected: serviceIPTagRequest{
				IPTagsRequestedByAnnotation: true,
				IPTags: []*armnetwork.IPTag{
					{
						IPTagType: ptr.To("tag1"),
						Tag:       ptr.To("tag1value"),
					},
					{
						IPTagType: ptr.To("tag2"),
						Tag:       ptr.To("tag2value"),
					},
				},
			},
		},
	}
	for i, c := range tests {
		actual := getServiceIPTagRequestForPublicIP(c.input)

		// Sort output to provide stability of return from map for test comparison
		// The order doesn't matter at runtime.
		if actual.IPTags != nil {
			sort.Slice(actual.IPTags, func(i, j int) bool {
				ipTagSlice := actual.IPTags
				return ptr.Deref(ipTagSlice[i].IPTagType, "") < ptr.Deref(ipTagSlice[j].IPTagType, "")
			})
		}
		if c.expected.IPTags != nil {
			sort.Slice(c.expected.IPTags, func(i, j int) bool {
				ipTagSlice := c.expected.IPTags
				return ptr.Deref(ipTagSlice[i].IPTagType, "") < ptr.Deref(ipTagSlice[j].IPTagType, "")
			})
		}

		assert.Equal(t, actual, c.expected, "TestCase[%d]: %s", i, c.desc)
	}
}

func TestAreIpTagsEquivalent(t *testing.T) {
	tests := []struct {
		desc     string
		input1   []*armnetwork.IPTag
		input2   []*armnetwork.IPTag
		expected bool
	}{
		{
			desc:     "nils should be considered equal",
			input1:   nil,
			input2:   nil,
			expected: true,
		},
		{
			desc:     "nils should be considered to empty arrays (case 1)",
			input1:   nil,
			input2:   []*armnetwork.IPTag{},
			expected: true,
		},
		{
			desc:     "nils should be considered to empty arrays (case 1)",
			input1:   []*armnetwork.IPTag{},
			input2:   nil,
			expected: true,
		},
		{
			desc: "nil should not be considered equal to anything (case 1)",
			input1: []*armnetwork.IPTag{
				{
					IPTagType: ptr.To("tag1"),
					Tag:       ptr.To("tag1value"),
				},
				{
					IPTagType: ptr.To("tag2"),
					Tag:       ptr.To("tag2value"),
				},
			},
			input2:   nil,
			expected: false,
		},
		{
			desc: "nil should not be considered equal to anything (case 2)",
			input2: []*armnetwork.IPTag{
				{
					IPTagType: ptr.To("tag1"),
					Tag:       ptr.To("tag1value"),
				},
				{
					IPTagType: ptr.To("tag2"),
					Tag:       ptr.To("tag2value"),
				},
			},
			input1:   nil,
			expected: false,
		},
		{
			desc: "exactly equal should be treated as equal",
			input1: []*armnetwork.IPTag{
				{
					IPTagType: ptr.To("tag1"),
					Tag:       ptr.To("tag1value"),
				},
				{
					IPTagType: ptr.To("tag2"),
					Tag:       ptr.To("tag2value"),
				},
			},
			input2: []*armnetwork.IPTag{
				{
					IPTagType: ptr.To("tag1"),
					Tag:       ptr.To("tag1value"),
				},
				{
					IPTagType: ptr.To("tag2"),
					Tag:       ptr.To("tag2value"),
				},
			},
			expected: true,
		},
		{
			desc: "equal but out of order should be treated as equal",
			input1: []*armnetwork.IPTag{
				{
					IPTagType: ptr.To("tag1"),
					Tag:       ptr.To("tag1value"),
				},
				{
					IPTagType: ptr.To("tag2"),
					Tag:       ptr.To("tag2value"),
				},
			},
			input2: []*armnetwork.IPTag{
				{
					IPTagType: ptr.To("tag2"),
					Tag:       ptr.To("tag2value"),
				},
				{
					IPTagType: ptr.To("tag1"),
					Tag:       ptr.To("tag1value"),
				},
			},
			expected: true,
		},
		{
			desc: "cross-ordered tags should be treated as equal after lexicographic sort",
			input1: []*armnetwork.IPTag{
				{
					IPTagType: ptr.To("B"),
					Tag:       ptr.To("A"),
				},
				{
					IPTagType: ptr.To("A"),
					Tag:       ptr.To("B"),
				},
			},
			input2: []*armnetwork.IPTag{
				{
					IPTagType: ptr.To("A"),
					Tag:       ptr.To("B"),
				},
				{
					IPTagType: ptr.To("B"),
					Tag:       ptr.To("A"),
				},
			},
			expected: true,
		},
	}
	for i, c := range tests {
		actual := areIPTagsEquivalent(c.input1, c.input2)
		assert.Equal(t, actual, c.expected, "TestCase[%d]: %s", i, c.desc)
	}
}

func TestGetServiceLoadBalancerMultiSLB(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	k8sFx := fixture.NewFixture().Kubernetes()

	for _, tc := range []struct {
		description      string
		existingLBs      []*armnetwork.LoadBalancer
		refreshedLBs     []*armnetwork.LoadBalancer
		existingPIPs     []*armnetwork.PublicIPAddress
		service          v1.Service
		multiSLBConfigs  []config.MultipleStandardLoadBalancerConfiguration
		expectedLB       *armnetwork.LoadBalancer
		expectedLBs      []*armnetwork.LoadBalancer
		expectedError    error
		expectedDeleteLB string
		expectedDeleteBP struct{ LBName, PoolName string }
	}{
		{
			description:      "should return the existing lb if the service is moved to the lb",
			expectedDeleteLB: "lb1-internal",
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("atest1"),
								ID:   ptr.To("atest1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("1.2.3.4"),
								},
							},
						},
					},
				},
				{
					Name: ptr.To("lb2-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{},
					},
				},
			},
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test1").
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts([]v1.ServicePort{}...).
				WithInternalEnabled().
				WithAnnotation(consts.ServiceAnnotationLoadBalancerConfigurations, "lb2").
				Build(),
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/test1"),
					},
				},
				{
					Name: "lb2",
				},
			},
			expectedLB: &armnetwork.LoadBalancer{
				Name: ptr.To("lb2-internal"),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{},
				},
			},
			expectedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb2-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{},
					},
				},
			},
		},
		{
			description:      "remove backend pool when a local service changes its load balancer",
			expectedDeleteBP: struct{ LBName, PoolName string }{"lb1", "default-test1"},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("atest1"),
								ID:   ptr.To("atest1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip")},
								},
							},
							{
								Name: ptr.To("atest2"),
							},
						},
						BackendAddressPools: []*armnetwork.BackendAddressPool{
							{
								Name: ptr.To("kubernetes"),
							},
							{
								Name: ptr.To("default-test1"),
							},
						},
					},
				},
			},
			refreshedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("atest1"),
								ID:   ptr.To("atest1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip")},
								},
							},
							{
								Name: ptr.To("atest2"),
							},
						},
						BackendAddressPools: []*armnetwork.BackendAddressPool{
							{
								Name: ptr.To("kubernetes"),
							},
						},
					},
				},
			},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress: ptr.To("1.2.3.4"),
					},
				},
			},
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test1").
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithExternalTrafficPolicy(v1.ServiceExternalTrafficPolicyLocal).
				WithAnnotation(consts.ServiceAnnotationLoadBalancerConfigurations, "lb2").
				Build(),
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/test1"),
					},
				},
				{
					Name: "lb2",
				},
			},
			expectedLB: &armnetwork.LoadBalancer{
				Name:     ptr.To("lb2"),
				Location: ptr.To("westus"),
				SKU: &armnetwork.LoadBalancerSKU{
					Name: to.Ptr(armnetwork.LoadBalancerSKUNameStandard),
				},
				Properties: &armnetwork.LoadBalancerPropertiesFormat{},
			},
			expectedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("atest1"),
								ID:   ptr.To("atest1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip")},
								},
							},
							{
								Name: ptr.To("atest2"),
							},
						},
						BackendAddressPools: []*armnetwork.BackendAddressPool{
							{
								Name: ptr.To("kubernetes"),
							},
						},
					},
				},
			},
		},
		{
			description:      "remove backend pool when a local secondary service changes its load balancer",
			expectedDeleteBP: struct{ LBName, PoolName string }{"lb1", "default-test1"},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aprimary-svc"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary-svc"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip-primary")},
								},
							},
							{
								Name: ptr.To("atest2"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/atest2"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip-test2")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("atest1-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary-svc"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("atest1-TCP-80"), Properties: &armnetwork.ProbePropertiesFormat{Port: ptr.To(int32(80))}},
						},
						BackendAddressPools: []*armnetwork.BackendAddressPool{
							{Name: ptr.To("kubernetes")},
							{Name: ptr.To("default-test1")},
						},
					},
				},
				{
					Name: ptr.To("lb2"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("asvcother"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb2/frontendIPConfigurations/asvcother"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip-other")},
								},
							},
						},
					},
				},
			},
			refreshedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("atest2"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/atest2"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip-test2")},
								},
							},
						},
						BackendAddressPools: []*armnetwork.BackendAddressPool{
							{Name: ptr.To("kubernetes")},
						},
					},
				},
				{
					Name: ptr.To("lb2"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("asvcother"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb2/frontendIPConfigurations/asvcother"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip-other")},
								},
							},
						},
					},
				},
			},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip-primary"),
					ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip-primary"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress:              ptr.To("1.2.3.4"),
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
						IPConfiguration: &armnetwork.IPConfiguration{
							ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary-svc"),
						},
					},
				},
				{
					Name: ptr.To("pip-other"),
					ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip-other"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress:              ptr.To("5.6.7.8"),
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
						IPConfiguration: &armnetwork.IPConfiguration{
							ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb2/frontendIPConfigurations/asvcother"),
						},
					},
				},
			},
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test1").
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithExternalTrafficPolicy(v1.ServiceExternalTrafficPolicyLocal).
				WithLoadBalancerIP(v1.IPv4Protocol, "5.6.7.8").
				Build(),
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/test1"),
					},
				},
				{Name: "lb2"},
			},
			expectedLB: &armnetwork.LoadBalancer{
				Name: ptr.To("lb2"),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
						{
							Name: ptr.To("asvcother"),
							ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb2/frontendIPConfigurations/asvcother"),
							Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
								PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip-other")},
							},
						},
					},
				},
			},
			expectedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("atest2"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/atest2"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip-test2")},
								},
							},
						},
						BackendAddressPools: []*armnetwork.BackendAddressPool{
							{Name: ptr.To("kubernetes")},
						},
					},
				},
				{
					Name: ptr.To("lb2"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("asvcother"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb2/frontendIPConfigurations/asvcother"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip-other")},
								},
							},
						},
					},
				},
			},
		},
		{
			description:      "remove backend pool when a local service switches to opposite-type load balancer",
			expectedDeleteBP: struct{ LBName, PoolName string }{"lb1", "default-test1"},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip-primary")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("aprimary-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
									},
								},
							},
							{
								Name: ptr.To("atest1-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("aprimary-TCP-80")},
							{Name: ptr.To("atest1-TCP-81")},
						},
						BackendAddressPools: []*armnetwork.BackendAddressPool{
							{Name: ptr.To("kubernetes")},
							{Name: ptr.To("default-test1")},
						},
					},
				},
			},
			refreshedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip-primary")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("aprimary-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("aprimary-TCP-80")},
						},
						BackendAddressPools: []*armnetwork.BackendAddressPool{
							{Name: ptr.To("kubernetes")},
						},
					},
				},
			},
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test1").
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(81)).
				WithExternalTrafficPolicy(v1.ServiceExternalTrafficPolicyLocal).
				WithInternalEnabled().
				Build(),
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/test1"),
					},
				},
			},
			expectedLB: &armnetwork.LoadBalancer{
				Name:     ptr.To("lb1-internal"),
				Location: ptr.To("westus"),
				SKU: &armnetwork.LoadBalancerSKU{
					Name: to.Ptr(armnetwork.LoadBalancerSKUNameStandard),
				},
				Properties: &armnetwork.LoadBalancerPropertiesFormat{},
			},
			expectedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip-primary")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("aprimary-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("aprimary-TCP-80")},
						},
						BackendAddressPools: []*armnetwork.BackendAddressPool{
							{Name: ptr.To("kubernetes")},
						},
					},
				},
			},
		},
		{
			description: "external: block migration when primary svc shares IP with secondary",
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip1")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("aprimary-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
									},
								},
							},
							{
								Name: ptr.To("asecondary-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
									},
								},
							},
						},
					},
				},
			},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip1"),
					ID:   ptr.To("pip1"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress: ptr.To("1.2.3.4"),
					},
				},
			},
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("primary").
				WithUID("primary").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.ServiceAnnotationLoadBalancerConfigurations, "lb2").
				Build(),
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/primary"),
					},
				},
				{Name: "lb2"},
			},
			expectedError: fmt.Errorf(
				"service %q cannot migrate from load balancer %q to %q because frontend IP %q is also referenced by other resources; "+
					"remove the %s annotation to stay on load balancer %q",
				"primary", "lb1", "lb2", "aprimary",
				consts.ServiceAnnotationLoadBalancerConfigurations, "lb1"),
		},
		{
			description: "internal: block migration when primary svc shares IP with secondary",
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/aprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.1"),
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("aprimary-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/aprimary"),
									},
								},
							},
							{
								Name: ptr.To("asecondary-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/aprimary"),
									},
								},
							},
						},
					},
				},
			},
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("primary").
				WithUID("primary").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithInternalEnabled().
				WithAnnotation(consts.ServiceAnnotationLoadBalancerConfigurations, "lb2").
				Build(),
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/primary"),
					},
				},
				{Name: "lb2"},
			},
			expectedError: fmt.Errorf(
				"service %q cannot migrate from load balancer %q to %q because frontend IP %q is also referenced by other resources; "+
					"remove the %s annotation to stay on load balancer %q",
				"primary", "lb1-internal", "lb2-internal", "aprimary",
				consts.ServiceAnnotationLoadBalancerConfigurations, "lb1-internal"),
		},
		{
			description: "external: allow migration when svc has its own frontend",
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("asvc1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/asvc1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip1")},
								},
							},
							{
								Name: ptr.To("asvc2"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/asvc2"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip2")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("asvc1-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/asvc1"),
									},
								},
							},
							{
								Name: ptr.To("asvc2-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/asvc2"),
									},
								},
							},
						},
					},
				},
			},
			refreshedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("asvc2"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/asvc2"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip2")},
								},
							},
						},
					},
				},
			},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip1"),
					ID:   ptr.To("pip1"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress: ptr.To("1.2.3.4"),
					},
				},
			},
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("svc1").
				WithUID("svc1").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.ServiceAnnotationLoadBalancerConfigurations, "lb2").
				Build(),
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/svc1"),
					},
				},
				{Name: "lb2"},
			},
			expectedLB: &armnetwork.LoadBalancer{
				Name:     ptr.To("lb2"),
				Location: ptr.To("westus"),
				SKU: &armnetwork.LoadBalancerSKU{
					Name: to.Ptr(armnetwork.LoadBalancerSKUNameStandard),
				},
				Properties: &armnetwork.LoadBalancerPropertiesFormat{},
			},
			expectedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("asvc2"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/asvc2"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip2")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("asvc2-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/asvc2"),
									},
								},
							},
						},
					},
				},
			},
		},
		{
			description: "internal: allow migration when svc has its own frontend",
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("asvc1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/asvc1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.1"),
								},
							},
							{
								Name: ptr.To("asvc2"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/asvc2"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.2"),
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("asvc1-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/asvc1"),
									},
								},
							},
							{
								Name: ptr.To("asvc2-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/asvc2"),
									},
								},
							},
						},
					},
				},
			},
			refreshedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("asvc2"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/asvc2"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.2"),
								},
							},
						},
					},
				},
			},
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("svc1").
				WithUID("svc1").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithInternalEnabled().
				WithAnnotation(consts.ServiceAnnotationLoadBalancerConfigurations, "lb2").
				Build(),
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/svc1"),
					},
				},
				{Name: "lb2"},
			},
			expectedLB: &armnetwork.LoadBalancer{
				Name:     ptr.To("lb2-internal"),
				Location: ptr.To("westus"),
				SKU: &armnetwork.LoadBalancerSKU{
					Name: to.Ptr(armnetwork.LoadBalancerSKUNameStandard),
				},
				Properties: &armnetwork.LoadBalancerPropertiesFormat{},
			},
			expectedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("asvc2"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/asvc2"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.2"),
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("asvc2-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/asvc2"),
									},
								},
							},
						},
					},
				},
			},
		},
		{
			description: "external: block shared IP svc migration, same LB has independent svc",
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("asharedprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/asharedprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip-shared")},
								},
							},
							{
								Name: ptr.To("aindependent"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aindependent"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip-independent")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("asharedprimary-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/asharedprimary"),
									},
								},
							},
							{
								Name: ptr.To("asharedsecondary-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/asharedprimary"),
									},
								},
							},
							{
								Name: ptr.To("aindependent-TCP-82"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aindependent"),
									},
								},
							},
						},
					},
				},
			},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip-shared"),
					ID:   ptr.To("pip-shared"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress: ptr.To("1.2.3.4"),
					},
				},
			},
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("sharedprimary").
				WithUID("sharedprimary").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.ServiceAnnotationLoadBalancerConfigurations, "lb2").
				Build(),
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/sharedprimary"),
					},
				},
				{Name: "lb2"},
			},
			expectedError: fmt.Errorf(
				"service %q cannot migrate from load balancer %q to %q because frontend IP %q is also referenced by other resources; "+
					"remove the %s annotation to stay on load balancer %q",
				"sharedprimary", "lb1", "lb2", "asharedprimary",
				consts.ServiceAnnotationLoadBalancerConfigurations, "lb1"),
		},
		{
			description: "external: allow independent svc migration, same LB has shared IP services",
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("asharedprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/asharedprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip-shared")},
								},
							},
							{
								Name: ptr.To("aindependent"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aindependent"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip-independent")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("asharedprimary-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/asharedprimary"),
									},
								},
							},
							{
								Name: ptr.To("asharedsecondary-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/asharedprimary"),
									},
								},
							},
							{
								Name: ptr.To("aindependent-TCP-82"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aindependent"),
									},
								},
							},
						},
					},
				},
			},
			refreshedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("asharedprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/asharedprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip-shared")},
								},
							},
						},
					},
				},
			},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip-independent"),
					ID:   ptr.To("pip-independent"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress: ptr.To("5.6.7.8"),
					},
				},
			},
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("independent").
				WithUID("independent").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(82)).
				WithAnnotation(consts.ServiceAnnotationLoadBalancerConfigurations, "lb2").
				Build(),
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/independent"),
					},
				},
				{Name: "lb2"},
			},
			expectedLB: &armnetwork.LoadBalancer{
				Name:     ptr.To("lb2"),
				Location: ptr.To("westus"),
				SKU: &armnetwork.LoadBalancerSKU{
					Name: to.Ptr(armnetwork.LoadBalancerSKUNameStandard),
				},
				Properties: &armnetwork.LoadBalancerPropertiesFormat{},
			},
			expectedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("asharedprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/asharedprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip-shared")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("asharedprimary-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/asharedprimary"),
									},
								},
							},
							{
								Name: ptr.To("asharedsecondary-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/asharedprimary"),
									},
								},
							},
						},
					},
				},
			},
		},
		{
			description: "internal: block shared IP svc migration, same LB has independent svc",
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("asharedprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/asharedprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.1"),
								},
							},
							{
								Name: ptr.To("aindependent"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/aindependent"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.2"),
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("asharedprimary-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/asharedprimary"),
									},
								},
							},
							{
								Name: ptr.To("asharedsecondary-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/asharedprimary"),
									},
								},
							},
							{
								Name: ptr.To("aindependent-TCP-82"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/aindependent"),
									},
								},
							},
						},
					},
				},
			},
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("sharedprimary").
				WithUID("sharedprimary").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithInternalEnabled().
				WithAnnotation(consts.ServiceAnnotationLoadBalancerConfigurations, "lb2").
				Build(),
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/sharedprimary"),
					},
				},
				{Name: "lb2"},
			},
			expectedError: fmt.Errorf(
				"service %q cannot migrate from load balancer %q to %q because frontend IP %q is also referenced by other resources; "+
					"remove the %s annotation to stay on load balancer %q",
				"sharedprimary", "lb1-internal", "lb2-internal", "asharedprimary",
				consts.ServiceAnnotationLoadBalancerConfigurations, "lb1-internal"),
		},
		{
			description: "internal: allow independent svc migration, same LB has shared IP services",
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("asharedprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/asharedprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.1"),
								},
							},
							{
								Name: ptr.To("aindependent"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/aindependent"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.2"),
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("asharedprimary-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/asharedprimary"),
									},
								},
							},
							{
								Name: ptr.To("asharedsecondary-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/asharedprimary"),
									},
								},
							},
							{
								Name: ptr.To("aindependent-TCP-82"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/aindependent"),
									},
								},
							},
						},
					},
				},
			},
			refreshedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("asharedprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/asharedprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.1"),
								},
							},
						},
					},
				},
			},
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("independent").
				WithUID("independent").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(82)).
				WithInternalEnabled().
				WithAnnotation(consts.ServiceAnnotationLoadBalancerConfigurations, "lb2").
				Build(),
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/independent"),
					},
				},
				{Name: "lb2"},
			},
			expectedLB: &armnetwork.LoadBalancer{
				Name:     ptr.To("lb2-internal"),
				Location: ptr.To("westus"),
				SKU: &armnetwork.LoadBalancerSKU{
					Name: to.Ptr(armnetwork.LoadBalancerSKUNameStandard),
				},
				Properties: &armnetwork.LoadBalancerPropertiesFormat{},
			},
			expectedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("asharedprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/asharedprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.1"),
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("asharedprimary-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/asharedprimary"),
									},
								},
							},
							{
								Name: ptr.To("asharedsecondary-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/asharedprimary"),
									},
								},
							},
						},
					},
				},
			},
		},
		{
			// When isPinnedIPMultiSLB is true and the source LB is deleted
			// during migration (its only FIP removed), removeLBFromList shrinks existingLBs
			// while the for-range loop still iterates with the original length leads to index panic.
			description:      "internal: pinned IP migration deletes source LB without panic",
			expectedDeleteLB: "lb1-internal",
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("asvc1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/asvc1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.1"),
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("asvc1-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/asvc1"),
									},
								},
							},
						},
					},
				},
				{
					Name: ptr.To("lb2-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("asvcother"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb2-internal/frontendIPConfigurations/asvcother"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.99"),
								},
							},
						},
					},
				},
			},
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("svc1").
				WithUID("svc1").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithInternalEnabled().
				WithLoadBalancerIP(v1.IPv4Protocol, "10.0.0.99").
				Build(),
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/svc1"),
					},
				},
				{Name: "lb2"},
			},
			expectedLB: &armnetwork.LoadBalancer{
				Name: ptr.To("lb2-internal"),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
						{
							Name: ptr.To("asvcother"),
							ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb2-internal/frontendIPConfigurations/asvcother"),
							Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
								PrivateIPAddress: ptr.To("10.0.0.99"),
							},
						},
					},
				},
			},
			expectedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb2-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("asvcother"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb2-internal/frontendIPConfigurations/asvcother"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.99"),
								},
							},
						},
					},
				},
			},
		},
		{
			description:      "external: migration deletes source LB when only secondary service remains on it",
			expectedDeleteLB: "lb1",
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip-primary")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("atest1-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("atest1-TCP-81")},
						},
					},
				},
			},
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test1").
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(81)).
				WithAnnotation(consts.ServiceAnnotationLoadBalancerConfigurations, "lb2").
				Build(),
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/test1"),
					},
				},
				{Name: "lb2"},
			},
			expectedLB: &armnetwork.LoadBalancer{
				Name:     ptr.To("lb2"),
				Location: ptr.To("westus"),
				SKU: &armnetwork.LoadBalancerSKU{
					Name: to.Ptr(armnetwork.LoadBalancerSKUNameStandard),
				},
				Properties: &armnetwork.LoadBalancerPropertiesFormat{},
			},
			expectedLBs: []*armnetwork.LoadBalancer{},
		},
		{
			description: "switch external to internal: clean stale rules from old LB when secondary service stays on same LB config",
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip-primary")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("aprimary-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
									},
								},
							},
							{
								Name: ptr.To("atest1-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("aprimary-TCP-80")},
							{Name: ptr.To("atest1-TCP-81")},
						},
					},
				},
			},
			refreshedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip-primary")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("aprimary-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("aprimary-TCP-80")},
						},
					},
				},
			},
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test1").
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(81)).
				WithInternalEnabled().
				Build(),
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/test1"),
					},
				},
			},
			expectedLB: &armnetwork.LoadBalancer{
				Name:     ptr.To("lb1-internal"),
				Location: ptr.To("westus"),
				SKU: &armnetwork.LoadBalancerSKU{
					Name: to.Ptr(armnetwork.LoadBalancerSKUNameStandard),
				},
				Properties: &armnetwork.LoadBalancerPropertiesFormat{},
			},
			expectedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip-primary")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("aprimary-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("aprimary-TCP-80")},
						},
					},
				},
			},
		},
		{
			description: "switch internal to external: clean stale rules from old LB when secondary service stays on same LB config",
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/aprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.1"),
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("aprimary-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/aprimary"),
									},
								},
							},
							{
								Name: ptr.To("atest1-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/aprimary"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("aprimary-TCP-80")},
							{Name: ptr.To("atest1-TCP-81")},
						},
					},
				},
			},
			refreshedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/aprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.1"),
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("aprimary-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/aprimary"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("aprimary-TCP-80")},
						},
					},
				},
			},
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test1").
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(81)).
				Build(),
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/test1"),
					},
				},
			},
			expectedLB: &armnetwork.LoadBalancer{
				Name:     ptr.To("lb1"),
				Location: ptr.To("westus"),
				SKU: &armnetwork.LoadBalancerSKU{
					Name: to.Ptr(armnetwork.LoadBalancerSKUNameStandard),
				},
				Properties: &armnetwork.LoadBalancerPropertiesFormat{},
			},
			expectedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/aprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.1"),
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("aprimary-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/aprimary"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("aprimary-TCP-80")},
						},
					},
				},
			},
		},
		{
			description: "switch external to internal: clean stale rules from old LB when secondary service moves to different LB config",
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip-primary")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("aprimary-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
									},
								},
							},
							{
								Name: ptr.To("atest1-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("aprimary-TCP-80")},
							{Name: ptr.To("atest1-TCP-81")},
						},
					},
				},
			},
			refreshedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip-primary")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("aprimary-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("aprimary-TCP-80")},
						},
					},
				},
			},
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test1").
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(81)).
				WithInternalEnabled().
				WithAnnotation(consts.ServiceAnnotationLoadBalancerConfigurations, "lb2").
				Build(),
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/test1"),
					},
				},
				{Name: "lb2"},
			},
			expectedLB: &armnetwork.LoadBalancer{
				Name:     ptr.To("lb2-internal"),
				Location: ptr.To("westus"),
				SKU: &armnetwork.LoadBalancerSKU{
					Name: to.Ptr(armnetwork.LoadBalancerSKUNameStandard),
				},
				Properties: &armnetwork.LoadBalancerPropertiesFormat{},
			},
			expectedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip-primary")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("aprimary-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/aprimary"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("aprimary-TCP-80")},
						},
					},
				},
			},
		},
		{
			description: "switch internal to external: clean stale rules from old LB when secondary service moves to different LB config",
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/aprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.1"),
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("aprimary-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/aprimary"),
									},
								},
							},
							{
								Name: ptr.To("atest1-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/aprimary"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("aprimary-TCP-80")},
							{Name: ptr.To("atest1-TCP-81")},
						},
					},
				},
			},
			refreshedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/aprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.1"),
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("aprimary-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/aprimary"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("aprimary-TCP-80")},
						},
					},
				},
			},
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test1").
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(81)).
				WithAnnotation(consts.ServiceAnnotationLoadBalancerConfigurations, "lb2").
				Build(),
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/test1"),
					},
				},
				{Name: "lb2"},
			},
			expectedLB: &armnetwork.LoadBalancer{
				Name:     ptr.To("lb2"),
				Location: ptr.To("westus"),
				SKU: &armnetwork.LoadBalancerSKU{
					Name: to.Ptr(armnetwork.LoadBalancerSKUNameStandard),
				},
				Properties: &armnetwork.LoadBalancerPropertiesFormat{},
			},
			expectedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aprimary"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/aprimary"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.1"),
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("aprimary-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/aprimary"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("aprimary-TCP-80")},
						},
					},
				},
			},
		},
		{
			description:      "switch back to external: primary service finds original shared FIP on same LB",
			expectedDeleteLB: "lb1-internal",
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("atest1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/atest1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip-test1")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("asecondary-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/atest1"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("asecondary-TCP-81")},
						},
					},
				},
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("atest1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/atest1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.1"),
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("atest1-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/atest1"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("atest1-TCP-80")},
						},
					},
				},
			},
			refreshedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("atest1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/atest1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip-test1")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("asecondary-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/atest1"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("asecondary-TCP-81")},
						},
					},
				},
			},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip-test1"),
					ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip-test1"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress: ptr.To("1.2.3.4"),
					},
				},
			},
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test1").
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				Build(),
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/test1"),
					},
				},
			},
			expectedLB: &armnetwork.LoadBalancer{
				Name: ptr.To("lb1"),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
						{
							Name: ptr.To("atest1"),
							ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/atest1"),
							Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
								PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip-test1")},
							},
						},
					},
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{
							Name: ptr.To("asecondary-TCP-81"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{
									ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/atest1"),
								},
							},
						},
					},
					Probes: []*armnetwork.Probe{
						{Name: ptr.To("asecondary-TCP-81")},
					},
				},
			},
			expectedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("atest1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/atest1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip-test1")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("asecondary-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/atest1"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("asecondary-TCP-81")},
						},
					},
				},
			},
		},
		{
			description:      "switch back to internal: primary service finds original shared FIP on same LB",
			expectedDeleteLB: "lb1",
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("atest1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/atest1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.1"),
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("asecondary-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/atest1"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("asecondary-TCP-81")},
						},
					},
				},
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("atest1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/atest1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip-test1")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("atest1-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/atest1"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("atest1-TCP-80")},
						},
					},
				},
			},
			refreshedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("atest1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/atest1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.1"),
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("asecondary-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/atest1"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("asecondary-TCP-81")},
						},
					},
				},
			},
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test1").
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithInternalEnabled().
				Build(),
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/test1"),
					},
				},
			},
			expectedLB: &armnetwork.LoadBalancer{
				Name: ptr.To("lb1-internal"),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
						{
							Name: ptr.To("atest1"),
							ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/atest1"),
							Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
								PrivateIPAddress: ptr.To("10.0.0.1"),
							},
						},
					},
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{
							Name: ptr.To("asecondary-TCP-81"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{
									ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/atest1"),
								},
							},
						},
					},
					Probes: []*armnetwork.Probe{
						{Name: ptr.To("asecondary-TCP-81")},
					},
				},
			},
			expectedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("atest1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/atest1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.1"),
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("asecondary-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/atest1"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("asecondary-TCP-81")},
						},
					},
				},
			},
		},
		{
			description:      "switch back to external: primary service finds original shared FIP on different LB",
			expectedDeleteLB: "lb2-internal",
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("atest1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/atest1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip-test1")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("asecondary-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/atest1"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("asecondary-TCP-81")},
						},
					},
				},
				{
					Name: ptr.To("lb2-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("atest1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb2-internal/frontendIPConfigurations/atest1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.1"),
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("atest1-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb2-internal/frontendIPConfigurations/atest1"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("atest1-TCP-80")},
						},
					},
				},
			},
			refreshedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("atest1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/atest1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip-test1")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("asecondary-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/atest1"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("asecondary-TCP-81")},
						},
					},
				},
			},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip-test1"),
					ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip-test1"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress: ptr.To("1.2.3.4"),
					},
				},
			},
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test1").
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				Build(),
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{
					Name: "lb2",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/test1"),
					},
				},
			},
			expectedLB: &armnetwork.LoadBalancer{
				Name: ptr.To("lb1"),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
						{
							Name: ptr.To("atest1"),
							ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/atest1"),
							Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
								PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip-test1")},
							},
						},
					},
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{
							Name: ptr.To("asecondary-TCP-81"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{
									ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/atest1"),
								},
							},
						},
					},
					Probes: []*armnetwork.Probe{
						{Name: ptr.To("asecondary-TCP-81")},
					},
				},
			},
			expectedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("atest1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/atest1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip-test1")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("asecondary-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/atest1"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("asecondary-TCP-81")},
						},
					},
				},
			},
		},
		{
			description:      "switch back to internal: primary service finds original shared FIP on different LB",
			expectedDeleteLB: "lb2",
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("atest1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/atest1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.1"),
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("asecondary-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/atest1"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("asecondary-TCP-81")},
						},
					},
				},
				{
					Name: ptr.To("lb2"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("atest1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb2/frontendIPConfigurations/atest1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip-test1")},
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("atest1-TCP-80"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb2/frontendIPConfigurations/atest1"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("atest1-TCP-80")},
						},
					},
				},
			},
			refreshedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("atest1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/atest1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.1"),
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("asecondary-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/atest1"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("asecondary-TCP-81")},
						},
					},
				},
			},
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test1").
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithInternalEnabled().
				Build(),
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{
					Name: "lb2",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/test1"),
					},
				},
			},
			expectedLB: &armnetwork.LoadBalancer{
				Name: ptr.To("lb1-internal"),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
						{
							Name: ptr.To("atest1"),
							ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/atest1"),
							Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
								PrivateIPAddress: ptr.To("10.0.0.1"),
							},
						},
					},
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{
							Name: ptr.To("asecondary-TCP-81"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{
									ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/atest1"),
								},
							},
						},
					},
					Probes: []*armnetwork.Probe{
						{Name: ptr.To("asecondary-TCP-81")},
					},
				},
			},
			expectedLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("atest1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/atest1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.1"),
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{
								Name: ptr.To("asecondary-TCP-81"),
								Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
									FrontendIPConfiguration: &armnetwork.SubResource{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/frontendIPConfigurations/atest1"),
									},
								},
							},
						},
						Probes: []*armnetwork.Probe{
							{Name: ptr.To("asecondary-TCP-81")},
						},
					},
				},
			},
		},
	} {
		tc := tc
		t.Run(tc.description, func(t *testing.T) {
			cloud := GetTestCloud(ctrl)
			cloud.LoadBalancerSKU = "Standard"
			cloud.MultipleStandardLoadBalancerConfigurations = tc.multiSLBConfigs
			lbClient := cloud.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
			if tc.expectedDeleteLB != "" {
				lbClient.EXPECT().Delete(gomock.Any(), gomock.Any(), tc.expectedDeleteLB).Times(1)
			}
			bpClient := cloud.NetworkClientFactory.GetBackendAddressPoolClient().(*mock_backendaddresspoolclient.MockInterface)
			if tc.expectedDeleteBP.LBName != "" {
				bpClient.EXPECT().Delete(gomock.Any(), gomock.Any(), tc.expectedDeleteBP.LBName, tc.expectedDeleteBP.PoolName).Return(nil).Times(1)
			}
			lbClient.EXPECT().List(gomock.Any(), gomock.Any()).Return(tc.refreshedLBs, nil).MaxTimes(1)
			lbClient.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).MaxTimes(1)

			if tc.expectedError == nil {
				mockPLSRepo := cloud.plsRepo.(*privatelinkservice.MockRepository)
				mockPLSRepo.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&armnetwork.PrivateLinkService{ID: to.Ptr(consts.PrivateLinkServiceNotExistID)}, nil).MaxTimes(1)
			}

			mockPIPClient := cloud.NetworkClientFactory.GetPublicIPAddressClient().(*mock_publicipaddressclient.MockInterface)
			mockPIPClient.EXPECT().List(gomock.Any(), gomock.Any()).Return(tc.existingPIPs, nil).MaxTimes(2)

			lb, lbs, _, _, _, _, err := cloud.getServiceLoadBalancer(context.TODO(), &tc.service, testClusterName,
				[]*v1.Node{}, true, tc.existingLBs)
			assert.Equal(t, tc.expectedError, err)
			assert.Equal(t, tc.expectedLB, lb)
			assert.Equal(t, tc.expectedLBs, lbs)
		})
	}
}

func TestGetServiceLoadBalancerCommon(t *testing.T) {
	k8sFx := fixture.NewFixture().Kubernetes()

	testCases := []struct {
		desc           string
		SKU            string
		existingLBs    []*armnetwork.LoadBalancer
		service        v1.Service
		expectedLB     *armnetwork.LoadBalancer
		expectedStatus *v1.LoadBalancerStatus
		wantLB         bool
		expectedExists bool
		expectedError  bool
	}{
		{
			desc: "getServiceLoadBalancer shall return corresponding lb, status, exists if there are existed lbs",
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("testCluster"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aservice1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{
										ID: ptr.To("testCluster-aservice1"),
									},
								},
							},
						},
					},
				},
			},
			service: k8sFx.Service().WithUID("service1").WithIPFamilies(v1.IPv4Protocol).Build(),
			wantLB:  false,
			expectedLB: &armnetwork.LoadBalancer{
				Name: ptr.To("testCluster"),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
						{
							Name: ptr.To("aservice1"),
							Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
								PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("testCluster-aservice1")},
							},
						},
					},
				},
			},
			expectedStatus: &v1.LoadBalancerStatus{Ingress: []v1.LoadBalancerIngress{{IP: "1.2.3.4", Hostname: ""}}},
			expectedExists: true,
			expectedError:  false,
		},
		{
			desc: "getServiceLoadBalancer shall select the lb with minimum lb rules if wantLb is true, the SKU is " +
				"not standard and there are existing lbs already",
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("testCluster"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{Name: ptr.To("rule1")},
						},
					},
				},
				{
					Name: ptr.To("as-1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{Name: ptr.To("rule1")},
							{Name: ptr.To("rule2")},
						},
					},
				},
				{
					Name: ptr.To("as-2"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{Name: ptr.To("rule1")},
							{Name: ptr.To("rule2")},
							{Name: ptr.To("rule3")},
						},
					},
				},
			},
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAnnotation(consts.ServiceAnnotationLoadBalancerMode, "__auto__").
				Build(),
			wantLB: true,
			expectedLB: &armnetwork.LoadBalancer{
				Name: ptr.To("testCluster"),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{Name: ptr.To("rule1")},
					},
				},
			},
			expectedExists: false,
			expectedError:  false,
		},
		{
			desc:    "getServiceLoadBalancer shall create a new lb otherwise",
			service: k8sFx.Service().WithUID("service1").WithIPFamilies(v1.IPv4Protocol).Build(),
			expectedLB: &armnetwork.LoadBalancer{
				Name:       ptr.To("testCluster"),
				Location:   ptr.To("westus"),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{},
			},
			expectedExists: false,
			expectedError:  false,
		},
		{
			desc: "getServiceLoadBalancer should not change LB when names are the same but with different case with standard LB",
			SKU:  consts.LoadBalancerSKUStandard,
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("TestCluster"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aservice1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{
										ID: ptr.To("TestCluster-aservice1"),
									},
								},
							},
						},
					},
				},
			},
			service: k8sFx.Service().WithUID("service1").WithIPFamilies(v1.IPv4Protocol).Build(),
			wantLB:  true,
			expectedLB: &armnetwork.LoadBalancer{
				Name: ptr.To("TestCluster"),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
						{
							Name: ptr.To("aservice1"),
							Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
								PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("TestCluster-aservice1")},
							},
						},
					},
				},
			},
			expectedStatus: &v1.LoadBalancerStatus{Ingress: []v1.LoadBalancerIngress{{IP: "1.2.3.4", Hostname: ""}}},
			expectedExists: true,
			expectedError:  false,
		},
	}

	for _, test := range testCases {
		t.Run(test.desc, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			az := GetTestCloud(ctrl)
			clusterResources, expectedInterfaces, expectedVirtualMachines := getClusterResources(az, 3, 3)
			setMockEnv(az, expectedInterfaces, expectedVirtualMachines, 1)

			mockLBsClient := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
			mockLBsClient.EXPECT().CreateOrUpdate(gomock.Any(), "rg", gomock.Any(), gomock.Any()).Return(nil, nil).Times(len(test.existingLBs))
			mockLBsClient.EXPECT().List(gomock.Any(), "rg").Return(test.existingLBs, nil)
			mockLBsClient.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

			for _, existingLB := range test.existingLBs {
				_, err := az.NetworkClientFactory.GetLoadBalancerClient().CreateOrUpdate(context.TODO(), "rg", *existingLB.Name, *existingLB)
				assert.NoError(t, err)
			}
			az.LoadBalancerSKU = test.SKU
			service := test.service
			lb, _, status, _, exists, _, err := az.getServiceLoadBalancer(context.TODO(), &service, testClusterName,
				clusterResources.nodes, test.wantLB, []*armnetwork.LoadBalancer{})
			assert.Equal(t, test.expectedLB, lb)
			if test.expectedStatus != nil {
				assert.Equal(t, *test.expectedStatus, *status)
			} else {
				assert.Nil(t, status)
			}
			assert.Equal(t, test.expectedExists, exists)
			assert.Equal(t, test.expectedError, err != nil)
		})
	}
}

func TestGetServiceLoadBalancerWithExtendedLocation(t *testing.T) {
	service := fixture.NewFixture().Kubernetes().Service().WithUID("service1").Build()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	az := GetTestCloudWithExtendedLocation(ctrl)
	clusterResources, expectedInterfaces, expectedVirtualMachines := getClusterResources(az, 3, 3)
	setMockEnv(az, expectedInterfaces, expectedVirtualMachines, 1)

	// Test with wantLB=false
	expectedLB := &armnetwork.LoadBalancer{
		Name:     ptr.To("testCluster"),
		Location: ptr.To("westus"),
		ExtendedLocation: &armnetwork.ExtendedLocation{
			Name: ptr.To("microsoftlosangeles1"),
			Type: to.Ptr(armnetwork.ExtendedLocationTypesEdgeZone),
		},
		Properties: &armnetwork.LoadBalancerPropertiesFormat{},
	}
	mockLBsClient := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
	mockLBsClient.EXPECT().List(gomock.Any(), "rg").Return(nil, nil)

	lb, _, status, _, exists, _, err := az.getServiceLoadBalancer(context.TODO(), &service, testClusterName,
		clusterResources.nodes, false, []*armnetwork.LoadBalancer{})
	assert.Equal(t, expectedLB, lb, "GetServiceLoadBalancer shall return a default LB with expected location.")
	assert.Nil(t, status, "GetServiceLoadBalancer: Status should be nil for default LB.")
	assert.Equal(t, false, exists, "GetServiceLoadBalancer: Default LB should not exist.")
	assert.NoError(t, err, "GetServiceLoadBalancer: No error should be thrown when returning default LB.")

	// Test with wantLB=true
	expectedLB = &armnetwork.LoadBalancer{
		Name:     ptr.To("testCluster"),
		Location: ptr.To("westus"),
		ExtendedLocation: &armnetwork.ExtendedLocation{
			Name: ptr.To("microsoftlosangeles1"),
			Type: to.Ptr(armnetwork.ExtendedLocationTypesEdgeZone),
		},
		Properties: &armnetwork.LoadBalancerPropertiesFormat{},
		SKU: &armnetwork.LoadBalancerSKU{
			Name: to.Ptr(armnetwork.LoadBalancerSKUNameBasic),
		},
	}
	mockLBsClient = az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
	mockLBsClient.EXPECT().List(gomock.Any(), "rg").Return(nil, nil)

	lb, _, status, _, exists, _, err = az.getServiceLoadBalancer(context.TODO(), &service, testClusterName,
		clusterResources.nodes, true, []*armnetwork.LoadBalancer{})
	assert.Equal(t, *expectedLB, *lb, "GetServiceLoadBalancer shall return a new LB with expected location.")
	assert.Nil(t, status, "GetServiceLoadBalancer: Status should be nil for new LB.")
	assert.Equal(t, false, exists, "GetServiceLoadBalancer: LB should not exist before hand.")
	assert.NoError(t, err, "GetServiceLoadBalancer: No error should be thrown when returning new LB.")
}

func TestIsFrontendIPChanged(t *testing.T) {
	fx := fixture.NewFixture()
	azureFx := fx.Azure()
	k8sFx := fx.Kubernetes()

	testCases := []struct {
		desc                   string
		config                 *armnetwork.FrontendIPConfiguration
		service                v1.Service
		lbFrontendIPConfigName string
		existingSubnet         *armnetwork.Subnet
		existingPIPs           []*armnetwork.PublicIPAddress
		expectedFlag           bool
		expectedError          bool
	}{
		{
			desc: "isFrontendIPChanged shall return true if config.Name has a prefix of lb's name and " +
				"config.Name != lbFrontendIPConfigName",
			config:                 azureFx.FrontendIPConfig("atest1-name").Build(),
			service:                k8sFx.Service().WithUID("test1").WithInternalEnabled().Build(),
			lbFrontendIPConfigName: "configName",
			expectedFlag:           true,
			expectedError:          false,
		},
		{
			desc: "isFrontendIPChanged shall return false if config.Name doesn't have a prefix of lb's name " +
				"and config.Name != lbFrontendIPConfigName",
			config:                 azureFx.FrontendIPConfig("btest1-name").Build(),
			service:                k8sFx.Service().WithUID("test1").WithInternalEnabled().Build(),
			lbFrontendIPConfigName: "configName",
			expectedFlag:           false,
			expectedError:          false,
		},
		{
			desc: "isFrontendIPChanged shall return false if the service is internal, no loadBalancerIP is given, " +
				"subnetName == nil and config.PrivateIPAllocationMethod == network.Static",
			config: azureFx.FrontendIPConfig("btest1-name").
				WithPrivateIPAllocationMethod(armnetwork.IPAllocationMethodStatic).
				Build(),
			lbFrontendIPConfigName: "btest1-name",
			service:                k8sFx.Service().WithInternalEnabled().Build(),
			expectedFlag:           false,
			expectedError:          false,
		},
		{
			desc: "isFrontendIPChanged shall return false if the service is internal, no loadBalancerIP is given, " +
				"subnetName == nil and config.PrivateIPAllocationMethod != network.Static",
			config: azureFx.FrontendIPConfig("btest1-name").
				WithPrivateIPAllocationMethod(armnetwork.IPAllocationMethodDynamic).
				Build(),
			lbFrontendIPConfigName: "btest1-name",
			service:                k8sFx.Service().WithInternalEnabled().Build(),
			expectedFlag:           false,
			expectedError:          false,
		},
		{
			desc: "isFrontendIPChanged shall return true if the service is internal and " +
				"config.Subnet.ID != subnet.ID",
			config: azureFx.FrontendIPConfig("btest1-name").
				WithSubnetID("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet/subnets/otherSubnet").
				Build(),
			lbFrontendIPConfigName: "btest1-name",
			service: k8sFx.Service().
				WithInternalEnabled().
				WithInternalSubnet("testSubnet").
				Build(),
			existingSubnet: &armnetwork.Subnet{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet/subnets/testSubnet")},
			expectedFlag:   true,
		},
		{
			desc: "isFrontendIPChanged shall return false if the internal subnet IDs match",
			config: azureFx.FrontendIPConfig("btest1-name").
				WithSubnetID("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet/subnets/testSubnet").
				Build(),
			lbFrontendIPConfigName: "btest1-name",
			service: k8sFx.Service().
				WithInternalEnabled().
				WithInternalSubnet("testSubnet").
				Build(),
			existingSubnet: &armnetwork.Subnet{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet/subnets/testSubnet")},
			expectedFlag:   false,
		},
		{
			desc: "isFrontendIPChanged shall return false if the service is internal, subnet == nil, " +
				"loadBalancerIP == config.Properties.PrivateIPAddress and config.PrivateIPAllocationMethod != 'static'",
			config: azureFx.FrontendIPConfig("btest1-name").
				WithPrivateIPAllocationMethod(armnetwork.IPAllocationMethodDynamic).
				WithPrivateIP("1.1.1.1").
				Build(),
			lbFrontendIPConfigName: "btest1-name",
			service: k8sFx.Service().
				WithInternalEnabled().
				WithLoadBalancerIP(v1.IPv4Protocol, "1.1.1.1").
				Build(),
			expectedFlag:  false,
			expectedError: false,
		},
		{
			desc: "isFrontendIPChanged shall return false if the service is internal, subnet == nil, " +
				"loadBalancerIP == config.Properties.PrivateIPAddress and config.PrivateIPAllocationMethod == 'static'",
			config: azureFx.FrontendIPConfig("btest1-name").
				WithPrivateIPAllocationMethod(armnetwork.IPAllocationMethodStatic).
				WithPrivateIP("1.1.1.1").
				Build(),
			lbFrontendIPConfigName: "btest1-name",
			service: k8sFx.Service().
				WithInternalEnabled().
				WithLoadBalancerIP(v1.IPv4Protocol, "1.1.1.1").
				Build(),
			expectedFlag:  false,
			expectedError: false,
		},
		{
			desc: "isFrontendIPChanged shall return true if the service is internal, subnet == nil and " +
				"loadBalancerIP != config.Properties.PrivateIPAddress",
			config: azureFx.FrontendIPConfig("btest1-name").
				WithPrivateIPAllocationMethod(armnetwork.IPAllocationMethodStatic).
				WithPrivateIP("1.1.1.2").
				Build(),
			lbFrontendIPConfigName: "btest1-name",
			service: k8sFx.Service().
				WithInternalEnabled().
				WithLoadBalancerIP(v1.IPv4Protocol, "1.1.1.1").
				Build(),
			expectedFlag:  true,
			expectedError: false,
		},
		{
			desc:                   "isFrontendIPChanged shall return false if config.PublicIPAddress == nil",
			config:                 azureFx.FrontendIPConfig("btest1-name").Build(),
			lbFrontendIPConfigName: "btest1-name",
			service:                k8sFx.Service().WithLoadBalancerIP(v1.IPv4Protocol, "1.1.1.1").Build(),
			existingPIPs: []*armnetwork.PublicIPAddress{
				ptr.To(azureFx.PublicIPAddress("pipName").WithID("pip").WithAddress("1.1.1.1").Build()),
			},
			expectedFlag:  false,
			expectedError: false,
		},
		{
			desc: "isFrontendIPChanged shall return false if pip.ID == config.PublicIPAddress.ID",
			config: azureFx.FrontendIPConfig("btest1-name").
				WithPublicIPID("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pipName").
				Build(),
			lbFrontendIPConfigName: "btest1-name",
			service:                k8sFx.Service().WithLoadBalancerIP(v1.IPv4Protocol, "1.1.1.1").Build(),
			existingPIPs: []*armnetwork.PublicIPAddress{
				ptr.To(azureFx.PublicIPAddress("pipName").
					WithID("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pipName").
					WithAddress("1.1.1.1").
					Build()),
			},
			expectedFlag:  false,
			expectedError: false,
		},
		{
			desc: "isFrontendIPChanged shall return true if pip.ID != config.PublicIPAddress.ID",
			config: azureFx.FrontendIPConfig("btest1-name").
				WithPublicIPID("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pipName1").
				Build(),
			lbFrontendIPConfigName: "btest1-name",
			service:                k8sFx.Service().WithLoadBalancerIP(v1.IPv4Protocol, "1.1.1.1").Build(),
			existingPIPs: []*armnetwork.PublicIPAddress{
				ptr.To(azureFx.PublicIPAddress("pipName").
					WithID("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pipName2").
					WithAddress("1.1.1.1").
					Build()),
			},
			expectedFlag:  true,
			expectedError: false,
		},
	}

	for _, test := range testCases {
		test := test
		t.Run(test.desc, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			az := GetTestCloud(ctrl)
			mockPIPsClient := az.NetworkClientFactory.GetPublicIPAddressClient().(*mock_publicipaddressclient.MockInterface)
			mockPIPsClient.EXPECT().CreateOrUpdate(gomock.Any(), "rg", gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
			for _, existingPIP := range test.existingPIPs {
				_, err := az.NetworkClientFactory.GetPublicIPAddressClient().CreateOrUpdate(context.TODO(), "rg", *existingPIP.Name, *existingPIP)
				if err != nil {
					t.Fatal(err)
				}
			}
			mockPIPsClient.EXPECT().List(gomock.Any(), "rg").Return(test.existingPIPs, nil).MaxTimes(2)
			flag, rerr := az.isFrontendIPChanged(context.TODO(), "testCluster", test.config,
				&test.service, test.lbFrontendIPConfigName, test.existingSubnet)
			if rerr != nil {
				fmt.Println(rerr.Error())
			}
			assert.Equal(t, test.expectedFlag, flag)
			assert.Equal(t, test.expectedError, rerr != nil)
		})
	}
}

func TestDeterminePublicIPName(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	k8sFx := fixture.NewFixture().Kubernetes()
	testCases := []struct {
		desc            string
		service         v1.Service
		existingPIPs    []*armnetwork.PublicIPAddress
		expectedPIPName string
		expectedError   bool
		expectNoList    bool
		isIPv6          bool
	}{
		{
			desc: "determinePublicIpName shall get public IP from az.getPublicIPName if no specific " +
				"loadBalancerIP is given",
			service:         k8sFx.Service().WithUID("test1").Build(),
			expectedPIPName: "testCluster-atest1",
			expectedError:   false,
		},
		{
			desc: "determinePublicIpName shall report error if loadBalancerIP is not in the resource group",
			service: k8sFx.Service().
				WithLoadBalancerIP(v1.IPv4Protocol, "1.2.3.4").
				Build(),
			expectedPIPName: "",
			expectedError:   true,
		},
		{
			desc: "determinePublicIpName shall report validation error for non-public LoadBalancer IP",
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test1").
				WithLoadBalancerIP(v1.IPv4Protocol, "10.0.0.5").
				Build(),
			expectedPIPName: "",
			expectedError:   true,
			expectNoList:    true,
		},
		{
			desc: "determinePublicIpName shall return the PIP matching the annotated IPv4 address",
			service: k8sFx.Service().
				WithLoadBalancerIP(v1.IPv4Protocol, "1.2.3.4").
				Build(),
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pipName"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress: ptr.To("1.2.3.4"),
					},
				},
			},
			expectedPIPName: "pipName",
			expectedError:   false,
		},
		{
			desc: "determinePublicIpName shall use IPv6 pip annotation for IPv6 single stack service",
			service: k8sFx.Service().
				WithIPFamilies(v1.IPv6Protocol).
				WithPIPName(v1.IPv6Protocol, "service-lb-public-IP3dbe-v6").
				Build(),
			expectedPIPName: "service-lb-public-IP3dbe-v6",
			isIPv6:          true,
			expectedError:   false,
		},
	}

	for _, test := range testCases {
		t.Run(test.desc, func(t *testing.T) {
			az := GetTestCloud(ctrl)

			mockPIPsClient := az.NetworkClientFactory.GetPublicIPAddressClient().(*mock_publicipaddressclient.MockInterface)
			if !test.expectNoList {
				mockPIPsClient.EXPECT().List(gomock.Any(), "rg").Return(test.existingPIPs, nil).MaxTimes(2)
			}
			mockPIPsClient.EXPECT().CreateOrUpdate(gomock.Any(), "rg", gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
			for _, existingPIP := range test.existingPIPs {
				mockPIPsClient.EXPECT().Get(gomock.Any(), "rg", *existingPIP.Name, gomock.Any()).Return(existingPIP, nil).AnyTimes()
				_, err := az.NetworkClientFactory.GetPublicIPAddressClient().CreateOrUpdate(context.TODO(), "rg", *existingPIP.Name, *existingPIP)
				assert.NoError(t, err)
			}
			pipName, _, err := az.determinePublicIPName(context.TODO(), "testCluster", &test.service, test.isIPv6)
			assert.Equal(t, test.expectedPIPName, pipName)
			assert.Equal(t, test.expectedError, err != nil)
			if test.expectNoList {
				assert.ErrorIs(t, err, providererrors.ErrNonPublicLoadBalancerIP)
				assert.Contains(t, err.Error(), `external Service "default/test1" cannot use non-public LoadBalancer IP "10.0.0.5"`)
			}
		})
	}
}

func TestReconcileLoadBalancerRuleCommon(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	fx := fixture.NewFixture()
	k8sFx := fx.Kubernetes()
	azureFx := fx.Azure()
	sctp80 := v1.ServicePort{Name: "port-sctp-80", Protocol: v1.ProtocolSCTP, Port: 80, NodePort: getBackendPort(80)}

	const probeIDPrefix = "/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lbname/probes/"

	tcp80IPv4 := func() *fixture.AzureLoadBalancingRuleFixture {
		return azureFx.LoadBalancingRule("atest1-TCP-80").
			WithProtocol(armnetwork.TransportProtocolTCP).
			WithFrontendIPConfigID("frontendIPConfigID").
			WithBackendAddressPoolID("backendPoolID").
			WithLoadDistribution(armnetwork.LoadDistributionDefault).
			WithFrontendPort(80).
			WithBackendPort(80).
			WithEnableFloatingIP(true).
			WithDisableOutboundSnat(false).
			WithIdleTimeoutInMinutes(4).
			WithProbeID(probeIDPrefix + "atest1-TCP-80")
	}
	tcp80IPv6 := func() *fixture.AzureLoadBalancingRuleFixture {
		return azureFx.LoadBalancingRule("atest1-TCP-80-IPv6").
			WithProtocol(armnetwork.TransportProtocolTCP).
			WithFrontendIPConfigID("frontendIPConfigID-IPv6").
			WithBackendAddressPoolID("backendPoolID-IPv6").
			WithLoadDistribution(armnetwork.LoadDistributionDefault).
			WithFrontendPort(80).
			WithBackendPort(80).
			WithEnableFloatingIP(true).
			WithDisableOutboundSnat(false).
			WithIdleTimeoutInMinutes(4).
			WithProbeID(probeIDPrefix + "atest1-TCP-80-IPv6")
	}
	tcp80RulesResetUnset := func() map[bool][]*armnetwork.LoadBalancingRule {
		return map[bool][]*armnetwork.LoadBalancingRule{
			consts.IPVersionIPv4: {tcp80IPv4().Build()},
			consts.IPVersionIPv6: {tcp80IPv6().Build()},
		}
	}
	tcp80RulesWithReset := func() map[bool][]*armnetwork.LoadBalancingRule {
		return map[bool][]*armnetwork.LoadBalancingRule{
			consts.IPVersionIPv4: {tcp80IPv4().WithEnableTCPReset(true).Build()},
			consts.IPVersionIPv6: {tcp80IPv6().WithEnableTCPReset(true).Build()},
		}
	}

	haTCPRules := func() map[bool][]*armnetwork.LoadBalancingRule {
		return map[bool][]*armnetwork.LoadBalancingRule{
			consts.IPVersionIPv4: {
				tcp80IPv4().
					WithProtocol(armnetwork.TransportProtocolAll).
					WithFrontendPort(0).
					WithBackendPort(0).
					WithEnableTCPReset(true).
					Build(),
			},
			consts.IPVersionIPv6: {
				tcp80IPv6().
					WithProtocol(armnetwork.TransportProtocolAll).
					WithFrontendPort(0).
					WithBackendPort(0).
					WithEnableFloatingIP(false).
					WithEnableTCPReset(true).
					Build(),
			},
		}
	}

	tcp80And8000Rules := func() map[bool][]*armnetwork.LoadBalancingRule {
		return map[bool][]*armnetwork.LoadBalancingRule{
			consts.IPVersionIPv4: {
				tcp80IPv4().Build(),
				azureFx.LoadBalancingRule("atest1-TCP-8000").
					WithProtocol(armnetwork.TransportProtocolTCP).
					WithFrontendIPConfigID("frontendIPConfigID").
					WithBackendAddressPoolID("backendPoolID").
					WithLoadDistribution(armnetwork.LoadDistributionDefault).
					WithFrontendPort(8000).
					WithBackendPort(8000).
					WithEnableFloatingIP(true).
					WithDisableOutboundSnat(false).
					WithIdleTimeoutInMinutes(4).
					WithProbeID(probeIDPrefix + "atest1-TCP-8000").
					Build(),
			},
			consts.IPVersionIPv6: {
				tcp80IPv6().Build(),
				azureFx.LoadBalancingRule("atest1-TCP-8000-IPv6").
					WithProtocol(armnetwork.TransportProtocolTCP).
					WithFrontendIPConfigID("frontendIPConfigID-IPv6").
					WithBackendAddressPoolID("backendPoolID-IPv6").
					WithLoadDistribution(armnetwork.LoadDistributionDefault).
					WithFrontendPort(8000).
					WithBackendPort(8000).
					WithEnableFloatingIP(true).
					WithDisableOutboundSnat(false).
					WithIdleTimeoutInMinutes(4).
					WithProbeID(probeIDPrefix + "atest1-TCP-8000-IPv6").
					Build(),
			},
		}
	}

	const localProbeID = probeIDPrefix + "atest1-TCP-34567"
	localRules := make(map[bool][]*armnetwork.LoadBalancingRule)
	for _, port := range []int32{80, 443, 421} {
		localRules[consts.IPVersionIPv4] = append(localRules[consts.IPVersionIPv4],
			azureFx.LoadBalancingRule(fmt.Sprintf("atest1-TCP-%d", port)).
				WithProtocol(armnetwork.TransportProtocolTCP).
				WithFrontendIPConfigID("frontendIPConfigID").
				WithBackendAddressPoolID("backendPoolID").
				WithLoadDistribution(armnetwork.LoadDistributionDefault).
				WithFrontendPort(port).
				WithBackendPort(port).
				WithEnableFloatingIP(true).
				WithEnableTCPReset(true).
				WithDisableOutboundSnat(false).
				WithIdleTimeoutInMinutes(4).
				WithProbeID(localProbeID).
				Build())
		localRules[consts.IPVersionIPv6] = append(localRules[consts.IPVersionIPv6],
			azureFx.LoadBalancingRule(fmt.Sprintf("atest1-TCP-%d-IPv6", port)).
				WithProtocol(armnetwork.TransportProtocolTCP).
				WithFrontendIPConfigID("frontendIPConfigID-IPv6").
				WithBackendAddressPoolID("backendPoolID-IPv6").
				WithLoadDistribution(armnetwork.LoadDistributionDefault).
				WithFrontendPort(port).
				WithBackendPort(port).
				WithEnableFloatingIP(true).
				WithEnableTCPReset(true).
				WithDisableOutboundSnat(false).
				WithIdleTimeoutInMinutes(4).
				WithProbeID(localProbeID+"-IPv6").
				Build())
	}

	testCases := []struct {
		desc            string
		service         v1.Service
		loadBalancerSKU string
		appProtocol     string
		expectedProbes  map[bool][]*armnetwork.Probe
		expectedRules   map[bool][]*armnetwork.LoadBalancingRule
		expectedErr     bool
	}{
		{
			desc: "getExpectedLBRules shall return corresponding probe and lbRule(blb)",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				Build(),
			loadBalancerSKU: "basic",
			expectedProbes:  getDefaultTestProbes("Tcp", ""),
			expectedRules:   tcp80RulesResetUnset(),
		},
		{
			desc: "getExpectedLBRules shall return tcp probe on non supported protocols when basic lb SKU is used",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				Build(),
			loadBalancerSKU: "basic",
			appProtocol:     "Mongodb",
			expectedRules:   tcp80RulesResetUnset(),
			expectedProbes:  getDefaultTestProbes("Tcp", ""),
		},
		{
			desc: "getExpectedLBRules shall return tcp probe on https protocols when basic lb SKU is used",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				Build(),
			loadBalancerSKU: "basic",
			appProtocol:     "Https",
			expectedRules:   tcp80RulesResetUnset(),
			expectedProbes:  getDefaultTestProbes("Tcp", ""),
		},
		{
			desc: "getExpectedLBRules shall return error (slb with external mode and SCTP)",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(sctp80).
				Build(),
			loadBalancerSKU: "standard",
			expectedErr:     true,
		},
		{
			desc: "getExpectedLBRules shall return corresponding probe and lbRule(slb with tcp reset)",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				Build(),
			loadBalancerSKU: "standard",
			expectedProbes:  getDefaultTestProbes("Tcp", ""),
			expectedRules:   tcp80RulesWithReset(),
		},
		{
			desc: "getExpectedLBRules shall respect the probe protocol and path configuration in the config file",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsRequestPath), "/healthy").
				Build(),
			loadBalancerSKU: "standard",
			appProtocol:     "Http",
			expectedProbes:  getDefaultTestProbes("Http", "/healthy"),
			expectedRules:   tcp80RulesWithReset(),
		},
		{
			desc: "getExpectedLBRules shall respect the probe protocol and path configuration in the config file",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsRequestPath), "/healthy1").
				Build(),
			loadBalancerSKU: "standard",
			appProtocol:     "Https",
			expectedProbes:  getDefaultTestProbes("Https", "/healthy1"),
			expectedRules:   tcp80RulesWithReset(),
		},
		{
			desc: "getExpectedLBRules shall return corresponding probe and lbRule (slb with IPv6)",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithInternalEnabled().
				Build(),
			loadBalancerSKU: "standard",
			expectedProbes: map[bool][]*armnetwork.Probe{
				// Single-stack probes have no IPv6 suffix.
				consts.IPVersionIPv6: {getTestProbe("Tcp", "", ptr.To(int32(5)), ptr.To(int32(80)), ptr.To(int32(10080)), ptr.To(int32(2)), false)},
			},
			expectedRules: map[bool][]*armnetwork.LoadBalancingRule{
				// IPv6-only rules retain unsuffixed rule, frontend and probe names.
				consts.IPVersionIPv6: {
					azureFx.LoadBalancingRule("atest1-TCP-80").
						WithProtocol(armnetwork.TransportProtocolTCP).
						WithFrontendIPConfigID("frontendIPConfigID").
						WithBackendAddressPoolID("backendPoolID-IPv6").
						WithLoadDistribution(armnetwork.LoadDistributionDefault).
						WithFrontendPort(80).
						WithBackendPort(10080).
						WithEnableFloatingIP(false).
						WithEnableTCPReset(true).
						WithDisableOutboundSnat(false).
						WithIdleTimeoutInMinutes(4).
						WithProbeID(probeIDPrefix + "atest1-TCP-80").
						Build(),
				},
			},
		},
		{
			desc: "getExpectedLBRules shall return corresponding probe and lbRule (slb with HA enabled)",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.ServiceAnnotationLoadBalancerEnableHighAvailabilityPorts, "true").
				WithInternalEnabled().
				Build(),
			loadBalancerSKU: "standard",
			expectedProbes:  getDefaultTestProbes("Tcp", ""),
			expectedRules:   haTCPRules(),
		},
		{
			desc: "getExpectedLBRules shall return corresponding probe and lbRule (slb with HA mode and SCTP)",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(sctp80).
				WithAnnotation(consts.ServiceAnnotationLoadBalancerEnableHighAvailabilityPorts, "true").
				WithInternalEnabled().
				Build(),
			loadBalancerSKU: "standard",
			expectedRules: map[bool][]*armnetwork.LoadBalancingRule{
				consts.IPVersionIPv4: {
					azureFx.LoadBalancingRule("atest1-SCTP-80").
						WithProtocol(armnetwork.TransportProtocolAll).
						WithFrontendIPConfigID("frontendIPConfigID").
						WithBackendAddressPoolID("backendPoolID").
						WithLoadDistribution(armnetwork.LoadDistributionDefault).
						WithFrontendPort(0).
						WithBackendPort(0).
						WithEnableFloatingIP(true).
						WithEnableTCPReset(true).
						WithDisableOutboundSnat(false).
						WithIdleTimeoutInMinutes(4).
						Build(),
				},
				consts.IPVersionIPv6: {
					azureFx.LoadBalancingRule("atest1-SCTP-80-IPv6").
						WithProtocol(armnetwork.TransportProtocolAll).
						WithFrontendIPConfigID("frontendIPConfigID-IPv6").
						WithBackendAddressPoolID("backendPoolID-IPv6").
						WithLoadDistribution(armnetwork.LoadDistributionDefault).
						WithFrontendPort(0).
						WithBackendPort(0).
						WithEnableFloatingIP(false).
						WithEnableTCPReset(true).
						WithDisableOutboundSnat(false).
						WithIdleTimeoutInMinutes(4).
						Build(),
				},
			},
		},
		{
			desc: "getExpectedLBRules shall return corresponding probe and lbRule (slb with HA enabled multi-ports services)",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80), k8sFx.TCPPort(8080)).
				WithAnnotation(consts.ServiceAnnotationLoadBalancerEnableHighAvailabilityPorts, "true").
				WithInternalEnabled().
				Build(),
			loadBalancerSKU: "standard",
			expectedProbes:  getDefaultTestProbes("Tcp", ""),
			expectedRules:   haTCPRules(),
		},
		{
			desc: "getExpectedLBRules should leave probe path empty when using TCP probe",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				Build(),
			loadBalancerSKU: "standard",
			appProtocol:     "Tcp",
			expectedProbes:  getDefaultTestProbes("Tcp", ""),
			expectedRules:   tcp80RulesWithReset(),
		},
		{
			desc: "getExpectedLBRules should return tcp probe when invalid protocol is defined",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsRequestPath), "/healthy1").
				Build(),
			loadBalancerSKU: "standard",
			appProtocol:     "TCP1",
			expectedProbes:  getDefaultTestProbes("Tcp", ""),
			expectedRules:   tcp80RulesWithReset(),
		},
		{
			desc: "getExpectedLBRules should return tcp probe when invalid protocol is defined",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsRequestPath), "/healthy1").
				Build(),
			loadBalancerSKU: "basic",
			appProtocol:     "TCP1",
			expectedProbes:  getDefaultTestProbes("Tcp", ""),
			expectedRules:   tcp80RulesResetUnset(),
		},
		{
			desc: "getExpectedLBRules should return correct rule when deprecated annotations are added",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsRequestPath), "/healthy1").
				WithAnnotation(consts.ServiceAnnotationLoadBalancerHealthProbeProtocol, "https").
				Build(),
			loadBalancerSKU: "standard",
			expectedProbes:  getDefaultTestProbes("Https", "/healthy1"),
			expectedRules:   tcp80RulesWithReset(),
		},
		{
			desc: "getExpectedLBRules should return correct rule when deprecated annotations are added",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsRequestPath), "/healthy1").
				WithAnnotation(consts.ServiceAnnotationLoadBalancerHealthProbeProtocol, "http").
				Build(),
			loadBalancerSKU: "standard",
			expectedProbes:  getDefaultTestProbes("Http", "/healthy1"),
			expectedRules:   tcp80RulesWithReset(),
		},
		{
			desc: "getExpectedLBRules should return correct rule when deprecated annotations are added",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsRequestPath), "/healthy1").
				WithAnnotation(consts.ServiceAnnotationLoadBalancerHealthProbeProtocol, "tcp").
				Build(),
			loadBalancerSKU: "standard",
			expectedProbes:  getDefaultTestProbes("Tcp", ""),
			expectedRules:   tcp80RulesWithReset(),
		},
		{
			desc: "getExpectedLBRules should return correct rule when deprecated annotations are added",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsRequestPath), "/healthy1").
				Build(),
			loadBalancerSKU: "standard",
			appProtocol:     "Https",
			expectedProbes:  getDefaultTestProbes("Https", "/healthy1"),
			expectedRules:   tcp80RulesWithReset(),
		},
		{
			desc: "getExpectedLBRules should overwrite value defined in deprecated annotation when deprecated annotations and probe path are defined",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.ServiceAnnotationLoadBalancerHealthProbeRequestPath, "/healthy1").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsRequestPath), "/healthy2").
				Build(),
			loadBalancerSKU: "standard",
			appProtocol:     "Https",
			expectedProbes:  getDefaultTestProbes("Https", "/healthy2"),
			expectedRules:   tcp80RulesWithReset(),
		},
		{
			desc: "getExpectedLBRules should return error when probe interval * num > 120",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProbeInterval), "10").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsNumOfProbe), "20").
				WithAnnotation(consts.ServiceAnnotationLoadBalancerHealthProbeProtocol, "https").
				Build(),
			loadBalancerSKU: "standard",
			appProtocol:     "Tcp",
			expectedErr:     true,
		},
		{
			desc: "getExpectedLBRules should return error when probe interval * num ==  120",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProbeInterval), "10").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsNumOfProbe), "20").
				WithAnnotation(consts.ServiceAnnotationLoadBalancerHealthProbeProtocol, "tcp").
				Build(),
			loadBalancerSKU: "standard",
			appProtocol:     "Tcp",
			expectedErr:     true,
		},
		{
			desc: "getExpectedLBRules should return correct rule when health probe annotations are added",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProbeInterval), "20").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsNumOfProbe), "5").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsRequestPath), "/healthy1").
				Build(),
			loadBalancerSKU: "standard",
			appProtocol:     "Https",
			expectedProbes:  getTestProbes("Https", "/healthy1", ptr.To(int32(20)), ptr.To(int32(80)), ptr.To(int32(10080)), ptr.To(int32(5))),
			expectedRules:   tcp80RulesWithReset(),
		},
		{
			desc: "getExpectedLBRules should return correct rule when health probe annotations are added,default path should be /",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProbeInterval), "20").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsNumOfProbe), "5").
				Build(),
			loadBalancerSKU: "standard",
			appProtocol:     "Http",
			expectedProbes:  getTestProbes("Http", "/", ptr.To(int32(20)), ptr.To(int32(80)), ptr.To(int32(10080)), ptr.To(int32(5))),
			expectedRules:   tcp80RulesWithReset(),
		},
		{
			desc: "getExpectedLBRules should return correct rule when tcp health probe annotations are added",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProbeInterval), "20").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsNumOfProbe), "5").
				Build(),
			loadBalancerSKU: "standard",
			appProtocol:     "Tcp",
			expectedProbes:  getTestProbes("Tcp", "", ptr.To(int32(20)), ptr.To(int32(80)), ptr.To(int32(10080)), ptr.To(int32(5))),
			expectedRules:   tcp80RulesWithReset(),
		},
		{
			desc: "getExpectedLBRules should return error when invalid tcp health probe annotations are added",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProbeInterval), "20").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsNumOfProbe), "5a").
				Build(),
			loadBalancerSKU: "standard",
			appProtocol:     "Tcp",
			expectedErr:     true,
		},
		{
			desc: "getExpectedLBRules should return error when invalid tcp health probe annotations are added",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProbeInterval), "1").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsNumOfProbe), "5").
				Build(),
			loadBalancerSKU: "standard",
			appProtocol:     "Tcp",
			expectedErr:     true,
		},
		{
			desc: "getExpectedLBRules should return error when invalid tcp health probe annotations are added",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProbeInterval), "10").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsNumOfProbe), "1").
				Build(),
			loadBalancerSKU: "standard",
			appProtocol:     "Tcp",
			expectedErr:     true,
		},
		{
			desc: "getExpectedLBRules should return error when invalid tcp health probe annotations are added",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProbeInterval), "10").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsNumOfProbe), "20").
				Build(),
			loadBalancerSKU: "standard",
			appProtocol:     "Tcp",
			expectedErr:     true,
		},
		{
			desc: "getExpectedLBRules should return correct rule when floating ip annotations are added",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithDisableFloatingIP().
				Build(),
			loadBalancerSKU: "basic",
			expectedRules: map[bool][]*armnetwork.LoadBalancingRule{
				consts.IPVersionIPv4: {
					tcp80IPv4().WithBackendPort(10080).WithEnableFloatingIP(false).Build(),
				},
				consts.IPVersionIPv6: {
					tcp80IPv6().WithBackendPort(10080).WithEnableFloatingIP(false).Build(),
				},
			},
			expectedProbes: getDefaultTestProbes("Tcp", ""),
		},
		{
			desc: "getExpectedLBRules should prioritize port specific probe protocol over defaults",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation("service.beta.kubernetes.io/port_80_health-probe_protocol", "HtTp").
				Build(),
			expectedRules:  tcp80RulesResetUnset(),
			expectedProbes: getDefaultTestProbes("Http", "/"),
		},
		{
			desc: "getExpectedLBRules should disable tcp reset when annotation is set",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation("service.beta.kubernetes.io/azure-load-balancer-disable-tcp-reset", "true").
				Build(),
			loadBalancerSKU: "standard",
			expectedRules: map[bool][]*armnetwork.LoadBalancingRule{
				consts.IPVersionIPv4: {
					tcp80IPv4().WithEnableTCPReset(false).Build(),
				},
				consts.IPVersionIPv6: {
					tcp80IPv6().WithEnableTCPReset(false).Build(),
				},
			},
			expectedProbes: getDefaultTestProbes("Tcp", ""),
		},
		{
			desc: "getExpectedLBRules should prioritize port specific probe protocol over appProtocol",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProtocol), "HtTp").
				Build(),
			appProtocol:    "Mongodb",
			expectedRules:  tcp80RulesResetUnset(),
			expectedProbes: getDefaultTestProbes("Http", "/"),
		},
		{
			desc: "getExpectedLBRules should prioritize port specific probe protocol over deprecated annotation",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProtocol), "HtTpS").
				WithAnnotation(consts.ServiceAnnotationLoadBalancerHealthProbeProtocol, "TcP").
				Build(),
			loadBalancerSKU: "standard",
			appProtocol:     "Https",
			expectedRules:   tcp80RulesWithReset(),
			expectedProbes:  getDefaultTestProbes("Https", "/"),
		},
		{
			desc: "getExpectedLBRules should default to Tcp on invalid port specific probe protocol",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProtocol), "FooBar").
				Build(),
			appProtocol:    "Http",
			expectedRules:  tcp80RulesResetUnset(),
			expectedProbes: getDefaultTestProbes("Tcp", ""),
		},
		{
			desc: "getExpectedLBRules should support customize health probe port in multi-port service",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80), k8sFx.TCPPort(8000)).
				WithAnnotation("service.beta.kubernetes.io/port_8000_health-probe_port", "port-tcp-80").
				Build(),
			expectedRules: tcp80And8000Rules(),
			expectedProbes: map[bool][]*armnetwork.Probe{
				consts.IPVersionIPv4: {
					getTestProbe("Tcp", "/", ptr.To(int32(5)), ptr.To(int32(80)), ptr.To(int32(10080)), ptr.To(int32(2)), consts.IPVersionIPv4),
					getTestProbe("Tcp", "/", ptr.To(int32(5)), ptr.To(int32(8000)), ptr.To(int32(10080)), ptr.To(int32(2)), consts.IPVersionIPv4),
				},
				consts.IPVersionIPv6: {
					getTestProbe("Tcp", "/", ptr.To(int32(5)), ptr.To(int32(80)), ptr.To(int32(10080)), ptr.To(int32(2)), consts.IPVersionIPv6),
					getTestProbe("Tcp", "/", ptr.To(int32(5)), ptr.To(int32(8000)), ptr.To(int32(10080)), ptr.To(int32(2)), consts.IPVersionIPv6),
				},
			},
		},
		{
			desc: "getExpectedLBRules should support customize health probe port in multi-port service",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80), k8sFx.TCPPort(8000)).
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(8000, consts.HealthProbeParamsPort), "80").
				Build(),
			expectedRules: tcp80And8000Rules(),
			expectedProbes: map[bool][]*armnetwork.Probe{
				consts.IPVersionIPv4: {
					getTestProbe("Tcp", "/", ptr.To(int32(5)), ptr.To(int32(80)), ptr.To(int32(10080)), ptr.To(int32(2)), consts.IPVersionIPv4),
					getTestProbe("Tcp", "/", ptr.To(int32(5)), ptr.To(int32(8000)), ptr.To(int32(10080)), ptr.To(int32(2)), consts.IPVersionIPv4),
				},
				consts.IPVersionIPv6: {
					getTestProbe("Tcp", "/", ptr.To(int32(5)), ptr.To(int32(80)), ptr.To(int32(10080)), ptr.To(int32(2)), consts.IPVersionIPv6),
					getTestProbe("Tcp", "/", ptr.To(int32(5)), ptr.To(int32(8000)), ptr.To(int32(10080)), ptr.To(int32(2)), consts.IPVersionIPv6),
				},
			},
		},
		{
			desc: "getExpectedLBRules should not generate probe rule when no health probe rule is specified.",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80), k8sFx.TCPPort(8000)).
				WithAnnotation(consts.BuildAnnotationKeyForPort(8000, consts.PortAnnotationNoHealthProbeRule), "true").
				Build(),
			expectedRules: map[bool][]*armnetwork.LoadBalancingRule{
				consts.IPVersionIPv4: {
					tcp80IPv4().Build(),
					azureFx.LoadBalancingRule("atest1-TCP-8000").
						WithProtocol(armnetwork.TransportProtocolTCP).
						WithFrontendIPConfigID("frontendIPConfigID").
						WithBackendAddressPoolID("backendPoolID").
						WithLoadDistribution(armnetwork.LoadDistributionDefault).
						WithFrontendPort(8000).
						WithBackendPort(8000).
						WithEnableFloatingIP(true).
						WithDisableOutboundSnat(false).
						WithIdleTimeoutInMinutes(4).
						Build(),
				},
				consts.IPVersionIPv6: {
					tcp80IPv6().Build(),
					azureFx.LoadBalancingRule("atest1-TCP-8000-IPv6").
						WithProtocol(armnetwork.TransportProtocolTCP).
						WithFrontendIPConfigID("frontendIPConfigID-IPv6").
						WithBackendAddressPoolID("backendPoolID-IPv6").
						WithLoadDistribution(armnetwork.LoadDistributionDefault).
						WithFrontendPort(8000).
						WithBackendPort(8000).
						WithEnableFloatingIP(true).
						WithDisableOutboundSnat(false).
						WithIdleTimeoutInMinutes(4).
						Build(),
				},
			},
			expectedProbes: map[bool][]*armnetwork.Probe{
				consts.IPVersionIPv4: {
					getTestProbe("Tcp", "/", ptr.To(int32(5)), ptr.To(int32(80)), ptr.To(int32(10080)), ptr.To(int32(2)), consts.IPVersionIPv4),
				},
				consts.IPVersionIPv6: {
					getTestProbe("Tcp", "/", ptr.To(int32(5)), ptr.To(int32(80)), ptr.To(int32(10080)), ptr.To(int32(2)), consts.IPVersionIPv6),
				},
			},
		},
		{
			desc: "getExpectedLBRules should not generate lb rule and health probe rule when no lb rule is specified.",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80), k8sFx.TCPPort(8000)).
				WithAnnotation(consts.BuildAnnotationKeyForPort(8000, consts.PortAnnotationNoLBRule), "true").
				Build(),
			expectedRules: tcp80RulesResetUnset(),
			expectedProbes: map[bool][]*armnetwork.Probe{
				consts.IPVersionIPv4: {
					getTestProbe("Tcp", "/", ptr.To(int32(5)), ptr.To(int32(80)), ptr.To(int32(10080)), ptr.To(int32(2)), consts.IPVersionIPv4),
				},
				consts.IPVersionIPv6: {
					getTestProbe("Tcp", "/", ptr.To(int32(5)), ptr.To(int32(80)), ptr.To(int32(10080)), ptr.To(int32(2)), consts.IPVersionIPv6),
				},
			},
		},
		{
			desc: "getExpectedLBRules should support customize health probe port ",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80), k8sFx.TCPPort(8000)).
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(8000, consts.HealthProbeParamsPort), "5080").
				Build(),
			expectedRules: tcp80And8000Rules(),
			expectedProbes: map[bool][]*armnetwork.Probe{
				consts.IPVersionIPv4: {
					getTestProbe("Tcp", "/", ptr.To(int32(5)), ptr.To(int32(80)), ptr.To(int32(10080)), ptr.To(int32(2)), consts.IPVersionIPv4),
					getTestProbe("Tcp", "/", ptr.To(int32(5)), ptr.To(int32(8000)), ptr.To(int32(5080)), ptr.To(int32(2)), consts.IPVersionIPv4),
				},
				consts.IPVersionIPv6: {
					getTestProbe("Tcp", "/", ptr.To(int32(5)), ptr.To(int32(80)), ptr.To(int32(10080)), ptr.To(int32(2)), consts.IPVersionIPv6),
					getTestProbe("Tcp", "/", ptr.To(int32(5)), ptr.To(int32(8000)), ptr.To(int32(5080)), ptr.To(int32(2)), consts.IPVersionIPv6),
				},
			},
		},
		{
			desc: "getExpectedLBRules applies the annotated idle timeout to both families",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProbeInterval), "10").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsNumOfProbe), "10").
				WithAnnotation(consts.ServiceAnnotationLoadBalancerIdleTimeout, "5").
				Build(),
			loadBalancerSKU: "standard",
			appProtocol:     "Tcp",
			expectedProbes:  getTestProbes("Tcp", "", ptr.To(int32(10)), ptr.To(int32(80)), ptr.To(int32(10080)), ptr.To(int32(10))),
			expectedRules: map[bool][]*armnetwork.LoadBalancingRule{
				consts.IPVersionIPv4: {
					tcp80IPv4().WithEnableTCPReset(true).WithIdleTimeoutInMinutes(5).Build(),
				},
				consts.IPVersionIPv6: {
					tcp80IPv6().WithEnableTCPReset(true).WithIdleTimeoutInMinutes(5).Build(),
				},
			},
		},
		{
			desc: "getExpectedLBRules ignores probe annotations and shares the health check port for local traffic",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80), k8sFx.TCPPort(443), k8sFx.TCPPort(421)).
				WithAnnotation(consts.ServiceAnnotationLoadBalancerHealthProbeProtocol, "tcp").
				WithAnnotation(consts.ServiceAnnotationLoadBalancerHealthProbeRequestPath, "/broken/global/path").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProbeInterval), "10").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProtocol), "https").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsRequestPath), "/broken/local/path").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsNumOfProbe), "10").
				WithExternalTrafficPolicy(v1.ServiceExternalTrafficPolicyLocal).
				WithHealthCheckNodePort(34567).
				Build(),
			loadBalancerSKU: "standard",
			appProtocol:     "Http",
			expectedProbes:  getTestProbes("Http", "/healthz", ptr.To(int32(5)), ptr.To(int32(34567)), ptr.To(int32(34567)), ptr.To(int32(2))),
			expectedRules:   localRules,
		},
		{
			desc: "getExpectedLBRules uses the NodePort for local traffic with PLS proxy protocol",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.ServiceAnnotationPLSCreation, "true").
				WithAnnotation(consts.ServiceAnnotationPLSProxyProtocol, "true").
				WithAnnotation(consts.ServiceAnnotationLoadBalancerHealthProbeProtocol, "tcp").
				WithAnnotation(consts.ServiceAnnotationLoadBalancerHealthProbeRequestPath, "/broken/global/path").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProbeInterval), "7").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProtocol), "https").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsRequestPath), "/broken/local/path").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsNumOfProbe), "15").
				WithExternalTrafficPolicy(v1.ServiceExternalTrafficPolicyLocal).
				WithHealthCheckNodePort(34567).
				Build(),
			loadBalancerSKU: "standard",
			appProtocol:     "https",
			expectedProbes:  getTestProbes("Https", "/broken/local/path", ptr.To(int32(7)), ptr.To(int32(80)), ptr.To(int32(10080)), ptr.To(int32(15))),
			expectedRules:   tcp80RulesWithReset(),
		},
		{
			desc: "getExpectedLBRules honors the annotated probe port for local traffic with PLS proxy protocol",
			service: k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithAnnotation(consts.ServiceAnnotationPLSCreation, "true").
				WithAnnotation(consts.ServiceAnnotationPLSProxyProtocol, "true").
				WithAnnotation(consts.ServiceAnnotationLoadBalancerHealthProbeProtocol, "tcp").
				WithAnnotation(consts.ServiceAnnotationLoadBalancerHealthProbeRequestPath, "/broken/global/path").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProbeInterval), "7").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProtocol), "https").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsRequestPath), "/broken/local/path").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsNumOfProbe), "15").
				WithAnnotation(consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsPort), "421").
				WithExternalTrafficPolicy(v1.ServiceExternalTrafficPolicyLocal).
				WithHealthCheckNodePort(34567).
				Build(),
			loadBalancerSKU: "standard",
			appProtocol:     "https",
			expectedProbes:  getTestProbes("Https", "/broken/local/path", ptr.To(int32(7)), ptr.To(int32(80)), ptr.To(int32(421)), ptr.To(int32(15))),
			expectedRules:   tcp80RulesWithReset(),
		},
	}
	for _, test := range testCases {
		t.Run(test.desc, func(t *testing.T) {
			az := GetTestCloud(ctrl)
			az.LoadBalancerSKU = test.loadBalancerSKU
			service := test.service
			if test.appProtocol != "" {
				service.Spec.Ports[0].AppProtocol = ptr.To(test.appProtocol)
			}
			v4Enabled, v6Enabled := getIPFamiliesEnabled(&service)
			if v4Enabled {
				probe, lbrule, err := az.getExpectedLBRules(&service,
					"frontendIPConfigID", "backendPoolID", "lbname", consts.IPVersionIPv4)
				if test.expectedErr {
					assert.Error(t, err)
				} else {
					assert.Equal(t, test.expectedProbes[consts.IPVersionIPv4], probe)
					assert.Equal(t, test.expectedRules[consts.IPVersionIPv4], lbrule)
					assert.NoError(t, err)
				}
			}
			isDualStack := v4Enabled && v6Enabled
			if v6Enabled {
				lbFrontendIPConfigID, lbBackendPoolID := "frontendIPConfigID", "backendPoolID-IPv6"
				if isDualStack {
					lbFrontendIPConfigID = "frontendIPConfigID-IPv6"
				}
				probe, lbrule, err := az.getExpectedLBRules(&service,
					lbFrontendIPConfigID, lbBackendPoolID, "lbname", consts.IPVersionIPv6)
				if test.expectedErr {
					assert.Error(t, err)
				} else {
					assert.Equal(t, test.expectedProbes[consts.IPVersionIPv6], probe)
					assert.Equal(t, test.expectedRules[consts.IPVersionIPv6], lbrule)
					assert.NoError(t, err)
				}
			}
		})
	}
}

func TestGetExpectedLBRulesSharedProbe(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	k8sFx := fixture.NewFixture().Kubernetes()

	for _, tc := range []struct {
		desc string
	}{
		{
			desc: "getExpectedLBRules should return a shared rule for a cluster service when shared probe is enabled",
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			az := GetTestCloud(ctrl)
			az.ClusterServiceLoadBalancerHealthProbeMode = consts.ClusterServiceLoadBalancerHealthProbeModeShared
			svc := k8sFx.Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(80), k8sFx.TCPPort(81)).
				Build()

			probe, lbrule, err := az.getExpectedLBRules(&svc, "frontendIPConfigID", "backendPoolID", "lbname", consts.IPVersionIPv4)
			assert.NoError(t, err)
			assert.Equal(t, 1, len(probe))
			assert.Equal(t, *az.buildClusterServiceSharedProbe(), *probe[0])
			assert.Equal(t, 2, len(lbrule))
			assert.Equal(t, "/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lbname/probes/cluster-service-shared-health-probe", *lbrule[0].Properties.Probe.ID)
			assert.Equal(t, "/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lbname/probes/cluster-service-shared-health-probe", *lbrule[1].Properties.Probe.ID)
		})
	}
}

func getTestLoadBalancer(name, rgName, clusterName, identifier *string, service v1.Service, lbSKU string) *armnetwork.LoadBalancer {
	caser := cases.Title(language.English)
	lb := &armnetwork.LoadBalancer{
		Name: name,
		SKU: &armnetwork.LoadBalancerSKU{
			Name: to.Ptr(armnetwork.LoadBalancerSKUName(lbSKU)),
		},
		Properties: &armnetwork.LoadBalancerPropertiesFormat{
			FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
				{
					Name: identifier,
					ID: ptr.To("/subscriptions/subscription/resourceGroups/" + *rgName + "/providers/" +
						"Microsoft.Network/loadBalancers/" + *name + "/frontendIPConfigurations/" + *identifier),
					Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
						PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/" + *rgName + "/providers/Microsoft.Network/publicIPAddresses/testCluster-aservice1")},
					},
				},
			},
			BackendAddressPools: []*armnetwork.BackendAddressPool{
				{Name: clusterName},
			},
			Probes: []*armnetwork.Probe{
				{
					Name: ptr.To(*identifier + "-" + string(service.Spec.Ports[0].Protocol) +
						"-" + strconv.Itoa(int(service.Spec.Ports[0].Port))),
					Properties: &armnetwork.ProbePropertiesFormat{
						Port:              ptr.To(int32(10080)),
						Protocol:          to.Ptr(armnetwork.ProbeProtocolTCP),
						IntervalInSeconds: ptr.To(int32(5)),
						ProbeThreshold:    ptr.To(int32(2)),
					},
				},
			},
			LoadBalancingRules: []*armnetwork.LoadBalancingRule{
				{
					Name: ptr.To(*identifier + "-" + string(service.Spec.Ports[0].Protocol) +
						"-" + strconv.Itoa(int(service.Spec.Ports[0].Port))),
					Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
						Protocol: to.Ptr(armnetwork.TransportProtocol(caser.String((strings.ToLower(string(service.Spec.Ports[0].Protocol)))))),
						FrontendIPConfiguration: &armnetwork.SubResource{
							ID: ptr.To("/subscriptions/subscription/resourceGroups/" + *rgName + "/providers/" +
								"Microsoft.Network/loadBalancers/" + *name + "/frontendIPConfigurations/aservice1"),
						},
						BackendAddressPool: &armnetwork.SubResource{
							ID: ptr.To("/subscriptions/subscription/resourceGroups/" + *rgName + "/providers/" +
								"Microsoft.Network/loadBalancers/" + *name + "/backendAddressPools/" + *clusterName),
						},
						LoadDistribution:     to.Ptr(armnetwork.LoadDistributionDefault),
						FrontendPort:         ptr.To(service.Spec.Ports[0].Port),
						BackendPort:          ptr.To(service.Spec.Ports[0].Port),
						EnableFloatingIP:     ptr.To(true),
						EnableTCPReset:       ptr.To(strings.EqualFold(lbSKU, "standard")),
						DisableOutboundSnat:  ptr.To(false),
						IdleTimeoutInMinutes: ptr.To(int32(4)),
						Probe: &armnetwork.SubResource{
							ID: ptr.To("/subscriptions/subscription/resourceGroups/" + *rgName + "/providers/Microsoft.Network/loadBalancers/" + *name + "/probes/aservice1-TCP-80"),
						},
					},
				},
			},
		},
	}
	return lb
}

func getTestLoadBalancerDualStack(name, rgName, clusterName, identifier *string, service v1.Service, lbSKU string) *armnetwork.LoadBalancer {
	caser := cases.Title(language.English)
	lb := getTestLoadBalancer(name, rgName, clusterName, identifier, service, lbSKU)
	lb.Properties.FrontendIPConfigurations = append(lb.Properties.FrontendIPConfigurations, &armnetwork.FrontendIPConfiguration{
		Name: ptr.To(*identifier + ipv6Suffix),
		ID: ptr.To("/subscriptions/subscription/resourceGroups/" + *rgName + "/providers/" +
			"Microsoft.Network/loadBalancers/" + *name + "/frontendIPConfigurations/" + *identifier + ipv6Suffix),
		Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
			PublicIPAddress: &armnetwork.PublicIPAddress{
				ID: ptr.To("/subscriptions/subscription/resourceGroups/" + *rgName + "/providers/Microsoft.Network/publicIPAddresses/testCluster-aservice1-IPv6"),
			},
		},
	})
	lb.Properties.BackendAddressPools = append(lb.Properties.BackendAddressPools, &armnetwork.BackendAddressPool{
		Name: ptr.To(*clusterName + ipv6Suffix),
	})
	lb.Properties.Probes = append(lb.Properties.Probes, &armnetwork.Probe{
		Name: ptr.To(*identifier + "-" + string(service.Spec.Ports[0].Protocol) +
			"-" + strconv.Itoa(int(service.Spec.Ports[0].Port)) + ipv6Suffix),
		Properties: &armnetwork.ProbePropertiesFormat{
			Port:              ptr.To(int32(10080)),
			Protocol:          to.Ptr(armnetwork.ProbeProtocolTCP),
			IntervalInSeconds: ptr.To(int32(5)),
			ProbeThreshold:    ptr.To(int32(2)),
		},
	})
	lb.Properties.LoadBalancingRules = append(lb.Properties.LoadBalancingRules, &armnetwork.LoadBalancingRule{
		Name: ptr.To(*identifier + "-" + string(service.Spec.Ports[0].Protocol) +
			"-" + strconv.Itoa(int(service.Spec.Ports[0].Port)) + ipv6Suffix),
		Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
			Protocol: to.Ptr(armnetwork.TransportProtocol(caser.String((strings.ToLower(string(service.Spec.Ports[0].Protocol)))))),
			FrontendIPConfiguration: &armnetwork.SubResource{
				ID: ptr.To("/subscriptions/subscription/resourceGroups/" + *rgName + "/providers/" +
					"Microsoft.Network/loadBalancers/" + *name + "/frontendIPConfigurations/aservice1-IPv6"),
			},
			BackendAddressPool: &armnetwork.SubResource{
				ID: ptr.To("/subscriptions/subscription/resourceGroups/" + *rgName + "/providers/" +
					"Microsoft.Network/loadBalancers/" + *name + "/backendAddressPools/" + *clusterName + ipv6Suffix),
			},
			LoadDistribution:     to.Ptr(armnetwork.LoadDistributionDefault),
			FrontendPort:         ptr.To(service.Spec.Ports[0].Port),
			BackendPort:          ptr.To(service.Spec.Ports[0].Port),
			EnableFloatingIP:     ptr.To(true),
			EnableTCPReset:       ptr.To(strings.EqualFold(lbSKU, "standard")),
			DisableOutboundSnat:  ptr.To(false),
			IdleTimeoutInMinutes: ptr.To(int32(4)),
			Probe: &armnetwork.SubResource{
				ID: ptr.To("/subscriptions/subscription/resourceGroups/" + *rgName + "/providers/Microsoft.Network/loadBalancers/" + *name + "/probes/aservice1-TCP-80-IPv6"),
			},
		},
	})
	return lb
}

func getTestLoadBalancerWithSharedPools(az *Cloud, internal bool) *armnetwork.LoadBalancer {
	lbName := testClusterName
	if internal {
		lbName += consts.InternalLoadBalancerNameSuffix
	}
	pools := []*armnetwork.BackendAddressPool{
		buildTestLoadBalancerBackendPoolWithIPs(testClusterName, []string{"10.0.0.4"}),
		buildTestLoadBalancerBackendPoolWithIPs(testClusterName+ipv6Suffix, []string{"fd00::4"}),
	}
	for _, pool := range pools {
		pool.ID = ptr.To(az.getBackendPoolID(lbName, *pool.Name))
	}
	return &armnetwork.LoadBalancer{
		Name:       &lbName,
		SKU:        &armnetwork.LoadBalancerSKU{Name: ptr.To(armnetwork.LoadBalancerSKUNameStandard)},
		Properties: &armnetwork.LoadBalancerPropertiesFormat{BackendAddressPools: pools},
	}
}

func addTestLocalServiceBackendPools(az *Cloud, lb *armnetwork.LoadBalancer, svc *v1.Service, families []v1.IPFamily, nodeIPv4, nodeIPv6 string) {
	for _, family := range families {
		name := getLocalServiceBackendPoolName(getServiceName(svc), family == v1.IPv6Protocol)
		id := az.getBackendPoolID(*lb.Name, name)
		if slices.ContainsFunc(lb.Properties.BackendAddressPools, func(p *armnetwork.BackendAddressPool) bool { return strings.EqualFold(*p.ID, id) }) {
			continue
		}
		nodeIP := nodeIPv4
		if family == v1.IPv6Protocol {
			nodeIP = nodeIPv6
		}
		pool := buildTestLoadBalancerBackendPoolWithIPs(name, []string{nodeIP})
		pool.ID = &id
		lb.Properties.BackendAddressPools = append(lb.Properties.BackendAddressPools, pool)
	}
}

func addTestLocalServiceToLB(t *testing.T, az *Cloud, lb *armnetwork.LoadBalancer, svc, frontendOwner *v1.Service, nodeIPv4, nodeIPv6 string) {
	t.Helper()
	addTestLocalServiceBackendPools(az, lb, svc, svc.Spec.IPFamilies, nodeIPv4, nodeIPv6)
	frontendNames := az.getFrontendIPConfigNames(frontendOwner)
	poolIDs := az.getBackendPoolIDsForService(svc, testClusterName, *lb.Name)
	for _, family := range svc.Spec.IPFamilies {
		isIPv6 := family == v1.IPv6Protocol
		name := frontendNames[isIPv6]
		id := az.getFrontendIPConfigID(*lb.Name, name)
		if !slices.ContainsFunc(lb.Properties.FrontendIPConfigurations, func(frontend *armnetwork.FrontendIPConfiguration) bool { return strings.EqualFold(*frontend.ID, id) }) {
			props := &armnetwork.FrontendIPConfigurationPropertiesFormat{}
			if requiresInternalLoadBalancer(frontendOwner) {
				ingress := frontendOwner.Status.LoadBalancer.Ingress
				i := slices.IndexFunc(ingress, func(addr v1.LoadBalancerIngress) bool { return netutils.IsIPv6String(addr.IP) == isIPv6 })
				if i < 0 {
					t.Fatalf("missing %s ingress IP for %s", family, getServiceName(frontendOwner))
				}
				props.PrivateIPAddress = ptr.To(ingress[i].IP)
				props.PrivateIPAddressVersion = ptr.To(armnetwork.IPVersion(family))
				props.Subnet = &armnetwork.Subnet{ID: ptr.To(rgprefix + "/providers/Microsoft.Network/virtualNetworks/vnet/subnets/subnet")}
			} else {
				props.PublicIPAddress = &armnetwork.PublicIPAddress{ID: ptr.To(fmt.Sprintf("%s/providers/Microsoft.Network/publicIPAddresses/%s-%s", rgprefix, testClusterName, name))}
			}
			lb.Properties.FrontendIPConfigurations = append(lb.Properties.FrontendIPConfigurations, &armnetwork.FrontendIPConfiguration{Name: &name, ID: &id, Properties: props})
		}
		for _, port := range svc.Spec.Ports {
			ruleName := az.getLoadBalancerRuleName(svc, port.Protocol, port.Port, isIPv6)
			probeID := az.getLoadBalancerProbeID(*lb.Name, ruleName)
			lb.Properties.Probes = append(lb.Properties.Probes, &armnetwork.Probe{Name: &ruleName, ID: &probeID})
			lb.Properties.LoadBalancingRules = append(lb.Properties.LoadBalancingRules, &armnetwork.LoadBalancingRule{
				Name: &ruleName,
				Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
					FrontendPort:            ptr.To(port.Port),
					FrontendIPConfiguration: &armnetwork.SubResource{ID: &id},
					BackendAddressPool:      &armnetwork.SubResource{ID: ptr.To(poolIDs[isIPv6])},
					Probe:                   &armnetwork.SubResource{ID: &probeID},
				},
			})
		}
	}
}

func TestReconcileLoadBalancerRemovesBackendPoolsWhenLocalServiceIsDeleted(t *testing.T) {
	const (
		local = v1.ServiceExternalTrafficPolicyLocal
		ipv4  = v1.IPv4Protocol
		ipv6  = v1.IPv6Protocol
	)
	k8sFx := fixture.NewFixture().Kubernetes()
	port80 := v1.ServicePort{Protocol: v1.ProtocolTCP, Port: 80}
	port81 := v1.ServicePort{Protocol: v1.ProtocolTCP, Port: 81}
	for _, tc := range []struct {
		desc                      string
		serviceToDelete           v1.Service
		survivingService          v1.Service
		sharedFrontend            bool
		outboundPoolName          string
		preconfigureExternalPools bool
		remainingPoolFamilies     []v1.IPFamily
		lbUpdateErr               error
	}{
		{
			desc: "removes both pools of the deleted dual-stack Service and keeps the surviving Service's pools",
			serviceToDelete: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service1").WithUID("service1").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port80).Build(),
			survivingService: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service2").WithUID("service2").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port81).Build(),
		},
		{
			desc: "removes the IPv4-only Service's pool and keeps the dual-stack Service's pools",
			serviceToDelete: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service1").WithUID("service1").
				WithIPFamilies(ipv4).WithExternalTrafficPolicy(local).WithPorts(port80).Build(),
			survivingService: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service2").WithUID("service2").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port81).Build(),
		},
		{
			desc: "removes the IPv6-only Service's pool and keeps the dual-stack Service's pools",
			serviceToDelete: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service1").WithUID("service1").
				WithIPFamilies(ipv6).WithExternalTrafficPolicy(local).WithPorts(port80).Build(),
			survivingService: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service2").WithUID("service2").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port81).Build(),
		},
		{
			desc: "removes both pools of the deleted dual-stack Service from the internal LB",
			serviceToDelete: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service1").WithUID("service1").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port80).
				WithInternalEnabled().WithIngressIPs([]string{"10.0.0.100", "fd00::100"}).Build(),
			survivingService: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service2").WithUID("service2").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port81).
				WithInternalEnabled().WithIngressIPs([]string{"10.0.0.101", "fd00::101"}).Build(),
		},
		{
			desc: "removes both pools from the internal LB when only external backend pools are preconfigured",
			serviceToDelete: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service1").WithUID("service1").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port80).
				WithInternalEnabled().WithIngressIPs([]string{"10.0.0.100", "fd00::100"}).Build(),
			survivingService: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service2").WithUID("service2").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port81).
				WithInternalEnabled().WithIngressIPs([]string{"10.0.0.101", "fd00::101"}).Build(),
			preconfigureExternalPools: true,
		},
		{
			desc: "keeps the preconfigured external backend pools but removes the deleted Service's frontends, rules and probes",
			serviceToDelete: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service1").WithUID("service1").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port80).Build(),
			survivingService: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service2").WithUID("service2").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port81).Build(),
			preconfigureExternalPools: true,
		},
		{
			desc: "removes the deleted Service's pools but keeps the shared frontends",
			serviceToDelete: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service1").WithUID("service1").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port80).Build(),
			survivingService: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service2").WithUID("service2").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port81).Build(),
			sharedFrontend: true,
		},
		{
			desc: "deleting local-service keeps the IPv4 pool for local-service-ipv6",
			serviceToDelete: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("local-service").WithUID("service1").
				WithIPFamilies(ipv4).WithExternalTrafficPolicy(local).WithPorts(port80).Build(),
			survivingService: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("local-service-ipv6").WithUID("service2").
				WithIPFamilies(ipv4).WithExternalTrafficPolicy(local).WithPorts(port81).Build(),
		},
		{
			desc: "deleting local-service-ipv6 removes its IPv4 pool and keeps the pool for local-service",
			serviceToDelete: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("local-service-ipv6").WithUID("service1").
				WithIPFamilies(ipv4).WithExternalTrafficPolicy(local).WithPorts(port80).Build(),
			survivingService: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("local-service").WithUID("service2").
				WithIPFamilies(ipv4).WithExternalTrafficPolicy(local).WithPorts(port81).Build(),
		},
		{
			desc: "keeps the pool used by the surviving Service's rule when pool names collide",
			serviceToDelete: k8sFx.Service().WithNamespace("ns-a").WithName("svc").WithUID("service1").
				WithIPFamilies(ipv4).WithExternalTrafficPolicy(local).WithPorts(port80).Build(),
			survivingService: k8sFx.Service().WithNamespace("ns").WithName("a-svc").WithUID("service2").
				WithIPFamilies(ipv4).WithExternalTrafficPolicy(local).WithPorts(port81).Build(),
		},
		{
			desc: "keeps the shared IPv6 pool when it matches the deleted Service's IPv4 pool",
			serviceToDelete: k8sFx.Service().WithNamespace(strings.ToLower(testClusterName)).WithName("ipv6").WithUID("service1").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port80).Build(),
			survivingService: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service2").WithUID("service2").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port81).Build(),
		},
		{
			desc: "removes the Service's stale IPv6 pool but keeps the outbound pool matching its IPv4 pool name",
			serviceToDelete: k8sFx.Service().WithNamespace("aksoutboundbackendpool").WithName("ipv6").WithUID("service1").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).Build(),
			survivingService: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service2").WithUID("service2").
				WithIPFamilies(ipv6).WithExternalTrafficPolicy(local).WithPorts(port81).Build(),
			outboundPoolName:      "aksOutboundBackendPool-ipv6",
			remainingPoolFamilies: []v1.IPFamily{ipv6},
		},
		{
			desc: "removes both pools when the deleted Service's frontends, rules and probes are already gone",
			serviceToDelete: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service1").WithUID("service1").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).Build(),
			survivingService: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service2").WithUID("service2").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port81).Build(),
			remainingPoolFamilies: []v1.IPFamily{ipv4, ipv6},
		},
		{
			desc: "removes the remaining IPv4 pool of a dual-stack Service",
			serviceToDelete: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service1").WithUID("service1").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).Build(),
			survivingService: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service2").WithUID("service2").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port81).Build(),
			remainingPoolFamilies: []v1.IPFamily{ipv4},
		},
		{
			desc: "removes the remaining IPv6 pool of a dual-stack Service",
			serviceToDelete: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service1").WithUID("service1").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).Build(),
			survivingService: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service2").WithUID("service2").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port81).Build(),
			remainingPoolFamilies: []v1.IPFamily{ipv6},
		},
		{
			desc: "returns the LB update error",
			serviceToDelete: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service1").WithUID("service1").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port80).Build(),
			survivingService: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service2").WithUID("service2").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port81).Build(),
			lbUpdateErr: errors.New("api error"),
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			serviceToDelete, survivingService := &tc.serviceToDelete, &tc.survivingService
			az := GetTestCloud(gomock.NewController(t))
			az.LoadBalancerSKU = consts.LoadBalancerSKUStandard
			az.LoadBalancerBackendPoolConfigurationType = consts.LoadBalancerBackendPoolConfigurationTypeNodeIP
			az.MultipleStandardLoadBalancerConfigurations = []config.MultipleStandardLoadBalancerConfiguration{{Name: testClusterName}}
			az.multipleStandardLoadBalancerConfigurationsSynced = true

			lb := getTestLoadBalancerWithSharedPools(az, requiresInternalLoadBalancer(survivingService))
			frontendOwner := survivingService
			if tc.sharedFrontend {
				frontendOwner = serviceToDelete
			}
			addTestLocalServiceToLB(t, az, lb, survivingService, frontendOwner, "10.0.0.5", "fd00::5")
			if tc.preconfigureExternalPools {
				az.PreConfiguredBackendPoolLoadBalancerTypes = consts.PreConfiguredBackendPoolLoadBalancerTypesExternal
				if !requiresInternalLoadBalancer(serviceToDelete) {
					addTestLocalServiceBackendPools(az, lb, serviceToDelete, serviceToDelete.Spec.IPFamilies, "10.0.0.23", "fd00::23")
				}
			}
			if tc.outboundPoolName != "" {
				poolID := az.getBackendPoolID(*lb.Name, tc.outboundPoolName)
				lb.Properties.BackendAddressPools = append(lb.Properties.BackendAddressPools, &armnetwork.BackendAddressPool{
					Name: ptr.To(tc.outboundPoolName), ID: &poolID,
				})
				lb.Properties.OutboundRules = []*armnetwork.OutboundRule{{
					Name: ptr.To("aksOutboundRule-ipv6"),
					Properties: &armnetwork.OutboundRulePropertiesFormat{
						BackendAddressPool:       &armnetwork.SubResource{ID: &poolID},
						FrontendIPConfigurations: []*armnetwork.SubResource{{ID: lb.Properties.FrontendIPConfigurations[0].ID}},
						Protocol:                 ptr.To(armnetwork.LoadBalancerOutboundRuleProtocolAll),
					},
				}}
			}
			expectedLBProperties := deepcopy.Copy(lb.Properties).(*armnetwork.LoadBalancerPropertiesFormat)

			if tc.remainingPoolFamilies == nil {
				addTestLocalServiceToLB(t, az, lb, serviceToDelete, serviceToDelete, "10.0.0.4", "fd00::4")
			} else {
				addTestLocalServiceBackendPools(az, lb, serviceToDelete, tc.remainingPoolFamilies, "10.0.0.4", "fd00::4")
			}

			lbClient := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
			lbClient.EXPECT().List(gomock.Any(), "rg").DoAndReturn(func(context.Context, string) ([]*armnetwork.LoadBalancer, error) {
				return []*armnetwork.LoadBalancer{lb}, nil
			}).AnyTimes()
			az.NetworkClientFactory.GetPublicIPAddressClient().(*mock_publicipaddressclient.MockInterface).
				EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()
			az.plsRepo.(*privatelinkservice.MockRepository).EXPECT().
				Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(&armnetwork.PrivateLinkService{ID: ptr.To(consts.PrivateLinkServiceNotExistID)}, nil).AnyTimes()

			lbClient.EXPECT().CreateOrUpdate(gomock.Any(), "rg", *lb.Name, gomock.Any()).
				DoAndReturn(func(_ context.Context, _, _ string, updatedLB armnetwork.LoadBalancer) (*armnetwork.LoadBalancer, error) {
					assert.Equal(t, expectedLBProperties, updatedLB.Properties)
					poolIDs := utilsets.NewString()
					for _, pool := range updatedLB.Properties.BackendAddressPools {
						poolIDs.Insert(*pool.ID)
					}
					for _, rule := range updatedLB.Properties.LoadBalancingRules {
						id := *rule.Properties.BackendAddressPool.ID
						assert.True(t, poolIDs.Has(id), "missing backend pool %s for rule %s", id, *rule.Name)
					}
					if tc.lbUpdateErr != nil {
						return nil, tc.lbUpdateErr
					}
					lb = &updatedLB
					return lb, nil
				}).Times(1)
			if tc.lbUpdateErr == nil {
				lbClient.EXPECT().Get(gomock.Any(), "rg", *lb.Name, gomock.Any()).
					DoAndReturn(func(context.Context, string, string, *string) (*armnetwork.LoadBalancer, error) {
						return lb, nil
					}).AnyTimes()
			}

			reconciledLB, needRetry, err := az.reconcileLoadBalancer(context.Background(), testClusterName, serviceToDelete, nil, false)
			assert.False(t, needRetry)
			if tc.lbUpdateErr != nil {
				assert.ErrorIs(t, err, tc.lbUpdateErr)
				return
			}
			if !assert.NoError(t, err) {
				return
			}
			assert.Equal(t, expectedLBProperties, reconciledLB.Properties)

			// Repeating deletion must not issue another LB update.
			_, needRetry, err = az.reconcileLoadBalancer(context.Background(), testClusterName, serviceToDelete, nil, false)
			assert.NoError(t, err)
			assert.False(t, needRetry)
		})
	}
}

func TestReconcileLoadBalancerFlippedCleanupPreservesCurrentLoadBalancer(t *testing.T) {
	const (
		local = v1.ServiceExternalTrafficPolicyLocal
		ipv4  = v1.IPv4Protocol
		ipv6  = v1.IPv6Protocol
	)
	k8sFx := fixture.NewFixture().Kubernetes()
	port80 := v1.ServicePort{Protocol: v1.ProtocolTCP, Port: 80}
	port81 := v1.ServicePort{Protocol: v1.ProtocolTCP, Port: 81}
	for _, tc := range []struct {
		desc                 string
		currentService       v1.Service
		remainingService     v1.Service
		hasStaleServicePools bool
	}{
		{
			desc: "leaves both LBs unchanged when the internal LB has no stale pools",
			currentService: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service1").WithUID("service1").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port80).Build(),
			remainingService: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service2").WithUID("service2").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port81).
				WithInternalEnabled().WithIngressIPs([]string{"10.0.0.101", "fd00::101"}).Build(),
		},
		{
			desc: "removes only the current Service's stale pools from the internal LB",
			currentService: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service1").WithUID("service1").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port80).Build(),
			remainingService: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service2").WithUID("service2").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port81).
				WithInternalEnabled().WithIngressIPs([]string{"10.0.0.101", "fd00::101"}).Build(),
			hasStaleServicePools: true,
		},
		{
			desc: "leaves both LBs unchanged when the external LB has no stale pools",
			currentService: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service1").WithUID("service1").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port80).
				WithInternalEnabled().WithIngressIPs([]string{"10.0.0.100", "fd00::100"}).Build(),
			remainingService: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service2").WithUID("service2").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port81).Build(),
		},
		{
			desc: "removes only the current Service's stale pools from the external LB",
			currentService: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service1").WithUID("service1").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port80).
				WithInternalEnabled().WithIngressIPs([]string{"10.0.0.100", "fd00::100"}).Build(),
			remainingService: k8sFx.Service().WithNamespace(v1.NamespaceDefault).WithName("service2").WithUID("service2").
				WithIPFamilies(ipv4, ipv6).WithExternalTrafficPolicy(local).WithPorts(port81).Build(),
			hasStaleServicePools: true,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			currentService, remainingService := &tc.currentService, &tc.remainingService
			az := GetTestCloud(gomock.NewController(t))
			az.LoadBalancerSKU = consts.LoadBalancerSKUStandard
			az.LoadBalancerBackendPoolConfigurationType = consts.LoadBalancerBackendPoolConfigurationTypeNodeIP
			az.MultipleStandardLoadBalancerConfigurations = []config.MultipleStandardLoadBalancerConfiguration{{
				Name: testClusterName,
				MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
					ActiveServices: utilsets.NewString(getServiceName(currentService), getServiceName(remainingService)),
				},
			}}
			az.multipleStandardLoadBalancerConfigurationsSynced = true

			expectedCurrentLB := getTestLoadBalancerWithSharedPools(az, requiresInternalLoadBalancer(currentService))
			addTestLocalServiceToLB(t, az, expectedCurrentLB, currentService, currentService, "10.0.0.4", "fd00::4")
			expectedLBToCleanUp := getTestLoadBalancerWithSharedPools(az, requiresInternalLoadBalancer(remainingService))
			addTestLocalServiceToLB(t, az, expectedLBToCleanUp, remainingService, remainingService, "10.0.0.5", "fd00::5")

			currentLB := deepcopy.Copy(expectedCurrentLB).(*armnetwork.LoadBalancer)
			lbToCleanUp := deepcopy.Copy(expectedLBToCleanUp).(*armnetwork.LoadBalancer)
			if tc.hasStaleServicePools {
				addTestLocalServiceBackendPools(az, lbToCleanUp, currentService, currentService.Spec.IPFamilies, "10.0.0.4", "fd00::4")
			}

			lbClient := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
			lbClient.EXPECT().List(gomock.Any(), "rg").Return([]*armnetwork.LoadBalancer{currentLB, lbToCleanUp}, nil).AnyTimes()
			az.NetworkClientFactory.GetPublicIPAddressClient().(*mock_publicipaddressclient.MockInterface).
				EXPECT().List(gomock.Any(), "rg").Return(nil, nil).AnyTimes()
			if tc.hasStaleServicePools {
				lbClient.EXPECT().CreateOrUpdate(gomock.Any(), "rg", *lbToCleanUp.Name, gomock.Any()).
					DoAndReturn(func(_ context.Context, _, _ string, updatedLB armnetwork.LoadBalancer) (*armnetwork.LoadBalancer, error) {
						assert.Equal(t, expectedLBToCleanUp, &updatedLB)
						lbToCleanUp = &updatedLB
						return lbToCleanUp, nil
					}).Times(1)
				lbClient.EXPECT().Get(gomock.Any(), "rg", *lbToCleanUp.Name, gomock.Any()).
					DoAndReturn(func(context.Context, string, string, *string) (*armnetwork.LoadBalancer, error) {
						return lbToCleanUp, nil
					}).Times(1)
			}

			reconciledLB, needRetry, err := az.reconcileLoadBalancer(context.Background(), testClusterName, flipServiceInternalAnnotation(currentService), nil, false)
			if !assert.NoError(t, err) {
				return
			}
			assert.False(t, needRetry)
			assert.Equal(t, expectedCurrentLB, currentLB)
			assert.Equal(t, expectedLBToCleanUp, reconciledLB)
			activeServices := az.MultipleStandardLoadBalancerConfigurations[0].ActiveServices
			assert.True(t, activeServices.Has(getServiceName(currentService)))
			assert.True(t, activeServices.Has(getServiceName(remainingService)))
		})
	}
}

func TestReconcileLoadBalancerCommon(t *testing.T) {
	const (
		ipv4           = "1.2.3.4"
		externalIPv6   = "2603:1030::eef0"
		internalIPv6   = "fd00::eef0"
		tcp80Name      = "aservice1-TCP-80"
		localProbeName = "aservice1-TCP-10081"
	)

	k8sFx := fixture.NewFixture().Kubernetes()
	udp80 := v1.ServicePort{Name: "port-udp-80", Protocol: v1.ProtocolUDP, Port: 80, NodePort: getBackendPort(80)}

	externalService := k8sFx.Service().
		WithNamespace(metav1.NamespaceDefault).
		WithName("service1").
		WithUID("service1").
		WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
		WithPorts(k8sFx.TCPPort(80)).
		WithLoadBalancerIP(v1.IPv4Protocol, ipv4).
		WithLoadBalancerIP(v1.IPv6Protocol, externalIPv6).
		Build()
	basicLb1 := getTestLoadBalancerDualStack(ptr.To("testCluster"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), externalService, "Basic")

	otherService := k8sFx.Service().
		WithNamespace(metav1.NamespaceDefault).
		WithName("test1").
		WithUID("test1").
		WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
		WithPorts(k8sFx.TCPPort(80)).
		WithLoadBalancerIP(v1.IPv4Protocol, ipv4).
		WithLoadBalancerIP(v1.IPv6Protocol, externalIPv6).
		Build()
	basicLb2 := getTestLoadBalancerDualStack(ptr.To("lb1"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("bservice1"), otherService, "Basic")
	basicLb2.Name = to.Ptr("testCluster")
	basicLb2.Properties.FrontendIPConfigurations = []*armnetwork.FrontendIPConfiguration{
		{
			Name: ptr.To("bservice1"),
			ID:   ptr.To("bservice1"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-bservice1")},
			},
		},
		{
			Name: ptr.To("bservice1-IPv6"),
			ID:   ptr.To("bservice1-IPv6"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("testCluster-bservice1-IPv6")},
			},
		},
	}

	modifiedLbs := make([]*armnetwork.LoadBalancer, 2)
	for i := range modifiedLbs {
		modifiedLbs[i] = getTestLoadBalancerDualStack(ptr.To("testCluster"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), externalService, "Basic")
		modifiedLbs[i].Properties.FrontendIPConfigurations = []*armnetwork.FrontendIPConfiguration{
			{
				Name: ptr.To("aservice1"),
				ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/testCluster/frontendIPConfigurations/aservice1"),
				Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
					PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-aservice1")},
				},
			},
			{
				Name: ptr.To("bservice1"),
				ID:   ptr.To("bservice1"),
				Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
					PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-bservice1")},
				},
			},
			{
				Name: ptr.To("aservice1-IPv6"),
				ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/testCluster/frontendIPConfigurations/aservice1-IPv6"),
				Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
					PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-aservice1-IPv6")},
				},
			},
			{
				Name: ptr.To("bservice1-IPv6"),
				ID:   ptr.To("bservice1-IPv6"),
				Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
					PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-bservice1-IPv6")},
				},
			},
		}
		modifiedLbs[i].Properties.Probes = []*armnetwork.Probe{
			{
				Name: ptr.To(tcp80Name),
				Properties: &armnetwork.ProbePropertiesFormat{
					Port: ptr.To(int32(10080)),
				},
			},
			{
				Name: ptr.To(tcp80Name),
				Properties: &armnetwork.ProbePropertiesFormat{
					Port: ptr.To(int32(10081)),
				},
			},
			{
				Name: ptr.To(tcp80Name + ipv6Suffix),
				Properties: &armnetwork.ProbePropertiesFormat{
					Port: ptr.To(int32(10080)),
				},
			},
			{
				Name: ptr.To(tcp80Name + ipv6Suffix),
				Properties: &armnetwork.ProbePropertiesFormat{
					Port: ptr.To(int32(10081)),
				},
			},
		}
	}
	expectedLb1 := getTestLoadBalancerDualStack(ptr.To("testCluster"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), externalService, "Basic")
	expectedLb1.Properties.FrontendIPConfigurations = []*armnetwork.FrontendIPConfiguration{
		{
			Name: ptr.To("aservice1"),
			ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/testCluster/frontendIPConfigurations/aservice1"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-aservice1")},
			},
		},
		{
			Name: ptr.To("bservice1"),
			ID:   ptr.To("bservice1"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-bservice1")},
			},
		},
		{
			Name: ptr.To("aservice1-IPv6"),
			ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/testCluster/frontendIPConfigurations/aservice1-IPv6"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-aservice1-IPv6")},
			},
		},
		{
			Name: ptr.To("bservice1-IPv6"),
			ID:   ptr.To("bservice1-IPv6"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-bservice1-IPv6")},
			},
		},
	}

	existingSLB := getTestLoadBalancerDualStack(ptr.To("testCluster"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), externalService, "Standard")
	existingSLB.Properties.FrontendIPConfigurations = []*armnetwork.FrontendIPConfiguration{
		{
			Name: ptr.To("aservice1"),
			ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/testCluster/frontendIPConfigurations/aservice1"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-aservice1")},
			},
		},
		{
			Name: ptr.To("bservice1"),
			ID:   ptr.To("bservice1"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-bservice1")},
			},
		},
		{
			Name: ptr.To("aservice1-IPv6"),
			ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/testCluster/frontendIPConfigurations/aservice1-IPv6"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-aservice1-IPv6")},
			},
		},
		{
			Name: ptr.To("bservice1-IPv6"),
			ID:   ptr.To("bservice1-IPv6"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-bservice1-IPv6")},
			},
		},
	}
	existingSLB.Properties.Probes = []*armnetwork.Probe{
		{
			Name: ptr.To(tcp80Name),
			Properties: &armnetwork.ProbePropertiesFormat{
				Port: ptr.To(int32(10080)),
			},
		},
		{
			Name: ptr.To(tcp80Name),
			Properties: &armnetwork.ProbePropertiesFormat{
				Port: ptr.To(int32(10081)),
			},
		},
		{
			Name: ptr.To(tcp80Name + ipv6Suffix),
			Properties: &armnetwork.ProbePropertiesFormat{
				Port: ptr.To(int32(10080)),
			},
		},
		{
			Name: ptr.To(tcp80Name + ipv6Suffix),
			Properties: &armnetwork.ProbePropertiesFormat{
				Port: ptr.To(int32(10081)),
			},
		},
	}

	expectedSLb := getTestLoadBalancerDualStack(ptr.To("testCluster"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), externalService, "Standard")
	(expectedSLb.Properties.LoadBalancingRules)[0].Properties.DisableOutboundSnat = to.Ptr(true)
	(expectedSLb.Properties.LoadBalancingRules)[0].Properties.EnableTCPReset = to.Ptr(true)
	(expectedSLb.Properties.LoadBalancingRules)[0].Properties.IdleTimeoutInMinutes = to.Ptr(int32(4))
	(expectedSLb.Properties.LoadBalancingRules)[1].Properties.DisableOutboundSnat = to.Ptr(true)
	(expectedSLb.Properties.LoadBalancingRules)[1].Properties.EnableTCPReset = to.Ptr(true)
	(expectedSLb.Properties.LoadBalancingRules)[1].Properties.IdleTimeoutInMinutes = to.Ptr(int32(4))
	expectedSLb.Properties.FrontendIPConfigurations = []*armnetwork.FrontendIPConfiguration{
		{
			Name: ptr.To("aservice1"),
			ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/testCluster/frontendIPConfigurations/aservice1"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-aservice1")},
			},
		},
		{
			Name: ptr.To("bservice1"),
			ID:   ptr.To("bservice1"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-bservice1")},
			},
		},
		{
			Name: ptr.To("aservice1-IPv6"),
			ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/testCluster/frontendIPConfigurations/aservice1-IPv6"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-aservice1-IPv6")},
			},
		},
		{
			Name: ptr.To("bservice1-IPv6"),
			ID:   ptr.To("bservice1-IPv6"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-bservice1-IPv6")},
			},
		},
	}

	slb5 := getTestLoadBalancerDualStack(ptr.To("testCluster"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), externalService, "Standard")
	slb5.Properties.FrontendIPConfigurations = []*armnetwork.FrontendIPConfiguration{
		{
			Name: ptr.To("aservice1"),
			ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/testCluster/frontendIPConfigurations/aservice1"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-aservice1")},
			},
		},
		{
			Name: ptr.To("bservice1"),
			ID:   ptr.To("bservice1"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-bservice1")},
			},
		},
		{
			Name: ptr.To("aservice1-IPv6"),
			ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/testCluster/frontendIPConfigurations/aservice1-IPv6"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-aservice1-IPv6")},
			},
		},
		{
			Name: ptr.To("bservice1-IPv6"),
			ID:   ptr.To("bservice1-IPv6"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-bservice1-IPv6")},
			},
		},
	}
	slb5.Properties.Probes = []*armnetwork.Probe{
		{
			Name: ptr.To(tcp80Name),
			Properties: &armnetwork.ProbePropertiesFormat{
				Port: ptr.To(int32(10080)),
			},
		},
		{
			Name: ptr.To(tcp80Name),
			Properties: &armnetwork.ProbePropertiesFormat{
				Port: ptr.To(int32(10081)),
			},
		},
		{
			Name: ptr.To(tcp80Name + ipv6Suffix),
			Properties: &armnetwork.ProbePropertiesFormat{
				Port: ptr.To(int32(10080)),
			},
		},
		{
			Name: ptr.To(tcp80Name + ipv6Suffix),
			Properties: &armnetwork.ProbePropertiesFormat{
				Port: ptr.To(int32(10081)),
			},
		},
	}

	// change to false to test that reconciliation will fix it (despite the fact that disable-tcp-reset was removed in 1.20)
	(slb5.Properties.LoadBalancingRules)[0].Properties.EnableTCPReset = to.Ptr(false)
	(slb5.Properties.LoadBalancingRules)[1].Properties.EnableTCPReset = to.Ptr(false)

	expectedSLb5 := getTestLoadBalancerDualStack(ptr.To("testCluster"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), externalService, "Standard")
	(expectedSLb5.Properties.LoadBalancingRules)[0].Properties.DisableOutboundSnat = ptr.To(true)
	(expectedSLb5.Properties.LoadBalancingRules)[0].Properties.IdleTimeoutInMinutes = ptr.To(int32(4))
	(expectedSLb5.Properties.LoadBalancingRules)[1].Properties.DisableOutboundSnat = ptr.To(true)
	(expectedSLb5.Properties.LoadBalancingRules)[1].Properties.IdleTimeoutInMinutes = ptr.To(int32(4))
	expectedSLb5.Properties.FrontendIPConfigurations = []*armnetwork.FrontendIPConfiguration{
		{
			Name: ptr.To("aservice1"),
			ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/testCluster/frontendIPConfigurations/aservice1"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-aservice1")},
			},
		},
		{
			Name: ptr.To("bservice1"),
			ID:   ptr.To("bservice1"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-bservice1")},
			},
		},
		{
			Name: ptr.To("aservice1-IPv6"),
			ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/testCluster/frontendIPConfigurations/aservice1-IPv6"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-aservice1-IPv6")},
			},
		},
		{
			Name: ptr.To("bservice1-IPv6"),
			ID:   ptr.To("bservice1-IPv6"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-bservice1-IPv6")},
			},
		},
	}

	udpService := k8sFx.Service().
		WithNamespace(metav1.NamespaceDefault).
		WithName("service1").
		WithUID("service1").
		WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
		WithPorts(udp80).
		WithLoadBalancerIP(v1.IPv4Protocol, ipv4).
		WithLoadBalancerIP(v1.IPv6Protocol, externalIPv6).
		Build()
	lb6 := getTestLoadBalancerDualStack(ptr.To("testCluster"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), udpService, "basic")
	lb6.Properties.FrontendIPConfigurations = []*armnetwork.FrontendIPConfiguration{}
	lb6.Properties.Probes = []*armnetwork.Probe{}
	expectedLB6 := getTestLoadBalancerDualStack(ptr.To("testCluster"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), udpService, "basic")
	expectedLB6.Properties.Probes = []*armnetwork.Probe{}
	(expectedLB6.Properties.LoadBalancingRules)[0].Properties.Probe = nil
	(expectedLB6.Properties.LoadBalancingRules)[0].Properties.EnableTCPReset = nil
	(expectedLB6.Properties.LoadBalancingRules)[1].Properties.Probe = nil
	(expectedLB6.Properties.LoadBalancingRules)[1].Properties.EnableTCPReset = nil
	expectedLB6.Properties.FrontendIPConfigurations = []*armnetwork.FrontendIPConfiguration{
		{
			Name: ptr.To("aservice1"),
			ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/testCluster/frontendIPConfigurations/aservice1"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-aservice1")},
			},
		},
		{
			Name: ptr.To("aservice1-IPv6"),
			ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/testCluster/frontendIPConfigurations/aservice1-IPv6"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-aservice1-IPv6")},
			},
		},
	}

	localUDPService := k8sFx.Service().
		WithNamespace(metav1.NamespaceDefault).
		WithName("service1").
		WithUID("service1").
		WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
		WithPorts(udp80).
		WithHealthCheckNodePort(10081).
		WithExternalTrafficPolicy(v1.ServiceExternalTrafficPolicyLocal).
		WithLoadBalancerIP(v1.IPv4Protocol, ipv4).
		WithLoadBalancerIP(v1.IPv6Protocol, externalIPv6).
		Build()
	lb7 := getTestLoadBalancerDualStack(ptr.To("testCluster"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), localUDPService, "basic")
	lb7.Properties.FrontendIPConfigurations = []*armnetwork.FrontendIPConfiguration{}
	lb7.Properties.Probes = []*armnetwork.Probe{}
	expectedLB7 := getTestLoadBalancerDualStack(ptr.To("testCluster"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), localUDPService, "basic")
	(expectedLB7.Properties.LoadBalancingRules)[0].Properties.Probe = &armnetwork.SubResource{
		ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/testCluster/probes/aservice1-TCP-10081"),
	}
	(expectedLB7.Properties.LoadBalancingRules)[1].Properties.Probe = &armnetwork.SubResource{
		ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/testCluster/probes/aservice1-TCP-10081-IPv6"),
	}
	(expectedLB7.Properties.LoadBalancingRules)[0].Properties.EnableTCPReset = nil
	(lb7.Properties.LoadBalancingRules)[0].Properties.DisableOutboundSnat = ptr.To(true)
	(expectedLB7.Properties.LoadBalancingRules)[1].Properties.EnableTCPReset = nil
	(lb7.Properties.LoadBalancingRules)[1].Properties.DisableOutboundSnat = ptr.To(true)
	expectedLB7.Properties.FrontendIPConfigurations = []*armnetwork.FrontendIPConfiguration{
		{
			Name: ptr.To("aservice1"),
			ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/testCluster/frontendIPConfigurations/aservice1"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-aservice1")},
			},
		},
		{
			Name: ptr.To("aservice1-IPv6"),
			ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/testCluster/frontendIPConfigurations/aservice1-IPv6"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-aservice1-IPv6")},
			},
		},
	}
	expectedLB7.Properties.Probes = []*armnetwork.Probe{
		{
			Name: ptr.To(localProbeName),
			Properties: &armnetwork.ProbePropertiesFormat{
				Port:              ptr.To(int32(10081)),
				RequestPath:       ptr.To("/healthz"),
				Protocol:          to.Ptr(armnetwork.ProbeProtocolHTTP),
				IntervalInSeconds: ptr.To(int32(5)),
				ProbeThreshold:    ptr.To(int32(2)),
			},
		},
		{
			Name: ptr.To(localProbeName + ipv6Suffix),
			Properties: &armnetwork.ProbePropertiesFormat{
				Port:              ptr.To(int32(10081)),
				RequestPath:       ptr.To("/healthz"),
				Protocol:          to.Ptr(armnetwork.ProbeProtocolHTTP),
				IntervalInSeconds: ptr.To(int32(5)),
				ProbeThreshold:    ptr.To(int32(2)),
			},
		},
	}

	lb8 := getTestLoadBalancerDualStack(ptr.To("testCluster"), ptr.To("anotherRG"), ptr.To("testCluster"), ptr.To("aservice1"), externalService, "Standard")
	lb8.Properties.FrontendIPConfigurations = []*armnetwork.FrontendIPConfiguration{}
	lb8.Properties.Probes = []*armnetwork.Probe{}
	expectedLB8 := getTestLoadBalancerDualStack(ptr.To("testCluster"), ptr.To("anotherRG"), ptr.To("testCluster"), ptr.To("aservice1"), externalService, "Standard")
	(expectedLB8.Properties.LoadBalancingRules)[0].Properties.DisableOutboundSnat = ptr.To(false)
	(expectedLB8.Properties.LoadBalancingRules)[1].Properties.DisableOutboundSnat = ptr.To(false)
	expectedLB8.Properties.FrontendIPConfigurations = []*armnetwork.FrontendIPConfiguration{
		{
			Name: ptr.To("aservice1"),
			ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/testCluster/frontendIPConfigurations/aservice1"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-aservice1")},
			},
		},
		{
			Name: ptr.To("aservice1-IPv6"),
			ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/testCluster/frontendIPConfigurations/aservice1-IPv6"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-aservice1-IPv6")},
			},
		},
	}
	expectedLB8.Properties.Probes = []*armnetwork.Probe{
		{
			Name: ptr.To(tcp80Name),
			Properties: &armnetwork.ProbePropertiesFormat{
				Port:              ptr.To(int32(10080)),
				Protocol:          to.Ptr(armnetwork.ProbeProtocolTCP),
				IntervalInSeconds: ptr.To(int32(5)),
				ProbeThreshold:    ptr.To(int32(2)),
			},
		},
		{
			Name: ptr.To(tcp80Name + ipv6Suffix),
			Properties: &armnetwork.ProbePropertiesFormat{
				Port:              ptr.To(int32(10080)),
				Protocol:          to.Ptr(armnetwork.ProbeProtocolTCP),
				IntervalInSeconds: ptr.To(int32(5)),
				ProbeThreshold:    ptr.To(int32(2)),
			},
		},
	}

	// Helper to convert external LB frontend configs to internal LB configs.
	convertToInternalLB := func(lb *armnetwork.LoadBalancer, service v1.Service) {
		for _, fipConfig := range lb.Properties.FrontendIPConfigurations {
			fipConfig.Properties.PublicIPAddress = nil
			fipConfig.Properties.PrivateIPAllocationMethod = to.Ptr(armnetwork.IPAllocationMethodStatic)
			fipConfig.Properties.Subnet = &armnetwork.Subnet{
				ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet/subnets/subnet"),
				Name: ptr.To("subnet"),
			}
			fipConfig.Zones = []*string{ptr.To("1"), ptr.To("2"), ptr.To("3")}
			if strings.HasSuffix(ptr.Deref(fipConfig.Name, ""), ipv6Suffix) {
				fipConfig.Properties.PrivateIPAddress = ptr.To(internalIPv6)
				fipConfig.Properties.PrivateIPAddressVersion = to.Ptr(armnetwork.IPVersionIPv6)
			} else {
				fipConfig.Properties.PrivateIPAddress = ptr.To(ipv4)
			}
		}
		if len(lb.Properties.LoadBalancingRules) >= 2 {
			lb.Properties.LoadBalancingRules[1].Properties.EnableFloatingIP = ptr.To(false)
			lb.Properties.LoadBalancingRules[1].Properties.BackendPort = ptr.To(service.Spec.Ports[0].NodePort)
		}
	}

	internalService := k8sFx.Service().
		WithNamespace(metav1.NamespaceDefault).
		WithName("service1").
		WithUID("service1").
		WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
		WithPorts(k8sFx.TCPPort(80)).
		WithInternalEnabled().
		WithLoadBalancerIP(v1.IPv4Protocol, ipv4).
		WithLoadBalancerIP(v1.IPv6Protocol, internalIPv6).
		Build()

	// External LB with no frontend configs.
	externalLBEmptyFrontend := getTestLoadBalancerDualStack(ptr.To("testCluster"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), externalService, "Standard")
	externalLBEmptyFrontend.Properties.FrontendIPConfigurations = []*armnetwork.FrontendIPConfiguration{}
	expectedExternalLBNewFrontend := getTestLoadBalancerDualStack(ptr.To("testCluster"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), externalService, "Standard")

	// External LB with other frontend configs.
	externalLBOtherFrontend := getTestLoadBalancerDualStack(ptr.To("testCluster"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), externalService, "Standard")
	externalLBOtherFrontend.Properties.FrontendIPConfigurations = append(externalLBOtherFrontend.Properties.FrontendIPConfigurations,
		&armnetwork.FrontendIPConfiguration{
			Name: ptr.To("bservice1"),
			ID:   ptr.To("bservice1"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-bservice1")},
			},
		},
	)
	expectedExternalLBOtherFrontend := getTestLoadBalancerDualStack(ptr.To("testCluster"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), externalService, "Standard")
	expectedExternalLBOtherFrontend.Properties.FrontendIPConfigurations = []*armnetwork.FrontendIPConfiguration{
		{
			Name: ptr.To("bservice1"),
			ID:   ptr.To("bservice1"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-bservice1")},
			},
		},
	}
	expectedExternalLBOtherFrontend.Properties.Probes = []*armnetwork.Probe{}
	expectedExternalLBOtherFrontend.Properties.LoadBalancingRules = []*armnetwork.LoadBalancingRule{}

	// External LB with unchanged frontend configs.
	externalLBUnchanged := getTestLoadBalancerDualStack(ptr.To("testCluster"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), externalService, "Standard")

	// External LB with one frontend config.
	externalLBOneFrontend := getTestLoadBalancerDualStack(ptr.To("testCluster"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), externalService, "Standard")
	expectedExternalLBOrphaned := getTestLoadBalancerDualStack(ptr.To("testCluster"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), externalService, "Standard")
	expectedExternalLBOrphaned.Properties.FrontendIPConfigurations = []*armnetwork.FrontendIPConfiguration{}
	expectedExternalLBOrphaned.Properties.BackendAddressPools = nil
	expectedExternalLBOrphaned.Properties.Probes = []*armnetwork.Probe{}
	expectedExternalLBOrphaned.Properties.LoadBalancingRules = []*armnetwork.LoadBalancingRule{}

	// Internal LB with no frontend configs.
	internalLBEmptyFrontend := getTestLoadBalancerDualStack(ptr.To("testCluster-internal"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), internalService, "Standard")
	internalLBEmptyFrontend.Properties.FrontendIPConfigurations = []*armnetwork.FrontendIPConfiguration{}
	expectedInternalLBNewFrontend := getTestLoadBalancerDualStack(ptr.To("testCluster-internal"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), internalService, "Standard")
	convertToInternalLB(expectedInternalLBNewFrontend, internalService)

	// Internal LB with other frontend configs.
	internalLBOtherFrontend := getTestLoadBalancerDualStack(ptr.To("testCluster-internal"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), internalService, "Standard")
	convertToInternalLB(internalLBOtherFrontend, internalService)
	internalLBOtherFrontend.Properties.FrontendIPConfigurations = append(internalLBOtherFrontend.Properties.FrontendIPConfigurations,
		&armnetwork.FrontendIPConfiguration{
			Name: ptr.To("bservice1"),
			ID:   ptr.To("bservice1"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PrivateIPAddress:          ptr.To("1.2.3.5"),
				PrivateIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
				Subnet: &armnetwork.Subnet{
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet/subnets/subnet"),
					Name: ptr.To("subnet"),
				},
			},
			Zones: []*string{ptr.To("1"), ptr.To("2"), ptr.To("3")},
		},
	)
	expectedInternalLBOtherFrontends := getTestLoadBalancerDualStack(ptr.To("testCluster-internal"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), internalService, "Standard")
	expectedInternalLBOtherFrontends.Properties.FrontendIPConfigurations = []*armnetwork.FrontendIPConfiguration{
		{
			Name: ptr.To("bservice1"),
			ID:   ptr.To("bservice1"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PrivateIPAddress:          ptr.To("1.2.3.5"),
				PrivateIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
				Subnet: &armnetwork.Subnet{
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet/subnets/subnet"),
					Name: ptr.To("subnet"),
				},
			},
			Zones: []*string{ptr.To("1"), ptr.To("2"), ptr.To("3")},
		},
	}
	expectedInternalLBOtherFrontends.Properties.Probes = []*armnetwork.Probe{}
	expectedInternalLBOtherFrontends.Properties.LoadBalancingRules = []*armnetwork.LoadBalancingRule{}

	// Internal LB with unchanged frontend configs.
	internalLBUnchanged := getTestLoadBalancerDualStack(ptr.To("testCluster-internal"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), internalService, "Standard")
	convertToInternalLB(internalLBUnchanged, internalService)

	// Internal LB with one frontend config.
	internalLBOneFrontend := getTestLoadBalancerDualStack(ptr.To("testCluster-internal"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), internalService, "Standard")
	convertToInternalLB(internalLBOneFrontend, internalService)
	expectedInternalLBOrphaned := getTestLoadBalancerDualStack(ptr.To("testCluster-internal"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), internalService, "Standard")
	expectedInternalLBOrphaned.Properties.FrontendIPConfigurations = []*armnetwork.FrontendIPConfiguration{}
	expectedInternalLBOrphaned.Properties.BackendAddressPools = nil
	expectedInternalLBOrphaned.Properties.Probes = []*armnetwork.Probe{}
	expectedInternalLBOrphaned.Properties.LoadBalancingRules = []*armnetwork.LoadBalancingRule{}

	testCases := []struct {
		desc                                      string
		service                                   v1.Service
		loadBalancerSKU                           string
		preConfigLBType                           string
		loadBalancerResourceGroup                 string
		disableOutboundSnat                       *bool
		wantLb                                    bool
		shouldRefreshLBAfterReconcileBackendPools bool
		existingLB                                *armnetwork.LoadBalancer
		expectedLB                                *armnetwork.LoadBalancer
		expectLBUpdate                            bool
		expectLBDeleted                           bool
		expectedGetLBError                        error
		expectedError                             error
		expectPIPCacheDeleted                     bool
	}{
		{
			desc: "reconcileLoadBalancer shall return the lb deeply equal to the existingLB if there's no " +
				"modification needed when wantLb == true",
			loadBalancerSKU: "basic",
			service:         externalService,
			existingLB:      basicLb1,
			wantLb:          true,
			expectedLB:      basicLb1,
			expectedError:   nil,
		},
		{
			desc: "reconcileLoadBalancer shall return the lb deeply equal to the existingLB if there's no " +
				"modification needed when wantLb == false",
			loadBalancerSKU: "basic",
			service:         otherService,
			existingLB:      basicLb2,
			wantLb:          false,
			expectedLB:      basicLb2,
			expectedError:   nil,
		},
		{
			desc:            "reconcileLoadBalancer shall remove and reconstruct the corresponding field of lb",
			loadBalancerSKU: "basic",
			service:         externalService,
			existingLB:      modifiedLbs[0],
			wantLb:          true,
			expectedLB:      expectedLb1,
			expectLBUpdate:  true,
			expectedError:   nil,
		},
		{
			desc:            "reconcileLoadBalancer shall not raise an error",
			loadBalancerSKU: "basic",
			service:         externalService,
			existingLB:      modifiedLbs[1],
			preConfigLBType: "external",
			wantLb:          true,
			expectedLB:      expectedLb1,
			expectLBUpdate:  true,
			expectedError:   nil,
		},
		{
			desc:                "reconcileLoadBalancer shall remove and reconstruct the corresponding field of lb and set enableTcpReset to true in lbRule",
			loadBalancerSKU:     "standard",
			service:             externalService,
			disableOutboundSnat: ptr.To(true),
			existingLB:          existingSLB,
			wantLb:              true,
			expectedLB:          expectedSLb,
			expectLBUpdate:      true,
			expectedError:       nil,
		},
		{
			desc:                "reconcileLoadBalancer shall remove and reconstruct the corresponding field of lb and set enableTcpReset (false => true) in lbRule",
			loadBalancerSKU:     "standard",
			service:             externalService,
			disableOutboundSnat: ptr.To(true),
			existingLB:          slb5,
			wantLb:              true,
			expectedLB:          expectedSLb5,
			expectLBUpdate:      true,
			expectedError:       nil,
		},
		{
			desc:                  "reconcileLoadBalancer shall reconcile UDP services",
			loadBalancerSKU:       "basic",
			service:               udpService,
			existingLB:            lb6,
			wantLb:                true,
			expectedLB:            expectedLB6,
			expectLBUpdate:        true,
			expectPIPCacheDeleted: true,
			expectedError:         nil,
		},
		{
			desc:                  "reconcileLoadBalancer shall reconcile probes for local traffic policy UDP services",
			loadBalancerSKU:       "basic",
			service:               localUDPService,
			existingLB:            lb7,
			wantLb:                true,
			expectedLB:            expectedLB7,
			expectLBUpdate:        true,
			expectPIPCacheDeleted: true,
			expectedError:         nil,
		},
		{
			desc:                      "reconcileLoadBalancer in other resource group",
			loadBalancerSKU:           "standard",
			loadBalancerResourceGroup: "anotherRG",
			service:                   externalService,
			existingLB:                lb8,
			wantLb:                    true,
			expectedLB:                expectedLB8,
			expectLBUpdate:            true,
			expectPIPCacheDeleted:     true,
			expectedError:             nil,
		},
		{
			desc:            "reconcileLoadBalancer should refresh the LB after reconciling backend pools if needed",
			loadBalancerSKU: "basic",
			service:         externalService,
			existingLB:      basicLb1,
			wantLb:          true,
			shouldRefreshLBAfterReconcileBackendPools: true,
			expectedLB:    basicLb1,
			expectedError: nil,
		},
		{
			desc:       "reconcileLoadBalancer should return the error if failed to get the LB after reconcileBackendPools",
			service:    externalService,
			existingLB: basicLb1,
			wantLb:     true,
			shouldRefreshLBAfterReconcileBackendPools: true,
			expectedGetLBError:                        &azcore.ResponseError{ErrorCode: "error"},
			expectedError:                             fmt.Errorf("reconcileLoadBalancer for service (default/service1): failed to get load balancer testCluster: %w", errors.New("error")),
		},
		{
			desc:                  "reconcileLoadBalancer shall invalidate PIP cache when external LB creates new frontend",
			loadBalancerSKU:       "standard",
			service:               externalService,
			existingLB:            externalLBEmptyFrontend,
			wantLb:                true,
			expectedLB:            expectedExternalLBNewFrontend,
			expectLBUpdate:        true,
			expectPIPCacheDeleted: true,
		},
		{
			desc:                  "reconcileLoadBalancer shall invalidate PIP cache when removing service from external LB with other frontend",
			loadBalancerSKU:       "standard",
			service:               externalService,
			existingLB:            externalLBOtherFrontend,
			wantLb:                false,
			expectedLB:            expectedExternalLBOtherFrontend,
			expectLBUpdate:        true,
			expectPIPCacheDeleted: true,
		},
		{
			desc:                  "reconcileLoadBalancer shall not invalidate PIP cache when external LB has no frontend changes",
			loadBalancerSKU:       "standard",
			service:               externalService,
			existingLB:            externalLBUnchanged,
			wantLb:                true,
			expectedLB:            externalLBUnchanged,
			expectLBUpdate:        false,
			expectPIPCacheDeleted: false,
		},
		{
			desc:                  "reconcileLoadBalancer shall not invalidate PIP cache when external LB is orphaned and deleted",
			loadBalancerSKU:       "standard",
			service:               externalService,
			existingLB:            externalLBOneFrontend,
			wantLb:                false,
			expectedLB:            expectedExternalLBOrphaned,
			expectLBUpdate:        false,
			expectLBDeleted:       true,
			expectPIPCacheDeleted: false,
		},
		// The following internal LB test cases verify that cache invalidation does NOT occur for internal LBs.
		// These serve as negative test cases to ensure the cache invalidation for external LBs
		// doesn't inadvertently affect internal LB behavior.
		{
			desc:                  "reconcileLoadBalancer shall not invalidate PIP cache when internal LB creates new frontend",
			loadBalancerSKU:       "standard",
			service:               internalService,
			existingLB:            internalLBEmptyFrontend,
			wantLb:                true,
			expectedLB:            expectedInternalLBNewFrontend,
			expectLBUpdate:        true,
			expectPIPCacheDeleted: false,
		},
		{
			desc:                  "reconcileLoadBalancer shall not invalidate PIP cache when removing service from internal LB with other frontends",
			loadBalancerSKU:       "standard",
			service:               internalService,
			existingLB:            internalLBOtherFrontend,
			wantLb:                false,
			expectedLB:            expectedInternalLBOtherFrontends,
			expectLBUpdate:        true,
			expectPIPCacheDeleted: false,
		},
		{
			desc:                  "reconcileLoadBalancer shall not invalidate PIP cache when internal LB has no frontend changes",
			loadBalancerSKU:       "standard",
			service:               internalService,
			existingLB:            internalLBUnchanged,
			wantLb:                true,
			expectedLB:            internalLBUnchanged,
			expectLBUpdate:        false,
			expectPIPCacheDeleted: false,
		},
		{
			desc:                  "reconcileLoadBalancer shall not invalidate PIP cache when internal LB is orphaned and deleted",
			loadBalancerSKU:       "standard",
			service:               internalService,
			existingLB:            internalLBOneFrontend,
			wantLb:                false,
			expectedLB:            expectedInternalLBOrphaned,
			expectLBUpdate:        false,
			expectLBDeleted:       true,
			expectPIPCacheDeleted: false,
		},
	}

	for _, test := range testCases {
		test := test
		t.Run(test.desc, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			az := GetTestCloud(ctrl)
			az.LoadBalancerSKU = test.loadBalancerSKU
			az.DisableOutboundSNAT = test.disableOutboundSnat
			if test.preConfigLBType != "" {
				az.PreConfiguredBackendPoolLoadBalancerTypes = test.preConfigLBType
			}
			az.LoadBalancerResourceGroup = test.loadBalancerResourceGroup

			clusterResources, expectedInterfaces, expectedVirtualMachines := getClusterResources(az, 3, 3)
			setMockEnvDualStack(az, expectedInterfaces, expectedVirtualMachines, 1)

			service := test.service.DeepCopy()
			serviceIPv6 := externalIPv6
			if consts.IsK8sServiceUsingInternalLoadBalancer(service) {
				serviceIPv6 = internalIPv6
			}

			_, err := az.NetworkClientFactory.GetPublicIPAddressClient().CreateOrUpdate(context.TODO(), "rg", "pipName", armnetwork.PublicIPAddress{
				Name: ptr.To("pipName"),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPAddress:              ptr.To(ipv4),
					PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
				},
			})
			assert.NoError(t, err)
			_, err = az.NetworkClientFactory.GetPublicIPAddressClient().CreateOrUpdate(context.TODO(), "rg", "pipName-IPv6", armnetwork.PublicIPAddress{
				Name: ptr.To("pipName-IPv6"),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPAddress:              ptr.To(serviceIPv6),
					PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv6),
				},
			})
			assert.NoError(t, err)

			mockLBsClient := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
			mockLBsClient.EXPECT().List(gomock.Any(), az.getLoadBalancerResourceGroup()).Return([]*armnetwork.LoadBalancer{test.existingLB}, nil)
			mockLBsClient.EXPECT().Get(gomock.Any(), az.getLoadBalancerResourceGroup(), *test.existingLB.Name, gomock.Any()).Return(test.existingLB, test.expectedGetLBError).AnyTimes()
			expectLBUpdateCount := 1
			if test.expectLBUpdate {
				expectLBUpdateCount++
			}
			mockLBsClient.EXPECT().CreateOrUpdate(gomock.Any(), az.getLoadBalancerResourceGroup(), gomock.Any(), gomock.Any()).Return(nil, nil).Times(expectLBUpdateCount)
			if test.expectLBDeleted {
				mockLBsClient.EXPECT().Delete(gomock.Any(), az.getLoadBalancerResourceGroup(), *test.existingLB.Name).Return(nil).Times(1)
			}

			_, err = az.NetworkClientFactory.GetLoadBalancerClient().CreateOrUpdate(context.TODO(), az.getLoadBalancerResourceGroup(), "lb1", *test.existingLB)
			assert.NoError(t, err)

			mockLBBackendPool := az.LoadBalancerBackendPool.(*MockBackendPool)
			if test.shouldRefreshLBAfterReconcileBackendPools {
				mockLBBackendPool.EXPECT().ReconcileBackendPools(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(false, false, test.expectedLB, test.expectedError)
			}
			mockLBBackendPool.EXPECT().ReconcileBackendPools(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, _ string, _ *v1.Service, lb *armnetwork.LoadBalancer) (bool, bool, *armnetwork.LoadBalancer, error) {
				return false, false, lb, nil
			}).AnyTimes()
			mockLBBackendPool.EXPECT().EnsureHostsInPool(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

			mockPLSRepo := az.plsRepo.(*privatelinkservice.MockRepository)
			mockPLSRepo.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&armnetwork.PrivateLinkService{ID: to.Ptr(consts.PrivateLinkServiceNotExistID)}, nil).AnyTimes()

			if consts.IsK8sServiceUsingInternalLoadBalancer(service) {
				mockSubnetRepo := az.subnetRepo.(*subnet.MockRepository)
				mockSubnetRepo.EXPECT().Get(gomock.Any(), "rg", "vnet", "subnet").Return(&armnetwork.Subnet{
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet/subnets/subnet"),
					Name: ptr.To("subnet"),
				}, nil).AnyTimes()
			}

			// Populate PIP cache before reconciliation to test cache invalidation.
			pipResourceGroup := az.getPublicIPAddressResourceGroup(service)
			pips, _ := az.listPIP(context.TODO(), pipResourceGroup, cache.CacheReadTypeDefault)
			store := az.pipCache.GetStore()
			pipCacheEntryBefore, pipCacheExistsBefore, _ := store.GetByKey(pipResourceGroup)
			assert.True(t, pipCacheExistsBefore, "Cache should exist before reconciliation")
			entry := pipCacheEntryBefore.(*cache.AzureCacheEntry)
			cachedPIPs := entry.Data.(*sync.Map)
			cachedCount := 0
			cachedPIPs.Range(func(_, _ any) bool {
				cachedCount++
				return true
			})
			assert.Equal(t, len(pips), cachedCount, "Cache should have same number of PIPs as listPIP")
			for _, pip := range pips {
				pipName := strings.ToLower(ptr.Deref(pip.Name, ""))
				_, exists := cachedPIPs.Load(pipName)
				assert.True(t, exists, "Cache should contain PIP %s", pipName)
			}

			lb, _, rerr := az.reconcileLoadBalancer(context.TODO(), "testCluster", service, clusterResources.nodes, test.wantLb)
			if test.expectedError != nil {
				assert.EqualError(t, rerr, test.expectedError.Error())
			} else {
				assert.Equal(t, *test.expectedLB, *lb)
			}

			pipCacheEntryAfter, pipCacheExistsAfter, _ := store.GetByKey(pipResourceGroup)
			if test.expectPIPCacheDeleted {
				assert.False(t, pipCacheExistsAfter)
			} else {
				assert.True(t, pipCacheExistsAfter)
				entry := pipCacheEntryAfter.(*cache.AzureCacheEntry)
				cachedPIPs := entry.Data.(*sync.Map)
				cachedCount := 0
				cachedPIPs.Range(func(_, _ any) bool {
					cachedCount++
					return true
				})
				assert.Equal(t, len(pips), cachedCount, "Cache should still have same number of PIPs after reconciliation")
				for _, pip := range pips {
					pipName := strings.ToLower(ptr.Deref(pip.Name, ""))
					_, exists := cachedPIPs.Load(pipName)
					assert.True(t, exists, "Cache should still contain PIP %s after reconciliation", pipName)
				}
			}
		})
	}
}

func TestReconcileLoadBalancerLocalToClusterMultiSLB(t *testing.T) {
	k8sFx := fixture.NewFixture().Kubernetes()

	for _, tc := range []struct {
		name          string
		poolDeleteErr error
	}{
		{name: "deletes local backend pools and switches load-balancing rules to shared backend pools"},
		{name: "stops reconciliation when local backend pool deletion fails", poolDeleteErr: errors.New("backend pool deletion failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			az := GetTestCloud(ctrl)
			az.LoadBalancerSKU = consts.LoadBalancerSKUStandard
			az.MultipleStandardLoadBalancerConfigurations = []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "testCluster"},
				{Name: "lb2"},
			}
			az.multipleStandardLoadBalancerConfigurationsSynced = true

			svc := k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("service1").
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithExternalTrafficPolicy(v1.ServiceExternalTrafficPolicyCluster).
				Build()
			localPoolNames := []string{"default-service1", "default-service1-IPv6"}
			previousLocalLB := getTestLoadBalancerDualStack(ptr.To("testCluster"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), svc, "Standard")
			lbAfterLocalPoolDeletion := getTestLoadBalancerDualStack(ptr.To("testCluster"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), svc, "Standard")
			expectedClusterLB := getTestLoadBalancerDualStack(ptr.To("testCluster"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), svc, "Standard")
			// Keep Local pool references in the post-deletion rules so the final LB
			// update must switch them to shared pools.
			for poolIndex, poolName := range localPoolNames {
				poolID := az.getBackendPoolID("testCluster", poolName)
				previousLocalLB.Properties.BackendAddressPools = append(previousLocalLB.Properties.BackendAddressPools, &armnetwork.BackendAddressPool{
					Name: ptr.To(poolName), ID: ptr.To(poolID),
				})
				previousLocalLB.Properties.LoadBalancingRules[poolIndex].Properties.BackendAddressPool.ID = ptr.To(poolID)
				lbAfterLocalPoolDeletion.Properties.LoadBalancingRules[poolIndex].Properties.BackendAddressPool.ID = ptr.To(poolID)
			}
			// Other Services' pools must survive on both this LB and the second managed LB.
			for _, lb := range []*armnetwork.LoadBalancer{previousLocalLB, lbAfterLocalPoolDeletion, expectedClusterLB} {
				lb.Properties.BackendAddressPools = append(lb.Properties.BackendAddressPools, &armnetwork.BackendAddressPool{Name: ptr.To("default-other-service")})
			}

			otherSvc := k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("other-service").
				WithUID("other-service").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithExternalTrafficPolicy(v1.ServiceExternalTrafficPolicyLocal).
				Build()
			otherLB := getTestLoadBalancer(ptr.To("lb2"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aother-service"), otherSvc, "Standard")
			expectedOtherLB := getTestLoadBalancer(ptr.To("lb2"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aother-service"), otherSvc, "Standard")
			otherPoolID := az.getBackendPoolID("lb2", "default-other-service")
			for _, lb := range []*armnetwork.LoadBalancer{otherLB, expectedOtherLB} {
				frontend := lb.Properties.FrontendIPConfigurations[0]
				frontend.Properties.PublicIPAddress.ID = ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/other-service-pip")
				lb.Properties.BackendAddressPools = append(lb.Properties.BackendAddressPools, &armnetwork.BackendAddressPool{
					Name: ptr.To("default-other-service"), ID: ptr.To(otherPoolID),
				})
				rule := lb.Properties.LoadBalancingRules[0]
				rule.Properties.FrontendIPConfiguration.ID = frontend.ID
				rule.Properties.BackendAddressPool.ID = ptr.To(otherPoolID)
				rule.Properties.Probe.ID = ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb2/probes/aother-service-TCP-80")
			}

			lbClient := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
			poolClient := az.NetworkClientFactory.GetBackendAddressPoolClient().(*mock_backendaddresspoolclient.MockInterface)
			lbClient.EXPECT().List(gomock.Any(), "rg").Return([]*armnetwork.LoadBalancer{otherLB, previousLocalLB}, nil).Times(1)
			poolClient.EXPECT().Delete(gomock.Any(), "rg", "testCluster", localPoolNames[0]).Return(tc.poolDeleteErr).Times(1)
			if tc.poolDeleteErr == nil {
				poolClient.EXPECT().Delete(gomock.Any(), "rg", "testCluster", localPoolNames[1]).Return(nil).Times(1)
				lbClient.EXPECT().List(gomock.Any(), "rg").Return([]*armnetwork.LoadBalancer{otherLB, lbAfterLocalPoolDeletion}, nil).Times(1)
				lbClient.EXPECT().Get(gomock.Any(), "rg", "testCluster", gomock.Any()).Return(lbAfterLocalPoolDeletion, nil).AnyTimes()
				lbClient.EXPECT().CreateOrUpdate(gomock.Any(), "rg", "testCluster", *expectedClusterLB).Return(nil, nil).Times(1)

				backendPool := az.LoadBalancerBackendPool.(*MockBackendPool)
				backendPool.EXPECT().ReconcileBackendPools(gomock.Any(), "testCluster", gomock.Any(), gomock.Any()).DoAndReturn(
					func(_ context.Context, _ string, _ *v1.Service, lb *armnetwork.LoadBalancer) (bool, bool, *armnetwork.LoadBalancer, error) {
						return false, false, lb, nil
					},
				).Times(1)
				for _, pool := range expectedClusterLB.Properties.BackendAddressPools[:2] {
					backendPool.EXPECT().EnsureHostsInPool(gomock.Any(), &svc, gomock.Any(), gomock.Any(), gomock.Any(), "testCluster", "testCluster", pool).Return(nil).Times(1)
				}
				backendPool.EXPECT().EnsureHostsInPool(gomock.Any(), &svc, gomock.Any(), gomock.Any(), gomock.Any(), "testCluster", "lb2", expectedOtherLB.Properties.BackendAddressPools[0]).Return(nil).Times(1)
				az.plsRepo.(*privatelinkservice.MockRepository).EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(
					&armnetwork.PrivateLinkService{ID: ptr.To(consts.PrivateLinkServiceNotExistID)}, nil,
				).AnyTimes()
			}

			clusterResources, expectedInterfaces, expectedVirtualMachines := getClusterResources(az, 3, 3)
			setMockEnvDualStack(az, expectedInterfaces, expectedVirtualMachines, 1)

			lb, needRetry, err := az.reconcileLoadBalancer(context.Background(), "testCluster", &svc, clusterResources.nodes, true)

			assert.ErrorIs(t, err, tc.poolDeleteErr)
			assert.False(t, needRetry)
			assert.Equal(t, expectedOtherLB, otherLB)
			if tc.poolDeleteErr != nil {
				assert.Nil(t, lb)
			} else {
				assert.Equal(t, expectedClusterLB, lb)
			}
		})
	}
}

func TestEnsureLoadBalancerLocalToClusterCancelsBackendPoolUpdates(t *testing.T) {
	k8sFx := fixture.NewFixture().Kubernetes()

	for _, tc := range []struct {
		name   string
		parked bool
	}{
		{name: "removes queued retries when switching from Local to Cluster"},
		{name: "removes parked retries when switching from Local to Cluster", parked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			az, recorder, _, svcStore := setupRetryTest(t, 3, "service1", "service2")
			az.LoadBalancerSKU = consts.LoadBalancerSKUStandard
			az.MultipleStandardLoadBalancerConfigurations = []config.MultipleStandardLoadBalancerConfiguration{{Name: testClusterName}}
			az.multipleStandardLoadBalancerConfigurationsSynced = true
			// The Service now requests Cluster policy, while the map and queue still
			// represent the previous Local state.
			svc := k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("service1").
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(80)).
				WithExternalTrafficPolicy(v1.ServiceExternalTrafficPolicyCluster).
				Build()
			if err := svcStore.Update(&svc); err != nil {
				t.Fatal(err)
			}
			svcName := getServiceName(&svc)
			az.localServiceNameToServiceInfoMap.Store(svcName, newServiceInfo(consts.IPVersionIPv4String, testClusterName))

			clusterResources, expectedInterfaces, expectedVirtualMachines := getClusterResources(az, 1, 1)
			setMockEnv(az, expectedInterfaces, expectedVirtualMachines, 1)
			lb := getTestLoadBalancer(ptr.To(testClusterName), ptr.To(az.ResourceGroup), ptr.To(testClusterName), ptr.To("aservice1"), svc, consts.LoadBalancerSKUStandard)
			lbClient := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
			lbClient.EXPECT().List(gomock.Any(), az.ResourceGroup).Return([]*armnetwork.LoadBalancer{lb}, nil).AnyTimes()
			lbClient.EXPECT().Get(gomock.Any(), az.ResourceGroup, testClusterName, gomock.Any()).Return(lb, nil).AnyTimes()
			lbClient.EXPECT().CreateOrUpdate(gomock.Any(), az.ResourceGroup, testClusterName, gomock.Any()).Return(nil, nil).AnyTimes()
			backendPool := az.LoadBalancerBackendPool.(*MockBackendPool)
			backendPool.EXPECT().ReconcileBackendPools(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ context.Context, _ string, _ *v1.Service, lb *armnetwork.LoadBalancer) (bool, bool, *armnetwork.LoadBalancer, error) {
					return false, false, lb, nil
				},
			).AnyTimes()
			backendPool.EXPECT().EnsureHostsInPool(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			backendPool.EXPECT().GetBackendPrivateIPs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
			az.plsRepo.(*privatelinkservice.MockRepository).EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(
				&armnetwork.PrivateLinkService{ID: ptr.To(consts.PrivateLinkServiceNotExistID)}, nil,
			).AnyTimes()

			updater := newLoadBalancerBackendPoolUpdater(az, time.Hour)
			az.backendPoolUpdater = updater
			operations := []*loadBalancerBackendPoolUpdateOperation{
				getAddIPsToBackendPoolOperation(svcName, svc.UID, testClusterName, "default-service1", []string{"10.0.0.1"}),
				getRemoveIPsFromBackendPoolOperation(svcName, svc.UID, testClusterName, "default-service1", []string{"10.0.0.2"}),
			}
			for _, operation := range operations {
				operation.retryAttempts = 1
				if tc.parked {
					operation.nextEligibleAt = time.Now().Add(time.Hour)
				}
				updater.addOperation(operation)
			}
			otherOperation := getAddIPsToBackendPoolOperation("default/service2", "service2", testClusterName, "default-service2", []string{"10.0.0.3"})
			otherOperation.nextEligibleAt = time.Now().Add(time.Hour)
			az.localServiceNameToServiceInfoMap.Store("default/service2", newServiceInfo(consts.IPVersionIPv4String, testClusterName))
			updater.addOperation(otherOperation)

			status, err := az.EnsureLoadBalancer(context.Background(), testClusterName, &svc, clusterResources.nodes)
			if !assert.NoError(t, err) || !assert.NotNil(t, status) {
				return
			}

			_, found := az.getLocalServiceInfo(svcName)
			assert.False(t, found)
			remainingOperations := updater.drainOperations()
			assert.Equal(t, []batchOperation{otherOperation}, remainingOperations)
			updater.requeueOperations(remainingOperations)

			// Reconcile the same Service as Local again before any updater tick.
			// This checks that the Cluster reconciliation canceled its retries without
			// relying on a tick in Cluster mode to drop them.
			svc.Spec.ExternalTrafficPolicy = v1.ServiceExternalTrafficPolicyLocal
			if err := svcStore.Update(&svc); err != nil {
				t.Fatal(err)
			}
			az.nodePrivateIPs = map[string]*utilsets.IgnoreCaseSet{"vm-0": utilsets.NewString("10.0.0.2")}
			az.endpointSlicesCache.Store("default/eps1", getTestEndpointSlice("eps1", svc.Namespace, svc.Name, "vm-0"))
			// Backend-pool reconciliation is mocked, so supply the rebuilt Local pool.
			localPool := getTestBackendAddressPoolWithIPs(testClusterName, "default-service1", []string{"10.0.0.2"})
			lb.Properties.BackendAddressPools = append(lb.Properties.BackendAddressPools, localPool)
			if err := az.lbCache.Delete(testClusterName); err != nil {
				t.Fatal(err)
			}
			status, err = az.EnsureLoadBalancer(context.Background(), testClusterName, &svc, clusterResources.nodes)
			if !assert.NoError(t, err) || !assert.NotNil(t, status) {
				return
			}
			_, found = az.getLocalServiceInfo(svcName)
			assert.True(t, found)

			updater.process(context.Background())
			assert.Equal(t, 1, updater.countOperations())
			for _, operation := range operations {
				operation.nextEligibleAt = time.Now().Add(-time.Second)
			}
			updater.process(context.Background())

			assert.Equal(t, []batchOperation{otherOperation}, updater.drainOperations())
			assert.Empty(t, drainEvents(recorder))
		})
	}
}

func TestGetServiceLoadBalancerStatus(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	fx := fixture.NewFixture()
	azureFx := fx.Azure()
	k8sFx := fx.Kubernetes()

	az := GetTestCloud(ctrl)
	service := k8sFx.Service().WithUID("service1").WithIPFamilies(v1.IPv4Protocol).Build()
	internalService := k8sFx.Service().WithUID("service1").
		WithIPFamilies(v1.IPv4Protocol).
		WithInternalEnabled().
		Build()
	v4Enabled, v6Enabled := getIPFamiliesEnabled(&service)

	setMockPublicIPs(az, 1, v4Enabled, v6Enabled)

	lb1 := azureFx.LoadBalancer().WithName("lb1").Build()
	lb2 := azureFx.LoadBalancer().WithName("lb2").
		WithFrontends(azureFx.FrontendIPConfig("aservice1").WithPublicIPID("testCluster-aservice1").WithPrivateIP("private").Build()).
		Build()
	lb3 := azureFx.LoadBalancer().WithName("lb3").
		WithFrontends(azureFx.FrontendIPConfig("bservice1").WithPublicIPID("testCluster-bservice1").WithPrivateIP("private").Build()).
		Build()
	lb4 := azureFx.LoadBalancer().WithName("lb4").
		WithFrontends(azureFx.FrontendIPConfig("aservice1").WithPublicIP(&armnetwork.PublicIPAddress{ID: nil}).WithPrivateIP("private").Build()).
		Build()
	lb5 := azureFx.LoadBalancer().WithName("lb5").
		WithFrontends(azureFx.FrontendIPConfig("aservice1").WithPrivateIP("private").Build()).
		Build()
	lb6 := azureFx.LoadBalancer().WithName("lb6").
		WithFrontends(azureFx.FrontendIPConfig("aservice1").WithPublicIPID("illegal/id/").WithPrivateIP("private").Build()).
		Build()

	testCases := []struct {
		desc           string
		service        *v1.Service
		lb             *armnetwork.LoadBalancer
		expectedStatus *v1.LoadBalancerStatus
		expectedError  bool
	}{
		{
			desc:    "getServiceLoadBalancer shall return nil if no lb is given",
			service: &service,
			lb:      nil,
		},
		{
			desc:    "getServiceLoadBalancerStatus shall return nil if given lb has no front ip config",
			service: &service,
			lb:      lb1,
		},
		{
			desc:           "getServiceLoadBalancerStatus shall return private ip if service is internal",
			service:        &internalService,
			lb:             lb2,
			expectedStatus: &v1.LoadBalancerStatus{Ingress: []v1.LoadBalancerIngress{{IP: "private"}}},
		},
		{
			desc: "getServiceLoadBalancerStatus shall return nil if lb.Properties.FrontendIPConfigurations.name != " +
				"az.getDefaultFrontendIPConfigName(service)",
			service: &internalService,
			lb:      lb3,
		},
		{
			desc: "getServiceLoadBalancerStatus shall report error if the id of lb's " +
				"public ip address cannot be read",
			service:       &service,
			lb:            lb4,
			expectedError: true,
		},
		{
			desc:          "getServiceLoadBalancerStatus shall report error if lb's public ip address cannot be read",
			service:       &service,
			lb:            lb5,
			expectedError: true,
		},
		{
			desc:          "getServiceLoadBalancerStatus shall report error if id of lb's public ip address is illegal",
			service:       &service,
			lb:            lb6,
			expectedError: true,
		},
		{
			desc: "getServiceLoadBalancerStatus shall return the corresponding " +
				"lb status if everything is good",
			service:        &service,
			lb:             lb2,
			expectedStatus: &v1.LoadBalancerStatus{Ingress: []v1.LoadBalancerIngress{{IP: "1.2.3.4"}}},
		},
	}

	for _, test := range testCases {
		t.Run(test.desc, func(t *testing.T) {
			status, _, _, err := az.getServiceLoadBalancerStatus(context.TODO(), test.service, test.lb)
			assert.Equal(t, test.expectedStatus, status)
			assert.Equal(t, test.expectedError, err != nil)
		})
	}
}

func TestEnsureLoadBalancerAllowsNonConflictingAdditionalPublicIP(t *testing.T) {
	k8sFx := fixture.NewFixture().Kubernetes()

	const additionalIP = "203.0.113.10"

	ctrl := gomock.NewController(t)
	az := GetTestCloud(ctrl)
	mockLBBackendPool := az.LoadBalancerBackendPool.(*MockBackendPool)
	mockLBBackendPool.EXPECT().ReconcileBackendPools(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, _ string, _ *v1.Service, lb *armnetwork.LoadBalancer) (bool, bool, *armnetwork.LoadBalancer, error) {
		return false, false, lb, nil
	}).AnyTimes()
	mockLBBackendPool.EXPECT().EnsureHostsInPool(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	mockLBBackendPool.EXPECT().GetBackendPrivateIPs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

	clusterResources, expectedInterfaces, expectedVirtualMachines := getClusterResources(az, 1, 1)
	service := k8sFx.Service().
		WithNamespace(metav1.NamespaceDefault).
		WithName("service1").
		WithUID("service1").
		WithIPFamilies(v1.IPv4Protocol).
		WithPorts(k8sFx.TCPPort(80)).
		WithAdditionalPublicIPs(additionalIP).
		Build()
	setMockEnv(az, expectedInterfaces, expectedVirtualMachines, 1)
	securityGroupClient := mock_securitygroupclient.NewMockInterface(ctrl)
	var err error
	az.nsgRepo, err = securitygroup.NewSecurityGroupRepo(
		az.SecurityGroupResourceGroup,
		az.SecurityGroupName,
		az.NsgCacheTTLInSeconds,
		az.DisableAPICallCache,
		securityGroupClient,
	)
	assert.NoError(t, err)
	securityGroupClient.EXPECT().
		Get(gomock.Any(), az.SecurityGroupResourceGroup, az.SecurityGroupName).
		Return(getTestSecurityGroup(az), nil).
		Times(1)
	securityGroupClient.EXPECT().
		CreateOrUpdate(gomock.Any(), az.SecurityGroupResourceGroup, az.SecurityGroupName, gomock.Any()).
		DoAndReturn(func(
			_ context.Context,
			_, _ string,
			properties armnetwork.SecurityGroup,
		) (*armnetwork.SecurityGroup, error) {
			if assert.Len(t, properties.Properties.SecurityRules, 1) {
				assert.ElementsMatch(t, []string{"1.2.3.4", additionalIP}, securitygroup.ListDestinationPrefixes(properties.Properties.SecurityRules[0]))
			}
			return &properties, nil
		}).
		Times(1)

	expectedLBs := make([]*armnetwork.LoadBalancer, 0)
	setMockLBs(az, &expectedLBs, "service", 1, 1, false)
	expectedLBs[0].Properties.FrontendIPConfigurations[0].Properties.PublicIPAddress.ID = ptr.To(
		"/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-aservice1",
	)

	mockPLSRepo := privatelinkservice.NewMockRepository(ctrl)
	mockPLSRepo.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&armnetwork.PrivateLinkService{ID: to.Ptr(consts.PrivateLinkServiceNotExistID)}, nil).AnyTimes()
	az.plsRepo = mockPLSRepo

	status, err := az.EnsureLoadBalancer(context.TODO(), testClusterName, &service, clusterResources.nodes)
	if assert.NoError(t, err) && assert.NotNil(t, status) {
		assert.ElementsMatch(t, []v1.LoadBalancerIngress{
			{IP: "1.2.3.4"},
			{IP: additionalIP},
		}, status.Ingress)
	}
}

func TestReconcileServiceRejectsAdditionalPublicIPConflictBeforeMutation(t *testing.T) {
	k8sFx := fixture.NewFixture().Kubernetes()

	tests := []struct {
		name                       string
		serviceIP                  string
		additionalIPs              string
		isIPv6                     bool
		internal                   bool
		servicePIPName             string
		servicePIPPrefixID         string
		serviceLoadBalancerIP      string
		frontendPending            bool
		managedFrontendIPs         []string
		frontendOnAnotherManagedLB bool
		publicIPResourceGroup      string
		existingStatusIPs          []string
		subnet                     *armnetwork.Subnet
		expectedConflictIPs        []string
	}{
		{
			name:                  "PIP in another resource group referenced by frontend on managed LB",
			serviceIP:             "1.2.3.4",
			additionalIPs:         "203.0.113.10,10.10.0.2",
			managedFrontendIPs:    []string{"10.10.0.2"},
			publicIPResourceGroup: "rg-frontend-owner",
			expectedConflictIPs:   []string{"10.10.0.2"},
		},
		{
			name:                  "new external Service",
			serviceIP:             "1.2.3.4",
			additionalIPs:         "203.0.113.10,10.10.0.2",
			managedFrontendIPs:    []string{"10.10.0.2"},
			publicIPResourceGroup: "rg",
			expectedConflictIPs:   []string{"10.10.0.2"},
		},
		{
			name:                  "desired static PIP before frontend creation",
			serviceIP:             "203.0.113.10",
			additionalIPs:         "203.0.113.10",
			servicePIPName:        "desired-pip",
			frontendPending:       true,
			publicIPResourceGroup: "rg",
			expectedConflictIPs:   []string{"203.0.113.10"},
		},
		// PIP creation precedes the LB update, so a partial reconciliation can leave a CCM-owned PIP unattached.
		{
			name:                  "existing generated PIP before frontend creation",
			serviceIP:             "203.0.113.10",
			additionalIPs:         "203.0.113.10",
			frontendPending:       true,
			publicIPResourceGroup: "rg",
			expectedConflictIPs:   []string{"203.0.113.10"},
		},
		{
			name:                  "existing prefix-backed generated PIP before frontend creation",
			serviceIP:             "203.0.113.10",
			additionalIPs:         "203.0.113.10",
			servicePIPPrefixID:    "/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPPrefixes/prefix",
			frontendPending:       true,
			publicIPResourceGroup: "rg",
			expectedConflictIPs:   []string{"203.0.113.10"},
		},
		{
			name:                  "existing external Service updated with conflicting additional IP",
			serviceIP:             "1.2.3.4",
			additionalIPs:         "203.0.113.10,10.10.0.2",
			managedFrontendIPs:    []string{"10.10.0.2"},
			publicIPResourceGroup: "rg",
			existingStatusIPs:     []string{"1.2.3.4"},
			expectedConflictIPs:   []string{"10.10.0.2"},
		},
		{
			name:                  "existing external Service with conflicting additional IP already in status",
			serviceIP:             "1.2.3.4",
			additionalIPs:         "203.0.113.10,10.10.0.2",
			managedFrontendIPs:    []string{"10.10.0.2"},
			publicIPResourceGroup: "rg",
			existingStatusIPs:     []string{"1.2.3.4", "10.10.0.2"},
			expectedConflictIPs:   []string{"10.10.0.2"},
		},
		{
			name:                "IPv4 frontend on managed internal LB",
			serviceIP:           "10.0.0.10",
			additionalIPs:       "203.0.113.10,10.0.0.20",
			internal:            true,
			managedFrontendIPs:  []string{"10.0.0.20"},
			expectedConflictIPs: []string{"10.0.0.20"},
		},
		{
			name:                  "desired static private IP before frontend creation",
			serviceIP:             "10.0.0.10",
			additionalIPs:         "10.0.0.10",
			internal:              true,
			serviceLoadBalancerIP: "10.0.0.10",
			frontendPending:       true,
			expectedConflictIPs:   []string{"10.0.0.10"},
		},
		{
			name:                "external to internal switch rejects IPv4 additional IP selected from status inside selected subnet before frontend creation",
			serviceIP:           "10.0.0.10",
			additionalIPs:       "10.0.0.10",
			internal:            true,
			frontendPending:     true,
			existingStatusIPs:   []string{"203.0.113.20", "10.0.0.10"},
			subnet:              &armnetwork.Subnet{Properties: &armnetwork.SubnetPropertiesFormat{AddressPrefixes: to.SliceOfPtrs("10.0.0.0/24")}},
			expectedConflictIPs: []string{"10.0.0.10"},
		},
		{
			name:                       "PIP referenced by frontend on another managed LB in multi-SLB mode",
			serviceIP:                  "1.2.3.4",
			additionalIPs:              "203.0.113.10,198.51.100.20",
			managedFrontendIPs:         []string{"198.51.100.20"},
			frontendOnAnotherManagedLB: true,
			publicIPResourceGroup:      "rg",
			expectedConflictIPs:        []string{"198.51.100.20"},
		},
		{
			name:                "IPv4-mapped additional IP matching private IP of frontend on managed internal LB",
			serviceIP:           "10.0.0.10",
			additionalIPs:       "::ffff:10.0.0.20,203.0.113.10",
			internal:            true,
			managedFrontendIPs:  []string{"10.0.0.20"},
			expectedConflictIPs: []string{"10.0.0.20"},
		},
		{
			name:                "multiple additional IPs matching private IPs of frontends on managed internal LB",
			serviceIP:           "10.0.0.10",
			additionalIPs:       "203.0.113.10,10.0.0.20,10.0.0.21",
			internal:            true,
			managedFrontendIPs:  []string{"10.0.0.20", "10.0.0.21"},
			expectedConflictIPs: []string{"10.0.0.20", "10.0.0.21"},
		},
		{
			name:                "IPv6 frontend on managed internal LB",
			serviceIP:           "fd00::10",
			additionalIPs:       "2001:db8:ffff::10,fd00::20",
			isIPv6:              true,
			internal:            true,
			managedFrontendIPs:  []string{"fd00::20"},
			expectedConflictIPs: []string{"fd00::20"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			az := GetTestCloud(ctrl)
			az.LoadBalancerSKU = consts.LoadBalancerSKUStandard
			// Any VMSet, backend pool, or NSG call means conflict validation happened too late.
			az.VMSet = NewMockVMSet(ctrl)

			family := v1.IPv4Protocol
			if test.isIPv6 {
				family = v1.IPv6Protocol
			}
			serviceFixture := k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("service1").
				WithUID("service1").
				WithIPFamilies(family).
				WithPorts(k8sFx.TCPPort(80)).
				WithAdditionalPublicIPs(test.additionalIPs)
			if test.internal {
				serviceFixture.WithInternalEnabled()
			}
			if test.servicePIPName != "" {
				serviceFixture.WithPIPName(family, test.servicePIPName)
			}
			if test.servicePIPPrefixID != "" {
				serviceFixture.WithPIPPrefixID(family, test.servicePIPPrefixID)
			}
			if test.serviceLoadBalancerIP != "" {
				serviceFixture.WithLoadBalancerIP(family, test.serviceLoadBalancerIP)
			}
			if test.existingStatusIPs != nil {
				serviceFixture.WithIngressIPs(test.existingStatusIPs)
			}
			service := serviceFixture.Build()
			originalStatus := service.Status.LoadBalancer.DeepCopy()
			loadBalancerName := testClusterName
			if test.internal {
				loadBalancerName += consts.InternalLoadBalancerNameSuffix
			}
			managedLB := &armnetwork.LoadBalancer{
				Name:       ptr.To(loadBalancerName),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{},
			}
			managedLBs := []*armnetwork.LoadBalancer{managedLB}
			frontendLB := managedLB
			if test.frontendOnAnotherManagedLB {
				az.MultipleStandardLoadBalancerConfigurations = []config.MultipleStandardLoadBalancerConfiguration{
					{Name: testClusterName},
					{Name: "lb1"},
				}
				frontendLB = &armnetwork.LoadBalancer{
					Name:       ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{},
				}
				managedLBs = append(managedLBs, frontendLB)
			}
			if !test.frontendPending && !test.internal {
				servicePIPName := testClusterName + "-aservice1"
				servicePIPID := fmt.Sprintf(
					"/subscriptions/subscription/resourceGroups/%s/providers/Microsoft.Network/publicIPAddresses/%s",
					az.ResourceGroup,
					servicePIPName,
				)
				managedLB.Properties.FrontendIPConfigurations = append(
					managedLB.Properties.FrontendIPConfigurations,
					&armnetwork.FrontendIPConfiguration{
						Name: ptr.To("aservice1"),
						Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
							PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To(servicePIPID)},
						},
					},
				)
			} else if !test.frontendPending {
				managedLB.Properties.FrontendIPConfigurations = append(
					managedLB.Properties.FrontendIPConfigurations,
					&armnetwork.FrontendIPConfiguration{
						Name: ptr.To("aservice1"),
						Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
							PrivateIPAddress: ptr.To(test.serviceIP),
						},
					},
				)
			}
			for i, ip := range test.managedFrontendIPs {
				if !test.internal {
					ownerPIPName := fmt.Sprintf("frontend-owner-%d", i)
					ownerPIPID := fmt.Sprintf(
						"/subscriptions/subscription/resourceGroups/%s/providers/Microsoft.Network/publicIPAddresses/%s",
						test.publicIPResourceGroup,
						ownerPIPName,
					)
					frontendLB.Properties.FrontendIPConfigurations = append(
						frontendLB.Properties.FrontendIPConfigurations,
						&armnetwork.FrontendIPConfiguration{
							Name: ptr.To(fmt.Sprintf("frontend-owner-service-%d", i)),
							Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
								PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To(ownerPIPID)},
							},
						},
					)
				} else {
					frontendLB.Properties.FrontendIPConfigurations = append(frontendLB.Properties.FrontendIPConfigurations, &armnetwork.FrontendIPConfiguration{
						Name: ptr.To(fmt.Sprintf("frontend-owner-service-%d", i)),
						Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
							PrivateIPAddress: ptr.To(ip),
						},
					})
				}
			}
			if !test.internal {
				publicIPClient := az.NetworkClientFactory.GetPublicIPAddressClient().(*mock_publicipaddressclient.MockInterface)
				servicePIPName := testClusterName + "-aservice1"
				if test.servicePIPName != "" {
					servicePIPName = test.servicePIPName
				} else if test.servicePIPPrefixID != "" {
					servicePIPName += "-prefix"
				}
				servicePIPID := fmt.Sprintf(
					"/subscriptions/subscription/resourceGroups/%s/providers/Microsoft.Network/publicIPAddresses/%s",
					az.ResourceGroup,
					servicePIPName,
				)
				servicePIP := &armnetwork.PublicIPAddress{
					ID:   ptr.To(servicePIPID),
					Name: ptr.To(servicePIPName),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress: ptr.To(test.serviceIP),
					},
				}
				if test.servicePIPPrefixID != "" {
					servicePIP.Properties.PublicIPPrefix = &armnetwork.SubResource{ID: ptr.To(test.servicePIPPrefixID)}
				}
				ownerPIPs := make([]*armnetwork.PublicIPAddress, 0, len(test.managedFrontendIPs))
				for i, ip := range test.managedFrontendIPs {
					ownerPIPName := fmt.Sprintf("frontend-owner-%d", i)
					ownerPIPID := fmt.Sprintf(
						"/subscriptions/subscription/resourceGroups/%s/providers/Microsoft.Network/publicIPAddresses/%s",
						test.publicIPResourceGroup,
						ownerPIPName,
					)
					ownerPIPs = append(ownerPIPs, &armnetwork.PublicIPAddress{
						ID:   ptr.To(ownerPIPID),
						Name: ptr.To(ownerPIPName),
						Properties: &armnetwork.PublicIPAddressPropertiesFormat{
							IPAddress: ptr.To(ip),
						},
					})
				}
				if test.publicIPResourceGroup == az.ResourceGroup {
					publicIPClient.EXPECT().List(gomock.Any(), az.ResourceGroup).Return(append([]*armnetwork.PublicIPAddress{servicePIP}, ownerPIPs...), nil).Times(1)
				} else {
					publicIPClient.EXPECT().List(gomock.Any(), az.ResourceGroup).Return([]*armnetwork.PublicIPAddress{servicePIP}, nil).Times(1)
					publicIPClient.EXPECT().List(gomock.Any(), test.publicIPResourceGroup).Return(ownerPIPs, nil).Times(1)
				}
			}
			if test.subnet != nil {
				az.subnetRepo.(*subnet.MockRepository).EXPECT().Get(gomock.Any(), "rg", "vnet", "subnet").Return(
					test.subnet, nil,
				).Times(1)
			}

			loadBalancerClient := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
			loadBalancerClient.EXPECT().List(gomock.Any(), az.ResourceGroup).Return(managedLBs, nil).Times(1)

			status, err := az.reconcileService(context.Background(), testClusterName, &service, nil)
			if assert.Error(t, err) {
				assert.ErrorContains(t, err, "additional public IPs")
				assert.ErrorContains(t, err, "conflict with frontends of managed load balancers")
				assert.ErrorContains(t, err, consts.ServiceAnnotationAdditionalPublicIPs)
				for _, ip := range test.expectedConflictIPs {
					assert.ErrorContains(t, err, ip)
				}
			}
			assert.Nil(t, status)
			assert.Equal(t, *originalStatus, service.Status.LoadBalancer)
			assert.Equal(t, test.additionalIPs, service.Annotations[consts.ServiceAnnotationAdditionalPublicIPs])
		})
	}
}

func TestValidateAdditionalPublicIPs(t *testing.T) {
	k8sFx := fixture.NewFixture().Kubernetes()

	const (
		additionalIPv4        = "203.0.113.10"
		additionalIPv6        = "2001:db8::10"
		additionalPrivateIPv4 = "10.0.0.10"
		additionalPrivateIPv6 = "fd00::10"
	)
	managedLBs := func(frontends ...*armnetwork.FrontendIPConfiguration) []*armnetwork.LoadBalancer {
		return []*armnetwork.LoadBalancer{{
			Name: ptr.To(testClusterName),
			Properties: &armnetwork.LoadBalancerPropertiesFormat{
				FrontendIPConfigurations: frontends,
			},
		}}
	}
	publicFrontend := func(resourceGroup, name string) *armnetwork.FrontendIPConfiguration {
		return &armnetwork.FrontendIPConfiguration{
			Name: ptr.To("frontend"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To(fmt.Sprintf(
					"/subscriptions/subscription/resourceGroups/%s/providers/Microsoft.Network/publicIPAddresses/%s",
					resourceGroup,
					name,
				))},
			},
		}
	}
	desiredPIP := func(name, address string, version armnetwork.IPVersion) []*armnetwork.PublicIPAddress {
		return []*armnetwork.PublicIPAddress{{
			Name: ptr.To(name),
			Properties: &armnetwork.PublicIPAddressPropertiesFormat{
				IPAddress:                ptr.To(address),
				PublicIPAddressVersion:   ptr.To(version),
				PublicIPAllocationMethod: ptr.To(armnetwork.IPAllocationMethodStatic),
			},
		}}
	}
	withNonConflictingGeneratedPIP := func(publicIPs ...*armnetwork.PublicIPAddress) []*armnetwork.PublicIPAddress {
		return append(desiredPIP("testCluster-aservice1", "198.51.100.200", armnetwork.IPVersionIPv4), publicIPs...)
	}
	type publicIPListFixture struct {
		resourceGroup string
		publicIPs     []*armnetwork.PublicIPAddress
		calls         int
		err           error
	}
	type subnetGetFixture struct {
		resourceGroup string
		subnet        *armnetwork.Subnet
		err           error
	}
	ipv4Subnet := &armnetwork.Subnet{Properties: &armnetwork.SubnetPropertiesFormat{AddressPrefixes: to.SliceOfPtrs("10.0.0.0/24")}}
	ipv6Subnet := &armnetwork.Subnet{Properties: &armnetwork.SubnetPropertiesFormat{AddressPrefixes: to.SliceOfPtrs("fd00::/64")}}
	dualStackSubnet := &armnetwork.Subnet{Properties: &armnetwork.SubnetPropertiesFormat{AddressPrefixes: to.SliceOfPtrs("10.0.0.0/24", "fd00::/64")}}
	nonConflictingGeneratedPIPFixture := []publicIPListFixture{{
		resourceGroup: "rg",
		publicIPs:     withNonConflictingGeneratedPIP(),
		calls:         1,
	}}
	tests := []struct {
		name          string
		service       v1.Service
		managedLBs    []*armnetwork.LoadBalancer
		publicIPLists []publicIPListFixture
		subnetGet     *subnetGetFixture
		expectedError string
	}{
		{
			name:    "allows Service without additional public IP annotation",
			service: k8sFx.Service().Build(),
		},
		{
			name: "returns error for invalid additional public IP annotation",
			service: k8sFx.Service().
				WithAdditionalPublicIPs("not-an-ip").
				Build(),
			expectedError: `invalid service annotation service.beta.kubernetes.io/azure-additional-public-ips:not-an-ip`,
		},
		{
			name: "allows additional IP when there are no managed load balancers",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			publicIPLists: nonConflictingGeneratedPIPFixture,
		},
		{
			name: "allows external Service with private additional IP without subnet lookup",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalPrivateIPv4).
				Build(),
			publicIPLists: nonConflictingGeneratedPIPFixture,
		},
		{
			name: "allows additional IP when generated PIP is absent",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			publicIPLists: []publicIPListFixture{{
				resourceGroup: "rg",
				calls:         2,
			}},
		},
		{
			name: "allows additional IP when managed load balancer is nil",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			managedLBs:    []*armnetwork.LoadBalancer{nil},
			publicIPLists: nonConflictingGeneratedPIPFixture,
		},
		{
			name: "allows additional IP when managed load balancer has no properties",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			managedLBs: []*armnetwork.LoadBalancer{{
				Name: ptr.To(testClusterName),
			}},
			publicIPLists: nonConflictingGeneratedPIPFixture,
		},
		{
			name: "allows additional IP when managed load balancer has no frontends",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			managedLBs:    managedLBs(),
			publicIPLists: nonConflictingGeneratedPIPFixture,
		},
		{
			name: "rejects IPv4 additional IP matching desired PIP selected by name before frontend creation",
			service: k8sFx.Service().
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				WithPIPName(v1.IPv4Protocol, "desired-pip").
				Build(),
			publicIPLists: []publicIPListFixture{{
				resourceGroup: "rg",
				publicIPs:     desiredPIP("desired-pip", additionalIPv4, armnetwork.IPVersionIPv4),
				calls:         1,
			}},
			expectedError: `additional public IPs [203.0.113.10] conflict with frontends of managed load balancers`,
		},
		{
			name: "rejects IPv4 additional IP matching desired PIP selected by address before frontend creation",
			service: k8sFx.Service().
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				WithLoadBalancerIP(v1.IPv4Protocol, additionalIPv4).
				Build(),
			publicIPLists: []publicIPListFixture{{
				resourceGroup: "rg",
				publicIPs:     desiredPIP("desired-pip", additionalIPv4, armnetwork.IPVersionIPv4),
				calls:         1,
			}},
			expectedError: `additional public IPs [203.0.113.10] conflict with frontends of managed load balancers`,
		},
		{
			name: "rejects IPv4 additional IP matching desired PIP selected by spec before frontend creation",
			service: k8sFx.Service().
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				WithSpecLoadBalancerIP(additionalIPv4).
				Build(),
			publicIPLists: []publicIPListFixture{{
				resourceGroup: "rg",
				publicIPs:     desiredPIP("desired-pip", additionalIPv4, armnetwork.IPVersionIPv4),
				calls:         1,
			}},
			expectedError: `additional public IPs [203.0.113.10] conflict with frontends of managed load balancers`,
		},
		{
			name: "rejects IPv6 additional IP matching desired PIP selected by name before frontend creation",
			service: k8sFx.Service().
				WithIPFamilies(v1.IPv6Protocol).
				WithAdditionalPublicIPs(additionalIPv6).
				WithPIPName(v1.IPv6Protocol, "desired-pip").
				Build(),
			publicIPLists: []publicIPListFixture{{
				resourceGroup: "rg",
				publicIPs:     desiredPIP("desired-pip", additionalIPv6, armnetwork.IPVersionIPv6),
				calls:         1,
			}},
			expectedError: `additional public IPs [2001:db8::10] conflict with frontends of managed load balancers`,
		},
		{
			name: "rejects IPv6 additional IP matching desired PIP selected by address before frontend creation",
			service: k8sFx.Service().
				WithIPFamilies(v1.IPv6Protocol).
				WithAdditionalPublicIPs(additionalIPv6).
				WithLoadBalancerIP(v1.IPv6Protocol, additionalIPv6).
				Build(),
			publicIPLists: []publicIPListFixture{{
				resourceGroup: "rg",
				publicIPs:     desiredPIP("desired-pip", additionalIPv6, armnetwork.IPVersionIPv6),
				calls:         1,
			}},
			expectedError: `additional public IPs [2001:db8::10] conflict with frontends of managed load balancers`,
		},
		{
			name: "rejects IPv6 additional IP matching desired PIP selected by spec before frontend creation",
			service: k8sFx.Service().
				WithIPFamilies(v1.IPv6Protocol).
				WithAdditionalPublicIPs(additionalIPv6).
				WithSpecLoadBalancerIP(additionalIPv6).
				Build(),
			publicIPLists: []publicIPListFixture{{
				resourceGroup: "rg",
				publicIPs:     desiredPIP("desired-pip", additionalIPv6, armnetwork.IPVersionIPv6),
				calls:         1,
			}},
			expectedError: `additional public IPs [2001:db8::10] conflict with frontends of managed load balancers`,
		},
		{
			name: "rejects additional IP matching desired PIP in another resource group before frontend creation",
			service: k8sFx.Service().
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				WithPIPName(v1.IPv4Protocol, "desired-pip").
				WithLoadBalancerResourceGroup("desired-pip-rg").
				Build(),
			publicIPLists: []publicIPListFixture{{
				resourceGroup: "desired-pip-rg",
				publicIPs:     desiredPIP("desired-pip", additionalIPv4, armnetwork.IPVersionIPv4),
				calls:         1,
			}},
			expectedError: `additional public IPs [203.0.113.10] conflict with frontends of managed load balancers`,
		},
		{
			name: "rejects dual-stack additional IPs matching desired PIPs before frontend creation",
			service: k8sFx.Service().
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithAdditionalPublicIPs(additionalIPv4, additionalIPv6).
				WithPIPName(v1.IPv4Protocol, "desired-pip-v4").
				WithPIPName(v1.IPv6Protocol, "desired-pip-v6").
				Build(),
			publicIPLists: []publicIPListFixture{{
				resourceGroup: "rg",
				publicIPs:     append(desiredPIP("desired-pip-v4", additionalIPv4, armnetwork.IPVersionIPv4), desiredPIP("desired-pip-v6", additionalIPv6, armnetwork.IPVersionIPv6)...),
				calls:         1,
			}},
			expectedError: `additional public IPs [203.0.113.10 2001:db8::10] conflict with frontends of managed load balancers`,
		},
		{
			name: "rejects additional IP matching existing generated PIP before frontend creation",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			publicIPLists: []publicIPListFixture{{
				resourceGroup: "rg",
				publicIPs:     desiredPIP("testCluster-aservice1", additionalIPv4, armnetwork.IPVersionIPv4),
				calls:         1,
			}},
			expectedError: `additional public IPs [203.0.113.10] conflict with frontends of managed load balancers`,
		},
		{
			name: "rejects additional IP matching existing prefix-backed generated PIP before frontend creation",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				WithPIPPrefixID(v1.IPv4Protocol, "/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPPrefixes/prefix").
				Build(),
			publicIPLists: []publicIPListFixture{{
				resourceGroup: "rg",
				publicIPs: []*armnetwork.PublicIPAddress{{
					Name: ptr.To("testCluster-aservice1-prefix"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress:                ptr.To(additionalIPv4),
						PublicIPAddressVersion:   ptr.To(armnetwork.IPVersionIPv4),
						PublicIPAllocationMethod: ptr.To(armnetwork.IPAllocationMethodStatic),
						PublicIPPrefix: &armnetwork.SubResource{ID: ptr.To(
							"/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPPrefixes/prefix",
						)},
					},
				}},
				calls: 1,
			}},
			expectedError: `additional public IPs [203.0.113.10] conflict with frontends of managed load balancers`,
		},
		{
			name: "allows additional IP not matching desired PIP before frontend creation",
			service: k8sFx.Service().
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				WithLoadBalancerIP(v1.IPv4Protocol, "198.51.100.10").
				Build(),
			publicIPLists: []publicIPListFixture{{
				resourceGroup: "rg",
				publicIPs:     desiredPIP("desired-pip", "198.51.100.10", armnetwork.IPVersionIPv4),
				calls:         1,
			}},
		},
		{
			name: "returns error when desired public IP selection is invalid",
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				WithLoadBalancerIP(v1.IPv4Protocol, "not-an-ip").
				Build(),
			expectedError: `determine public IP for service "default/service1": external Service "default/service1" has invalid LoadBalancer IP "not-an-ip"`,
		},
		{
			name: "returns error when lookup of desired PIP fails",
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				WithPIPName(v1.IPv4Protocol, "desired-pip").
				Build(),
			publicIPLists: []publicIPListFixture{{
				resourceGroup: "rg",
				calls:         1,
				err:           errors.New("list desired PIP failed"),
			}},
			expectedError: `get public IP "desired-pip" selected by service "default/service1": list desired PIP failed`,
		},
		{
			name: "returns error when desired PIP selected by name is missing after cache refresh",
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				WithPIPName(v1.IPv4Protocol, "desired-pip").
				Build(),
			publicIPLists: []publicIPListFixture{{
				resourceGroup: "rg",
				calls:         2,
			}},
			expectedError: `public IP "desired-pip" selected by service "default/service1" was not found in resource group "rg"`,
		},
		{
			name: "returns error when desired PIP has no address",
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				WithPIPName(v1.IPv4Protocol, "desired-pip").
				Build(),
			publicIPLists: []publicIPListFixture{{
				resourceGroup: "rg",
				publicIPs: []*armnetwork.PublicIPAddress{{
					Name:       ptr.To("desired-pip"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{},
				}},
				calls: 1,
			}},
			expectedError: `public IP "desired-pip" selected by service "default/service1" has no IP address`,
		},
		{
			name: "returns error when desired PIP has invalid address",
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				WithPIPName(v1.IPv4Protocol, "desired-pip").
				Build(),
			publicIPLists: []publicIPListFixture{{
				resourceGroup: "rg",
				publicIPs: []*armnetwork.PublicIPAddress{{
					Name: ptr.To("desired-pip"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress: ptr.To("not-an-ip"),
					},
				}},
				calls: 1,
			}},
			expectedError: `parse public IP "not-an-ip" selected by service "default/service1"`,
		},
		{
			name: "allows internal Service requiring dynamic private IP without subnet lookup",
			service: k8sFx.Service().
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalPrivateIPv4).
				WithInternalEnabled().
				Build(),
		},
		{
			name: "rejects internal IPv4 additional IP selected from Service status inside selected subnet before frontend creation",
			service: k8sFx.Service().
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalPrivateIPv4).
				WithInternalEnabled().
				WithIngressIPs([]string{"203.0.113.20", additionalPrivateIPv4}).
				Build(),
			subnetGet:     &subnetGetFixture{resourceGroup: "vnet-rg", subnet: ipv4Subnet},
			expectedError: `additional public IPs [10.0.0.10] conflict with frontends of managed load balancers`,
		},
		{
			name: "rejects internal IPv6 additional IP selected from Service status inside selected subnet before frontend creation",
			service: k8sFx.Service().
				WithIPFamilies(v1.IPv6Protocol).
				WithAdditionalPublicIPs(additionalPrivateIPv6).
				WithInternalEnabled().
				WithIngressIPs([]string{"2001:db8::20", additionalPrivateIPv6}).
				Build(),
			subnetGet:     &subnetGetFixture{subnet: ipv6Subnet},
			expectedError: `additional public IPs [fd00::10] conflict with frontends of managed load balancers`,
		},
		{
			name: "rejects dual-stack internal additional IPs selected from Service status inside selected subnet with one subnet lookup",
			service: k8sFx.Service().
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithAdditionalPublicIPs(additionalPrivateIPv4, additionalPrivateIPv6).
				WithInternalEnabled().
				WithIngressIPs([]string{"203.0.113.20", "2001:db8::20", additionalPrivateIPv4, additionalPrivateIPv6}).
				Build(),
			subnetGet:     &subnetGetFixture{subnet: dualStackSubnet},
			expectedError: `additional public IPs [10.0.0.10 fd00::10] conflict with frontends of managed load balancers`,
		},
		{
			name: "allows internal IPv4 additional IP in Service status outside selected subnet",
			service: k8sFx.Service().
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				WithInternalEnabled().
				WithIngressIPs([]string{additionalIPv4}).
				Build(),
			subnetGet: &subnetGetFixture{subnet: ipv4Subnet},
		},
		{
			name: "returns error when lookup of subnet for status-derived internal IP fails",
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalPrivateIPv4).
				WithInternalEnabled().
				WithIngressIPs([]string{additionalPrivateIPv4}).
				Build(),
			subnetGet:     &subnetGetFixture{err: errors.New("get subnet failed")},
			expectedError: `get subnet "subnet" selected by service "default/service1": get subnet failed`,
		},
		{
			name: "returns error when subnet for status-derived internal IP is missing",
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalPrivateIPv4).
				WithInternalEnabled().
				WithIngressIPs([]string{additionalPrivateIPv4}).
				Build(),
			subnetGet:     &subnetGetFixture{err: &azcore.ResponseError{StatusCode: http.StatusNotFound}},
			expectedError: `subnet "subnet" selected by service "default/service1" was not found in virtual network "vnet"`,
		},
		{
			name: "rejects internal IPv4 additional IP matching desired static private IP selected by annotation before frontend creation",
			service: k8sFx.Service().
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalPrivateIPv4).
				WithInternalEnabled().
				WithLoadBalancerIP(v1.IPv4Protocol, additionalPrivateIPv4).
				Build(),
			expectedError: `additional public IPs [10.0.0.10] conflict with frontends of managed load balancers`,
		},
		{
			name: "rejects internal IPv4 additional IP matching desired static private IP selected by spec before frontend creation",
			service: k8sFx.Service().
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalPrivateIPv4).
				WithInternalEnabled().
				WithSpecLoadBalancerIP(additionalPrivateIPv4).
				Build(),
			expectedError: `additional public IPs [10.0.0.10] conflict with frontends of managed load balancers`,
		},
		{
			name: "rejects internal IPv6 additional IP matching desired static private IP selected by annotation before frontend creation",
			service: k8sFx.Service().
				WithIPFamilies(v1.IPv6Protocol).
				WithAdditionalPublicIPs(additionalPrivateIPv6).
				WithInternalEnabled().
				WithLoadBalancerIP(v1.IPv6Protocol, additionalPrivateIPv6).
				Build(),
			expectedError: `additional public IPs [fd00::10] conflict with frontends of managed load balancers`,
		},
		{
			name: "rejects internal IPv6 additional IP matching desired static private IP selected by spec before frontend creation",
			service: k8sFx.Service().
				WithIPFamilies(v1.IPv6Protocol).
				WithAdditionalPublicIPs(additionalPrivateIPv6).
				WithInternalEnabled().
				WithSpecLoadBalancerIP(additionalPrivateIPv6).
				Build(),
			expectedError: `additional public IPs [fd00::10] conflict with frontends of managed load balancers`,
		},
		{
			name: "rejects dual-stack internal additional IPs matching desired static private IPs before frontend creation",
			service: k8sFx.Service().
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithAdditionalPublicIPs(additionalPrivateIPv4, additionalPrivateIPv6).
				WithInternalEnabled().
				WithLoadBalancerIP(v1.IPv4Protocol, additionalPrivateIPv4).
				WithLoadBalancerIP(v1.IPv6Protocol, additionalPrivateIPv6).
				Build(),
			expectedError: `additional public IPs [10.0.0.10 fd00::10] conflict with frontends of managed load balancers`,
		},
		{
			name: "allows internal additional IP not matching desired static private IP before frontend creation",
			service: k8sFx.Service().
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalPrivateIPv4).
				WithInternalEnabled().
				WithLoadBalancerIP(v1.IPv4Protocol, "10.0.0.20").
				Build(),
		},
		{
			name: "returns error when desired static private IP is invalid",
			service: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalPrivateIPv4).
				WithInternalEnabled().
				WithLoadBalancerIP(v1.IPv4Protocol, "not-an-ip").
				Build(),
			expectedError: `parse private IP "not-an-ip" selected by service "default/service1"`,
		},
		{
			name: "allows additional IP when frontend is nil",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			managedLBs:    managedLBs(nil),
			publicIPLists: nonConflictingGeneratedPIPFixture,
		},
		{
			name: "allows additional IP when frontend has no properties",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			managedLBs: managedLBs(&armnetwork.FrontendIPConfiguration{
				Name: ptr.To("frontend"),
			}),
			publicIPLists: nonConflictingGeneratedPIPFixture,
		},
		{
			name: "allows additional IP while dynamic private IP of frontend on managed LB is unallocated",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			managedLBs: managedLBs(&armnetwork.FrontendIPConfiguration{
				Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
					PrivateIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
				},
			}),
			publicIPLists: nonConflictingGeneratedPIPFixture,
		},
		{
			name: "returns error when static private IP of frontend on managed LB is missing",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			managedLBs: managedLBs(&armnetwork.FrontendIPConfiguration{
				Name: ptr.To("frontend"),
				Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
					PrivateIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
				},
			}),
			publicIPLists: nonConflictingGeneratedPIPFixture,
			expectedError: `managed load balancer "testCluster" frontend "frontend" has no IP address`,
		},
		{
			name: "rejects additional IP matching dynamically allocated private IP of frontend on managed LB",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			managedLBs: managedLBs(&armnetwork.FrontendIPConfiguration{
				Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
					PrivateIPAddress:          ptr.To(additionalIPv4),
					PrivateIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
				},
			}),
			publicIPLists: nonConflictingGeneratedPIPFixture,
			expectedError: `additional public IPs [203.0.113.10] conflict with frontends of managed load balancers`,
		},
		{
			name: "allows additional IP not matching dynamically allocated private IP of frontend on managed LB",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			managedLBs: managedLBs(&armnetwork.FrontendIPConfiguration{
				Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
					PrivateIPAddress:          ptr.To("198.51.100.10"),
					PrivateIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
				},
			}),
			publicIPLists: nonConflictingGeneratedPIPFixture,
		},
		{
			name: "rejects additional IP matching static private IP of frontend on managed LB",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			managedLBs: managedLBs(&armnetwork.FrontendIPConfiguration{
				Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
					PrivateIPAddress:          ptr.To(additionalIPv4),
					PrivateIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
				},
			}),
			publicIPLists: nonConflictingGeneratedPIPFixture,
			expectedError: `additional public IPs [203.0.113.10] conflict with frontends of managed load balancers`,
		},
		{
			name: "reports duplicate conflicting additional IP once",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4, additionalIPv4).
				Build(),
			managedLBs: managedLBs(&armnetwork.FrontendIPConfiguration{
				Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
					PrivateIPAddress:          ptr.To(additionalIPv4),
					PrivateIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
				},
			}),
			publicIPLists: nonConflictingGeneratedPIPFixture,
			expectedError: `additional public IPs [203.0.113.10] conflict with frontends of managed load balancers`,
		},
		{
			name: "allows additional IP not matching static private IP of frontend on managed LB",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			managedLBs: managedLBs(&armnetwork.FrontendIPConfiguration{
				Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
					PrivateIPAddress:          ptr.To("198.51.100.10"),
					PrivateIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
				},
			}),
			publicIPLists: nonConflictingGeneratedPIPFixture,
		},
		{
			name: "returns error when private IP of frontend on managed LB is invalid",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			managedLBs: managedLBs(&armnetwork.FrontendIPConfiguration{
				Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
					PrivateIPAddress: ptr.To("not-an-ip"),
				},
			}),
			publicIPLists: nonConflictingGeneratedPIPFixture,
			expectedError: `parse managed load balancer "testCluster" frontend IP "not-an-ip"`,
		},
		{
			name: "rejects IPv4 additional IP matching PIP referenced by frontend on managed LB",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			managedLBs: managedLBs(publicFrontend("rg", "pip-v4")),
			publicIPLists: []publicIPListFixture{{
				resourceGroup: "rg",
				publicIPs: withNonConflictingGeneratedPIP(&armnetwork.PublicIPAddress{
					Name: ptr.To("pip-v4"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress:              ptr.To(additionalIPv4),
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
					},
				}),
				calls: 1,
			}},
			expectedError: `additional public IPs [203.0.113.10] conflict with frontends of managed load balancers`,
		},
		{
			name: "allows IPv4 additional IP not matching PIP referenced by frontend on managed LB",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			managedLBs: managedLBs(publicFrontend("rg", "pip-v4")),
			publicIPLists: []publicIPListFixture{{
				resourceGroup: "rg",
				publicIPs: withNonConflictingGeneratedPIP(&armnetwork.PublicIPAddress{
					Name: ptr.To("pip-v4"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress:              ptr.To("198.51.100.10"),
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
					},
				}),
				calls: 1,
			}},
		},
		{
			name: "rejects IPv6 additional IP matching PIP referenced by frontend on managed LB",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv6).
				Build(),
			managedLBs: managedLBs(publicFrontend("rg", "pip-v6")),
			publicIPLists: []publicIPListFixture{{
				resourceGroup: "rg",
				publicIPs: withNonConflictingGeneratedPIP(&armnetwork.PublicIPAddress{
					Name: ptr.To("pip-v6"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress:              ptr.To(additionalIPv6),
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv6),
					},
				}),
				calls: 1,
			}},
			expectedError: `additional public IPs [2001:db8::10] conflict with frontends of managed load balancers`,
		},
		{
			name: "allows IPv6 additional IP not matching PIP referenced by frontend on managed LB",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv6).
				Build(),
			managedLBs: managedLBs(publicFrontend("rg", "pip-v6")),
			publicIPLists: []publicIPListFixture{{
				resourceGroup: "rg",
				publicIPs: withNonConflictingGeneratedPIP(&armnetwork.PublicIPAddress{
					Name: ptr.To("pip-v6"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress:              ptr.To("2001:db8::20"),
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv6),
					},
				}),
				calls: 1,
			}},
		},
		{
			name: "rejects additional IP matching PIP in another resource group referenced by frontend on managed LB",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			managedLBs: managedLBs(publicFrontend("FRONTEND-rg", "pip")),
			publicIPLists: []publicIPListFixture{
				{resourceGroup: "rg", publicIPs: withNonConflictingGeneratedPIP(), calls: 1},
				{
					resourceGroup: "frontend-rg",
					publicIPs: []*armnetwork.PublicIPAddress{{
						Name: ptr.To("pip"),
						Properties: &armnetwork.PublicIPAddressPropertiesFormat{
							IPAddress: ptr.To(additionalIPv4),
						},
					}},
					calls: 1,
				},
			},
			expectedError: `additional public IPs [203.0.113.10] conflict with frontends of managed load balancers`,
		},
		{
			name: "returns error when frontend on managed LB has PIP reference without ID",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			managedLBs: managedLBs(&armnetwork.FrontendIPConfiguration{
				Name: ptr.To("frontend"),
				Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
					PublicIPAddress: &armnetwork.PublicIPAddress{},
				},
			}),
			publicIPLists: nonConflictingGeneratedPIPFixture,
			expectedError: `managed load balancer "testCluster" frontend "frontend" has no public IP ID`,
		},
		{
			name: "returns error when frontend on managed LB has malformed PIP reference ID",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			managedLBs: managedLBs(&armnetwork.FrontendIPConfiguration{
				Name: ptr.To("frontend"),
				Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
					PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("not-an-arm-id")},
				},
			}),
			publicIPLists: nonConflictingGeneratedPIPFixture,
			expectedError: `get public IP resource group from ID for managed load balancer "testCluster" frontend "frontend"`,
		},
		{
			name: "returns error when frontend PIP ID on managed LB has no resource name",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			managedLBs: managedLBs(&armnetwork.FrontendIPConfiguration{
				Name: ptr.To("frontend"),
				Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
					PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To(
						"/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/",
					)},
				},
			}),
			publicIPLists: nonConflictingGeneratedPIPFixture,
			expectedError: `get public IP name from ID for managed load balancer "testCluster" frontend "frontend"`,
		},
		{
			name: "returns error when frontend PIP reference on managed LB targets different resource type",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			managedLBs: managedLBs(&armnetwork.FrontendIPConfiguration{
				Name: ptr.To("frontend"),
				Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
					PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To(
						"/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPPrefixes/prefix",
					)},
				},
			}),
			publicIPLists: nonConflictingGeneratedPIPFixture,
			expectedError: `get public IP resource group from ID for managed load balancer "testCluster" frontend "frontend"`,
		},
		{
			name: "returns error when lookup of PIP referenced by frontend on managed LB fails",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			managedLBs: managedLBs(publicFrontend("frontend-rg", "pip")),
			publicIPLists: []publicIPListFixture{
				{resourceGroup: "rg", publicIPs: withNonConflictingGeneratedPIP(), calls: 1},
				{resourceGroup: "frontend-rg", calls: 1, err: errors.New("list public IPs failed")},
			},
			expectedError: `get public IP "pip" for managed load balancer "testCluster": list public IPs failed`,
		},
		{
			name: "returns error when PIP referenced by frontend on managed LB is missing after cache refresh",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			managedLBs: managedLBs(publicFrontend("rg", "missing-pip")),
			publicIPLists: []publicIPListFixture{{
				resourceGroup: "rg",
				publicIPs:     withNonConflictingGeneratedPIP(),
				calls:         2,
			}},
			expectedError: `public IP "missing-pip" for managed load balancer "testCluster" was not found`,
		},
		{
			name: "returns error when PIP referenced by frontend on managed LB has no address",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			managedLBs: managedLBs(publicFrontend("rg", "pip")),
			publicIPLists: []publicIPListFixture{{
				resourceGroup: "rg",
				publicIPs: withNonConflictingGeneratedPIP(&armnetwork.PublicIPAddress{
					Name:       ptr.To("pip"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{},
				}),
				calls: 1,
			}},
			expectedError: `public IP "pip" for managed load balancer "testCluster" has no IP address`,
		},
		{
			name: "returns error when PIP referenced by frontend on managed LB has invalid address",
			service: k8sFx.Service().
				WithUID("service1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAdditionalPublicIPs(additionalIPv4).
				Build(),
			managedLBs: managedLBs(publicFrontend("rg", "pip")),
			publicIPLists: []publicIPListFixture{{
				resourceGroup: "rg",
				publicIPs: withNonConflictingGeneratedPIP(&armnetwork.PublicIPAddress{
					Name: ptr.To("pip"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress: ptr.To("not-an-ip"),
					},
				}),
				calls: 1,
			}},
			expectedError: `parse public IP "not-an-ip" for managed load balancer "testCluster"`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			az := GetTestCloud(ctrl)
			service := test.service
			for _, fixture := range test.publicIPLists {
				az.NetworkClientFactory.GetPublicIPAddressClient().(*mock_publicipaddressclient.MockInterface).
					EXPECT().List(gomock.Any(), fixture.resourceGroup).
					Return(fixture.publicIPs, fixture.err).
					Times(fixture.calls)
			}
			if subnetGet := test.subnetGet; subnetGet != nil {
				vnetResourceGroup := az.ResourceGroup
				if subnetGet.resourceGroup != "" {
					az.VnetResourceGroup = subnetGet.resourceGroup
					vnetResourceGroup = subnetGet.resourceGroup
				}
				az.subnetRepo.(*subnet.MockRepository).EXPECT().Get(gomock.Any(), vnetResourceGroup, "vnet", "subnet").Return(subnetGet.subnet, subnetGet.err).Times(1)
			}

			err := az.validateAdditionalPublicIPs(context.Background(), testClusterName, &service, test.managedLBs)
			if test.expectedError == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, test.expectedError)
			}
		})
	}
}

func TestSafeDeletePublicIP(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	testCases := []struct {
		desc          string
		pip           *armnetwork.PublicIPAddress
		lb            *armnetwork.LoadBalancer
		listError     error
		expectedError error
	}{
		{
			desc: "safeDeletePublicIP shall delete corresponding ip configurations and lb rules",
			pip: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPConfiguration: &armnetwork.IPConfiguration{
						ID: ptr.To("id1"),
					},
				},
			},
			lb: &armnetwork.LoadBalancer{
				Name: ptr.To("lb1"),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
						{
							ID: ptr.To("id1"),
							Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
								LoadBalancingRules: []*armnetwork.SubResource{{ID: ptr.To("rules1")}},
							},
						},
					},
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{{ID: ptr.To("rules1")}},
				},
			},
		},
		{
			desc: "safeDeletePublicIP should return error if failed to list pip",
			pip: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPConfiguration: &armnetwork.IPConfiguration{
						ID: ptr.To("id1"),
					},
				},
			},
			listError:     &azcore.ResponseError{ErrorCode: "error"},
			expectedError: &azcore.ResponseError{ErrorCode: "error"},
		},
	}

	for _, test := range testCases {
		t.Run(test.desc, func(t *testing.T) {
			az := GetTestCloud(ctrl)
			mockPIPsClient := az.NetworkClientFactory.GetPublicIPAddressClient().(*mock_publicipaddressclient.MockInterface)
			if test.pip != nil &&
				test.pip.Properties != nil &&
				test.pip.Properties.IPConfiguration != nil {
				mockPIPsClient.EXPECT().List(gomock.Any(), gomock.Any()).Return([]*armnetwork.PublicIPAddress{test.pip}, test.listError)
			}
			mockPIPsClient.EXPECT().CreateOrUpdate(gomock.Any(), "rg", "pip1", gomock.Any()).Return(nil, nil).AnyTimes()
			mockPIPsClient.EXPECT().Delete(gomock.Any(), "rg", "pip1").Return(nil).AnyTimes()
			_, err := az.NetworkClientFactory.GetPublicIPAddressClient().CreateOrUpdate(context.TODO(), "rg", "pip1", armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPConfiguration: &armnetwork.IPConfiguration{
						ID: ptr.To("id1"),
					},
				},
			})
			assert.NoError(t, err)
			service := fixture.NewFixture().Kubernetes().Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test1").
				WithUID("test1").
				Build()
			if test.listError == nil {
				mockLBsClient := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
				mockLBsClient.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
			}
			rerr := az.safeDeletePublicIP(context.TODO(), &service, "rg", test.pip, test.lb)
			if test.expectedError == nil {
				assert.Equal(t, 0, len(test.lb.Properties.FrontendIPConfigurations))
				assert.Equal(t, 0, len(test.lb.Properties.LoadBalancingRules))
				assert.NoError(t, rerr)
			} else {
				assert.Equal(t, rerr.Error(), test.listError.Error())
			}
		})
	}
}

func TestReconcilePublicIPsCommon(t *testing.T) {
	deleteUnwantedPIPsAndCreateANewOneclientGet := func(client *mock_publicipaddressclient.MockInterface) {
		client.EXPECT().Get(gomock.Any(), "rg", "testCluster-atest1", gomock.Any()).Return(&armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-atest1")}, nil).Times(1)
		client.EXPECT().Get(gomock.Any(), "rg", "testCluster-atest1-IPv6", gomock.Any()).Return(&armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-atest1-IPv6")}, nil).Times(1)
	}
	getPIPAddMissingOne := func(client *mock_publicipaddressclient.MockInterface) {
		client.EXPECT().Get(gomock.Any(), "rg", "testCluster-atest1-IPv6", gomock.Any()).Return(&armnetwork.PublicIPAddress{ID: ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-atest1-IPv6")}, nil).Times(1)
	}

	testCases := []struct {
		desc                        string
		annotations                 map[string]string
		existingPIPs                []*armnetwork.PublicIPAddress
		wantLb                      bool
		enableIPTagMutation         bool
		createOrUpdateErr           error
		expectedIDs                 []string
		expectedPIPs                []*armnetwork.PublicIPAddress // len(expectedPIPs) <= 2
		expectedError               bool
		expectedCreateOrUpdateCount int
		expectedDeleteCount         int
		expectedDeleteCalls         map[string]int
		expectedClientGet           *func(client *mock_publicipaddressclient.MockInterface)
	}{
		{
			desc:                        "shall return nil if there's no pip in service",
			wantLb:                      false,
			expectedCreateOrUpdateCount: 0,
			expectedDeleteCount:         0,
		},
		{
			desc:   "shall return nil if no pip is owned by service",
			wantLb: false,
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip1"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip1"),
				},
			},
			expectedCreateOrUpdateCount: 0,
			expectedDeleteCount:         0,
		},
		{
			desc:   "shall delete unwanted pips and create new ones",
			wantLb: true,
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip1"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip1"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress: ptr.To("1.2.3.4"),
					},
				},
				{
					Name: ptr.To("pip1-IPv6"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip1-IPv6"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress: ptr.To("fd00::eef0"),
					},
				},
			},
			expectedIDs: []string{
				"/subscriptions/subscription/resourceGroups/rg/providers/" +
					"Microsoft.Network/publicIPAddresses/testCluster-atest1",
				"/subscriptions/subscription/resourceGroups/rg/providers/" +
					"Microsoft.Network/publicIPAddresses/testCluster-atest1-IPv6",
			},
			expectedCreateOrUpdateCount: 2,
			expectedDeleteCount:         2,
			expectedClientGet:           &deleteUnwantedPIPsAndCreateANewOneclientGet,
		},
		{
			desc:        "shall report error if the given PIP name doesn't exist in the resource group",
			wantLb:      true,
			annotations: map[string]string{consts.ServiceAnnotationPIPNameDualStack[false]: "testPIP"},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip1"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip1"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
				},
				{
					Name: ptr.To("pip2"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip2"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
				},
			},
			expectedError:               true,
			expectedCreateOrUpdateCount: 0,
			expectedDeleteCount:         0,
		},
		{
			desc:   "shall delete unwanted PIP when given the name of desired PIP",
			wantLb: true,
			annotations: map[string]string{
				consts.ServiceAnnotationPIPNameDualStack[false]: "testPIP",
				consts.ServiceAnnotationPIPNameDualStack[true]:  "testPIP-IPv6",
			},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip1"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip1"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
						IPAddress:              ptr.To("1.2.3.4"),
					},
				},
				{
					Name: ptr.To("pip2"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip2"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
						IPAddress:              ptr.To("1.2.3.4"),
					},
				},
				{
					Name: ptr.To("testPIP"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testPIP"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
						IPAddress:              ptr.To("1.2.3.4"),
					},
				},
				{
					Name: ptr.To("testPIP-IPv6"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testPIP-IPv6"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
						IPAddress:                ptr.To("fd00::eef0"),
					},
				},
			},
			expectedPIPs: []*armnetwork.PublicIPAddress{
				{
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testPIP"),
					Name: ptr.To("testPIP"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
						IPAddress:              ptr.To("1.2.3.4"),
					},
				},
				{
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testPIP-IPv6"),
					Name: ptr.To("testPIP-IPv6"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
						IPAddress:                ptr.To("fd00::eef0"),
					},
				},
			},
			expectedCreateOrUpdateCount: 0,
			expectedDeleteCount:         2,
		},
		{
			desc:   "shall not delete unwanted PIP when there are other service references",
			wantLb: true,
			annotations: map[string]string{
				consts.ServiceAnnotationPIPNameDualStack[false]: "testPIP",
				consts.ServiceAnnotationPIPNameDualStack[true]:  "testPIP-IPv6",
			},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip1"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip1"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
						IPAddress:              ptr.To("1.2.3.4"),
					},
				},
				{
					Name: ptr.To("pip2"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip2"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1,default/test2")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
						IPAddress:              ptr.To("1.2.3.4"),
					},
				},
				{
					Name: ptr.To("pip1-IPv6"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip1-IPv6"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv6),
						IPAddress:              ptr.To("fd00::eef0"),
					},
				},
				{
					Name: ptr.To("pip2-IPv6"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip2-IPv6"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1,default/test2")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv6),
						IPAddress:              ptr.To("fd00::eef0"),
					},
				},
				{
					Name: ptr.To("testPIP"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testPIP"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
						IPAddress:              ptr.To("1.2.3.4"),
					},
				},
				{
					Name: ptr.To("testPIP-IPv6"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testPIP-IPv6"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
						IPAddress:                ptr.To("fd00::eef0"),
					},
				},
			},
			expectedPIPs: []*armnetwork.PublicIPAddress{
				{
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testPIP"),
					Name: ptr.To("testPIP"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
						IPAddress:              ptr.To("1.2.3.4"),
					},
				},
				{
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testPIP-IPv6"),
					Name: ptr.To("testPIP-IPv6"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
						IPAddress:                ptr.To("fd00::eef0"),
					},
				},
			},
			expectedCreateOrUpdateCount: 0,
			expectedDeleteCount:         2,
		},
		{
			desc:                "shall delete unwanted pips and update IP tags on existing pips in-place",
			wantLb:              true,
			enableIPTagMutation: true,
			annotations: map[string]string{
				consts.ServiceAnnotationPIPNameDualStack[false]: "testPIP",
				consts.ServiceAnnotationPIPNameDualStack[true]:  "testPIP-IPv6",
				consts.ServiceAnnotationIPTagsForPublicIP:       "FirstPartyUsage=/NonProd",
			},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip1"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip1"),
					Tags: map[string]*string{
						consts.ServiceTagKey:       ptr.To("default/test1"),
						consts.LegacyServiceTagKey: ptr.To("foo"), // It should be ignored when ServiceTagKey is present.
					},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
						IPAddress:              ptr.To("1.2.3.4"),
					},
				},
				{
					Name: ptr.To("pip2"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip2"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
						IPAddress:              ptr.To("1.2.3.4"),
					},
				},
				{
					Name: ptr.To("testPIP"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testPIP"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv4),
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
						IPAddress:                ptr.To("1.2.3.4"),
					},
				},
				{
					Name: ptr.To("testPIP-IPv6"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testPIP-IPv6"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
						IPAddress:                ptr.To("fd00::eef0"),
					},
				},
			},
			expectedPIPs: []*armnetwork.PublicIPAddress{
				{
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testPIP"),
					Name: ptr.To("testPIP"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv4),
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
						IPAddress:                ptr.To("1.2.3.4"),
						IPTags: []*armnetwork.IPTag{
							{
								IPTagType: ptr.To("FirstPartyUsage"),
								Tag:       ptr.To("/NonProd"),
							},
						},
					},
				},
				{
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testPIP-IPv6"),
					Name: ptr.To("testPIP-IPv6"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
						IPAddress:                ptr.To("fd00::eef0"),
						IPTags: []*armnetwork.IPTag{
							{
								IPTagType: ptr.To("FirstPartyUsage"),
								Tag:       ptr.To("/NonProd"),
							},
						},
					},
				},
			},
			expectedCreateOrUpdateCount: 2,
			expectedDeleteCount:         2,
			expectedDeleteCalls: map[string]int{
				"testPIP":      0,
				"testPIP-IPv6": 0,
				"pip1":         1,
				"pip2":         1,
			},
		},
		{
			desc:   "shall preserve existing pips, when the existing pips IP tags do match",
			wantLb: true,
			annotations: map[string]string{
				consts.ServiceAnnotationPIPNameDualStack[false]: "testPIP",
				consts.ServiceAnnotationPIPNameDualStack[true]:  "testPIP-IPv6",
				consts.ServiceAnnotationIPTagsForPublicIP:       "tag1=tag1value",
			},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("testPIP"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testPIP"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv4),
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
						IPTags: []*armnetwork.IPTag{
							{
								IPTagType: ptr.To("tag1"),
								Tag:       ptr.To("tag1value"),
							},
						},
						IPAddress: ptr.To("1.2.3.4"),
					},
				},
				{
					Name: ptr.To("testPIP-IPv6"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testPIP-IPv6"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
						IPTags: []*armnetwork.IPTag{
							{
								IPTagType: ptr.To("tag1"),
								Tag:       ptr.To("tag1value"),
							},
						},
						IPAddress: ptr.To("fd00::eef0"),
					},
				},
			},
			expectedPIPs: []*armnetwork.PublicIPAddress{
				{
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testPIP"),
					Name: ptr.To("testPIP"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv4),
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
						IPTags: []*armnetwork.IPTag{
							{
								IPTagType: ptr.To("tag1"),
								Tag:       ptr.To("tag1value"),
							},
						},
						IPAddress: ptr.To("1.2.3.4"),
					},
				},
				{
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testPIP-IPv6"),
					Name: ptr.To("testPIP-IPv6"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
						IPTags: []*armnetwork.IPTag{
							{
								IPTagType: ptr.To("tag1"),
								Tag:       ptr.To("tag1value"),
							},
						},
						IPAddress: ptr.To("fd00::eef0"),
					},
				},
			},
			expectedCreateOrUpdateCount: 0,
			expectedDeleteCount:         0,
		},
		{
			desc:   "shall find the PIP by given name and shall not delete the PIP which is not owned by service",
			wantLb: true,
			annotations: map[string]string{
				consts.ServiceAnnotationPIPNameDualStack[false]: "testPIP",
				consts.ServiceAnnotationPIPNameDualStack[true]:  "testPIP-IPv6",
			},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip1"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip1"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
						IPAddress:              ptr.To("1.2.3.4"),
					},
				},
				{
					Name: ptr.To("pip2"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip2"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
						IPAddress:              ptr.To("1.2.3.4"),
					},
				},
				{
					Name: ptr.To("testPIP"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testPIP"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
						IPAddress:              ptr.To("1.2.3.4"),
					},
				},
				{
					Name: ptr.To("pip2-IPv6"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip2-IPv6"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
						IPAddress:                ptr.To("fd00::eef0"),
					},
				},
				{
					Name: ptr.To("testPIP-IPv6"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testPIP-IPv6"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
						IPAddress:                ptr.To("fd00::eef0"),
					},
				},
			},
			expectedPIPs: []*armnetwork.PublicIPAddress{
				{
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testPIP"),
					Name: ptr.To("testPIP"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
						IPAddress:              ptr.To("1.2.3.4"),
					},
				},
				{
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testPIP-IPv6"),
					Name: ptr.To("testPIP-IPv6"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
						IPAddress:                ptr.To("fd00::eef0"),
					},
				},
			},
			expectedCreateOrUpdateCount: 0,
			expectedDeleteCount:         2,
		},
		{
			desc:   "shall delete the unwanted PIP name from service tag and shall not delete it if there is other reference",
			wantLb: false,
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip1"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip1"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1,default/test2")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress:              ptr.To("1.2.3.4"),
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
					},
				},
				{
					Name: ptr.To("pip1-IPv6"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip1-IPv6"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1,default/test2")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress:                ptr.To("fd00::eef0"),
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
					},
				},
			},
			expectedCreateOrUpdateCount: 2,
		},
		{
			desc:   "shall create the missing one",
			wantLb: true,
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("testCluster-atest1"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-atest1"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
						IPAddress:              ptr.To("1.2.3.4"),
					},
				},
			},
			expectedIDs: []string{
				"/subscriptions/subscription/resourceGroups/rg/providers/" +
					"Microsoft.Network/publicIPAddresses/testCluster-atest1",
				"/subscriptions/subscription/resourceGroups/rg/providers/" +
					"Microsoft.Network/publicIPAddresses/testCluster-atest1-IPv6",
			},
			expectedCreateOrUpdateCount: 1,
			expectedDeleteCount:         0,
			expectedClientGet:           &getPIPAddMissingOne,
		},
		{
			desc:                "mutation enabled + FirstPartyUsage mismatch should update in-place without delete",
			wantLb:              true,
			enableIPTagMutation: true,
			annotations: map[string]string{
				consts.ServiceAnnotationIPTagsForPublicIP: "FirstPartyUsage=/Unprivileged",
			},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("testCluster-atest1"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-atest1"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress:              ptr.To("1.2.3.4"),
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
						IPTags: []*armnetwork.IPTag{
							{IPTagType: ptr.To("FirstPartyUsage"), Tag: ptr.To("/NonProd")},
						},
					},
				},
				{
					Name: ptr.To("testCluster-atest1-IPv6"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-atest1-IPv6"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress:                ptr.To("fd00::eef0"),
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
						IPTags: []*armnetwork.IPTag{
							{IPTagType: ptr.To("FirstPartyUsage"), Tag: ptr.To("/NonProd")},
						},
					},
				},
			},
			expectedPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("testCluster-atest1"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress:              ptr.To("1.2.3.4"),
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
						IPTags: []*armnetwork.IPTag{
							{IPTagType: ptr.To("FirstPartyUsage"), Tag: ptr.To("/Unprivileged")},
						},
					},
				},
				{
					Name: ptr.To("testCluster-atest1-IPv6"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress:                ptr.To("fd00::eef0"),
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
						IPTags: []*armnetwork.IPTag{
							{IPTagType: ptr.To("FirstPartyUsage"), Tag: ptr.To("/Unprivileged")},
						},
					},
				},
			},
			expectedCreateOrUpdateCount: 2,
			expectedDeleteCount:         0,
		},
		{
			desc:                "mutation disabled + IP tag mismatch should delete and recreate",
			wantLb:              true,
			enableIPTagMutation: false,
			annotations: map[string]string{
				consts.ServiceAnnotationIPTagsForPublicIP: "FirstPartyUsage=/Unprivileged",
			},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("testCluster-atest1"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-atest1"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress:              ptr.To("1.2.3.4"),
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
						IPTags: []*armnetwork.IPTag{
							{IPTagType: ptr.To("FirstPartyUsage"), Tag: ptr.To("/NonProd")},
						},
					},
				},
				{
					Name: ptr.To("testCluster-atest1-IPv6"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-atest1-IPv6"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress:                ptr.To("fd00::eef0"),
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
						IPTags: []*armnetwork.IPTag{
							{IPTagType: ptr.To("FirstPartyUsage"), Tag: ptr.To("/NonProd")},
						},
					},
				},
			},
			expectedIDs: []string{
				"/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-atest1",
				"/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-atest1-IPv6",
			},
			expectedCreateOrUpdateCount: 2,
			expectedDeleteCount:         0,
			expectedDeleteCalls: map[string]int{
				"testCluster-atest1":      1,
				"testCluster-atest1-IPv6": 1,
			},
			expectedClientGet: &deleteUnwantedPIPsAndCreateANewOneclientGet,
		},
		{
			desc:                "mutation enabled + non-FirstPartyUsage (RoutingPreference) mismatch should return Azure error after attempted PUT",
			wantLb:              true,
			enableIPTagMutation: true,
			createOrUpdateErr:   errors.New("azure rejected iptags mutation"),
			annotations: map[string]string{
				consts.ServiceAnnotationIPTagsForPublicIP: "RoutingPreference=Invalid",
			},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("testCluster-atest1"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-atest1"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress:              ptr.To("1.2.3.4"),
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
						IPTags: []*armnetwork.IPTag{
							{IPTagType: ptr.To("RoutingPreference"), Tag: ptr.To("Internet")},
						},
					},
				},
				{
					Name: ptr.To("testCluster-atest1-IPv6"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/testCluster-atest1-IPv6"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress:                ptr.To("fd00::eef0"),
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
						IPTags: []*armnetwork.IPTag{
							{IPTagType: ptr.To("RoutingPreference"), Tag: ptr.To("Internet")},
						},
					},
				},
			},
			expectedError:               true,
			expectedCreateOrUpdateCount: 1,
			expectedDeleteCount:         0,
		},
	}

	for _, test := range testCases {
		t.Run(test.desc, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			deletedPips := make(map[string]bool)
			deleteCallTracker := make(map[string]int)
			savedPips := make(map[string]*armnetwork.PublicIPAddress)
			createOrUpdateCount := 0
			primingExistingPIPs := true
			var m sync.Mutex
			az := GetTestCloud(ctrl)
			az.EnableIPTagMutationForExistingPublicIP = test.enableIPTagMutation
			mockPIPsClient := az.NetworkClientFactory.GetPublicIPAddressClient().(*mock_publicipaddressclient.MockInterface)
			creator := mockPIPsClient.EXPECT().CreateOrUpdate(gomock.Any(), "rg", gomock.Any(), gomock.Any()).AnyTimes()
			creator.DoAndReturn(func(_ context.Context, _ string, publicIPAddressName string, parameters armnetwork.PublicIPAddress) (result *armnetwork.PublicIPAddress, rerr error) {
				m.Lock()
				deletedPips[publicIPAddressName] = false
				savedPips[publicIPAddressName] = &parameters
				createOrUpdateCount++
				m.Unlock()
				if primingExistingPIPs {
					return nil, nil
				}
				return nil, test.createOrUpdateErr
			})

			if test.expectedClientGet != nil {
				(*test.expectedClientGet)(mockPIPsClient)
			}
			service := fixture.NewFixture().Kubernetes().Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test1").
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithAnnotations(test.annotations).
				Build()
			for _, pip := range test.existingPIPs {
				savedPips[*pip.Name] = pip
				getter := mockPIPsClient.EXPECT().Get(gomock.Any(), "rg", *pip.Name, gomock.Any()).AnyTimes()
				getter.DoAndReturn(func(_ context.Context, _ string, publicIPAddressName string, _ *string) (result *armnetwork.PublicIPAddress, rerr error) {
					m.Lock()
					deletedValue, deletedContains := deletedPips[publicIPAddressName]
					savedPipValue, savedPipContains := savedPips[publicIPAddressName]
					m.Unlock()

					if (!deletedContains || !deletedValue) && savedPipContains {
						return savedPipValue, nil
					}

					return nil, &azcore.ResponseError{StatusCode: http.StatusNotFound}
				})
				deleter := mockPIPsClient.EXPECT().Delete(gomock.Any(), "rg", *pip.Name).Return(nil).AnyTimes()
				deleter.Do(func(_ context.Context, _ string, publicIPAddressName string) error {
					m.Lock()
					deleteCallTracker[publicIPAddressName]++
					deletedPips[publicIPAddressName] = true
					m.Unlock()
					return nil
				})

				_, err := az.NetworkClientFactory.GetPublicIPAddressClient().CreateOrUpdate(context.TODO(), "rg", ptr.Deref(pip.Name, ""), *pip)
				assert.NoError(t, err)

				// Clear create or update count to prepare for main execution
				createOrUpdateCount = 0
			}
			primingExistingPIPs = false
			lister := mockPIPsClient.EXPECT().List(gomock.Any(), "rg").AnyTimes()
			lister.DoAndReturn(func(_ context.Context, _ string) (result []*armnetwork.PublicIPAddress, rerr error) {
				m.Lock()
				for pipName, pip := range savedPips {
					deleted, deletedContains := deletedPips[pipName]
					if !deletedContains || !deleted {
						result = append(result, pip)
					}
				}
				m.Unlock()
				return
			})

			pips, err := az.reconcilePublicIPs(context.TODO(), "testCluster", &service, "", test.wantLb)
			if !test.expectedError {
				assert.NoError(t, err)
			}
			// Check IDs
			if len(test.expectedIDs) != 0 {
				ids := []string{}
				for _, pip := range pips {
					ids = append(ids, *pip.ID)
				}
				assert.Truef(t, compareStrings(test.expectedIDs, ids),
					"expectedIDs %q, IDs %q", test.expectedIDs, ids)
			}
			// Check PIPs
			if len(test.expectedPIPs) != 0 {
				pipsNames := []*string{}
				for _, pip := range pips {
					pipsNames = append(pipsNames, pip.Name)
				}
				assert.Equal(t, len(test.expectedPIPs), len(pips), pipsNames)
				pipsOrdered := []*armnetwork.PublicIPAddress{}
				if len(test.expectedPIPs) == 1 {
					pipsOrdered = append(pipsOrdered, pips[0])
				} else {
					// len(test.expectedPIPs) == 2
					if ptr.Deref(test.expectedPIPs[0].Name, "") == ptr.Deref(pips[0].Name, "") {
						pipsOrdered = append(pipsOrdered, pips...)
					} else {
						pipsOrdered = append(pipsOrdered, pips[1], pips[0])
					}
				}
				for i := range pipsOrdered {
					pip := pipsOrdered[i]
					assert.NotNil(t, test.expectedPIPs[i].Name)
					assert.NotNil(t, pip.Name)
					assert.Equal(t, *test.expectedPIPs[i].Name, *pip.Name, "pip name %q", *pip.Name)

					if test.expectedPIPs[i].Properties != nil {
						sortIPTags(&test.expectedPIPs[i].Properties.IPTags)
					}

					if pip.Properties != nil {
						sortIPTags(&pip.Properties.IPTags)
					}

					assert.Equal(t, test.expectedPIPs[i].Properties,
						pip.Properties, "pip name %q", *pip.Name)
				}
			}
			assert.Equal(t, test.expectedCreateOrUpdateCount, createOrUpdateCount)
			assert.Equal(t, test.expectedError, err != nil)

			deletedCount := 0
			for _, deleted := range deletedPips {
				if deleted {
					deletedCount++
				}
			}
			assert.Equal(t, test.expectedDeleteCount, deletedCount)
			for pipName, expectedCount := range test.expectedDeleteCalls {
				assert.Equal(t, expectedCount, deleteCallTracker[pipName], "delete call count for %q", pipName)
			}
		})
	}

}

func TestReconcilePublicIPsDeleteUnwantedFromOtherRG(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	testCases := []struct {
		desc                string
		annotations         map[string]string
		existingPIPs        []*armnetwork.PublicIPAddress
		wantLb              bool
		listFailed          bool
		expectedError       bool
		expectedDeleteCount int
	}{
		{
			desc:   "shall delete managed pip when switching to user provided pip in another resource group",
			wantLb: true,
			annotations: map[string]string{
				consts.ServiceAnnotationLoadBalancerResourceGroup: "rg-b",
				consts.ServiceAnnotationPIPNameDualStack[false]:   "pip1",
			},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg-a/providers/Microsoft.Network/publicIPAddresses/pip1"),
					Name: ptr.To("pip1"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress:              ptr.To("1.2.3.4"),
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
					},
				},
				{
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip2"),
					Name: ptr.To("pip2"),
					Tags: map[string]*string{consts.ServiceTagKey: ptr.To("default/test1")},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress:              ptr.To("2.3.4.5"),
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
					},
				},
			},
			expectedDeleteCount: 1,
		},
		{
			desc:   "shall return an error if failed to list pips in rg",
			wantLb: true,
			annotations: map[string]string{
				consts.ServiceAnnotationLoadBalancerResourceGroup: "rg-b",
				consts.ServiceAnnotationPIPNameDualStack[false]:   "pip1",
			},
			existingPIPs:  []*armnetwork.PublicIPAddress{{}},
			listFailed:    true,
			expectedError: true,
		},
	}

	for _, test := range testCases {
		t.Run(test.desc, func(t *testing.T) {
			az := GetTestCloud(ctrl)
			service := fixture.NewFixture().Kubernetes().Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test1").
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol).
				WithAnnotations(test.annotations).
				Build()

			// Set up mock clients
			mockPIPsClient := az.NetworkClientFactory.GetPublicIPAddressClient().(*mock_publicipaddressclient.MockInterface)

			// Set up mock List call to return the managed pip in rg-a
			mockPIPsClient.EXPECT().List(gomock.Any(), "rg-b").Return(test.existingPIPs[:1], nil)
			if test.listFailed {
				mockPIPsClient.EXPECT().List(gomock.Any(), "rg").Return(nil, errors.New("failed to list pips"))
			} else {
				mockPIPsClient.EXPECT().List(gomock.Any(), "rg").Return(test.existingPIPs[1:], nil)
				mockPIPsClient.EXPECT().Get(gomock.Any(), "rg-b", "pip1", gomock.Any()).Return(test.existingPIPs[0], nil)
			}

			// Set up mock Delete call for the managed pip
			if test.expectedDeleteCount > 0 {
				mockPIPsClient.EXPECT().Delete(gomock.Any(), "rg", "pip2").Return(nil).Times(test.expectedDeleteCount)
			}

			// No need to mock Get or CreateOrUpdate since we're using an existing pip

			_, err := az.reconcilePublicIPs(context.TODO(), "testCluster", &service, "", test.wantLb)
			if test.expectedError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func compareStrings(s0, s1 []string) bool {
	ss0 := sets.NewString(s0...)
	ss1 := sets.NewString(s1...)
	return ss0.Equal(ss1)
}

func TestEnsurePublicIPExistsCommon(t *testing.T) {
	// Builds a pip tags annotation that tries to set every controller-owned tag key.
	reservedTagKeysAnnotation := func(transform func(string) string) string {
		var pairs []string
		for _, key := range []string{
			consts.ClusterNameKey, consts.LegacyClusterNameKey,
			consts.ServiceTagKey, consts.LegacyServiceTagKey,
			consts.ServiceUsingDNSKey, consts.LegacyServiceUsingDNSKey,
		} {
			pairs = append(pairs, transform(key)+"=annotation-value")
		}
		return strings.Join(pairs, ",")
	}

	testCases := []struct {
		desc                    string
		pipName                 string
		inputDNSLabel           string
		expectedID              string
		additionalAnnotations   map[string]string
		existingPIPs            []*armnetwork.PublicIPAddress
		expectedPIP             *armnetwork.PublicIPAddress
		foundDNSLabelAnnotation bool
		isIPv6                  bool
		useSLB                  bool
		enableIPTagMutation     bool
		shouldPutPIP            bool
		assertPutPIPCalled      bool
		putErr                  error
		expectedError           bool
		expectedWarningReasons  []string
	}{
		{
			desc:    "shall return existed IPv4 PIP if there is any",
			pipName: "pip1",
			existingPIPs: []*armnetwork.PublicIPAddress{{
				Name: ptr.To("pip1"),
				Tags: map[string]*string{
					consts.ServiceTagKey: ptr.To("default/test1"),
				},
			}},
			expectedPIP: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				ID:   ptr.To(expectedPIPID),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv4),
					PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
				},
				Tags: map[string]*string{
					consts.ServiceTagKey: ptr.To("default/test1"),
				},
			},
			shouldPutPIP: true,
		},
		{
			desc:    "shall return existed IPv6 PIP if there is any",
			pipName: "pip1-IPv6",
			existingPIPs: []*armnetwork.PublicIPAddress{{
				Name: ptr.To("pip1-IPv6"),
				Tags: map[string]*string{
					consts.ServiceTagKey: ptr.To("default/test1"),
				},
			}},
			expectedPIP: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1-IPv6"),
				ID: ptr.To(rgprefix +
					"/providers/Microsoft.Network/publicIPAddresses/pip1-IPv6"),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
					PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
				},
				Tags: map[string]*string{
					consts.ServiceTagKey: ptr.To("default/test1"),
				},
			},
			isIPv6:       true,
			shouldPutPIP: true,
		},
		{
			desc:    "shall create a new pip if there is no existed pip",
			pipName: "pip1",
			expectedID: "/subscriptions/subscription/resourceGroups/rg/providers/" +
				"Microsoft.Network/publicIPAddresses/pip1",
			shouldPutPIP: true,
		},
		{
			desc:                    "shall update existed PIP's dns label",
			pipName:                 "pip1",
			inputDNSLabel:           "newdns",
			foundDNSLabelAnnotation: true,
			existingPIPs: []*armnetwork.PublicIPAddress{{
				Name:       ptr.To("pip1"),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{},
				Tags: map[string]*string{
					consts.ServiceTagKey: ptr.To("default/test1"),
				},
			}},
			expectedPIP: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				ID:   ptr.To(expectedPIPID),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					DNSSettings: &armnetwork.PublicIPAddressDNSSettings{
						DomainNameLabel: ptr.To("newdns"),
					},
					PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
				},
				Tags: map[string]*string{
					consts.ServiceUsingDNSKey: ptr.To("default/test1"),
					consts.ServiceTagKey:      ptr.To("default/test1"),
				},
			},
			shouldPutPIP: true,
		},
		{
			desc:                    "shall delete DNS from PIP if DNS label is set empty",
			pipName:                 "pip1",
			foundDNSLabelAnnotation: true,
			existingPIPs: []*armnetwork.PublicIPAddress{{
				Name: ptr.To("pip1"),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					DNSSettings: &armnetwork.PublicIPAddressDNSSettings{
						DomainNameLabel: ptr.To("previousdns"),
					},
				},
				Tags: map[string]*string{
					consts.ServiceTagKey: ptr.To("default/test1"),
				},
			}},
			expectedPIP: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				ID:   ptr.To(expectedPIPID),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					DNSSettings:            nil,
					PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
				},
				Tags: map[string]*string{
					consts.ServiceTagKey: ptr.To("default/test1"),
				},
			},
			shouldPutPIP: true,
		},
		{
			desc:                    "shall not delete DNS from PIP if DNS label annotation is not set",
			pipName:                 "pip1",
			foundDNSLabelAnnotation: false,
			existingPIPs: []*armnetwork.PublicIPAddress{{
				Name: ptr.To("pip1"),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					DNSSettings: &armnetwork.PublicIPAddressDNSSettings{
						DomainNameLabel: ptr.To("previousdns"),
					},
				},
				Tags: map[string]*string{
					consts.ServiceTagKey: ptr.To("default/test1"),
				},
			}},
			expectedPIP: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				ID:   ptr.To(expectedPIPID),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					DNSSettings: &armnetwork.PublicIPAddressDNSSettings{
						DomainNameLabel: ptr.To("previousdns"),
					},
					PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
				},
				Tags: map[string]*string{
					consts.ServiceTagKey: ptr.To("default/test1"),
				},
			},
		},
		{
			desc:                    "shall create existed PIP's dns label for IPv6",
			pipName:                 "pip1",
			inputDNSLabel:           "newdns",
			foundDNSLabelAnnotation: true,
			isIPv6:                  true,
			existingPIPs: []*armnetwork.PublicIPAddress{{
				Name:       ptr.To("pip1"),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{},
				Tags: map[string]*string{
					consts.ServiceTagKey: ptr.To("default/test1"),
				},
			}},
			expectedPIP: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				ID:   ptr.To(expectedPIPID),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					DNSSettings: &armnetwork.PublicIPAddressDNSSettings{
						DomainNameLabel: ptr.To("newdns"),
					},
					PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
					PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
				},
				Tags: map[string]*string{
					consts.ServiceUsingDNSKey: ptr.To("default/test1"),
					consts.ServiceTagKey:      ptr.To("default/test1"),
				},
			},
			shouldPutPIP: true,
		},
		{
			desc:                    "shall update existed PIP's dns label for IPv6",
			pipName:                 "pip1",
			inputDNSLabel:           "newdns",
			foundDNSLabelAnnotation: true,
			isIPv6:                  true,
			existingPIPs: []*armnetwork.PublicIPAddress{{
				Name: ptr.To("pip1"),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					DNSSettings: &armnetwork.PublicIPAddressDNSSettings{
						DomainNameLabel: ptr.To("previousdns"),
					},
				},
				Tags: map[string]*string{
					consts.ServiceTagKey: ptr.To("default/test1"),
				},
			}},
			expectedPIP: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				ID:   ptr.To(expectedPIPID),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					DNSSettings: &armnetwork.PublicIPAddressDNSSettings{
						DomainNameLabel: ptr.To("newdns"),
					},
					PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
					PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
				},
				Tags: map[string]*string{
					"k8s-azure-dns-label-service": ptr.To("default/test1"),
					consts.ServiceTagKey:          ptr.To("default/test1"),
				},
			},
			shouldPutPIP: true,
		},
		{
			desc:                    "shall update existed PIP's dns label for IPv4",
			pipName:                 "pip1",
			inputDNSLabel:           "newdns",
			foundDNSLabelAnnotation: true,
			isIPv6:                  false,
			existingPIPs: []*armnetwork.PublicIPAddress{{
				Name: ptr.To("pip1"),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					DNSSettings: &armnetwork.PublicIPAddressDNSSettings{
						DomainNameLabel: ptr.To("previousdns"),
					},
					PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
					PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv4),
				},
				Tags: map[string]*string{
					consts.ServiceTagKey: ptr.To("default/test1"),
				},
			}},
			expectedPIP: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				ID:   ptr.To(expectedPIPID),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					DNSSettings: &armnetwork.PublicIPAddressDNSSettings{
						DomainNameLabel: ptr.To("newdns"),
					},
					PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
					PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv4),
				},
				Tags: map[string]*string{
					"k8s-azure-dns-label-service": ptr.To("default/test1"),
					consts.ServiceTagKey:          ptr.To("default/test1"),
				},
			},
			shouldPutPIP: true,
		},
		{
			desc:                "shall update IP tags in place even when DNS label already matches",
			pipName:             "pip1",
			inputDNSLabel:       "test",
			enableIPTagMutation: true,
			existingPIPs: []*armnetwork.PublicIPAddress{{
				Name: ptr.To("pip1"),
				Tags: map[string]*string{
					consts.ServiceUsingDNSKey: ptr.To("default/test1"),
					consts.ServiceTagKey:      ptr.To("default/test1"),
				},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					DNSSettings: &armnetwork.PublicIPAddressDNSSettings{
						DomainNameLabel: ptr.To("test"),
					},
					PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
					PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv4),
					IPTags: []*armnetwork.IPTag{
						{
							IPTagType: ptr.To("FirstPartyUsage"),
							Tag:       ptr.To("/NonProd"),
						},
					},
				},
			}},
			expectedPIP: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				ID:   ptr.To(expectedPIPID),
				Tags: map[string]*string{
					consts.ServiceUsingDNSKey: ptr.To("default/test1"),
					consts.ServiceTagKey:      ptr.To("default/test1"),
				},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					DNSSettings: &armnetwork.PublicIPAddressDNSSettings{
						DomainNameLabel: ptr.To("test"),
					},
					PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
					PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv4),
					IPTags: []*armnetwork.IPTag{
						{
							IPTagType: ptr.To("FirstPartyUsage"),
							Tag:       ptr.To("/Unprivileged"),
						},
					},
				},
			},
			additionalAnnotations: map[string]string{
				consts.ServiceAnnotationIPTagsForPublicIP: "FirstPartyUsage=/Unprivileged",
			},
			shouldPutPIP:       true,
			assertPutPIPCalled: true,
		},
		{
			desc:                    "shall report an conflict error if the DNS label is conflicted",
			pipName:                 "pip1",
			inputDNSLabel:           "test",
			foundDNSLabelAnnotation: true,
			existingPIPs: []*armnetwork.PublicIPAddress{{
				Name: ptr.To("pip1"),
				Tags: map[string]*string{consts.ServiceUsingDNSKey: ptr.To("test1")},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					DNSSettings: &armnetwork.PublicIPAddressDNSSettings{
						DomainNameLabel: ptr.To("previousdns"),
					},
				},
			}},
			expectedError: true,
		},
		{
			desc:    "shall not apply reserved tag keys from the pip tags annotation",
			pipName: "pip1",
			additionalAnnotations: map[string]string{
				consts.ServiceAnnotationAzurePIPTags: reservedTagKeysAnnotation(func(key string) string { return key }),
			},
			existingPIPs: []*armnetwork.PublicIPAddress{{
				Name: ptr.To("pip1"),
				ID:   ptr.To(expectedPIPID),
				Tags: map[string]*string{
					consts.ClusterNameKey: ptr.To("testCluster"),
					consts.ServiceTagKey:  ptr.To("default/test1"),
				},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
					PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv4),
				},
			}},
			expectedPIP: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				ID:   ptr.To(expectedPIPID),
				Tags: map[string]*string{
					consts.ClusterNameKey: ptr.To("testCluster"),
					consts.ServiceTagKey:  ptr.To("default/test1"),
				},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
					PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv4),
				},
			},
			expectedWarningReasons: []string{"IgnoredPIPTagKeys"},
		},
		{
			// Azure resource tag names are case-insensitive.
			desc:    "shall not apply reserved tag keys from the pip tags annotation regardless of their case",
			pipName: "pip1",
			additionalAnnotations: map[string]string{
				consts.ServiceAnnotationAzurePIPTags: reservedTagKeysAnnotation(strings.ToUpper),
			},
			existingPIPs: []*armnetwork.PublicIPAddress{{
				Name: ptr.To("pip1"),
				ID:   ptr.To(expectedPIPID),
				Tags: map[string]*string{
					consts.ClusterNameKey: ptr.To("testCluster"),
					consts.ServiceTagKey:  ptr.To("default/test1"),
				},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
					PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv4),
				},
			}},
			expectedPIP: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				ID:   ptr.To(expectedPIPID),
				Tags: map[string]*string{
					consts.ClusterNameKey: ptr.To("testCluster"),
					consts.ServiceTagKey:  ptr.To("default/test1"),
				},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
					PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv4),
				},
			},
			expectedWarningReasons: []string{"IgnoredPIPTagKeys"},
		},
		{
			desc:          "shall return the pip without calling PUT API if the tags are good",
			pipName:       "pip1",
			inputDNSLabel: "test",
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip1"),
					ID:   ptr.To(expectedPIPID),
					Tags: map[string]*string{
						consts.ServiceUsingDNSKey: ptr.To("default/test1"),
						consts.ServiceTagKey:      ptr.To("default/test1"),
					},
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						DNSSettings: &armnetwork.PublicIPAddressDNSSettings{
							DomainNameLabel: ptr.To("test"),
						},
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv4),
					},
				},
			},
			expectedPIP: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				ID:   ptr.To(expectedPIPID),
				Tags: map[string]*string{
					consts.ServiceUsingDNSKey: ptr.To("default/test1"),
					consts.ServiceTagKey:      ptr.To("default/test1"),
				},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					DNSSettings: &armnetwork.PublicIPAddressDNSSettings{
						DomainNameLabel: ptr.To("test"),
					},
					PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
					PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv4),
				},
			},
		},
		{
			desc:    "shall tag the service name to the pip correctly",
			pipName: "pip1",
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip1"),
					Tags: map[string]*string{
						consts.ServiceTagKey: ptr.To("default/test1"),
					},
				},
			},
			expectedPIP: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				ID:   ptr.To(expectedPIPID),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv4),
					PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
				},
				Tags: map[string]*string{
					consts.ServiceTagKey: ptr.To("default/test1"),
				},
			},
			shouldPutPIP: true,
		},
		{
			desc:    "shall not call the PUT API for IPV6 pip if it is not necessary",
			pipName: "pip1",
			isIPv6:  true,
			useSLB:  true,
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip1"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
					},
					Tags: map[string]*string{
						consts.ServiceTagKey: ptr.To("default/test1"),
					},
				},
			},
			expectedPIP: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				ID:   ptr.To(expectedPIPID),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
					PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
				},
				Tags: map[string]*string{
					consts.ServiceTagKey: ptr.To("default/test1"),
				},
				SKU: &armnetwork.PublicIPAddressSKU{
					Name: to.Ptr(armnetwork.PublicIPAddressSKUNameStandard),
				},
			},
			shouldPutPIP: true,
		},
		{
			desc:    "shall update pip tags if there is any change",
			pipName: "pip1",
			existingPIPs: []*armnetwork.PublicIPAddress{{
				Name: ptr.To("pip1"),
				Tags: map[string]*string{
					"a":                  ptr.To("b"),
					consts.ServiceTagKey: ptr.To("default/test1"),
				},
			}},
			expectedPIP: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				Tags: map[string]*string{
					"a":                  ptr.To("c"),
					consts.ServiceTagKey: ptr.To("default/test1"),
				},
				ID: ptr.To(expectedPIPID),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv4),
					PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
				},
			},
			additionalAnnotations: map[string]string{
				consts.ServiceAnnotationAzurePIPTags: "a=c",
			},
			shouldPutPIP: true,
		},
		{
			desc:    "should not tag the user-assigned pip",
			pipName: "pip1",
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip1"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
						IPAddress:              ptr.To("1.2.3.4"),
					},
					Tags: map[string]*string{"a": ptr.To("b")},
				},
			},
			expectedPIP: &armnetwork.PublicIPAddress{
				Name: ptr.To("pip1"),
				Tags: map[string]*string{"a": ptr.To("b")},
				ID:   ptr.To(expectedPIPID),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
					IPAddress:              ptr.To("1.2.3.4"),
				},
			},
			additionalAnnotations: map[string]string{
				consts.ServiceAnnotationAzurePIPTags: "a=c",
			},
		},
		{
			desc:                "mutation enabled + FirstPartyUsage mismatch should update PIP in-place",
			pipName:             "pip1",
			enableIPTagMutation: true,
			existingPIPs: []*armnetwork.PublicIPAddress{{
				Name: ptr.To("pip1"),
				Tags: map[string]*string{
					consts.ServiceTagKey: ptr.To("default/test1"),
				},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPTags: []*armnetwork.IPTag{
						{IPTagType: ptr.To("FirstPartyUsage"), Tag: ptr.To("/NonProd")},
					},
				},
			}},
			additionalAnnotations: map[string]string{
				consts.ServiceAnnotationIPTagsForPublicIP: "FirstPartyUsage=/Unprivileged",
			},
			shouldPutPIP:       true,
			assertPutPIPCalled: true,
			expectedID:         expectedPIPID,
		},
		{
			desc:                "mutation enabled + non-FirstPartyUsage (RoutingPreference) mismatch should return Azure error after attempted PUT",
			pipName:             "pip1",
			enableIPTagMutation: true,
			existingPIPs: []*armnetwork.PublicIPAddress{{
				Name: ptr.To("pip1"),
				Tags: map[string]*string{
					consts.ServiceTagKey: ptr.To("default/test1"),
				},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPTags: []*armnetwork.IPTag{
						{IPTagType: ptr.To("RoutingPreference"), Tag: ptr.To("Internet")},
					},
				},
			}},
			additionalAnnotations: map[string]string{
				consts.ServiceAnnotationIPTagsForPublicIP: "RoutingPreference=Invalid",
			},
			shouldPutPIP:           true,
			assertPutPIPCalled:     true,
			putErr:                 errors.New("azure rejected iptags mutation"),
			expectedError:          true,
			expectedWarningReasons: []string{"CreateOrUpdatePublicIPAddress"},
		},
	}

	for _, test := range testCases {
		t.Run(test.desc, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			az := GetTestCloud(ctrl)
			if test.useSLB {
				az.LoadBalancerSKU = consts.LoadBalancerSKUStandard
			}
			az.EnableIPTagMutationForExistingPublicIP = test.enableIPTagMutation
			recorder := record.NewFakeRecorder(10)
			az.eventRecorder = recorder

			family := v1.IPv4Protocol
			if test.isIPv6 {
				family = v1.IPv6Protocol
			}
			service := fixture.NewFixture().Kubernetes().Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test1").
				WithUID("test1").
				WithIPFamilies(family).
				WithAnnotations(test.additionalAnnotations).
				Build()
			mockPIPsClient := az.NetworkClientFactory.GetPublicIPAddressClient().(*mock_publicipaddressclient.MockInterface)
			createOrUpdateCount := 0
			if test.shouldPutPIP {
				mockPIPsClient.EXPECT().CreateOrUpdate(gomock.Any(), "rg", gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, _ string, _ string, parameters armnetwork.PublicIPAddress) (*armnetwork.PublicIPAddress, error) {
					createOrUpdateCount++
					if len(test.existingPIPs) != 0 {
						test.existingPIPs[0] = &parameters
					} else {
						test.existingPIPs = append(test.existingPIPs, &parameters)
					}
					return nil, test.putErr
				}).AnyTimes()
			}
			mockPIPsClient.EXPECT().Get(gomock.Any(), "rg", test.pipName, gomock.Any()).DoAndReturn(func(_ context.Context, _ string, _ string, _ *string) (*armnetwork.PublicIPAddress, error) {
				return test.existingPIPs[0], nil
			}).MaxTimes(1)
			mockPIPsClient.EXPECT().List(gomock.Any(), "rg").DoAndReturn(func(_ context.Context, _ string) ([]*armnetwork.PublicIPAddress, error) {
				var basicPIP *armnetwork.PublicIPAddress
				if len(test.existingPIPs) == 0 {
					basicPIP = &armnetwork.PublicIPAddress{
						Name: ptr.To(test.pipName),
					}
				} else {
					basicPIP = test.existingPIPs[0]
				}

				basicPIP.ID = ptr.To(rgprefix +
					"/providers/Microsoft.Network/publicIPAddresses/" + test.pipName)

				if basicPIP.Properties == nil {
					return []*armnetwork.PublicIPAddress{basicPIP}, nil
				}

				if test.isIPv6 {
					basicPIP.Properties.PublicIPAddressVersion = to.Ptr(armnetwork.IPVersionIPv6)
					basicPIP.Properties.PublicIPAllocationMethod = to.Ptr(armnetwork.IPAllocationMethodDynamic)
				} else {
					basicPIP.Properties.PublicIPAddressVersion = to.Ptr(armnetwork.IPVersionIPv4)
				}

				return []*armnetwork.PublicIPAddress{basicPIP}, nil
			}).AnyTimes()

			pip, err := az.ensurePublicIPExists(context.TODO(), &service, test.pipName, test.inputDNSLabel, "", false, test.foundDNSLabelAnnotation, test.isIPv6)
			assert.Equal(t, test.expectedError, err != nil, "unexpectedly encountered (or not) error: %v", err)
			if test.assertPutPIPCalled {
				assert.Greater(t, createOrUpdateCount, 0)
			}
			if test.expectedID != "" {
				assert.Equal(t, test.expectedID, ptr.Deref(pip.ID, ""))
			} else {
				assert.Equal(t, test.expectedPIP, pip)
			}

			var events []string
			for len(recorder.Events) > 0 {
				events = append(events, <-recorder.Events)
			}
			if assert.Len(t, events, len(test.expectedWarningReasons), events) {
				for i, reason := range test.expectedWarningReasons {
					assert.Contains(t, events[i], v1.EventTypeWarning+" "+reason)
				}
			}
		})
	}
}

func TestEnsurePublicIPExistsWithExtendedLocation(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	az := GetTestCloudWithExtendedLocation(ctrl)
	az.LoadBalancerSKU = consts.LoadBalancerSKUStandard
	service := fixture.NewFixture().Kubernetes().Service().
		WithNamespace(metav1.NamespaceDefault).
		WithName("test1").
		WithUID("test1").
		WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
		Build()

	exLocName := "microsoftlosangeles1"

	testcases := []struct {
		desc        string
		pipName     string
		expectedPIP *armnetwork.PublicIPAddress
		isIPv6      bool
	}{
		{
			desc:    "should create a pip with extended location",
			pipName: "pip1",
			expectedPIP: &armnetwork.PublicIPAddress{
				Name:     ptr.To("pip1"),
				Location: &az.Location,
				ExtendedLocation: &armnetwork.ExtendedLocation{
					Name: ptr.To("microsoftlosangeles1"),
					Type: to.Ptr(armnetwork.ExtendedLocationTypesEdgeZone),
				},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
					PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv4),
					ProvisioningState:        nil,
				},
				Tags: map[string]*string{
					consts.ServiceTagKey:  ptr.To("default/test1"),
					consts.ClusterNameKey: ptr.To(""),
				},
			},
			isIPv6: false,
		},
		{
			desc:    "should create a pip with extended location for IPv6",
			pipName: "pip1-IPv6",
			expectedPIP: &armnetwork.PublicIPAddress{
				Name:     ptr.To("pip1-IPv6"),
				Location: &az.Location,
				ExtendedLocation: &armnetwork.ExtendedLocation{
					Name: ptr.To("microsoftlosangeles1"),
					Type: to.Ptr(armnetwork.ExtendedLocationTypesEdgeZone),
				},
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
					PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
					ProvisioningState:        nil,
				},
				Tags: map[string]*string{
					consts.ServiceTagKey:  ptr.To("default/test1"),
					consts.ClusterNameKey: ptr.To(""),
				},
			},
			isIPv6: true,
		},
	}

	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			mockPIPsClient := az.NetworkClientFactory.GetPublicIPAddressClient().(*mock_publicipaddressclient.MockInterface)
			first := mockPIPsClient.EXPECT().List(gomock.Any(), "rg").Return([]*armnetwork.PublicIPAddress{}, nil).Times(2)
			mockPIPsClient.EXPECT().Get(gomock.Any(), "rg", tc.pipName, gomock.Any()).Return(tc.expectedPIP, nil).After(first)

			mockPIPsClient.EXPECT().CreateOrUpdate(gomock.Any(), "rg", tc.pipName, gomock.Any()).
				DoAndReturn(func(_ context.Context, _ string, _ string, publicIPAddressParameters armnetwork.PublicIPAddress) (*armnetwork.PublicIPAddress, error) {
					assert.NotNil(t, publicIPAddressParameters)
					assert.NotNil(t, publicIPAddressParameters.ExtendedLocation)
					assert.Equal(t, *publicIPAddressParameters.ExtendedLocation.Name, exLocName)
					assert.Equal(t, *publicIPAddressParameters.ExtendedLocation.Type, armnetwork.ExtendedLocationTypesEdgeZone)
					// Edge zones don't support availability zones.
					assert.Nil(t, publicIPAddressParameters.Zones)
					return nil, nil
				}).Times(1)
			pip, err := az.ensurePublicIPExists(context.TODO(), &service, tc.pipName, "", "", false, false, tc.isIPv6)
			assert.NotNil(t, pip, "ensurePublicIPExists shall create a new pip"+
				"with extendedLocation if there is no existing pip")
			assert.Nil(t, err, "ensurePublicIPExists should create a new pip without errors.")
		})
	}
}

func TestShouldUpdateLoadBalancer(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	testCases := []struct {
		desc                   string
		lbHasDeletionTimestamp bool
		serviceType            v1.ServiceType
		existsLb               bool
		expectedOutput         bool
	}{
		{
			desc:                   "should update a load balancer that does not have a deletion timestamp and exists in Azure",
			lbHasDeletionTimestamp: false,
			serviceType:            v1.ServiceTypeLoadBalancer,
			existsLb:               true,
			expectedOutput:         true,
		},
		{
			desc:                   "should not update a load balancer that is being deleted / already deleted in K8s",
			lbHasDeletionTimestamp: true,
			serviceType:            v1.ServiceTypeLoadBalancer,
			existsLb:               true,
			expectedOutput:         false,
		},
		{
			desc:                   "should not update a load balancer that is no longer LoadBalancer type in K8s",
			lbHasDeletionTimestamp: false,
			serviceType:            v1.ServiceTypeClusterIP,
			existsLb:               true,
			expectedOutput:         false,
		},
		{
			desc:                   "should not update a load balancer that does not exist in Azure",
			lbHasDeletionTimestamp: false,
			serviceType:            v1.ServiceTypeLoadBalancer,
			existsLb:               false,
			expectedOutput:         false,
		},
		{
			desc:                   "should not update a load balancer that has a deletion timestamp and does not exist in Azure",
			lbHasDeletionTimestamp: true,
			serviceType:            v1.ServiceTypeLoadBalancer,
			existsLb:               false,
			expectedOutput:         false,
		},
	}

	for _, test := range testCases {
		t.Run(test.desc, func(t *testing.T) {
			az := GetTestCloud(ctrl)
			az.LoadBalancerSKU = consts.LoadBalancerSKUBasic
			service := fixture.NewFixture().Kubernetes().Service().
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol).
				Build()
			v4Enabled, v6Enabled := getIPFamiliesEnabled(&service)
			service.Spec.Type = test.serviceType
			setMockPublicIPs(az, 1, v4Enabled, v6Enabled)
			mockLBsClient := az.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
			if test.existsLb {
				mockLBsClient.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
			}
			if test.lbHasDeletionTimestamp {
				service.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			}
			if test.existsLb {
				lb := &armnetwork.LoadBalancer{
					Name: ptr.To("vmas"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("atest1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("testCluster-aservice1")},
								},
							},
						},
					},
				}
				_, err := az.NetworkClientFactory.GetLoadBalancerClient().CreateOrUpdate(context.TODO(), "rg", *lb.Name, *lb)
				assert.NoError(t, err)
				mockLBsClient.EXPECT().List(gomock.Any(), "rg").Return([]*armnetwork.LoadBalancer{lb}, nil)
			} else {
				mockLBsClient.EXPECT().List(gomock.Any(), "rg").Return(nil, nil).Times(2)
			}

			existingNodes := []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "vmas-1"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "vmas-2",
						Labels: map[string]string{consts.NodeLabelRole: "master"},
					},
				},
			}

			mockVMSet := NewMockVMSet(ctrl)
			mockVMSet.EXPECT().GetAgentPoolVMSetNames(gomock.Any(), gomock.Any()).Return(to.SliceOfPtrs("vmas"), nil).MaxTimes(1)
			mockVMSet.EXPECT().GetPrimaryVMSetName().Return(az.Config.PrimaryAvailabilitySetName).MaxTimes(3)
			az.VMSet = mockVMSet

			shouldUpdateLoadBalancer, err := az.shouldUpdateLoadBalancer(context.TODO(), testClusterName, &service, existingNodes)
			assert.NoError(t, err)
			assert.Equal(t, test.expectedOutput, shouldUpdateLoadBalancer)
		})
	}
}

func TestIsBackendPoolPreConfigured(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	k8sFx := fixture.NewFixture().Kubernetes()

	testCases := []struct {
		desc                                      string
		preConfiguredBackendPoolLoadBalancerTypes string
		isInternalService                         bool
		expectedOutput                            bool
	}{
		{
			desc: "should return true when preConfiguredBackendPoolLoadBalancerTypes is both for any case",
			preConfiguredBackendPoolLoadBalancerTypes: "all",
			isInternalService:                         true,
			expectedOutput:                            true,
		},
		{
			desc: "should return true when preConfiguredBackendPoolLoadBalancerTypes is both for any case",
			preConfiguredBackendPoolLoadBalancerTypes: "all",
			isInternalService:                         false,
			expectedOutput:                            true,
		},
		{
			desc: "should return true when preConfiguredBackendPoolLoadBalancerTypes is external when creating external lb",
			preConfiguredBackendPoolLoadBalancerTypes: "external",
			isInternalService:                         false,
			expectedOutput:                            true,
		},
		{
			desc: "should return false when preConfiguredBackendPoolLoadBalancerTypes is external when creating internal lb",
			preConfiguredBackendPoolLoadBalancerTypes: "external",
			isInternalService:                         true,
			expectedOutput:                            false,
		},
		{
			desc: "should return false when preConfiguredBackendPoolLoadBalancerTypes is internal when creating external lb",
			preConfiguredBackendPoolLoadBalancerTypes: "internal",
			isInternalService:                         false,
			expectedOutput:                            false,
		},
		{
			desc: "should return true when preConfiguredBackendPoolLoadBalancerTypes is internal when creating internal lb",
			preConfiguredBackendPoolLoadBalancerTypes: "internal",
			isInternalService:                         true,
			expectedOutput:                            true,
		},
		{
			desc: "should return false when preConfiguredBackendPoolLoadBalancerTypes is empty for any case",
			preConfiguredBackendPoolLoadBalancerTypes: "",
			isInternalService:                         true,
			expectedOutput:                            false,
		},
		{
			desc: "should return false when preConfiguredBackendPoolLoadBalancerTypes is empty for any case",
			preConfiguredBackendPoolLoadBalancerTypes: "",
			isInternalService:                         false,
			expectedOutput:                            false,
		},
	}

	for _, test := range testCases {
		t.Run(test.desc, func(t *testing.T) {
			az := GetTestCloud(ctrl)
			az.PreConfiguredBackendPoolLoadBalancerTypes = test.preConfiguredBackendPoolLoadBalancerTypes
			serviceFixture := k8sFx.Service()
			if test.isInternalService {
				serviceFixture.WithInternalEnabled()
			}
			service := serviceFixture.Build()
			isPreConfigured := az.isBackendPoolPreConfigured(&service)
			assert.Equal(t, test.expectedOutput, isPreConfigured)
		})
	}
}

func TestParsePIPServiceTag(t *testing.T) {
	tags := []*string{
		ptr.To("ns1/svc1,ns2/svc2"),
		ptr.To(" ns1/svc1, ns2/svc2 "),
		ptr.To("ns1/svc1,"),
		ptr.To(""),
		nil,
	}
	expectedNames := [][]string{
		{"ns1/svc1", "ns2/svc2"},
		{"ns1/svc1", "ns2/svc2"},
		{"ns1/svc1"},
		{},
		{},
	}

	for i, tag := range tags {
		names := parsePIPServiceTag(tag)
		assert.Equal(t, expectedNames[i], names)
	}
}

func TestBindServicesToPIP(t *testing.T) {
	pips := []*armnetwork.PublicIPAddress{
		{Tags: nil},
		{Tags: map[string]*string{}},
		{Tags: map[string]*string{consts.ServiceTagKey: ptr.To("ns1/svc1")}},
		{Tags: map[string]*string{consts.ServiceTagKey: ptr.To("ns1/svc1,ns2/svc2")}},
		{Tags: map[string]*string{consts.ServiceTagKey: ptr.To("ns2/svc2,ns3/svc3")}},
	}
	serviceNames := []string{"ns2/svc2", "ns3/svc3"}
	expectedTags := []map[string]*string{
		{consts.ServiceTagKey: ptr.To("ns2/svc2,ns3/svc3")},
		{consts.ServiceTagKey: ptr.To("ns2/svc2,ns3/svc3")},
		{consts.ServiceTagKey: ptr.To("ns1/svc1,ns2/svc2,ns3/svc3")},
		{consts.ServiceTagKey: ptr.To("ns1/svc1,ns2/svc2,ns3/svc3")},
		{consts.ServiceTagKey: ptr.To("ns2/svc2,ns3/svc3")},
	}

	flags := []bool{true, true, true, true, false}

	for i, pip := range pips {
		addedNew, _ := bindServicesToPIP(pip, serviceNames, false)
		assert.Equal(t, expectedTags[i], pip.Tags)
		assert.Equal(t, flags[i], addedNew)
	}
}

func TestUnbindServiceFromPIP(t *testing.T) {
	tests := []struct {
		Name                      string
		InputTags                 map[string]*string
		InputIsUserAssigned       bool
		ExpectedTags              map[string]*string
		ExpectedServiceReferences []string
		ExpectedErr               bool
	}{
		{
			Name:        "Nil",
			ExpectedErr: true,
		},
		{
			Name:                "Empty tags",
			InputTags:           map[string]*string{},
			InputIsUserAssigned: true,
			ExpectedTags:        map[string]*string{},
		},
		{
			Name: "Single service",
			InputTags: map[string]*string{
				consts.ServiceTagKey: ptr.To("ns1/svc1"),
			},
			ExpectedTags: map[string]*string{
				consts.ServiceTagKey: ptr.To("ns1/svc1"),
			},
			ExpectedServiceReferences: []string{"ns1/svc1"},
		},
		{
			Name: "Multiple services #1",
			InputTags: map[string]*string{
				consts.ServiceTagKey: ptr.To("ns1/svc1,ns2/svc2"),
			},
			ExpectedTags: map[string]*string{
				consts.ServiceTagKey: ptr.To("ns1/svc1"),
			},
			ExpectedServiceReferences: []string{"ns1/svc1"},
		},
		{
			Name: "Multiple services #2",
			InputTags: map[string]*string{
				consts.ServiceTagKey: ptr.To("ns1/svc1,ns2/svc2,ns3/svc3"),
			},
			ExpectedTags: map[string]*string{
				consts.ServiceTagKey: ptr.To("ns1/svc1,ns3/svc3"),
			},
			ExpectedServiceReferences: []string{"ns1/svc1", "ns3/svc3"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.Name, func(t *testing.T) {
			svcName := "ns2/svc2"
			pip := &armnetwork.PublicIPAddress{
				Tags: tt.InputTags,
			}
			serviceReferences, err := unbindServiceFromPIP(pip, svcName, tt.InputIsUserAssigned)
			if tt.ExpectedErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.ExpectedServiceReferences, serviceReferences)
				assert.Equal(t, tt.ExpectedTags, pip.Tags)
			}
		})
	}
}

func TestIsFrontendIPConfigIsUnsafeToDelete(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	service := fixture.NewFixture().Kubernetes().Service().WithUID("service1").Build()
	az := GetTestCloud(ctrl)
	fipID := ptr.To("fip")

	testCases := []struct {
		desc       string
		existingLB *armnetwork.LoadBalancer
		unsafe     bool
	}{
		{
			desc: "isFrontendIPConfigUnsafeToDelete should return true if there is a " +
				"loadBalancing rule from other service referencing the frontend IP config",
			existingLB: &armnetwork.LoadBalancer{
				Name: ptr.To("lb"),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{
							Name: ptr.To("aservice2-rule"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To("fip")},
							},
						},
					},
				},
			},
			unsafe: true,
		},
		{
			desc: "isFrontendIPConfigUnsafeToDelete should return true if there is a " +
				"outbound rule referencing the frontend IP config",
			existingLB: &armnetwork.LoadBalancer{
				Name: ptr.To("lb"),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					OutboundRules: []*armnetwork.OutboundRule{
						{
							Name: ptr.To("aservice1-rule"),
							Properties: &armnetwork.OutboundRulePropertiesFormat{
								FrontendIPConfigurations: []*armnetwork.SubResource{
									{ID: ptr.To("fip")},
								},
							},
						},
					},
				},
			},
			unsafe: true,
		},
		{
			desc: "isFrontendIPConfigUnsafeToDelete should return false if there is a " +
				"loadBalancing rule from this service referencing the frontend IP config",
			existingLB: &armnetwork.LoadBalancer{
				Name: ptr.To("lb"),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{
							Name: ptr.To("aservice1-rule"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To("fip")},
							},
						},
					},
				},
			},
		},
		{
			desc: "isFrontendIPConfigUnsafeToDelete should return true if there is a " +
				"inbound NAT rule referencing the frontend IP config",
			existingLB: &armnetwork.LoadBalancer{
				Name: ptr.To("lb"),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					InboundNatRules: []*armnetwork.InboundNatRule{
						{
							Name: ptr.To("aservice2-rule"),
							Properties: &armnetwork.InboundNatRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To("fip")},
							},
						},
					},
				},
			},
			unsafe: true,
		},
		{
			desc: "isFrontendIPConfigUnsafeToDelete should return true if there is a " +
				"inbound NAT pool referencing the frontend IP config",
			existingLB: &armnetwork.LoadBalancer{
				Name: ptr.To("lb"),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					InboundNatPools: []*armnetwork.InboundNatPool{
						{
							Name: ptr.To("aservice2-rule"),
							Properties: &armnetwork.InboundNatPoolPropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To("fip")},
							},
						},
					},
				},
			},
			unsafe: true,
		},
	}

	for _, testCase := range testCases {
		unsafe, _ := az.isFrontendIPConfigUnsafeToDelete(testCase.existingLB, &service, fipID)
		assert.Equal(t, testCase.unsafe, unsafe, testCase.desc)
	}
}

func TestCheckLoadBalancerResourcesConflicted(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	k8sFx := fixture.NewFixture().Kubernetes()

	service := k8sFx.Service().
		WithUID("service1").
		WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
		WithPorts(k8sFx.TCPPort(80)).
		Build()
	az := GetTestCloud(ctrl)

	testCases := []struct {
		desc        string
		fipID       string
		existingLB  *armnetwork.LoadBalancer
		expectedErr bool
	}{
		{
			desc: "checkLoadBalancerResourcesConflicts should report the conflict error if " +
				"there is a conflicted loadBalancing rule - IPv4",
			fipID: "fip",
			existingLB: &armnetwork.LoadBalancer{
				Name: ptr.To("lb"),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{
							Name: ptr.To("aservice2-rule"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To("fip")},
								FrontendPort:            ptr.To(int32(80)),
								Protocol:                to.Ptr(armnetwork.TransportProtocolTCP),
							},
						},
						{
							Name: ptr.To("aservice2-rule-IPv6"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To("fip-IPv6")},
								FrontendPort:            ptr.To(int32(80)),
								Protocol:                to.Ptr(armnetwork.TransportProtocolTCP),
							},
						},
					},
				},
			},
			expectedErr: true,
		},
		{
			desc: "checkLoadBalancerResourcesConflicts should report the conflict error if " +
				"there is a conflicted loadBalancing rule - IPv6",
			fipID: "fip-IPv6",
			existingLB: &armnetwork.LoadBalancer{
				Name: ptr.To("lb"),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{
							Name: ptr.To("aservice2-rule"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To("fip")},
								FrontendPort:            ptr.To(int32(80)),
								Protocol:                to.Ptr(armnetwork.TransportProtocolTCP),
							},
						},
						{
							Name: ptr.To("aservice2-rule-IPv6"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To("fip-IPv6")},
								FrontendPort:            ptr.To(int32(80)),
								Protocol:                to.Ptr(armnetwork.TransportProtocolTCP),
							},
						},
					},
				},
			},
			expectedErr: true,
		},
		{
			desc: "checkLoadBalancerResourcesConflicts should report the conflict error if " +
				"there is a conflicted inbound NAT rule",
			fipID: "fip",
			existingLB: &armnetwork.LoadBalancer{
				Name: ptr.To("lb"),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					InboundNatRules: []*armnetwork.InboundNatRule{
						{
							Name: ptr.To("aservice1-rule"),
							Properties: &armnetwork.InboundNatRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To("fip")},
								FrontendPort:            ptr.To(int32(80)),
								Protocol:                to.Ptr(armnetwork.TransportProtocolTCP),
							},
						},
					},
				},
			},
			expectedErr: true,
		},
		{
			desc: "checkLoadBalancerResourcesConflicts should report the conflict error if " +
				"there is a conflicted inbound NAT pool",
			fipID: "fip",
			existingLB: &armnetwork.LoadBalancer{
				Name: ptr.To("lb"),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					InboundNatPools: []*armnetwork.InboundNatPool{
						{
							Name: ptr.To("aservice1-rule"),
							Properties: &armnetwork.InboundNatPoolPropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To("fip")},
								FrontendPortRangeStart:  ptr.To(int32(80)),
								FrontendPortRangeEnd:    ptr.To(int32(90)),
								Protocol:                to.Ptr(armnetwork.TransportProtocolTCP),
							},
						},
					},
				},
			},
			expectedErr: true,
		},
		{
			desc: "checkLoadBalancerResourcesConflicts should not report the conflict error if there " +
				"is no conflicted loadBalancer resources",
			fipID: "fip",
			existingLB: &armnetwork.LoadBalancer{
				Name: ptr.To("lb"),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{
							Name: ptr.To("aservice2-rule"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To("fip")},
								FrontendPort:            ptr.To(int32(90)),
								Protocol:                to.Ptr(armnetwork.TransportProtocolTCP),
							},
						},
					},
					InboundNatRules: []*armnetwork.InboundNatRule{
						{
							Name: ptr.To("aservice1-rule"),
							Properties: &armnetwork.InboundNatRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To("fip")},
								FrontendPort:            ptr.To(int32(90)),
								Protocol:                to.Ptr(armnetwork.TransportProtocolTCP),
							},
						},
					},
					InboundNatPools: []*armnetwork.InboundNatPool{
						{
							Name: ptr.To("aservice1-rule"),
							Properties: &armnetwork.InboundNatPoolPropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To("fip")},
								FrontendPortRangeStart:  ptr.To(int32(800)),
								FrontendPortRangeEnd:    ptr.To(int32(900)),
								Protocol:                to.Ptr(armnetwork.TransportProtocolTCP),
							},
						},
					},
				},
			},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.desc, func(t *testing.T) {
			err := az.checkLoadBalancerResourcesConflicts(testCase.existingLB, testCase.fipID, &service)
			assert.Equal(t, testCase.expectedErr, err != nil)
		})
	}
}

func buildLBWithVMIPs(clusterName string, vmIPs []string) *armnetwork.LoadBalancer {
	lb := armnetwork.LoadBalancer{
		Name: ptr.To(clusterName),
		Properties: &armnetwork.LoadBalancerPropertiesFormat{
			BackendAddressPools: []*armnetwork.BackendAddressPool{
				{
					Name: ptr.To(clusterName),
					Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
						LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{},
					},
				},
			},
		},
	}

	for _, vmIP := range vmIPs {
		vmIP := vmIP
		(lb.Properties.BackendAddressPools)[0].Properties.LoadBalancerBackendAddresses = append(lb.Properties.BackendAddressPools[0].Properties.LoadBalancerBackendAddresses, &armnetwork.LoadBalancerBackendAddress{
			Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
				IPAddress: &vmIP,
				VirtualNetwork: &armnetwork.SubResource{
					ID: ptr.To("vnet"),
				},
			},
		})
	}

	return &lb
}

func buildDefaultTestLB(name string, backendIPConfigs []string) armnetwork.LoadBalancer {
	expectedLB := armnetwork.LoadBalancer{
		Name: ptr.To(name),
		Properties: &armnetwork.LoadBalancerPropertiesFormat{
			BackendAddressPools: []*armnetwork.BackendAddressPool{
				{
					Name: ptr.To(name),
					Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
						BackendIPConfigurations: []*armnetwork.InterfaceIPConfiguration{},
					},
				},
			},
		},
	}
	backendIPConfigurations := make([]*armnetwork.InterfaceIPConfiguration, 0)
	for _, ipConfig := range backendIPConfigs {
		backendIPConfigurations = append(backendIPConfigurations, &armnetwork.InterfaceIPConfiguration{ID: ptr.To(ipConfig)})
	}
	(expectedLB.Properties.BackendAddressPools)[0].Properties.BackendIPConfigurations = backendIPConfigurations
	return expectedLB
}

func TestEnsurePIPTagged(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	cloud := GetTestCloud(ctrl)
	cloud.Tags = "a=x,y=z"

	service := v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				consts.ServiceAnnotationAzurePIPTags: "A=b,c=d,e=,=f,ghi,k8s-azure-service-suffix=b,prefix-k8s-azure-service=b",
			},
		},
	}
	pip := armnetwork.PublicIPAddress{
		Tags: map[string]*string{
			consts.ClusterNameKey:     ptr.To("testCluster"),
			consts.ServiceTagKey:      ptr.To("default/svc1,default/svc2"),
			consts.ServiceUsingDNSKey: ptr.To("default/svc1"),
			"foo":                     ptr.To("bar"),
			"a":                       ptr.To("j"),
			"m":                       ptr.To("n"),
		},
	}

	t.Run("ensurePIPTagged should ensure the pip is tagged as configured", func(t *testing.T) {
		expectedPIP := armnetwork.PublicIPAddress{
			Tags: map[string]*string{
				consts.ClusterNameKey:      ptr.To("testCluster"),
				consts.ServiceTagKey:       ptr.To("default/svc1,default/svc2"),
				consts.ServiceUsingDNSKey:  ptr.To("default/svc1"),
				"foo":                      ptr.To("bar"),
				"a":                        ptr.To("b"),
				"c":                        ptr.To("d"),
				"y":                        ptr.To("z"),
				"m":                        ptr.To("n"),
				"e":                        ptr.To(""),
				"k8s-azure-service-suffix": ptr.To("b"),
				"prefix-k8s-azure-service": ptr.To("b"),
			},
		}
		changed := cloud.ensurePIPTagged(&service, &pip)
		assert.True(t, changed)
		assert.Equal(t, expectedPIP, pip)
	})

	t.Run("ensurePIPTagged should delete the old tags if the SystemTags is set", func(t *testing.T) {
		cloud.SystemTags = "a,foo"
		expectedPIP := armnetwork.PublicIPAddress{
			Tags: map[string]*string{
				consts.ClusterNameKey:      ptr.To("testCluster"),
				consts.ServiceTagKey:       ptr.To("default/svc1,default/svc2"),
				consts.ServiceUsingDNSKey:  ptr.To("default/svc1"),
				"foo":                      ptr.To("bar"),
				"a":                        ptr.To("b"),
				"c":                        ptr.To("d"),
				"y":                        ptr.To("z"),
				"e":                        ptr.To(""),
				"k8s-azure-service-suffix": ptr.To("b"),
				"prefix-k8s-azure-service": ptr.To("b"),
			},
		}
		changed := cloud.ensurePIPTagged(&service, &pip)
		assert.True(t, changed)
		assert.Equal(t, expectedPIP, pip)
	})

	t.Run("ensurePIPTagged should support TagsMap", func(t *testing.T) {
		cloud.SystemTags = "a,foo"
		cloud.TagsMap = map[string]string{"a": "c", "a=b": "c=d", "Y": "zz"}
		expectedPIP := armnetwork.PublicIPAddress{
			Tags: map[string]*string{
				consts.ClusterNameKey:      ptr.To("testCluster"),
				consts.ServiceTagKey:       ptr.To("default/svc1,default/svc2"),
				consts.ServiceUsingDNSKey:  ptr.To("default/svc1"),
				"foo":                      ptr.To("bar"),
				"a":                        ptr.To("b"),
				"c":                        ptr.To("d"),
				"a=b":                      ptr.To("c=d"),
				"e":                        ptr.To(""),
				"k8s-azure-service-suffix": ptr.To("b"),
				"prefix-k8s-azure-service": ptr.To("b"),
			},
		}
		changed := cloud.ensurePIPTagged(&service, &pip)
		assert.True(t, changed)
		assert.Equal(t, expectedPIP, pip)
	})
}

func TestEnsurePIPTaggedShouldIgnoreReservedTagKeysFromAnnotation(t *testing.T) {
	const (
		existingValue   = "existing-value"
		annotationValue = "annotation-value"
	)

	// Tag keys whose values the controller owns.
	reservedKeys := []string{
		consts.ClusterNameKey,
		consts.LegacyClusterNameKey,
		consts.ServiceTagKey,
		consts.LegacyServiceTagKey,
		consts.ServiceUsingDNSKey,
		consts.LegacyServiceUsingDNSKey,
	}

	newService := func(annotationKey string) v1.Service {
		return v1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{
					consts.ServiceAnnotationAzurePIPTags: annotationKey + "=" + annotationValue,
				},
			},
		}
	}

	for _, reservedKey := range reservedKeys {
		// Azure resource tag names are case-insensitive, so any spelling must be treated as reserved.
		for _, annotationKey := range []string{reservedKey, strings.ToUpper(reservedKey)} {
			t.Run(fmt.Sprintf("annotation key %s, tag already set on the PIP", annotationKey), func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()

				cloud := GetTestCloud(ctrl)
				service := newService(annotationKey)
				pip := armnetwork.PublicIPAddress{
					Tags: map[string]*string{
						reservedKey: ptr.To(existingValue),
						"foo":       ptr.To("bar"),
					},
				}

				cloud.ensurePIPTagged(&service, &pip)

				assert.Equal(t, existingValue, ptr.Deref(pip.Tags[reservedKey], ""),
					"the controller-owned value must be preserved")
				for k, v := range pip.Tags {
					assert.NotEqual(t, annotationValue, ptr.Deref(v, ""),
						"tag key %q must not carry a value supplied by the annotation", k)
				}
			})

			t.Run(fmt.Sprintf("annotation key %s, tag not set on the PIP", annotationKey), func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()

				cloud := GetTestCloud(ctrl)
				service := newService(annotationKey)
				pip := armnetwork.PublicIPAddress{
					Tags: map[string]*string{"foo": ptr.To("bar")},
				}

				changed := cloud.ensurePIPTagged(&service, &pip)

				assert.False(t, changed)
				assert.Equal(t, map[string]*string{"foo": ptr.To("bar")}, pip.Tags,
					"the annotation must not change the PIP tags")
			})
		}
	}
}

func TestEnsurePIPIPTagged(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	newIPTag := func(tagType, tag string) *armnetwork.IPTag {
		return &armnetwork.IPTag{
			IPTagType: ptr.To(tagType),
			Tag:       ptr.To(tag),
		}
	}

	tests := []struct {
		desc            string
		enableMutation  bool
		annotations     map[string]string
		inputPIP        armnetwork.PublicIPAddress
		expectedChanged bool
		expectedIPTags  []*armnetwork.IPTag
	}{
		{
			desc:           "mutation disabled should be no-op",
			enableMutation: false,
			annotations: map[string]string{
				consts.ServiceAnnotationIPTagsForPublicIP: "FirstPartyUsage=/Unprivileged",
			},
			inputPIP: armnetwork.PublicIPAddress{
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPTags: []*armnetwork.IPTag{newIPTag("FirstPartyUsage", "/NonProd")},
				},
			},
			expectedChanged: false,
			expectedIPTags:  []*armnetwork.IPTag{newIPTag("FirstPartyUsage", "/NonProd")},
		},
		{
			desc:            "mutation enabled annotation absent should be no-op",
			enableMutation:  true,
			annotations:     map[string]string{},
			inputPIP:        armnetwork.PublicIPAddress{Properties: &armnetwork.PublicIPAddressPropertiesFormat{}},
			expectedChanged: false,
			expectedIPTags:  nil,
		},
		{
			desc:           "mutation enabled FirstPartyUsage tags match should be no-op",
			enableMutation: true,
			annotations: map[string]string{
				consts.ServiceAnnotationIPTagsForPublicIP: "FirstPartyUsage=/NonProd",
			},
			inputPIP: armnetwork.PublicIPAddress{
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPTags: []*armnetwork.IPTag{newIPTag("FirstPartyUsage", "/NonProd")},
				},
			},
			expectedChanged: false,
			expectedIPTags:  []*armnetwork.IPTag{newIPTag("FirstPartyUsage", "/NonProd")},
		},
		{
			desc:           "mutation enabled FirstPartyUsage tags mismatch should update",
			enableMutation: true,
			annotations: map[string]string{
				consts.ServiceAnnotationIPTagsForPublicIP: "FirstPartyUsage=/Unprivileged",
			},
			inputPIP: armnetwork.PublicIPAddress{
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPTags: []*armnetwork.IPTag{newIPTag("FirstPartyUsage", "/NonProd")},
				},
			},
			expectedChanged: true,
			expectedIPTags:  []*armnetwork.IPTag{newIPTag("FirstPartyUsage", "/Unprivileged")},
		},
		{
			desc:           "mutation enabled non-FirstPartyUsage drop should pass through",
			enableMutation: true,
			annotations: map[string]string{
				consts.ServiceAnnotationIPTagsForPublicIP: "FirstPartyUsage=/NonProd",
			},
			inputPIP: armnetwork.PublicIPAddress{
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPTags: []*armnetwork.IPTag{newIPTag("RoutingPreference", "Internet")},
				},
			},
			expectedChanged: true,
			expectedIPTags:  []*armnetwork.IPTag{newIPTag("FirstPartyUsage", "/NonProd")},
		},
		{
			desc:           "mutation enabled empty annotation clears FirstPartyUsage tags",
			enableMutation: true,
			annotations: map[string]string{
				consts.ServiceAnnotationIPTagsForPublicIP: "",
			},
			inputPIP: armnetwork.PublicIPAddress{
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPTags: []*armnetwork.IPTag{newIPTag("FirstPartyUsage", "/NonProd")},
				},
			},
			expectedChanged: true,
			expectedIPTags:  []*armnetwork.IPTag{},
		},
		{
			desc:           "mutation enabled nil Properties should be no-op",
			enableMutation: true,
			annotations: map[string]string{
				consts.ServiceAnnotationIPTagsForPublicIP: "FirstPartyUsage=/NonProd",
			},
			inputPIP:        armnetwork.PublicIPAddress{},
			expectedChanged: false,
			expectedIPTags:  nil,
		},
		{
			desc:           "mutation enabled non-FirstPartyUsage value change should pass through",
			enableMutation: true,
			annotations: map[string]string{
				consts.ServiceAnnotationIPTagsForPublicIP: "RoutingPreference=Microsoft",
			},
			inputPIP: armnetwork.PublicIPAddress{
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPTags: []*armnetwork.IPTag{newIPTag("RoutingPreference", "Internet")},
				},
			},
			expectedChanged: true,
			expectedIPTags:  []*armnetwork.IPTag{newIPTag("RoutingPreference", "Microsoft")},
		},
		{
			desc:           "mutation enabled new non-FirstPartyUsage tag should pass through",
			enableMutation: true,
			annotations: map[string]string{
				consts.ServiceAnnotationIPTagsForPublicIP: "RoutingPreference=Internet",
			},
			inputPIP: armnetwork.PublicIPAddress{
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPTags: []*armnetwork.IPTag{},
				},
			},
			expectedChanged: true,
			expectedIPTags:  []*armnetwork.IPTag{newIPTag("RoutingPreference", "Internet")},
		},
		{
			desc:           "mutation enabled equivalent non-FirstPartyUsage tags should be no-op",
			enableMutation: true,
			annotations: map[string]string{
				consts.ServiceAnnotationIPTagsForPublicIP: "RoutingPreference=Internet",
			},
			inputPIP: armnetwork.PublicIPAddress{
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPTags: []*armnetwork.IPTag{newIPTag("RoutingPreference", "Internet")},
				},
			},
			expectedChanged: false,
			expectedIPTags:  []*armnetwork.IPTag{newIPTag("RoutingPreference", "Internet")},
		},
		{
			desc:           "mutation enabled new FirstPartyUsage tag should update",
			enableMutation: true,
			annotations: map[string]string{
				consts.ServiceAnnotationIPTagsForPublicIP: "FirstPartyUsage=/NonProd",
			},
			inputPIP: armnetwork.PublicIPAddress{
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					IPTags: []*armnetwork.IPTag{},
				},
			},
			expectedChanged: true,
			expectedIPTags:  []*armnetwork.IPTag{newIPTag("FirstPartyUsage", "/NonProd")},
		},
	}

	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			cloud := GetTestCloud(ctrl)
			cloud.EnableIPTagMutationForExistingPublicIP = tc.enableMutation

			service := v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: tc.annotations,
				},
			}
			pip := tc.inputPIP

			changed, err := cloud.ensurePIPIPTagged(&service, &pip)

			assert.NoError(t, err)
			assert.Equal(t, tc.expectedChanged, changed)
			if pip.Properties == nil {
				assert.Nil(t, tc.expectedIPTags)
				return
			}
			assert.Equal(t, tc.expectedIPTags, pip.Properties.IPTags)
		})
	}
}

func TestEnsureLoadBalancerTagged(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	for _, tc := range []struct {
		description               string
		existedTags, expectedTags map[string]*string
		newTags, systemTags       string
		expectedChanged           bool
	}{
		{
			description:     "ensureLoadBalancerTagged should not delete the old tags if SystemTags is not specified",
			existedTags:     map[string]*string{"a": ptr.To("b")},
			newTags:         "c=d",
			expectedTags:    map[string]*string{"a": ptr.To("b"), "c": ptr.To("d")},
			expectedChanged: true,
		},
		{
			description:     "ensureLoadBalancerTagged should delete the old tags if SystemTags is specified",
			existedTags:     map[string]*string{"a": ptr.To("b"), "c": ptr.To("d"), "h": ptr.To("i")},
			newTags:         "c=e,f=g",
			systemTags:      "a,x,y,z",
			expectedTags:    map[string]*string{"a": ptr.To("b"), "c": ptr.To("e"), "f": ptr.To("g")},
			expectedChanged: true,
		},
	} {
		t.Run(tc.description, func(t *testing.T) {
			cloud := GetTestCloud(ctrl)
			cloud.Tags = tc.newTags
			cloud.SystemTags = tc.systemTags
			lb := &armnetwork.LoadBalancer{Tags: tc.existedTags}

			changed := cloud.ensureLoadBalancerTagged(lb)
			assert.Equal(t, tc.expectedChanged, changed)
			assert.Equal(t, tc.expectedTags, lb.Tags)
		})
	}
}

func TestRemoveFrontendIPConfigurationFromLoadBalancerDelete(t *testing.T) {
	k8sFx := fixture.NewFixture().Kubernetes()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	t.Run("removeFrontendIPConfigurationFromLoadBalancer should remove the unwanted frontend IP configuration and delete the orphaned LB", func(t *testing.T) {
		fip := &armnetwork.FrontendIPConfiguration{
			Name: ptr.To("testCluster"),
			ID:   ptr.To("testCluster-fip"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{
					ID: ptr.To("pipID"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
					},
				},
				PrivateIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
			},
		}
		service := k8sFx.Service().
			WithUID("svc1").
			WithIPFamilies(v1.IPv4Protocol).
			WithPorts(k8sFx.TCPPort(80)).
			Build()
		lb := getTestLoadBalancer(ptr.To("lb"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("testCluster"), service, "standard")
		bid := "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/k8s-agentpool1-00000000-nic-0/ipConfigurations/ipconfig1"
		lb.Properties.BackendAddressPools = []*armnetwork.BackendAddressPool{
			{
				Name: ptr.To("testCluster"),
				Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
					BackendIPConfigurations: []*armnetwork.InterfaceIPConfiguration{
						{ID: ptr.To(bid)},
					},
				},
			},
		}
		cloud := GetTestCloud(ctrl)
		mockLBClient := cloud.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
		mockLBClient.EXPECT().Delete(gomock.Any(), "rg", "lb").Return(nil)
		mockPLSRepo := cloud.plsRepo.(*privatelinkservice.MockRepository)
		mockPLSRepo.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&armnetwork.PrivateLinkService{ID: to.Ptr(consts.PrivateLinkServiceNotExistID)}, nil)
		existingLBs := []*armnetwork.LoadBalancer{{Name: ptr.To("lb")}}
		_, _, err := cloud.removeFrontendIPConfigurationFromLoadBalancer(context.TODO(), lb, existingLBs, []*armnetwork.FrontendIPConfiguration{fip}, "testCluster", &service)
		assert.NoError(t, err)
	})
}

func TestRemoveFrontendIPConfigurationFromLoadBalancerUpdate(t *testing.T) {
	k8sFx := fixture.NewFixture().Kubernetes()

	t.Run("removeFrontendIPConfigurationFromLoadBalancer should remove the unwanted frontend IP configuration and update the LB if there are remaining frontend IP configurations", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		cloud := GetTestCloud(ctrl)
		fip := &armnetwork.FrontendIPConfiguration{
			Name: ptr.To("testCluster"),
			ID:   ptr.To("testCluster-fip"),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{
					ID: ptr.To("pipID"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
					},
				},
				PrivateIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
			},
		}
		service := k8sFx.Service().
			WithUID("svc1").
			WithIPFamilies(v1.IPv4Protocol).
			WithPorts(k8sFx.TCPPort(80)).
			Build()
		lb := getTestLoadBalancer(ptr.To("lb"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("testCluster"), service, "standard")
		lb.Properties.FrontendIPConfigurations = append(lb.Properties.FrontendIPConfigurations, &armnetwork.FrontendIPConfiguration{Name: ptr.To("fip1")})
		mockLBClient := cloud.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
		mockLBClient.EXPECT().CreateOrUpdate(gomock.Any(), "rg", "lb", gomock.Any()).Return(nil, nil)
		mockPLSRepo := cloud.plsRepo.(*privatelinkservice.MockRepository)
		mockPLSRepo.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&armnetwork.PrivateLinkService{ID: to.Ptr(consts.PrivateLinkServiceNotExistID)}, nil)
		_, _, err := cloud.removeFrontendIPConfigurationFromLoadBalancer(context.TODO(), lb, []*armnetwork.LoadBalancer{}, []*armnetwork.FrontendIPConfiguration{fip}, "testCluster", &service)
		assert.NoError(t, err)
	})
}

func TestRemoveFrontendIPConfigurationFromLoadBalancerDualStack(t *testing.T) {
	k8sFx := fixture.NewFixture().Kubernetes()

	// Cover both IP-family orders in every frontend position, with zero to two
	// unrelated frontends. Removing entries while iterating from first to last
	// can skip a frontend or panic.
	for _, frontendCount := range []int{2, 3, 4} {
		for ipv4Index := range frontendCount {
			for ipv6Index := range frontendCount {
				if ipv4Index == ipv6Index {
					continue
				}
				name := fmt.Sprintf("total-frontends=%d/IPv4-index=%d/IPv6-index=%d", frontendCount, ipv4Index, ipv6Index)
				t.Run(name, func(t *testing.T) {
					ctrl := gomock.NewController(t)
					cloud := GetTestCloud(ctrl)
					service := k8sFx.Service().
						WithUID("service1").
						WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
						WithPorts(k8sFx.TCPPort(80)).
						Build()
					lb := getTestLoadBalancerDualStack(ptr.To("lb"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("aservice1"), service, consts.LoadBalancerSKUStandard)
					fips := lb.Properties.FrontendIPConfigurations
					lb.Properties.FrontendIPConfigurations = make([]*armnetwork.FrontendIPConfiguration, frontendCount)
					lb.Properties.FrontendIPConfigurations[ipv4Index] = fips[0]
					lb.Properties.FrontendIPConfigurations[ipv6Index] = fips[1]

					// Fill unused positions with unrelated Services' frontends. Their
					// frontends, rules, and probes must be preserved.
					expectedFIPs := make([]*armnetwork.FrontendIPConfiguration, 0, frontendCount-2)
					expectedRules := make([]*armnetwork.LoadBalancingRule, 0, frontendCount-2)
					expectedProbes := make([]*armnetwork.Probe, 0, frontendCount-2)
					for i := range frontendCount {
						if i == ipv4Index || i == ipv6Index {
							continue
						}
						otherService := k8sFx.Service().
							WithName(fmt.Sprintf("service%d", i+2)).
							WithPorts(k8sFx.TCPPort(80)).
							Build()
						otherLB := getTestLoadBalancer(ptr.To("lb"), ptr.To("rg"), ptr.To("testCluster"),
							ptr.To("a"+otherService.Name), otherService, consts.LoadBalancerSKUStandard)
						otherFIP := otherLB.Properties.FrontendIPConfigurations[0]
						otherProbe := otherLB.Properties.Probes[0]
						otherRule := otherLB.Properties.LoadBalancingRules[0]
						otherFIP.Properties.PublicIPAddress.ID = ptr.To(fmt.Sprintf(
							"%s/providers/Microsoft.Network/publicIPAddresses/testCluster-%s", rgprefix, *otherFIP.Name))
						otherProbe.ID = ptr.To(cloud.getLoadBalancerProbeID(*otherLB.Name, *otherProbe.Name))
						otherRule.Properties.FrontendIPConfiguration.ID = otherFIP.ID
						otherRule.Properties.Probe.ID = otherProbe.ID
						lb.Properties.FrontendIPConfigurations[i] = otherFIP
						lb.Properties.LoadBalancingRules = append(lb.Properties.LoadBalancingRules, otherLB.Properties.LoadBalancingRules...)
						lb.Properties.Probes = append(lb.Properties.Probes, otherLB.Properties.Probes...)
						expectedFIPs = append(expectedFIPs, otherLB.Properties.FrontendIPConfigurations...)
						expectedRules = append(expectedRules, otherLB.Properties.LoadBalancingRules...)
						expectedProbes = append(expectedProbes, otherLB.Properties.Probes...)
					}

					mockPLSRepo := cloud.plsRepo.(*privatelinkservice.MockRepository)
					mockPLSRepo.EXPECT().Get(gomock.Any(), "rg", *fips[0].ID, gomock.Any()).
						Return(&armnetwork.PrivateLinkService{ID: ptr.To(consts.PrivateLinkServiceNotExistID)}, nil)
					mockLBClient := cloud.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
					expectedDeletedLBName := ""
					if len(expectedFIPs) == 0 {
						mockLBClient.EXPECT().Delete(gomock.Any(), "rg", "lb").Return(nil)
						expectedDeletedLBName = "lb"
					} else {
						mockLBClient.EXPECT().CreateOrUpdate(gomock.Any(), "rg", "lb", gomock.Any()).
							DoAndReturn(func(_ context.Context, _, _ string, updatedLB armnetwork.LoadBalancer) (*armnetwork.LoadBalancer, error) {
								assert.Equal(t, expectedFIPs, updatedLB.Properties.FrontendIPConfigurations)
								assert.Equal(t, expectedRules, updatedLB.Properties.LoadBalancingRules)
								assert.Equal(t, expectedProbes, updatedLB.Properties.Probes)
								return &updatedLB, nil
							})
					}

					assert.NotPanics(t, func() {
						deletedLBName, deletedPLS, err := cloud.removeFrontendIPConfigurationFromLoadBalancer(
							context.Background(), lb, []*armnetwork.LoadBalancer{lb}, fips, "testCluster", &service)
						assert.NoError(t, err)
						assert.Equal(t, expectedDeletedLBName, deletedLBName)
						assert.False(t, deletedPLS)
						assert.Equal(t, expectedFIPs, lb.Properties.FrontendIPConfigurations)
						assert.Equal(t, expectedRules, lb.Properties.LoadBalancingRules)
						assert.Equal(t, expectedProbes, lb.Properties.Probes)
					})
				})
			}
		}
	}
}

func TestCleanOrphanedLoadBalancerLBInUseByVMSS(t *testing.T) {
	k8sFx := fixture.NewFixture().Kubernetes()

	t.Run("cleanOrphanedLoadBalancer should retry deleting lb when meeting LoadBalancerInUseByVirtualMachineScaleSet", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		cloud := GetTestCloud(ctrl)
		vmss, err := newScaleSet(cloud)
		assert.NoError(t, err)
		cloud.VMSet = vmss
		cloud.LoadBalancerSKU = consts.LoadBalancerSKUStandard

		mockLBClient := cloud.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
		mockLBClient.EXPECT().Delete(gomock.Any(), "rg", "test").Return(&azcore.ResponseError{ErrorCode: LBInUseRawError})
		mockLBClient.EXPECT().Delete(gomock.Any(), "rg", "test").Return(nil)

		expectedVMSS := buildTestVMSSWithLB(testVMSSName, "vmss-vm-", []string{testLBBackendpoolID0}, false)
		mockVMSSClient := cloud.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
		mockVMSSClient.EXPECT().List(gomock.Any(), "rg").Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, nil).MaxTimes(2)
		mockVMSSClient.EXPECT().Get(gomock.Any(), "rg", testVMSSName, gomock.Any()).Return(expectedVMSS, nil)
		mockVMSSClient.EXPECT().CreateOrUpdate(gomock.Any(), "rg", testVMSSName, gomock.Any()).Return(nil, nil)

		service := k8sFx.Service().
			WithNamespace(metav1.NamespaceDefault).
			WithName("test").
			WithIPFamilies(v1.IPv4Protocol).
			WithPorts(k8sFx.TCPPort(80)).
			Build()
		lb := getTestLoadBalancer(ptr.To("test"), ptr.To("rg"), ptr.To("test"), ptr.To("test"), service, consts.LoadBalancerSKUStandard)
		(lb.Properties.BackendAddressPools)[0].ID = ptr.To(testLBBackendpoolID0)

		existingLBs := []*armnetwork.LoadBalancer{{Name: ptr.To("test")}}

		err = cloud.cleanOrphanedLoadBalancer(context.TODO(), lb, existingLBs, &service, "test")
		assert.NoError(t, err)
	})

	t.Run("cleanupOrphanedLoadBalancer should not call delete api if the lb does not exist", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		cloud := GetTestCloud(ctrl)
		vmss, err := newScaleSet(cloud)
		assert.NoError(t, err)
		cloud.VMSet = vmss
		cloud.LoadBalancerSKU = consts.LoadBalancerSKUStandard

		service := k8sFx.Service().
			WithNamespace(metav1.NamespaceDefault).
			WithName("test").
			WithIPFamilies(v1.IPv4Protocol).
			WithPorts(k8sFx.TCPPort(80)).
			Build()
		lb := getTestLoadBalancer(ptr.To("test"), ptr.To("rg"), ptr.To("test"), ptr.To("test"), service, consts.LoadBalancerSKUStandard)
		(lb.Properties.BackendAddressPools)[0].ID = ptr.To(testLBBackendpoolID0)

		existingLBs := []*armnetwork.LoadBalancer{}

		err = cloud.cleanOrphanedLoadBalancer(context.TODO(), lb, existingLBs, &service, "test")
		assert.NoError(t, err)
	})
}

func TestReconcileZonesForFrontendIPConfigs(t *testing.T) {
	k8sFx := fixture.NewFixture().Kubernetes()

	for _, tc := range []struct {
		description               string
		service                   v1.Service
		existingFrontendIPConfigs []*armnetwork.FrontendIPConfiguration
		existingPIPV4             *armnetwork.PublicIPAddress
		existingPIPV6             *armnetwork.PublicIPAddress
		status                    *v1.LoadBalancerStatus
		getZoneError              error
		regionZonesMap            map[string][]string
		expectedZones             []*string
		expectedDirty             bool
		expectedIPv4              *string
		expectedIPv6              *string
		expectedErr               error
	}{
		{
			description:               "reconcileFrontendIPConfigs should reconcile the zones for the new fip config",
			service:                   k8sFx.Service().WithUID("test").WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).Build(),
			existingFrontendIPConfigs: []*armnetwork.FrontendIPConfiguration{},
			existingPIPV4:             &armnetwork.PublicIPAddress{Name: ptr.To("testCluster-atest"), Location: ptr.To("eastus")},
			existingPIPV6:             &armnetwork.PublicIPAddress{Name: ptr.To("testCluster-atest-IPv6"), Location: ptr.To("eastus")},
			regionZonesMap:            map[string][]string{"westus": {"1", "2", "3"}, "eastus": {"1", "2"}},
			expectedDirty:             true,
		},
		{
			description: "reconcileFrontendIPConfigs should reconcile the zones for the new internal fip config",
			service: k8sFx.Service().
				WithUID("test").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithInternalEnabled().
				Build(),
			existingFrontendIPConfigs: []*armnetwork.FrontendIPConfiguration{},
			existingPIPV4:             &armnetwork.PublicIPAddress{Name: ptr.To("testCluster-atest"), Location: ptr.To("eastus")},
			existingPIPV6:             &armnetwork.PublicIPAddress{Name: ptr.To("testCluster-atest-IPv6"), Location: ptr.To("eastus")},
			regionZonesMap:            map[string][]string{"westus": {"1", "2", "3"}, "eastus": {"1", "2"}},
			expectedZones:             to.SliceOfPtrs("1", "2", "3"),
			expectedDirty:             true,
		},
		{
			description: "reconcileFrontendIPConfigs should report an error if failed to get zones",
			service: k8sFx.Service().
				WithUID("test").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithInternalEnabled().
				Build(),
			getZoneError: errors.New("get zone failed"),
			expectedErr:  errors.New("get zone failed"),
		},
		{
			description: "reconcileFrontendIPConfigs should use the nil zones of the existing frontend",
			service: k8sFx.Service().
				WithUID("test").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithInternalSubnet("subnet").
				WithInternalEnabled().
				Build(),
			existingFrontendIPConfigs: []*armnetwork.FrontendIPConfiguration{
				{
					Name: ptr.To("atest1"),
					Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
						Subnet: &armnetwork.Subnet{
							Name: ptr.To("subnet-1"),
						},
					},
				},
			},
			expectedDirty: true,
		},
		{
			description: "reconcileFrontendIPConfigs should use the non-nil zones of the existing frontend",
			service: k8sFx.Service().
				WithUID("test").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithInternalSubnet("subnet").
				WithInternalEnabled().
				Build(),
			existingFrontendIPConfigs: []*armnetwork.FrontendIPConfiguration{
				{
					Name: ptr.To("not-this-one"),
					Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
						Subnet: &armnetwork.Subnet{
							Name: ptr.To("subnet-1"),
						},
					},
					Zones: to.SliceOfPtrs("2"),
				},
				{
					Name: ptr.To("atest1"),
					Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
						Subnet: &armnetwork.Subnet{
							Name: ptr.To("subnet-1"),
						},
					},
					Zones: to.SliceOfPtrs("1"),
				},
			},
			expectedZones: to.SliceOfPtrs("1"),
			expectedDirty: true,
		},
		{
			description: "reconcileFrontendIPConfigs should reuse the existing private IP for internal services when subnet does not change",
			service: k8sFx.Service().
				WithUID("test").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithInternalEnabled().
				Build(),
			status: &v1.LoadBalancerStatus{
				Ingress: []v1.LoadBalancerIngress{
					{IP: "1.2.3.4"},
					{IP: "2001::1"},
				},
			},
			expectedIPv4:  ptr.To("1.2.3.4"),
			expectedIPv6:  ptr.To("2001::1"),
			expectedDirty: true,
		},
		{
			description: "reconcileFrontendIPConfigs should not reuse the existing private IP for internal services when subnet changes",
			service: k8sFx.Service().
				WithUID("test").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithInternalEnabled().
				Build(),
			status: &v1.LoadBalancerStatus{
				Ingress: []v1.LoadBalancerIngress{
					{IP: "1.2.3.6"},
					{IP: "2001::3"},
				},
			},
			expectedIPv4:  ptr.To(""),
			expectedIPv6:  ptr.To(""),
			expectedDirty: true,
		},
	} {
		t.Run(tc.description, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			cloud := GetTestCloud(ctrl)
			cloud.regionZonesMap = tc.regionZonesMap
			cloud.LoadBalancerSKU = string(armnetwork.LoadBalancerSKUNameStandard)

			lb := getTestLoadBalancer(ptr.To("lb"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("testCluster"), tc.service, "standard")
			existingFrontendIPConfigs := tc.existingFrontendIPConfigs
			lb.Properties.FrontendIPConfigurations = existingFrontendIPConfigs

			mockPIPClient := cloud.NetworkClientFactory.GetPublicIPAddressClient().(*mock_publicipaddressclient.MockInterface)
			firstV4 := mockPIPClient.EXPECT().List(gomock.Any(), "rg").Return([]*armnetwork.PublicIPAddress{}, nil).MaxTimes(2)
			firstV6 := mockPIPClient.EXPECT().List(gomock.Any(), "rg").Return([]*armnetwork.PublicIPAddress{}, nil).MaxTimes(2)
			mockPIPClient.EXPECT().Get(gomock.Any(), "rg", gomock.Any(), gomock.Any()).Return(tc.existingPIPV4, nil).MaxTimes(1).After(firstV4)
			mockPIPClient.EXPECT().Get(gomock.Any(), "rg", gomock.Any(), gomock.Any()).Return(tc.existingPIPV6, nil).MaxTimes(1).After(firstV6)
			mockPIPClient.EXPECT().CreateOrUpdate(gomock.Any(), "rg", gomock.Any(), gomock.Any()).Return(nil, nil).MaxTimes(2)

			subnetClient := cloud.subnetRepo.(*subnet.MockRepository)
			subnetClient.EXPECT().Get(gomock.Any(), "rg", "vnet", "subnet").Return(
				&armnetwork.Subnet{ID: ptr.To("subnet0"), Properties: &armnetwork.SubnetPropertiesFormat{AddressPrefixes: to.SliceOfPtrs("1.2.3.4/31", "2001::1/127")}}, nil).MaxTimes(1)

			zoneMock := cloud.zoneRepo.(*zone.MockRepository)
			zoneMock.EXPECT().ListZones(gomock.Any()).Return(map[string][]string{}, tc.getZoneError).MaxTimes(2)

			service := tc.service
			isDualStack := isServiceDualStack(&service)
			defaultLBFrontendIPConfigName := cloud.getDefaultFrontendIPConfigName(&service)
			lbFrontendIPConfigNames := map[bool]string{
				consts.IPVersionIPv4: getResourceByIPFamily(defaultLBFrontendIPConfigName, isDualStack, consts.IPVersionIPv4),
				consts.IPVersionIPv6: getResourceByIPFamily(defaultLBFrontendIPConfigName, isDualStack, consts.IPVersionIPv6),
			}
			_, _, dirty, err := cloud.reconcileFrontendIPConfigs(context.TODO(), "testCluster", &service, lb, tc.status, true, lbFrontendIPConfigNames)
			if tc.expectedErr == nil {
				assert.NoError(t, err)
			} else {
				assert.Contains(t, err.Error(), tc.expectedErr.Error())
			}
			assert.Equal(t, tc.expectedDirty, dirty)

			for _, fip := range lb.Properties.FrontendIPConfigurations {
				if strings.EqualFold(ptr.Deref(fip.Name, ""), defaultLBFrontendIPConfigName) {
					assert.Equal(t, tc.expectedZones, fip.Zones)
				}
			}

			checkExpectedIP := func(isIPv6 bool, expectedIP *string) {
				if expectedIP != nil {
					for _, fip := range lb.Properties.FrontendIPConfigurations {
						if strings.EqualFold(ptr.Deref(fip.Name, ""), lbFrontendIPConfigNames[isIPv6]) {
							assert.Equal(t, *expectedIP, ptr.Deref(fip.Properties.PrivateIPAddress, ""))
							if *expectedIP != "" {
								assert.Equal(t, to.Ptr(armnetwork.IPAllocationMethodStatic), (lb.Properties.FrontendIPConfigurations)[0].Properties.PrivateIPAllocationMethod)
							} else {
								assert.Equal(t, to.Ptr(armnetwork.IPAllocationMethodDynamic), (lb.Properties.FrontendIPConfigurations)[0].Properties.PrivateIPAllocationMethod)
							}
						}
					}
				}
			}
			checkExpectedIP(false, tc.expectedIPv4)
			checkExpectedIP(true, tc.expectedIPv6)
		})
	}
}

func TestReconcileFrontendIPConfigs(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	k8sFx := fixture.NewFixture().Kubernetes()

	testcases := []struct {
		desc          string
		service       v1.Service
		existingFIPs  []*armnetwork.FrontendIPConfiguration
		existingPIPs  []*armnetwork.PublicIPAddress
		status        *v1.LoadBalancerStatus
		wantLB        bool
		expectedDirty bool
		expectedFIPs  []*armnetwork.FrontendIPConfiguration
		expectedErr   error
	}{
		{
			desc:    "DualStack Service reconciles existing FIPs and does not touch others, not dirty",
			service: k8sFx.Service().WithUID("test").WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).Build(),
			existingFIPs: []*armnetwork.FrontendIPConfiguration{
				{
					Name: ptr.To("fipV4"),
					Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
						PublicIPAddress: &armnetwork.PublicIPAddress{
							Name: ptr.To("pipV4"),
							Properties: &armnetwork.PublicIPAddressPropertiesFormat{
								PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
								IPAddress:              ptr.To("1.2.3.4"),
							},
						},
					},
				},
				{
					Name: ptr.To("fipV6"),
					Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
						PublicIPAddress: &armnetwork.PublicIPAddress{
							Name: ptr.To("pipV6"),
							Properties: &armnetwork.PublicIPAddressPropertiesFormat{
								PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv6),
								IPAddress:              ptr.To("fe::1"),
							},
						},
					},
				},
				{
					Name: ptr.To("atest"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb/frontendIPConfigurations/atest"),
					Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
						PublicIPAddress: &armnetwork.PublicIPAddress{
							ID: ptr.To("testCluster-atest-id"),
						},
					},
				},
				{
					Name: ptr.To("atest-IPv6"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb/frontendIPConfigurations/atest-IPv6"),
					Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
						PublicIPAddress: &armnetwork.PublicIPAddress{
							ID: ptr.To("testCluster-atest-id-IPv6"),
						},
					},
				},
			},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("testCluster-atest"),
					ID:   ptr.To("testCluster-atest-id"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv4),
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
						IPAddress:                ptr.To("1.2.3.5"),
					},
				},
				{
					Name: ptr.To("testCluster-atest-IPv6"),
					ID:   ptr.To("testCluster-atest-id-IPv6"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
						IPAddress:                ptr.To("fe::2"),
					},
				},
				{
					Name: ptr.To("pipV4"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
						IPAddress:              ptr.To("1.2.3.4"),
					},
				},
				{
					Name: ptr.To("pipV6"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv6),
						IPAddress:              ptr.To("fe::1"),
					},
				},
			},
			status:        nil,
			wantLB:        true,
			expectedDirty: false,
			expectedFIPs: []*armnetwork.FrontendIPConfiguration{
				{
					Name: ptr.To("fipV4"),
					Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
						PublicIPAddress: &armnetwork.PublicIPAddress{
							Name: ptr.To("pipV4"),
							Properties: &armnetwork.PublicIPAddressPropertiesFormat{
								PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
								IPAddress:              ptr.To("1.2.3.4"),
							},
						},
					},
				},
				{
					Name: ptr.To("fipV6"),
					Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
						PublicIPAddress: &armnetwork.PublicIPAddress{
							Name: ptr.To("pipV6"),
							Properties: &armnetwork.PublicIPAddressPropertiesFormat{
								PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv6),
								IPAddress:              ptr.To("fe::1"),
							},
						},
					},
				},
				{
					Name: ptr.To("atest"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb/frontendIPConfigurations/atest"),
					Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
						PublicIPAddress: &armnetwork.PublicIPAddress{
							ID: ptr.To("testCluster-atest-id"),
						},
					},
				},
				{
					Name: ptr.To("atest-IPv6"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb/frontendIPConfigurations/atest-IPv6"),
					Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
						PublicIPAddress: &armnetwork.PublicIPAddress{
							ID: ptr.To("testCluster-atest-id-IPv6"),
						},
					},
				},
			},
		},
		{
			desc:    "DualStack Service reconciles existing FIPs, wantLB == false, but an FIP ID is empty, should return error",
			service: k8sFx.Service().WithUID("test").WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).Build(),
			existingFIPs: []*armnetwork.FrontendIPConfiguration{
				{
					Name: ptr.To("atest"),
					Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
						PublicIPAddress: &armnetwork.PublicIPAddress{
							ID: ptr.To("testCluster-atest-id"),
						},
					},
				},
				{
					Name: ptr.To("atest-IPv6"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb/frontendIPConfigurations/atest-IPv6"),
					Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
						PublicIPAddress: &armnetwork.PublicIPAddress{
							ID: ptr.To("testCluster-atest-id-IPv6"),
						},
					},
				},
			},
			status:      nil,
			wantLB:      false,
			expectedErr: fmt.Errorf("isFrontendIPConfigUnsafeToDelete: incorrect parameters"),
		},
		{
			desc:    "IPv6 Service with existing IPv4 FIP",
			service: k8sFx.Service().WithUID("test").WithIPFamilies(v1.IPv6Protocol).Build(),
			existingFIPs: []*armnetwork.FrontendIPConfiguration{
				{
					Name: ptr.To("fipV4"),
					Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
						PublicIPAddress: &armnetwork.PublicIPAddress{
							Name: ptr.To("pipV4"),
							Properties: &armnetwork.PublicIPAddressPropertiesFormat{
								PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
								IPAddress:              ptr.To("1.2.3.4"),
							},
						},
					},
				},
			},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("testCluster-atest"),
					ID:   ptr.To("testCluster-atest-id"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
						PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
						IPAddress:                ptr.To("fe::1"),
					},
					SKU: &armnetwork.PublicIPAddressSKU{
						Name: to.Ptr(armnetwork.PublicIPAddressSKUNameStandard),
					},
				},
				{
					Name: ptr.To("pipV4"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
						IPAddress:              ptr.To("1.2.3.4"),
					},
					SKU: &armnetwork.PublicIPAddressSKU{
						Name: to.Ptr(armnetwork.PublicIPAddressSKUNameStandard),
					},
				},
			},
			status:        nil,
			wantLB:        true,
			expectedDirty: true,
			expectedFIPs: []*armnetwork.FrontendIPConfiguration{
				{
					Name: ptr.To("fipV4"),
					Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
						PublicIPAddress: &armnetwork.PublicIPAddress{
							Name: ptr.To("pipV4"),
							Properties: &armnetwork.PublicIPAddressPropertiesFormat{
								PublicIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
								IPAddress:              ptr.To("1.2.3.4"),
							},
						},
					},
				},
				{
					Name: ptr.To("atest"),
					ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb/frontendIPConfigurations/atest"),
					Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
						PublicIPAddress: &armnetwork.PublicIPAddress{
							ID: ptr.To("testCluster-atest-id"),
						},
					},
				},
			},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			cloud := GetTestCloud(ctrl)
			cloud.LoadBalancerSKU = string(armnetwork.LoadBalancerSKUNameStandard)

			lb := getTestLoadBalancer(ptr.To("lb"), ptr.To("rg"), ptr.To("testCluster"), ptr.To("testCluster"), tc.service, "standard")
			existingFIPs := tc.existingFIPs
			lb.Properties.FrontendIPConfigurations = existingFIPs

			mockPIPClient := cloud.NetworkClientFactory.GetPublicIPAddressClient().(*mock_publicipaddressclient.MockInterface)
			mockPIPClient.EXPECT().List(gomock.Any(), "rg").Return(tc.existingPIPs, nil).MaxTimes(2)
			for _, pip := range tc.existingPIPs {
				mockPIPClient.EXPECT().Get(gomock.Any(), "rg", *pip.Name, gomock.Any()).Return(pip, nil).MaxTimes(1)
			}

			service := tc.service
			isDualStack := isServiceDualStack(&service)
			defaultLBFrontendIPConfigName := cloud.getDefaultFrontendIPConfigName(&service)
			lbFrontendIPConfigNames := map[bool]string{
				false: getResourceByIPFamily(defaultLBFrontendIPConfigName, isDualStack, false),
				true:  getResourceByIPFamily(defaultLBFrontendIPConfigName, isDualStack, true),
			}
			_, _, dirty, err := cloud.reconcileFrontendIPConfigs(context.TODO(), "testCluster", &service, lb, tc.status, tc.wantLB, lbFrontendIPConfigNames)
			if tc.expectedErr != nil {
				assert.Equal(t, tc.expectedErr, err)
			} else {
				assert.Nil(t, err)
				assert.Equal(t, tc.expectedDirty, dirty)
				assert.Equal(t, tc.expectedFIPs, lb.Properties.FrontendIPConfigurations)
			}
		})
	}
}

func TestReconcileIPSettings(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	k8sFx := fixture.NewFixture().Kubernetes()

	testcases := []struct {
		desc                     string
		SKU                      string
		pip                      *armnetwork.PublicIPAddress
		isIPv6                   bool
		expectedChanged          bool
		expectedIPVersion        armnetwork.IPVersion
		expectedAllocationMethod armnetwork.IPAllocationMethod
	}{
		{
			desc: "correct IPv4 PIP",
			SKU:  consts.LoadBalancerSKUStandard,
			pip: &armnetwork.PublicIPAddress{
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv4),
					PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
				},
			},
			isIPv6:                   false,
			expectedChanged:          false,
			expectedIPVersion:        armnetwork.IPVersionIPv4,
			expectedAllocationMethod: armnetwork.IPAllocationMethodStatic,
		},
		{
			desc: "IPv4 PIP but IP version is IPv6",
			SKU:  consts.LoadBalancerSKUStandard,
			pip: &armnetwork.PublicIPAddress{
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
					PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
				},
			},
			isIPv6:                   false,
			expectedChanged:          true,
			expectedIPVersion:        armnetwork.IPVersionIPv4,
			expectedAllocationMethod: armnetwork.IPAllocationMethodStatic,
		},
		{
			desc: "IPv6 PIP but allocation method is dynamic with standard SKU",
			SKU:  consts.LoadBalancerSKUStandard,
			pip: &armnetwork.PublicIPAddress{
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
					PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodDynamic),
				},
			},
			isIPv6:                   true,
			expectedChanged:          true,
			expectedIPVersion:        armnetwork.IPVersionIPv6,
			expectedAllocationMethod: armnetwork.IPAllocationMethodStatic,
		},
		{
			desc: "IPv6 PIP but allocation method is static with basic SKU",
			SKU:  consts.LoadBalancerSKUBasic,
			pip: &armnetwork.PublicIPAddress{
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{
					PublicIPAddressVersion:   to.Ptr(armnetwork.IPVersionIPv6),
					PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
				},
			},
			isIPv6:                   true,
			expectedChanged:          true,
			expectedIPVersion:        armnetwork.IPVersionIPv6,
			expectedAllocationMethod: armnetwork.IPAllocationMethodDynamic,
		},
	}
	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			az := GetTestCloud(ctrl)
			az.LoadBalancerSKU = tc.SKU
			pip := tc.pip
			pip.Name = ptr.To("pip")
			service := k8sFx.Service().Build()
			changed := az.reconcileIPSettings(pip, &service, tc.isIPv6)
			assert.Equal(t, tc.expectedChanged, changed)
			assert.NotNil(t, pip.Properties)
			assert.Equal(t, *pip.Properties.PublicIPAddressVersion, tc.expectedIPVersion)
			assert.Equal(t, *pip.Properties.PublicIPAllocationMethod, tc.expectedAllocationMethod)
		})
	}
}

func TestGetServiceFromPIPDNSTags(t *testing.T) {
	tests := []struct {
		desc     string
		tags     map[string]*string
		expected string
	}{
		{
			desc: "Empty string should be returned when tags are empty",
		},
		{
			desc: "Empty string should be returned when tags don't contain dns label tag",
		},
		{
			desc:     "Expected service should be returned when tags contain dns label tag",
			tags:     map[string]*string{consts.ServiceUsingDNSKey: ptr.To("test-service")},
			expected: "test-service",
		},
		{
			desc:     "Expected service should be returned when tags contain legacy dns label tag",
			tags:     map[string]*string{consts.LegacyServiceUsingDNSKey: ptr.To("test-service")},
			expected: "test-service",
		},
	}
	for i, c := range tests {
		actual := getServiceFromPIPDNSTags(c.tags)
		assert.Equal(t, actual, c.expected, "TestCase[%d]: %s", i, c.desc)
	}
}

func TestGetServiceFromPIPServiceTags(t *testing.T) {
	tests := []struct {
		desc     string
		tags     map[string]*string
		expected string
	}{
		{
			desc: "Empty string should be returned when tags are empty",
		},
		{
			desc: "Empty string should be returned when tags don't contain service tag",
		},
		{
			desc:     "Expected service should be returned when tags contain service tag",
			tags:     map[string]*string{consts.ServiceTagKey: ptr.To("test-service")},
			expected: "test-service",
		},
		{
			desc:     "Expected service should be returned when tags contain legacy service tag",
			tags:     map[string]*string{consts.LegacyServiceTagKey: ptr.To("test-service")},
			expected: "test-service",
		},
	}
	for i, c := range tests {
		actual := getServiceFromPIPServiceTags(c.tags)
		assert.Equal(t, actual, c.expected, "TestCase[%d]: %s", i, c.desc)
	}
}

func TestGetClusterFromPIPClusterTags(t *testing.T) {
	tests := []struct {
		desc     string
		tags     map[string]*string
		expected string
	}{
		{
			desc: "Empty string should be returned when tags are empty",
		},
		{
			desc: "Empty string should be returned when tags don't contain cluster name tag",
		},
		{
			desc:     "Expected service should be returned when tags contain cluster name tag",
			tags:     map[string]*string{consts.ClusterNameKey: ptr.To("test-cluster")},
			expected: "test-cluster",
		},
		{
			desc:     "Expected service should be returned when tags contain legacy cluster name tag",
			tags:     map[string]*string{consts.LegacyClusterNameKey: ptr.To("test-cluster")},
			expected: "test-cluster",
		},
	}
	for i, c := range tests {
		actual := getClusterFromPIPClusterTags(c.tags)
		assert.Equal(t, actual, c.expected, "TestCase[%d]: %s", i, c.desc)
	}
}

func TestSafeDeleteLoadBalancer(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	cloud := GetTestCloud(ctrl)

	testCases := []struct {
		desc                          string
		expectedDeleteCall            bool
		expectedDecoupleErr           error
		multiSLBConfigs               []config.MultipleStandardLoadBalancerConfiguration
		nodesWithCorrectVMSet         *utilsets.IgnoreCaseSet
		expectedMultiSLBConfigs       []config.MultipleStandardLoadBalancerConfiguration
		expectedNodesWithCorrectVMSet *utilsets.IgnoreCaseSet
		expectedErr                   error
	}{
		{
			desc:               "Standard SKU: should delete the load balancer",
			expectedDeleteCall: true,
			expectedErr:        nil,
		},
		{
			desc:                "Standard SKU: should not delete the load balancer if failed to ensure backend pool deleted",
			expectedDeleteCall:  false,
			expectedDecoupleErr: errors.New("error"),
			expectedErr:         fmt.Errorf("safeDeleteLoadBalancer: failed to EnsureBackendPoolDeleted: error"),
		},
		{
			desc:               "should cleanup active nodes when using multi-slb",
			expectedDeleteCall: true,
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "test",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveNodes: utilsets.NewString("node1", "node2"),
					},
				},
				{
					Name: "test2",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveNodes: utilsets.NewString("node3"),
					},
				},
			},
			nodesWithCorrectVMSet: utilsets.NewString("node1", "node2", "node3"),
			expectedMultiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "test",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveNodes: utilsets.NewString(),
					},
				},
				{
					Name: "test2",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveNodes: utilsets.NewString("node3"),
					},
				},
			},
			expectedNodesWithCorrectVMSet: utilsets.NewString("node3"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			mockLBClient := cloud.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
			if tc.expectedDeleteCall {
				mockLBClient.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).Return(tc.expectedErr).Times(1)
			}
			mockVMSet := NewMockVMSet(ctrl)
			mockVMSet.EXPECT().EnsureBackendPoolDeleted(
				gomock.Any(),
				gomock.Any(),
				gomock.Any(),
				gomock.Any(),
				gomock.Any(),
				gomock.Any(),
			).Return(false, tc.expectedDecoupleErr)
			cloud.VMSet = mockVMSet

			if len(tc.multiSLBConfigs) > 0 {
				cloud.MultipleStandardLoadBalancerConfigurations = tc.multiSLBConfigs
				for _, nodeName := range tc.nodesWithCorrectVMSet.UnsortedList() {
					cloud.nodesWithCorrectLoadBalancerByPrimaryVMSet.Store(nodeName, sets.Empty{})
				}
			}
			svc := fixture.NewFixture().Kubernetes().Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("svc").
				Build()
			lb := armnetwork.LoadBalancer{
				Name: ptr.To("test"),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					BackendAddressPools: []*armnetwork.BackendAddressPool{},
				},
			}
			err := cloud.safeDeleteLoadBalancer(context.TODO(), lb, "vmss", &svc)
			if tc.expectedErr != nil {
				assert.Contains(t, err.Error(), tc.expectedErr.Error())
			}
			if len(tc.multiSLBConfigs) > 0 {
				assert.Equal(t, tc.expectedMultiSLBConfigs, cloud.MultipleStandardLoadBalancerConfigurations)
				actualNodesWithCorrectLoadBalancerByPrimaryVMSet := utilsets.NewString()
				cloud.nodesWithCorrectLoadBalancerByPrimaryVMSet.Range(func(key, _ interface{}) bool {
					actualNodesWithCorrectLoadBalancerByPrimaryVMSet.Insert(key.(string))
					return true
				})
				assert.Equal(t, tc.expectedNodesWithCorrectVMSet, actualNodesWithCorrectLoadBalancerByPrimaryVMSet)
			}
		})
	}
}

func TestEqualSubResource(t *testing.T) {
	testcases := []struct {
		desc         string
		subResource1 *armnetwork.SubResource
		subResource2 *armnetwork.SubResource
		expected     bool
	}{
		{
			desc:         "both nil",
			subResource1: nil,
			subResource2: nil,
			expected:     true,
		},
		{
			desc:         "one nil",
			subResource1: &armnetwork.SubResource{},
			subResource2: nil,
			expected:     false,
		},
		{
			desc:         "equal",
			subResource1: &armnetwork.SubResource{ID: ptr.To("id")},
			subResource2: &armnetwork.SubResource{ID: ptr.To("id")},
			expected:     true,
		},
	}

	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			equal := equalSubResource(tc.subResource1, tc.subResource2)
			assert.Equal(t, tc.expected, equal)
		})
	}
}

func TestGetEligibleLoadBalancers(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	k8sFx := fixture.NewFixture().Kubernetes()

	for _, tc := range []struct {
		description string
		lbConfigs   []config.MultipleStandardLoadBalancerConfiguration
		svc         v1.Service
		namespace   *v1.Namespace
		expectedLBs []string
		expectedErr error
	}{
		{
			description: "should respect service annotation",
			svc: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test").
				WithAnnotation(consts.ServiceAnnotationLoadBalancerConfigurations, "A ,b").
				Build(),
			lbConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "a",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{},
				},
				{
					Name: "c",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{},
				},
			},
			expectedLBs: []string{"a"},
		},
		{
			description: "should report an error if a service selects a load balancer that is not defined in the configuration",
			svc: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test").
				WithAnnotation(consts.ServiceAnnotationLoadBalancerConfigurations, "b").
				Build(),
			lbConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "a",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{},
				},
				{
					Name: "c",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{},
				},
			},
			expectedErr: errors.New(`service "test" selects 1 load balancers by annotation, but none of them is defined in cloud provider configuration`),
		},
		{
			description: "should respect namespace selector",
			svc: k8sFx.Service().
				WithNamespace("ns1").
				WithName("test").
				Build(),
			lbConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "a",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						ServiceNamespaceSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k1": "v1"},
						},
					},
				},
				{
					Name: "b",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						ServiceNamespaceSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k2": "v2"},
						},
					},
				},
				{
					Name: "c",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{},
				},
			},
			namespace: &v1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "ns1",
					Labels: map[string]string{"k1": "v1"},
				},
			},
			expectedLBs: []string{"a"},
		},
		{
			description: "should respect label selector",
			svc: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test").
				WithLabels(map[string]string{"k2": "v2", "k3": "v3"}).
				Build(),
			lbConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "a",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						ServiceLabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k1": "v1"},
						},
					},
				},
				{
					Name: "b",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						ServiceLabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k2": "v2"},
						},
					},
				},
				{
					Name: "c",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{},
				},
			},
			expectedLBs: []string{"b"},
		},
		{
			description: "should put the service to the load balancers that does not have label/namespace selector if there is no other choice",
			svc: k8sFx.Service().
				WithNamespace("ns1").
				WithName("test").
				WithLabels(map[string]string{"k2": "v2", "k3": "v3"}).
				Build(),
			namespace: &v1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "ns1",
					Labels: map[string]string{"k1": "v1"},
				},
			},
			lbConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "fails to match service label",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						ServiceLabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k1": "v1"},
						},
					},
				},
				{
					Name: "fails to match service namespace",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						ServiceNamespaceSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k2": "v2"},
						},
					},
				},
				{
					Name: "empty",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{},
				},
			},
			expectedLBs: []string{"empty"},
		},
		{
			description: "should return the intersection of annotation, namespace and label selector",
			svc: k8sFx.Service().
				WithNamespace("ns1").
				WithName("test").
				WithLabels(map[string]string{"k2": "v2"}).
				WithAnnotation(consts.ServiceAnnotationLoadBalancerConfigurations, "a,b").
				Build(),
			lbConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "a",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						ServiceLabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k1": "v1"},
						},
					},
				},
				{
					Name: "b",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						ServiceLabelSelector: &metav1.LabelSelector{
							MatchExpressions: []metav1.LabelSelectorRequirement{
								{
									Key:      "k2",
									Operator: metav1.LabelSelectorOpIn,
									Values:   []string{"v1", "v2", "v3"},
								},
							},
						},
						ServiceNamespaceSelector: &metav1.LabelSelector{
							MatchExpressions: []metav1.LabelSelectorRequirement{
								{
									Key:      "k2",
									Operator: metav1.LabelSelectorOpIn,
									Values:   []string{"v1", "v2", "v3"},
								},
							},
						},
					},
				},
				{
					Name: "c",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						ServiceNamespaceSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k2": "v2"},
						},
					},
				},
			},
			namespace: &v1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "ns1",
					Labels: map[string]string{"k1": "v1", "k2": "v2"},
				},
			},
			expectedLBs: []string{"b"},
		},
		{
			description: "should return an error if there is no matching lb config",
			svc: k8sFx.Service().
				WithNamespace("ns1").
				WithName("test").
				WithAnnotation(consts.ServiceAnnotationLoadBalancerConfigurations, "a,b,c").
				Build(),
			lbConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "a",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						ServiceLabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k1": "v1"},
						},
					},
				},
				{
					Name: "b",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						ServiceNamespaceSelector: &metav1.LabelSelector{
							MatchExpressions: []metav1.LabelSelectorRequirement{
								{
									Key:      "k2",
									Operator: metav1.LabelSelectorOpIn,
									Values:   []string{"v1", "v3"},
								},
							},
						},
					},
				},
				{
					Name: "c",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						ServiceNamespaceSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k2": "v3"},
						},
					},
				},
				{
					Name: "d",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						AllowServicePlacement: ptr.To(false),
						ServiceNamespaceSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k2": "v2"},
						},
					},
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/test"),
					},
				},
			},
			namespace: &v1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "ns1",
					Labels: map[string]string{"k1": "v1", "k2": "v2"},
				},
			},
			expectedLBs: []string{},
			expectedErr: errors.New(`service "ns1/test" selects 3 load balancers (a, b, c), but 0 of them () have AllowServicePlacement set to false and the service is not using any of them, 1 of them (a) do not match the service label selector, and 2 of them (c, b) do not match the service namespace selector`),
		},
		{
			description: "should report an error if failed to convert label selector as a selector",
			svc: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test").
				Build(),
			lbConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "a",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						ServiceLabelSelector: &metav1.LabelSelector{
							MatchExpressions: []metav1.LabelSelectorRequirement{
								{
									Key:      "k2",
									Operator: metav1.LabelSelectorOpIn,
									Values:   []string{},
								},
							},
						},
					},
				},
			},
			expectedLBs: []string{},
			expectedErr: errors.New("values: Invalid value: null: for 'in', 'notin' operators, values set can't be empty"),
		},
		{
			description: "should report an error if failed to convert namespace selector as a selector",
			svc: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test").
				Build(),
			lbConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "a",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						ServiceNamespaceSelector: &metav1.LabelSelector{
							MatchExpressions: []metav1.LabelSelectorRequirement{
								{
									Key:      "k2",
									Operator: metav1.LabelSelectorOpIn,
									Values:   []string{},
								},
							},
						},
					},
				},
			},
			expectedLBs: []string{},
			expectedErr: errors.New("values: Invalid value: null: for 'in', 'notin' operators, values set can't be empty"),
		},
		{
			description: "should respect allowServicePlacement flag",
			svc: k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test").
				WithAnnotation(consts.ServiceAnnotationLoadBalancerConfigurations, "a,c").
				Build(),
			lbConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "a",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						AllowServicePlacement: ptr.To(false),
					},
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/test"),
					},
				},
				{
					Name: "b",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{},
				},
				{
					Name: "c",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{},
				},
				{
					Name: "d",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{},
				},
			},
			expectedLBs: []string{"a", "c"},
		},
	} {
		tc := tc
		t.Run(tc.description, func(t *testing.T) {
			az := GetTestCloud(ctrl)
			az.MultipleStandardLoadBalancerConfigurations = tc.lbConfigs
			if tc.namespace != nil {
				az.KubeClient = fake.NewSimpleClientset(tc.namespace)
			}

			lbs, err := az.getEligibleLoadBalancersForService(context.TODO(), &tc.svc)
			assert.Equal(t, tc.expectedLBs, lbs)
			if tc.expectedErr != nil {
				assert.Equal(t, tc.expectedErr.Error(), err.Error())
			}
		})
	}
}

func TestGetAzureLoadBalancerName(t *testing.T) {
	cases := []struct {
		description       string
		vmSet             string
		isInternal        bool
		useStandardLB     bool
		clusterName       string
		lbName            string
		multiSLBConfigs   []config.MultipleStandardLoadBalancerConfiguration
		serviceAnnotation map[string]string
		serviceLabel      map[string]string
		specLBIP          string
		existingLBs       []*armnetwork.LoadBalancer
		existingPIPs      []*armnetwork.PublicIPAddress
		notWantLb         bool
		expected          string
		expectedErr       error
	}{
		{
			description: "prefix of loadBalancerName should be az.LoadBalancerName if az.LoadBalancerName is not nil",
			vmSet:       primary,
			clusterName: "azure",
			lbName:      "azurelb",
			expected:    "azurelb",
		},
		{
			description: "default external LB should get primary vmset",
			vmSet:       primary,
			clusterName: "azure",
			expected:    "azure",
		},
		{
			description: "default internal LB should get primary vmset",
			vmSet:       primary,
			clusterName: "azure",
			isInternal:  true,
			expected:    "azure-internal",
		},
		{
			description: "non-default external LB should get its own vmset",
			vmSet:       "as",
			clusterName: "azure",
			expected:    "as",
		},
		{
			description: "non-default internal LB should get its own vmset",
			vmSet:       "as",
			clusterName: "azure",
			isInternal:  true,
			expected:    "as-internal",
		},
		{
			description:   "default standard external LB should get cluster name",
			vmSet:         primary,
			useStandardLB: true,
			clusterName:   "azure",
			expected:      "azure",
		},
		{
			description:   "default standard internal LB should get cluster name",
			vmSet:         primary,
			useStandardLB: true,
			isInternal:    true,
			clusterName:   "azure",
			expected:      "azure-internal",
		},
		{
			description:   "non-default standard external LB should get cluster-name",
			vmSet:         "as",
			useStandardLB: true,
			clusterName:   "azure",
			expected:      "azure",
		},
		{
			description:   "non-default standard internal LB should get cluster-name",
			vmSet:         "as",
			useStandardLB: true,
			isInternal:    true,
			clusterName:   "azure",
			expected:      "azure-internal",
		},
		{
			description:   "should select the most eligible load balancer when using multi-slb",
			vmSet:         primary,
			useStandardLB: true,
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "a",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						ServiceLabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k1": "v1"},
						},
					},
				},
				{
					Name: "b",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						ServiceLabelSelector: &metav1.LabelSelector{
							MatchExpressions: []metav1.LabelSelectorRequirement{
								{
									Key:      "k2",
									Operator: metav1.LabelSelectorOpIn,
									Values:   []string{"v1", "v2", "v3"},
								},
							},
						},
					},
				},
				{
					Name: "c",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						ServiceNamespaceSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k2": "v2"},
						},
					},
				},
			},
			serviceAnnotation: map[string]string{consts.ServiceAnnotationLoadBalancerConfigurations: "a,b"},
			serviceLabel:      map[string]string{"k2": "v2"},
			isInternal:        true,
			expected:          "b-internal",
		},
		{
			description:   "should report an error if failed to select eligible load balancers",
			vmSet:         primary,
			useStandardLB: true,
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "a",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						ServiceLabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k1": "v1"},
						},
					},
				},
			},
			expectedErr: errors.New(`service "default/test" selects 1 load balancers (a), but 0 of them () have AllowServicePlacement set to false and the service is not using any of them, 1 of them (a) do not match the service label selector, and 0 of them () do not match the service namespace selector`),
		},
		{
			description:   "multi-slb external: IP annotation returns lb2 where IP resides",
			vmSet:         primary,
			useStandardLB: true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{Name: "lb2"},
			},
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationLoadBalancerIPDualStack[false]: "1.2.3.4",
			},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip1"),
					ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip1"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress: ptr.To("1.2.3.4"),
						IPConfiguration: &armnetwork.IPConfiguration{
							ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb2/frontendIPConfigurations/aprimary-svc-uid"),
						},
					},
				},
			},
			expected: "lb2",
		},
		{
			description:   "multi-slb external: PIP name annotation returns lb2 where IP resides",
			vmSet:         primary,
			useStandardLB: true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{Name: "lb2"},
			},
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationPIPNameDualStack[false]: "pip1",
			},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip1"),
					ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip1"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress: ptr.To("1.2.3.4"),
						IPConfiguration: &armnetwork.IPConfiguration{
							ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb2/frontendIPConfigurations/aprimary-svc-uid"),
						},
					},
				},
			},
			expected: "lb2",
		},
		{
			description:   "multi-slb external: spec.loadBalancerIP returns lb2 where IP resides",
			vmSet:         primary,
			useStandardLB: true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{Name: "lb2"},
			},
			specLBIP: "1.2.3.4",
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip1"),
					ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip1"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress: ptr.To("1.2.3.4"),
						IPConfiguration: &armnetwork.IPConfiguration{
							ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb2/frontendIPConfigurations/aprimary-svc-uid"),
						},
					},
				},
			},
			expected: "lb2",
		},
		{
			description:   "multi-slb external: LB annotation lb2 returns lb2",
			vmSet:         primary,
			useStandardLB: true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{Name: "lb2"},
			},
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationLoadBalancerConfigurations: "lb2",
			},
			expected: "lb2",
		},
		{
			description:   "multi-slb external: new IP not on LB returns error",
			vmSet:         primary,
			useStandardLB: true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{Name: "lb2"},
			},
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationLoadBalancerIPDualStack[false]: "5.6.7.8",
			},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aprimary-svc-uid"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PublicIPAddress: &armnetwork.PublicIPAddress{
										ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip1"),
									},
								},
							},
						},
					},
				},
			},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip1"),
					ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip1"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress: ptr.To("1.2.3.4"),
					},
				},
			},
			expectedErr: fmt.Errorf(`look up load balancer by public IP for service "test": find public IP by address "5.6.7.8": findMatchedPIPByLoadBalancerIP: cannot find public IP with IP address 5.6.7.8 in resource group rg: getExpectedPIPFromListByIPAddress: cannot find public IP with IP address 5.6.7.8`),
		},
		{
			description:   "multi-slb external: non-public LoadBalancer IP returns validation error",
			vmSet:         primary,
			useStandardLB: true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{Name: "lb2"},
			},
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationLoadBalancerIPDualStack[false]: "10.0.0.5",
			},
			expectedErr: fmt.Errorf(`look up load balancer by public IP for service "test": find public IP by address "10.0.0.5": external Service "default/test" cannot use non-public LoadBalancer IP "10.0.0.5"; use an internal LoadBalancer annotation or a valid Azure Public IP address`),
		},
		{
			description:   "multi-slb external: PIP name not found returns error",
			vmSet:         primary,
			useStandardLB: true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{Name: "lb2"},
			},
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationPIPNameDualStack[false]: "nonexistent",
			},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip1"),
					ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip1"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress: ptr.To("1.2.3.4"),
					},
				},
			},
			expectedErr: fmt.Errorf(`look up load balancer by public IP for service "test": find public IP by name "nonexistent": findMatchedPIPByName: failed to find PIP nonexistent in resource group rg`),
		},
		{
			description:   "multi-slb external: IP annotation and LB annotation conflicts",
			vmSet:         primary,
			useStandardLB: true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{Name: "lb2"},
			},
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationLoadBalancerIPDualStack[false]: "1.2.3.4",
				consts.ServiceAnnotationLoadBalancerConfigurations:     "lb1",
			},
			expectedErr: errors.New(
				`service "test" has conflicting load balancer configuration: ` +
					`both a load balancer name (service.beta.kubernetes.io/azure-load-balancer-configurations) and an IP address are specified. ` +
					`When an IP address is specified (via spec.loadBalancerIP, azure-load-balancer-ipv4/ipv6, or azure-pip-name), ` +
					`the service must use the load balancer where that IP resides. ` +
					`To fix, either (1) remove the service.beta.kubernetes.io/azure-load-balancer-configurations annotation to stay on the load balancer where the IP resides, ` +
					`or (2) remove the IP annotation to move to the specified load balancer (external services only)`,
			),
		},
		{
			description:   "multi-slb external: PIP name annotation and LB annotation conflicts",
			vmSet:         primary,
			useStandardLB: true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{Name: "lb2"},
			},
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationPIPNameDualStack[false]:    "pip1",
				consts.ServiceAnnotationLoadBalancerConfigurations: "lb1",
			},
			expectedErr: errors.New(
				`service "test" has conflicting load balancer configuration: ` +
					`both a load balancer name (service.beta.kubernetes.io/azure-load-balancer-configurations) and an IP address are specified. ` +
					`When an IP address is specified (via spec.loadBalancerIP, azure-load-balancer-ipv4/ipv6, or azure-pip-name), ` +
					`the service must use the load balancer where that IP resides. ` +
					`To fix, either (1) remove the service.beta.kubernetes.io/azure-load-balancer-configurations annotation to stay on the load balancer where the IP resides, ` +
					`or (2) remove the IP annotation to move to the specified load balancer (external services only)`,
			),
		},
		{
			description:   "multi-slb external: spec.loadBalancerIP and LB annotation conflicts",
			vmSet:         primary,
			useStandardLB: true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{Name: "lb2"},
			},
			specLBIP: "1.2.3.4",
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationLoadBalancerConfigurations: "lb1",
			},
			expectedErr: errors.New(
				`service "test" has conflicting load balancer configuration: ` +
					`both a load balancer name (service.beta.kubernetes.io/azure-load-balancer-configurations) and an IP address are specified. ` +
					`When an IP address is specified (via spec.loadBalancerIP, azure-load-balancer-ipv4/ipv6, or azure-pip-name), ` +
					`the service must use the load balancer where that IP resides. ` +
					`To fix, either (1) remove the service.beta.kubernetes.io/azure-load-balancer-configurations annotation to stay on the load balancer where the IP resides, ` +
					`or (2) remove the IP annotation to move to the specified load balancer (external services only)`,
			),
		},
		{
			description:   "multi-slb external: IP resides on LB excluded by label selector should error",
			vmSet:         primary,
			useStandardLB: true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						ServiceLabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"app": "web"},
						},
					},
				},
				{Name: "lb2"},
			},
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationLoadBalancerIPDualStack[false]: "1.2.3.4",
			},
			serviceLabel: map[string]string{"app": "api"},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip1"),
					ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip1"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress: ptr.To("1.2.3.4"),
						IPConfiguration: &armnetwork.IPConfiguration{
							ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/fip1"),
						},
					},
				},
			},
			expectedErr: errors.New(
				`service "test" specifies an IP that resides on load balancer "lb1", ` +
					`which is not in the eligible set [lb2]; ` +
					`check or adjust the load balancer eligibility configuration ` +
					`(ServiceLabelSelector, ServiceNamespaceSelector, or AllowServicePlacement)`,
			),
		},
		{
			description:   "multi-slb external: existing service on lb1 shares IP with service on lb2",
			vmSet:         primary,
			useStandardLB: true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/test"),
					},
				},
				{Name: "lb2"},
			},
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationLoadBalancerIPDualStack[false]: "1.2.3.4",
			},
			existingPIPs: []*armnetwork.PublicIPAddress{
				{
					Name: ptr.To("pip1"),
					ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/pip1"),
					Properties: &armnetwork.PublicIPAddressPropertiesFormat{
						IPAddress: ptr.To("1.2.3.4"),
						IPConfiguration: &armnetwork.IPConfiguration{
							ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb2/frontendIPConfigurations/fip1"),
						},
					},
				},
			},
			expected: "lb2",
		},
		{
			description:   "multi-slb external: primary FIP on external LB determines placement when service does not specify IP",
			vmSet:         primary,
			useStandardLB: true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{Name: "lb2"},
			},
			existingLBs: []*armnetwork.LoadBalancer{
				{Name: ptr.To("lb1")},
				{
					Name: ptr.To("lb2"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{Name: ptr.To("atest")},
						},
					},
				},
			},
			expected: "lb2",
		},
		{
			description:   "multi-slb external: primary FIP on internal LB is ignored when service does not specify IP",
			vmSet:         primary,
			useStandardLB: true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/test"),
					},
				},
				{Name: "lb2"},
			},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{Name: ptr.To("atest")},
						},
					},
				},
			},
			expected: "lb1",
		},
		{
			description:   "multi-slb external: prefer lb1 with existing primary FIP over ActiveServices on lb2 when both eligible",
			vmSet:         primary,
			useStandardLB: true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{
					Name: "lb2",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/test"),
					},
				},
			},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{Name: ptr.To("atest")},
						},
					},
				},
				{Name: ptr.To("lb2")},
			},
			expected: "lb1",
		},
		{
			description:   "multi-slb external: primary FIP on ineligible LB is ignored",
			vmSet:         primary,
			useStandardLB: true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{
					Name: "lb2",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						AllowServicePlacement: ptr.To(false),
					},
				},
			},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{},
					},
				},
				{
					Name: ptr.To("lb2"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{Name: ptr.To("atest")},
						},
					},
				},
			},
			expected: "lb1",
		},
		{
			description:   "multi-slb internal: IP annotation returns lb2-internal where IP resides",
			vmSet:         primary,
			useStandardLB: true,
			isInternal:    true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{Name: "lb2"},
			},
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationLoadBalancerInternal:           "true",
				consts.ServiceAnnotationLoadBalancerIPDualStack[false]: "10.0.0.5",
			},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb2-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aprimary-svc-uid"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.5"),
								},
							},
						},
					},
				},
			},
			expected: "lb2-internal",
		},
		{
			description:   "multi-slb internal: spec.loadBalancerIP returns lb2-internal where IP resides",
			vmSet:         primary,
			useStandardLB: true,
			isInternal:    true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{Name: "lb2"},
			},
			specLBIP: "10.0.0.5",
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationLoadBalancerInternal: "true",
			},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb2-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aprimary-svc-uid"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.5"),
								},
							},
						},
					},
				},
			},
			expected: "lb2-internal",
		},
		{
			description:   "multi-slb internal: LB annotation lb2 returns lb2-internal",
			vmSet:         primary,
			useStandardLB: true,
			isInternal:    true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{Name: "lb2"},
			},
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationLoadBalancerInternal:       "true",
				consts.ServiceAnnotationLoadBalancerConfigurations: "lb2",
			},
			expected: "lb2-internal",
		},
		{
			description:   "multi-slb internal: new IP not on LB returns fewest rules lb2-internal",
			vmSet:         primary,
			useStandardLB: true,
			isInternal:    true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{Name: "lb2"},
			},
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationLoadBalancerInternal:           "true",
				consts.ServiceAnnotationLoadBalancerIPDualStack[false]: "10.0.0.99",
			},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("aprimary-svc-uid"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.5"),
								},
							},
						},
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{{}},
					},
				},
			},
			expected: "lb2-internal",
		},
		{
			description:   "multi-slb internal: IP annotation and LB annotation conflicts",
			vmSet:         primary,
			useStandardLB: true,
			isInternal:    true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{Name: "lb2"},
			},
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationLoadBalancerInternal:           "true",
				consts.ServiceAnnotationLoadBalancerIPDualStack[false]: "10.0.0.5",
				consts.ServiceAnnotationLoadBalancerConfigurations:     "lb1",
			},
			expectedErr: errors.New(
				`service "test" has conflicting load balancer configuration: ` +
					`both a load balancer name (service.beta.kubernetes.io/azure-load-balancer-configurations) and an IP address are specified. ` +
					`When an IP address is specified (via spec.loadBalancerIP, azure-load-balancer-ipv4/ipv6, or azure-pip-name), ` +
					`the service must use the load balancer where that IP resides. ` +
					`To fix, either (1) remove the service.beta.kubernetes.io/azure-load-balancer-configurations annotation to stay on the load balancer where the IP resides, ` +
					`or (2) remove the IP annotation to move to the specified load balancer (external services only)`,
			),
		},
		{
			description:   "multi-slb internal: spec.loadBalancerIP and LB annotation conflicts",
			vmSet:         primary,
			useStandardLB: true,
			isInternal:    true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{Name: "lb2"},
			},
			specLBIP: "10.0.0.5",
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationLoadBalancerInternal:       "true",
				consts.ServiceAnnotationLoadBalancerConfigurations: "lb1",
			},
			expectedErr: errors.New(
				`service "test" has conflicting load balancer configuration: ` +
					`both a load balancer name (service.beta.kubernetes.io/azure-load-balancer-configurations) and an IP address are specified. ` +
					`When an IP address is specified (via spec.loadBalancerIP, azure-load-balancer-ipv4/ipv6, or azure-pip-name), ` +
					`the service must use the load balancer where that IP resides. ` +
					`To fix, either (1) remove the service.beta.kubernetes.io/azure-load-balancer-configurations annotation to stay on the load balancer where the IP resides, ` +
					`or (2) remove the IP annotation to move to the specified load balancer (external services only)`,
			),
		},
		{
			description:   "multi-slb internal: IP resides on LB excluded by label selector should error",
			vmSet:         primary,
			useStandardLB: true,
			isInternal:    true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						ServiceLabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"app": "web"},
						},
					},
				},
				{Name: "lb2"},
			},
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationLoadBalancerInternal:           "true",
				consts.ServiceAnnotationLoadBalancerIPDualStack[false]: "10.0.0.5",
			},
			serviceLabel: map[string]string{"app": "api"},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("fip1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.5"),
								},
							},
						},
					},
				},
			},
			expectedErr: errors.New(
				`service "test" specifies an IP that resides on load balancer "lb1", ` +
					`which is not in the eligible set [lb2]; ` +
					`check or adjust the load balancer eligibility configuration ` +
					`(ServiceLabelSelector, ServiceNamespaceSelector, or AllowServicePlacement)`,
			),
		},
		{
			description:   "multi-slb internal: existing service on lb1-internal shares IP with service on lb2-internal",
			vmSet:         primary,
			useStandardLB: true,
			isInternal:    true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/test"),
					},
				},
				{Name: "lb2"},
			},
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationLoadBalancerInternal:           "true",
				consts.ServiceAnnotationLoadBalancerIPDualStack[false]: "10.0.0.5",
			},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb2-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{
								Name: ptr.To("fip1"),
								Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
									PrivateIPAddress: ptr.To("10.0.0.5"),
								},
							},
						},
					},
				},
			},
			expected: "lb2-internal",
		},
		{
			description:   "multi-slb internal: primary FIP on internal LB determines placement when service does not specify IP",
			vmSet:         primary,
			useStandardLB: true,
			isInternal:    true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{Name: "lb2"},
			},
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationLoadBalancerInternal: "true",
			},
			existingLBs: []*armnetwork.LoadBalancer{
				{Name: ptr.To("lb1-internal")},
				{
					Name: ptr.To("lb2-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{Name: ptr.To("atest")},
						},
					},
				},
			},
			expected: "lb2-internal",
		},
		{
			description:   "multi-slb internal: primary FIP on external LB is ignored when service does not specify IP",
			vmSet:         primary,
			useStandardLB: true,
			isInternal:    true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/test"),
					},
				},
				{Name: "lb2"},
			},
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationLoadBalancerInternal: "true",
			},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{Name: ptr.To("atest")},
						},
					},
				},
			},
			expected: "lb1-internal",
		},
		{
			description:   "multi-slb internal: prefer lb1-internal with existing primary FIP over ActiveServices on lb2 when both eligible",
			vmSet:         primary,
			useStandardLB: true,
			isInternal:    true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{
					Name: "lb2",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/test"),
					},
				},
			},
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationLoadBalancerInternal: "true",
			},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{Name: ptr.To("atest")},
						},
					},
				},
				{Name: ptr.To("lb2-internal")},
			},
			expected: "lb1-internal",
		},
		{
			description:   "multi-slb internal: primary FIP on ineligible LB is ignored",
			vmSet:         primary,
			useStandardLB: true,
			isInternal:    true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{
					Name: "lb2",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						AllowServicePlacement: ptr.To(false),
					},
				},
			},
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationLoadBalancerInternal: "true",
			},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{},
					},
				},
				{
					Name: ptr.To("lb2-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{Name: ptr.To("atest")},
						},
					},
				},
			},
			expected: "lb1-internal",
		},
		{
			// Service is originally internal on lb2.
			// Flipped service removes the internal annotation.
			// IP annotation has the internal LB's private IP.
			description:   "multi-slb internal: flip cleanup uses current LB",
			vmSet:         primary,
			useStandardLB: true,
			clusterName:   "azure",
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{
					Name: "lb2",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/test"),
					},
				},
			},
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationLoadBalancerIPDualStack[false]: "10.0.0.5",
			},
			notWantLb: true,
			expected:  "lb2",
		},
		{
			// Service is originally external on lb2.
			// Flipped service adds the internal annotation.
			// IP annotation has the external LB's public IP.
			description:   "multi-slb external: flip cleanup uses current LB",
			vmSet:         primary,
			useStandardLB: true,
			clusterName:   "azure",
			isInternal:    true,
			multiSLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{Name: "lb1"},
				{
					Name: "lb2",
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveServices: utilsets.NewString("default/test"),
					},
				},
			},
			serviceAnnotation: map[string]string{
				consts.ServiceAnnotationLoadBalancerIPDualStack[false]: "40.1.2.3",
			},
			notWantLb: true,
			expected:  "lb2-internal",
		},
	}

	for _, c := range cases {
		t.Run(c.description, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			az := GetTestCloud(ctrl)
			az.PrimaryAvailabilitySetName = primary

			if c.useStandardLB {
				az.LoadBalancerSKU = consts.LoadBalancerSKUStandard
			} else {
				az.LoadBalancerSKU = consts.LoadBalancerSKUBasic
			}

			if len(c.multiSLBConfigs) > 0 {
				az.MultipleStandardLoadBalancerConfigurations = c.multiSLBConfigs
			}

			// Mock PIP client for external LB cases.
			if len(c.existingPIPs) > 0 {
				mockPIPsClient := az.NetworkClientFactory.GetPublicIPAddressClient().(*mock_publicipaddressclient.MockInterface)
				mockPIPsClient.EXPECT().List(gomock.Any(), "rg").Return(c.existingPIPs, nil).MaxTimes(2)
			}

			az.LoadBalancerName = c.lbName
			svc := fixture.NewFixture().Kubernetes().Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test").
				WithUID("test").
				WithIPFamilies(v1.IPv4Protocol).
				WithAnnotations(c.serviceAnnotation).
				WithLabels(c.serviceLabel).
				WithSpecLoadBalancerIP(c.specLBIP).
				Build()
			existingLBs := c.existingLBs
			if existingLBs == nil {
				existingLBs = []*armnetwork.LoadBalancer{}
			}
			loadbalancerName, err := az.getAzureLoadBalancerName(context.TODO(), &svc, existingLBs, c.clusterName, c.vmSet, c.isInternal, !c.notWantLb)
			assert.Equal(t, c.expected, loadbalancerName)
			if c.expectedErr != nil {
				assert.EqualError(t, err, c.expectedErr.Error())
			}
		})
	}
}

func TestGetMostEligibleLBName(t *testing.T) {
	for _, tc := range []struct {
		description    string
		currentLBName  string
		eligibleLBs    []string
		existingLBs    []*armnetwork.LoadBalancer
		isInternal     bool
		expectedLBName string
	}{
		{
			description:    "should return current LB name if it is eligible",
			currentLBName:  "lb1",
			eligibleLBs:    []string{"lb1", "lb2"},
			expectedLBName: "lb1",
		},
		{
			description:   "should return eligible LBs with fewest rules",
			currentLBName: "lb1",
			eligibleLBs:   []string{"lb2", "lb3"},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb2"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{},
							{},
							{},
						},
					},
				},
				{
					Name: ptr.To("lb3"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{},
							{},
						},
					},
				},
				{
					Name: ptr.To("lb4"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{},
						},
					},
				},
			},
			expectedLBName: "lb3",
		},
		{
			description:    "should return the first eligible LB if there is no existing eligible LBs",
			eligibleLBs:    []string{"lb1", "lb2"},
			expectedLBName: "lb1",
		},
		{
			description: "should return the first eligible LB that does not exist",
			eligibleLBs: []string{"lb1", "lb2", "lb3"},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb3"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{},
						},
					},
				},
			},
			expectedLBName: "lb1",
		},
		{
			description: "should respect internal load balancers",
			eligibleLBs: []string{"lb1", "lb2", "lb3"},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{},
						},
					},
				},
				{
					Name: ptr.To("lb2-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{},
					},
				},
				{
					Name: ptr.To("lb3-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{},
					},
				},
			},
			expectedLBName: "lb2",
			isInternal:     true,
		},
		{
			description: "should return the first eligible LB if it exists with no rules",
			eligibleLBs: []string{"lb1", "lb2"},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{},
					},
				},
			},
			expectedLBName: "lb1",
		},
		{
			description: "should return the first eligible LB if it exists with nil properties",
			eligibleLBs: []string{"lb1", "lb2"},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
				},
			},
			expectedLBName: "lb1",
		},
		{
			description: "should return the first eligible LB for internal service when only external LBs exist with no rules",
			eligibleLBs: []string{"lb1", "lb2"},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{},
					},
				},
			},
			isInternal:     true,
			expectedLBName: "lb1",
		},
		{
			description: "should skip existing LB with rules and return the one with no rules",
			eligibleLBs: []string{"lb1", "lb2", "lb3"},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{},
							{},
							{},
						},
					},
				},
				{
					Name: ptr.To("lb2"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{},
					},
				},
			},
			expectedLBName: "lb2",
		},
		{
			description: "should prefer existing LB with no rules over non-existent one",
			eligibleLBs: []string{"lb1", "lb2", "lb3"},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb3"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{},
					},
				},
			},
			expectedLBName: "lb3",
		},
	} {
		t.Run(tc.description, func(t *testing.T) {
			lbName := getMostEligibleLBForService(tc.currentLBName, tc.eligibleLBs, tc.existingLBs, tc.isInternal)
			assert.Equal(t, tc.expectedLBName, lbName)
		})
	}
}

func TestReconcileMultipleStandardLoadBalancerConfigurations(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	for _, tc := range []struct {
		description            string
		useMultipleLB          bool
		noPrimaryConfig        bool
		nodes                  []*v1.Node
		expectedActiveServices map[string]*utilsets.IgnoreCaseSet
		expectedActiveNodes    map[string]*utilsets.IgnoreCaseSet
		expectedErr            error
	}{
		{
			description:   "should set active services correctly",
			useMultipleLB: true,
			expectedActiveServices: map[string]*utilsets.IgnoreCaseSet{
				"kubernetes": utilsets.NewString("default/lbsvconkubernetes"),
				"lb1":        utilsets.NewString("ns1/lbsvconlb1"),
			},
		},
		{
			// The delete path passes no node list, which must not read as the cluster having no nodes.
			description:   "should record the services and the nodes when there is no node list",
			useMultipleLB: true,
			expectedActiveServices: map[string]*utilsets.IgnoreCaseSet{
				"kubernetes": utilsets.NewString("default/lbsvconkubernetes"),
				"lb1":        utilsets.NewString("ns1/lbsvconlb1"),
			},
			expectedActiveNodes: map[string]*utilsets.IgnoreCaseSet{
				"kubernetes": utilsets.NewString("node1"),
				"lb1":        utilsets.NewString("node2"),
			},
		},
		{
			description: "should do nothing when using single standard LB",
		},
		{
			description:     "should report an error if there is no primary LB config",
			useMultipleLB:   true,
			noPrimaryConfig: true,
			expectedErr:     errors.New(`multiple standard load balancers are enabled but no configuration named "kubernetes" is found`),
		},
	} {
		az := GetTestCloud(ctrl)
		az.LoadBalancerSKU = consts.LoadBalancerSKUStandard
		az.nodePrivateIPToNodeNameMap = map[string]string{"10.0.0.1": "node1", "10.0.0.2": "node2"}

		t.Run(tc.description, func(t *testing.T) {
			existingSvcs := []v1.Service{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "newLBSvc",
						Namespace: "default",
					},
					Spec: v1.ServiceSpec{
						Type: v1.ServiceTypeLoadBalancer,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "LBSvcOnKubernetes",
						Namespace: "default",
						UID:       types.UID("lbSvcOnKubernetesUID"),
					},
					Spec: v1.ServiceSpec{
						Type: v1.ServiceTypeLoadBalancer,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "LBSvcOnLB1",
						Namespace: "ns1",
						UID:       types.UID("lbSvcOnLB1UID"),
					},
					Spec: v1.ServiceSpec{
						Type: v1.ServiceTypeLoadBalancer,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "nonLBSvc",
						UID:  types.UID("nonLBSvcUID"),
					},
				},
			}
			az.KubeClient = fake.NewSimpleClientset(&existingSvcs[0], &existingSvcs[1], &existingSvcs[2], &existingSvcs[3])

			lbSvcOnKubernetesRuleName := az.getLoadBalancerRuleName(&existingSvcs[1], v1.ProtocolTCP, 80, false)
			lbSvcOnLB1RuleName := az.getLoadBalancerRuleName(&existingSvcs[2], v1.ProtocolTCP, 80, false)
			backendPool := func(ip string) []*armnetwork.BackendAddressPool {
				return []*armnetwork.BackendAddressPool{{
					Name: ptr.To("kubernetes"),
					Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
						LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{{
							Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{IPAddress: ptr.To(ip)},
						}},
					},
				}}
			}
			existingLBs := []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("kubernetes-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{Name: &lbSvcOnKubernetesRuleName},
						},
						BackendAddressPools: backendPool("10.0.0.1"),
					},
				},
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{
							{Name: &lbSvcOnLB1RuleName},
						},
						BackendAddressPools: backendPool("10.0.0.2"),
					},
				},
				{
					Name: ptr.To("lb2"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						LoadBalancingRules: []*armnetwork.LoadBalancingRule{},
					},
				},
			}

			if tc.useMultipleLB {
				az.LoadBalancerBackendPool = newBackendPoolTypeNodeIP(az)
				az.MultipleStandardLoadBalancerConfigurations = []config.MultipleStandardLoadBalancerConfiguration{
					{Name: "lb1"},
					{Name: "lb2"},
				}
				if !tc.noPrimaryConfig {
					az.MultipleStandardLoadBalancerConfigurations = append(az.MultipleStandardLoadBalancerConfigurations, config.MultipleStandardLoadBalancerConfiguration{Name: "kubernetes"})
				}
			}

			svc := fixture.NewFixture().Kubernetes().Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test").
				WithUID("test").
				Build()
			err := az.reconcileMultipleStandardLoadBalancerConfigurations(context.TODO(), existingLBs, &svc, "kubernetes", existingLBs, tc.nodes)
			assert.Equal(t, err, tc.expectedErr)

			activeServices := make(map[string]*utilsets.IgnoreCaseSet)
			activeNodes := make(map[string]*utilsets.IgnoreCaseSet)
			for _, multiSLBConfig := range az.MultipleStandardLoadBalancerConfigurations {
				activeServices[multiSLBConfig.Name] = multiSLBConfig.ActiveServices
				activeNodes[multiSLBConfig.Name] = multiSLBConfig.ActiveNodes
			}
			for lbConfigName, svcNames := range tc.expectedActiveServices {
				assert.Equal(t, svcNames, activeServices[lbConfigName])
			}
			for lbConfigName, nodeNames := range tc.expectedActiveNodes {
				assert.Equal(t, nodeNames.UnsortedList(), activeNodes[lbConfigName].UnsortedList(), "active nodes on %s", lbConfigName)
			}
		})
	}
}

func TestGetFrontendIPConfigName(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	az := GetTestCloud(ctrl)
	az.PrimaryAvailabilitySetName = primary

	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				consts.ServiceAnnotationLoadBalancerInternalSubnet: "subnet",
				consts.ServiceAnnotationLoadBalancerInternal:       "true",
			},
			UID: "257b9655-5137-4ad2-b091-ef3f07043ad3",
		},
	}

	cases := []struct {
		description   string
		subnetName    string
		isInternal    bool
		useStandardLB bool
		expected      string
	}{
		{
			description:   "internal lb should have subnet name on the frontend ip configuration name",
			subnetName:    "shortsubnet",
			isInternal:    true,
			useStandardLB: true,
			expected:      "a257b965551374ad2b091ef3f07043ad-shortsubnet",
		},
		{
			description:   "internal lb should have subnet name on the frontend ip configuration name but truncated to 80 characters, also not end with char like '-'",
			subnetName:    "a--------------------------------------------------z",
			isInternal:    true,
			useStandardLB: true,
			expected:      "a257b965551374ad2b091ef3f07043ad-a----------------------------------------_",
		},
		{
			description:   "internal standard lb should have subnet name on the frontend ip configuration name but truncated to 80 characters",
			subnetName:    "averylonnnngggnnnnnnnnnnnnnnnnnnnnnngggggggggggggggggggggggggggggggggggggsubet",
			isInternal:    true,
			useStandardLB: true,
			expected:      "a257b965551374ad2b091ef3f07043ad-averylonnnngggnnnnnnnnnnnnnnnnnnnnnngggggg",
		},
		{
			description:   "internal basic lb should have subnet name on the frontend ip configuration name but truncated to 80 characters",
			subnetName:    "averylonnnngggnnnnnnnnnnnnnnnnnnnnnngggggggggggggggggggggggggggggggggggggsubet",
			isInternal:    true,
			useStandardLB: false,
			expected:      "a257b965551374ad2b091ef3f07043ad-averylonnnngggnnnnnnnnnnnnnnnnnnnnnngggggg",
		},
		{
			description:   "external standard lb should not have subnet name on the frontend ip configuration name",
			subnetName:    "shortsubnet",
			isInternal:    false,
			useStandardLB: true,
			expected:      "a257b965551374ad2b091ef3f07043ad",
		},
		{
			description:   "external basic lb should not have subnet name on the frontend ip configuration name",
			subnetName:    "shortsubnet",
			isInternal:    false,
			useStandardLB: false,
			expected:      "a257b965551374ad2b091ef3f07043ad",
		},
	}

	for _, c := range cases {
		t.Run(c.description, func(t *testing.T) {
			if c.useStandardLB {
				az.LoadBalancerSKU = consts.LoadBalancerSKUStandard
			} else {
				az.LoadBalancerSKU = consts.LoadBalancerSKUBasic
			}
			svc.Annotations[consts.ServiceAnnotationLoadBalancerInternalSubnet] = c.subnetName
			svc.Annotations[consts.ServiceAnnotationLoadBalancerInternal] = strconv.FormatBool(c.isInternal)

			ipconfigName := az.getDefaultFrontendIPConfigName(svc)
			assert.Equal(t, c.expected, ipconfigName)
		})
	}
}

func TestGetFrontendIPConfigNames(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	az := GetTestCloud(ctrl)
	az.PrimaryAvailabilitySetName = primary

	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				consts.ServiceAnnotationLoadBalancerInternalSubnet: "subnet",
				consts.ServiceAnnotationLoadBalancerInternal:       "true",
			},
			UID: "257b9655-5137-4ad2-b091-ef3f07043ad3",
		},
		Spec: v1.ServiceSpec{
			IPFamilies: []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
		},
	}

	cases := []struct {
		description   string
		subnetName    string
		isInternal    bool
		useStandardLB bool
		expectedV4    string
		expectedV6    string
	}{
		{
			description:   "internal lb should have subnet name on the frontend ip configuration name",
			subnetName:    "shortsubnet",
			isInternal:    true,
			useStandardLB: true,
			expectedV4:    "a257b965551374ad2b091ef3f07043ad-shortsubnet",
			expectedV6:    "a257b965551374ad2b091ef3f07043ad-shortsubnet-IPv6",
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.description, func(t *testing.T) {
			if c.useStandardLB {
				az.LoadBalancerSKU = consts.LoadBalancerSKUStandard
			} else {
				az.LoadBalancerSKU = consts.LoadBalancerSKUBasic
			}
			svc.Annotations[consts.ServiceAnnotationLoadBalancerInternalSubnet] = c.subnetName
			svc.Annotations[consts.ServiceAnnotationLoadBalancerInternal] = strconv.FormatBool(c.isInternal)

			ipconfigNames := az.getFrontendIPConfigNames(svc)
			assert.Equal(t, c.expectedV4, ipconfigNames[false])
			assert.Equal(t, c.expectedV6, ipconfigNames[true])
		})
	}
}

func TestServiceOwnsFrontendIP(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	fx := fixture.NewFixture()
	azureFx := fx.Azure()
	k8sFx := fx.Kubernetes()

	testCases := []struct {
		desc                 string
		existingPIPs         []*armnetwork.PublicIPAddress
		fip                  *armnetwork.FrontendIPConfiguration
		service              v1.Service
		isOwned              bool
		isPrimary            bool
		expectedFIPIPVersion armnetwork.IPVersion
		listError            error
	}{
		{
			desc:    "serviceOwnsFrontendIP should return false for a nil frontend",
			fip:     nil,
			service: k8sFx.Service().Build(),
		},
		{
			desc:      "serviceOwnsFrontendIP should detect the primary service",
			fip:       azureFx.FrontendIPConfig("auid").Build(),
			service:   k8sFx.Service().WithUID("uid").Build(),
			isOwned:   true,
			isPrimary: true,
		},
		{
			desc:    "serviceOwnsFrontendIP should return false if the secondary external service doesn't set it's loadBalancer IP",
			fip:     azureFx.FrontendIPConfig("auid").Build(),
			service: k8sFx.Service().WithUID("secondary").Build(),
		},
		{
			desc: "serviceOwnsFrontendIP should report a not found error if there is no public IP " +
				"found according to the external service's loadBalancer IP but do not return the error",
			existingPIPs: []*armnetwork.PublicIPAddress{
				ptr.To(azureFx.PublicIPAddress("pip").WithID("pip").WithAddress("4.3.2.1").Build()),
			},
			fip:     azureFx.FrontendIPConfig("auid").WithPublicIPID("pip").Build(),
			service: k8sFx.Service().WithUID("secondary").WithLoadBalancerIP(v1.IPv4Protocol, "1.2.3.4").Build(),
		},
		{
			desc: "serviceOwnsFrontendIP should return correct FIP IP version",
			existingPIPs: []*armnetwork.PublicIPAddress{
				ptr.To(azureFx.PublicIPAddress("pip").WithID("pip").WithAddress("4.3.2.1").WithIPVersion(armnetwork.IPVersionIPv4).Build()),
			},
			fip:                  azureFx.FrontendIPConfig("auid").WithPublicIPID("pip").Build(),
			service:              k8sFx.Service().WithUID("secondary").WithLoadBalancerIP(v1.IPv4Protocol, "4.3.2.1").Build(),
			expectedFIPIPVersion: armnetwork.IPVersionIPv4,
			isOwned:              true,
		},
		{
			desc: "serviceOwnsFrontendIP should return false if there is a mismatch between the PIP's ID and " +
				"the counterpart on the frontend IP config",
			existingPIPs: []*armnetwork.PublicIPAddress{
				ptr.To(azureFx.PublicIPAddress("pip").WithID("pip").WithAddress("4.3.2.1").Build()),
			},
			fip:     azureFx.FrontendIPConfig("auid").WithPublicIPID("pip1").Build(),
			service: k8sFx.Service().WithUID("secondary").WithLoadBalancerIP(v1.IPv4Protocol, "4.3.2.1").Build(),
		},
		{
			desc: "serviceOwnsFrontendIP should return false if there is no public IP address in the frontend IP config",
			existingPIPs: []*armnetwork.PublicIPAddress{
				ptr.To(azureFx.PublicIPAddress("pip").WithID("pip").WithAddress("4.3.2.1").Build()),
			},
			fip:     azureFx.FrontendIPConfig("auid").WithPublicIPPrefixID("pip1").Build(),
			service: k8sFx.Service().WithUID("secondary").WithLoadBalancerIP(v1.IPv4Protocol, "4.3.2.1").Build(),
		},
		{
			desc:    "serviceOwnsFrontendIP should not list public IPs for non-public LoadBalancer IP during flipped cleanup",
			fip:     azureFx.FrontendIPConfig("auid").WithPublicIPID("pip").Build(),
			service: k8sFx.Service().WithUID("secondary").WithLoadBalancerIP(v1.IPv4Protocol, "10.0.0.5").Build(),
		},
		{
			desc: "serviceOwnsFrontendIP should detect the secondary external service",
			existingPIPs: []*armnetwork.PublicIPAddress{
				ptr.To(azureFx.PublicIPAddress("pip").WithID("pip").WithAddress("4.3.2.1").Build()),
			},
			fip: azureFx.FrontendIPConfig("auid").WithPublicIPID("pip").Build(),
			service: k8sFx.Service().WithUID("secondary").
				WithLoadBalancerIP(v1.IPv4Protocol, "4.3.2.1").
				WithLoadBalancerIP(v1.IPv6Protocol, "fd00::eef0").
				Build(),
			isOwned: true,
		},
		{
			desc: "serviceOwnsFrontendIP should detect the secondary external service dual-stack",
			existingPIPs: []*armnetwork.PublicIPAddress{
				ptr.To(azureFx.PublicIPAddress("pip").WithID("pip").WithAddress("4.3.2.1").WithIPVersion(armnetwork.IPVersionIPv4).Build()),
				ptr.To(azureFx.PublicIPAddress("pip1").WithID("pip1").WithAddress("2603:1030::eef0").WithIPVersion(armnetwork.IPVersionIPv6).Build()),
			},
			fip: azureFx.FrontendIPConfig("auid").
				WithPublicIP(ptr.To(azureFx.PublicIPAddress("pip1").WithID("pip1").WithIPVersion(armnetwork.IPVersionIPv6).Build())).
				Build(),
			service: k8sFx.Service().WithUID("secondary").
				WithLoadBalancerIP(v1.IPv4Protocol, "4.3.2.1").
				WithLoadBalancerIP(v1.IPv6Protocol, "2603:1030::eef0").
				Build(),
			isOwned:   true,
			isPrimary: false,
		},
		{
			desc: "serviceOwnsFrontendIP should detect the secondary internal service",
			fip:  azureFx.FrontendIPConfig("auid").WithPrivateIP("4.3.2.1").Build(),
			service: k8sFx.Service().WithUID("secondary").
				WithInternalEnabled().
				WithLoadBalancerIP(v1.IPv4Protocol, "4.3.2.1").
				Build(),
			isOwned: true,
		},
		{
			desc: "serviceOwnsFrontendIP should detect the secondary internal service - dualstack",
			fip:  azureFx.FrontendIPConfig("auid").WithPrivateIP("fd00::eef0").Build(),
			service: k8sFx.Service().WithUID("secondary").
				WithInternalEnabled().
				WithLoadBalancerIP(v1.IPv4Protocol, "4.3.2.1").
				WithLoadBalancerIP(v1.IPv6Protocol, "fd00::eef0").
				Build(),
			isOwned: true,
		},
		{
			desc:      "serviceOwnsFrontendIP should return false if failed to find matched pip by name",
			service:   k8sFx.Service().WithPIPName(v1.IPv4Protocol, "pip1").Build(),
			fip:       azureFx.FrontendIPConfig("test").WithPublicIPID("pip1").Build(),
			listError: &azcore.ResponseError{ErrorCode: "error"},
		},
		{
			desc:    "serviceOwnsFrontnedIP should support search pip by name",
			service: k8sFx.Service().WithPIPName(v1.IPv4Protocol, "pip1").Build(),
			existingPIPs: []*armnetwork.PublicIPAddress{
				ptr.To(azureFx.PublicIPAddress("pip1").WithID("pip1").WithAddress("1.2.3.4").Build()),
			},
			fip:     azureFx.FrontendIPConfig("test").WithPublicIPID("pip1").Build(),
			isOwned: true,
		},
	}

	for _, test := range testCases {
		test := test
		t.Run(test.desc, func(t *testing.T) {
			cloud := GetTestCloud(ctrl)
			if test.existingPIPs != nil || test.listError != nil {
				mockPIPsClient := cloud.NetworkClientFactory.GetPublicIPAddressClient().(*mock_publicipaddressclient.MockInterface)
				listCall := mockPIPsClient.EXPECT().List(gomock.Any(), "rg").Return(test.existingPIPs, test.listError)
				if test.listError != nil {
					listCall.Times(1)
				} else {
					listCall.MaxTimes(2)
				}
			}
			isOwned, isPrimary, fipIPVersion := cloud.serviceOwnsFrontendIP(context.TODO(), test.fip, &test.service)
			if test.expectedFIPIPVersion != "" {
				assert.Equal(t, test.expectedFIPIPVersion, *fipIPVersion)
			}
			assert.Equal(t, test.isOwned, isOwned)
			assert.Equal(t, test.isPrimary, isPrimary)
		})
	}
}

func TestFindFrontendIPConfigsOfService(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	fx := fixture.NewFixture()
	azureFx := fx.Azure()
	k8sFx := fx.Kubernetes()

	testCases := []struct {
		desc               string
		existingPIPs       []*armnetwork.PublicIPAddress
		fip                *armnetwork.FrontendIPConfiguration
		service            v1.Service
		isIPv6             bool
		wantPIPAnnotations map[string]string
	}{
		{
			desc: "config works for ipv6 service",
			existingPIPs: []*armnetwork.PublicIPAddress{
				ptr.To(azureFx.PublicIPAddress("pip1").WithID("pip1").WithAddress("fd00::eef0").WithIPVersion(armnetwork.IPVersionIPv6).Build()),
			},
			fip: azureFx.FrontendIPConfig("auid").WithPublicIPID("pip1").Build(),
			service: k8sFx.Service().WithUID("secondary").
				WithIPFamilies(v1.IPv6Protocol).
				WithPIPName(v1.IPv6Protocol, "pip1").
				Build(),
			isIPv6: true,
		},
		{
			desc: "config works for ipv4 service",
			existingPIPs: []*armnetwork.PublicIPAddress{
				ptr.To(azureFx.PublicIPAddress("pip1").WithID("pip1").WithAddress("4.3.2.1").WithIPVersion(armnetwork.IPVersionIPv4).Build()),
			},
			fip: azureFx.FrontendIPConfig("auid").WithPublicIPID("pip1").Build(),
			service: k8sFx.Service().WithUID("secondary").
				WithIPFamilies(v1.IPv4Protocol).
				WithPIPName(v1.IPv4Protocol, "pip1").
				Build(),
		},
		{
			desc: "secondary dual-stack Service uses the matched IPv6 PIP even without an IPv6 frontend suffix",
			existingPIPs: []*armnetwork.PublicIPAddress{
				ptr.To(azureFx.PublicIPAddress("pip-v4").WithID("pip-id-v4").WithAddress("4.3.2.1").WithIPVersion(armnetwork.IPVersionIPv4).Build()),
				ptr.To(azureFx.PublicIPAddress("shared-pip").
					WithID("pip-id").
					WithAddress("fd00::eef0").
					WithIPVersion(armnetwork.IPVersionIPv6).
					Build()),
			},
			fip: azureFx.FrontendIPConfig("auid").WithPublicIPID("pip-id").Build(),
			service: k8sFx.Service().WithUID("secondary").
				WithIPFamilies(v1.IPv4Protocol, v1.IPv6Protocol).
				WithPIPName(v1.IPv6Protocol, "shared-pip").
				WithPIPName(v1.IPv4Protocol, "pip-v4").
				Build(),
			isIPv6: true,
			wantPIPAnnotations: map[string]string{
				consts.ServiceAnnotationPIPNameDualStack[false]: "pip-v4",
				consts.ServiceAnnotationPIPNameDualStack[true]:  "shared-pip",
			},
		},
	}

	for _, test := range testCases {
		test := test
		t.Run(test.desc, func(t *testing.T) {
			for key, want := range test.wantPIPAnnotations {
				assert.Equal(t, want, test.service.Annotations[key], "unexpected value for annotation %s", key)
			}
			cloud := GetTestCloud(ctrl)
			if test.existingPIPs != nil {
				mockPIPsClient := cloud.NetworkClientFactory.GetPublicIPAddressClient().(*mock_publicipaddressclient.MockInterface)
				mockPIPsClient.EXPECT().List(gomock.Any(), "rg").Return(test.existingPIPs, nil).MaxTimes(2)
			}
			configs, err := cloud.findFrontendIPConfigsOfService(context.TODO(), []*armnetwork.FrontendIPConfiguration{test.fip}, &test.service)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			assert.Equal(t, 1, len(configs))
			assert.NotNil(t, configs[test.isIPv6])
			assert.Equal(t, test.fip, configs[test.isIPv6])
		})
	}
}

func TestReconcileMultipleStandardLoadBalancerNodes(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	for _, tc := range []struct {
		description          string
		lbName               string
		init                 bool
		existingLBConfigs    []config.MultipleStandardLoadBalancerConfiguration
		existingNodes        []*v1.Node
		existingLBs          []*armnetwork.LoadBalancer
		expectedPutLBTimes   int
		expectedLBToNodesMap map[string]*utilsets.IgnoreCaseSet
	}{
		{
			description: "should remove unwanted nodes and arrange existing nodes with primary vmSet as expected",
			existingLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						PrimaryVMSet: "vmss-1",
					},
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveNodes: utilsets.NewString("node1", "node2"),
					},
				},
				{
					Name: "lb2",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						PrimaryVMSet: "vmss-2",
					},
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveNodes: utilsets.NewString("node3", "node4"),
					},
				},
			},
			existingNodes: []*v1.Node{
				getTestNodeWithMetadata("node1", "vmss-1", nil, "10.1.0.1"),
				getTestNodeWithMetadata("node2", "vmss-2", nil, "10.1.0.2"),
				getTestNodeWithMetadata("node3", "vmss-2", nil, "10.1.0.3"),
			},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						BackendAddressPools: []*armnetwork.BackendAddressPool{
							{
								Name: ptr.To("kubernetes"),
								Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
									LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{
										{
											Name: ptr.To("node1"),
											Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
												IPAddress: ptr.To("10.1.0.1"),
											},
										},
										{
											Name: ptr.To("node2"),
											Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
												IPAddress: ptr.To("10.1.0.2"),
											},
										},
									},
								},
							},
						},
					},
				},
				{
					Name: ptr.To("lb2"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						BackendAddressPools: []*armnetwork.BackendAddressPool{
							{
								Name: ptr.To("kubernetes"),
								Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
									LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{
										{
											Name: ptr.To("node3"),
											Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
												IPAddress: ptr.To("10.1.0.3"),
											},
										},
										{
											Name: ptr.To("node4"),
											Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
												IPAddress: ptr.To("10.1.0.4"),
											},
										},
									},
								},
							},
						},
					},
				},
			},
			expectedPutLBTimes: 1,
			expectedLBToNodesMap: map[string]*utilsets.IgnoreCaseSet{
				"lb1": utilsets.NewString("node1"),
				"lb2": utilsets.NewString("node2", "node3"),
			},
		},
		{
			description: "should respect node selector",
			lbName:      "lb2-internal",
			existingLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						PrimaryVMSet: "vmss-1",
						NodeSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k1": "v1"},
						},
					},
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveNodes: utilsets.NewString("node1", "node2"),
					},
				},
				{
					Name: "lb2",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						PrimaryVMSet: "vmss-2",
						NodeSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k2": "v2"},
						},
					},
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveNodes: utilsets.NewString("node3", "node4"),
					},
				},
				{
					Name: "lb3",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						PrimaryVMSet: "vmss-2",
						NodeSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k2": "v2"},
						},
					},
				},
				{
					Name: "lb4",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						PrimaryVMSet: "vmss-2",
					},
				},
			},
			existingNodes: []*v1.Node{
				getTestNodeWithMetadata("node1", "vmss-1", map[string]string{"k2": "v2"}, "10.1.0.1"),
				getTestNodeWithMetadata("node2", "vmss-3", map[string]string{"k3": "v3"}, "10.1.0.2"),
				getTestNodeWithMetadata("node3", "vmss-3", map[string]string{"k2": "v2"}, "10.1.0.3"),
				getTestNodeWithMetadata("node5", "vmss-3", map[string]string{"k2": "v2"}, "10.1.0.5"),
				getTestNodeWithMetadata("node6", "vmss-3", map[string]string{"k3": "v3"}, "10.1.0.6"),
			},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						BackendAddressPools: []*armnetwork.BackendAddressPool{
							{
								Name: ptr.To("kubernetes"),
								Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
									LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{
										{
											Name: ptr.To("node1"),
											Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
												IPAddress: ptr.To("10.1.0.1"),
											},
										},
										{
											Name: ptr.To("node2"),
											Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
												IPAddress: ptr.To("10.1.0.2"),
											},
										},
									},
								},
							},
						},
					},
				},
				{
					Name: ptr.To("lb3"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						BackendAddressPools: []*armnetwork.BackendAddressPool{
							{
								Name: ptr.To("kubernetes"),
							},
						},
					},
				},
				{
					Name: ptr.To("lb4"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						BackendAddressPools: []*armnetwork.BackendAddressPool{
							{
								Name: ptr.To("kubernetes"),
							},
						},
					},
				},
			},
			expectedLBToNodesMap: map[string]*utilsets.IgnoreCaseSet{
				"lb1": utilsets.NewString("node1"),
				"lb2": utilsets.NewString("node3"),
				"lb3": utilsets.NewString("node5"),
				"lb4": utilsets.NewString("node2", "node6"),
			},
		},
		{
			description: "should handle empty node selector",
			existingLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						PrimaryVMSet: "vmss-1",
						NodeSelector: &metav1.LabelSelector{},
					},
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveNodes: utilsets.NewString("node1"),
					},
				},
				{
					Name: "lb2",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						PrimaryVMSet: "vmss-2",
					},
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveNodes: utilsets.NewString("node2", "node3"),
					},
				},
			},
			existingNodes: []*v1.Node{
				getTestNodeWithMetadata("node1", "vmss-1", nil, "10.1.0.1"),
				getTestNodeWithMetadata("node2", "vmss-2", nil, "10.1.0.2"),
				getTestNodeWithMetadata("node3", "vmss-2", nil, "10.1.0.3"),
			},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						BackendAddressPools: []*armnetwork.BackendAddressPool{
							{
								Name: ptr.To("kubernetes"),
								Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
									LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{
										{
											Name: ptr.To("node1"),
											Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
												IPAddress: ptr.To("10.1.0.1"),
											},
										},
									},
								},
							},
						},
					},
				},
				{
					Name: ptr.To("lb2"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						BackendAddressPools: []*armnetwork.BackendAddressPool{
							{
								Name: ptr.To("kubernetes"),
								Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
									LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{
										{
											Name: ptr.To("node2"),
											Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
												IPAddress: ptr.To("10.1.0.2"),
											},
										},
										{
											Name: ptr.To("node3"),
											Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
												IPAddress: ptr.To("10.1.0.3"),
											},
										},
									},
								},
							},
						},
					},
				},
			},
			expectedLBToNodesMap: map[string]*utilsets.IgnoreCaseSet{
				"lb1": utilsets.NewString("node1"),
				"lb2": utilsets.NewString("node2", "node3"),
			},
		},
		{
			description: "should remove the node on the lb if it is no longer eligible",
			existingLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						PrimaryVMSet: "vmss-1",
						NodeSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k1": "v1"},
						},
					},
					MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
						ActiveNodes: utilsets.NewString("node1", "node2"),
					},
				},
			},
			existingNodes: []*v1.Node{
				getTestNodeWithMetadata("node1", "vmss-2", map[string]string{"k2": "v2"}, "10.1.0.1"),
			},
			expectedLBToNodesMap: map[string]*utilsets.IgnoreCaseSet{
				"lb1": utilsets.NewString(),
			},
		},
		{
			description: "should skip lbs that do not exist or will not be created",
			existingLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						PrimaryVMSet: "vmss-1",
						NodeSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k1": "v1"},
						},
					},
				},
				{
					Name: "lb2",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						PrimaryVMSet: "vmss-2",
						NodeSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k2": "v2"},
						},
					},
				},
				{
					Name: "lb3",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						PrimaryVMSet: "vmss-2",
						NodeSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k3": "v3"},
						},
					},
				},
				{
					Name: "lb4",
				},
			},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb2-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						BackendAddressPools: []*armnetwork.BackendAddressPool{
							{Name: ptr.To("kubernetes")},
						},
					},
				},
				{
					Name: ptr.To("lb4"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						BackendAddressPools: []*armnetwork.BackendAddressPool{
							{
								Name: ptr.To("kubernetes"),
							},
						},
					},
				},
			},
			existingNodes: []*v1.Node{
				getTestNodeWithMetadata("node1", "vmss-1", map[string]string{"k1": "v1"}, "10.1.0.1"),
				getTestNodeWithMetadata("node2", "vmss-3", map[string]string{"k3": "v3"}, "10.1.0.2"),
				getTestNodeWithMetadata("node3", "vmss-3", map[string]string{"k2": "v2"}, "10.1.0.3"),
				getTestNodeWithMetadata("node5", "vmss-3", map[string]string{"k2": "v2"}, "10.1.0.5"),
				getTestNodeWithMetadata("node6", "vmss-3", map[string]string{"k3": "v3"}, "10.1.0.6"),
			},
			expectedLBToNodesMap: map[string]*utilsets.IgnoreCaseSet{
				"lb1": nil,
				"lb2": utilsets.NewString("node3", "node5"),
				"lb3": nil,
				"lb4": utilsets.NewString("node1", "node2", "node6"),
			},
		},
		{
			description: "should skip lbs that do not exist or will not be created when no lb is selected by node selector",
			existingLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						PrimaryVMSet: "vmss-1",
						NodeSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k1": "v1"},
						},
					},
				},
				{
					Name: "lb2",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						PrimaryVMSet: "vmss-2",
						NodeSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k2": "v2"},
						},
					},
				},
				{
					Name: "lb3",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						PrimaryVMSet: "vmss-2",
						NodeSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k3": "v3"},
						},
					},
				},
				{
					Name: "lb4",
				},
			},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb2-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						BackendAddressPools: []*armnetwork.BackendAddressPool{
							{Name: ptr.To("kubernetes")},
						},
					},
				},
			},
			existingNodes: []*v1.Node{
				getTestNodeWithMetadata("node1", "vmss-1", map[string]string{"k1": "v1"}, "10.1.0.1"),
				getTestNodeWithMetadata("node2", "vmss-3", map[string]string{"k3": "v3"}, "10.1.0.2"),
				getTestNodeWithMetadata("node3", "vmss-3", map[string]string{"k2": "v2"}, "10.1.0.3"),
				getTestNodeWithMetadata("node5", "vmss-3", map[string]string{"k2": "v2"}, "10.1.0.5"),
				getTestNodeWithMetadata("node6", "vmss-3", map[string]string{"k3": "v3"}, "10.1.0.6"),
			},
			expectedLBToNodesMap: map[string]*utilsets.IgnoreCaseSet{
				"lb1": nil,
				"lb2": utilsets.NewString("node3", "node5"),
				"lb3": nil,
				"lb4": nil,
			},
		},
		{
			description: "should record current node distributions after restarting the controller",
			init:        true,
			existingLBConfigs: []config.MultipleStandardLoadBalancerConfiguration{
				{
					Name: "lb1",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						PrimaryVMSet: "vmss-1",
					},
				},
				{
					Name: "lb2",
					MultipleStandardLoadBalancerConfigurationSpec: config.MultipleStandardLoadBalancerConfigurationSpec{
						PrimaryVMSet: "vmss-2",
					},
				},
			},
			existingNodes: []*v1.Node{
				getTestNodeWithMetadata("node1", "vmss-1", map[string]string{"k1": "v1"}, "10.1.0.1"),
				getTestNodeWithMetadata("node2", "vmss-2", map[string]string{"k3": "v3"}, "10.1.0.2"),
				getTestNodeWithMetadata("node3", "vmss-3", map[string]string{"k2": "v2"}, "10.1.0.3"),
				getTestNodeWithMetadata("node5", "vmss-5", map[string]string{"k2": "v2"}, "10.1.0.5"),
				getTestNodeWithMetadata("node6", "vmss-6", map[string]string{"k3": "v3"}, "10.1.0.6"),
			},
			existingLBs: []*armnetwork.LoadBalancer{
				{
					Name: ptr.To("lb1-internal"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						BackendAddressPools: []*armnetwork.BackendAddressPool{
							{
								Name: ptr.To("kubernetes"),
								Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
									LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{
										{
											Name: ptr.To("node2"),
											Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
												IPAddress: ptr.To("10.1.0.2"),
											},
										},
									},
								},
							},
						},
					},
				},
				{
					Name: ptr.To("lb2"),
					Properties: &armnetwork.LoadBalancerPropertiesFormat{
						BackendAddressPools: []*armnetwork.BackendAddressPool{
							{
								Name: ptr.To("kubernetes"),
								Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
									LoadBalancerBackendAddresses: []*armnetwork.LoadBalancerBackendAddress{
										{
											Name: ptr.To("node3"),
											Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
												IPAddress: ptr.To("10.1.0.3"),
											},
										},
										{
											Name: ptr.To("node4"),
											Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
												IPAddress: ptr.To("10.1.0.4"),
											},
										},
										{
											Name: ptr.To("node5"),
											Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
												IPAddress: ptr.To("10.1.0.5"),
											},
										},
									},
								},
							},
						},
					},
				},
			},
			expectedLBToNodesMap: map[string]*utilsets.IgnoreCaseSet{
				"lb1": utilsets.NewString("node1", "node6"),
				"lb2": utilsets.NewString("node2", "node3", "node5"),
			},
		},
	} {
		tc := tc
		t.Run(tc.description, func(t *testing.T) {
			az := GetTestCloud(ctrl)
			ss, _ := NewTestScaleSet(ctrl)
			ss.DisableAvailabilitySetNodes = true
			az.VMSet = ss
			az.nodePrivateIPToNodeNameMap = map[string]string{
				"10.1.0.1": "node1",
				"10.1.0.2": "node2",
				"10.1.0.3": "node3",
				"10.1.0.4": "node4",
				"10.1.0.5": "node5",
				"10.1.0.6": "node6",
			}
			az.LoadBalancerBackendPool = newBackendPoolTypeNodeIP(az)
			az.MultipleStandardLoadBalancerConfigurations = tc.existingLBConfigs
			svc := fixture.NewFixture().Kubernetes().Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test").
				Build()
			_ = az.reconcileMultipleStandardLoadBalancerBackendNodes(context.TODO(), "kubernetes", tc.lbName, tc.existingLBs, &svc, tc.existingNodes, tc.init)

			expectedLBToNodesMap := make(map[string]*utilsets.IgnoreCaseSet)
			for _, multiSLBConfig := range az.MultipleStandardLoadBalancerConfigurations {
				expectedLBToNodesMap[multiSLBConfig.Name] = multiSLBConfig.ActiveNodes
			}
			assert.Equal(t, tc.expectedLBToNodesMap, expectedLBToNodesMap)
		})
	}
}

func getTestNodeWithMetadata(nodeName, vmssName string, labels map[string]string, ip string) *v1.Node {
	return &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   nodeName,
			Labels: labels,
		},
		Spec: v1.NodeSpec{
			ProviderID: fmt.Sprintf("azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/%s/virtualMachines/0", vmssName),
		},
		Status: v1.NodeStatus{
			Addresses: []v1.NodeAddress{
				{
					Type:    v1.NodeInternalIP,
					Address: ip,
				},
			},
		},
	}
}

func TestAddOrUpdateLBInList(t *testing.T) {
	existingLBs := []*armnetwork.LoadBalancer{
		{
			Name: ptr.To("lb1"),
			Properties: &armnetwork.LoadBalancerPropertiesFormat{
				BackendAddressPools: []*armnetwork.BackendAddressPool{
					{Name: ptr.To("kubernetes")},
				},
			},
		},
		{
			Name: ptr.To("lb2"),
			Properties: &armnetwork.LoadBalancerPropertiesFormat{
				BackendAddressPools: []*armnetwork.BackendAddressPool{
					{Name: ptr.To("kubernetes")},
				},
			},
		},
	}
	targetLB := &armnetwork.LoadBalancer{
		Name: ptr.To("lb1"),
		Properties: &armnetwork.LoadBalancerPropertiesFormat{
			BackendAddressPools: []*armnetwork.BackendAddressPool{
				{Name: ptr.To("lb1")},
			},
		},
	}
	expectedLBs := []*armnetwork.LoadBalancer{
		{
			Name: ptr.To("lb1"),
			Properties: &armnetwork.LoadBalancerPropertiesFormat{
				BackendAddressPools: []*armnetwork.BackendAddressPool{
					{Name: ptr.To("lb1")},
				},
			},
		},
		{
			Name: ptr.To("lb2"),
			Properties: &armnetwork.LoadBalancerPropertiesFormat{
				BackendAddressPools: []*armnetwork.BackendAddressPool{
					{Name: ptr.To("kubernetes")},
				},
			},
		},
	}

	addOrUpdateLBInList(&existingLBs, targetLB)
	assert.Equal(t, expectedLBs, existingLBs)

	targetLB = &armnetwork.LoadBalancer{
		Name: ptr.To("lb3"),
	}
	expectedLBs = []*armnetwork.LoadBalancer{
		{
			Name: ptr.To("lb1"),
			Properties: &armnetwork.LoadBalancerPropertiesFormat{
				BackendAddressPools: []*armnetwork.BackendAddressPool{
					{Name: ptr.To("lb1")},
				},
			},
		},
		{
			Name: ptr.To("lb2"),
			Properties: &armnetwork.LoadBalancerPropertiesFormat{
				BackendAddressPools: []*armnetwork.BackendAddressPool{
					{Name: ptr.To("kubernetes")},
				},
			},
		},
		{Name: ptr.To("lb3")},
	}

	addOrUpdateLBInList(&existingLBs, targetLB)
	assert.Equal(t, expectedLBs, existingLBs)
}

func TestReconcileBackendPoolHosts(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	svc := fixture.NewFixture().Kubernetes().Service().
		WithNamespace(metav1.NamespaceDefault).
		WithName("test").
		Build()
	lbBackendPoolIDs := map[bool]string{false: "id"}
	clusterName := "kubernetes"
	ips := []string{"10.0.0.1"}
	bp1 := buildTestLoadBalancerBackendPoolWithIPs(clusterName, ips)
	bp2 := buildTestLoadBalancerBackendPoolWithIPs(clusterName, ips)
	ips = []string{"10.0.0.2", "10.0.0.3"}
	bp3 := buildTestLoadBalancerBackendPoolWithIPs(clusterName, ips)
	lb1 := &armnetwork.LoadBalancer{
		Name: ptr.To(clusterName),
		Properties: &armnetwork.LoadBalancerPropertiesFormat{
			BackendAddressPools: []*armnetwork.BackendAddressPool{bp1},
		},
	}
	lb2 := &armnetwork.LoadBalancer{
		Name: ptr.To("lb2"),
		Properties: &armnetwork.LoadBalancerPropertiesFormat{
			BackendAddressPools: []*armnetwork.BackendAddressPool{bp2},
		},
	}
	expectedLB := &armnetwork.LoadBalancer{
		Name: ptr.To(clusterName),
		Properties: &armnetwork.LoadBalancerPropertiesFormat{
			BackendAddressPools: []*armnetwork.BackendAddressPool{bp3},
		},
	}
	existingLBs := []*armnetwork.LoadBalancer{lb1, lb2}

	cloud := GetTestCloud(ctrl)
	mockLBBackendPool := NewMockBackendPool(ctrl)
	mockLBBackendPool.EXPECT().EnsureHostsInPool(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), bp1).DoAndReturn(fakeEnsureHostsInPool())
	mockLBBackendPool.EXPECT().EnsureHostsInPool(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), bp2).Return(nil)
	cloud.LoadBalancerBackendPool = mockLBBackendPool

	var err error
	lb1, err = cloud.reconcileBackendPoolHosts(context.Background(), lb1, existingLBs, &svc, []*v1.Node{}, clusterName, "vmss", lbBackendPoolIDs)
	assert.NoError(t, err)
	assert.Equal(t, expectedLB, lb1)

	mockLBBackendPool.EXPECT().EnsureHostsInPool(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(errors.New("error"))
	_, err = cloud.reconcileBackendPoolHosts(context.Background(), lb1, existingLBs, &svc, []*v1.Node{}, clusterName, "vmss", lbBackendPoolIDs)
	assert.Equal(t, errors.New("error"), err)
}

func fakeEnsureHostsInPool() func(context.Context, *v1.Service, []*v1.Node, string, string, string, string, *armnetwork.BackendAddressPool) error {
	return func(_ context.Context, _ *v1.Service, _ []*v1.Node, _, _, _, _ string, backendPool *armnetwork.BackendAddressPool) error {
		backendPool.Properties.LoadBalancerBackendAddresses = []*armnetwork.LoadBalancerBackendAddress{
			{
				Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
					IPAddress: ptr.To("10.0.0.2"),
				},
			},
			{
				Properties: &armnetwork.LoadBalancerBackendAddressPropertiesFormat{
					IPAddress: ptr.To("10.0.0.3"),
				},
			},
		}
		return nil
	}
}

func TestLbHasServiceOwnedResources(t *testing.T) {
	svcUID := "testuid"
	prefix := "a" + svcUID
	otherPrefix := "a" + "otheruid"

	tests := []struct {
		name     string
		lb       *armnetwork.LoadBalancer
		expected bool
	}{
		{
			name:     "nil properties",
			lb:       &armnetwork.LoadBalancer{},
			expected: false,
		},
		{
			name: "empty rules and probes",
			lb: &armnetwork.LoadBalancer{
				Properties: &armnetwork.LoadBalancerPropertiesFormat{},
			},
			expected: false,
		},
		{
			name: "LB has rules and probes only from another service",
			lb: &armnetwork.LoadBalancer{
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{Name: ptr.To(otherPrefix + "-TCP-80")},
					},
					Probes: []*armnetwork.Probe{
						{Name: ptr.To(otherPrefix + "-TCP-80")},
					},
				},
			},
			expected: false,
		},
		{
			name: "LB shared by multiple services including ours",
			lb: &armnetwork.LoadBalancer{
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{Name: ptr.To(otherPrefix + "-TCP-80")},
						{Name: ptr.To(prefix + "-TCP-443")},
					},
					Probes: []*armnetwork.Probe{
						{Name: ptr.To(otherPrefix + "-TCP-80")},
						{Name: ptr.To(prefix + "-TCP-443")},
					},
				},
			},
			expected: true,
		},
		{
			name: "LB has orphaned service probe without rule",
			lb: &armnetwork.LoadBalancer{
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{Name: ptr.To(otherPrefix + "-TCP-80")},
					},
					Probes: []*armnetwork.Probe{
						{Name: ptr.To(otherPrefix + "-TCP-80")},
						{Name: ptr.To(prefix + "-TCP-443")},
					},
				},
			},
			expected: true,
		},
		{
			name: "shared probe without service rules is not service-owned",
			lb: &armnetwork.LoadBalancer{
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{Name: ptr.To(otherPrefix + "-TCP-80")},
					},
					Probes: []*armnetwork.Probe{
						{Name: ptr.To(consts.SharedProbeName)},
					},
				},
			},
			expected: false,
		},
	}

	policies := []v1.ServiceExternalTrafficPolicy{
		v1.ServiceExternalTrafficPolicyTypeCluster,
		v1.ServiceExternalTrafficPolicyTypeLocal,
	}
	az := &Cloud{}
	for _, policy := range policies {
		svc := &v1.Service{
			ObjectMeta: metav1.ObjectMeta{UID: types.UID(svcUID)},
			Spec:       v1.ServiceSpec{ExternalTrafficPolicy: policy},
		}
		for _, tc := range tests {
			t.Run(string(policy)+"/"+tc.name, func(t *testing.T) {
				got := az.lbHasServiceOwnedResources(tc.lb, svc)
				assert.Equal(t, tc.expected, got)
			})
		}
	}
}

func TestRemoveStaleServiceLBResources(t *testing.T) {
	const (
		rgName      = "rg"
		lbName      = "lb-1"
		clusterName = "testCluster"
	)

	svcUID := "svc2uid"
	svc2Prefix := "a" + svcUID
	otherPrefix := "asvcother"
	fipID := "/subscriptions/sub/resourceGroups/" + rgName + "/providers/Microsoft.Network/loadBalancers/" + lbName + "/frontendIPConfigurations/fip1"
	fipID2 := "/subscriptions/sub/resourceGroups/" + rgName + "/providers/Microsoft.Network/loadBalancers/" + lbName + "/frontendIPConfigurations/fip2"

	sharedProbeID := "/subscriptions/sub/resourceGroups/" + rgName + "/providers/Microsoft.Network/loadBalancers/" + lbName + "/probes/" + consts.SharedProbeName
	svc2RuleID := "/subscriptions/sub/resourceGroups/" + rgName + "/providers/Microsoft.Network/loadBalancers/" + lbName + "/loadBalancingRules/" + svc2Prefix + "-TCP-443"
	otherRuleID := "/subscriptions/sub/resourceGroups/" + rgName + "/providers/Microsoft.Network/loadBalancers/" + lbName + "/loadBalancingRules/" + otherPrefix + "-TCP-80"

	tests := []struct {
		name                  string
		lb                    *armnetwork.LoadBalancer
		isLocalService        bool
		setupMocks            func(cloud *Cloud)
		expectedDeletedLBName string
		expectedDeletedPLS    bool
		expectedFIPNames      []string
		expectedRuleNames     []string
		expectedProbeNames    []string
	}{
		{
			name: "no dirty rules or probes, no API call",
			lb: &armnetwork.LoadBalancer{
				Name: ptr.To(lbName),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
						{Name: ptr.To("fip1"), ID: ptr.To(fipID)},
					},
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{
							Name: ptr.To(otherPrefix + "-TCP-80"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To(fipID)},
							},
						},
					},
					Probes: []*armnetwork.Probe{
						{Name: ptr.To(otherPrefix + "-TCP-80")},
					},
				},
			},
			setupMocks:            func(_ *Cloud) { /* no API calls expected */ },
			expectedDeletedLBName: "",
			expectedFIPNames:      []string{"fip1"},
			expectedRuleNames:     []string{otherPrefix + "-TCP-80"},
		},
		{
			name: "FIP still has other services rules, FIP stays, LB updated with rules only",
			lb: &armnetwork.LoadBalancer{
				Name: ptr.To(lbName),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
						{Name: ptr.To("fip1"), ID: ptr.To(fipID)},
					},
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{
							Name: ptr.To(svc2Prefix + "-TCP-443"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To(fipID)},
							},
						},
						{
							Name: ptr.To(otherPrefix + "-TCP-80"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To(fipID)},
							},
						},
					},
					Probes: []*armnetwork.Probe{
						{Name: ptr.To(svc2Prefix + "-TCP-443"), Properties: &armnetwork.ProbePropertiesFormat{Port: ptr.To(int32(443))}},
						{Name: ptr.To(otherPrefix + "-TCP-80"), Properties: &armnetwork.ProbePropertiesFormat{Port: ptr.To(int32(80))}},
					},
				},
			},
			setupMocks: func(cloud *Cloud) {
				mockLBClient := cloud.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
				mockLBClient.EXPECT().CreateOrUpdate(gomock.Any(), rgName, lbName, gomock.Any()).Return(nil, nil).Times(1)
			},
			expectedDeletedLBName: "",
			expectedFIPNames:      []string{"fip1"},
			expectedRuleNames:     []string{otherPrefix + "-TCP-80"},
		},
		{
			name: "FIP becomes empty and LB has other FIPs, FIP removed, LB updated",
			lb: &armnetwork.LoadBalancer{
				Name: ptr.To(lbName),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
						{
							Name:       ptr.To("fip1"),
							ID:         ptr.To(fipID),
							Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pipID")}},
						},
						{Name: ptr.To("fip2"), ID: ptr.To(fipID2)},
					},
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{
							Name: ptr.To(svc2Prefix + "-TCP-443"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To(fipID)},
							},
						},
						{
							Name: ptr.To(otherPrefix + "-TCP-80"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To(fipID2)},
							},
						},
					},
					Probes: []*armnetwork.Probe{
						{Name: ptr.To(svc2Prefix + "-TCP-443"), Properties: &armnetwork.ProbePropertiesFormat{Port: ptr.To(int32(443))}},
						{Name: ptr.To(otherPrefix + "-TCP-80"), Properties: &armnetwork.ProbePropertiesFormat{Port: ptr.To(int32(80))}},
					},
				},
			},
			setupMocks: func(cloud *Cloud) {
				mockLBClient := cloud.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
				mockLBClient.EXPECT().CreateOrUpdate(gomock.Any(), rgName, lbName, gomock.Any()).Return(nil, nil).Times(1)
				mockPLSRepo := cloud.plsRepo.(*privatelinkservice.MockRepository)
				mockPLSRepo.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&armnetwork.PrivateLinkService{ID: to.Ptr(consts.PrivateLinkServiceNotExistID)}, nil).Times(1)
			},
			expectedDeletedLBName: "",
			expectedFIPNames:      []string{"fip2"},
			expectedRuleNames:     []string{otherPrefix + "-TCP-80"},
		},
		{
			name: "FIP becomes empty and LB has no other FIPs, LB deleted",
			lb: &armnetwork.LoadBalancer{
				Name: ptr.To(lbName),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
						{
							Name:       ptr.To("fip1"),
							ID:         ptr.To(fipID),
							Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pipID")}},
						},
					},
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{
							Name: ptr.To(svc2Prefix + "-TCP-443"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To(fipID)},
							},
						},
					},
					Probes: []*armnetwork.Probe{
						{Name: ptr.To(svc2Prefix + "-TCP-443"), Properties: &armnetwork.ProbePropertiesFormat{Port: ptr.To(int32(443))}},
					},
				},
			},
			setupMocks: func(cloud *Cloud) {
				mockLBClient := cloud.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
				mockLBClient.EXPECT().Delete(gomock.Any(), rgName, lbName).Return(nil).Times(1)
				mockPLSRepo := cloud.plsRepo.(*privatelinkservice.MockRepository)
				mockPLSRepo.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&armnetwork.PrivateLinkService{ID: to.Ptr(consts.PrivateLinkServiceNotExistID)}, nil).Times(1)
			},
			expectedDeletedLBName: lbName,
		},
		{
			name: "FIP becomes empty, PLS exists and gets deleted, deletedPLS returned",
			lb: &armnetwork.LoadBalancer{
				Name: ptr.To(lbName),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
						{
							Name:       ptr.To("fip1"),
							ID:         ptr.To(fipID),
							Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pipID")}},
						},
						{Name: ptr.To("fip2"), ID: ptr.To(fipID2)},
					},
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{
							Name: ptr.To(svc2Prefix + "-TCP-443"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To(fipID)},
							},
						},
						{
							Name: ptr.To(otherPrefix + "-TCP-80"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To(fipID2)},
							},
						},
					},
					Probes: []*armnetwork.Probe{
						{Name: ptr.To(svc2Prefix + "-TCP-443"), Properties: &armnetwork.ProbePropertiesFormat{Port: ptr.To(int32(443))}},
						{Name: ptr.To(otherPrefix + "-TCP-80"), Properties: &armnetwork.ProbePropertiesFormat{Port: ptr.To(int32(80))}},
					},
				},
			},
			setupMocks: func(cloud *Cloud) {
				mockPLSRepo := cloud.plsRepo.(*privatelinkservice.MockRepository)
				mockPLSRepo.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&armnetwork.PrivateLinkService{
					Name: ptr.To("pls-fip1"),
					ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/privateLinkServices/pls-fip1"),
					Properties: &armnetwork.PrivateLinkServiceProperties{
						LoadBalancerFrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{ID: ptr.To(fipID)},
						},
					},
				}, nil).Times(1)
				mockPLSRepo.EXPECT().Delete(gomock.Any(), gomock.Any(), "pls-fip1", gomock.Any()).Return(nil).Times(1)
			},
			expectedDeletedPLS: true,
		},
		{
			name: "shared probe kept when other services reference it",
			lb: &armnetwork.LoadBalancer{
				Name: ptr.To(lbName),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
						{Name: ptr.To("fip1"), ID: ptr.To(fipID)},
					},
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{
							Name: ptr.To(svc2Prefix + "-TCP-443"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To(fipID)},
							},
						},
						{
							Name: ptr.To(otherPrefix + "-TCP-80"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To(fipID)},
							},
						},
					},
					Probes: []*armnetwork.Probe{
						{
							Name: ptr.To(consts.SharedProbeName),
							ID:   ptr.To(sharedProbeID),
							Properties: &armnetwork.ProbePropertiesFormat{
								Protocol:          to.Ptr(armnetwork.ProbeProtocolHTTP),
								IntervalInSeconds: ptr.To(consts.HealthProbeDefaultProbeInterval),
								ProbeThreshold:    ptr.To(consts.HealthProbeDefaultNumOfProbe),
								LoadBalancingRules: []*armnetwork.SubResource{
									{ID: ptr.To(svc2RuleID)},
									{ID: ptr.To(otherRuleID)},
								},
							},
						},
					},
				},
			},
			setupMocks: func(cloud *Cloud) {
				mockLBClient := cloud.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
				mockLBClient.EXPECT().CreateOrUpdate(gomock.Any(), rgName, lbName, gomock.Any()).Return(nil, nil).Times(1)
			},
			expectedDeletedLBName: "",
			expectedFIPNames:      []string{"fip1"},
			expectedRuleNames:     []string{otherPrefix + "-TCP-80"},
			expectedProbeNames:    []string{consts.SharedProbeName},
		},
		{
			name: "shared probe removed when departing service is the last one referring to it",
			lb: &armnetwork.LoadBalancer{
				Name: ptr.To(lbName),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
						{
							Name:       ptr.To("fip1"),
							ID:         ptr.To(fipID),
							Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pipID")}},
						},
					},
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{
							Name: ptr.To(svc2Prefix + "-TCP-443"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To(fipID)},
							},
						},
						{
							Name: ptr.To(otherPrefix + "-TCP-80"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To(fipID)},
							},
						},
					},
					Probes: []*armnetwork.Probe{
						{
							Name: ptr.To(consts.SharedProbeName),
							ID:   ptr.To(sharedProbeID),
							Properties: &armnetwork.ProbePropertiesFormat{
								Protocol:          to.Ptr(armnetwork.ProbeProtocolHTTP),
								IntervalInSeconds: ptr.To(consts.HealthProbeDefaultProbeInterval),
								ProbeThreshold:    ptr.To(consts.HealthProbeDefaultNumOfProbe),
								LoadBalancingRules: []*armnetwork.SubResource{
									{ID: ptr.To(svc2RuleID)},
								},
							},
						},
					},
				},
			},
			setupMocks: func(cloud *Cloud) {
				mockLBClient := cloud.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
				mockLBClient.EXPECT().CreateOrUpdate(gomock.Any(), rgName, lbName, gomock.Any()).Return(nil, nil).Times(1)
			},
			expectedDeletedLBName: "",
			expectedFIPNames:      []string{"fip1"},
			expectedRuleNames:     []string{otherPrefix + "-TCP-80"},
			expectedProbeNames:    []string{},
		},
		{
			name: "no API call when service has no rules on LB and shared probe exists",
			lb: &armnetwork.LoadBalancer{
				Name: ptr.To(lbName),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
						{Name: ptr.To("fip1"), ID: ptr.To(fipID)},
					},
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{
							Name: ptr.To(otherPrefix + "-TCP-80"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To(fipID)},
							},
						},
					},
					Probes: []*armnetwork.Probe{
						{
							Name: ptr.To(consts.SharedProbeName),
							ID:   ptr.To(sharedProbeID),
							Properties: &armnetwork.ProbePropertiesFormat{
								Protocol:          to.Ptr(armnetwork.ProbeProtocolHTTP),
								IntervalInSeconds: ptr.To(consts.HealthProbeDefaultProbeInterval),
								ProbeThreshold:    ptr.To(consts.HealthProbeDefaultNumOfProbe),
								LoadBalancingRules: []*armnetwork.SubResource{
									{ID: ptr.To(otherRuleID)},
								},
							},
						},
					},
				},
			},
			setupMocks:         func(_ *Cloud) { /* no API calls expected */ },
			expectedFIPNames:   []string{"fip1"},
			expectedRuleNames:  []string{otherPrefix + "-TCP-80"},
			expectedProbeNames: []string{consts.SharedProbeName},
		},
		{
			name:           "shared probe untouched when departing service uses Local traffic policy",
			isLocalService: true,
			lb: &armnetwork.LoadBalancer{
				Name: ptr.To(lbName),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
						{Name: ptr.To("fip1"), ID: ptr.To(fipID)},
					},
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{
							Name: ptr.To(svc2Prefix + "-TCP-443"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To(fipID)},
							},
						},
						{
							Name: ptr.To(otherPrefix + "-TCP-80"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To(fipID)},
							},
						},
					},
					Probes: []*armnetwork.Probe{
						{Name: ptr.To(svc2Prefix + "-TCP-443"), Properties: &armnetwork.ProbePropertiesFormat{Port: ptr.To(int32(443))}},
						{
							Name: ptr.To(consts.SharedProbeName),
							ID:   ptr.To(sharedProbeID),
							Properties: &armnetwork.ProbePropertiesFormat{
								Protocol:          to.Ptr(armnetwork.ProbeProtocolHTTP),
								IntervalInSeconds: ptr.To(consts.HealthProbeDefaultProbeInterval),
								ProbeThreshold:    ptr.To(consts.HealthProbeDefaultNumOfProbe),
								LoadBalancingRules: []*armnetwork.SubResource{
									{ID: ptr.To(otherRuleID)},
								},
							},
						},
					},
				},
			},
			setupMocks: func(cloud *Cloud) {
				mockLBClient := cloud.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
				mockLBClient.EXPECT().CreateOrUpdate(gomock.Any(), rgName, lbName, gomock.Any()).Return(nil, nil).Times(1)
			},
			expectedDeletedLBName: "",
			expectedFIPNames:      []string{"fip1"},
			expectedRuleNames:     []string{otherPrefix + "-TCP-80"},
			expectedProbeNames:    []string{consts.SharedProbeName},
		},
		{
			name:           "shared probe removed when service switches from Cluster to Local and is the last one referring to it",
			isLocalService: true,
			lb: &armnetwork.LoadBalancer{
				Name: ptr.To(lbName),
				Properties: &armnetwork.LoadBalancerPropertiesFormat{
					FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
						{
							Name:       ptr.To("fip1"),
							ID:         ptr.To(fipID),
							Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pipID")}},
						},
					},
					LoadBalancingRules: []*armnetwork.LoadBalancingRule{
						{
							Name: ptr.To(svc2Prefix + "-TCP-443"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To(fipID)},
							},
						},
						{
							Name: ptr.To(otherPrefix + "-TCP-80"),
							Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
								FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To(fipID)},
							},
						},
					},
					Probes: []*armnetwork.Probe{
						{
							Name: ptr.To(consts.SharedProbeName),
							ID:   ptr.To(sharedProbeID),
							Properties: &armnetwork.ProbePropertiesFormat{
								Protocol:          to.Ptr(armnetwork.ProbeProtocolHTTP),
								IntervalInSeconds: ptr.To(consts.HealthProbeDefaultProbeInterval),
								ProbeThreshold:    ptr.To(consts.HealthProbeDefaultNumOfProbe),
								LoadBalancingRules: []*armnetwork.SubResource{
									{ID: ptr.To(svc2RuleID)},
								},
							},
						},
					},
				},
			},
			setupMocks: func(cloud *Cloud) {
				mockLBClient := cloud.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
				mockLBClient.EXPECT().CreateOrUpdate(gomock.Any(), rgName, lbName, gomock.Any()).Return(nil, nil).Times(1)
			},
			expectedDeletedLBName: "",
			expectedFIPNames:      []string{"fip1"},
			expectedRuleNames:     []string{otherPrefix + "-TCP-80"},
			expectedProbeNames:    []string{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			cloud := GetTestCloud(ctrl)

			trafficPolicy := v1.ServiceExternalTrafficPolicyTypeCluster
			if tc.isLocalService {
				trafficPolicy = v1.ServiceExternalTrafficPolicyTypeLocal
			}
			svc2 := &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "svc2",
					Namespace:   "default",
					UID:         types.UID(svcUID),
					Annotations: map[string]string{},
				},
				Spec: v1.ServiceSpec{
					Type:                  v1.ServiceTypeLoadBalancer,
					ExternalTrafficPolicy: trafficPolicy,
					Ports: []v1.ServicePort{
						{Name: "port1", Protocol: v1.ProtocolTCP, Port: 443},
					},
					IPFamilies: []v1.IPFamily{v1.IPv4Protocol},
					ClusterIP:  "10.0.0.3",
				},
			}

			tc.setupMocks(cloud)
			existingLBs := []*armnetwork.LoadBalancer{tc.lb}

			deletedLBName, deletedPLS, err := cloud.removeStaleServiceLBResources(context.TODO(), tc.lb, existingLBs, clusterName, svc2)
			assert.NoError(t, err)
			assert.Equal(t, tc.expectedDeletedLBName, deletedLBName)
			assert.Equal(t, tc.expectedDeletedPLS, deletedPLS)

			if tc.expectedFIPNames != nil {
				var fipNames []string
				for _, fip := range tc.lb.Properties.FrontendIPConfigurations {
					fipNames = append(fipNames, *fip.Name)
				}
				assert.Equal(t, tc.expectedFIPNames, fipNames)
			}
			if tc.expectedRuleNames != nil {
				var ruleNames []string
				for _, rule := range tc.lb.Properties.LoadBalancingRules {
					ruleNames = append(ruleNames, *rule.Name)
				}
				assert.Equal(t, tc.expectedRuleNames, ruleNames)
			}
			if tc.expectedProbeNames != nil {
				probeNames := []string{}
				for _, probe := range tc.lb.Properties.Probes {
					probeNames = append(probeNames, *probe.Name)
				}
				assert.Equal(t, tc.expectedProbeNames, probeNames)
			}
		})
	}
}

func TestRemoveServiceFromLB(t *testing.T) {
	k8sFx := fixture.NewFixture().Kubernetes()

	const (
		fipName = "atest1"
		fipID   = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/frontendIPConfigurations/atest1"
	)

	// sharedLB: FIP kept alive by another service's rule. After removing test1's
	// rule, the FIP still has aprimary's rule so the LB is updated, not deleted.
	sharedLB := func() *armnetwork.LoadBalancer {
		return &armnetwork.LoadBalancer{
			Name: ptr.To("lb1"),
			Properties: &armnetwork.LoadBalancerPropertiesFormat{
				FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
					{
						Name: ptr.To(fipName),
						ID:   ptr.To(fipID),
						Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
							PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip1")},
						},
					},
				},
				LoadBalancingRules: []*armnetwork.LoadBalancingRule{
					{
						Name: ptr.To("aprimary-TCP-80"),
						Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
							FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To(fipID)},
						},
					},
					{
						Name: ptr.To("atest1-TCP-81"),
						Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
							FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To(fipID)},
						},
					},
				},
				Probes: []*armnetwork.Probe{
					{Name: ptr.To("aprimary-TCP-80")},
					{Name: ptr.To("atest1-TCP-81")},
				},
			},
		}
	}

	// soloLB: only test1's FIP/rule. After removal, the FIP is orphaned
	// and the LB is deleted entirely.
	soloLB := func() *armnetwork.LoadBalancer {
		return &armnetwork.LoadBalancer{
			Name: ptr.To("lb1"),
			Properties: &armnetwork.LoadBalancerPropertiesFormat{
				FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
					{
						Name: ptr.To(fipName),
						ID:   ptr.To(fipID),
						Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
							PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip1")},
						},
					},
				},
				LoadBalancingRules: []*armnetwork.LoadBalancingRule{
					{
						Name: ptr.To("atest1-TCP-80"),
						Properties: &armnetwork.LoadBalancingRulePropertiesFormat{
							FrontendIPConfiguration: &armnetwork.SubResource{ID: ptr.To(fipID)},
						},
					},
				},
				Probes: []*armnetwork.Probe{
					{Name: ptr.To("atest1-TCP-80")},
				},
			},
		}
	}

	fipsToRemove := []*armnetwork.FrontendIPConfiguration{
		{
			Name: ptr.To(fipName),
			ID:   ptr.To(fipID),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
				PublicIPAddress: &armnetwork.PublicIPAddress{ID: ptr.To("pip1")},
			},
		},
	}

	lb0 := &armnetwork.LoadBalancer{
		Name:       ptr.To("lb0"),
		Properties: &armnetwork.LoadBalancerPropertiesFormat{},
	}
	lb2 := &armnetwork.LoadBalancer{
		Name:       ptr.To("lb2"),
		Properties: &armnetwork.LoadBalancerPropertiesFormat{},
	}

	multiSLBConfig := func() []config.MultipleStandardLoadBalancerConfiguration {
		return []config.MultipleStandardLoadBalancerConfiguration{
			{Name: ptr.Deref(lb0.Name, "")},
			{
				Name: "lb1",
				MultipleStandardLoadBalancerConfigurationStatus: config.MultipleStandardLoadBalancerConfigurationStatus{
					ActiveServices: utilsets.NewString("default/test1", "default/other"),
				},
			},
			{Name: ptr.Deref(lb2.Name, "")},
		}
	}

	for _, tc := range []struct {
		description string
		existingLB  *armnetwork.LoadBalancer
		fipConfigs  []*armnetwork.FrontendIPConfiguration
		multiSLB    []config.MultipleStandardLoadBalancerConfiguration
		local       bool
		plsExists   bool

		expectDeleteLBName         string
		expectDeleteLBErr          error
		expectCreateOrUpdateLBName string
		expectCreateOrUpdateErr    error
		expectDeleteBPOnLB         string
		expectDeleteBPName         string
		expectDeleteBPErr          error

		expectedLBNames     []string
		expectedDeletedPLS  bool
		expectedErrContains string
	}{
		{
			description:                "should remove stale rules and probes and update the LB when fipConfigs is nil",
			existingLB:                 sharedLB(),
			multiSLB:                   multiSLBConfig(),
			expectCreateOrUpdateLBName: "lb1",
			expectedLBNames:            []string{"lb0", "lb1", "lb2"},
		},
		{
			description:        "should remove the frontend IP and delete the LB when fipConfigs is provided",
			existingLB:         soloLB(),
			fipConfigs:         fipsToRemove,
			multiSLB:           multiSLBConfig(),
			expectDeleteLBName: "lb1",
			expectedLBNames:    []string{"lb0", "lb2"},
		},
		{
			description:                "should return error when CreateOrUpdate fails on stale resource path",
			existingLB:                 sharedLB(),
			multiSLB:                   multiSLBConfig(),
			expectCreateOrUpdateLBName: "lb1",
			expectCreateOrUpdateErr:    errors.New("api error"),
			expectedLBNames:            []string{"lb0", "lb1", "lb2"},
			expectedErrContains:        "api error",
		},
		{
			description:         "should return error when Delete fails on frontend IP removal path",
			existingLB:          soloLB(),
			fipConfigs:          fipsToRemove,
			multiSLB:            multiSLBConfig(),
			expectDeleteLBName:  "lb1",
			expectDeleteLBErr:   errors.New("delete failed"),
			expectedLBNames:     []string{"lb0", "lb1", "lb2"},
			expectedErrContains: "delete failed",
		},
		{
			description:                "should wrap error from backend pool cleanup for local service",
			existingLB:                 sharedLB(),
			local:                      true,
			multiSLB:                   multiSLBConfig(),
			expectCreateOrUpdateLBName: "lb1",
			expectDeleteBPOnLB:         "lb1",
			expectDeleteBPName:         "default-test1",
			expectDeleteBPErr:          errors.New("bp error"),
			expectedLBNames:            []string{"lb0", "lb1", "lb2"},
			expectedErrContains:        "clean up backend pool for local service",
		},
		{
			description:        "should return deletedPLS when PLS exists on stale resource path",
			existingLB:         soloLB(),
			multiSLB:           multiSLBConfig(),
			plsExists:          true,
			expectedLBNames:    []string{"lb0", "lb1", "lb2"},
			expectedDeletedPLS: true,
		},
		{
			description:        "should return deletedPLS when PLS exists on frontend IP removal path",
			existingLB:         soloLB(),
			fipConfigs:         fipsToRemove,
			multiSLB:           multiSLBConfig(),
			plsExists:          true,
			expectedLBNames:    []string{"lb0", "lb1", "lb2"},
			expectedDeletedPLS: true,
		},
		{
			description:                "should not clean up backend pool for local service on single SLB",
			existingLB:                 sharedLB(),
			local:                      true,
			expectCreateOrUpdateLBName: "lb1",
			expectedLBNames:            []string{"lb1"},
		},
		{
			description:                "should not clean up backend pool for non-local service on multi-SLB",
			existingLB:                 sharedLB(),
			multiSLB:                   multiSLBConfig(),
			expectCreateOrUpdateLBName: "lb1",
			expectedLBNames:            []string{"lb0", "lb1", "lb2"},
		},
		{
			description:                "should clean up backend pool for local service when LB is not deleted",
			existingLB:                 sharedLB(),
			local:                      true,
			multiSLB:                   multiSLBConfig(),
			expectCreateOrUpdateLBName: "lb1",
			expectDeleteBPOnLB:         "lb1",
			expectDeleteBPName:         "default-test1",
			expectedLBNames:            []string{"lb0", "lb1", "lb2"},
		},
		{
			description:        "should skip backend pool cleanup for local service when LB is deleted",
			existingLB:         soloLB(),
			fipConfigs:         fipsToRemove,
			local:              true,
			multiSLB:           multiSLBConfig(),
			expectDeleteLBName: "lb1",
			expectedLBNames:    []string{"lb0", "lb2"},
		},
	} {
		tc := tc
		t.Run(tc.description, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			cloud := GetTestCloud(ctrl)
			cloud.LoadBalancerSKU = "Standard"

			if tc.local {
				tc.existingLB.Properties.BackendAddressPools = []*armnetwork.BackendAddressPool{
					{Name: ptr.To("kubernetes")},
					{Name: ptr.To("default-test1")},
				}
			}

			isMultiSLB := len(tc.multiSLB) > 0
			var existingLBs []*armnetwork.LoadBalancer
			if isMultiSLB {
				cloud.MultipleStandardLoadBalancerConfigurations = tc.multiSLB
				existingLBs = []*armnetwork.LoadBalancer{lb0, tc.existingLB, lb2}
			} else {
				existingLBs = []*armnetwork.LoadBalancer{tc.existingLB}
			}

			lbClient := cloud.NetworkClientFactory.GetLoadBalancerClient().(*mock_loadbalancerclient.MockInterface)
			if tc.expectDeleteLBName != "" {
				lbClient.EXPECT().Delete(gomock.Any(), gomock.Any(), tc.expectDeleteLBName).Return(tc.expectDeleteLBErr).Times(1)
			}
			if tc.expectCreateOrUpdateLBName != "" {
				lbClient.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), tc.expectCreateOrUpdateLBName, gomock.Any()).Return(nil, tc.expectCreateOrUpdateErr).Times(1)
			}

			bpClient := cloud.NetworkClientFactory.GetBackendAddressPoolClient().(*mock_backendaddresspoolclient.MockInterface)
			if tc.expectDeleteBPOnLB != "" {
				bpClient.EXPECT().Delete(gomock.Any(), gomock.Any(), tc.expectDeleteBPOnLB, tc.expectDeleteBPName).Return(tc.expectDeleteBPErr).Times(1)
			}
			// List is called by cleanupLocalServiceBackendPool via ListManagedLBs when
			// local + multi-SLB + LB not deleted.
			if tc.local && isMultiSLB && tc.expectDeleteLBName == "" && tc.expectedErrContains == "" {
				lbClient.EXPECT().List(gomock.Any(), gomock.Any()).Return(existingLBs, nil).Times(1)
			}

			mockPLSRepo := cloud.plsRepo.(*privatelinkservice.MockRepository)
			if tc.plsExists {
				realPLS := &armnetwork.PrivateLinkService{
					ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/privateLinkServices/pls1"),
					Name: ptr.To("pls1"),
					Properties: &armnetwork.PrivateLinkServiceProperties{
						LoadBalancerFrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
							{ID: ptr.To(fipID)},
						},
					},
				}
				mockPLSRepo.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(realPLS, nil).Times(1)
				mockPLSRepo.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(1)
			} else {
				notExistPLS := &armnetwork.PrivateLinkService{ID: ptr.To(consts.PrivateLinkServiceNotExistID)}
				mockPLSRepo.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(notExistPLS, nil).MaxTimes(1)
			}

			serviceFixture := k8sFx.Service().
				WithNamespace(metav1.NamespaceDefault).
				WithName("test1").
				WithUID("test1").
				WithIPFamilies(v1.IPv4Protocol).
				WithPorts(k8sFx.TCPPort(81))
			if tc.local {
				serviceFixture.WithExternalTrafficPolicy(v1.ServiceExternalTrafficPolicyLocal)
			}
			svc := serviceFixture.Build()

			lbs, deletedPLS, err := cloud.removeServiceFromLB(
				context.TODO(), tc.existingLB, existingLBs, testClusterName, &svc, []*v1.Node{}, tc.fipConfigs,
			)

			// Assert error.
			if tc.expectedErrContains != "" {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tc.expectedErrContains)
			} else {
				assert.NoError(t, err)
			}

			// Assert deletedPLS.
			assert.Equal(t, tc.expectedDeletedPLS, deletedPLS)

			// Assert LB list names and order.
			var gotNames []string
			for _, lb := range lbs {
				gotNames = append(gotNames, ptr.Deref(lb.Name, ""))
			}
			assert.Equal(t, tc.expectedLBNames, gotNames)

			// Assert ActiveServices on all successful non-PLS cases.
			if tc.expectedErrContains == "" && !tc.expectedDeletedPLS && isMultiSLB {
				for _, cfg := range cloud.MultipleStandardLoadBalancerConfigurations {
					if cfg.Name == "lb1" {
						assert.False(t, cfg.ActiveServices.Has("default/test1"),
							"test1 should be removed from ActiveServices")
						assert.True(t, cfg.ActiveServices.Has("default/other"),
							"other services should be preserved in ActiveServices")
					}
				}
			}
		})
	}
}
