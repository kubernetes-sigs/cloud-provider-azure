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
	"strconv"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v12"

	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"
	v1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	cloudprovider "k8s.io/cloud-provider"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/availabilitysetclient/mock_availabilitysetclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/interfaceclient/mock_interfaceclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/virtualmachineclient/mock_virtualmachineclient"
	azcache "sigs.k8s.io/cloud-provider-azure/pkg/cache"
	"sigs.k8s.io/cloud-provider-azure/pkg/consts"
	utilsets "sigs.k8s.io/cloud-provider-azure/pkg/util/sets"
)

const (
	networkResourceTenantID       = "networkResourceTenantID"
	networkResourceSubscriptionID = "networkResourceSubscriptionID"
	asID                          = "/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Compute/availabilitySets/myAvailabilitySet"
	primary                       = "primary"
)

func TestIsControlPlaneNode(t *testing.T) {
	if isControlPlaneNode(&v1.Node{}) {
		t.Errorf("Empty node should not be master!")
	}
	if isControlPlaneNode(&v1.Node{
		ObjectMeta: meta.ObjectMeta{
			Labels: map[string]string{
				consts.NodeLabelRole: "worker",
			},
		},
	}) {
		t.Errorf("Node labelled 'worker' should not be control plane!")
	}
	if !isControlPlaneNode(&v1.Node{
		ObjectMeta: meta.ObjectMeta{
			Labels: map[string]string{
				consts.NodeLabelRole: "master",
			},
		},
	}) {
		t.Errorf("Node with kubernetes.io/role: \"master\" label should be control plane!")
	}
	if !isControlPlaneNode(&v1.Node{
		ObjectMeta: meta.ObjectMeta{
			Labels: map[string]string{
				consts.MasterNodeRoleLabel: "",
			},
		},
	}) {
		t.Errorf("Node with node-role.kubernetes.io/master: \"\" label should be control plane!")
	}
	if !isControlPlaneNode(&v1.Node{
		ObjectMeta: meta.ObjectMeta{
			Labels: map[string]string{
				consts.ControlPlaneNodeRoleLabel: "",
			},
		},
	}) {
		t.Errorf("Node with node-role.kubernetes.io/control-plane: \"\" label should be control plane!")
	}
}

func TestGetLastSegment(t *testing.T) {
	tests := []struct {
		ID        string
		separator string
		expected  string
		expectErr bool
	}{
		{
			ID:        "",
			separator: "/",
			expected:  "",
			expectErr: true,
		},
		{
			ID:        "foo/",
			separator: "/",
			expected:  "",
			expectErr: true,
		},
		{
			ID:        "foo/bar",
			separator: "/",
			expected:  "bar",
			expectErr: false,
		},
		{
			ID:        "foo/bar/baz",
			separator: "/",
			expected:  "baz",
			expectErr: false,
		},
		{
			ID:        "k8s-agentpool-36841236-vmss_1",
			separator: "_",
			expected:  "1",
			expectErr: false,
		},
	}

	for _, test := range tests {
		s, e := getLastSegment(test.ID, test.separator)
		if test.expectErr && e == nil {
			t.Errorf("Expected err, but it was nil")
			continue
		}
		if !test.expectErr && e != nil {
			t.Errorf("Unexpected error: %v", e)
			continue
		}
		if s != test.expected {
			t.Errorf("expected: %s, got %s", test.expected, s)
		}
	}
}

func TestMapLoadBalancerNameToVMSet(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	az := GetTestCloud(ctrl)
	az.PrimaryAvailabilitySetName = primary

	cases := []struct {
		description   string
		lbName        string
		useStandardLB bool
		clusterName   string
		expectedVMSet string
	}{
		{
			description:   "default external LB should map to primary vmset",
			lbName:        "azure",
			clusterName:   "azure",
			expectedVMSet: primary,
		},
		{
			description:   "default internal LB should map to primary vmset",
			lbName:        "azure-internal",
			clusterName:   "azure",
			expectedVMSet: primary,
		},
		{
			description:   "non-default external LB should map to its own vmset",
			lbName:        "azuretest-internal",
			clusterName:   "azure",
			expectedVMSet: "azuretest",
		},
		{
			description:   "non-default internal LB should map to its own vmset",
			lbName:        "azuretest-internal",
			clusterName:   "azure",
			expectedVMSet: "azuretest",
		},
	}

	for _, c := range cases {
		if c.useStandardLB {
			az.LoadBalancerSKU = consts.LoadBalancerSKUStandard
		} else {
			az.LoadBalancerSKU = consts.LoadBalancerSKUBasic
		}
		vmset := az.mapLoadBalancerNameToVMSet(c.lbName, c.clusterName)
		assert.Equal(t, c.expectedVMSet, vmset, c.description)
	}
}

func TestGetLoadBalancingRuleName(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	az := GetTestCloud(ctrl)
	az.PrimaryAvailabilitySetName = primary

	svc := &v1.Service{
		ObjectMeta: meta.ObjectMeta{
			Annotations: map[string]string{},
			UID:         "257b9655-5137-4ad2-b091-ef3f07043ad3",
		},
		Spec: v1.ServiceSpec{
			IPFamilies: []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
		},
	}

	cases := []struct {
		description   string
		subnetName    string
		expected      string
		protocol      v1.Protocol
		isInternal    bool
		isIPv6        bool
		useStandardLB bool
		port          int32
	}{
		{
			description:   "internal lb should have subnet name on the rule name",
			subnetName:    "shortsubnet",
			isInternal:    true,
			useStandardLB: true,
			protocol:      v1.ProtocolTCP,
			port:          9000,
			expected:      "a257b965551374ad2b091ef3f07043ad-shortsubnet-TCP-9000",
		},
		{
			description:   "internal lb should have subnet name on the rule name IPv6",
			subnetName:    "shortsubnet",
			isInternal:    true,
			isIPv6:        true,
			useStandardLB: true,
			protocol:      v1.ProtocolTCP,
			port:          9000,
			expected:      "a257b965551374ad2b091ef3f07043ad-shortsubnet-TCP-9000-IPv6",
		},
		{
			description:   "internal standard lb should have subnet name on the rule name but truncated to 80 (-5) characters",
			subnetName:    "averylonnnngggnnnnnnnnnnnnnnnnnnnnnngggggggggggggggggggggggggggggggggggggsubet",
			isInternal:    true,
			useStandardLB: true,
			protocol:      v1.ProtocolTCP,
			port:          9000,
			expected:      "a257b965551374ad2b091ef3f07043ad-averylonnnngggnnnnnnnnnnnnnnnnnnn-TCP-9000",
		},
		{
			description:   "internal standard lb should have subnet name on the rule name but truncated to 80 (-5) characters IPv6",
			subnetName:    "averylonnnngggnnnnnnnnnnnnnnnnnnnnnngggggggggggggggggggggggggggggggggggggsubet",
			isInternal:    true,
			isIPv6:        true,
			useStandardLB: true,
			protocol:      v1.ProtocolTCP,
			port:          9000,
			expected:      "a257b965551374ad2b091ef3f07043ad-averylonnnngggnnnnnnnnnnnnnnnnnnn-TCP-9000-IPv6",
		},
		{
			description:   "internal basic lb should have subnet name on the rule name but truncated to 80 (-5) characters",
			subnetName:    "averylonnnngggnnnnnnnnnnnnnnnnnnnnnngggggggggggggggggggggggggggggggggggggsubet",
			isInternal:    true,
			useStandardLB: false,
			protocol:      v1.ProtocolTCP,
			port:          9000,
			expected:      "a257b965551374ad2b091ef3f07043ad-averylonnnngggnnnnnnnnnnnnnnnnnnn-TCP-9000",
		},
		{
			description:   "internal basic lb should have subnet name on the rule name but truncated to 80 (-5) characters IPv6",
			subnetName:    "averylonnnngggnnnnnnnnnnnnnnnnnnnnnngggggggggggggggggggggggggggggggggggggsubet",
			isInternal:    true,
			isIPv6:        true,
			useStandardLB: false,
			protocol:      v1.ProtocolTCP,
			port:          9000,
			expected:      "a257b965551374ad2b091ef3f07043ad-averylonnnngggnnnnnnnnnnnnnnnnnnn-TCP-9000-IPv6",
		},
		{
			description:   "external standard lb should not have subnet name on the rule name",
			subnetName:    "shortsubnet",
			isInternal:    false,
			useStandardLB: true,
			protocol:      v1.ProtocolTCP,
			port:          9000,
			expected:      "a257b965551374ad2b091ef3f07043ad-TCP-9000",
		},
		{
			description:   "external standard lb should not have subnet name on the rule name IPv6",
			subnetName:    "shortsubnet",
			isInternal:    false,
			isIPv6:        true,
			useStandardLB: true,
			protocol:      v1.ProtocolTCP,
			port:          9000,
			expected:      "a257b965551374ad2b091ef3f07043ad-TCP-9000-IPv6",
		},
		{
			description:   "external basic lb should not have subnet name on the rule name",
			subnetName:    "shortsubnet",
			isInternal:    false,
			useStandardLB: false,
			protocol:      v1.ProtocolTCP,
			port:          9000,
			expected:      "a257b965551374ad2b091ef3f07043ad-TCP-9000",
		},
		{
			description:   "external basic lb should not have subnet name on the rule name IPv6",
			subnetName:    "shortsubnet",
			isInternal:    false,
			isIPv6:        true,
			useStandardLB: false,
			protocol:      v1.ProtocolTCP,
			port:          9000,
			expected:      "a257b965551374ad2b091ef3f07043ad-TCP-9000-IPv6",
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

			loadbalancerRuleName := az.getLoadBalancerRuleName(svc, c.protocol, c.port, c.isIPv6)
			assert.Equal(t, c.expected, loadbalancerRuleName)
		})
	}
}

func TestGetloadbalancerHAmodeRuleName(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	az := GetTestCloud(ctrl)
	az.PrimaryAvailabilitySetName = primary

	svc := &v1.Service{
		ObjectMeta: meta.ObjectMeta{
			UID: "257b9655-5137-4ad2-b091-ef3f07043ad3",
			Annotations: map[string]string{
				consts.ServiceAnnotationLoadBalancerInternal:       "true",
				consts.ServiceAnnotationLoadBalancerInternalSubnet: "shortsubnet",
			},
		},
		Spec: v1.ServiceSpec{
			Ports: []v1.ServicePort{
				{
					Port:     9000,
					Protocol: v1.ProtocolTCP,
				},
			},
			IPFamilies: []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
		},
	}

	cases := []struct {
		description string
		expected    string
		isIPv6      bool
	}{
		{
			description: "IPv4",
			expected:    "a257b965551374ad2b091ef3f07043ad-shortsubnet-TCP-9000",
		},
		{
			description: "IPv6",
			isIPv6:      true,
			expected:    "a257b965551374ad2b091ef3f07043ad-shortsubnet-TCP-9000-IPv6",
		},
	}

	for _, c := range cases {
		t.Run(c.description, func(t *testing.T) {
			lbHAModeRuleName := az.getloadbalancerHAmodeRuleName(svc, c.isIPv6)
			assert.Equal(t, c.expected, lbHAModeRuleName)
		})
	}
}

func TestGetFrontendIPConfigID(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	az := GetTestCloud(ctrl)

	testGetLoadBalancerSubResourceID(t, az, az.getFrontendIPConfigID, az.getFrontendIPConfigIDWithRG, consts.FrontendIPConfigIDTemplate)
}

func TestGetBackendPoolID(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	az := GetTestCloud(ctrl)

	testGetLoadBalancerSubResourceID(t, az, az.getBackendPoolID, az.getBackendPoolIDWithRG, consts.BackendPoolIDTemplate)
}

func TestGetLoadBalancerProbeID(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	az := GetTestCloud(ctrl)

	testGetLoadBalancerSubResourceID(t, az, az.getLoadBalancerProbeID, az.getLoadBalancerProbeIDWithRG, consts.LoadBalancerProbeIDTemplate)
}

func testGetLoadBalancerSubResourceID(
	t *testing.T,
	az *Cloud,
	getLoadBalancerSubResourceID func(string, string) string,
	getLoadBalancerSubResourceIDWithRG func(string, string, string) string,
	expectedResourceIDTemplate string) {
	cases := []struct {
		description                         string
		useNetworkResourceInDifferentTenant bool
		useNetworkResourceInDifferentSub    bool
	}{
		{
			description:                         "resource id should contain NetworkResourceSubscriptionID when using network resources in different tenant and subscription",
			useNetworkResourceInDifferentTenant: true,
			useNetworkResourceInDifferentSub:    true,
		},
		{
			description:                         "resource id should contain NetworkResourceSubscriptionID when using network resources in different subscription",
			useNetworkResourceInDifferentTenant: false,
			useNetworkResourceInDifferentSub:    true,
		},
		{
			description:                         "resource id should contain SubscriptionID when not using network resources in different subscription",
			useNetworkResourceInDifferentTenant: false,
			useNetworkResourceInDifferentSub:    false,
		},
	}

	for _, c := range cases {
		t.Run(c.description, func(t *testing.T) {
			subscriptionID := az.SubscriptionID
			rgName := "rgName"
			lbName := "lbName"
			subResourceName := "subResourceName"
			az.ResourceGroup = rgName
			if c.useNetworkResourceInDifferentTenant {
				az.NetworkResourceTenantID = networkResourceTenantID
			} else {
				az.NetworkResourceTenantID = ""
			}
			if c.useNetworkResourceInDifferentSub {
				az.NetworkResourceSubscriptionID = networkResourceSubscriptionID
				subscriptionID = networkResourceSubscriptionID
			} else {
				az.NetworkResourceSubscriptionID = ""
			}
			expected := fmt.Sprintf(
				expectedResourceIDTemplate,
				subscriptionID,
				rgName,
				lbName,
				subResourceName)
			subResourceID := getLoadBalancerSubResourceID(lbName, subResourceName)
			assert.Equal(t, expected, subResourceID)
			subResourceIDWithRG := getLoadBalancerSubResourceIDWithRG(lbName, rgName, subResourceName)
			assert.Equal(t, expected, subResourceIDWithRG)
		})
	}
}

func TestGetBackendPoolIDs(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	az := GetTestCloud(ctrl)

	testGetLoadBalancerSubResourceIDs(t, az, az.getBackendPoolIDs, consts.BackendPoolIDTemplate)
}

func testGetLoadBalancerSubResourceIDs(
	t *testing.T,
	az *Cloud,
	getLoadBalancerSubResourceIDs func(string, string) map[bool]string,
	expectedResourceIDTemplate string) {
	clusterName := "azure"
	rgName := "rgName"

	cases := []struct {
		description                         string
		loadBalancerName                    string
		resourceGroupName                   string
		useNetworkResourceInDifferentTenant bool
		useNetworkResourceInDifferentSub    bool
	}{
		{
			description:                         "resource id should contain NetworkResourceSubscriptionID when using network resources in different tenant and subscription",
			loadBalancerName:                    "lbName",
			useNetworkResourceInDifferentTenant: true,
			useNetworkResourceInDifferentSub:    true,
		},
		{
			description:                         "resource id should contain NetworkResourceSubscriptionID when using network resources in different subscription",
			loadBalancerName:                    "lbName",
			useNetworkResourceInDifferentTenant: false,
			useNetworkResourceInDifferentSub:    true,
		},
		{
			description:                         "resource id should contain SubscriptionID when not using network resources in different subscription",
			loadBalancerName:                    "lbName",
			useNetworkResourceInDifferentTenant: false,
			useNetworkResourceInDifferentSub:    false,
		},
	}

	for _, c := range cases {
		t.Run(c.description, func(t *testing.T) {
			az.ResourceGroup = rgName
			subscriptionID := az.SubscriptionID
			if c.useNetworkResourceInDifferentTenant {
				az.NetworkResourceTenantID = networkResourceTenantID
			} else {
				az.NetworkResourceTenantID = ""
			}
			if c.useNetworkResourceInDifferentSub {
				az.NetworkResourceSubscriptionID = networkResourceSubscriptionID
				subscriptionID = networkResourceSubscriptionID
			} else {
				az.NetworkResourceSubscriptionID = ""
			}
			expectedV4 := fmt.Sprintf(
				expectedResourceIDTemplate,
				subscriptionID,
				rgName,
				c.loadBalancerName,
				clusterName)
			expectedV6 := fmt.Sprintf(
				expectedResourceIDTemplate,
				subscriptionID,
				rgName,
				c.loadBalancerName,
				clusterName) + "-" + consts.IPVersionIPv6String
			subResourceIDs := getLoadBalancerSubResourceIDs(clusterName, c.loadBalancerName)
			assert.Equal(t, expectedV4, subResourceIDs[false])
			assert.Equal(t, expectedV6, subResourceIDs[true])
		})
	}
}

func TestGetProtocolsFromKubernetesProtocol(t *testing.T) {
	testcases := []struct {
		Name                       string
		protocol                   v1.Protocol
		expectedTransportProto     *armnetwork.TransportProtocol
		expectedSecurityGroupProto *armnetwork.SecurityRuleProtocol
		expectedProbeProto         *armnetwork.ProbeProtocol
		nilProbeProto              bool
		expectedErrMsg             error
	}{
		{
			Name:                       "getProtocolsFromKubernetesProtocol should get TCP protocol",
			protocol:                   v1.ProtocolTCP,
			expectedTransportProto:     to.Ptr(armnetwork.TransportProtocolTCP),
			expectedSecurityGroupProto: to.Ptr(armnetwork.SecurityRuleProtocolTCP),
			expectedProbeProto:         to.Ptr(armnetwork.ProbeProtocolTCP),
		},
		{
			Name:                       "getProtocolsFromKubernetesProtocol should get UDP protocol",
			protocol:                   v1.ProtocolUDP,
			expectedTransportProto:     to.Ptr(armnetwork.TransportProtocolUDP),
			expectedSecurityGroupProto: to.Ptr(armnetwork.SecurityRuleProtocolUDP),
			nilProbeProto:              true,
		},
		{
			Name:                       "getProtocolsFromKubernetesProtocol should get SCTP protocol",
			protocol:                   v1.ProtocolSCTP,
			expectedTransportProto:     to.Ptr(armnetwork.TransportProtocolAll),
			expectedSecurityGroupProto: to.Ptr(armnetwork.SecurityRuleProtocolAsterisk),
			nilProbeProto:              true,
		},
		{
			Name:           "getProtocolsFromKubernetesProtocol should report error",
			protocol:       v1.Protocol("ICMP"),
			expectedErrMsg: fmt.Errorf("only TCP, UDP and SCTP are supported for Azure LoadBalancers"),
			nilProbeProto:  true,
		},
	}

	for _, test := range testcases {
		test := test
		t.Run(test.Name, func(t *testing.T) {
			transportProto, securityGroupProto, probeProto, err := getProtocolsFromKubernetesProtocol(test.protocol)
			if test.expectedTransportProto != nil {
				assert.Equal(t, *test.expectedTransportProto, *transportProto, test.Name)
			}
			if test.expectedSecurityGroupProto != nil {
				assert.Equal(t, *test.expectedSecurityGroupProto, *securityGroupProto, test.Name)
			}
			if test.nilProbeProto {
				assert.Nil(t, probeProto, test.Name)
			} else {
				assert.Equal(t, *test.expectedProbeProto, *probeProto, test.Name)
			}
			assert.Equal(t, test.expectedErrMsg, err, test.Name)
		})
	}
}

func TestGetStandardVMPrimaryInterfaceID(t *testing.T) {
	testcases := []struct {
		name           string
		vm             *armcompute.VirtualMachine
		expectedNicID  string
		expectedErrMsg error
	}{
		{
			name:          "GetPrimaryInterfaceID should get the only NIC ID",
			vm:            buildDefaultTestVirtualMachine("", []string{"/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/nic"}),
			expectedNicID: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/nic",
		},
		{
			name: "GetPrimaryInterfaceID should get primary NIC ID",
			vm: &armcompute.VirtualMachine{
				Name: ptr.To("vm2"),
				Properties: &armcompute.VirtualMachineProperties{
					NetworkProfile: &armcompute.NetworkProfile{
						NetworkInterfaces: []*armcompute.NetworkInterfaceReference{
							{
								Properties: &armcompute.NetworkInterfaceReferenceProperties{
									Primary: ptr.To(true),
								},
								ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/nic1"),
							},
							{
								Properties: &armcompute.NetworkInterfaceReferenceProperties{
									Primary: ptr.To(false),
								},
								ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/nic2"),
							},
						},
					},
				},
			},
			expectedNicID: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/nic1",
		},
		{
			name: "GetPrimaryInterfaceID should report error if node don't have primary NIC",
			vm: &armcompute.VirtualMachine{
				Name: ptr.To("vm3"),
				Properties: &armcompute.VirtualMachineProperties{
					NetworkProfile: &armcompute.NetworkProfile{
						NetworkInterfaces: []*armcompute.NetworkInterfaceReference{
							{
								Properties: &armcompute.NetworkInterfaceReferenceProperties{
									Primary: ptr.To(false),
								},
								ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/nic1"),
							},
							{
								Properties: &armcompute.NetworkInterfaceReferenceProperties{
									Primary: ptr.To(false),
								},
								ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/nic2"),
							},
						},
					},
				},
			},
			expectedErrMsg: fmt.Errorf("failed to find a primary nic for the vm. vmname=%q", "vm3"),
		},
	}

	for _, test := range testcases {
		primaryNicID, err := getPrimaryInterfaceID(test.vm)
		assert.Equal(t, test.expectedNicID, primaryNicID, test.name)
		assert.Equal(t, test.expectedErrMsg, err, test.name)
	}
}

func TestGetPrimaryIPConfig(t *testing.T) {
	testcases := []struct {
		name             string
		nic              *armnetwork.Interface
		expectedIPConfig *armnetwork.InterfaceIPConfiguration
		expectedErrMsg   error
	}{

		{
			name: "GetPrimaryIPConfig should get the only IP configuration",
			nic: &armnetwork.Interface{
				Name: ptr.To("nic"),
				Properties: &armnetwork.InterfacePropertiesFormat{
					IPConfigurations: []*armnetwork.InterfaceIPConfiguration{
						{
							Name: ptr.To("ipconfig1"),
						},
					},
				},
			},
			expectedIPConfig: &armnetwork.InterfaceIPConfiguration{
				Name: ptr.To("ipconfig1"),
			},
		},
		{
			name: "GetPrimaryIPConfig should get the primary IP configuration",
			nic: &armnetwork.Interface{
				Name: ptr.To("nic"),
				Properties: &armnetwork.InterfacePropertiesFormat{
					IPConfigurations: []*armnetwork.InterfaceIPConfiguration{
						{
							Name: ptr.To("ipconfig1"),
							Properties: &armnetwork.InterfaceIPConfigurationPropertiesFormat{
								Primary: ptr.To(true),
							},
						},
						{
							Name: ptr.To("ipconfig2"),
							Properties: &armnetwork.InterfaceIPConfigurationPropertiesFormat{
								Primary: ptr.To(false),
							},
						},
					},
				},
			},
			expectedIPConfig: &armnetwork.InterfaceIPConfiguration{
				Name: ptr.To("ipconfig1"),
				Properties: &armnetwork.InterfaceIPConfigurationPropertiesFormat{
					Primary: ptr.To(true),
				},
			},
		},
		{
			name: "GetPrimaryIPConfig should report error if nic don't have IP configuration",
			nic: &armnetwork.Interface{
				Name:       ptr.To("nic"),
				Properties: &armnetwork.InterfacePropertiesFormat{},
			},
			expectedErrMsg: fmt.Errorf("nic.Properties.IPConfigurations for nic (nicname=%q) is nil", "nic"),
		},
		{
			name: "GetPrimaryIPConfig should report error if node has more than one IP configuration and don't have primary IP configuration",
			nic: &armnetwork.Interface{
				Name: ptr.To("nic"),
				Properties: &armnetwork.InterfacePropertiesFormat{
					IPConfigurations: []*armnetwork.InterfaceIPConfiguration{
						{
							Name: ptr.To("ipconfig1"),
							Properties: &armnetwork.InterfaceIPConfigurationPropertiesFormat{
								Primary: ptr.To(false),
							},
						},
						{
							Name: ptr.To("ipconfig2"),
							Properties: &armnetwork.InterfaceIPConfigurationPropertiesFormat{
								Primary: ptr.To(false),
							},
						},
					},
				},
			},
			expectedErrMsg: fmt.Errorf("failed to determine the primary ipconfig. nicname=%q", "nic"),
		},
	}

	for _, test := range testcases {
		primaryIPConfig, err := getPrimaryIPConfig(test.nic)
		assert.Equal(t, test.expectedIPConfig, primaryIPConfig, test.name)
		assert.Equal(t, test.expectedErrMsg, err, test.name)
	}
}

func TestGetIPConfigByIPFamily(t *testing.T) {
	ipv4IPconfig := &armnetwork.InterfaceIPConfiguration{
		Name: ptr.To("ipconfig1"),
		Properties: &armnetwork.InterfaceIPConfigurationPropertiesFormat{
			PrivateIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
			PrivateIPAddress:        ptr.To("10.10.0.12"),
		},
	}
	ipv6IPconfig := &armnetwork.InterfaceIPConfiguration{
		Name: ptr.To("ipconfig2"),
		Properties: &armnetwork.InterfaceIPConfigurationPropertiesFormat{
			PrivateIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv6),
			PrivateIPAddress:        ptr.To("1111:11111:00:00:1111:1111:000:111"),
		},
	}
	testNic := &armnetwork.Interface{
		Name: ptr.To("nic"),
		Properties: &armnetwork.InterfacePropertiesFormat{
			IPConfigurations: []*armnetwork.InterfaceIPConfiguration{ipv4IPconfig, ipv6IPconfig},
		},
	}
	testcases := []struct {
		name             string
		nic              *armnetwork.Interface
		expectedIPConfig *armnetwork.InterfaceIPConfiguration
		IPv6             bool
		expectedErrMsg   error
	}{
		{
			name:             "GetIPConfigByIPFamily should get the IPv6 IP configuration if IPv6 is false",
			nic:              testNic,
			expectedIPConfig: ipv4IPconfig,
		},
		{
			name:             "GetIPConfigByIPFamily should get the IPv4 IP configuration if IPv6 is true",
			nic:              testNic,
			IPv6:             true,
			expectedIPConfig: ipv6IPconfig,
		},
		{
			name: "GetIPConfigByIPFamily should report error if nic don't have IP configuration",
			nic: &armnetwork.Interface{
				Name:       ptr.To("nic"),
				Properties: &armnetwork.InterfacePropertiesFormat{},
			},
			expectedErrMsg: fmt.Errorf("nic.Properties.IPConfigurations for nic (nicname=%q) is nil", "nic"),
		},
		{
			name: "GetIPConfigByIPFamily should report error if nic don't have IPv6 configuration when IPv6 is true",
			nic: &armnetwork.Interface{
				Name: ptr.To("nic"),
				Properties: &armnetwork.InterfacePropertiesFormat{
					IPConfigurations: []*armnetwork.InterfaceIPConfiguration{ipv4IPconfig},
				},
			},
			IPv6:           true,
			expectedErrMsg: fmt.Errorf("failed to determine the ipconfig(IPv6=%v). nicname=%q", true, "nic"),
		},
		{
			name: "GetIPConfigByIPFamily should report error if nic don't have PrivateIPAddress",
			nic: &armnetwork.Interface{
				Name: ptr.To("nic"),
				Properties: &armnetwork.InterfacePropertiesFormat{
					IPConfigurations: []*armnetwork.InterfaceIPConfiguration{
						{
							Name: ptr.To("ipconfig1"),
							Properties: &armnetwork.InterfaceIPConfigurationPropertiesFormat{
								PrivateIPAddressVersion: to.Ptr(armnetwork.IPVersionIPv4),
							},
						},
					},
				},
			},
			expectedErrMsg: fmt.Errorf("failed to determine the ipconfig(IPv6=%v). nicname=%q", false, "nic"),
		},
	}

	for _, test := range testcases {
		ipConfig, err := getIPConfigByIPFamily(test.nic, test.IPv6)
		assert.Equal(t, test.expectedIPConfig, ipConfig, test.name)
		assert.Equal(t, test.expectedErrMsg, err, test.name)
	}
}

func TestGetBackendPoolName(t *testing.T) {
	testcases := []struct {
		name             string
		service          v1.Service
		clusterName      string
		expectedPoolName string
		isIPv6           bool
	}{
		{
			name:             "GetBackendPoolName should return <clusterName>-IPv6",
			service:          getTestService("test1", v1.ProtocolTCP, nil, true, 80),
			clusterName:      "azure",
			expectedPoolName: "azure-IPv6",
			isIPv6:           true,
		},
		{
			name:             "GetBackendPoolName should return <clusterName>",
			service:          getTestService("test1", v1.ProtocolTCP, nil, false, 80),
			clusterName:      "azure",
			expectedPoolName: "azure",
			isIPv6:           false,
		},
	}
	for _, test := range testcases {
		backPoolName := getBackendPoolName(test.clusterName, test.isIPv6)
		assert.Equal(t, test.expectedPoolName, backPoolName, test.name)
	}
}

func TestGetBackendPoolNames(t *testing.T) {
	testcases := []struct {
		name              string
		service           v1.Service
		clusterName       string
		expectedPoolNames map[bool]string
	}{
		{
			name:              "GetBackendPoolNames should return 2 backend pool names",
			service:           getTestService("test1", v1.ProtocolTCP, nil, true, 80),
			clusterName:       "azure",
			expectedPoolNames: map[bool]string{consts.IPVersionIPv4: "azure", consts.IPVersionIPv6: "azure-IPv6"},
		},
	}
	for _, test := range testcases {
		backPoolNames := getBackendPoolNames(test.clusterName)
		assert.Equal(t, test.expectedPoolNames, backPoolNames)
	}
}

func TestIsBackendPoolIPv6(t *testing.T) {
	testcases := []struct {
		name           string
		expectedIsIPv6 bool
	}{
		{"bp-IPv6", true},
		{"bp-IPv4", false},
		{"bp", false},
		{"bp-ipv6", true},
	}
	for _, test := range testcases {
		isIPv6 := isBackendPoolIPv6(test.name)
		assert.Equal(t, test.expectedIsIPv6, isIPv6)

		isIPv6ManagedResource := managedResourceHasIPv6Suffix(test.name)
		assert.Equal(t, test.expectedIsIPv6, isIPv6ManagedResource)
	}
}

func TestGetStandardInstanceIDByNodeName(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	cloud := GetTestCloud(ctrl)

	expectedVM := &armcompute.VirtualMachine{
		Name: ptr.To("vm1"),
		ID:   ptr.To("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/vm1"),
	}
	invalidResouceID := "/subscriptions/subscription/resourceGroups/rg/Microsoft.Compute/virtualMachines/vm4"
	testcases := []struct {
		name           string
		nodeName       string
		expectedID     string
		expectedErrMsg error
	}{
		{
			name:       "GetInstanceIDByNodeName should get instanceID as expected",
			nodeName:   "vm1",
			expectedID: "/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/vm1",
		},
		{
			name:           "GetInstanceIDByNodeName should report error if node don't exist",
			nodeName:       "vm2",
			expectedErrMsg: fmt.Errorf("instance not found"),
		},
		{
			name:           "GetInstanceIDByNodeName should report error if Error encountered when invoke mockVMClient.Get",
			nodeName:       "vm3",
			expectedErrMsg: fmt.Errorf("VMGet error"),
		},
		{
			name:           "GetInstanceIDByNodeName should report error if ResourceID is invalid",
			nodeName:       "vm4",
			expectedErrMsg: fmt.Errorf("%q isn't in Azure resource ID format %q", invalidResouceID, azureResourceGroupNameRE.String()),
		},
	}
	for _, test := range testcases {
		mockVMClient := cloud.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
		mockVMClient.EXPECT().Get(gomock.Any(), cloud.ResourceGroup, "vm1", gomock.Any()).Return(expectedVM, nil).AnyTimes()
		mockVMClient.EXPECT().Get(gomock.Any(), cloud.ResourceGroup, "vm2", gomock.Any()).Return(&armcompute.VirtualMachine{}, &azcore.ResponseError{StatusCode: http.StatusNotFound, ErrorCode: cloudprovider.InstanceNotFound.Error()}).AnyTimes()
		mockVMClient.EXPECT().Get(gomock.Any(), cloud.ResourceGroup, "vm3", gomock.Any()).Return(&armcompute.VirtualMachine{}, &azcore.ResponseError{
			StatusCode: http.StatusInternalServerError,
			ErrorCode:  "VMGet error",
		}).AnyTimes()
		mockVMClient.EXPECT().Get(gomock.Any(), cloud.ResourceGroup, "vm4", gomock.Any()).Return(&armcompute.VirtualMachine{
			Name: ptr.To("vm4"),
			ID:   ptr.To(invalidResouceID),
		}, nil).AnyTimes()

		instanceID, err := cloud.VMSet.GetInstanceIDByNodeName(context.Background(), test.nodeName)
		if test.expectedErrMsg != nil {
			assert.Contains(t, err.Error(), test.expectedErrMsg.Error(), test.name)
		}
		assert.Equal(t, test.expectedID, instanceID, test.name)
	}
}

func TestGetStandardVMPowerStatusByNodeName(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	cloud := GetTestCloud(ctrl)

	testcases := []struct {
		name           string
		nodeName       string
		vm             *armcompute.VirtualMachine
		expectedStatus string
		getErr         error
		expectedErrMsg error
	}{
		{
			name:     "GetPowerStatusByNodeName should report error if node don't exist",
			nodeName: "vm1",
			vm:       &armcompute.VirtualMachine{},
			getErr: &azcore.ResponseError{
				StatusCode: http.StatusNotFound,
				ErrorCode:  cloudprovider.InstanceNotFound.Error(),
			},
			expectedErrMsg: fmt.Errorf("instance not found"),
		},
		{
			name:     "GetPowerStatusByNodeName should get power status as expected",
			nodeName: "vm2",
			vm: &armcompute.VirtualMachine{
				Name: ptr.To("vm2"),
				Properties: &armcompute.VirtualMachineProperties{
					ProvisioningState: ptr.To("Succeeded"),
					InstanceView: &armcompute.VirtualMachineInstanceView{
						Statuses: []*armcompute.InstanceViewStatus{
							{
								Code: ptr.To("PowerState/Running"),
							},
						},
					},
				},
			},
			expectedStatus: "Running",
		},
		{
			name:     "GetPowerStatusByNodeName should get vmPowerStateUnknown if vm.Properties.InstanceView is nil",
			nodeName: "vm3",
			vm: &armcompute.VirtualMachine{
				Name: ptr.To("vm3"),
				Properties: &armcompute.VirtualMachineProperties{
					ProvisioningState: ptr.To("Succeeded"),
				},
			},
			expectedStatus: consts.VMPowerStateUnknown,
		},
		{
			name:     "GetPowerStatusByNodeName should get vmPowerStateUnknown if vm.Properties.InstanceView.statuses is nil",
			nodeName: "vm4",
			vm: &armcompute.VirtualMachine{
				Name: ptr.To("vm4"),
				Properties: &armcompute.VirtualMachineProperties{
					ProvisioningState: ptr.To("Succeeded"),
					InstanceView:      &armcompute.VirtualMachineInstanceView{},
				},
			},
			expectedStatus: consts.VMPowerStateUnknown,
		},
	}
	for _, test := range testcases {
		mockVMClient := cloud.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
		mockVMClient.EXPECT().Get(gomock.Any(), cloud.ResourceGroup, test.nodeName, gomock.Any()).Return(test.vm, test.getErr).AnyTimes()

		powerState, err := cloud.VMSet.GetPowerStatusByNodeName(context.TODO(), test.nodeName)
		assert.Equal(t, test.expectedErrMsg, err, test.name)
		assert.Equal(t, test.expectedStatus, powerState, test.name)
	}
}

func TestGetStandardVMProvisioningStateByNodeName(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	cloud := GetTestCloud(ctrl)

	testcases := []struct {
		name                      string
		nodeName                  string
		vm                        *armcompute.VirtualMachine
		expectedProvisioningState string
		getErr                    error
		expectedErrMsg            error
	}{
		{
			name:     "GetProvisioningStateByNodeName should report error if node don't exist",
			nodeName: "vm1",
			vm:       &armcompute.VirtualMachine{},
			getErr: &azcore.ResponseError{
				StatusCode: http.StatusNotFound,
				ErrorCode:  cloudprovider.InstanceNotFound.Error(),
			},
			expectedErrMsg: fmt.Errorf("instance not found"),
		},
		{
			name:     "GetProvisioningStateByNodeName should return Succeeded for running VM",
			nodeName: "vm2",
			vm: &armcompute.VirtualMachine{
				Name: ptr.To("vm2"),
				Properties: &armcompute.VirtualMachineProperties{
					ProvisioningState: ptr.To("Succeeded"),
					InstanceView: &armcompute.VirtualMachineInstanceView{
						Statuses: []*armcompute.InstanceViewStatus{
							{
								Code: ptr.To("PowerState/Running"),
							},
						},
					},
				},
			},
			expectedProvisioningState: "Succeeded",
		},
		{
			name:     "GetProvisioningStateByNodeName should return empty string when vm.ProvisioningState is nil",
			nodeName: "vm3",
			vm: &armcompute.VirtualMachine{
				Name: ptr.To("vm3"),
				Properties: &armcompute.VirtualMachineProperties{
					ProvisioningState: nil,
				},
			},
			expectedProvisioningState: "",
		},
	}
	for _, test := range testcases {
		mockVMClient := cloud.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
		mockVMClient.EXPECT().Get(gomock.Any(), cloud.ResourceGroup, test.nodeName, gomock.Any()).Return(test.vm, test.getErr).AnyTimes()

		provisioningState, err := cloud.VMSet.GetProvisioningStateByNodeName(context.TODO(), test.nodeName)
		assert.Equal(t, test.expectedErrMsg, err, test.name)
		assert.Equal(t, test.expectedProvisioningState, provisioningState, test.name)
	}
}

func TestGetStandardVMZoneByNodeName(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	cloud := GetTestCloud(ctrl)

	var faultDomain int32 = 3
	testcases := []struct {
		name           string
		nodeName       string
		vm             *armcompute.VirtualMachine
		expectedZone   cloudprovider.Zone
		getErr         error
		expectedErrMsg error
	}{
		{
			name:     "GetZoneByNodeName should report error if node don't exist",
			nodeName: "vm1",
			vm:       &armcompute.VirtualMachine{},
			getErr: &azcore.ResponseError{
				StatusCode: http.StatusNotFound,
				ErrorCode:  cloudprovider.InstanceNotFound.Error(),
			},
			expectedErrMsg: fmt.Errorf("instance not found"),
		},
		{
			name:     "GetZoneByNodeName should get zone as expected",
			nodeName: "vm2",
			vm: &armcompute.VirtualMachine{
				Name:     ptr.To("vm2"),
				Location: ptr.To("EASTUS"),
				Zones:    to.SliceOfPtrs("2"),
				Properties: &armcompute.VirtualMachineProperties{
					InstanceView: &armcompute.VirtualMachineInstanceView{
						PlatformFaultDomain: &faultDomain,
					},
				},
			},
			expectedZone: cloudprovider.Zone{
				FailureDomain: "eastus-2",
				Region:        "eastus",
			},
		},
		{
			name:     "GetZoneByNodeName should return empty FailureDomain if zone is not used for node",
			nodeName: "vm3",
			vm: &armcompute.VirtualMachine{
				Name:     ptr.To("vm3"),
				Location: ptr.To("EASTUS"),
				Properties: &armcompute.VirtualMachineProperties{
					InstanceView: &armcompute.VirtualMachineInstanceView{
						PlatformFaultDomain: &faultDomain,
					},
				},
			},
			expectedZone: cloudprovider.Zone{
				FailureDomain: "",
				Region:        "eastus",
			},
		},
		{
			name:     "GetZoneByNodeName should report error if zones is invalid",
			nodeName: "vm4",
			vm: &armcompute.VirtualMachine{
				Name:     ptr.To("vm4"),
				Location: ptr.To("EASTUS"),
				Zones:    to.SliceOfPtrs("a"),
				Properties: &armcompute.VirtualMachineProperties{
					InstanceView: &armcompute.VirtualMachineInstanceView{
						PlatformFaultDomain: &faultDomain,
					},
				},
			},
			expectedErrMsg: fmt.Errorf("failed to parse zone %q: strconv.Atoi: parsing %q: invalid syntax", []string{"a"}, "a"),
		},
		{
			name:     "GetZoneByNodeName should set empty FailureDomain if no zones are found",
			nodeName: "vm5",
			vm: &armcompute.VirtualMachine{
				Name:     ptr.To("vm5"),
				Location: ptr.To("HybridEnvironment"),
				Zones:    []*string{},
				Properties: &armcompute.VirtualMachineProperties{
					InstanceView: nil, // can be nil on Azure Stack
				},
			},
			expectedZone: cloudprovider.Zone{
				FailureDomain: "",
				Region:        "hybridenvironment",
			},
		},
	}
	for _, test := range testcases {
		mockVMClient := cloud.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
		mockVMClient.EXPECT().Get(gomock.Any(), cloud.ResourceGroup, test.nodeName, gomock.Any()).Return(test.vm, test.getErr).AnyTimes()

		zone, err := cloud.VMSet.GetZoneByNodeName(context.TODO(), test.nodeName)
		if test.expectedErrMsg != nil {
			assert.EqualError(t, test.expectedErrMsg, err.Error(), test.name)
		}
		assert.Equal(t, test.expectedZone, zone, test.name)
	}
}

func TestGetStandardVMPlatformFaultDomainByNodeName(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	cloud := GetTestCloud(ctrl)
	faultDomain := int32(3)
	testcases := []struct {
		name           string
		nodeName       string
		vm             *armcompute.VirtualMachine
		getErr         error
		expectedFD     string
		expectedErrMsg error
	}{
		{
			name:     "GetPlatformFaultDomainByNodeName should return fault domain from instance view",
			nodeName: "vm1",
			vm: &armcompute.VirtualMachine{
				Name: ptr.To("vm1"),
				Properties: &armcompute.VirtualMachineProperties{
					InstanceView: &armcompute.VirtualMachineInstanceView{
						PlatformFaultDomain: &faultDomain,
					},
				},
			},
			expectedFD: "3",
		},
		{
			name:     "GetPlatformFaultDomainByNodeName should default to 0 if instance view is nil",
			nodeName: "vm2",
			vm: &armcompute.VirtualMachine{
				Name: ptr.To("vm2"),
				Properties: &armcompute.VirtualMachineProperties{
					InstanceView: nil,
				},
			},
			expectedFD: "0",
		},
		{
			name:           "GetPlatformFaultDomainByNodeName should return error when getting VM fails",
			nodeName:       "vm3",
			getErr:         fmt.Errorf("failed to get vm"),
			expectedErrMsg: fmt.Errorf("failed to get vm"),
		},
	}
	for _, test := range testcases {
		mockVMClient := cloud.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
		mockVMClient.EXPECT().Get(gomock.Any(), cloud.ResourceGroup, test.nodeName, gomock.Any()).Return(test.vm, test.getErr)

		fd, err := cloud.VMSet.GetPlatformFaultDomainByNodeName(context.TODO(), test.nodeName)
		if test.expectedErrMsg != nil {
			assert.EqualError(t, test.expectedErrMsg, err.Error(), test.name)
		} else {
			assert.NoError(t, err, test.name)
			assert.Equal(t, test.expectedFD, fd, test.name)
		}
	}
}

func TestGetStandardVMSetNames(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	testVM := &armcompute.VirtualMachine{
		Name: ptr.To("vm1"),
		Properties: &armcompute.VirtualMachineProperties{
			AvailabilitySet: &armcompute.SubResource{ID: ptr.To(asID)},
		},
	}
	testVMWithoutAS := &armcompute.VirtualMachine{
		Name:       ptr.To("vm2"),
		Properties: &armcompute.VirtualMachineProperties{},
	}
	testCases := []struct {
		name               string
		vm                 []*armcompute.VirtualMachine
		service            *v1.Service
		nodes              []*v1.Node
		usingSingleSLBS    bool
		expectedVMSetNames []*string
		expectedErrMsg     error
	}{
		{
			name:               "GetVMSetNames should return the primary vm set name if the service has no mode annotation",
			vm:                 []*armcompute.VirtualMachine{testVM},
			service:            &v1.Service{},
			expectedVMSetNames: to.SliceOfPtrs("as"),
		},
		{
			name: "GetVMSetNames should return the primary vm set name when using the single SLB",
			vm:   []*armcompute.VirtualMachine{testVM},
			service: &v1.Service{
				ObjectMeta: meta.ObjectMeta{Annotations: map[string]string{consts.ServiceAnnotationLoadBalancerMode: consts.ServiceAnnotationLoadBalancerAutoModeValue}},
			},
			usingSingleSLBS:    true,
			expectedVMSetNames: to.SliceOfPtrs("as"),
		},
		{
			name: "GetVMSetNames should return the correct as names if the service has auto mode annotation",
			vm:   []*armcompute.VirtualMachine{testVM},
			service: &v1.Service{
				ObjectMeta: meta.ObjectMeta{Annotations: map[string]string{consts.ServiceAnnotationLoadBalancerMode: consts.ServiceAnnotationLoadBalancerAutoModeValue}},
			},
			nodes: []*v1.Node{
				{
					ObjectMeta: meta.ObjectMeta{
						Name: "vm1",
					},
				},
			},
			expectedVMSetNames: to.SliceOfPtrs("myavailabilityset"),
		},
		{
			name: "GetVMSetNames should return the correct as names if node don't have availability set",
			vm:   []*armcompute.VirtualMachine{testVMWithoutAS},
			service: &v1.Service{
				ObjectMeta: meta.ObjectMeta{Annotations: map[string]string{consts.ServiceAnnotationLoadBalancerMode: consts.ServiceAnnotationLoadBalancerAutoModeValue}},
			},
			nodes: []*v1.Node{
				{
					ObjectMeta: meta.ObjectMeta{
						Name: "vm2",
					},
				},
			},
			expectedErrMsg: errors.New("no availability sets found for nodes, node count(1)"),
		},
		{
			name: "GetVMSetNames should report the error if there's no such availability set",
			vm:   []*armcompute.VirtualMachine{testVM},
			service: &v1.Service{
				ObjectMeta: meta.ObjectMeta{Annotations: map[string]string{consts.ServiceAnnotationLoadBalancerMode: "vm2"}},
			},
			nodes: []*v1.Node{
				{
					ObjectMeta: meta.ObjectMeta{
						Name: "vm1",
					},
				},
			},
			expectedErrMsg: fmt.Errorf("availability set (vm2) - not found"),
		},
		{
			name: "GetVMSetNames should return the correct node name",
			vm:   []*armcompute.VirtualMachine{testVM},
			service: &v1.Service{
				ObjectMeta: meta.ObjectMeta{Annotations: map[string]string{consts.ServiceAnnotationLoadBalancerMode: "myAvailabilitySet"}},
			},
			nodes: []*v1.Node{
				{
					ObjectMeta: meta.ObjectMeta{
						Name: "vm1",
					},
				},
			},
			expectedVMSetNames: to.SliceOfPtrs("myAvailabilitySet"),
		},
	}

	for _, test := range testCases {
		cloud := GetTestCloud(ctrl)
		if test.usingSingleSLBS {
			cloud.LoadBalancerSKU = consts.LoadBalancerSKUStandard
		}
		mockVMClient := cloud.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
		mockVMClient.EXPECT().List(gomock.Any(), cloud.ResourceGroup).Return(test.vm, nil).AnyTimes()

		vmSetNames, err := cloud.VMSet.GetVMSetNames(context.TODO(), test.service, test.nodes)
		assert.Equal(t, test.expectedErrMsg, err, test.name)
		assert.Equal(t, test.expectedVMSetNames, vmSetNames, test.name)
	}
}

func TestExtractResourceGroupByNicID(t *testing.T) {
	testCases := []struct {
		name           string
		nicID          string
		expectedRG     string
		expectedErrMsg error
	}{
		{
			name:       "ExtractResourceGroupByNicID should return correct resource group",
			nicID:      "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/nic",
			expectedRG: "rg",
		},
		{
			name:           "ExtractResourceGroupByNicID should report error if nicID is invalid",
			nicID:          "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/networkInterfaces/nic",
			expectedErrMsg: fmt.Errorf("error of extracting resourceGroup from nicID %q", "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/networkInterfaces/nic"),
		},
	}

	for _, test := range testCases {
		rgName, err := extractResourceGroupByNicID(test.nicID)
		assert.Equal(t, test.expectedErrMsg, err, test.name)
		assert.Equal(t, test.expectedRG, rgName, test.name)
	}
}

func TestStandardEnsureHostInPool(t *testing.T) {

	availabilitySetID := asID
	backendAddressPoolID := "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/backendAddressPools/backendpool-1"

	testCases := []struct {
		name              string
		service           *v1.Service
		nodeName          types.NodeName
		backendPoolID     string
		nicName           string
		nicID             string
		nicGetErr         error
		vmSetName         string
		nicProvisionState *armnetwork.ProvisioningState
		isStandardLB      bool
		expectedErrMsg    error
	}{
		{
			name:      "EnsureHostInPool should return nil if node is not in VMSet",
			service:   &v1.Service{},
			nodeName:  "vm1",
			nicName:   "nic1",
			nicID:     "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/nic1",
			vmSetName: "availabilityset-1",
		},
		{
			name:           "EnsureHostInPool should report error if last segment of nicID is nil",
			service:        &v1.Service{},
			nodeName:       "vm2",
			nicName:        "nic2",
			nicID:          "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/",
			vmSetName:      "availabilityset-1",
			expectedErrMsg: fmt.Errorf("resource name was missing from identifier"),
		},
		{
			name:          "EnsureHostInPool should return the 404 from the primary NIC lookup",
			service:       &v1.Service{},
			nodeName:      "vm4",
			backendPoolID: backendAddressPoolID,
			nicName:       "nic4",
			nicID:         "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/nic4",
			nicGetErr:     &azcore.ResponseError{StatusCode: http.StatusNotFound},
			vmSetName:     "myAvailabilitySet",
			isStandardLB:  true,
		},
		{
			name:              "EnsureHostInPool should return nil if node's provisioning state is Failed",
			service:           &v1.Service{},
			nodeName:          "vm3",
			nicName:           "nic3",
			nicID:             "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/nic3",
			nicProvisionState: to.Ptr(armnetwork.ProvisioningStateFailed),
			vmSetName:         "myAvailabilitySet",
		},
		{
			name:          "EnsureHostInPool should return nil if there is matched backend pool",
			service:       &v1.Service{},
			backendPoolID: backendAddressPoolID,
			nodeName:      "vm5",
			nicName:       "nic5",
			nicID:         "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/nic5",
			vmSetName:     "myAvailabilitySet",
		},
		{
			name:          "EnsureHostInPool should return nil if there isn't matched backend pool",
			service:       &v1.Service{},
			backendPoolID: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/backendAddressPools/backendpool-2",
			nodeName:      "vm6",
			nicName:       "nic6",
			nicID:         "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/nic6",
			vmSetName:     "myAvailabilitySet",
		},
		{
			name:          "EnsureHostInPool should return nil if BackendPool is not on same LB",
			service:       &v1.Service{},
			isStandardLB:  true,
			backendPoolID: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb2-internal/backendAddressPools/backendpool-3",
			nodeName:      "vm7",
			nicName:       "nic7",
			nicID:         "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/nic7",
			vmSetName:     "myAvailabilitySet",
		},
		{
			name:           "EnsureHostInPool should report error if the format of backendPoolID is invalid",
			service:        &v1.Service{},
			isStandardLB:   true,
			backendPoolID:  "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb2-internal/backendAddressPool/backendpool-3",
			nodeName:       "vm8",
			nicName:        "nic8",
			nicID:          "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/nic8",
			vmSetName:      "myAvailabilitySet",
			expectedErrMsg: fmt.Errorf("new backendPoolID %q is in wrong format", "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb2-internal/backendAddressPool/backendpool-3"),
		},
	}

	for _, test := range testCases {
		test := test
		t.Run(test.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			cloud := GetTestCloud(ctrl)
			if test.isStandardLB {
				cloud.LoadBalancerSKU = consts.LoadBalancerSKUStandard
			}

			testVM := buildDefaultTestVirtualMachine(availabilitySetID, []string{test.nicID})
			testVM.Name = ptr.To(string(test.nodeName))
			testNIC := buildDefaultTestInterface(false, []string{backendAddressPoolID})
			testNIC.Name = ptr.To(test.nicName)
			testNIC.ID = ptr.To(test.nicID)
			testNIC.Properties.ProvisioningState = test.nicProvisionState

			mockVMClient := cloud.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
			mockVMClient.EXPECT().Get(gomock.Any(), cloud.ResourceGroup, string(test.nodeName), gomock.Any()).Return(testVM, nil).AnyTimes()

			mockInterfaceClient := cloud.ComputeClientFactory.GetInterfaceClient().(*mock_interfaceclient.MockInterface)
			getNIC := mockInterfaceClient.EXPECT().Get(gomock.Any(), cloud.ResourceGroup, test.nicName, gomock.Any())
			if test.nicGetErr != nil {
				getNIC.Return(nil, test.nicGetErr)
			} else {
				getNIC.Return(testNIC, nil).AnyTimes()
				mockInterfaceClient.EXPECT().CreateOrUpdate(gomock.Any(), cloud.ResourceGroup, gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
			}

			_, _, _, vm, err := cloud.VMSet.EnsureHostInPool(context.Background(), test.service, test.nodeName, test.backendPoolID, test.vmSetName)
			if test.nicGetErr != nil {
				assert.ErrorIs(t, err, test.nicGetErr)
			} else {
				assert.Equal(t, test.expectedErrMsg, err, test.name)
			}
			assert.Nil(t, vm, test.name)
		})
	}
}

func TestStandardEnsureHostsInPool(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	cloud := GetTestCloud(ctrl)

	availabilitySetID := asID
	backendAddressPoolID := "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/backendAddressPools/backendpool-1"

	testCases := []struct {
		name           string
		service        *v1.Service
		nodes          []*v1.Node
		excludeLBNodes []string
		nodeName       string
		backendPoolID  string
		nicName        string
		nicID          string
		vmSetName      string
		expectedErr    bool
		expectedErrMsg error
	}{
		{
			name:     "EnsureHostsInPool should return nil if there's no error when invoke EnsureHostInPool",
			service:  &v1.Service{},
			nodeName: "vm1",
			nodes: []*v1.Node{
				{
					ObjectMeta: meta.ObjectMeta{
						Name: "vm1",
					},
				},
			},
			nicName:       "nic1",
			nicID:         "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/nic1",
			backendPoolID: backendAddressPoolID,
			vmSetName:     "availabilityset-1",
		},
		{
			name:           "EnsureHostsInPool should skip if node is master node",
			service:        &v1.Service{},
			nodeName:       "vm2",
			excludeLBNodes: []string{"vm2"},
			nodes: []*v1.Node{
				{
					ObjectMeta: meta.ObjectMeta{
						Name:   "vm2",
						Labels: map[string]string{consts.NodeLabelRole: "master"},
					},
				},
			},
			nicName:   "nic2",
			nicID:     "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/",
			vmSetName: "availabilityset-1",
		},
		{
			name:           "EnsureHostsInPool should skip if node is in external resource group",
			service:        &v1.Service{},
			nodeName:       "vm3",
			excludeLBNodes: []string{"vm3"},
			nodes: []*v1.Node{
				{
					ObjectMeta: meta.ObjectMeta{
						Name:   "vm3",
						Labels: map[string]string{consts.ExternalResourceGroupLabel: "rg-external"},
					},
				},
			},
			nicName:   "nic3",
			nicID:     "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/nic3",
			vmSetName: "availabilityset-1",
		},
		{
			name:           "EnsureHostsInPool should skip if node is unmanaged",
			service:        &v1.Service{},
			nodeName:       "vm4",
			excludeLBNodes: []string{"vm4"},
			nodes: []*v1.Node{
				{
					ObjectMeta: meta.ObjectMeta{
						Name:   "vm4",
						Labels: map[string]string{consts.ManagedByAzureLabel: "false"},
					},
				},
			},

			nicName:   "nic4",
			nicID:     "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/nic4",
			vmSetName: "availabilityset-1",
		},
	}

	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			cloud.LoadBalancerSKU = consts.LoadBalancerSKUStandard
			cloud.ExcludeMasterFromStandardLB = ptr.To(true)
			cloud.excludeLoadBalancerNodes = utilsets.NewString(test.excludeLBNodes...)

			testVM := buildDefaultTestVirtualMachine(availabilitySetID, []string{test.nicID})
			testNIC := buildDefaultTestInterface(false, []string{backendAddressPoolID})
			testNIC.Name = ptr.To(test.nicName)
			testNIC.ID = ptr.To(test.nicID)

			mockVMClient := cloud.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
			mockVMClient.EXPECT().Get(gomock.Any(), cloud.ResourceGroup, test.nodeName, gomock.Any()).Return(testVM, nil).AnyTimes()

			mockInterfaceClient := cloud.ComputeClientFactory.GetInterfaceClient().(*mock_interfaceclient.MockInterface)
			mockInterfaceClient.EXPECT().Get(gomock.Any(), cloud.ResourceGroup, test.nicName, gomock.Any()).Return(testNIC, nil).AnyTimes()
			mockInterfaceClient.EXPECT().CreateOrUpdate(gomock.Any(), cloud.ResourceGroup, gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

			err := cloud.VMSet.EnsureHostsInPool(context.Background(), test.service, test.nodes, test.backendPoolID, test.vmSetName)
			if test.expectedErr {
				assert.EqualError(t, test.expectedErrMsg, err.Error(), test.name)
			} else {
				assert.Nil(t, err, test.name)
			}
		})
	}
}

func TestStandardEnsureBackendPoolDeleted(t *testing.T) {
	const (
		resourcePrefix = "/subscriptions/subscription/resourceGroups/rg/providers/"
		servicePoolID  = "backendPoolID"
		outboundPoolID = "outboundBackendPoolID"
		vmSetName      = "AS"
	)
	type nicLookup struct {
		name             string
		vmName           string
		backendPoolIDs   []string
		nicGetErr        error
		vmGetErr         error
		primaryNICGetErr error
	}
	service := getTestService("test", v1.ProtocolTCP, nil, false, 80)
	attachedNIC := nicLookup{name: "k8s-agentpool1-00000000-nic-1", vmName: "k8s-agentpool1-00000000-1", backendPoolIDs: []string{servicePoolID}}
	nicInServiceAndOutboundPools := attachedNIC
	nicInServiceAndOutboundPools.backendPoolIDs = []string{servicePoolID, outboundPoolID}
	detachedNIC := nicLookup{name: "detached-nic", backendPoolIDs: []string{servicePoolID}}
	notFound := &azcore.ResponseError{StatusCode: http.StatusNotFound}
	missingNIC := nicLookup{name: "lookup-nic", nicGetErr: notFound}
	missingPrimaryNIC := nicLookup{
		name: "k8s-agentpool1-00000000-nic-2", vmName: "k8s-agentpool1-00000000-2",
		backendPoolIDs: []string{servicePoolID}, primaryNICGetErr: notFound,
	}
	forbidden := &azcore.ResponseError{StatusCode: http.StatusForbidden}

	tests := []struct {
		desc              string
		nicLookups        []nicLookup
		expectedNICWrites map[string][]string // NIC name to remaining backend pool IDs
		expectedErr       error
	}{
		{
			desc:              "NIC IP configuration references the target pool: update the NIC to remove that reference",
			nicLookups:        []nicLookup{attachedNIC},
			expectedNICWrites: map[string][]string{attachedNIC.name: {}},
		},
		{
			desc:              "one NIC IP configuration references the Service and outbound pools: remove the Service reference and keep the outbound reference",
			nicLookups:        []nicLookup{nicInServiceAndOutboundPools},
			expectedNICWrites: map[string][]string{nicInServiceAndOutboundPools.name: {outboundPoolID}},
		},
		{
			desc:       "only NIC references the Service pool but has no VM: succeed without updating the NIC",
			nicLookups: []nicLookup{detachedNIC},
		},
		{
			desc:              "first NIC has no VM and the second NIC is attached: remove the Service pool reference only from the attached NIC",
			nicLookups:        []nicLookup{detachedNIC, attachedNIC},
			expectedNICWrites: map[string][]string{attachedNIC.name: {}},
		},
		{
			desc:       "NIC references a VM whose lookup returns 404: succeed without updating the NIC",
			nicLookups: []nicLookup{{name: "stale-vm-nic", vmName: "missing-vm", backendPoolIDs: []string{servicePoolID}, vmGetErr: notFound}},
		},
		{
			desc:       "pool lists one NIC and its lookup returns 404: succeed without updating any NIC",
			nicLookups: []nicLookup{missingNIC},
		},
		{
			desc:              "one NIC is not found on the initial lookup: remove the Service pool reference only from the other NIC",
			nicLookups:        []nicLookup{missingNIC, attachedNIC},
			expectedNICWrites: map[string][]string{attachedNIC.name: {}},
		},
		{
			desc:       "VM is found but its primary NIC lookup returns 404: succeed without updating the NIC",
			nicLookups: []nicLookup{missingPrimaryNIC},
		},
		{
			desc:              "primary NIC lookup for the first VM returns 404: remove the Service pool reference from the next NIC and keep its outbound reference",
			nicLookups:        []nicLookup{missingPrimaryNIC, nicInServiceAndOutboundPools},
			expectedNICWrites: map[string][]string{nicInServiceAndOutboundPools.name: {outboundPoolID}},
		},
		{
			desc:        "NIC lookup returns 403: propagate the permission error without updating any NIC",
			nicLookups:  []nicLookup{{name: "lookup-nic", nicGetErr: forbidden}},
			expectedErr: forbidden,
		},
		{
			desc:        "VM is found but its primary NIC lookup returns 403: propagate the permission error without updating the NIC",
			nicLookups:  []nicLookup{{name: "lookup-nic", vmName: "lookup-vm", backendPoolIDs: []string{servicePoolID}, primaryNICGetErr: forbidden}},
			expectedErr: forbidden,
		},
	}

	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			cloud := GetTestCloud(gomock.NewController(t))
			mockNICClient := cloud.ComputeClientFactory.GetInterfaceClient().(*mock_interfaceclient.MockInterface)
			mockVMClient := cloud.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
			var ipConfigIDs []string
			for _, lookup := range test.nicLookups {
				nicID := resourcePrefix + "Microsoft.Network/networkInterfaces/" + lookup.name
				ipConfigIDs = append(ipConfigIDs, nicID+"/ipConfigurations/ipconfig1")
				getNIC := mockNICClient.EXPECT().Get(gomock.Any(), cloud.ResourceGroup, lookup.name, nil)
				if lookup.nicGetErr != nil {
					getNIC.Return(nil, lookup.nicGetErr)
					continue
				}

				nic := buildDefaultTestInterface(true, lookup.backendPoolIDs)
				nic.Name = ptr.To(lookup.name)
				if lookup.vmName != "" {
					nic.Properties.VirtualMachine = &armnetwork.SubResource{ID: ptr.To(resourcePrefix + "Microsoft.Compute/virtualMachines/" + lookup.vmName)}
					getVM := mockVMClient.EXPECT().Get(gomock.Any(), cloud.ResourceGroup, lookup.vmName, gomock.Any())
					if lookup.vmGetErr != nil {
						getVM.Return(nil, lookup.vmGetErr)
					} else {
						vm := buildDefaultTestVirtualMachine(resourcePrefix+"Microsoft.Compute/availabilitySets/as", []string{nicID})
						getVM.Return(vm, nil)
						getPrimaryNIC := mockNICClient.EXPECT().Get(gomock.Any(), cloud.ResourceGroup, lookup.name, nil)
						if lookup.primaryNICGetErr != nil {
							getPrimaryNIC.Return(nil, lookup.primaryNICGetErr)
						} else {
							getPrimaryNIC.Return(nic, nil)
						}
						gomock.InOrder(getNIC, getVM, getPrimaryNIC)
					}
				}
				getNIC.Return(nic, nil)
			}
			for nicName, expectedPoolIDs := range test.expectedNICWrites {
				mockNICClient.EXPECT().CreateOrUpdate(gomock.Any(), cloud.ResourceGroup, nicName, gomock.Any()).
					DoAndReturn(func(_ context.Context, _, _ string, updatedNIC armnetwork.Interface) (*armnetwork.Interface, error) {
						var actualPoolIDs []string
						for _, pool := range updatedNIC.Properties.IPConfigurations[0].Properties.LoadBalancerBackendAddressPools {
							actualPoolIDs = append(actualPoolIDs, ptr.Deref(pool.ID, ""))
						}
						assert.ElementsMatch(t, expectedPoolIDs, actualPoolIDs)
						return nil, nil
					})
			}

			lb := buildDefaultTestLB(testClusterName, ipConfigIDs)
			lb.Properties.BackendAddressPools[0].ID = ptr.To(servicePoolID)
			nicUpdated, err := cloud.VMSet.EnsureBackendPoolDeleted(t.Context(), &service, []string{servicePoolID}, vmSetName, lb.Properties.BackendAddressPools, true)
			assert.ErrorIs(t, err, test.expectedErr)
			assert.Equal(t, len(test.expectedNICWrites) > 0, nicUpdated)
		})
	}

	t.Run("Service pool cleanup updates same-named primary NICs in their own resource groups", func(t *testing.T) {
		cloud := GetTestCloud(gomock.NewController(t))
		cloud.LoadBalancerSKU = consts.LoadBalancerSKUStandard
		nicClient := cloud.ComputeClientFactory.GetInterfaceClient().(*mock_interfaceclient.MockInterface)
		vmClient := cloud.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
		const nicName = "worker-nic"
		availabilitySetID := cloud.getAvailabilitySetID(cloud.ResourceGroup, vmSetName)
		var ipConfigIDs []string
		for _, worker := range []struct {
			vmName           string
			nicResourceGroup string
			remainingPoolIDs []string
		}{
			{
				vmName:           "worker-with-nic-in-other-rg",
				nicResourceGroup: "other-nic-rg",
				remainingPoolIDs: []string{outboundPoolID},
			},
			{
				vmName:           "worker-with-nic-in-node-rg",
				nicResourceGroup: cloud.ResourceGroup,
			},
		} {
			nicID := getNetworkInterfaceID(cloud.SubscriptionID, worker.nicResourceGroup, nicName)
			ipConfigIDs = append(ipConfigIDs, getPrimaryIPConfigID(nicID))
			vm := buildDefaultTestVirtualMachine(availabilitySetID, []string{nicID})
			vmClient.EXPECT().Get(gomock.Any(), cloud.ResourceGroup, worker.vmName, nil).Return(vm, nil)

			nicWithPools := func(poolIDs []string) *armnetwork.Interface {
				nic := buildDefaultTestInterface(true, poolIDs)
				nic.ID, nic.Name = ptr.To(nicID), ptr.To(nicName)
				nic.Properties.VirtualMachine = &armnetwork.SubResource{ID: ptr.To(resourcePrefix + "Microsoft.Compute/virtualMachines/" + worker.vmName)}
				return nic
			}
			before := nicWithPools(append([]string{servicePoolID}, worker.remainingPoolIDs...))
			after := nicWithPools(worker.remainingPoolIDs)
			get := nicClient.EXPECT().Get(gomock.Any(), worker.nicResourceGroup, nicName, nil).Return(before, nil).Times(2)
			matchesNICID := gomock.Cond(func(nic armnetwork.Interface) bool { return ptr.Deref(nic.ID, "") == nicID })
			nicClient.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), nicName, matchesNICID).After(get).
				DoAndReturn(func(_ context.Context, resourceGroup, _ string, updatedNIC armnetwork.Interface) (*armnetwork.Interface, error) {
					assert.Equal(t, worker.nicResourceGroup, resourceGroup, "PUT resource group for %s", nicID)
					assert.Equal(t, *after, updatedNIC, "PUT for %s should retain only pool IDs %v", nicID, worker.remainingPoolIDs)
					return nil, nil
				})
		}

		lb := buildDefaultTestLB(testClusterName, ipConfigIDs)
		lb.Properties.BackendAddressPools[0].ID = ptr.To(servicePoolID)
		updated, err := cloud.VMSet.EnsureBackendPoolDeleted(t.Context(), &service, []string{servicePoolID}, vmSetName, lb.Properties.BackendAddressPools, false)
		assert.NoError(t, err)
		assert.True(t, updated)
	})
}

func buildDefaultTestInterface(isPrimary bool, lbBackendpoolIDs []string) *armnetwork.Interface {
	expectedNIC := &armnetwork.Interface{
		Properties: &armnetwork.InterfacePropertiesFormat{
			ProvisioningState: to.Ptr(armnetwork.ProvisioningStateSucceeded),
			IPConfigurations: []*armnetwork.InterfaceIPConfiguration{
				{
					Properties: &armnetwork.InterfaceIPConfigurationPropertiesFormat{
						Primary: ptr.To(isPrimary),
					},
				},
			},
		},
	}
	backendAddressPool := make([]*armnetwork.BackendAddressPool, 0)
	for _, id := range lbBackendpoolIDs {
		backendAddressPool = append(backendAddressPool, &armnetwork.BackendAddressPool{
			ID: ptr.To(id),
		})
	}
	(expectedNIC.Properties.IPConfigurations)[0].Properties.LoadBalancerBackendAddressPools = backendAddressPool
	return expectedNIC
}

func buildDefaultTestVirtualMachine(asID string, nicIDs []string) *armcompute.VirtualMachine {
	expectedVM := &armcompute.VirtualMachine{
		Properties: &armcompute.VirtualMachineProperties{
			AvailabilitySet: &armcompute.SubResource{
				ID: ptr.To(asID),
			},
			NetworkProfile: &armcompute.NetworkProfile{},
		},
	}
	networkInterfaces := make([]*armcompute.NetworkInterfaceReference, 0)
	for _, nicID := range nicIDs {
		networkInterfaces = append(networkInterfaces, &armcompute.NetworkInterfaceReference{
			ID: ptr.To(nicID),
		})
	}
	expectedVM.Properties.NetworkProfile.NetworkInterfaces = networkInterfaces
	return expectedVM
}

func TestStandardGetNodeNameByIPConfigurationID(t *testing.T) {
	const (
		nicName           = "k8s-agentpool1-00000000-nic-0"
		vmName            = "k8s-agentpool1-00000000-0"
		ipConfigurationID = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/" + nicName + "/ipConfigurations/ipconfig1"
	)
	attachedNIC := buildDefaultTestInterface(true, nil)
	attachedNIC.Properties.VirtualMachine = &armnetwork.SubResource{ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/" + vmName)}
	attachedVM := buildDefaultTestVirtualMachine("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/availabilitySets/AGENTPOOL1-AVAILABILITYSET-00000000", nil)
	notFound := &azcore.ResponseError{StatusCode: http.StatusNotFound}
	forbidden := &azcore.ResponseError{StatusCode: http.StatusForbidden}

	for _, test := range []struct {
		desc             string
		nic              *armnetwork.Interface
		nicGetErr        error
		vm               *armcompute.VirtualMachine
		vmGetErr         error
		expectedNodeName string
		expectedASName   string
		expectedErr      error
		errMustNotMatch  error
	}{
		{
			desc:             "attached NIC resolves its node and availability set",
			nic:              attachedNIC,
			vm:               attachedVM,
			expectedNodeName: vmName,
			expectedASName:   "agentpool1-availabilityset-00000000",
		},
		{
			desc: "NIC without a VM returns no node",
			nic:  &armnetwork.Interface{Properties: &armnetwork.InterfacePropertiesFormat{}},
		},
		{
			desc: "NIC with a VM reference but no VM ID returns no node",
			nic:  &armnetwork.Interface{Properties: &armnetwork.InterfacePropertiesFormat{VirtualMachine: &armnetwork.SubResource{}}},
		},
		{
			desc: "NIC without properties returns no node",
			nic:  &armnetwork.Interface{},
		},
		{
			desc:            "NIC GET 404 identifies a missing NIC, not a missing VM",
			nicGetErr:       notFound,
			expectedErr:     errNICNotFound,
			errMustNotMatch: cloudprovider.InstanceNotFound,
		},
		{
			desc:            "NIC GET 403 returns the permission error, not a missing NIC",
			nicGetErr:       forbidden,
			expectedErr:     forbidden,
			errMustNotMatch: errNICNotFound,
		},
		{
			desc:            "NIC references a VM whose GET returns 404: report a missing VM, not a missing NIC",
			nic:             attachedNIC,
			vmGetErr:        notFound,
			expectedErr:     cloudprovider.InstanceNotFound,
			errMustNotMatch: errNICNotFound,
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			cloud := GetTestCloud(gomock.NewController(t))
			mockNICClient := cloud.ComputeClientFactory.GetInterfaceClient().(*mock_interfaceclient.MockInterface)
			mockNICClient.EXPECT().Get(gomock.Any(), "rg", nicName, nil).Return(test.nic, test.nicGetErr)
			if test.vm != nil || test.vmGetErr != nil {
				mockVMClient := cloud.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
				mockVMClient.EXPECT().Get(gomock.Any(), "rg", vmName, gomock.Any()).Return(test.vm, test.vmGetErr)
			}

			nodeName, asName, err := cloud.VMSet.GetNodeNameByIPConfigurationID(t.Context(), ipConfigurationID)
			assert.Equal(t, test.expectedNodeName, nodeName)
			assert.Equal(t, test.expectedASName, asName)
			assert.ErrorIs(t, err, test.expectedErr)
			if test.nicGetErr != nil {
				assert.ErrorIs(t, err, test.nicGetErr)
			}
			if test.errMustNotMatch != nil {
				assert.NotErrorIs(t, err, test.errMustNotMatch)
			}
		})
	}

	t.Run("reject an invalid IP configuration ID before looking up a NIC", func(t *testing.T) {
		cloud := GetTestCloud(gomock.NewController(t))
		_, _, err := cloud.VMSet.GetNodeNameByIPConfigurationID(t.Context(), "invalid")
		assert.ErrorContains(t, err, "invalid ip config ID")
	})
}

func TestGetAvailabilitySetByNodeName(t *testing.T) {

	testCases := []struct {
		description   string
		nodeName      string
		vmasVMIDs     []string
		vmasListError error
		expectedErr   error
	}{
		{
			description: "getAvailabilitySetByNodeName should return the correct VMAS",
			nodeName:    "vm-1",
			vmasVMIDs:   []string{"/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/vm-1"},
		},
		{
			description: "getAvailabilitySetByNodeName should return cloudprovider.InstanceNotFound if there's no matching VMAS",
			nodeName:    "vm-2",
			vmasVMIDs:   []string{"/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/vm-1"},
			expectedErr: cloudprovider.InstanceNotFound,
		},
		{
			description:   "getAvailabilitySetByNodeName should report an error if there's something wrong during an api call",
			nodeName:      "vm-1",
			vmasVMIDs:     []string{"/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/vm-1"},
			vmasListError: &azcore.ResponseError{ErrorCode: "error during vmas list"},
			expectedErr:   fmt.Errorf("error during vmas list"),
		},
		{
			description: "getAvailabilitySetByNodeName should report an error if the vmID on the vmas is invalid",
			nodeName:    "vm-1",
			vmasVMIDs:   []string{"invalid"},
			expectedErr: fmt.Errorf("invalid vm ID invalid"),
		},
	}

	for _, test := range testCases {
		t.Run(test.description, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			cloud := GetTestCloud(ctrl)
			vmSet, err := newAvailabilitySet(cloud)
			assert.NoError(t, err)
			as := vmSet.(*availabilitySet)

			mockVMASClient := cloud.ComputeClientFactory.GetAvailabilitySetClient().(*mock_availabilitysetclient.MockInterface)

			subResources := make([]*armcompute.SubResource, 0)
			for _, vmID := range test.vmasVMIDs {
				subResources = append(subResources, &armcompute.SubResource{
					ID: ptr.To(vmID),
				})
			}
			expected := &armcompute.AvailabilitySet{
				Name: ptr.To("vmas-1"),
				Properties: &armcompute.AvailabilitySetProperties{
					VirtualMachines: subResources,
				},
			}
			mockVMASClient.EXPECT().List(gomock.Any(), gomock.Any()).Return([]*armcompute.AvailabilitySet{expected}, test.vmasListError).AnyTimes()

			actual, err := as.getAvailabilitySetByNodeName(context.TODO(), test.nodeName, azcache.CacheReadTypeDefault)
			if test.expectedErr != nil {
				assert.Contains(t, err.Error(), test.expectedErr.Error(), test.description)
			}
			if actual != nil {
				assert.Equal(t, *expected, *actual, test.description)
			}
		})
	}
}

func TestGetNodeCIDRMasksByProviderIDAvailabilitySet(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	for _, tc := range []struct {
		description, providerID                    string
		tags                                       map[string]*string
		expectedIPV4MaskSize, expectedIPV6MaskSize int
		expectedErr                                error
	}{
		{
			description: "GetNodeCIDRMasksByProviderID should report an error if the providerID is not valid",
			providerID:  "invalid",
			expectedErr: errors.New("error splitting providerID"),
		},
		{
			description: "GetNodeCIDRMaksByProviderID should return the correct mask sizes",
			providerID:  "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/vm-0",
			tags: map[string]*string{
				consts.VMSetCIDRIPV4TagKey: ptr.To("24"),
				consts.VMSetCIDRIPV6TagKey: ptr.To("64"),
			},
			expectedIPV4MaskSize: 24,
			expectedIPV6MaskSize: 64,
		},
		{
			description:          "GetNodeCIDRMaksByProviderID should report cloudprovider.InstanceNotFound if there is no matching vmas",
			providerID:           "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/vm-1",
			expectedIPV4MaskSize: 24,
			expectedIPV6MaskSize: 64,
		},
		{
			description: "GetNodeCIDRMaksByProviderID should return the correct mask sizes even if some of the tags are not specified",
			providerID:  "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/vm-0",
			tags: map[string]*string{
				consts.VMSetCIDRIPV4TagKey: ptr.To("24"),
			},
			expectedIPV4MaskSize: 24,
		},
		{
			description: "GetNodeCIDRMaksByProviderID should not fail even if some of the tag is invalid",
			providerID:  "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/vm-0",
			tags: map[string]*string{
				consts.VMSetCIDRIPV4TagKey: ptr.To("abc"),
				consts.VMSetCIDRIPV6TagKey: ptr.To("64"),
			},
			expectedIPV6MaskSize: 64,
		},
	} {
		t.Run(tc.description, func(t *testing.T) {
			cloud := GetTestCloud(ctrl)
			vmSet, err := newAvailabilitySet(cloud)
			assert.NoError(t, err)
			as := vmSet.(*availabilitySet)

			mockVMASClient := cloud.ComputeClientFactory.GetAvailabilitySetClient().(*mock_availabilitysetclient.MockInterface)

			expected := &armcompute.AvailabilitySet{
				Name: ptr.To("vmas-1"),
				Properties: &armcompute.AvailabilitySetProperties{
					VirtualMachines: []*armcompute.SubResource{
						{ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/vm-0")},
					},
				},
				Tags: tc.tags,
			}
			mockVMASClient.EXPECT().List(gomock.Any(), gomock.Any()).Return([]*armcompute.AvailabilitySet{expected}, nil).AnyTimes()

			ipv4MaskSize, ipv6MaskSize, err := as.GetNodeCIDRMasksByProviderID(context.TODO(), tc.providerID)
			assert.Equal(t, tc.expectedErr, err)
			assert.Equal(t, tc.expectedIPV4MaskSize, ipv4MaskSize)
			assert.Equal(t, tc.expectedIPV6MaskSize, ipv6MaskSize)
		})
	}
}

func TestGetAvailabilitySetNameByID(t *testing.T) {
	t.Run("getAvailabilitySetNameByID should return empty string if the given ID is empty", func(t *testing.T) {
		vmasName, err := getAvailabilitySetNameByID("")
		assert.Nil(t, err)
		assert.Empty(t, vmasName)
	})

	t.Run("getAvailabilitySetNameByID should report an error if the format of the given ID is wrong", func(t *testing.T) {
		asID := "illegal-id"
		vmasName, err := getAvailabilitySetNameByID(asID)
		assert.Equal(t, fmt.Errorf("getAvailabilitySetNameByID: failed to parse the VMAS ID illegal-id"), err)
		assert.Empty(t, vmasName)
	})

	t.Run("getAvailabilitySetNameByID should extract the VMAS name from the given ID", func(t *testing.T) {
		asID := "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/availabilitySets/as"
		vmasName, err := getAvailabilitySetNameByID(asID)
		assert.Nil(t, err)
		assert.Equal(t, "as", vmasName)
	})
}

func TestGetNodeVMSetName(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	for _, tc := range []struct {
		description       string
		node              *v1.Node
		listTimes         int
		expectedVMs       []*armcompute.VirtualMachine
		listErr           error
		expectedVMSetName string
		expectedErr       error
	}{
		{
			description: "GetNodeVMSetName should return early if there is no host name in the node",
			node:        &v1.Node{},
		},
		{
			description: "GetNodeVMSetName should report an error if failed to list vms",
			node: &v1.Node{
				Status: v1.NodeStatus{
					Addresses: []v1.NodeAddress{
						{
							Type:    v1.NodeHostName,
							Address: "vm",
						},
					},
				},
			},
			listTimes:   1,
			listErr:     &azcore.ResponseError{ErrorCode: "error"},
			expectedErr: &azcore.ResponseError{ErrorCode: "error"},
		},
		{
			description: "GetNodeVMSetName should report an error if the availability set ID of the vm is not legal",
			node: &v1.Node{
				Status: v1.NodeStatus{
					Addresses: []v1.NodeAddress{
						{
							Type:    v1.NodeHostName,
							Address: "vm",
						},
					},
				},
			},
			expectedVMs: []*armcompute.VirtualMachine{
				{
					Name: ptr.To("vm"),
					Properties: &armcompute.VirtualMachineProperties{
						AvailabilitySet: &armcompute.SubResource{
							ID: ptr.To("/"),
						},
					},
				},
			},
			listTimes:   1,
			expectedErr: errors.New("resource name was missing from identifier"),
		},
		{
			description: "GetNodeVMSetName should return the availability set name in the vm",
			node: &v1.Node{
				Status: v1.NodeStatus{
					Addresses: []v1.NodeAddress{
						{
							Type:    v1.NodeHostName,
							Address: "vm",
						},
					},
				},
			},
			expectedVMs: []*armcompute.VirtualMachine{
				{
					Name: ptr.To("vm"),
					Properties: &armcompute.VirtualMachineProperties{
						AvailabilitySet: &armcompute.SubResource{
							ID: ptr.To("as"),
						},
					},
				},
			},
			listTimes:         1,
			expectedVMSetName: "as",
		},
	} {
		az := GetTestCloud(ctrl)
		vmClient := az.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
		vmClient.EXPECT().List(gomock.Any(), gomock.Any()).Return(tc.expectedVMs, tc.listErr).Times(tc.listTimes)

		vmSet, err := newAvailabilitySet(az)
		assert.NoError(t, err)
		as := vmSet.(*availabilitySet)

		vmSetName, err := as.GetNodeVMSetName(context.TODO(), tc.node)
		if tc.expectedErr != nil {
			assert.Contains(t, tc.expectedErr.Error(), err.Error(), tc.description)
		}
		assert.Equal(t, tc.expectedVMSetName, vmSetName, tc.description)
	}
}

func TestGetPublicIPName(t *testing.T) {
	testcases := []struct {
		desc            string
		svc             *v1.Service
		pips            []*armnetwork.PublicIPAddress
		isIPv6          bool
		expectedPIPName string
	}{
		{
			desc: "common",
			svc: &v1.Service{
				ObjectMeta: meta.ObjectMeta{UID: types.UID("uid")},
				Spec: v1.ServiceSpec{
					IPFamilies: []v1.IPFamily{v1.IPv4Protocol},
				},
			},
			isIPv6:          false,
			expectedPIPName: "azure-auid",
		},
		{
			desc: "Service PIP prefix id",
			svc: &v1.Service{
				ObjectMeta: meta.ObjectMeta{
					UID: types.UID("uid"),
					Annotations: map[string]string{
						consts.ServiceAnnotationPIPPrefixIDDualStack[false]: "prefix-id",
					},
				},
				Spec: v1.ServiceSpec{
					IPFamilies: []v1.IPFamily{v1.IPv4Protocol},
				},
			},
			isIPv6:          false,
			expectedPIPName: "azure-auid-prefix-id",
		},
		{
			desc: "Service PIP prefix id dualstack IPv4",
			svc: &v1.Service{
				ObjectMeta: meta.ObjectMeta{
					UID: types.UID("uid"),
					Annotations: map[string]string{
						consts.ServiceAnnotationPIPPrefixIDDualStack[false]: "prefix-id",
						consts.ServiceAnnotationPIPPrefixIDDualStack[true]:  "prefix-id-ipv6",
					},
				},
				Spec: v1.ServiceSpec{
					IPFamilies: []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
				},
			},
			isIPv6:          false,
			expectedPIPName: "azure-auid-prefix-id",
		},
		{
			desc: "Service PIP prefix id dualstack lengthy IPv6",
			svc: &v1.Service{
				ObjectMeta: meta.ObjectMeta{
					UID: types.UID("uid"),
					Annotations: map[string]string{
						consts.ServiceAnnotationPIPPrefixIDDualStack[false]: "prefix-id",
						consts.ServiceAnnotationPIPPrefixIDDualStack[true]:  "prefix-id-ipv6-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					},
				},
				Spec: v1.ServiceSpec{
					IPFamilies: []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
				},
			},
			isIPv6:          true,
			expectedPIPName: "azure-auid-prefix-id-ipv6-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-IPv6",
		},
		{
			desc: "Service PIP IPv6 only with existing PIP",
			svc: &v1.Service{
				ObjectMeta: meta.ObjectMeta{
					UID: types.UID("uid"),
				},
				Spec: v1.ServiceSpec{
					IPFamilies: []v1.IPFamily{v1.IPv6Protocol},
				},
			},
			isIPv6:          true,
			expectedPIPName: "azure-auid",
		},
		{
			desc: "Service PIP IPv6 only with existing PIP - dualstack",
			svc: &v1.Service{
				ObjectMeta: meta.ObjectMeta{
					UID: types.UID("uid"),
				},
				Spec: v1.ServiceSpec{
					IPFamilies: []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
				},
			},
			isIPv6:          true,
			expectedPIPName: "azure-auid-IPv6",
		},
	}

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			az := GetTestCloud(ctrl)
			name, err := az.getPublicIPName("azure", tc.svc, tc.isIPv6)
			assert.Nil(t, err)
			assert.Equal(t, tc.expectedPIPName, name)
		})
	}
}
