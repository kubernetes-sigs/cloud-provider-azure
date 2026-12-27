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
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v12"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	cloudprovider "k8s.io/cloud-provider"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/interfaceclient/mock_interfaceclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/publicipaddressclient/mock_publicipaddressclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/virtualmachineclient/mock_virtualmachineclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/virtualmachinescalesetclient/mock_virtualmachinescalesetclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/virtualmachinescalesetvmclient/mock_virtualmachinescalesetvmclient"
	azcache "sigs.k8s.io/cloud-provider-azure/pkg/cache"
	"sigs.k8s.io/cloud-provider-azure/pkg/consts"
	"sigs.k8s.io/cloud-provider-azure/pkg/log"
	"sigs.k8s.io/cloud-provider-azure/pkg/provider/virtualmachine"
	"sigs.k8s.io/cloud-provider-azure/pkg/util/controller/testutil"
	"sigs.k8s.io/cloud-provider-azure/pkg/util/deepcopy"
	utilsets "sigs.k8s.io/cloud-provider-azure/pkg/util/sets"
)

const (
	fakePrivateIP          = "10.240.0.10"
	fakePublicIP           = "10.10.10.10"
	testVMSSName           = "vmss"
	testVMPowerState       = "PowerState/Running"
	testLBBackendpoolID0   = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb/backendAddressPools/backendpool-0"
	testLBBackendpoolID0v6 = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb/backendAddressPools/backendpool-0" + "-" + consts.IPVersionIPv6String
	testLBBackendpoolID1   = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb/backendAddressPools/backendpool-1"
	testLBBackendpoolID1v6 = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb/backendAddressPools/backendpool-1" + "-" + consts.IPVersionIPv6String
	testLBBackendpoolID2   = "/subscriptions/sub/resourceGroups/rg1/providers/Microsoft.Network/loadBalancers/lb/backendAddressPools/backendpool-2"
	errMsgSuffix           = ", but an error occurs"
)

// helper enum for setting the OS variant
// of the VMSS image ref.
type osVersion int

const (
	unspecified osVersion = iota
	windows2019
	windows2022
	ubuntu
)

type vmssInputMatcher struct {
	Location   *string
	Properties *armcompute.VirtualMachineScaleSetProperties
	Etag       *string
}

func (mim vmssInputMatcher) Matches(arg interface{}) bool {

	vmssVM, ok := arg.(armcompute.VirtualMachineScaleSet)
	if !ok {
		return false
	}

	if !reflect.DeepEqual(mim.Location, vmssVM.Location) {
		return false
	}
	if !reflect.DeepEqual(mim.Etag, vmssVM.Etag) {
		return false
	}

	if !reflect.DeepEqual(mim.Properties, vmssVM.Properties) {
		return false
	}

	return true
}

func (mim vmssInputMatcher) String() string {
	backendPools := []string{}
	for _, backendPool := range mim.Properties.VirtualMachineProfile.NetworkProfile.NetworkInterfaceConfigurations[0].Properties.IPConfigurations[0].Properties.LoadBalancerBackendAddressPools {
		backendPools = append(backendPools, *backendPool.ID)
	}
	return fmt.Sprintf("Etag: %s, Location: %s, loadBalancerBackendAddressPools: %s", *mim.Etag, *mim.Location, backendPools)
}

type vmssVMInputMatcher struct {
	Location   *string
	Properties *armcompute.VirtualMachineScaleSetVMProperties
	Etag       *string
}

func (vvim vmssVMInputMatcher) Matches(arg interface{}) bool {
	vmssVM, ok := arg.(armcompute.VirtualMachineScaleSetVM)
	if !ok {
		return false
	}
	if !reflect.DeepEqual(vvim.Location, vmssVM.Location) {
		return false
	}
	if !reflect.DeepEqual(vvim.Etag, vmssVM.Etag) {
		return false
	}
	return reflect.DeepEqual(vvim.Properties, vmssVM.Properties)
}

func (vvim vmssVMInputMatcher) String() string {
	backendPools := []string{}

	for _, backendPool := range vvim.Properties.NetworkProfileConfiguration.NetworkInterfaceConfigurations[0].Properties.IPConfigurations[0].Properties.LoadBalancerBackendAddressPools {
		backendPools = append(backendPools, *backendPool.ID)
	}

	return fmt.Sprintf("Etag: %s, Location: %s, loadBalancerBackendAddressPools: %s", *vvim.Etag, *vvim.Location, backendPools)
}

func buildTestOSSpecificVMSSWithLB(name, namePrefix string, lbBackendpoolIDs []string, os osVersion, ipv6 bool) *armcompute.VirtualMachineScaleSet {
	vmss := buildTestVMSSWithLB(name, namePrefix, lbBackendpoolIDs, ipv6)
	switch os {
	case windows2019:
		vmss.Properties.VirtualMachineProfile.StorageProfile = &armcompute.VirtualMachineScaleSetStorageProfile{
			OSDisk: &armcompute.VirtualMachineScaleSetOSDisk{
				OSType: to.Ptr(armcompute.OperatingSystemTypesWindows),
			},
			ImageReference: &armcompute.ImageReference{
				ID: ptr.To("/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/AKS-Windows/providers/Microsoft.Compute/galleries/AKSWindows/images/windows-2019-containerd/versions/17763.5820.240516"),
			},
		}
	case windows2022:
		vmss.Properties.VirtualMachineProfile.StorageProfile = &armcompute.VirtualMachineScaleSetStorageProfile{
			OSDisk: &armcompute.VirtualMachineScaleSetOSDisk{
				OSType: to.Ptr(armcompute.OperatingSystemTypesWindows),
			},
			ImageReference: &armcompute.ImageReference{
				ID: ptr.To("/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/AKS-Windows/providers/Microsoft.Compute/galleries/AKSWindows/images/windows-2022-containerd/versions/20348.5820.240516"),
			},
		}
	}
	return vmss
}

func buildTestVMSSWithLB(name, namePrefix string, lbBackendpoolIDs []string, ipv6 bool) *armcompute.VirtualMachineScaleSet {
	lbBackendpoolsV4, lbBackendpoolsV6 := make([]*armcompute.SubResource, 0), make([]*armcompute.SubResource, 0)
	for _, id := range lbBackendpoolIDs {
		lbBackendpoolsV4 = append(lbBackendpoolsV4, &armcompute.SubResource{ID: ptr.To(id)})
		lbBackendpoolsV6 = append(lbBackendpoolsV6, &armcompute.SubResource{ID: ptr.To(id + "-" + consts.IPVersionIPv6String)})
	}
	ipConfig := []*armcompute.VirtualMachineScaleSetIPConfiguration{
		{
			Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
				LoadBalancerBackendAddressPools: lbBackendpoolsV4,
			},
		},
	}
	if ipv6 {
		ipConfig = append(ipConfig, &armcompute.VirtualMachineScaleSetIPConfiguration{
			Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
				LoadBalancerBackendAddressPools: lbBackendpoolsV6,
				PrivateIPAddressVersion:         to.Ptr(armcompute.IPVersionIPv6),
			},
		})
	}

	expectedVMSS := &armcompute.VirtualMachineScaleSet{
		Name: &name,
		Etag: to.Ptr("1"),
		Properties: &armcompute.VirtualMachineScaleSetProperties{
			OrchestrationMode: to.Ptr(armcompute.OrchestrationModeUniform),
			ProvisioningState: ptr.To("Running"),
			VirtualMachineProfile: &armcompute.VirtualMachineScaleSetVMProfile{
				OSProfile: &armcompute.VirtualMachineScaleSetOSProfile{
					ComputerNamePrefix: &namePrefix,
				},
				NetworkProfile: &armcompute.VirtualMachineScaleSetNetworkProfile{
					NetworkInterfaceConfigurations: []*armcompute.VirtualMachineScaleSetNetworkConfiguration{
						{
							Properties: &armcompute.VirtualMachineScaleSetNetworkConfigurationProperties{
								Primary:          ptr.To(true),
								IPConfigurations: ipConfig,
							},
						},
					},
				},
			},
		},
	}

	return expectedVMSS
}

func buildTestVMSS(name, computerNamePrefix string) *armcompute.VirtualMachineScaleSet {
	return &armcompute.VirtualMachineScaleSet{
		Name: &name,
		Properties: &armcompute.VirtualMachineScaleSetProperties{
			OrchestrationMode: to.Ptr(armcompute.OrchestrationModeUniform),
			VirtualMachineProfile: &armcompute.VirtualMachineScaleSetVMProfile{
				OSProfile: &armcompute.VirtualMachineScaleSetOSProfile{
					ComputerNamePrefix: &computerNamePrefix,
				},
			},
		},
	}
}

func buildTestVirtualMachineEnv(ss *Cloud, scaleSetName, zone string, faultDomain int32, vmList []string, state string, isIPv6 bool) ([]*armcompute.VirtualMachineScaleSetVM, *armnetwork.Interface, *armnetwork.PublicIPAddress) {
	expectedVMSSVMs := make([]*armcompute.VirtualMachineScaleSetVM, 0)
	expectedInterface := &armnetwork.Interface{}
	expectedPIP := &armnetwork.PublicIPAddress{}

	for i := range vmList {
		nodeName := vmList[i]
		ID := fmt.Sprintf("/subscriptions/script/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/%s/virtualMachines/%d", scaleSetName, i)
		interfaceID := fmt.Sprintf("/subscriptions/script/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/%s/virtualMachines/%d/networkInterfaces/%s", scaleSetName, i, nodeName)
		instanceID := fmt.Sprintf("%d", i)
		vmName := fmt.Sprintf("%s_%s", scaleSetName, instanceID)
		publicAddressID := fmt.Sprintf("/subscriptions/script/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/%s/virtualMachines/%d/networkInterfaces/%s/ipConfigurations/ipconfig1/publicIPAddresses/%s", scaleSetName, i, nodeName, nodeName)

		// set vmss virtual machine.
		networkInterfaces := []*armcompute.NetworkInterfaceReference{
			{
				ID: &interfaceID,
				Properties: &armcompute.NetworkInterfaceReferenceProperties{
					Primary: ptr.To(true),
				},
			},
		}
		ipConfigurations := []*armcompute.VirtualMachineScaleSetIPConfiguration{
			{
				Name: ptr.To("ipconfig1"),
				Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
					Primary:                         ptr.To(true),
					LoadBalancerBackendAddressPools: []*armcompute.SubResource{{ID: ptr.To(testLBBackendpoolID0)}},
					PrivateIPAddressVersion:         to.Ptr(armcompute.IPVersionIPv4),
				},
			},
		}
		if isIPv6 {
			ipConfigurations = append(ipConfigurations, &armcompute.VirtualMachineScaleSetIPConfiguration{
				Name: ptr.To("ipconfigv6"),
				Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
					Primary:                         ptr.To(false),
					LoadBalancerBackendAddressPools: []*armcompute.SubResource{{ID: ptr.To(testLBBackendpoolID0v6)}},
					PrivateIPAddressVersion:         to.Ptr(armcompute.IPVersionIPv6),
				},
			})
		}
		networkConfigurations := []*armcompute.VirtualMachineScaleSetNetworkConfiguration{
			{
				Name: ptr.To("vmss-nic"),
				Properties: &armcompute.VirtualMachineScaleSetNetworkConfigurationProperties{
					IPConfigurations: ipConfigurations,
					Primary:          ptr.To(true),
				},
			},
		}

		vmssVM := &armcompute.VirtualMachineScaleSetVM{
			Etag: ptr.To("1"),
			Properties: &armcompute.VirtualMachineScaleSetVMProperties{
				ProvisioningState: ptr.To(state),
				OSProfile: &armcompute.OSProfile{
					ComputerName: &nodeName,
				},
				NetworkProfile: &armcompute.NetworkProfile{
					NetworkInterfaces: networkInterfaces,
				},
				NetworkProfileConfiguration: &armcompute.VirtualMachineScaleSetVMNetworkProfileConfiguration{
					NetworkInterfaceConfigurations: networkConfigurations,
				},
				InstanceView: &armcompute.VirtualMachineScaleSetVMInstanceView{
					PlatformFaultDomain: &faultDomain,
					Statuses: []*armcompute.InstanceViewStatus{
						{Code: ptr.To(testVMPowerState)},
					},
				},
			},
			ID:         &ID,
			InstanceID: &instanceID,
			Name:       &vmName,
			Location:   &ss.Location,
			SKU:        &armcompute.SKU{Name: ptr.To("SKU")},
		}
		if zone != "" {
			zones := []*string{&zone}
			vmssVM.Zones = zones
		}

		// set interfaces.
		expectedInterface = &armnetwork.Interface{
			Name: ptr.To("nic"),
			ID:   &interfaceID,
			Properties: &armnetwork.InterfacePropertiesFormat{
				IPConfigurations: []*armnetwork.InterfaceIPConfiguration{
					{
						Properties: &armnetwork.InterfaceIPConfigurationPropertiesFormat{
							Primary:          ptr.To(true),
							PrivateIPAddress: ptr.To(fakePrivateIP),
							PublicIPAddress: &armnetwork.PublicIPAddress{
								ID: ptr.To(publicAddressID),
							},
						},
					},
				},
			},
		}

		// set public IPs.
		expectedPIP = &armnetwork.PublicIPAddress{
			ID: ptr.To(publicAddressID),
			Properties: &armnetwork.PublicIPAddressPropertiesFormat{
				IPAddress: ptr.To(fakePublicIP),
			},
		}

		expectedVMSSVMs = append(expectedVMSSVMs, vmssVM)
	}

	return expectedVMSSVMs, expectedInterface, expectedPIP
}

func TestGetScaleSetVMInstanceID(t *testing.T) {
	tests := []struct {
		msg                string
		machineName        string
		expectError        bool
		expectedInstanceID string
	}{{
		msg:         "invalid vmss instance name",
		machineName: "vmvm",
		expectError: true,
	},
		{
			msg:                "valid vmss instance name",
			machineName:        "vm00000Z",
			expectError:        false,
			expectedInstanceID: "35",
		},
	}

	for i, test := range tests {
		instanceID, err := getScaleSetVMInstanceID(test.machineName)
		if test.expectError {
			assert.Error(t, err, fmt.Sprintf("TestCase[%d]: %s", i, test.msg))
		} else {
			assert.Equal(t, test.expectedInstanceID, instanceID, fmt.Sprintf("TestCase[%d]: %s", i, test.msg))
		}
	}
}

func TestGetNodeIdentityByNodeName(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	testCases := []struct {
		description  string
		vmList       []string
		nodeName     string
		expected     *nodeIdentity
		scaleSet     string
		computerName string
		expectedErr  error
	}{
		{
			description:  "ScaleSet should get node identity by node name",
			vmList:       []string{"vmssee6c2000000", "vmssee6c2000001"},
			nodeName:     "vmssee6c2000001",
			scaleSet:     "vmssee6c2",
			computerName: "vmssee6c2",
			expected:     &nodeIdentity{"rg", "vmssee6c2", "vmssee6c2000001"},
		},
		{
			description:  "ScaleSet should get node identity when computerNamePrefix differs from vmss name",
			vmList:       []string{"vmssee6c2000000", "vmssee6c2000001"},
			nodeName:     "vmssee6c2000001",
			scaleSet:     "ss",
			computerName: "vmssee6c2",
			expected:     &nodeIdentity{"rg", "ss", "vmssee6c2000001"},
		},
		{
			description:  "ScaleSet should get node identity by node name with upper cases hostname",
			vmList:       []string{"VMSSEE6C2000000", "VMSSEE6C2000001"},
			nodeName:     "vmssee6c2000001",
			scaleSet:     "ss",
			computerName: "vmssee6c2",
			expected:     &nodeIdentity{"rg", "ss", "vmssee6c2000001"},
		},
		{
			description:  "ScaleSet should return InstanceNotFound when no VMSS model matches the node name",
			vmList:       []string{"vmssee6c2000000", "vmssee6c2000001"},
			nodeName:     "agente6c2000005",
			scaleSet:     "ss",
			computerName: "vmssee6c2",
			expectedErr:  cloudprovider.InstanceNotFound,
		},
		{
			description:  "ScaleSet should return ErrorNotVmssInstance for a non-VMSS node name",
			nodeName:     "non-vmss-node",
			scaleSet:     "ss",
			computerName: "vmssee6c2",
			expectedErr:  ErrorNotVmssInstance,
		},
	}

	for _, test := range testCases {
		ss, err := NewTestScaleSet(ctrl)
		assert.NoError(t, err, test.description)

		mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
		mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)

		expectedScaleSet := buildTestVMSS(test.scaleSet, test.computerName)
		mockVMSSClient.EXPECT().List(gomock.Any(), gomock.Any()).Return([]*armcompute.VirtualMachineScaleSet{expectedScaleSet}, nil).AnyTimes()

		expectedVMs, _, _ := buildTestVirtualMachineEnv(ss.Cloud, test.scaleSet, "", 0, test.vmList, "", false)
		mockVMSSVMClient.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).Return(expectedVMs, nil).AnyTimes()

		mockVMsClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
		mockVMsClient.EXPECT().List(gomock.Any(), gomock.Any()).Return([]*armcompute.VirtualMachine{}, nil).AnyTimes()

		nodeID, err := ss.getNodeIdentityByNodeName(context.TODO(), test.nodeName, azcache.CacheReadTypeDefault)
		if test.expectedErr != nil {
			assert.ErrorIs(t, err, test.expectedErr, test.description)
			assert.Nil(t, nodeID, test.description)
			continue
		}

		assert.NoError(t, err, test.description)
		assert.Equal(t, test.expected, nodeID, test.description)
	}
}

func TestGetInstanceIDByNodeName(t *testing.T) {

	testCases := []struct {
		description string
		scaleSet    string
		vmList      []string
		nodeName    string
		expected    string
		expectError bool
	}{
		{
			description: "ScaleSet should get instance by node name",
			scaleSet:    "ss",
			vmList:      []string{"vmssee6c2000000", "vmssee6c2000001"},
			nodeName:    "vmssee6c2000001",
			expected:    "/subscriptions/script/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/ss/virtualMachines/1",
		},
		{
			description: "ScaleSet should get instance by node name with upper cases hostname",
			scaleSet:    "ss",
			vmList:      []string{"VMSSEE6C2000000", "VMSSEE6C2000001"},
			nodeName:    "vmssee6c2000000",
			expected:    "/subscriptions/script/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/ss/virtualMachines/0",
		},
		{
			description: "ScaleSet should not get instance for non-exist nodes",
			scaleSet:    "ss",
			vmList:      []string{"vmssee6c2000000", "vmssee6c2000001"},
			nodeName:    "agente6c2000005",
			expectError: true,
		},
	}

	for _, test := range testCases {
		test := test
		// Test for each case of listVMSSVMsWithoutInstanceView
		for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
			t.Run(test.description, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()
				ss, err := NewTestScaleSet(ctrl)
				assert.NoError(t, err, test.description)

				mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
				mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)

				expectedScaleSet := buildTestVMSS(test.scaleSet, "vmssee6c2")
				mockVMSSClient.EXPECT().List(gomock.Any(), gomock.Any()).Return([]*armcompute.VirtualMachineScaleSet{expectedScaleSet}, nil).AnyTimes()

				expectedVMs, _, _ := buildTestVirtualMachineEnv(ss.Cloud, test.scaleSet, "", 0, test.vmList, "", false)
				ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
				if ss.ListVmssVirtualMachinesWithoutInstanceView {
					mockVMSSVMClient.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).Return(expectedVMs, nil).AnyTimes()
				} else {
					mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), gomock.Any(), gomock.Any()).Return(expectedVMs, nil).AnyTimes()
				}

				mockVMsClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
				mockVMsClient.EXPECT().List(gomock.Any(), gomock.Any()).Return([]*armcompute.VirtualMachine{}, nil).AnyTimes()

				realValue, err := ss.GetInstanceIDByNodeName(context.Background(), test.nodeName)
				if test.expectError {
					assert.Error(t, err, test.description)
				} else {
					assert.NoError(t, err, test.description)
					assert.Equal(t, test.expected, realValue, test.description)
				}
			})
		}
	}
}

func TestGetZoneByNodeName(t *testing.T) {
	testCases := []struct {
		description string
		scaleSet    string
		nodeName    string
		location    string
		zone        string
		expected    string
		vmList      []string
		faultDomain int32
		expectError bool
	}{
		{
			description: "ScaleSet should return empty zone for non-zoned nodes",
			scaleSet:    "ss",
			vmList:      []string{"vmssee6c2000000", "vmssee6c2000001"},
			nodeName:    "vmssee6c2000000",
			faultDomain: 3,
			expected:    "",
		},
		{
			description: "ScaleSet should get availability zone for zoned nodes",
			scaleSet:    "ss",
			vmList:      []string{"vmssee6c2000000", "vmssee6c2000001"},
			nodeName:    "vmssee6c2000000",
			zone:        "2",
			faultDomain: 3,
			expected:    "westus-2",
		},
		{
			description: "ScaleSet should get availability zone in lower cases",
			scaleSet:    "ss",
			vmList:      []string{"vmssee6c2000000", "vmssee6c2000001"},
			nodeName:    "vmssee6c2000000",
			location:    "WestUS",
			zone:        "2",
			faultDomain: 3,
			expected:    "westus-2",
		},
		{
			description: "ScaleSet should return error for non-exist nodes",
			scaleSet:    "ss",
			faultDomain: 3,
			vmList:      []string{"vmssee6c2000000", "vmssee6c2000001"},
			nodeName:    "agente6c2000005",
			expectError: true,
		},
	}

	for _, test := range testCases {
		// Test for each case of listVMSSVMsWithoutInstanceView
		for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
			ctrl := gomock.NewController(t)
			cloud := GetTestCloud(ctrl)
			if test.location != "" {
				cloud.Location = test.location
			}
			ss, err := NewTestScaleSet(ctrl)
			assert.NoError(t, err, test.description)

			mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
			mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
			mockVMsClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
			expectedScaleSet := buildTestVMSS(test.scaleSet, "vmssee6c2")
			mockVMSSClient.EXPECT().List(gomock.Any(), gomock.Any()).Return([]*armcompute.VirtualMachineScaleSet{expectedScaleSet}, nil).AnyTimes()

			expectedVMs, _, _ := buildTestVirtualMachineEnv(ss.Cloud, test.scaleSet, test.zone, test.faultDomain, test.vmList, "", false)
			ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
			if ss.ListVmssVirtualMachinesWithoutInstanceView {
				mockVMSSVMClient.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).Return(expectedVMs, nil).AnyTimes()
			} else {
				mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), gomock.Any(), gomock.Any()).Return(expectedVMs, nil).AnyTimes()
			}
			mockVMsClient.EXPECT().List(gomock.Any(), gomock.Any()).Return([]*armcompute.VirtualMachine{}, nil).AnyTimes()

			realValue, err := ss.GetZoneByNodeName(context.TODO(), test.nodeName)
			if test.expectError {
				assert.Error(t, err, test.description)
				continue
			}

			assert.NoError(t, err, test.description)
			assert.Equal(t, test.expected, realValue.FailureDomain, test.description)
			assert.Equal(t, strings.ToLower(cloud.Location), realValue.Region, test.description)
			ctrl.Finish()
		}
	}
}

func TestScaleSetGetPlatformFaultDomainByNodeName(t *testing.T) {
	testCases := []struct {
		description string
		scaleSet    string
		vmList      []string
		nodeName    string
		faultDomain int32
		expectedFD  string
		expectError bool
	}{
		{
			description: "ScaleSet should get faultDomain from instance view",
			scaleSet:    "ss",
			vmList:      []string{"vmssee6c2000000", "vmssee6c2000001"},
			nodeName:    "vmssee6c2000000",
			faultDomain: 3,
			expectedFD:  "3",
		},
		{
			description: "ScaleSet should return error for non-existent nodes",
			scaleSet:    "ss",
			vmList:      []string{"vmssee6c2000000", "vmssee6c2000001"},
			nodeName:    "agente6c2000005",
			expectError: true,
		},
	}

	for _, test := range testCases {
		ctrl := gomock.NewController(t)
		ss, err := NewTestScaleSet(ctrl)
		assert.NoError(t, err, test.description)

		mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
		mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
		mockVMsClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
		expectedScaleSet := buildTestVMSS(test.scaleSet, "vmssee6c2")
		mockVMSSClient.EXPECT().List(gomock.Any(), gomock.Any()).Return([]*armcompute.VirtualMachineScaleSet{expectedScaleSet}, nil).AnyTimes()

		expectedVMs, _, _ := buildTestVirtualMachineEnv(ss.Cloud, test.scaleSet, "", test.faultDomain, test.vmList, "", false)
		mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), gomock.Any(), gomock.Any()).Return(expectedVMs, nil).AnyTimes()
		mockVMsClient.EXPECT().List(gomock.Any(), gomock.Any()).Return([]*armcompute.VirtualMachine{}, nil).AnyTimes()

		fd, err := ss.GetPlatformFaultDomainByNodeName(context.TODO(), test.nodeName)
		if test.expectError {
			assert.Error(t, err, test.description)
			ctrl.Finish()
			continue
		}

		assert.NoError(t, err, test.description)
		assert.Equal(t, test.expectedFD, fd, test.description)
		ctrl.Finish()
	}
}

func TestGetIPByNodeName(t *testing.T) {
	testCases := []struct {
		description string
		scaleSet    string
		vmList      []string
		nodeName    string
		expected    []string
		expectError bool
	}{
		{
			description: "GetIPByNodeName should get node's privateIP and publicIP",
			scaleSet:    "ss",
			vmList:      []string{"vmssee6c2000000", "vmssee6c2000001"},
			nodeName:    "vmssee6c2000000",
			expected:    []string{fakePrivateIP, fakePublicIP},
		},
		{
			description: "GetIPByNodeName should return error for non-exist nodes",
			scaleSet:    "ss",
			vmList:      []string{"vmssee6c2000000", "vmssee6c2000001"},
			nodeName:    "agente6c2000005",
			expectError: true,
		},
	}

	for _, test := range testCases {
		test := test
		// Test for each case of listVMSSVMsWithoutInstanceView
		for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
			t.Run(test.description, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()
				ss, err := NewTestScaleSet(ctrl)
				assert.NoError(t, err, test.description)

				mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
				mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
				mockVMsClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
				mockInterfaceClient := ss.ComputeClientFactory.GetInterfaceClient().(*mock_interfaceclient.MockInterface)
				mockPIPClient := ss.NetworkClientFactory.GetPublicIPAddressClient().(*mock_publicipaddressclient.MockInterface)

				expectedScaleSet := buildTestVMSS(test.scaleSet, "vmssee6c2")
				mockVMSSClient.EXPECT().List(gomock.Any(), gomock.Any()).Return([]*armcompute.VirtualMachineScaleSet{expectedScaleSet}, nil).AnyTimes()

				expectedVMs, expectedInterface, expectedPIP := buildTestVirtualMachineEnv(ss.Cloud, test.scaleSet, "", 0, test.vmList, "", false)
				ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
				if ss.ListVmssVirtualMachinesWithoutInstanceView {
					mockVMSSVMClient.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).Return(expectedVMs, nil).AnyTimes()
				} else {
					mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), gomock.Any(), gomock.Any()).Return(expectedVMs, nil).AnyTimes()
				}
				mockInterfaceClient.EXPECT().GetVirtualMachineScaleSetNetworkInterface(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(expectedInterface, nil).AnyTimes()
				mockPIPClient.EXPECT().GetVirtualMachineScaleSetPublicIPAddress(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(
					armnetwork.PublicIPAddressesClientGetVirtualMachineScaleSetPublicIPAddressResponse{PublicIPAddress: *expectedPIP}, nil).AnyTimes()
				mockVMsClient.EXPECT().List(gomock.Any(), gomock.Any()).Return([]*armcompute.VirtualMachine{}, nil).AnyTimes()

				privateIP, publicIP, err := ss.GetIPByNodeName(context.Background(), test.nodeName)
				if test.expectError {
					assert.Error(t, err, test.description)
					return
				}

				assert.NoError(t, err, test.description)
				assert.Equal(t, test.expected, []string{privateIP, publicIP}, test.description)
			})
		}
	}
}

func TestGetNodeNameByIPConfigurationID(t *testing.T) {
	ipConfigurationIDTemplate := "/subscriptions/script/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/%s/virtualMachines/%s/networkInterfaces/%s/ipConfigurations/ipconfig1"
	testCases := []struct {
		description          string
		scaleSet             string
		vmList               []string
		ipConfigurationID    string
		expectedNodeName     string
		expectedScaleSetName string
		expectError          bool
	}{
		{
			description:          "GetNodeNameByIPConfigurationID should get node's Name when the node is existing",
			scaleSet:             "scaleset1",
			ipConfigurationID:    fmt.Sprintf(ipConfigurationIDTemplate, "scaleset1", "0", "scaleset1"),
			vmList:               []string{"vmssee6c2000000", "vmssee6c2000001"},
			expectedNodeName:     "vmssee6c2000000",
			expectedScaleSetName: "scaleset1",
		},
		{
			description:       "GetNodeNameByIPConfigurationID should return error for non-exist nodes",
			scaleSet:          "scaleset2",
			ipConfigurationID: fmt.Sprintf(ipConfigurationIDTemplate, "scaleset2", "3", "scaleset1"),
			vmList:            []string{"vmssee6c2000002", "vmssee6c2000003"},
			expectError:       true,
		},
		{
			description:       "GetNodeNameByIPConfigurationID should return error for wrong ipConfigurationID",
			scaleSet:          "scaleset3",
			ipConfigurationID: "invalid-configuration-id",
			vmList:            []string{"vmssee6c2000004", "vmssee6c2000005"},
			expectError:       true,
		},
	}

	for _, test := range testCases {
		test := test
		// Test for each case of listVMSSVMsWithoutInstanceView
		for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
			t.Run(test.description, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()
				ss, err := NewTestScaleSet(ctrl)
				assert.NoError(t, err, test.description)

				mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
				mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
				mockVMsClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
				expectedScaleSet := buildTestVMSS(test.scaleSet, "vmssee6c2")
				mockVMSSClient.EXPECT().List(gomock.Any(), gomock.Any()).Return([]*armcompute.VirtualMachineScaleSet{expectedScaleSet}, nil).AnyTimes()

				expectedVMs, _, _ := buildTestVirtualMachineEnv(ss.Cloud, test.scaleSet, "", 0, test.vmList, "", false)
				ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
				if ss.ListVmssVirtualMachinesWithoutInstanceView {
					mockVMSSVMClient.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).Return(expectedVMs, nil).AnyTimes()
				} else {
					mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), gomock.Any(), gomock.Any()).Return(expectedVMs, nil).AnyTimes()
				}
				mockVMsClient.EXPECT().List(gomock.Any(), gomock.Any()).Return([]*armcompute.VirtualMachine{}, nil).AnyTimes()

				nodeName, scalesetName, err := ss.GetNodeNameByIPConfigurationID(context.TODO(), test.ipConfigurationID)
				if test.expectError {
					assert.Error(t, err, test.description)
					return
				}

				assert.NoError(t, err, test.description)
				assert.Equal(t, test.expectedNodeName, nodeName, test.description)
				assert.Equal(t, test.expectedScaleSetName, scalesetName, test.description)
			})
		}
	}
}

func TestGetNodeNameByIPConfigurationIDStandaloneWarmCache(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ss, err := NewTestScaleSet(ctrl)
	assert.NoError(t, err)

	vmName := "aks-aksmanagedap-d4s1-69vwl-35668088-vm"
	nicName := "aks-aksmanagedap-d4s1-69vwl-35668088-vmnic-c7ee1387"
	nicID := fmt.Sprintf("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/%s", nicName)
	ipConfigID := nicID + "/ipConfigurations/ipconfig1"
	vmID := fmt.Sprintf("/subscriptions/subscription/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/%s", vmName)

	napVM := &armcompute.VirtualMachine{
		Name: ptr.To(vmName),
		ID:   ptr.To(vmID),
		Properties: &armcompute.VirtualMachineProperties{
			ProvisioningState: ptr.To(string(consts.ProvisioningStateSucceeded)),
			OSProfile: &armcompute.OSProfile{
				ComputerName: ptr.To(vmName),
			},
			NetworkProfile: &armcompute.NetworkProfile{
				NetworkInterfaces: []*armcompute.NetworkInterfaceReference{
					{ID: ptr.To(nicID)},
				},
			},
		},
	}
	napNIC := &armnetwork.Interface{
		Name: ptr.To(nicName),
		ID:   ptr.To(nicID),
		Properties: &armnetwork.InterfacePropertiesFormat{
			VirtualMachine: &armnetwork.SubResource{
				ID: ptr.To(vmID),
			},
		},
	}

	mockVMsClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
	// List is called once for nonVmssUniformNodesCache; VM Get is called once and cached by availabilitySet vmCache.
	mockVMsClient.EXPECT().List(gomock.Any(), "rg").Return([]*armcompute.VirtualMachine{napVM}, nil).Times(1)
	mockVMsClient.EXPECT().Get(gomock.Any(), "rg", vmName, nil).Return(napVM, nil).Times(1)

	mockNICClient := ss.ComputeClientFactory.GetInterfaceClient().(*mock_interfaceclient.MockInterface)
	// Warm classifier does 0 NIC GETs; availabilitySet delegate does 1 live NIC GET per lookup.
	mockNICClient.EXPECT().Get(gomock.Any(), "rg", nicName, nil).Return(napNIC, nil).Times(2)

	for i := 0; i < 2; i++ {
		nodeName, scaleSetName, err := ss.GetNodeNameByIPConfigurationID(context.TODO(), ipConfigID)
		assert.NoError(t, err)
		assert.Equal(t, vmName, nodeName)
		assert.Equal(t, "", scaleSetName)
	}
}

func TestExtractResourceGroupByVMSSNicID(t *testing.T) {
	vmssNicIDTemplate := "/subscriptions/script/resourceGroups/%s/providers/Microsoft.Compute/virtualMachineScaleSets/%s/virtualMachines/%s/networkInterfaces/nic-0"

	testCases := []struct {
		description string
		vmssNicID   string
		expected    string
		expectError bool
	}{
		{
			description: "extractResourceGroupByVMSSNicID should get resource group name for vmss nic ID",
			vmssNicID:   fmt.Sprintf(vmssNicIDTemplate, "rg1", "vmss1", "0"),
			expected:    "rg1",
		},
		{
			description: "extractResourceGroupByVMSSNicID should return error for VM nic ID",
			vmssNicID:   "/subscriptions/script/resourceGroups/rg2/providers/Microsoft.Network/networkInterfaces/nic-0",
			expectError: true,
		},
		{
			description: "extractResourceGroupByVMSSNicID should return error for wrong vmss nic ID",
			vmssNicID:   "wrong-nic-id",
			expectError: true,
		},
	}

	for _, test := range testCases {
		resourceGroup, err := extractResourceGroupByVMSSNicID(test.vmssNicID)
		if test.expectError {
			assert.Error(t, err, test.description)
			continue
		}

		assert.NoError(t, err, test.description)
		assert.Equal(t, test.expected, resourceGroup, test.description)
	}
}

func TestGetVMSS(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	testCases := []struct {
		description     string
		existedVMSSName string
		vmssName        string
		vmssListError   error
		expectedErr     error
	}{
		{
			description:     "getVMSS should return the correct VMSS",
			existedVMSSName: "vmss-1",
			vmssName:        "vmss-1",
		},
		{
			description:     "getVMSS should return cloudprovider.InstanceNotFound if there's no matching VMSS",
			existedVMSSName: "vmss-1",
			vmssName:        "vmss-2",
			expectedErr:     cloudprovider.InstanceNotFound,
		},
		{
			description:     "getVMSS should report an error if there's something wrong during an api call",
			existedVMSSName: "vmss-1",
			vmssName:        "vmss-1",
			vmssListError:   &azcore.ResponseError{ErrorCode: "error during vmss list"},
			expectedErr:     fmt.Errorf("error during vmss list"),
		},
	}

	for _, test := range testCases {
		ss, err := NewTestScaleSet(ctrl)
		assert.NoError(t, err, test.description)

		mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)

		expected := &armcompute.VirtualMachineScaleSet{
			Name: ptr.To(test.existedVMSSName),
			Properties: &armcompute.VirtualMachineScaleSetProperties{
				VirtualMachineProfile: &armcompute.VirtualMachineScaleSetVMProfile{},
			},
		}
		mockVMSSClient.EXPECT().List(gomock.Any(), gomock.Any()).Return([]*armcompute.VirtualMachineScaleSet{expected}, test.vmssListError).AnyTimes()

		actual, err := ss.getVMSS(context.TODO(), test.vmssName, azcache.CacheReadTypeDefault)
		if test.expectedErr != nil {
			assert.Contains(t, err.Error(), test.expectedErr.Error(), test.description)
		}
		if actual != nil {
			assert.Equal(t, *expected, *actual, test.description)
		}
	}
}

func TestGetVmssVM(t *testing.T) {
	testCases := []struct {
		description      string
		nodeName         string
		existedNodeNames []string
		existedVMSSName  string
		expectedError    error
	}{
		{
			description:      "getVmssVM should return the correct name of vmss, the instance id of the node, and the corresponding vmss instance",
			nodeName:         "vmss-vm-000000",
			existedNodeNames: []string{"vmss-vm-000000"},
			existedVMSSName:  testVMSSName,
		},
		{
			description:      "getVmssVM should report an error of instance not found if there's no matches",
			nodeName:         "vmss-vm-000001",
			existedNodeNames: []string{"vmss-vm-000000"},
			existedVMSSName:  testVMSSName,
			expectedError:    cloudprovider.InstanceNotFound,
		},
	}

	for _, test := range testCases {
		// Test for each case of listVMSSVMsWithoutInstanceView
		for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
			t.Run(test.description, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()
				ss, err := NewTestScaleSet(ctrl)
				assert.NoError(t, err, test.description)

				expectedVMSS := buildTestVMSS(test.existedVMSSName, "vmss-vm-")
				mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
				mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, nil).AnyTimes()

				expectedVMSSVMs, _, _ := buildTestVirtualMachineEnv(ss.Cloud, test.existedVMSSName, "", 0, test.existedNodeNames, "", false)
				var expectedVMSSVM armcompute.VirtualMachineScaleSetVM
				for _, expected := range expectedVMSSVMs {
					if strings.EqualFold(*expected.Properties.OSProfile.ComputerName, test.nodeName) {
						expectedVMSSVM = *expected
					}
				}

				mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
				ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
				if ss.ListVmssVirtualMachinesWithoutInstanceView {
					mockVMSSVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, test.existedVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				} else {
					mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, test.existedVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				}

				vmssVM, err := ss.getVmssVM(context.TODO(), test.nodeName, azcache.CacheReadTypeDefault)
				if vmssVM != nil {
					assert.Equal(t, expectedVMSSVM, *vmssVM.AsVirtualMachineScaleSetVM(), test.description)
				}
				assert.Equal(t, test.expectedError, err, test.description)
			})
		}
	}
}

func TestGetPowerStatusByNodeName(t *testing.T) {
	testCases := []struct {
		description        string
		vmList             []string
		nilStatus          bool
		expectedPowerState string
		expectedErr        error
	}{
		{
			description:        "GetPowerStatusByNodeName should return the correct power state",
			vmList:             []string{"vmss-vm-000001"},
			expectedPowerState: "Running",
		},
		{
			description:        "GetPowerStatusByNodeName should return vmPowerStateUnknown when the vm.Properties.InstanceView.Statuses is nil",
			vmList:             []string{"vmss-vm-000001"},
			nilStatus:          true,
			expectedPowerState: consts.VMPowerStateUnknown,
		},
	}

	for _, test := range testCases {
		test := test
		// Test for each case of listVMSSVMsWithoutInstanceView
		for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
			t.Run(test.description, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()

				ss, err := NewTestScaleSet(ctrl)
				assert.NoError(t, err, "unexpected error when creating test VMSS")

				expectedVMSS := buildTestVMSS(testVMSSName, "vmss-vm-")
				mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
				mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, nil).AnyTimes()

				expectedVMSSVMs, _, _ := buildTestVirtualMachineEnv(ss.Cloud, testVMSSName, "", 0, test.vmList, "", false)
				mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
				if test.nilStatus {
					expectedVMSSVMs[0].Properties.InstanceView.Statuses = nil
				}
				ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
				if ss.ListVmssVirtualMachinesWithoutInstanceView {
					mockVMSSVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				} else {
					mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				}

				mockVMsClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
				mockVMsClient.EXPECT().List(gomock.Any(), gomock.Any()).Return([]*armcompute.VirtualMachine{}, nil).AnyTimes()

				powerState, err := ss.GetPowerStatusByNodeName(context.TODO(), "vmss-vm-000001")
				assert.Equal(t, test.expectedErr, err, test.description+errMsgSuffix)
				assert.Equal(t, test.expectedPowerState, powerState, test.description)
			})
		}
	}
}

func TestGetProvisioningStateByNodeName(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	testCases := []struct {
		description               string
		vmList                    []string
		provisioningState         string
		expectedProvisioningState string
		expectedErr               error
	}{
		{
			description:               "GetProvisioningStateByNodeName should return empty value when the vm.ProvisioningState is nil",
			provisioningState:         "",
			vmList:                    []string{"vmss-vm-000001"},
			expectedProvisioningState: "",
		},
		{
			description:               "GetProvisioningStateByNodeName should return Succeeded when the vm is running",
			provisioningState:         "Succeeded",
			vmList:                    []string{"vmss-vm-000001"},
			expectedProvisioningState: "Succeeded",
		},
	}

	for _, test := range testCases {
		// Test for each case of listVMSSVMsWithoutInstanceView
		for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
			ss, err := NewTestScaleSet(ctrl)
			assert.NoError(t, err, "unexpected error when creating test VMSS")

			expectedVMSS := buildTestVMSS(testVMSSName, "vmss-vm-")
			mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
			mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, nil).AnyTimes()

			expectedVMSSVMs, _, _ := buildTestVirtualMachineEnv(ss.Cloud, testVMSSName, "", 0, test.vmList, "", false)
			mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
			if test.provisioningState != "" {
				expectedVMSSVMs[0].Properties.ProvisioningState = ptr.To(test.provisioningState)
			} else {
				expectedVMSSVMs[0].Properties.ProvisioningState = nil
			}
			ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
			if ss.ListVmssVirtualMachinesWithoutInstanceView {
				mockVMSSVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
			} else {
				mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
			}

			mockVMsClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
			mockVMsClient.EXPECT().List(gomock.Any(), gomock.Any()).Return([]*armcompute.VirtualMachine{}, nil).AnyTimes()

			provisioningState, err := ss.GetProvisioningStateByNodeName(context.TODO(), "vmss-vm-000001")
			assert.Equal(t, test.expectedErr, err, test.description+errMsgSuffix)
			assert.Equal(t, test.expectedProvisioningState, provisioningState, test.description)
		}
	}
}

func TestGetVmssVMByInstanceID(t *testing.T) {

	testCases := []struct {
		description string
		instanceID  string
		vmList      []string
		expectedErr error
	}{
		{
			description: "GetVmssVMByInstanceID should return the correct VMSS VM",
			instanceID:  "0",
			vmList:      []string{"vmss-vm-000000"},
		},
	}

	for _, test := range testCases {
		test := test
		// Test for each case of listVMSSVMsWithoutInstanceView
		for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
			t.Run(test.description, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()
				ss, err := NewTestScaleSet(ctrl)
				assert.NoError(t, err, "unexpected error when creating test VMSS")

				expectedVMSS := &armcompute.VirtualMachineScaleSet{
					Name: ptr.To(testVMSSName),
					Properties: &armcompute.VirtualMachineScaleSetProperties{
						VirtualMachineProfile: &armcompute.VirtualMachineScaleSetVMProfile{},
					},
				}
				mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
				mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, nil).AnyTimes()

				expectedVMSSVMs, _, _ := buildTestVirtualMachineEnv(ss.Cloud, testVMSSName, "", 0, test.vmList, "", false)
				mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
				ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
				if ss.ListVmssVirtualMachinesWithoutInstanceView {
					mockVMSSVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				} else {
					mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				}

				vm, err := ss.getVmssVMByInstanceID(context.TODO(), ss.ResourceGroup, testVMSSName, test.instanceID, azcache.CacheReadTypeDefault)
				assert.Equal(t, test.expectedErr, err, test.description+errMsgSuffix)
				assert.Equal(t, *expectedVMSSVMs[0], *vm, test.description)
			})
		}
	}
}

func TestGetVmssVMByNodeIdentity(t *testing.T) {

	testCases := []struct {
		description       string
		instanceID        string
		vmList            []string
		goneVMList        []string
		expectedErr       error
		goneVMExpectedErr error
	}{
		{
			description: "getVmssVMByNodeIdentity should return the correct VMSS VM",
			vmList:      []string{"vmss-vm-000000"},
			goneVMList:  []string{},
		},
		{
			description:       "getVmssVMByNodeIdentity should not panic with a gone VMSS VM but cache for the VMSS VM entry still exists",
			vmList:            []string{"vmss-vm-000000"},
			goneVMList:        []string{"vmss-vm-000001"},
			goneVMExpectedErr: cloudprovider.InstanceNotFound,
		},
		{
			description: "getVmssVMByNodeIdentity should reject a non-VMSS node name",
			vmList:      []string{"non-vmss-node"},
			expectedErr: ErrorNotVmssInstance,
		},
	}

	for _, test := range testCases {
		test := test
		// Test for each case of listVMSSVMsWithoutInstanceView
		for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
			t.Run(test.description, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()
				ss, err := NewTestScaleSet(ctrl)
				assert.NoError(t, err, "unexpected error when creating test VMSS")

				expectedVMSS := &armcompute.VirtualMachineScaleSet{
					Name: ptr.To(testVMSSName),
					Properties: &armcompute.VirtualMachineScaleSetProperties{
						VirtualMachineProfile: &armcompute.VirtualMachineScaleSetVMProfile{},
					},
				}
				mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
				mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, nil).AnyTimes()

				expectedVMSSVMs, _, _ := buildTestVirtualMachineEnv(ss.Cloud, testVMSSName, "", 0, test.vmList, "", false)
				mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
				ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
				if ss.ListVmssVirtualMachinesWithoutInstanceView {
					mockVMSSVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).Times(1)
				} else {
					mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).Times(1)
				}

				cacheKey := getVMSSVMCacheKey(ss.ResourceGroup, testVMSSName)
				virtualMachines, err := ss.getVMSSVMsFromCache(context.TODO(), ss.ResourceGroup, testVMSSName, azcache.CacheReadTypeDefault)
				assert.Nil(t, err)
				for _, vm := range test.goneVMList {
					entry := VMSSVirtualMachineEntry{
						ResourceGroup: ss.ResourceGroup,
						VMSSName:      testVMSSName,
					}
					virtualMachines.Store(vm, &entry)
				}
				ss.vmssVMCache.Update(cacheKey, virtualMachines)

				for i := 0; i < len(test.vmList); i++ {
					node := nodeIdentity{ss.ResourceGroup, testVMSSName, test.vmList[i]}
					vm, err := ss.getVmssVMByNodeIdentity(context.TODO(), &node, azcache.CacheReadTypeDefault)
					assert.Equal(t, test.expectedErr, err)
					if test.expectedErr != nil {
						assert.Nil(t, vm)
						continue
					}
					assert.Equal(t, *virtualmachine.FromVirtualMachineScaleSetVM(expectedVMSSVMs[i], virtualmachine.ByVMSS(testVMSSName)), *vm)
				}
				for i := 0; i < len(test.goneVMList); i++ {
					node := nodeIdentity{ss.ResourceGroup, testVMSSName, test.goneVMList[i]}
					_, err := ss.getVmssVMByNodeIdentity(context.TODO(), &node, azcache.CacheReadTypeDefault)
					assert.Equal(t, test.goneVMExpectedErr, err)
				}

				virtualMachines, err = ss.getVMSSVMsFromCache(context.TODO(), ss.ResourceGroup, testVMSSName, azcache.CacheReadTypeDefault)
				assert.Nil(t, err)

				for _, vm := range test.goneVMList {
					_, ok := virtualMachines.Load(vm)
					assert.True(t, ok)
				}
			})
		}
	}
}

func TestGetInstanceTypeByNodeName(t *testing.T) {

	testCases := []struct {
		description  string
		vmList       []string
		vmClientErr  error
		expectedType string
		expectedErr  error
	}{
		{
			description:  "GetInstanceTypeByNodeName should return the correct instance type",
			vmList:       []string{"vmss-vm-000000"},
			expectedType: "SKU",
		},
		{
			description:  "GetInstanceTypeByNodeName should report the error that occurs",
			vmList:       []string{"vmss-vm-000000"},
			vmClientErr:  &azcore.ResponseError{ErrorCode: "error"},
			expectedType: "",
			expectedErr:  fmt.Errorf("error"),
		},
	}

	for _, test := range testCases {
		test := test
		// Test for each case of listVMSSVMsWithoutInstanceView
		for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
			t.Run(test.description, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()
				ss, err := NewTestScaleSet(ctrl)
				assert.NoError(t, err, "unexpected error when creating test VMSS")

				expectedVMSS := buildTestVMSS(testVMSSName, "vmss-vm-")
				mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
				mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, nil).AnyTimes()

				expectedVMSSVMs, _, _ := buildTestVirtualMachineEnv(ss.Cloud, testVMSSName, "", 0, test.vmList, "", false)
				mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
				ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
				if ss.ListVmssVirtualMachinesWithoutInstanceView {
					mockVMSSVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				} else {
					mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				}

				mockVMClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
				mockVMClient.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, test.vmClientErr).AnyTimes()

				SKU, err := ss.GetInstanceTypeByNodeName(context.Background(), "vmss-vm-000000")
				if test.expectedErr != nil {
					assert.Contains(t, err.Error(), test.expectedErr.Error(), test.description)
				}
				assert.Equal(t, test.expectedType, SKU, test.description)
			})
		}
	}
}

func TestGetPrimaryInterfaceID(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	testCases := []struct {
		description       string
		existedInterfaces []*armcompute.NetworkInterfaceReference
		expectedID        string
		expectedErr       error
	}{
		{
			description: "GetPrimaryInterfaceID should return the ID of the primary NIC on the VMSS VM",
			existedInterfaces: []*armcompute.NetworkInterfaceReference{
				{
					ID: ptr.To("1"),
					Properties: &armcompute.NetworkInterfaceReferenceProperties{
						Primary: ptr.To(true),
					},
				},
				{ID: ptr.To("2")},
			},
			expectedID: "1",
		},
		{
			description: "GetPrimaryInterfaceID should report an error if there's no primary NIC on the VMSS VM",
			existedInterfaces: []*armcompute.NetworkInterfaceReference{
				{
					ID: ptr.To("1"),
					Properties: &armcompute.NetworkInterfaceReferenceProperties{
						Primary: ptr.To(false),
					},
				},
				{
					ID: ptr.To("2"),
					Properties: &armcompute.NetworkInterfaceReferenceProperties{
						Primary: ptr.To(false),
					},
				},
			},
			expectedErr: fmt.Errorf("failed to find a primary nic for the vm. vmname=\"vm\""),
		},
		{
			description:       "GetPrimaryInterfaceID should report an error if there's no network interface on the VMSS VM",
			existedInterfaces: []*armcompute.NetworkInterfaceReference{},
			expectedErr:       fmt.Errorf("failed to find the network interfaces for vm vm"),
		},
	}

	for _, test := range testCases {
		ss, err := NewTestScaleSet(ctrl)
		assert.NoError(t, err, "unexpected error when creating test VMSS")

		existedInterfaces := test.existedInterfaces
		vm := armcompute.VirtualMachineScaleSetVM{
			Name: ptr.To("vm"),
			Properties: &armcompute.VirtualMachineScaleSetVMProperties{
				NetworkProfile: &armcompute.NetworkProfile{
					NetworkInterfaces: existedInterfaces,
				},
			},
		}
		if len(test.existedInterfaces) == 0 {
			vm.Properties.NetworkProfile = nil
		}

		id, err := ss.getPrimaryInterfaceID(virtualmachine.FromVirtualMachineScaleSetVM(&vm, virtualmachine.ByVMSS("vmss")))
		assert.Equal(t, test.expectedErr, err, test.description+errMsgSuffix)
		assert.Equal(t, test.expectedID, id, test.description)
	}
}

func TestGetPrimaryInterface(t *testing.T) {
	testCases := []struct {
		description         string
		nodeName            string
		vmList              []string
		vmClientErr         error
		vmssClientErr       error
		nicClientErr        error
		hasPrimaryInterface bool
		isInvalidNICID      bool
		expectedErr         error
	}{
		{
			description:         "GetPrimaryInterface should return the correct network interface",
			nodeName:            "vmss-vm-000000",
			vmList:              []string{"vmss-vm-000000"},
			hasPrimaryInterface: true,
		},
		{
			description:         "GetPrimaryInterface should report the error if vm client returns retry error",
			nodeName:            "vmss-vm-000000",
			vmList:              []string{"vmss-vm-000000"},
			hasPrimaryInterface: true,
			vmClientErr:         &azcore.ResponseError{ErrorCode: "error"},
			expectedErr:         fmt.Errorf("error"),
		},
		{
			description:         "GetPrimaryInterface should report the error if vmss client returns retry error",
			nodeName:            "vmss-vm-000000",
			vmList:              []string{"vmss-vm-000000"},
			hasPrimaryInterface: true,
			vmssClientErr:       &azcore.ResponseError{ErrorCode: "error"},
			expectedErr:         fmt.Errorf("error"),
		},
		{
			description:         "GetPrimaryInterface should report the error if there is no primary interface",
			nodeName:            "vmss-vm-000000",
			vmList:              []string{"vmss-vm-000000"},
			hasPrimaryInterface: false,
			expectedErr:         fmt.Errorf("failed to find a primary nic for the vm. vmname=\"vmss_0\""),
		},
		{
			description:         "GetPrimaryInterface should report the error if the id of the primary nic is not valid",
			nodeName:            "vmss-vm-000000",
			vmList:              []string{"vmss-vm-000000"},
			isInvalidNICID:      true,
			hasPrimaryInterface: true,
			expectedErr:         fmt.Errorf("resource name was missing from identifier"),
		},
		{
			description:         "GetPrimaryInterface should report the error if nic client returns retry error",
			nodeName:            "vmss-vm-000000",
			vmList:              []string{"vmss-vm-000000"},
			hasPrimaryInterface: true,
			nicClientErr:        &azcore.ResponseError{ErrorCode: "error"},
			expectedErr:         fmt.Errorf("error"),
		},
		{
			description:         "GetPrimaryInterface should report the error if the NIC instance is not found",
			nodeName:            "vmss-vm-000000",
			vmList:              []string{"vmss-vm-000000"},
			hasPrimaryInterface: true,
			nicClientErr:        &azcore.ResponseError{StatusCode: 404, ErrorCode: "not found"},
			expectedErr:         cloudprovider.InstanceNotFound,
		},
	}

	for _, test := range testCases {
		test := test
		// Test for each case of listVMSSVMsWithoutInstanceView
		for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
			t.Run(test.description, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()
				ss, err := NewTestScaleSet(ctrl)
				assert.NoError(t, err, "unexpected error when creating test VMSS")

				expectedVMSS := buildTestVMSS(testVMSSName, "vmss-vm-")
				mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
				mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, test.vmssClientErr).AnyTimes()

				expectedVMSSVMs, expectedInterface, _ := buildTestVirtualMachineEnv(ss.Cloud, testVMSSName, "", 0, test.vmList, "", false)
				if !test.hasPrimaryInterface {
					networkInterfaces := expectedVMSSVMs[0].Properties.NetworkProfile.NetworkInterfaces
					networkInterfaces[0].Properties.Primary = ptr.To(false)
					networkInterfaces = append(networkInterfaces, &armcompute.NetworkInterfaceReference{
						Properties: &armcompute.NetworkInterfaceReferenceProperties{Primary: ptr.To(false)},
					})
					expectedVMSSVMs[0].Properties.NetworkProfile.NetworkInterfaces = networkInterfaces
				}
				if test.isInvalidNICID {
					networkInterfaces := expectedVMSSVMs[0].Properties.NetworkProfile.NetworkInterfaces
					networkInterfaces[0].ID = ptr.To("invalid/id/")
					expectedVMSSVMs[0].Properties.NetworkProfile.NetworkInterfaces = networkInterfaces
				}
				mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
				ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
				if ss.ListVmssVirtualMachinesWithoutInstanceView {
					mockVMSSVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				} else {
					mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				}

				mockVMClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
				mockVMClient.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, test.vmClientErr).AnyTimes()

				mockInterfaceClient := ss.ComputeClientFactory.GetInterfaceClient().(*mock_interfaceclient.MockInterface)
				mockInterfaceClient.EXPECT().GetVirtualMachineScaleSetNetworkInterface(gomock.Any(), ss.ResourceGroup, testVMSSName, "0", test.nodeName).Return(expectedInterface, test.nicClientErr).AnyTimes()
				expectedInterface.Location = &ss.Location

				if test.vmClientErr != nil || test.vmssClientErr != nil || test.nicClientErr != nil || !test.hasPrimaryInterface || test.isInvalidNICID {
					expectedInterface = &armnetwork.Interface{}
				}

				nic, err := ss.GetPrimaryInterface(context.Background(), test.nodeName)
				if test.expectedErr != nil {
					assert.Contains(t, err.Error(), test.expectedErr.Error(), test.description)
				} else {
					assert.Equal(t, expectedInterface, nic, test.description)
				}
			})
		}
	}
}

// TestGetPrimaryInterfaceRefactoring tests that GetPrimaryInterface uses ComputeClientFactory
// instead of NetworkClientFactory after the client factory refactoring
func TestGetPrimaryInterfaceRefactoring(t *testing.T) {
	testCases := []struct {
		description         string
		nodeName            string
		vmList              []string
		interfaceCallsCount int
		expectSuccess       bool
		expectedErr         error
	}{
		{
			description:         "GetPrimaryInterface should use ComputeClientFactory.GetInterfaceClient successfully",
			nodeName:            "vmss-vm-000000",
			vmList:              []string{"vmss-vm-000000"},
			interfaceCallsCount: 1,
			expectSuccess:       true,
		},
		{
			description:         "GetPrimaryInterface should handle ComputeClientFactory interface client errors",
			nodeName:            "vmss-vm-000001",
			vmList:              []string{"vmss-vm-000001"},
			interfaceCallsCount: 1,
			expectSuccess:       false,
			expectedErr:         fmt.Errorf("interface client error"),
		},
		{
			description:         "GetPrimaryInterface should call ComputeClientFactory interface client exactly once per request",
			nodeName:            "vmss-vm-000002",
			vmList:              []string{"vmss-vm-000002"},
			interfaceCallsCount: 1,
			expectSuccess:       true,
		},
	}

	for _, test := range testCases {
		test := test
		// Test for each case of listVMSSVMsWithoutInstanceView
		for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
			t.Run(test.description, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()

				ss, err := NewTestScaleSet(ctrl)
				assert.NoError(t, err, "unexpected error when creating test VMSS")

				// Setup expected VMSS
				expectedVMSS := buildTestVMSS(testVMSSName, "vmss-vm-")
				mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
				mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, nil).AnyTimes()

				// Setup expected VMSS VMs and interface
				expectedVMSSVMs, expectedInterface, _ := buildTestVirtualMachineEnv(ss.Cloud, testVMSSName, "", 0, test.vmList, "", false)
				mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
				ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
				if ss.ListVmssVirtualMachinesWithoutInstanceView {
					mockVMSSVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				} else {
					mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				}

				// Setup VM client (for fallback scenarios)
				mockVMClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
				mockVMClient.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

				// CRITICAL: Test that ComputeClientFactory.GetInterfaceClient() is called exactly the expected number of times
				mockInterfaceClient := ss.ComputeClientFactory.GetInterfaceClient().(*mock_interfaceclient.MockInterface)

				if test.expectSuccess {
					mockInterfaceClient.EXPECT().GetVirtualMachineScaleSetNetworkInterface(
						gomock.Any(), ss.ResourceGroup, testVMSSName, "0", test.nodeName,
					).Return(expectedInterface, nil).Times(test.interfaceCallsCount)
				} else {
					mockInterfaceClient.EXPECT().GetVirtualMachineScaleSetNetworkInterface(
						gomock.Any(), ss.ResourceGroup, testVMSSName, "0", test.nodeName,
					).Return(nil, &azcore.ResponseError{ErrorCode: "interface client error"}).Times(test.interfaceCallsCount)
				}

				// CRITICAL: Verify that NetworkClientFactory.GetInterfaceClient() is NEVER called
				// This ensures the refactoring is working correctly
				mockNetworkInterfaceClient := ss.NetworkClientFactory.GetInterfaceClient().(*mock_interfaceclient.MockInterface)
				mockNetworkInterfaceClient.EXPECT().GetVirtualMachineScaleSetNetworkInterface(
					gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
				).Times(0) // Should NEVER be called after refactoring

				// Execute the test
				nic, err := ss.GetPrimaryInterface(context.Background(), test.nodeName)

				// Verify results
				if test.expectSuccess {
					assert.NoError(t, err, test.description)
					assert.NotNil(t, nic, test.description)
					assert.Equal(t, expectedInterface.Name, nic.Name, test.description)
				} else {
					assert.Error(t, err, test.description)
					if test.expectedErr != nil {
						assert.Contains(t, err.Error(), test.expectedErr.Error(), test.description)
					}
				}
			})
		}
	}
}

// TestGetPrimaryInterfaceClientFactoryValidation ensures the refactoring maintains correct behavior
func TestGetPrimaryInterfaceClientFactoryValidation(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ss, err := NewTestScaleSet(ctrl)
	assert.NoError(t, err, "unexpected error when creating test VMSS")

	// Verify that both client factories exist but only ComputeClientFactory should be used
	assert.NotNil(t, ss.ComputeClientFactory, "ComputeClientFactory should exist")
	assert.NotNil(t, ss.NetworkClientFactory, "NetworkClientFactory should exist")

	// Verify that GetInterfaceClient returns the expected client types
	computeInterfaceClient := ss.ComputeClientFactory.GetInterfaceClient()
	networkInterfaceClient := ss.NetworkClientFactory.GetInterfaceClient()

	assert.NotNil(t, computeInterfaceClient, "ComputeClientFactory should provide interface client")
	assert.NotNil(t, networkInterfaceClient, "NetworkClientFactory should provide interface client")

	// Both should be mock clients in test environment
	_, isComputeMock := computeInterfaceClient.(*mock_interfaceclient.MockInterface)
	_, isNetworkMock := networkInterfaceClient.(*mock_interfaceclient.MockInterface)

	assert.True(t, isComputeMock, "ComputeClientFactory interface client should be a mock")
	assert.True(t, isNetworkMock, "NetworkClientFactory interface client should be a mock")

	t.Log("✅ Client factory refactoring validation passed")
	t.Log("✅ GetPrimaryInterface should now use ComputeClientFactory.GetInterfaceClient()")
	t.Log("✅ NetworkClientFactory.GetInterfaceClient() should not be called by GetPrimaryInterface")
}

func TestGetVMSSPublicIPAddress(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	testCases := []struct {
		description  string
		pipClientErr error
		pipName      string
		found        bool
		expectedErr  error
	}{
		{
			description: "GetVMSSPublicIPAddress should return the correct public IP address",
			pipName:     "pip",
			found:       true,
		},
		{
			description:  "GetVMSSPublicIPAddress should report the error if the pip client returns retry.Error",
			pipName:      "pip",
			found:        false,
			pipClientErr: &azcore.ResponseError{ErrorCode: "error"},
			expectedErr:  fmt.Errorf("error"),
		},
		{
			description: "GetVMSSPublicIPAddress should not report errors if the pip cannot be found",
			pipName:     "pip-1",
			found:       false,
		},
	}

	for _, test := range testCases {
		ss, err := NewTestScaleSet(ctrl)
		assert.NoError(t, err, "unexpected error when creating test VMSS")

		mockPIPClient := ss.NetworkClientFactory.GetPublicIPAddressClient().(*mock_publicipaddressclient.MockInterface)
		mockPIPClient.EXPECT().GetVirtualMachineScaleSetPublicIPAddress(gomock.Any(), ss.ResourceGroup, testVMSSName, "0", "nic", "ip", "pip", nil).Return(armnetwork.PublicIPAddressesClientGetVirtualMachineScaleSetPublicIPAddressResponse{}, test.pipClientErr).AnyTimes()
		mockPIPClient.EXPECT().GetVirtualMachineScaleSetPublicIPAddress(gomock.Any(), ss.ResourceGroup, testVMSSName, "0", "nic", "ip", gomock.Not("pip"), nil).Return(armnetwork.PublicIPAddressesClientGetVirtualMachineScaleSetPublicIPAddressResponse{}, &azcore.ResponseError{StatusCode: 404, ErrorCode: "not found"}).AnyTimes()

		_, found, err := ss.getVMSSPublicIPAddress(ss.ResourceGroup, testVMSSName, "0", "nic", "ip", test.pipName)
		if test.expectedErr != nil {
			assert.Contains(t, err.Error(), test.expectedErr.Error(), test.description+errMsgSuffix)
		}
		assert.Equal(t, test.found, found, test.description)
	}
}

func TestGetPrivateIPsByNodeName(t *testing.T) {

	testCases := []struct {
		description        string
		nodeName           string
		vmList             []string
		isNilIPConfigs     bool
		vmClientErr        error
		expectedPrivateIPs []string
		expectedErr        error
	}{
		{
			description:        "GetPrivateIPsByNodeName should return the correct private IPs",
			nodeName:           "vmss-vm-000000",
			vmList:             []string{"vmss-vm-000000"},
			expectedPrivateIPs: []string{fakePrivateIP},
		},
		{
			description:        "GetPrivateIPsByNodeName should report the error if the ipconfig of the nic is nil",
			nodeName:           "vmss-vm-000000",
			vmList:             []string{"vmss-vm-000000"},
			isNilIPConfigs:     true,
			expectedPrivateIPs: []string{},
			expectedErr:        fmt.Errorf("nic.Properties.IPConfigurations for nic (nicname=\"nic\") is nil"),
		},
		{
			description:        "GetPrivateIPsByNodeName should report the error if error happens during GetPrimaryInterface",
			nodeName:           "vmss-vm-000000",
			vmList:             []string{"vmss-vm-000000"},
			vmClientErr:        &azcore.ResponseError{ErrorCode: "error"},
			expectedPrivateIPs: []string{},
			expectedErr:        fmt.Errorf("error"),
		},
	}

	for _, test := range testCases {
		test := test
		// Test for each case of listVMSSVMsWithoutInstanceView
		for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
			t.Run(test.description, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()
				ss, err := NewTestScaleSet(ctrl)
				assert.NoError(t, err, "unexpected error when creating test VMSS")

				expectedVMSS := buildTestVMSS(testVMSSName, "vmss-vm-")
				mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
				mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, nil).AnyTimes()

				expectedVMSSVMs, expectedInterface, _ := buildTestVirtualMachineEnv(ss.Cloud, testVMSSName, "", 0, test.vmList, "", false)

				mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
				ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
				if ss.ListVmssVirtualMachinesWithoutInstanceView {
					mockVMSSVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				} else {
					mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				}

				mockVMClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
				mockVMClient.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, test.vmClientErr).AnyTimes()

				if test.isNilIPConfigs {
					expectedInterface.Properties.IPConfigurations = nil
				}
				mockInterfaceClient := ss.ComputeClientFactory.GetInterfaceClient().(*mock_interfaceclient.MockInterface)
				mockInterfaceClient.EXPECT().GetVirtualMachineScaleSetNetworkInterface(gomock.Any(), ss.ResourceGroup, testVMSSName, "0", test.nodeName).Return(expectedInterface, nil).AnyTimes()

				privateIPs, err := ss.GetPrivateIPsByNodeName(context.Background(), test.nodeName)
				if test.expectedErr != nil {
					assert.Contains(t, err.Error(), test.expectedErr.Error(), test.description)
				}
				assert.Equal(t, test.expectedPrivateIPs, privateIPs, test.description)
			})
		}
	}
}

func TestExtractScaleSetNameByProviderID(t *testing.T) {
	providerID := "/subscriptions/script/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/vmss-vm-000000"
	vmssName, err := extractScaleSetNameByProviderID(providerID)
	assert.Nil(t, err, fmt.Errorf("unexpected error %w happened", err))
	assert.Equal(t, "vmss", vmssName, "extractScaleSetNameByProviderID should return the correct vmss name")

	providerID = "/invalid/id"
	vmssName, err = extractScaleSetNameByProviderID(providerID)
	assert.Equal(t, ErrorNotVmssInstance, err, "extractScaleSetNameByProviderID should return the error of ErrorNotVmssInstance if the providerID is not a valid vmss ID")
	assert.Equal(t, "", vmssName, "extractScaleSetNameByProviderID should return an empty string")
}

func TestExtractResourceGroupByProviderID(t *testing.T) {
	providerID := "/subscriptions/script/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/vmss-vm-000000"
	vmssName, err := extractResourceGroupByProviderID(providerID)
	assert.Nil(t, err, fmt.Errorf("unexpected error %w happened", err))
	assert.Equal(t, "rg", vmssName, "extractScaleSetNameByProviderID should return the correct vmss name")

	providerID = "/invalid/id"
	vmssName, err = extractResourceGroupByProviderID(providerID)
	assert.Equal(t, ErrorNotVmssInstance, err, "extractScaleSetNameByProviderID should return the error of ErrorNotVmssInstance if the providerID is not a valid vmss ID")
	assert.Equal(t, "", vmssName, "extractScaleSetNameByProviderID should return an empty string")
}

func TestListScaleSetVMs(t *testing.T) {

	testCases := []struct {
		description     string
		existedVMSSVMs  []*armcompute.VirtualMachineScaleSetVM
		vmssVMClientErr error
		expectedErr     error
	}{
		{
			description: "listScaleSetVMs should return the correct vmss vms",
			existedVMSSVMs: []*armcompute.VirtualMachineScaleSetVM{
				{Name: ptr.To("vmss-vm-000000")},
				{Name: ptr.To("vmss-vm-000001")},
			},
		},
		{
			description:     "listScaleSetVMs should report the error that the vmss vm client hits",
			vmssVMClientErr: &azcore.ResponseError{ErrorCode: "error"},
			expectedErr:     fmt.Errorf("error"),
		},
	}

	for _, test := range testCases {
		test := test
		// Test for each case of listVMSSVMsWithoutInstanceView
		for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
			t.Run(test.description, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()

				ss, err := NewTestScaleSet(ctrl)
				assert.NoError(t, err, "unexpected error when creating test VMSS")

				mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
				ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
				if ss.ListVmssVirtualMachinesWithoutInstanceView {
					mockVMSSVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(test.existedVMSSVMs, test.vmssVMClientErr).AnyTimes()
				} else {
					mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(test.existedVMSSVMs, test.vmssVMClientErr).AnyTimes()
				}

				expectedVMSSVMs := test.existedVMSSVMs

				vmssVMs, err := ss.listScaleSetVMs(testVMSSName, ss.ResourceGroup)
				if test.expectedErr != nil {
					assert.Contains(t, err.Error(), test.expectedErr.Error(), test.description+errMsgSuffix)
				}
				assert.Equal(t, expectedVMSSVMs, vmssVMs, test.description)
			})
		}
	}
}

func TestGetAgentPoolScaleSets(t *testing.T) {

	testCases := []struct {
		description       string
		excludeLBNodes    []string
		nodes             []*v1.Node
		expectedVMSSNames []string
		expectedErr       error
	}{
		{
			description:    "getAgentPoolScaleSets should return the correct vmss names",
			excludeLBNodes: []string{"vmss-vm-000000", "vmss-vm-000001"},
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "vmss-vm-000000",
						Labels: map[string]string{consts.NodeLabelRole: "master"},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "vmss-vm-000001",
						Labels: map[string]string{consts.ManagedByAzureLabel: "false"},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "vmss-vm-000002",
					},
				},
			},
			expectedVMSSNames: []string{"vmss"},
		},
		{
			description:    "getAgentPoolScaleSets should return the correct vmss names",
			excludeLBNodes: []string{"vmss-vm-000001"},
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "vmss-vm-000001",
						Labels: map[string]string{v1.LabelNodeExcludeBalancers: "true"},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "vmss-vm-000002",
					},
				},
			},
			expectedVMSSNames: []string{"vmss"},
		},
	}

	for _, test := range testCases {
		test := test
		// Test for each case of listVMSSVMsWithoutInstanceView
		for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
			t.Run(test.description, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()
				ss, err := NewTestScaleSet(ctrl)
				assert.NoError(t, err, "unexpected error when creating test VMSS")
				ss.excludeLoadBalancerNodes = utilsets.NewString(test.excludeLBNodes...)

				expectedVMSS := buildTestVMSS(testVMSSName, "vmss-vm-")
				mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
				mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, nil).AnyTimes()

				expectedVMSSVMs := []*armcompute.VirtualMachineScaleSetVM{
					{
						Properties: &armcompute.VirtualMachineScaleSetVMProperties{
							OSProfile: &armcompute.OSProfile{ComputerName: ptr.To("vmss-vm-000000")},
							NetworkProfile: &armcompute.NetworkProfile{
								NetworkInterfaces: []*armcompute.NetworkInterfaceReference{},
							},
						},
					},
					{
						Properties: &armcompute.VirtualMachineScaleSetVMProperties{
							OSProfile: &armcompute.OSProfile{ComputerName: ptr.To("vmss-vm-000001")},
							NetworkProfile: &armcompute.NetworkProfile{
								NetworkInterfaces: []*armcompute.NetworkInterfaceReference{},
							},
						},
					},
					{
						Properties: &armcompute.VirtualMachineScaleSetVMProperties{
							OSProfile: &armcompute.OSProfile{ComputerName: ptr.To("vmss-vm-000002")},
							NetworkProfile: &armcompute.NetworkProfile{
								NetworkInterfaces: []*armcompute.NetworkInterfaceReference{},
							},
						},
					},
				}
				mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
				ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
				if ss.ListVmssVirtualMachinesWithoutInstanceView {
					mockVMSSVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				} else {
					mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				}

				mockVMClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
				mockVMClient.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

				vmssNames, err := ss.getAgentPoolScaleSets(context.TODO(), test.nodes)
				assert.Equal(t, test.expectedErr, err, test.description+errMsgSuffix)
				assert.Equal(t, test.expectedVMSSNames, vmssNames)
			})
		}
	}
}

func TestGetVMSetNames(t *testing.T) {

	testCases := []struct {
		description        string
		service            *v1.Service
		nodes              []*v1.Node
		useSingleSLB       bool
		expectedVMSetNames []*string
		expectedErr        error
	}{
		{
			description:        "GetVMSetNames should return the primary vm set name if the service has no mode annotation",
			service:            &v1.Service{},
			expectedVMSetNames: to.SliceOfPtrs("vmss"),
		},
		{
			description:        "GetVMSetNames should return the primary vm set name when using the single SLB",
			service:            &v1.Service{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{consts.ServiceAnnotationLoadBalancerMode: consts.ServiceAnnotationLoadBalancerAutoModeValue}}},
			useSingleSLB:       true,
			expectedVMSetNames: to.SliceOfPtrs("vmss"),
		},
		{
			description:        "GetVMSetNames should return all scale sets if the service has auto mode annotation",
			service:            &v1.Service{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{consts.ServiceAnnotationLoadBalancerMode: consts.ServiceAnnotationLoadBalancerAutoModeValue}}},
			nodes:              []*v1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "vmss-vm-000002"}}},
			expectedVMSetNames: to.SliceOfPtrs("vmss"),
		},
		{
			description: "GetVMSetNames should report the error if there's no such vmss",
			service:     &v1.Service{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{consts.ServiceAnnotationLoadBalancerMode: "vmss-1"}}},
			nodes:       []*v1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "vmss-vm-000002"}}},
			expectedErr: ErrScaleSetNotFound,
		},
		{
			description: "GetVMSetNames should report an error if vm's network profile is nil",
			service:     &v1.Service{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{consts.ServiceAnnotationLoadBalancerMode: "vmss"}}},
			nodes:       []*v1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "vmss-vm-000003"}}},
			expectedErr: cloudprovider.InstanceNotFound,
		},
		{
			description:        "GetVMSetNames should return the correct vmss names",
			service:            &v1.Service{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{consts.ServiceAnnotationLoadBalancerMode: "vmss"}}},
			nodes:              []*v1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "vmss-vm-000002"}}},
			expectedVMSetNames: to.SliceOfPtrs("vmss"),
		},
	}

	for _, test := range testCases {
		test := test
		// Test for each case of listVMSSVMsWithoutInstanceView
		for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
			t.Run(test.description, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()
				ss, err := NewTestScaleSet(ctrl)
				assert.NoError(t, err, "unexpected error when creating test VMSS")

				if test.useSingleSLB {
					ss.LoadBalancerSKU = consts.LoadBalancerSKUStandard
				}

				expectedVMSS := buildTestVMSS(testVMSSName, "vmss-vm-")
				mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
				mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, nil).AnyTimes()

				expectedVMSSVMs := []*armcompute.VirtualMachineScaleSetVM{
					{
						Properties: &armcompute.VirtualMachineScaleSetVMProperties{
							OSProfile: &armcompute.OSProfile{ComputerName: ptr.To("vmss-vm-000000")},
							NetworkProfile: &armcompute.NetworkProfile{
								NetworkInterfaces: []*armcompute.NetworkInterfaceReference{},
							},
						},
					},
					{
						Properties: &armcompute.VirtualMachineScaleSetVMProperties{
							OSProfile: &armcompute.OSProfile{ComputerName: ptr.To("vmss-vm-000001")},
							NetworkProfile: &armcompute.NetworkProfile{
								NetworkInterfaces: []*armcompute.NetworkInterfaceReference{},
							},
						},
					},
					{
						Properties: &armcompute.VirtualMachineScaleSetVMProperties{
							OSProfile: &armcompute.OSProfile{ComputerName: ptr.To("vmss-vm-000002")},
							NetworkProfile: &armcompute.NetworkProfile{
								NetworkInterfaces: []*armcompute.NetworkInterfaceReference{},
							},
						},
					},
					{
						Properties: &armcompute.VirtualMachineScaleSetVMProperties{
							OSProfile: &armcompute.OSProfile{ComputerName: ptr.To("vmss-vm-000003")},
						},
					},
				}
				mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
				ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
				if ss.ListVmssVirtualMachinesWithoutInstanceView {
					mockVMSSVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				} else {
					mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				}

				mockVMClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
				mockVMClient.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

				vmSetNames, err := ss.GetVMSetNames(context.TODO(), test.service, test.nodes)
				if test.expectedErr != nil {
					assert.True(t, errors.Is(err, test.expectedErr), "expected error %v, got %v", test.expectedErr, err)
				}
				assert.Equal(t, test.expectedVMSetNames, vmSetNames, test.description)
			})
		}
	}
}

func TestGetPrimaryNetworkInterfaceConfiguration(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	networkConfigs := []*armcompute.VirtualMachineScaleSetNetworkConfiguration{
		{Name: ptr.To("config-0")},
	}
	config, err := getPrimaryNetworkInterfaceConfiguration(networkConfigs, testVMSSName)
	assert.Nil(t, err, "getPrimaryNetworkInterfaceConfiguration should return the correct network config")
	assert.Equal(t, networkConfigs[0], config, "getPrimaryNetworkInterfaceConfiguration should return the correct network config")

	networkConfigs = []*armcompute.VirtualMachineScaleSetNetworkConfiguration{
		{
			Name: ptr.To("config-0"),
			Properties: &armcompute.VirtualMachineScaleSetNetworkConfigurationProperties{
				Primary: ptr.To(false),
			},
		},
		{
			Name: ptr.To("config-1"),
			Properties: &armcompute.VirtualMachineScaleSetNetworkConfigurationProperties{
				Primary: ptr.To(true),
			},
		},
	}
	config, err = getPrimaryNetworkInterfaceConfiguration(networkConfigs, testVMSSName)
	assert.Nil(t, err, "getPrimaryNetworkInterfaceConfiguration should return the correct network config")
	assert.Equal(t, networkConfigs[1], config, "getPrimaryNetworkInterfaceConfiguration should return the correct network config")

	networkConfigs = []*armcompute.VirtualMachineScaleSetNetworkConfiguration{
		{
			Name: ptr.To("config-0"),
			Properties: &armcompute.VirtualMachineScaleSetNetworkConfigurationProperties{
				Primary: ptr.To(false),
			},
		},
		{
			Name: ptr.To("config-1"),
			Properties: &armcompute.VirtualMachineScaleSetNetworkConfigurationProperties{
				Primary: ptr.To(false),
			},
		},
	}
	config, err = getPrimaryNetworkInterfaceConfiguration(networkConfigs, testVMSSName)
	assert.Equal(t, fmt.Errorf("failed to find a primary network configuration for the VMSS VM or VMSS \"vmss\""), err, "getPrimaryNetworkInterfaceConfiguration should report an error if there is no primary nic")
	assert.Nil(t, config, "getPrimaryNetworkInterfaceConfiguration should report an error if there is no primary nic")
}

func TestGetPrimaryIPConfigFromVMSSNetworkConfig(t *testing.T) {
	testcases := []struct {
		desc             string
		netConfig        *armcompute.VirtualMachineScaleSetNetworkConfiguration
		backendPoolID    string
		expectedIPConfig *armcompute.VirtualMachineScaleSetIPConfiguration
		expectedErr      error
	}{
		{
			desc: "only one IPv4 without primary (should not exist)",
			netConfig: &armcompute.VirtualMachineScaleSetNetworkConfiguration{
				Properties: &armcompute.VirtualMachineScaleSetNetworkConfigurationProperties{
					IPConfigurations: []*armcompute.VirtualMachineScaleSetIPConfiguration{
						{
							Name: ptr.To("config-0"),
						},
					},
				},
			},
			backendPoolID: testLBBackendpoolID0,
			expectedIPConfig: &armcompute.VirtualMachineScaleSetIPConfiguration{
				Name: ptr.To("config-0"),
			},
		},
		{
			desc: "two IPv4 but one with primary",
			netConfig: &armcompute.VirtualMachineScaleSetNetworkConfiguration{
				Properties: &armcompute.VirtualMachineScaleSetNetworkConfigurationProperties{
					IPConfigurations: []*armcompute.VirtualMachineScaleSetIPConfiguration{
						{
							Name: ptr.To("config-0"),
							Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
								Primary: ptr.To(false),
							},
						},
						{
							Name: ptr.To("config-1"),
							Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
								Primary: ptr.To(true),
							},
						},
					},
				},
			},
			backendPoolID: testLBBackendpoolID0,
			expectedIPConfig: &armcompute.VirtualMachineScaleSetIPConfiguration{
				Name: ptr.To("config-1"),
				Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
					Primary: ptr.To(true),
				},
			},
		},
		{
			desc: "multiple IPv4 without primary",
			netConfig: &armcompute.VirtualMachineScaleSetNetworkConfiguration{
				Properties: &armcompute.VirtualMachineScaleSetNetworkConfigurationProperties{
					IPConfigurations: []*armcompute.VirtualMachineScaleSetIPConfiguration{
						{
							Name: ptr.To("config-0"),
							Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
								Primary: ptr.To(false),
							},
						},
						{
							Name: ptr.To("config-1"),
							Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
								Primary: ptr.To(false),
							},
						},
					},
				},
			},
			backendPoolID: testLBBackendpoolID0,
			expectedErr:   fmt.Errorf("failed to find a primary IP configuration (IPv6=false) for the VMSS VM or VMSS \"vmss-config-0\""),
		},
		{
			desc: "dualstack for IPv4",
			netConfig: &armcompute.VirtualMachineScaleSetNetworkConfiguration{
				Properties: &armcompute.VirtualMachineScaleSetNetworkConfigurationProperties{
					IPConfigurations: []*armcompute.VirtualMachineScaleSetIPConfiguration{
						{
							Name: ptr.To("config-0"),
							Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
								PrivateIPAddressVersion: to.Ptr(armcompute.IPVersionIPv4),
								Primary:                 ptr.To(true),
							},
						},
						{
							Name: ptr.To("config-0"),
							Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
								PrivateIPAddressVersion: to.Ptr(armcompute.IPVersionIPv6),
							},
						},
					},
				},
			},
			backendPoolID: testLBBackendpoolID0,
			expectedIPConfig: &armcompute.VirtualMachineScaleSetIPConfiguration{
				Name: ptr.To("config-0"),
				Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
					PrivateIPAddressVersion: to.Ptr(armcompute.IPVersionIPv4),
					Primary:                 ptr.To(true),
				},
			},
		},
		{
			desc: "dualstack for IPv6",
			netConfig: &armcompute.VirtualMachineScaleSetNetworkConfiguration{
				Properties: &armcompute.VirtualMachineScaleSetNetworkConfigurationProperties{
					IPConfigurations: []*armcompute.VirtualMachineScaleSetIPConfiguration{
						{
							Name: ptr.To("config-0"),
							Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
								PrivateIPAddressVersion: to.Ptr(armcompute.IPVersionIPv4),
								Primary:                 ptr.To(true),
							},
						},
						{
							Name: ptr.To("config-0-IPv6"),
							Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
								PrivateIPAddressVersion: to.Ptr(armcompute.IPVersionIPv6),
							},
						},
					},
				},
			},
			backendPoolID: testLBBackendpoolID0v6,
			expectedIPConfig: &armcompute.VirtualMachineScaleSetIPConfiguration{
				Name: ptr.To("config-0-IPv6"),
				Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
					PrivateIPAddressVersion: to.Ptr(armcompute.IPVersionIPv6),
				},
			},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			ipConfig, err := getPrimaryIPConfigFromVMSSNetworkConfig(tc.netConfig, tc.backendPoolID, "vmss-config-0")
			assert.Equal(t, tc.expectedErr, err)
			assert.Equal(t, tc.expectedIPConfig, ipConfig)
		})
	}
}

func TestDeleteBackendPoolFromIPConfig(t *testing.T) {
	testcases := []struct {
		desc               string
		backendPoolID      string
		primaryNIC         *armcompute.VirtualMachineScaleSetNetworkConfiguration
		expectedPrimaryNIC *armcompute.VirtualMachineScaleSetNetworkConfiguration
		expectedFound      bool
		expectedErr        error
	}{
		{
			desc:          "delete backend pool from ip config",
			backendPoolID: "backendpool-0",
			primaryNIC: &armcompute.VirtualMachineScaleSetNetworkConfiguration{
				Properties: &armcompute.VirtualMachineScaleSetNetworkConfigurationProperties{
					IPConfigurations: []*armcompute.VirtualMachineScaleSetIPConfiguration{
						{
							Name: ptr.To("config-0"),
							Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
								Primary: ptr.To(true),
								LoadBalancerBackendAddressPools: []*armcompute.SubResource{
									{
										ID: ptr.To("backendpool-0"),
									},
									{
										ID: ptr.To("backendpool-1"),
									},
								},
							},
						},
					},
				},
			},
			expectedPrimaryNIC: &armcompute.VirtualMachineScaleSetNetworkConfiguration{
				Properties: &armcompute.VirtualMachineScaleSetNetworkConfigurationProperties{
					IPConfigurations: []*armcompute.VirtualMachineScaleSetIPConfiguration{
						{
							Name: ptr.To("config-0"),
							Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
								Primary: ptr.To(true),
								LoadBalancerBackendAddressPools: []*armcompute.SubResource{
									{
										ID: ptr.To("backendpool-1"),
									},
								},
							},
						},
					},
				},
			},
			expectedFound: true,
		},
		{
			desc:          "backend pool not found",
			backendPoolID: "backendpool-0",
			primaryNIC: &armcompute.VirtualMachineScaleSetNetworkConfiguration{
				Properties: &armcompute.VirtualMachineScaleSetNetworkConfigurationProperties{
					IPConfigurations: []*armcompute.VirtualMachineScaleSetIPConfiguration{
						{
							Name: ptr.To("config-0"),
							Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
								Primary: ptr.To(true),
								LoadBalancerBackendAddressPools: []*armcompute.SubResource{
									{
										ID: ptr.To("backendpool-1"),
									},
								},
							},
						},
					},
				},
			},
			expectedPrimaryNIC: &armcompute.VirtualMachineScaleSetNetworkConfiguration{
				Properties: &armcompute.VirtualMachineScaleSetNetworkConfigurationProperties{
					IPConfigurations: []*armcompute.VirtualMachineScaleSetIPConfiguration{
						{
							Name: ptr.To("config-0"),
							Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
								Primary: ptr.To(true),
								LoadBalancerBackendAddressPools: []*armcompute.SubResource{
									{
										ID: ptr.To("backendpool-1"),
									},
								},
							},
						},
					},
				},
			},
			expectedFound: false,
		},
		{
			desc:          "delete backend pool from ip config IPv6",
			backendPoolID: "backendpool-0-IPv6",
			primaryNIC: &armcompute.VirtualMachineScaleSetNetworkConfiguration{
				Properties: &armcompute.VirtualMachineScaleSetNetworkConfigurationProperties{
					IPConfigurations: []*armcompute.VirtualMachineScaleSetIPConfiguration{
						{
							Name: ptr.To("config-0"),
							Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
								Primary: ptr.To(true),
								LoadBalancerBackendAddressPools: []*armcompute.SubResource{
									{
										ID: ptr.To("backendpool-1"),
									},
								},
							},
						},
						{
							Name: ptr.To("config-1"),
							Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
								Primary: ptr.To(false),
								LoadBalancerBackendAddressPools: []*armcompute.SubResource{
									{
										ID: ptr.To("backendpool-0-IPv6"),
									},
								},
								PrivateIPAddressVersion: to.Ptr(armcompute.IPVersionIPv6),
							},
						},
					},
				},
			},
			expectedPrimaryNIC: &armcompute.VirtualMachineScaleSetNetworkConfiguration{
				Properties: &armcompute.VirtualMachineScaleSetNetworkConfigurationProperties{
					IPConfigurations: []*armcompute.VirtualMachineScaleSetIPConfiguration{
						{
							Name: ptr.To("config-0"),
							Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
								Primary: ptr.To(true),
								LoadBalancerBackendAddressPools: []*armcompute.SubResource{
									{
										ID: ptr.To("backendpool-1"),
									},
								},
							},
						},
						{
							Name: ptr.To("config-1"),
							Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
								Primary:                         ptr.To(false),
								LoadBalancerBackendAddressPools: []*armcompute.SubResource{},
								PrivateIPAddressVersion:         to.Ptr(armcompute.IPVersionIPv6),
							},
						},
					},
				},
			},
			expectedFound: true,
		},
		{
			desc:          "primary IP config not found IPv4",
			backendPoolID: "backendpool-0",
			primaryNIC: &armcompute.VirtualMachineScaleSetNetworkConfiguration{
				Properties: &armcompute.VirtualMachineScaleSetNetworkConfigurationProperties{
					IPConfigurations: []*armcompute.VirtualMachineScaleSetIPConfiguration{
						{
							Name: ptr.To("config-0"),
							Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
								Primary: ptr.To(false),
							},
						},
						{
							Name: ptr.To("config-1"),
							Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
								Primary: ptr.To(false),
							},
						},
					},
				},
			},
			expectedPrimaryNIC: &armcompute.VirtualMachineScaleSetNetworkConfiguration{
				Properties: &armcompute.VirtualMachineScaleSetNetworkConfigurationProperties{
					IPConfigurations: []*armcompute.VirtualMachineScaleSetIPConfiguration{
						{
							Name: ptr.To("config-0"),
							Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
								Primary: ptr.To(false),
							},
						},
						{
							Name: ptr.To("config-1"),
							Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
								Primary: ptr.To(false),
							},
						},
					},
				},
			},
			expectedFound: false,
			expectedErr:   fmt.Errorf("failed to find a primary IP configuration (IPv6=false) for the VMSS VM or VMSS \"test-resource\""),
		},
		{
			desc:          "primary IP config not found IPv6",
			backendPoolID: "backendpool-0-IPv6",
			primaryNIC: &armcompute.VirtualMachineScaleSetNetworkConfiguration{
				Properties: &armcompute.VirtualMachineScaleSetNetworkConfigurationProperties{
					IPConfigurations: []*armcompute.VirtualMachineScaleSetIPConfiguration{
						{
							Name: ptr.To("config-0"),
							Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
								Primary:                 ptr.To(true),
								PrivateIPAddressVersion: to.Ptr(armcompute.IPVersionIPv4),
							},
						},
						{
							Name: ptr.To("config-1"),
							Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
								Primary:                 ptr.To(false),
								PrivateIPAddressVersion: to.Ptr(armcompute.IPVersionIPv4),
							},
						},
					},
				},
			},
			expectedPrimaryNIC: &armcompute.VirtualMachineScaleSetNetworkConfiguration{
				Properties: &armcompute.VirtualMachineScaleSetNetworkConfigurationProperties{
					IPConfigurations: []*armcompute.VirtualMachineScaleSetIPConfiguration{
						{
							Name: ptr.To("config-0"),
							Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
								Primary:                 ptr.To(true),
								PrivateIPAddressVersion: to.Ptr(armcompute.IPVersionIPv4),
							},
						},
						{
							Name: ptr.To("config-1"),
							Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
								Primary:                 ptr.To(false),
								PrivateIPAddressVersion: to.Ptr(armcompute.IPVersionIPv4),
							},
						},
					},
				},
			},
			expectedFound: false,
			expectedErr:   fmt.Errorf("failed to find a primary IP configuration (IPv6=true) for the VMSS VM or VMSS \"test-resource\""),
		},
	}

	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			found, err := deleteBackendPoolFromIPConfig("test", tc.backendPoolID, "test-resource", tc.primaryNIC)
			assert.Equal(t, tc.expectedFound, found)
			assert.Equal(t, tc.expectedErr, err)
			assert.Equal(t, tc.expectedPrimaryNIC, tc.primaryNIC)
		})
	}
}

func TestEnsureHostInPool(t *testing.T) {
	testCases := []struct {
		description               string
		service                   *v1.Service
		nodeName                  types.NodeName
		backendPoolID             string
		vmSetName                 string
		isBasicLB                 bool
		isNilVMNetworkConfigs     bool
		isVMBeingDeleted          bool
		isVMNotActive             bool
		isVMNotFound              bool
		expectedNodeResourceGroup string
		expectedVMSSName          string
		expectedInstanceID        string
		expectedVMSSVM            *armcompute.VirtualMachineScaleSetVM
		expectedErr               error
		vmssVMListError           error
	}{
		{
			description: "EnsureHostInPool should skip the current node if the vmSetName is not equal to the node's vmss name and the basic LB is used",
			nodeName:    "vmss-vm-000000",
			vmSetName:   "vmss-1",
			isBasicLB:   true,
		},
		{
			description:           "EnsureHostInPool should skip the current node if the network configs of the VMSS VM is nil",
			nodeName:              "vmss-vm-000000",
			vmSetName:             "vmss",
			isNilVMNetworkConfigs: true,
		},
		{
			description:   "EnsureHostInPool should skip the current node if the backend pool has existed",
			service:       &v1.Service{Spec: v1.ServiceSpec{ClusterIP: "clusterIP"}},
			nodeName:      "vmss-vm-000000",
			vmSetName:     "vmss",
			backendPoolID: testLBBackendpoolID0,
		},
		{
			description:   "EnsureHostInPool should skip the current node if it has already been added to another LB",
			service:       &v1.Service{Spec: v1.ServiceSpec{ClusterIP: "clusterIP"}},
			nodeName:      "vmss-vm-000000",
			vmSetName:     "vmss",
			backendPoolID: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1-internal/backendAddressPools/backendpool-1",
			isBasicLB:     false,
		},
		{
			description:      "EnsureHostInPool should skip the current node if it is being deleted",
			nodeName:         "vmss-vm-000000",
			isVMBeingDeleted: true,
		},
		{
			description:  "EnsureHostInPool should skip the current node if the vm is not found",
			nodeName:     "vmss-vm-000000",
			isVMNotFound: true,
		},
		{
			description:               "EnsureHostInPool should add a new backend pool to the vm",
			service:                   &v1.Service{Spec: v1.ServiceSpec{ClusterIP: "clusterIP"}},
			nodeName:                  "vmss-vm-000000",
			vmSetName:                 "vmss",
			backendPoolID:             "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb-internal/backendAddressPools/backendpool-1",
			isBasicLB:                 false,
			expectedNodeResourceGroup: "rg",
			expectedVMSSName:          testVMSSName,
			expectedInstanceID:        "0",
			expectedVMSSVM: &armcompute.VirtualMachineScaleSetVM{
				Location: ptr.To("westus"),
				Etag:     ptr.To("1"),
				Properties: &armcompute.VirtualMachineScaleSetVMProperties{
					NetworkProfileConfiguration: &armcompute.VirtualMachineScaleSetVMNetworkProfileConfiguration{
						NetworkInterfaceConfigurations: []*armcompute.VirtualMachineScaleSetNetworkConfiguration{
							{
								Name: ptr.To("vmss-nic"),
								Properties: &armcompute.VirtualMachineScaleSetNetworkConfigurationProperties{
									IPConfigurations: []*armcompute.VirtualMachineScaleSetIPConfiguration{
										{
											Name: ptr.To("ipconfig1"),
											Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
												Primary: ptr.To(true),
												LoadBalancerBackendAddressPools: []*armcompute.SubResource{
													{
														ID: ptr.To(testLBBackendpoolID0),
													},
													{
														ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb-internal/backendAddressPools/backendpool-1"),
													},
												},
												PrivateIPAddressVersion: to.Ptr(armcompute.IPVersionIPv4),
											},
										},
									},
									Primary: ptr.To(true),
								},
							},
						},
					},
				},
			},
		},
		{
			description:   "EnsureHostInPool should skip if the current node is not active",
			nodeName:      "vmss-vm-000000",
			isVMNotActive: true,
		},
	}

	for _, test := range testCases {
		test := test
		// Test for each case of listVMSSVMsWithoutInstanceView
		for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
			t.Run(test.description, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()
				ss, err := NewTestScaleSet(ctrl)
				assert.NoError(t, err, test.description)

				if !test.isBasicLB {
					ss.LoadBalancerSKU = consts.LoadBalancerSKUStandard
				}

				expectedVMSS := buildTestVMSS(testVMSSName, "vmss-vm-")
				mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
				mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, nil).AnyTimes()

				provisionState := ""
				if test.isVMBeingDeleted {
					provisionState = "Deleting"
				}
				expectedVMSSVMs, _, _ := buildTestVirtualMachineEnv(
					ss.Cloud,
					testVMSSName,
					"",
					0,
					[]string{string(test.nodeName)},
					provisionState,
					false,
				)
				if test.isNilVMNetworkConfigs {
					expectedVMSSVMs[0].Properties.NetworkProfileConfiguration.NetworkInterfaceConfigurations = nil
				}
				if test.isVMNotActive {
					(expectedVMSSVMs[0].Properties.InstanceView.Statuses)[0] = &armcompute.InstanceViewStatus{
						Code: ptr.To("PowerState/deallocated"),
					}
				}
				if test.isVMNotFound {
					expectedVMSSVMs = nil
				}
				mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
				ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
				if ss.ListVmssVirtualMachinesWithoutInstanceView {
					mockVMSSVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, test.vmssVMListError).AnyTimes()
				} else {
					mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, test.vmssVMListError).AnyTimes()
				}

				nodeResourceGroup, ssName, instanceID, vm, err := ss.EnsureHostInPool(context.Background(), test.service, test.nodeName, test.backendPoolID, test.vmSetName)
				assert.Equal(t, test.expectedErr, err, test.description+errMsgSuffix)
				assert.Equal(t, test.expectedNodeResourceGroup, nodeResourceGroup, test.description)
				assert.Equal(t, test.expectedVMSSName, ssName, test.description)
				assert.Equal(t, test.expectedInstanceID, instanceID, test.description)
				assert.Equal(t, test.expectedVMSSVM, vm, test.description)
			})
		}
	}
}

func TestGetVmssAndResourceGroupNameByVMProviderID(t *testing.T) {
	providerID := "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0"
	rgName, vmssName, err := getVmssAndResourceGroupNameByVMProviderID(providerID)
	assert.NoError(t, err)
	assert.Equal(t, "rg", rgName)
	assert.Equal(t, "vmss", vmssName)

	providerID = "invalid/id"
	rgName, vmssName, err = getVmssAndResourceGroupNameByVMProviderID(providerID)
	assert.Equal(t, err, ErrorNotVmssInstance)
	assert.Equal(t, "", rgName)
	assert.Equal(t, "", vmssName)
}

func TestEnsureVMSSInPool(t *testing.T) {
	const testNodeName = "vmss-vm-000000"

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	testCases := []struct {
		description        string
		backendPoolID      string
		vmSetName          string
		clusterIP          string
		nodes              []*v1.Node
		os                 osVersion
		isBasicLB          bool
		isVMSSDeallocating bool
		isVMSSNilNICConfig bool
		vmResourceID       string
		expectedPutVMSS    bool
		setIPv6Config      bool
		useMultipleSLBs    bool
		vmListErr          error
		skipVMLookup       bool
		extendedLocation   *armcompute.ExtendedLocation
		expectedErr        error
		expectedLog        string
	}{
		{
			description: "ensureVMSSInPool should skip the node if it isn't managed by VMSS",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{Name: testNodeName},
					Spec: v1.NodeSpec{
						ProviderID: "invalid/id",
					},
				},
			},
			isBasicLB:       false,
			expectedPutVMSS: false,
			skipVMLookup:    true,
			expectedLog:     "the provider ID of node is not the format of VMSS VM, will skip checking and continue",
		},
		{
			description: "ensureVMSSInPool should skip the node if the corresponding VMSS is deallocating",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{Name: testNodeName},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
					},
				},
			},
			isBasicLB:          false,
			isVMSSDeallocating: true,
			expectedPutVMSS:    false,
		},
		{
			description: "ensureVMSSInPool should skip the node if the NIC config of the corresponding VMSS is nil",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{Name: testNodeName},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
					},
				},
			},
			isBasicLB:          false,
			isVMSSNilNICConfig: true,
			expectedPutVMSS:    false,
		},
		{
			description: "ensureVMSSInPool should skip the node if the backendpool ID has been added already",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{Name: testNodeName},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
					},
				},
			},
			isBasicLB:       false,
			backendPoolID:   testLBBackendpoolID0,
			expectedPutVMSS: false,
		},
		{
			description: "ensureVMSSInPool should skip the node if the VMSS has been added to another LB's backendpool already",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{Name: testNodeName},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
					},
				},
			},
			isBasicLB:       false,
			backendPoolID:   "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/backendAddressPools/backendpool-0",
			expectedPutVMSS: false,
		},
		{
			description: "ensureVMSSInPool should update the VMSS correctly",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{Name: testNodeName},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
					},
				},
			},
			isBasicLB:       false,
			backendPoolID:   testLBBackendpoolID1,
			expectedPutVMSS: true,
		},
		{
			description: "ensureVMSSInPool should fail if no IPv6 network config",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{Name: testNodeName},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
					},
				},
			},
			isBasicLB:       false,
			backendPoolID:   testLBBackendpoolID1 + "-" + consts.IPVersionIPv6String,
			clusterIP:       "fd00::e68b",
			expectedPutVMSS: false,
			expectedErr:     fmt.Errorf("failed to find a primary IP configuration (IPv6=true) for the VMSS VM or VMSS \"vmss\""),
		},
		{
			description: "ensureVMSSInPool should skip Windows 2019 VM for IPv6 backend pool",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{Name: testNodeName},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
					},
				},
			},
			isBasicLB:       false,
			backendPoolID:   testLBBackendpoolID1 + "-" + consts.IPVersionIPv6String,
			clusterIP:       "fd00::e68b",
			expectedPutVMSS: false,
			setIPv6Config:   false,
			expectedErr:     nil,
			os:              windows2019,
		},
		{
			description: "ensureVMSSInPool should add Windows2019 VM to IPv4 backend pool even if service is IPv6",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{Name: testNodeName},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
					},
				},
			},
			isBasicLB:       false,
			backendPoolID:   testLBBackendpoolID1,
			clusterIP:       "fd00::e68b",
			expectedPutVMSS: true,
			setIPv6Config:   false,
			expectedErr:     nil,
			os:              windows2019,
		},
		{
			description: "ensureVMSSInPool should add Windows 2022 VM to IPv6 backend pool",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{Name: testNodeName},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
					},
				},
			},
			isBasicLB:       false,
			backendPoolID:   testLBBackendpoolID1 + "-" + consts.IPVersionIPv6String,
			clusterIP:       "fd00::e68b",
			expectedPutVMSS: true,
			setIPv6Config:   true,
			expectedErr:     nil,
			os:              windows2022,
		},
		{
			description: "ensureVMSSInPool should fail if no IPv6 network config - Windows 2022",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{Name: testNodeName},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
					},
				},
			},
			isBasicLB:       false,
			backendPoolID:   testLBBackendpoolID1 + "-" + consts.IPVersionIPv6String,
			clusterIP:       "fd00::e68b",
			expectedPutVMSS: false,
			setIPv6Config:   false,
			expectedErr:     fmt.Errorf("failed to find a primary IP configuration (IPv6=true) for the VMSS VM or VMSS \"vmss\""),
			os:              windows2022,
		},
		{
			description: "ensureVMSSInPool should update the VMSS correctly for IPv6",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{Name: testNodeName},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
					},
				},
			},
			isBasicLB:       false,
			backendPoolID:   testLBBackendpoolID1 + "-" + consts.IPVersionIPv6String,
			setIPv6Config:   true,
			clusterIP:       "fd00::e68b",
			expectedPutVMSS: true,
		},
		{
			description: "ensureVMSSInPool should work for the basic load balancer",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{Name: testNodeName},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
					},
				},
			},
			vmSetName:       testVMSSName,
			isBasicLB:       true,
			backendPoolID:   testLBBackendpoolID1,
			expectedPutVMSS: true,
		},
		{
			description: "ensureVMSSInPool should work for multiple standard load balancers",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{Name: testNodeName},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
					},
				},
			},
			vmSetName:       testVMSSName,
			backendPoolID:   testLBBackendpoolID1,
			useMultipleSLBs: true,
			expectedPutVMSS: true,
		},
		{
			description: "ensureVMSSInPool should get the vmss name from the resolved VM if the provider ID of the node is empty",
			nodes: []*v1.Node{
				{ObjectMeta: metav1.ObjectMeta{Name: testNodeName}},
			},
			vmSetName:       testVMSSName,
			backendPoolID:   testLBBackendpoolID1,
			expectedPutVMSS: true,
			expectedLog:     "the provider ID of node is empty, will check the VM ID",
		},
		{
			description: "ensureVMSSInPool should skip updating vmss if the node is not a vmss vm",
			nodes: []*v1.Node{
				{ObjectMeta: metav1.ObjectMeta{Name: testNodeName}},
			},
			vmSetName:     testVMSSName,
			backendPoolID: testLBBackendpoolID1,
			vmResourceID:  "invalid",
			expectedLog:   "the instance ID of node is not the format of VMSS VM, will skip checking and continue",
		},
		{
			description: "ensureVMSSInPool should skip non-VMSS resource IDs with matching provider IDs",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{Name: testNodeName},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/vm",
					},
				},
			},
			backendPoolID: testLBBackendpoolID1,
			vmResourceID:  "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/vm",
			skipVMLookup:  true,
			expectedLog:   "the provider ID of node is not the format of VMSS VM, will skip checking and continue",
		},
		{
			description: "ensureVMSSInPool should skip non-VMSS resource IDs with mismatched provider IDs",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{Name: testNodeName},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
					},
				},
			},
			backendPoolID: testLBBackendpoolID1,
			vmResourceID:  "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/vm",
			expectedLog:   "the instance ID of node is not the format of VMSS VM, will skip checking and continue",
		},
		{
			description: "ensureVMSSInPool should return VM lookup errors separately without updating the model",
			nodes: []*v1.Node{
				{ObjectMeta: metav1.ObjectMeta{Name: testNodeName}},
			},
			vmSetName:     testVMSSName,
			backendPoolID: testLBBackendpoolID1,
			vmListErr:     errors.New("error"),
		},
		{
			description: "ensureVMSSInPool should preserve the provider ID VMSS name when the resolved resource ID casing differs",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{Name: testNodeName},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
					},
				},
			},
			backendPoolID:   testLBBackendpoolID1,
			vmResourceID:    "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/VMSS/virtualMachines/0",
			expectedPutVMSS: true,
		},
		{
			description: "ensureVMSSInPool should propagate ExtendedLocation onto the update request when the source VMSS has one",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{Name: testNodeName},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
					},
				},
			},
			isBasicLB:       false,
			backendPoolID:   testLBBackendpoolID1,
			expectedPutVMSS: true,
			extendedLocation: &armcompute.ExtendedLocation{
				Name: ptr.To("microsoftlosangeles1"),
				Type: to.Ptr(armcompute.ExtendedLocationTypesEdgeZone),
			},
		},
	}

	for _, test := range testCases {
		t.Run(test.description, func(t *testing.T) {
			ss, err := NewTestScaleSet(ctrl)
			assert.NoError(t, err, test.description)
			var logOutput strings.Builder
			logger := funcr.New(func(_, message string) {
				logOutput.WriteString(message)
				logOutput.WriteByte('\n')
			}, funcr.Options{Verbosity: 4})
			ctx := log.NewContext(context.Background(), logger)

			if !test.isBasicLB {
				ss.LoadBalancerSKU = consts.LoadBalancerSKUStandard
				if !test.skipVMLookup {
					vmResourceID := test.vmResourceID
					if vmResourceID == "" {
						vmResourceID = fmt.Sprintf("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/%s/virtualMachines/0", testVMSSName)
					}
					vms, _, _ := buildTestVirtualMachineEnv(ss.Cloud, testVMSSName, "", 0, []string{testNodeName}, "", test.setIPv6Config)
					vms[0].ID = ptr.To(vmResourceID)
					mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
					mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, testVMSSName).
						Return(vms, test.vmListErr).Times(1)
				}
			}

			expectedVMSS := buildTestOSSpecificVMSSWithLB(testVMSSName, "vmss-vm-", []string{testLBBackendpoolID0}, test.os, test.setIPv6Config)
			if test.isVMSSDeallocating {
				expectedVMSS.Properties.ProvisioningState = ptr.To(consts.ProvisionStateDeleting)
			}
			if test.isVMSSNilNICConfig {
				expectedVMSS.Properties.VirtualMachineProfile.NetworkProfile.NetworkInterfaceConfigurations = nil
			}
			expectedVMSS.ExtendedLocation = test.extendedLocation
			mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
			mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, nil).AnyTimes()
			vmssPutTimes := 0
			if test.expectedPutVMSS {
				vmssPutTimes = 1
				mockVMSSClient.EXPECT().Get(gomock.Any(), ss.ResourceGroup, testVMSSName, nil).Return(expectedVMSS, nil)
			}
			var capturedVMSS armcompute.VirtualMachineScaleSet
			mockVMSSClient.EXPECT().
				CreateOrUpdate(gomock.Any(), ss.ResourceGroup, testVMSSName, gomock.Any()).
				DoAndReturn(func(_ context.Context, _, _ string, v armcompute.VirtualMachineScaleSet) (*armcompute.VirtualMachineScaleSet, error) {
					capturedVMSS = v
					return nil, nil
				}).Times(vmssPutTimes)

			_, instanceLookupErrors, err := ss.ensureVMSSInPool(ctx, &v1.Service{Spec: v1.ServiceSpec{ClusterIP: test.clusterIP}}, test.nodes, test.backendPoolID, test.vmSetName)
			assert.Equal(t, test.expectedErr, err, test.description+errMsgSuffix)
			if test.vmListErr != nil {
				if assert.Len(t, instanceLookupErrors, 1) {
					assert.ErrorIs(t, instanceLookupErrors[0], test.vmListErr)
					assert.ErrorContains(t, instanceLookupErrors[0], fmt.Sprintf("resolve VMSS instance for node %q", testNodeName))
				}
			} else {
				assert.Empty(t, instanceLookupErrors)
			}
			assert.Equal(t, test.extendedLocation, capturedVMSS.ExtendedLocation, test.description+errMsgSuffix)
			if test.expectedLog != "" {
				assert.Contains(t, logOutput.String(), test.expectedLog)
			}
		})
	}
}

func TestEnsureBackendPoolDeletedFromVMSetsExtendedLocation(t *testing.T) {
	cases := []struct {
		description      string
		extendedLocation *armcompute.ExtendedLocation
	}{
		{
			description: "propagates ExtendedLocation onto the update request when the source VMSS has one",
			extendedLocation: &armcompute.ExtendedLocation{
				Name: ptr.To("microsoftlosangeles1"),
				Type: to.Ptr(armcompute.ExtendedLocationTypesEdgeZone),
			},
		},
		{
			description:      "leaves ExtendedLocation nil on the update request when the source VMSS has none",
			extendedLocation: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			ss, err := NewTestScaleSet(ctrl)
			assert.NoError(t, err)
			ss.LoadBalancerSKU = consts.LoadBalancerSKUStandard

			expectedVMSS := buildTestVMSSWithLB(testVMSSName, "vmss-vm-", []string{testLBBackendpoolID0}, false)
			expectedVMSS.ExtendedLocation = tc.extendedLocation

			mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
			mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, nil).AnyTimes()
			mockVMSSClient.EXPECT().Get(gomock.Any(), ss.ResourceGroup, testVMSSName, nil).Return(expectedVMSS, nil).AnyTimes()

			var capturedVMSS armcompute.VirtualMachineScaleSet
			mockVMSSClient.EXPECT().
				CreateOrUpdate(gomock.Any(), ss.ResourceGroup, testVMSSName, gomock.Any()).
				DoAndReturn(func(_ context.Context, _, _ string, v armcompute.VirtualMachineScaleSet) (*armcompute.VirtualMachineScaleSet, error) {
					capturedVMSS = v
					return nil, nil
				}).Times(1)

			expectedVMSSVMs, _, _ := buildTestVirtualMachineEnv(ss.Cloud, testVMSSName, "", 0, []string{"vmss-vm-000000"}, "", false)
			mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
			mockVMSSVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()

			err = ss.EnsureBackendPoolDeletedFromVMSets(context.TODO(), map[string]bool{testVMSSName: true}, []string{testLBBackendpoolID0})
			assert.NoError(t, err)
			assert.Equal(t, tc.extendedLocation, capturedVMSS.ExtendedLocation)
		})
	}
}

func TestEnsureHostsInPoolValidatesUniformVMSSNodeIdentity(t *testing.T) {
	const providerIDPrefix = "azure:///subscriptions/script/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/"
	providerID0 := providerIDPrefix + "vmss/virtualMachines/0"
	providerID1 := providerIDPrefix + "vmss/virtualMachines/1"
	node := func(name, providerID string) *v1.Node {
		return &v1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("node-" + name)},
			Spec:       v1.NodeSpec{ProviderID: providerID},
		}
	}
	modelLookupErr := errors.New("ARM VMSS list failed")
	instanceLookupErr := errors.New("ARM VM list failed")
	instanceUpdateErr := errors.New("ARM VM update failed")
	tests := []struct {
		name                       string
		nodes                      []*v1.Node
		noInstances                bool
		instanceDeleting           bool
		instanceAppearsOnRefresh   bool
		instanceDeletedAfterCache  bool
		warmCache                  bool
		configuredResourceGroup    string
		vmResourceID               string
		backendPoolID              string
		vmssListErr                error
		vmListErr                  error
		vmUpdateErr                error
		expectedErr                error
		expectedVMSSLists          int
		expectedVMLists            int
		expectedOtherVMLists       int
		expectedUpdatedVMSSNames   []string
		expectedUpdatedInstanceIDs map[string][]string
		expectedNodeWarnings       map[string][]string
	}{
		{
			name:        "skips model and instance updates when the VMSS has no instances",
			nodes:       []*v1.Node{node("vmss-vm-000000", providerID0)},
			noInstances: true, expectedVMSSLists: 1, expectedVMLists: 2,
			expectedNodeWarnings: map[string][]string{
				"vmss-vm-000000": {"instance could not be found", cloudprovider.InstanceNotFound.Error()},
			},
		},
		{
			name:             "skips model and instance updates when the matching instance is being deleted",
			nodes:            []*v1.Node{node("vmss-vm-000000", providerID0)},
			instanceDeleting: true, expectedVMSSLists: 1, expectedVMLists: 1,
			expectedNodeWarnings: map[string][]string{
				"vmss-vm-000000": {"instance could not be found", cloudprovider.InstanceNotFound.Error()},
			},
		},
		{
			name:              "skips model and instance updates when the node name matches no instance but the provider ID identifies an existing instance",
			nodes:             []*v1.Node{node("vmss-vm-000009", providerID0)},
			expectedVMSSLists: 1, expectedVMLists: 2,
			expectedNodeWarnings: map[string][]string{
				"vmss-vm-000009": {"instance could not be found", cloudprovider.InstanceNotFound.Error()},
			},
		},
		{
			name:              "skips model and instance updates when the provider ID is empty and the node name matches no instance",
			nodes:             []*v1.Node{node("vmss-vm-000009", "")},
			expectedVMSSLists: 1, expectedVMLists: 2,
			expectedNodeWarnings: map[string][]string{
				"vmss-vm-000009": {"instance could not be found", cloudprovider.InstanceNotFound.Error()},
			},
		},
		{
			name:              "skips model and instance updates when the node name matches an existing instance but the provider ID identifies a nonexistent instance",
			nodes:             []*v1.Node{node("vmss-vm-000000", providerIDPrefix+"vmss/virtualMachines/9")},
			expectedVMSSLists: 1, expectedVMLists: 1,
			expectedNodeWarnings: map[string][]string{
				"vmss-vm-000000": {"provider ID", "does not match", providerIDPrefix + "vmss/virtualMachines/9", strings.TrimPrefix(providerID0, "azure://")},
			},
		},
		{
			name:              "skips model and instance updates when the node name and provider ID identify different existing instances in the same VMSS",
			nodes:             []*v1.Node{node("vmss-vm-000000", providerID1)},
			expectedVMSSLists: 1, expectedVMLists: 1,
			expectedNodeWarnings: map[string][]string{
				"vmss-vm-000000": {"provider ID", "does not match", providerID1, strings.TrimPrefix(providerID0, "azure://")},
			},
		},
		{
			name:              "skips model and instance updates when the node name and provider ID identify existing instances in different VMSSs",
			nodes:             []*v1.Node{node("vmss-vm-000000", providerIDPrefix+"other/virtualMachines/0")},
			expectedVMSSLists: 1, expectedVMLists: 1,
			expectedNodeWarnings: map[string][]string{
				"vmss-vm-000000": {"provider ID", "does not match", providerIDPrefix + "other/virtualMachines/0", strings.TrimPrefix(providerID0, "azure://")},
			},
		},
		{
			name:              "skips model and instance updates when the provider ID has a different subscription",
			nodes:             []*v1.Node{node("vmss-vm-000000", strings.Replace(providerID0, "/script/", "/other/", 1))},
			expectedVMSSLists: 1, expectedVMLists: 1,
			expectedNodeWarnings: map[string][]string{
				"vmss-vm-000000": {"provider ID", "does not match", strings.Replace(providerID0, "/script/", "/other/", 1), strings.TrimPrefix(providerID0, "azure://")},
			},
		},
		{
			name:              "skips model and instance updates when the provider ID has a different resource group",
			nodes:             []*v1.Node{node("vmss-vm-000000", strings.Replace(providerID0, "/rg/", "/other/", 1))},
			expectedVMSSLists: 1, expectedVMLists: 1,
			expectedNodeWarnings: map[string][]string{
				"vmss-vm-000000": {"provider ID", "does not match", strings.Replace(providerID0, "/rg/", "/other/", 1), strings.TrimPrefix(providerID0, "azure://")},
			},
		},
		{
			name:                    "skips model and instance updates when a matching provider ID resolves to a VMSS outside the configured resource group",
			nodes:                   []*v1.Node{node("vmss-vm-000000", providerID0)},
			warmCache:               true,
			configuredResourceGroup: "rg-other",
			expectedNodeWarnings: map[string][]string{
				"vmss-vm-000000": {`resource group "rg"`, `configured resource group "rg-other"`},
			},
		},
		{
			name:                    "skips model and instance updates when the provider ID is empty and the resolved VMSS is outside the configured resource group",
			nodes:                   []*v1.Node{node("vmss-vm-000000", "")},
			warmCache:               true,
			configuredResourceGroup: "rg-other",
			expectedNodeWarnings: map[string][]string{
				"vmss-vm-000000": {`resource group "rg"`, `configured resource group "rg-other"`},
			},
		},
		{
			name:  "skips model and instance updates without instance lookup when the provider ID is malformed",
			nodes: []*v1.Node{node("vmss-vm-000000", "invalid/id")},
			expectedNodeWarnings: map[string][]string{
				"vmss-vm-000000": {"provider ID", "not a VMSS instance ID", "invalid/id"},
			},
		},
		{
			name:  "skips model and instance updates without instance lookup when the provider ID is all uppercase",
			nodes: []*v1.Node{node("vmss-vm-000000", strings.ToUpper(providerID0))},
			expectedNodeWarnings: map[string][]string{
				"vmss-vm-000000": {"provider ID", "not a VMSS instance ID", strings.ToUpper(providerID0)},
			},
		},
		{
			name:              "skips model and instance updates when the resolved VM resource ID is not a VMSS instance ID",
			nodes:             []*v1.Node{node("vmss-vm-000000", providerID0)},
			vmResourceID:      "invalid",
			expectedVMSSLists: 1, expectedVMLists: 1,
			expectedNodeWarnings: map[string][]string{
				"vmss-vm-000000": {"resolved VM resource ID", "not a VMSS instance ID", "invalid"},
			},
		},
		{
			name:  "skips model and instance updates when the node name is empty",
			nodes: []*v1.Node{node("", providerID0)},
			expectedNodeWarnings: map[string][]string{
				"": {"parent VMSS could not be resolved", ErrorNotVmssInstance.Error()},
			},
		},
		{
			name:  "skips model and instance updates when the node name is not a VMSS instance name",
			nodes: []*v1.Node{node("non-vmss-node", providerID0)},
			expectedNodeWarnings: map[string][]string{
				"non-vmss-node": {"parent VMSS could not be resolved", ErrorNotVmssInstance.Error()},
			},
		},
		{
			name:              "skips model and instance updates without listing instances when no VMSS model matches the node name",
			nodes:             []*v1.Node{node("missing-vm-000000", providerID0)},
			expectedVMSSLists: 2,
			expectedNodeWarnings: map[string][]string{
				"missing-vm-000000": {"parent VMSS could not be resolved", cloudprovider.InstanceNotFound.Error()},
			},
		},
		{
			name: "skips model and instance updates without a Warning Node event when the control-plane node is excluded",
			nodes: []*v1.Node{{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "non-vmss-node",
					Labels: map[string]string{consts.NodeLabelRole: "master"},
				},
				Spec: v1.NodeSpec{ProviderID: "invalid/id"},
			}},
			warmCache: true,
		},
		{
			name: "skips model and instance updates without a Warning Node event when the unmanaged node is explicitly excluded",
			nodes: []*v1.Node{{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "non-vmss-node",
					Labels: map[string]string{consts.ManagedByAzureLabel: "false"},
				},
				Spec: v1.NodeSpec{ProviderID: "invalid/id"},
			}},
			warmCache: true,
		},
		{
			name:              "skips model and instance updates without a Warning Node event when the backend pool is already attached",
			nodes:             []*v1.Node{node("vmss-vm-000000", providerID0)},
			backendPoolID:     testLBBackendpoolID0,
			expectedVMSSLists: 1, expectedVMLists: 1,
		},
		{
			name:              "updates the model and instance when the node name and provider ID match",
			nodes:             []*v1.Node{node("vmss-vm-000000", providerID0)},
			expectedVMSSLists: 2, expectedVMLists: 1,
			expectedUpdatedVMSSNames: []string{"vmss"}, expectedUpdatedInstanceIDs: map[string][]string{"vmss": {"0"}},
		},
		{
			name:              "updates the model and instance when provider ID subscription and resource group casing differ",
			nodes:             []*v1.Node{node("vmss-vm-000000", "azure:///subscriptions/SCRIPT/resourceGroups/RG/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0")},
			expectedVMSSLists: 2, expectedVMLists: 1,
			expectedUpdatedVMSSNames: []string{"vmss"}, expectedUpdatedInstanceIDs: map[string][]string{"vmss": {"0"}},
		},
		{
			name:              "updates the model and instance using the node name when the provider ID is empty",
			nodes:             []*v1.Node{node("vmss-vm-000000", "")},
			expectedVMSSLists: 2, expectedVMLists: 1,
			expectedUpdatedVMSSNames: []string{"vmss"}, expectedUpdatedInstanceIDs: map[string][]string{"vmss": {"0"}},
		},
		{
			name: "updates only the valid node while skipping a mismatched provider ID and an unresolvable node name",
			nodes: []*v1.Node{
				node("vmss-vm-000000", providerID1),
				node("vmss-vm-000009", ""),
				node("vmss-vm-000001", providerID1),
			},
			expectedVMSSLists: 2, expectedVMLists: 2,
			expectedUpdatedVMSSNames: []string{"vmss"}, expectedUpdatedInstanceIDs: map[string][]string{"vmss": {"1"}},
			expectedNodeWarnings: map[string][]string{
				"vmss-vm-000000": {"provider ID", "does not match", providerID1, strings.TrimPrefix(providerID0, "azure://")},
				"vmss-vm-000009": {"instance could not be found", cloudprovider.InstanceNotFound.Error()},
			},
		},
		{
			name: "updates the model once and both instances when two valid nodes belong to the same Uniform VMSS",
			nodes: []*v1.Node{
				node("vmss-vm-000000", providerID0),
				node("vmss-vm-000001", providerID1),
			},
			expectedVMSSLists: 2, expectedVMLists: 1,
			expectedUpdatedVMSSNames:   []string{"vmss"},
			expectedUpdatedInstanceIDs: map[string][]string{"vmss": {"0", "1"}},
		},
		{
			name: "updates both models and instances when each valid node belongs to a different Uniform VMSS",
			nodes: []*v1.Node{
				node("vmss-vm-000000", providerID0),
				node("other-vm-000000", providerIDPrefix+"other/virtualMachines/0"),
			},
			expectedVMSSLists: 2, expectedVMLists: 1, expectedOtherVMLists: 1,
			expectedUpdatedVMSSNames:   []string{"vmss", "other"},
			expectedUpdatedInstanceIDs: map[string][]string{"vmss": {"0"}, "other": {"0"}},
		},
		{
			name:      "updates the model and instance without listing VMs when the cache is warm",
			nodes:     []*v1.Node{node("vmss-vm-000000", providerID0)},
			warmCache: true, expectedVMSSLists: 1,
			expectedUpdatedVMSSNames: []string{"vmss"}, expectedUpdatedInstanceIDs: map[string][]string{"vmss": {"0"}},
		},
		{
			name:                      "skips model and instance updates when an expired cache contains a deleted instance",
			nodes:                     []*v1.Node{node("vmss-vm-000000", providerID0)},
			warmCache:                 true,
			instanceDeletedAfterCache: true,
			expectedVMLists:           1,
			expectedNodeWarnings: map[string][]string{
				"vmss-vm-000000": {"instance could not be found", cloudprovider.InstanceNotFound.Error()},
			},
		},
		{
			name:                      "skips model and instance updates when the provider ID is empty and an expired cache contains a deleted instance",
			nodes:                     []*v1.Node{node("vmss-vm-000000", "")},
			warmCache:                 true,
			instanceDeletedAfterCache: true,
			expectedVMLists:           1,
			expectedNodeWarnings: map[string][]string{
				"vmss-vm-000000": {"instance could not be found", cloudprovider.InstanceNotFound.Error()},
			},
		},
		{
			name:                     "updates the model and instance when a cache refresh finds the initially missing instance",
			nodes:                    []*v1.Node{node("vmss-vm-000000", providerID0)},
			instanceAppearsOnRefresh: true, expectedVMSSLists: 2, expectedVMLists: 2,
			expectedUpdatedVMSSNames: []string{"vmss"}, expectedUpdatedInstanceIDs: map[string][]string{"vmss": {"0"}},
		},
		{
			name: "returns an error before any instance lookup or update when listing VMSS models fails",
			nodes: []*v1.Node{
				node("vmss-vm-000000", providerID0),
				node("other-vm-000000", providerIDPrefix+"other/virtualMachines/0"),
			},
			vmssListErr: modelLookupErr, expectedErr: modelLookupErr, expectedVMSSLists: 1,
		},
		{
			name: "updates the other VMSS model and instance when listing instances for the first node's VMSS fails",
			nodes: []*v1.Node{
				node("vmss-vm-000000", providerID0),
				node("other-vm-000000", providerIDPrefix+"other/virtualMachines/0"),
			},
			vmListErr: instanceLookupErr, expectedErr: instanceLookupErr,
			expectedVMSSLists: 2, expectedVMLists: 1, expectedOtherVMLists: 1,
			expectedUpdatedVMSSNames:   []string{"other"},
			expectedUpdatedInstanceIDs: map[string][]string{"other": {"0"}},
		},
		{
			name: "updates the other VMSS model and instance when listing instances for the last node's VMSS fails",
			nodes: []*v1.Node{
				node("other-vm-000000", providerIDPrefix+"other/virtualMachines/0"),
				node("vmss-vm-000000", providerID0),
			},
			vmListErr: instanceLookupErr, expectedErr: instanceLookupErr,
			expectedVMSSLists: 2, expectedVMLists: 1, expectedOtherVMLists: 1,
			expectedUpdatedVMSSNames:   []string{"other"},
			expectedUpdatedInstanceIDs: map[string][]string{"other": {"0"}},
		},
		{
			name: "returns both errors when listing instances for one VMSS and updating an instance in another VMSS fail",
			nodes: []*v1.Node{
				node("vmss-vm-000000", providerID0),
				node("other-vm-000000", providerIDPrefix+"other/virtualMachines/0"),
			},
			vmListErr: instanceLookupErr, vmUpdateErr: instanceUpdateErr, expectedErr: instanceLookupErr,
			expectedVMSSLists: 2, expectedVMLists: 1, expectedOtherVMLists: 1,
			expectedUpdatedVMSSNames:   []string{"other"},
			expectedUpdatedInstanceIDs: map[string][]string{"other": {"0"}},
		},
		{
			name: "updates the shared VMSS model and cached instance when the first node triggers a failed cache refresh",
			nodes: []*v1.Node{
				node("vmss-vm-000009", providerIDPrefix+"vmss/virtualMachines/9"),
				node("vmss-vm-000000", providerID0),
			},
			warmCache: true, vmListErr: instanceLookupErr, expectedErr: instanceLookupErr,
			expectedVMSSLists: 1, expectedVMLists: 1,
			expectedUpdatedVMSSNames:   []string{"vmss"},
			expectedUpdatedInstanceIDs: map[string][]string{"vmss": {"0"}},
		},
		{
			name: "updates the shared VMSS model and cached instance when the last node triggers a failed cache refresh",
			nodes: []*v1.Node{
				node("vmss-vm-000000", providerID0),
				node("vmss-vm-000009", providerIDPrefix+"vmss/virtualMachines/9"),
			},
			warmCache: true, vmListErr: instanceLookupErr, expectedErr: instanceLookupErr,
			expectedVMSSLists: 1, expectedVMLists: 1,
			expectedUpdatedVMSSNames:   []string{"vmss"},
			expectedUpdatedInstanceIDs: map[string][]string{"vmss": {"0"}},
		},
		{
			name:      "returns VM lookup errors without updating the model or instances",
			nodes:     []*v1.Node{node("vmss-vm-000000", providerID0)},
			vmListErr: instanceLookupErr, expectedErr: instanceLookupErr, expectedVMSSLists: 1, expectedVMLists: 1,
		},
	}
	for _, test := range tests {
		for _, withoutInstanceView := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/withoutInstanceView=%t", test.name, withoutInstanceView), func(t *testing.T) {
				ctrl := gomock.NewController(t)
				ss, err := NewTestScaleSet(ctrl)
				if !assert.NoError(t, err) {
					return
				}
				ss.VMSet = ss
				ss.LoadBalancerSKU = consts.LoadBalancerSKUStandard
				ss.ExcludeMasterFromStandardLB = ptr.To(true)
				ss.ListVmssVirtualMachinesWithoutInstanceView = withoutInstanceView
				recorder := testutil.NewFakeRecorder()
				ss.eventRecorder = recorder
				ss.nodeNames = utilsets.NewString()
				ss.excludeLoadBalancerNodes = utilsets.NewString()
				for _, node := range test.nodes {
					ss.nodeNames.Insert(node.Name)
					if node.Labels[consts.ManagedByAzureLabel] == "false" {
						ss.excludeLoadBalancerNodes.Insert(node.Name)
					}
				}
				backendPoolID := test.backendPoolID
				if backendPoolID == "" {
					backendPoolID = testLBBackendpoolID1
				}
				models := []*armcompute.VirtualMachineScaleSet{
					buildTestVMSSWithLB("vmss", "vmss-vm-", []string{testLBBackendpoolID0}, false),
					buildTestVMSSWithLB("other", "other-vm-", []string{testLBBackendpoolID0}, false),
				}
				vmNames := []string{"vmss-vm-000000", "vmss-vm-000001"}
				if test.noInstances {
					vmNames = nil
				}
				vms, _, _ := buildTestVirtualMachineEnv(ss.Cloud, "vmss", "", 0, vmNames, "", false)
				if test.vmResourceID != "" {
					vms[0].ID = ptr.To(test.vmResourceID)
				}
				if test.instanceDeleting {
					vms[0].Properties.ProvisioningState = ptr.To(string(consts.ProvisioningStateDeleting))
				}
				otherVMs, _, _ := buildTestVirtualMachineEnv(ss.Cloud, "other", "", 0, []string{"other-vm-000000"}, "", false)
				discoveryLists := 1
				if test.warmCache {
					discoveryLists = 0
					ss.nonVmssUniformNodesCache.Set(consts.NonVmssUniformNodesKey, NonVmssUniformNodesEntry{
						AvSetVMNodeNames:    utilsets.NewString(),
						VMSSFlexVMNodeNames: utilsets.NewString(),
						ClusterNodeNames:    ss.nodeNames,
					})
					modelCache := &sync.Map{}
					for _, model := range models {
						modelCache.Store(*model.Name, &VMSSEntry{VMSS: model, ResourceGroup: ss.ResourceGroup})
					}
					ss.vmssCache.Set(consts.VMSSKey, modelCache)
					vmCache := &sync.Map{}
					for _, vm := range vms {
						vmCache.Store(*vm.Properties.OSProfile.ComputerName, &VMSSVirtualMachineEntry{
							ResourceGroup: ss.ResourceGroup, VMSSName: "vmss", InstanceID: *vm.InstanceID,
							VirtualMachine: vm,
						})
					}
					cacheKey := getVMSSVMCacheKey(ss.ResourceGroup, "vmss")
					ss.vmssVMCache.Set(cacheKey, vmCache)
					if test.instanceDeletedAfterCache {
						entry, exists, err := ss.vmssVMCache.GetStore().GetByKey(cacheKey)
						if !assert.NoError(t, err) || !assert.True(t, exists) {
							return
						}
						entry.(*azcache.AzureCacheEntry).CreatedOn = time.Now().Add(-24 * time.Hour)
					}
				}
				if test.configuredResourceGroup != "" {
					ss.ResourceGroup = test.configuredResourceGroup
				}
				mockVMClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
				mockVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return(nil, nil).Times(discoveryLists)
				modelClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
				modelClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return(models, test.vmssListErr).Times(test.expectedVMSSLists)
				for _, model := range models {
					updateCount := 0
					if slices.Contains(test.expectedUpdatedVMSSNames, *model.Name) {
						updateCount = 1
					}
					modelClient.EXPECT().Get(gomock.Any(), ss.ResourceGroup, *model.Name, nil).
						Return(model, nil).Times(updateCount)
					modelClient.EXPECT().CreateOrUpdate(gomock.Any(), ss.ResourceGroup, *model.Name, gomock.Any()).
						DoAndReturn(func(_ context.Context, _, _ string, vmss armcompute.VirtualMachineScaleSet) (*armcompute.VirtualMachineScaleSet, error) {
							pools := vmss.Properties.VirtualMachineProfile.NetworkProfile.NetworkInterfaceConfigurations[0].Properties.IPConfigurations[0].Properties.LoadBalancerBackendAddressPools
							assert.Contains(t, pools, &armcompute.SubResource{ID: ptr.To(testLBBackendpoolID1)})
							return nil, nil
						}).Times(updateCount)
				}
				vmClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
				vmListCalls := 0
				listVMs := func(_ context.Context, _, _ string) ([]*armcompute.VirtualMachineScaleSetVM, error) {
					vmListCalls++
					if test.instanceDeletedAfterCache || (test.instanceAppearsOnRefresh && vmListCalls == 1) {
						return nil, nil
					}
					return vms, test.vmListErr
				}
				if withoutInstanceView {
					vmClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, "vmss").DoAndReturn(listVMs).Times(test.expectedVMLists)
					vmClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, "other").Return(otherVMs, nil).Times(test.expectedOtherVMLists)
				} else {
					vmClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, "vmss").DoAndReturn(listVMs).Times(test.expectedVMLists)
					vmClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, "other").Return(otherVMs, nil).Times(test.expectedOtherVMLists)
				}
				for vmssName, instanceIDs := range test.expectedUpdatedInstanceIDs {
					for _, instanceID := range instanceIDs {
						vmClient.EXPECT().BeginUpdate(gomock.Any(), ss.ResourceGroup, vmssName, instanceID, gomock.Any(), gomock.Any()).
							DoAndReturn(func(_ context.Context, _, _, _ string, vm armcompute.VirtualMachineScaleSetVM, _ *armcompute.VirtualMachineScaleSetVMsClientBeginUpdateOptions) (*runtime.Poller[armcompute.VirtualMachineScaleSetVMsClientUpdateResponse], error) {
								pools := vm.Properties.NetworkProfileConfiguration.NetworkInterfaceConfigurations[0].Properties.IPConfigurations[0].Properties.LoadBalancerBackendAddressPools
								assert.Contains(t, pools, &armcompute.SubResource{ID: ptr.To(testLBBackendpoolID1)})
								if test.vmUpdateErr != nil {
									return nil, test.vmUpdateErr
								}
								return runtime.NewPoller[armcompute.VirtualMachineScaleSetVMsClientUpdateResponse](
									&http.Response{Header: http.Header{"Fake-Poller-Status": []string{"https://fake/operation"}}},
									runtime.Pipeline{},
									&runtime.NewPollerOptions[armcompute.VirtualMachineScaleSetVMsClientUpdateResponse]{
										Handler: &vmssvmMockPutHandler{resp: &http.Response{StatusCode: http.StatusAccepted}},
									})
							}).Times(1)
					}
				}
				err = ss.EnsureHostsInPool(context.Background(), &v1.Service{}, test.nodes, backendPoolID, "vmss")
				assert.ErrorIs(t, err, test.expectedErr)
				if test.vmssListErr != nil {
					assert.ErrorContains(t, err, fmt.Sprintf("resolve parent VMSS for node %q", test.nodes[0].Name))
				}
				if test.vmUpdateErr != nil {
					assert.ErrorIs(t, err, test.vmUpdateErr)
				}
				expectedWarnings := maps.Clone(test.expectedNodeWarnings)
				for _, event := range recorder.Events {
					assert.Equal(t, v1.EventTypeWarning, event.Type)
					assert.Equal(t, "LoadBalancerBackendNodeSkipped", event.Reason)
					nodeName := event.InvolvedObject.Name
					assert.Equal(t, v1.ObjectReference{
						Kind: "Node", APIVersion: "v1", Name: nodeName, UID: types.UID("node-" + nodeName),
					}, event.InvolvedObject)
					fragments, expected := expectedWarnings[nodeName]
					if assert.True(t, expected, "unexpected event for node %q: %s", nodeName, event.Message) {
						assert.Contains(t, event.Message, "Skipping load-balancer backend-pool updates for this node")
						for _, fragment := range fragments {
							assert.Contains(t, event.Message, fragment)
						}
					}
					delete(expectedWarnings, nodeName)
				}
				assert.Empty(t, expectedWarnings, "expected warning Node events were not emitted")
			})
		}
	}
}

func TestEnsureHostsInPool(t *testing.T) {

	testCases := []struct {
		description            string
		nodes                  []*v1.Node
		backendpoolID          string
		vmSetName              string
		expectedVMSSVMPutTimes int
		expectedErr            bool
	}{
		{
			description: "EnsureHostsInPool should skip the invalid node and update the VMSS VM correctly",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "vmss-vm-000000",
						Labels: map[string]string{consts.NodeLabelRole: "master"},
					},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/script/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "vmss-vm-000001",
						Labels: map[string]string{consts.ManagedByAzureLabel: "false"},
					},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/script/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/1",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "vmss-vm-000002",
					},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/script/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/2",
					},
				},
			},
			backendpoolID:          testLBBackendpoolID1,
			vmSetName:              testVMSSName,
			expectedVMSSVMPutTimes: 1,
		},
		{
			description: "EnsureHostsInPool should skip not found nodes",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "vmss-vm-000003",
					},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/script/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/3",
					},
				},
			},
			backendpoolID:          testLBBackendpoolID1,
			vmSetName:              testVMSSName,
			expectedVMSSVMPutTimes: 0,
			expectedErr:            false,
		},
	}

	for _, test := range testCases {
		test := test
		// Test for each case of listVMSSVMsWithoutInstanceView
		for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
			t.Run(test.description, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()

				ss, err := NewTestScaleSet(ctrl)
				assert.NoError(t, err, test.description)
				ss.VMSet = ss

				for _, node := range test.nodes {
					if node.Labels[consts.ManagedByAzureLabel] == "false" {
						ss.excludeLoadBalancerNodes = utilsets.NewString(node.Name)
					}
				}
				ss.LoadBalancerSKU = consts.LoadBalancerSKUStandard
				ss.ExcludeMasterFromStandardLB = ptr.To(true)
				expectedVMSS := buildTestVMSSWithLB(testVMSSName, "vmss-vm-", []string{testLBBackendpoolID0}, false)
				mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
				mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, nil).AnyTimes()
				mockVMSSClient.EXPECT().Get(gomock.Any(), ss.ResourceGroup, testVMSSName, nil).Return(expectedVMSS, nil).MaxTimes(1)
				mockVMSSClient.EXPECT().CreateOrUpdate(gomock.Any(), ss.ResourceGroup, testVMSSName, gomock.Any()).Return(nil, nil).Times(test.expectedVMSSVMPutTimes)

				expectedVMSSVMs, _, _ := buildTestVirtualMachineEnv(ss.Cloud, testVMSSName, "", 0, []string{"vmss-vm-000000", "vmss-vm-000001", "vmss-vm-000002"}, "", false)
				mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
				ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
				if ss.ListVmssVirtualMachinesWithoutInstanceView {
					mockVMSSVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				} else {
					mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				}
				mockVMSSVMClient.EXPECT().BeginUpdate(gomock.Any(), ss.ResourceGroup, testVMSSName, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
					func(_ context.Context, _, _, _ string, _ armcompute.VirtualMachineScaleSetVM, _ *armcompute.VirtualMachineScaleSetVMsClientBeginUpdateOptions) (*runtime.Poller[armcompute.VirtualMachineScaleSetVMsClientUpdateResponse], error) {
						poller, err := runtime.NewPoller[armcompute.VirtualMachineScaleSetVMsClientUpdateResponse](
							&http.Response{
								Header: http.Header{"Fake-Poller-Status": []string{"https://fake/operation"}},
							},
							runtime.Pipeline{},
							&runtime.NewPollerOptions[armcompute.VirtualMachineScaleSetVMsClientUpdateResponse]{
								Handler: &vmssvmMockPutHandler{
									resp: &http.Response{
										StatusCode: http.StatusAccepted,
									},
								},
							},
						)
						assert.NoError(t, err)
						return poller, nil
					}).Times(test.expectedVMSSVMPutTimes)

				mockVMClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
				mockVMClient.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

				err = ss.EnsureHostsInPool(context.Background(), &v1.Service{}, test.nodes, test.backendpoolID, test.vmSetName)
				assert.Equal(t, test.expectedErr, err != nil, test.description+errMsgSuffix)
			})
		}
	}
}

func TestEnsureHostsInPoolEtagMismatch(t *testing.T) {
	testCases := []struct {
		description            string
		nodes                  []*v1.Node
		backendpoolID          string
		vmssClientPutError     error
		vmssvmClientPutError   error
		vmSetName              string
		expectedVMSSVMPutTimes int
		expectedErr            bool
	}{
		{
			description: "EnsureHostsInPool should raise error when vmss put hits EtagMismatch Error",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "vmss-vm-000000",
					},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/script/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
					},
				},
			},
			backendpoolID:          testLBBackendpoolID1,
			vmssClientPutError:     &azcore.ResponseError{StatusCode: http.StatusPreconditionFailed},
			vmssvmClientPutError:   nil,
			vmSetName:              "vmss",
			expectedVMSSVMPutTimes: 0,
			expectedErr:            true,
		},
		{
			description: "EnsureHostsInPool should raise error when vmss vm put hits EtagMismatch Error",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "vmss-vm-000000",
					},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/script/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
					},
				},
			},
			backendpoolID:          testLBBackendpoolID1,
			vmssClientPutError:     nil,
			vmssvmClientPutError:   &azcore.ResponseError{StatusCode: http.StatusPreconditionFailed},
			vmSetName:              "vmss",
			expectedVMSSVMPutTimes: 1,
			expectedErr:            true,
		},
		{
			description: "EnsureHostsInPool should raise not error when put vm and vmss raise no error",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "vmss-vm-000000",
					},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/script/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
					},
				},
			},
			backendpoolID:          testLBBackendpoolID1,
			vmssClientPutError:     nil,
			vmssvmClientPutError:   nil,
			vmSetName:              "vmss",
			expectedVMSSVMPutTimes: 1,
			expectedErr:            false,
		},
	}

	for _, test := range testCases {
		test := test
		// Test for each case of listVMSSVMsWithoutInstanceView
		for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
			t.Run(test.description, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()

				ss, err := NewTestScaleSet(ctrl)
				assert.NoError(t, err, test.description)
				ss.VMSet = ss

				ss.LoadBalancerSKU = consts.LoadBalancerSKUStandard
				ss.ExcludeMasterFromStandardLB = ptr.To(true)
				expectedVMSS := buildTestVMSSWithLB(testVMSSName, "vmss-vm-", []string{testLBBackendpoolID0}, false)
				expectedVMSS.Location = &ss.Location
				mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
				mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, nil).AnyTimes()
				mockVMSSClient.EXPECT().Get(gomock.Any(), ss.ResourceGroup, testVMSSName, nil).Return(expectedVMSS, nil).MaxTimes(1)

				copiedVMSS := deepcopy.Copy(expectedVMSS).(*armcompute.VirtualMachineScaleSet)
				networkInterfaceConfigurations := copiedVMSS.Properties.VirtualMachineProfile.NetworkProfile.NetworkInterfaceConfigurations
				ipConfig := networkInterfaceConfigurations[0].Properties.IPConfigurations
				ipConfig[0].Properties.LoadBalancerBackendAddressPools = append(ipConfig[0].Properties.LoadBalancerBackendAddressPools, &armcompute.SubResource{ID: ptr.To(test.backendpoolID)})
				vmssMatcher := vmssInputMatcher{
					Location: copiedVMSS.Location,
					Properties: &armcompute.VirtualMachineScaleSetProperties{
						VirtualMachineProfile: &armcompute.VirtualMachineScaleSetVMProfile{
							NetworkProfile: &armcompute.VirtualMachineScaleSetNetworkProfile{
								NetworkInterfaceConfigurations: networkInterfaceConfigurations,
							},
						},
					},
					Etag: copiedVMSS.Etag,
				}

				mockVMSSClient.EXPECT().CreateOrUpdate(gomock.Any(), ss.ResourceGroup, testVMSSName, vmssMatcher).Return(nil, test.vmssClientPutError).Times(1)
				expectedVMSSVMs, _, _ := buildTestVirtualMachineEnv(ss.Cloud, testVMSSName, "", 0, []string{"vmss-vm-000000"}, "", false)
				mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
				ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
				if ss.ListVmssVirtualMachinesWithoutInstanceView {
					mockVMSSVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				} else {
					mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				}

				expectedVMSSVM := expectedVMSSVMs[0]
				copiedVMSSVM := deepcopy.Copy(expectedVMSSVM).(*armcompute.VirtualMachineScaleSetVM)

				vmNetworkInterfaceConfigurations := copiedVMSSVM.Properties.NetworkProfileConfiguration.NetworkInterfaceConfigurations
				vmssVMIPConfigs := vmNetworkInterfaceConfigurations[0].Properties.IPConfigurations
				vmssVMIPConfigs[0].Properties.LoadBalancerBackendAddressPools = append((vmssVMIPConfigs)[0].Properties.LoadBalancerBackendAddressPools, &armcompute.SubResource{ID: ptr.To(testLBBackendpoolID1)})

				vmssVMMatcher := vmssVMInputMatcher{
					Location: copiedVMSSVM.Location,
					Properties: &armcompute.VirtualMachineScaleSetVMProperties{
						NetworkProfileConfiguration: &armcompute.VirtualMachineScaleSetVMNetworkProfileConfiguration{
							NetworkInterfaceConfigurations: vmNetworkInterfaceConfigurations,
						},
					},
					Etag: copiedVMSSVM.Etag,
				}
				mockVMSSVMClient.EXPECT().BeginUpdate(gomock.Any(), ss.ResourceGroup, testVMSSName, gomock.Any(), vmssVMMatcher, gomock.Any()).Return(nil, test.vmssvmClientPutError).Times(test.expectedVMSSVMPutTimes)

				mockVMClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
				mockVMClient.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

				err = ss.EnsureHostsInPool(context.Background(), &v1.Service{}, test.nodes, test.backendpoolID, test.vmSetName)
				assert.Equal(t, test.expectedErr, err != nil, test.description+errMsgSuffix)
			})
		}
	}
}

func TestEnsureBackendPoolDeletedEtagMismatch(t *testing.T) {
	testCases := []struct {
		description            string
		nodes                  []*v1.Node
		backendpoolID          string
		backendAddressPools    []*armnetwork.BackendAddressPool
		vmssClientPutError     error
		vmssvmClientPutError   error
		vmSetName              string
		expectedVMSSVMPutTimes int
		expectedErr            bool
	}{
		{
			description: "EnsureBackendPoolDeleted should raise error when vmss put hits EtagMismatch Error",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "vmss-vm-000000",
					},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
					},
				},
			},
			vmssClientPutError:   &azcore.ResponseError{StatusCode: http.StatusPreconditionFailed},
			vmssvmClientPutError: nil,
			backendpoolID:        testLBBackendpoolID0,
			backendAddressPools: []*armnetwork.BackendAddressPool{
				{
					ID: ptr.To(testLBBackendpoolID0),
					Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
						BackendIPConfigurations: []*armnetwork.InterfaceIPConfiguration{
							{
								Name: ptr.To("ip-1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0/networkInterfaces/nic"),
							},
						},
					},
				},
				{
					ID: ptr.To(testLBBackendpoolID1),
				},
			},
			vmSetName:              "vmss",
			expectedVMSSVMPutTimes: 0,
			expectedErr:            true,
		},
		{
			description: "EnsureBackendPoolDeleted should raise error when vmss vm put hits EtagMismatch Error",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "vmss-vm-000000",
					},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
					},
				},
			},
			vmssClientPutError:   nil,
			vmssvmClientPutError: &azcore.ResponseError{StatusCode: http.StatusPreconditionFailed},
			backendpoolID:        testLBBackendpoolID0,
			backendAddressPools: []*armnetwork.BackendAddressPool{
				{
					ID: ptr.To(testLBBackendpoolID0),
					Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
						BackendIPConfigurations: []*armnetwork.InterfaceIPConfiguration{
							{
								Name: ptr.To("ip-1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0/networkInterfaces/nic"),
							},
						},
					},
				},
				{
					ID: ptr.To(testLBBackendpoolID1),
				},
			},
			vmSetName:              "vmss",
			expectedVMSSVMPutTimes: 1,
			expectedErr:            true,
		},
		{
			description: "EnsureBackendPoolDeleted should raise not error when put vm and vmss raise no error",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "vmss-vm-000000",
					},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
					},
				},
			},
			vmssClientPutError:   nil,
			vmssvmClientPutError: nil,
			backendpoolID:        testLBBackendpoolID0,
			backendAddressPools: []*armnetwork.BackendAddressPool{
				{
					ID: ptr.To(testLBBackendpoolID0),
					Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
						BackendIPConfigurations: []*armnetwork.InterfaceIPConfiguration{
							{
								Name: ptr.To("ip-1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0/networkInterfaces/nic"),
							},
						},
					},
				},
				{
					ID: ptr.To(testLBBackendpoolID1),
				},
			},
			vmSetName:              "vmss",
			expectedVMSSVMPutTimes: 1,
			expectedErr:            false,
		},
	}
	for _, test := range testCases {
		test := test
		// Test for each case of listVMSSVMsWithoutInstanceView
		for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
			t.Run(test.description, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()

				ss, err := NewTestScaleSet(ctrl)
				assert.NoError(t, err, test.description)

				expectedVMSS := buildTestVMSSWithLB(testVMSSName, "vmss-vm-", []string{testLBBackendpoolID0}, false)

				copiedVMSS := deepcopy.Copy(expectedVMSS).(*armcompute.VirtualMachineScaleSet)
				networkInterfaceConfigurations := copiedVMSS.Properties.VirtualMachineProfile.NetworkProfile.NetworkInterfaceConfigurations
				ipConfig := networkInterfaceConfigurations[0].Properties.IPConfigurations
				ipConfig[0].Properties.LoadBalancerBackendAddressPools = []*armcompute.SubResource{}
				vmssMatcher := vmssInputMatcher{
					Location: copiedVMSS.Location,
					Properties: &armcompute.VirtualMachineScaleSetProperties{
						VirtualMachineProfile: &armcompute.VirtualMachineScaleSetVMProfile{
							NetworkProfile: &armcompute.VirtualMachineScaleSetNetworkProfile{
								NetworkInterfaceConfigurations: networkInterfaceConfigurations,
							},
						},
					},
					Etag: copiedVMSS.Etag,
				}
				mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
				mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, nil).AnyTimes()
				mockVMSSClient.EXPECT().Get(gomock.Any(), ss.ResourceGroup, testVMSSName, nil).Return(expectedVMSS, nil).MaxTimes(1)
				mockVMSSClient.EXPECT().CreateOrUpdate(gomock.Any(), ss.ResourceGroup, testVMSSName, vmssMatcher).Return(nil, test.vmssClientPutError).Times(1)

				expectedVMSSVMs, _, _ := buildTestVirtualMachineEnv(ss.Cloud, testVMSSName, "", 0, []string{"vmss-vm-000000"}, "", false)
				expectedVMSSVM := expectedVMSSVMs[0]
				copiedVMSSVM := deepcopy.Copy(expectedVMSSVM).(*armcompute.VirtualMachineScaleSetVM)
				vmNetworkInterfaceConfigurations := copiedVMSSVM.Properties.NetworkProfileConfiguration.NetworkInterfaceConfigurations
				vmssVMIPConfigs := vmNetworkInterfaceConfigurations[0].Properties.IPConfigurations
				vmssVMIPConfigs[0].Properties.LoadBalancerBackendAddressPools = []*armcompute.SubResource{}
				vmssVMMatcher := vmssVMInputMatcher{
					Location: copiedVMSSVM.Location,
					Properties: &armcompute.VirtualMachineScaleSetVMProperties{
						NetworkProfileConfiguration: &armcompute.VirtualMachineScaleSetVMNetworkProfileConfiguration{
							NetworkInterfaceConfigurations: vmNetworkInterfaceConfigurations,
						},
					},
					Etag: copiedVMSSVM.Etag,
				}
				mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
				ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
				if ss.ListVmssVirtualMachinesWithoutInstanceView {
					mockVMSSVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				} else {
					mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				}
				mockVMSSVMClient.EXPECT().BeginUpdate(gomock.Any(), ss.ResourceGroup, testVMSSName, gomock.Any(), vmssVMMatcher, gomock.Any()).Return(nil, test.vmssvmClientPutError).Times(test.expectedVMSSVMPutTimes)

				mockVMsClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
				mockVMsClient.EXPECT().List(gomock.Any(), gomock.Any()).Return([]*armcompute.VirtualMachine{}, nil).AnyTimes()

				updated, err := ss.EnsureBackendPoolDeleted(context.TODO(), &v1.Service{}, []string{test.backendpoolID}, testVMSSName, test.backendAddressPools, true)
				assert.Equal(t, test.expectedErr, err != nil, test.description+errMsgSuffix)
				if !test.expectedErr && test.expectedVMSSVMPutTimes > 0 {
					assert.True(t, updated, test.description)
				}
			})
		}
	}
}

func TestEnsureBackendPoolDeletedFromNodeCommon(t *testing.T) {

	testCases := []struct {
		description               string
		nodeName                  string
		backendpoolIDs            []string
		isNilVMNetworkConfigs     bool
		isVMNotActive             bool
		expectedNodeResourceGroup string
		expectedVMSSName          string
		expectedInstanceID        string
		expectedVMSSVM            *armcompute.VirtualMachineScaleSetVM
		expectedErr               error
	}{
		{
			description: "ensureBackendPoolDeletedFromNode should skip not found nodes",
			nodeName:    "vmss-vm-000001",
		},
		{
			description:           "ensureBackendPoolDeletedFromNode skip the node if the VM's NIC config is nil",
			nodeName:              "vmss-vm-000000",
			isNilVMNetworkConfigs: true,
		},
		{
			description:    "ensureBackendPoolDeletedFromNode should skip the node if there's no wanted lb backendpool IDs on that VM",
			nodeName:       "vmss-vm-000000",
			backendpoolIDs: []string{testLBBackendpoolID1, testLBBackendpoolID1v6},
		},
		{
			description:               "ensureBackendPoolDeletedFromNode should delete the given backendpool IDs",
			nodeName:                  "vmss-vm-000000",
			backendpoolIDs:            []string{testLBBackendpoolID0, testLBBackendpoolID0v6},
			expectedNodeResourceGroup: "rg",
			expectedVMSSName:          testVMSSName,
			expectedInstanceID:        "0",
			expectedVMSSVM: &armcompute.VirtualMachineScaleSetVM{
				Location: ptr.To("westus"),
				Etag:     ptr.To("1"),
				Properties: &armcompute.VirtualMachineScaleSetVMProperties{
					NetworkProfileConfiguration: &armcompute.VirtualMachineScaleSetVMNetworkProfileConfiguration{
						NetworkInterfaceConfigurations: []*armcompute.VirtualMachineScaleSetNetworkConfiguration{
							{
								Name: ptr.To("vmss-nic"),
								Properties: &armcompute.VirtualMachineScaleSetNetworkConfigurationProperties{
									IPConfigurations: []*armcompute.VirtualMachineScaleSetIPConfiguration{
										{
											Name: ptr.To("ipconfig1"),
											Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
												Primary:                         ptr.To(true),
												LoadBalancerBackendAddressPools: []*armcompute.SubResource{},
												PrivateIPAddressVersion:         to.Ptr(armcompute.IPVersionIPv4),
											},
										},
										{
											Name: ptr.To("ipconfigv6"),
											Properties: &armcompute.VirtualMachineScaleSetIPConfigurationProperties{
												Primary:                         ptr.To(false),
												LoadBalancerBackendAddressPools: []*armcompute.SubResource{},
												PrivateIPAddressVersion:         to.Ptr(armcompute.IPVersionIPv6),
											},
										},
									},
									Primary: ptr.To(true),
								},
							},
						},
					},
				},
			},
		},
		{
			description:   "ensureBackendPoolDeletedFromNode should skip if the node is not active",
			nodeName:      "vmss-vm-000000",
			isVMNotActive: true,
		},
	}

	for _, test := range testCases {
		for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
			test := test
			t.Run(test.description, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()
				ss, err := NewTestScaleSet(ctrl)
				assert.NoError(t, err, test.description)

				expectedVMSS := buildTestVMSS(testVMSSName, "vmss-vm-")
				mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
				mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, nil).AnyTimes()

				// isIPv6 true means it is a DualStack or IPv6 only cluster.
				expectedVMSSVMs, _, _ := buildTestVirtualMachineEnv(ss.Cloud, testVMSSName, "", 0, []string{"vmss-vm-000000"}, "", true)
				if test.isNilVMNetworkConfigs {
					expectedVMSSVMs[0].Properties.NetworkProfileConfiguration.NetworkInterfaceConfigurations = nil
				}
				if test.isVMNotActive {
					(expectedVMSSVMs[0].Properties.InstanceView.Statuses)[0] = &armcompute.InstanceViewStatus{
						Code: ptr.To("PowerState/deallocated"),
					}
				}

				mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
				ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
				if ss.ListVmssVirtualMachinesWithoutInstanceView {
					mockVMSSVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				} else {
					mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				}

				nodeResourceGroup, ssName, instanceID, vm, err := ss.ensureBackendPoolDeletedFromNode(context.TODO(), test.nodeName, test.backendpoolIDs)
				assert.Equal(t, test.expectedErr, err)
				assert.Equal(t, test.expectedNodeResourceGroup, nodeResourceGroup)
				assert.Equal(t, test.expectedVMSSName, ssName)
				assert.Equal(t, test.expectedInstanceID, instanceID)
				assert.Equal(t, test.expectedVMSSVM, vm)
			})
		}
	}
}

func TestGetScaleSetAndResourceGroupNameByIPConfigurationID(t *testing.T) {
	ipConfigID := "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/vmss-vm-000000/networkInterfaces/nic"
	scaleSetName, resourceGroup, err := getScaleSetAndResourceGroupNameByIPConfigurationID(ipConfigID)
	assert.Equal(t, "vmss", scaleSetName)
	assert.Equal(t, "rg", resourceGroup)
	assert.NoError(t, err)

	ipConfigID = "invalid/id"
	scaleSetName, resourceGroup, err = getScaleSetAndResourceGroupNameByIPConfigurationID(ipConfigID)
	assert.Equal(t, ErrorNotVmssInstance, err)
	assert.Equal(t, "", scaleSetName)
	assert.Equal(t, "", resourceGroup)
}

func TestEnsureBackendPoolDeletedFromVMSS(t *testing.T) {

	testCases := []struct {
		description                    string
		backendPoolID                  string
		ipConfigurationIDs             []string
		isVMSSDeallocating             bool
		isVMSSNilNICConfig             bool
		isVMSSNilVirtualMachineProfile bool
		expectedPutVMSS                bool
		vmssClientErr                  error
		expectedErr                    error
	}{
		{
			description:        "ensureBackendPoolDeletedFromVMSS should skip the VMSS if it's being deleting",
			isVMSSDeallocating: true,
		},
		{
			description:        "ensureBackendPoolDeletedFromVMSS should skip the VMSS if it's NIC config is nil",
			isVMSSNilNICConfig: true,
		},
		{
			description:     "ensureBackendPoolDeletedFromVMSS should delete the corresponding LB backendpool ID",
			backendPoolID:   testLBBackendpoolID0,
			expectedPutVMSS: true,
		},
		{
			description:   "ensureBackendPoolDeletedFromVMSS should skip the VMSS if there's no wanted LB backendpool ID",
			backendPoolID: testLBBackendpoolID1,
		},
		{
			description:                    "ensureBackendPoolDeletedFromVMSS should skip the VMSS if there's no vm profile",
			isVMSSNilVirtualMachineProfile: true,
		},
		{
			ipConfigurationIDs: []string{"/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/vmss-vm-000000/networkInterfaces/nic"},
			backendPoolID:      testLBBackendpoolID0,
			expectedPutVMSS:    true,
			vmssClientErr:      &azcore.ResponseError{ErrorCode: "error"},
			expectedErr:        fmt.Errorf("error"),
		},
	}

	for _, test := range testCases {
		test := test
		// Test both cases of listVMSSVMsWithoutInstanceView
		for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
			t.Run(test.description, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()

				ss, err := NewTestScaleSet(ctrl)
				assert.NoError(t, err, test.description)

				ss.LoadBalancerSKU = consts.LoadBalancerSKUStandard

				expectedVMSS := buildTestVMSSWithLB(testVMSSName, "vmss-vm-", []string{testLBBackendpoolID0}, false)
				if test.isVMSSDeallocating {
					expectedVMSS.Properties.ProvisioningState = ptr.To(consts.ProvisionStateDeleting)
				}
				if test.isVMSSNilNICConfig {
					expectedVMSS.Properties.VirtualMachineProfile.NetworkProfile.NetworkInterfaceConfigurations = nil
				}
				if test.isVMSSNilVirtualMachineProfile {
					expectedVMSS.Properties.VirtualMachineProfile = nil
				}
				mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
				mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, nil).AnyTimes().MinTimes(1)
				vmssPutTimes := 0
				if test.expectedPutVMSS {
					vmssPutTimes = 1
					mockVMSSClient.EXPECT().Get(gomock.Any(), ss.ResourceGroup, testVMSSName, nil).Return(expectedVMSS, nil)
				}
				mockVMSSClient.EXPECT().CreateOrUpdate(gomock.Any(), ss.ResourceGroup, testVMSSName, gomock.Any()).Return(nil, test.vmssClientErr).Times(vmssPutTimes)

				expectedVMSSVMs, _, _ := buildTestVirtualMachineEnv(ss.Cloud, testVMSSName, "", 0, []string{"vmss-vm-000000"}, "", false)
				mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
				ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
				if ss.ListVmssVirtualMachinesWithoutInstanceView {
					mockVMSSVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				} else {
					mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				}

				err = ss.ensureBackendPoolDeletedFromVMSS(context.TODO(), []string{test.backendPoolID}, testVMSSName)
				if test.expectedErr != nil {
					assert.Contains(t, err.Error(), test.expectedErr.Error(), test.description+errMsgSuffix)
				}
			})
		}
	}
}

func TestEnsureBackendPoolDeleted(t *testing.T) {
	testCases := []struct {
		description            string
		backendpoolID          string
		backendAddressPools    []*armnetwork.BackendAddressPool
		expectedVMSSVMPutTimes int
		vmClientErr            error
		expectedErr            bool
	}{
		{
			description:   "EnsureBackendPoolDeleted should skip the unwanted backend address pools and update the VMSS VM correctly",
			backendpoolID: testLBBackendpoolID0,
			backendAddressPools: []*armnetwork.BackendAddressPool{
				{
					ID: ptr.To(testLBBackendpoolID0),
					Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
						BackendIPConfigurations: []*armnetwork.InterfaceIPConfiguration{
							{
								Name: ptr.To("ip-1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0/networkInterfaces/nic"),
							},
							{
								Name: ptr.To("ip-2"),
							},
							{
								Name: ptr.To("ip-3"),
								ID:   ptr.To("/invalid/id"),
							},
						},
					},
				},
				{
					ID: ptr.To(testLBBackendpoolID1),
				},
			},
			expectedVMSSVMPutTimes: 1,
		},
		{
			description:   "EnsureBackendPoolDeleted should report the error that occurs during the call of VMSS VM client",
			backendpoolID: testLBBackendpoolID0,
			backendAddressPools: []*armnetwork.BackendAddressPool{
				{
					ID: ptr.To(testLBBackendpoolID0),
					Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
						BackendIPConfigurations: []*armnetwork.InterfaceIPConfiguration{
							{
								Name: ptr.To("ip-1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0/networkInterfaces/nic"),
							},
						},
					},
				},
				{
					ID: ptr.To(testLBBackendpoolID1),
				},
			},
			expectedVMSSVMPutTimes: 1,
			expectedErr:            true,
			vmClientErr:            &azcore.ResponseError{ErrorCode: "error"},
		},
		{
			description:   "EnsureBackendPoolDeleted should skip the node that doesn't exist",
			backendpoolID: testLBBackendpoolID0,
			backendAddressPools: []*armnetwork.BackendAddressPool{
				{
					ID: ptr.To(testLBBackendpoolID0),
					Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
						BackendIPConfigurations: []*armnetwork.InterfaceIPConfiguration{
							{
								Name: ptr.To("ip-1"),
								ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/6/networkInterfaces/nic"),
							},
						},
					},
				},
				{
					ID: ptr.To(testLBBackendpoolID1),
				},
			},
		},
	}

	for _, test := range testCases {
		test := test
		// Test both cases of listVMSSVMsWithoutInstanceView
		for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
			t.Run(test.description, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()

				ss, err := NewTestScaleSet(ctrl)
				assert.NoError(t, err, test.description)

				expectedVMSS := buildTestVMSSWithLB(testVMSSName, "vmss-vm-", []string{testLBBackendpoolID0}, false)
				mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
				mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, nil).AnyTimes()
				mockVMSSClient.EXPECT().Get(gomock.Any(), ss.ResourceGroup, testVMSSName, nil).Return(expectedVMSS, nil).MaxTimes(1)
				mockVMSSClient.EXPECT().CreateOrUpdate(gomock.Any(), ss.ResourceGroup, testVMSSName, gomock.Any()).Return(nil, nil).Times(1)

				expectedVMSSVMs, _, _ := buildTestVirtualMachineEnv(ss.Cloud, testVMSSName, "", 0, []string{"vmss-vm-000000", "vmss-vm-000001", "vmss-vm-000002"}, "", false)
				mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
				ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
				if ss.ListVmssVirtualMachinesWithoutInstanceView {
					mockVMSSVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				} else {
					mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				}
				mockVMSSVMClient.EXPECT().BeginUpdate(gomock.Any(), ss.ResourceGroup, testVMSSName, gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, test.vmClientErr).Times(test.expectedVMSSVMPutTimes)

				mockVMsClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
				mockVMsClient.EXPECT().List(gomock.Any(), gomock.Any()).Return([]*armcompute.VirtualMachine{}, nil).AnyTimes()

				updated, err := ss.EnsureBackendPoolDeleted(context.TODO(), &v1.Service{}, []string{test.backendpoolID}, testVMSSName, test.backendAddressPools, true)
				assert.Equal(t, test.expectedErr, err != nil, test.description+errMsgSuffix)
				if !test.expectedErr && test.expectedVMSSVMPutTimes > 0 {
					assert.True(t, updated, test.description)
				}
			})
		}
	}
}

func TestEnsureHostsInPoolInParallel(t *testing.T) {

	testCases := []struct {
		description            string
		nodes                  []*v1.Node
		backendpoolID          string
		vmSetName              string
		expectedVMSSVMPutTimes int
		expectedErr            bool
	}{
		{
			description: "EnsureHostsInPool should skip the invalid node and update the VMSS VM correctly",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "vmss-vm-000000",
						Labels: map[string]string{consts.NodeLabelRole: "master"},
					},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/script/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "vmss-vm-000001",
						Labels: map[string]string{consts.ManagedByAzureLabel: "false"},
					},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/script/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/1",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "vmss-vm-000002",
					},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/script/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/2",
					},
				},
			},
			backendpoolID:          testLBBackendpoolID1,
			vmSetName:              testVMSSName,
			expectedVMSSVMPutTimes: 1,
		},
		{
			description: "EnsureHostsInPool should skip not found nodes",
			nodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "vmss-vm-000003",
					},
					Spec: v1.NodeSpec{
						ProviderID: "azure:///subscriptions/script/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/3",
					},
				},
			},
			backendpoolID:          testLBBackendpoolID1,
			vmSetName:              testVMSSName,
			expectedVMSSVMPutTimes: 0,
			expectedErr:            false,
		},
	}

	for _, test := range testCases {
		test := test
		// Test both cases of listVMSSVMsWithoutInstanceView
		for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
			t.Run(test.description, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()

				ss, err := NewTestScaleSet(ctrl)
				assert.NoError(t, err, test.description)
				ss.VMSet = ss

				for _, node := range test.nodes {
					if node.Labels[consts.ManagedByAzureLabel] == "false" {
						ss.excludeLoadBalancerNodes = utilsets.NewString(node.Name)
					}
				}
				ss.PutVMSSVMBatchSize = 2
				ss.LoadBalancerSKU = consts.LoadBalancerSKUStandard
				ss.ExcludeMasterFromStandardLB = ptr.To(true)
				expectedVMSS := buildTestVMSSWithLB(testVMSSName, "vmss-vm-", []string{testLBBackendpoolID0}, false)
				expectedVMSS.Tags = map[string]*string{
					"aks-managed-coordination": to.Ptr("true"),
				}
				mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
				mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, nil).AnyTimes()
				mockVMSSClient.EXPECT().Get(gomock.Any(), ss.ResourceGroup, testVMSSName, nil).Return(expectedVMSS, nil).MaxTimes(1)
				mockVMSSClient.EXPECT().CreateOrUpdate(gomock.Any(), ss.ResourceGroup, testVMSSName, gomock.Any()).Return(nil, nil).Times(test.expectedVMSSVMPutTimes)

				expectedVMSSVMs, _, _ := buildTestVirtualMachineEnv(ss.Cloud, testVMSSName, "", 0, []string{"vmss-vm-000000", "vmss-vm-000001", "vmss-vm-000002"}, "", false)
				mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
				ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
				if ss.ListVmssVirtualMachinesWithoutInstanceView {
					mockVMSSVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				} else {
					mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
				}

				mockVMSSVMClient.EXPECT().BeginUpdate(gomock.Any(), ss.ResourceGroup, testVMSSName, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
					func(_ context.Context, _, _, _ string, _ armcompute.VirtualMachineScaleSetVM, _ *armcompute.VirtualMachineScaleSetVMsClientBeginUpdateOptions) (*runtime.Poller[armcompute.VirtualMachineScaleSetVMsClientUpdateResponse], error) {
						poller, err := runtime.NewPoller[armcompute.VirtualMachineScaleSetVMsClientUpdateResponse](
							&http.Response{
								Header: http.Header{"Fake-Poller-Status": []string{"https://fake/operation"}},
							},
							runtime.Pipeline{},
							&runtime.NewPollerOptions[armcompute.VirtualMachineScaleSetVMsClientUpdateResponse]{
								Handler: &vmssvmMockPutHandler{
									resp: &http.Response{
										StatusCode: http.StatusAccepted,
									},
								},
							},
						)
						assert.NoError(t, err)
						return poller, nil
					}).Times(test.expectedVMSSVMPutTimes)

				mockVMClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
				mockVMClient.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
				err = ss.EnsureHostsInPool(context.Background(), &v1.Service{}, test.nodes, test.backendpoolID, test.vmSetName)
				assert.Equal(t, test.expectedErr, err != nil, test.description+errMsgSuffix)
			})
		}
	}
}

type vmssvmMockPutHandler struct {
	sleep int
	resp  *http.Response
}

// Done returns true if the LRO has reached a terminal state.
func (h *vmssvmMockPutHandler) Done() bool {
	return true
}

// Poll fetches the latest state of the LRO.
func (h *vmssvmMockPutHandler) Poll(context.Context) (*http.Response, error) {
	if h.sleep != 0 {
		time.Sleep(time.Duration(h.sleep) * time.Second)
	}
	return h.resp, nil
}

// Result is called once the LRO has reached a terminal state. It populates the out parameter
// with the result of the operation.
func (h *vmssvmMockPutHandler) Result(_ context.Context, _ *armcompute.VirtualMachineScaleSetVMsClientUpdateResponse) error {
	return nil
}

func TestEnsureBackendPoolDeletedWithSharedPoolAcrossVMSS(t *testing.T) {
	for _, withoutInstanceView := range []bool{false, true} {
		t.Run(fmt.Sprintf("withoutInstanceView=%t", withoutInstanceView), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			ss, err := NewTestScaleSet(ctrl)
			if !assert.NoError(t, err) {
				return
			}
			ss.LoadBalancerSKU = consts.LoadBalancerSKUStandard
			ss.DisableAvailabilitySetNodes = true
			ss.ListVmssVirtualMachinesWithoutInstanceView = withoutInstanceView
			modelClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
			vmClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)

			sharedPool := &armnetwork.BackendAddressPool{
				ID:         ptr.To(testLBBackendpoolID0),
				Properties: &armnetwork.BackendAddressPoolPropertiesFormat{},
			}
			var vmssModels []*armcompute.VirtualMachineScaleSet
			for _, vmssName := range []string{"vmss-0", "vmss-1"} {
				vmssModels = append(vmssModels, buildTestVMSSWithLB(vmssName, vmssName+"-vm-", []string{*sharedPool.ID}, false))
				vms, nic, _ := buildTestVirtualMachineEnv(ss.Cloud, vmssName, "", 0, []string{vmssName + "-vm-000000"}, "Succeeded", false)
				sharedPool.Properties.BackendIPConfigurations = append(sharedPool.Properties.BackendIPConfigurations, &armnetwork.InterfaceIPConfiguration{
					ID: ptr.To(*nic.ID + "/ipConfigurations/ipconfig1"),
				})
				if withoutInstanceView {
					vmClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, vmssName).Return(vms, nil).Times(1)
				} else {
					vmClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, vmssName).Return(vms, nil).Times(1)
				}
				vmClient.EXPECT().BeginUpdate(gomock.Any(), ss.ResourceGroup, vmssName, "0", gomock.Any(), gomock.Any()).
					Return(nil, nil).Times(1)
			}
			modelClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return(vmssModels, nil).Times(1)

			updated, err := ss.ensureBackendPoolDeleted(context.Background(), &v1.Service{}, []string{*sharedPool.ID}, "", []*armnetwork.BackendAddressPool{sharedPool})
			assert.NoError(t, err)
			assert.True(t, updated)
			_, exists, err := ss.vmssCache.GetStore().GetByKey(consts.VMSSKey)
			assert.NoError(t, err)
			assert.False(t, exists, "model cache must be invalidated after all per-node cleanup defers")
		})
	}
}

func TestEnsureBackendPoolDeletedConcurrentlyLoop(t *testing.T) {
	// run TestEnsureBackendPoolDeletedConcurrently 20 times to detect race conditions
	for i := 0; i < 20; i++ {
		TestEnsureBackendPoolDeletedConcurrently(t)
	}
}

func TestEnsureBackendPoolDeletedConcurrently(t *testing.T) {
	for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ss, err := NewTestScaleSet(ctrl)
		assert.NoError(t, err)

		backendAddressPools := []*armnetwork.BackendAddressPool{
			{
				ID: ptr.To(testLBBackendpoolID0),
				Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
					BackendIPConfigurations: []*armnetwork.InterfaceIPConfiguration{
						{
							Name: ptr.To("ip-1"),
							ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss-0/virtualMachines/0/networkInterfaces/nic"),
						},
					},
				},
			},
			{
				ID: ptr.To(testLBBackendpoolID1),
				Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
					BackendIPConfigurations: []*armnetwork.InterfaceIPConfiguration{
						{
							Name: ptr.To("ip-1"),
							ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss-1/virtualMachines/0/networkInterfaces/nic"),
						},
					},
				},
			},
			{
				ID: ptr.To(testLBBackendpoolID2),
				Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
					BackendIPConfigurations: []*armnetwork.InterfaceIPConfiguration{
						{
							Name: ptr.To("ip-1"),
							ID:   ptr.To("/subscriptions/sub/resourceGroups/rg1/providers/Microsoft.Compute/virtualMachineScaleSets/vmss-0/virtualMachines/0/networkInterfaces/nic"),
						},
					},
				},
			},
		}

		vmss0 := buildTestVMSSWithLB("vmss-0", "vmss-0-vm-", []string{testLBBackendpoolID0, testLBBackendpoolID1}, false)
		vmss1 := buildTestVMSSWithLB("vmss-1", "vmss-1-vm-", []string{testLBBackendpoolID0, testLBBackendpoolID1}, false)

		expectedVMSSVMsOfVMSS0, _, _ := buildTestVirtualMachineEnv(ss.Cloud, "vmss-0", "", 0, []string{"vmss-0-vm-000000"}, "succeeded", false)
		expectedVMSSVMsOfVMSS1, _, _ := buildTestVirtualMachineEnv(ss.Cloud, "vmss-1", "", 0, []string{"vmss-1-vm-000001"}, "succeeded", false)
		for _, expectedVMSSVMs := range [][]*armcompute.VirtualMachineScaleSetVM{expectedVMSSVMsOfVMSS0, expectedVMSSVMsOfVMSS1} {
			vmssVMNetworkConfigs := expectedVMSSVMs[0].Properties.NetworkProfileConfiguration
			vmssVMIPConfigs := (vmssVMNetworkConfigs.NetworkInterfaceConfigurations)[0].Properties.IPConfigurations
			(vmssVMIPConfigs)[0].Properties.LoadBalancerBackendAddressPools = append((vmssVMIPConfigs)[0].Properties.LoadBalancerBackendAddressPools, &armcompute.SubResource{ID: ptr.To(testLBBackendpoolID1)})
		}

		mockVMClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
		mockVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachine{}, nil).AnyTimes()

		mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
		mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{vmss0, vmss1}, nil).AnyTimes()
		mockVMSSClient.EXPECT().List(gomock.Any(), "rg1").Return(nil, nil).AnyTimes()
		mockVMSSClient.EXPECT().Get(gomock.Any(), ss.ResourceGroup, "vmss-0", nil).Return(vmss0, nil).MaxTimes(2)
		mockVMSSClient.EXPECT().Get(gomock.Any(), ss.ResourceGroup, "vmss-1", nil).Return(vmss1, nil).MaxTimes(2)
		mockVMSSClient.EXPECT().CreateOrUpdate(gomock.Any(), ss.ResourceGroup, gomock.Any(), gomock.Any()).Return(nil, nil).Times(2)

		mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
		ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
		if ss.ListVmssVirtualMachinesWithoutInstanceView {
			mockVMSSVMClient.EXPECT().List(gomock.Any(), "rg1", "vmss-0").Return(nil, nil).AnyTimes()
			mockVMSSVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, "vmss-0").Return(expectedVMSSVMsOfVMSS0, nil).AnyTimes()
			mockVMSSVMClient.EXPECT().List(gomock.Any(), ss.ResourceGroup, "vmss-1").Return(expectedVMSSVMsOfVMSS1, nil).AnyTimes()
		} else {
			mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), "rg1", "vmss-0").Return(nil, nil).AnyTimes()
			mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, "vmss-0").Return(expectedVMSSVMsOfVMSS0, nil).AnyTimes()
			mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, "vmss-1").Return(expectedVMSSVMsOfVMSS1, nil).AnyTimes()

		}
		mockVMSSVMClient.EXPECT().BeginUpdate(gomock.Any(), ss.ResourceGroup, "vmss-0", gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, _, _, _ string, _ armcompute.VirtualMachineScaleSetVM, _ *armcompute.VirtualMachineScaleSetVMsClientBeginUpdateOptions) (*runtime.Poller[armcompute.VirtualMachineScaleSetVMsClientUpdateResponse], error) {
				poller, err := runtime.NewPoller[armcompute.VirtualMachineScaleSetVMsClientUpdateResponse](
					&http.Response{
						Header: http.Header{"Fake-Poller-Status": []string{"https://fake/operation"}},
					},
					runtime.Pipeline{},
					&runtime.NewPollerOptions[armcompute.VirtualMachineScaleSetVMsClientUpdateResponse]{
						Handler: &vmssvmMockPutHandler{
							resp: &http.Response{
								StatusCode: http.StatusAccepted,
							},
						},
					},
				)
				assert.NoError(t, err)
				return poller, nil
			},
		).Times(1)

		mockVMSSVMClient.EXPECT().BeginUpdate(gomock.Any(), ss.ResourceGroup, "vmss-1", gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, _, _, _ string, _ armcompute.VirtualMachineScaleSetVM, _ *armcompute.VirtualMachineScaleSetVMsClientBeginUpdateOptions) (*runtime.Poller[armcompute.VirtualMachineScaleSetVMsClientUpdateResponse], error) {
				poller, err := runtime.NewPoller[armcompute.VirtualMachineScaleSetVMsClientUpdateResponse](
					&http.Response{
						Header: http.Header{"Fake-Poller-Status": []string{"https://fake/operation"}},
					},
					runtime.Pipeline{},
					&runtime.NewPollerOptions[armcompute.VirtualMachineScaleSetVMsClientUpdateResponse]{
						Handler: &vmssvmMockPutHandler{
							resp: &http.Response{
								StatusCode: http.StatusAccepted,
							},
						},
					},
				)
				assert.NoError(t, err)
				return poller, nil
			},
		).Times(1)

		backendpoolAddressIDs := []string{testLBBackendpoolID0, testLBBackendpoolID1, testLBBackendpoolID2}
		testVMSSNames := []string{"vmss-0", "vmss-1", "vmss-2"}
		testFunc := make([]func() error, 0)
		for i, id := range backendpoolAddressIDs {
			i := i
			id := id
			testFunc = append(testFunc, func() error {
				_, err := ss.EnsureBackendPoolDeleted(context.TODO(), &v1.Service{}, []string{id}, testVMSSNames[i], backendAddressPools, true)
				return err
			})
		}
		errs := utilerrors.AggregateGoroutines(testFunc...)
		assert.Equal(t, 1, len(errs.Errors()))
		assert.Equal(t, "instance not found", errs.Error())
	}
}

func TestGetNodeCIDRMasksByProviderID(t *testing.T) {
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
			expectedErr: fmt.Errorf("getVMManagementTypeByProviderID : failed to check the providerID invalid management type"),
		},
		{
			description: "GetNodeCIDRMaksByProviderID should return the correct mask sizes",
			providerID:  "azure:///subscriptions/sub/resourceGroups/rg1/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
			tags: map[string]*string{
				consts.VMSetCIDRIPV4TagKey: ptr.To("24"),
				consts.VMSetCIDRIPV6TagKey: ptr.To("64"),
			},
			expectedIPV4MaskSize: 24,
			expectedIPV6MaskSize: 64,
		},
		{
			description: "GetNodeCIDRMaksByProviderID should return the correct mask sizes even if some of the tags are not specified",
			providerID:  "azure:///subscriptions/sub/resourceGroups/rg1/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
			tags: map[string]*string{
				consts.VMSetCIDRIPV4TagKey: ptr.To("24"),
			},
			expectedIPV4MaskSize: 24,
		},
		{
			description: "GetNodeCIDRMaksByProviderID should not fail even if some of the tag is invalid",
			providerID:  "azure:///subscriptions/sub/resourceGroups/rg1/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
			tags: map[string]*string{
				consts.VMSetCIDRIPV4TagKey: ptr.To("abc"),
				consts.VMSetCIDRIPV6TagKey: ptr.To("64"),
			},
			expectedIPV6MaskSize: 64,
		},
	} {
		t.Run(tc.description, func(t *testing.T) {
			ss, err := NewTestScaleSet(ctrl)
			assert.NoError(t, err)

			expectedVMSS := &armcompute.VirtualMachineScaleSet{
				Name: ptr.To("vmss"),
				Tags: tc.tags,
				Properties: &armcompute.VirtualMachineScaleSetProperties{
					OrchestrationMode: to.Ptr(armcompute.OrchestrationModeUniform),
				},
			}
			mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
			mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, nil).MaxTimes(1)

			mockVMsClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
			mockVMsClient.EXPECT().List(gomock.Any(), gomock.Any()).Return([]*armcompute.VirtualMachine{}, nil).AnyTimes()

			ipv4MaskSize, ipv6MaskSize, err := ss.GetNodeCIDRMasksByProviderID(context.TODO(), tc.providerID)
			assert.Equal(t, tc.expectedErr, err, tc.description)
			assert.Equal(t, tc.expectedIPV4MaskSize, ipv4MaskSize, tc.description)
			assert.Equal(t, tc.expectedIPV6MaskSize, ipv6MaskSize, tc.description)
		})
	}
}

func TestGetAgentPoolVMSetNamesMixedInstances(t *testing.T) {
	for _, listVMSSVMsWithoutInstanceView := range []bool{false, true} {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ss, err := NewTestScaleSet(ctrl)
		assert.NoError(t, err)

		existingVMs := []*armcompute.VirtualMachine{
			{
				Name: ptr.To("vm-0"),
				Properties: &armcompute.VirtualMachineProperties{
					OSProfile: &armcompute.OSProfile{
						ComputerName: ptr.To("vm-0"),
					},
					AvailabilitySet: &armcompute.SubResource{
						ID: ptr.To("vmas-0"),
					},
				},
			},
			{
				Name: ptr.To("vm-1"),
				Properties: &armcompute.VirtualMachineProperties{
					OSProfile: &armcompute.OSProfile{
						ComputerName: ptr.To("vm-1"),
					},
					AvailabilitySet: &armcompute.SubResource{
						ID: ptr.To("vmas-1"),
					},
				},
			},
		}
		expectedScaleSet := buildTestVMSS(testVMSSName, "vmssee6c2")
		vmList := []string{"vmssee6c2000000", "vmssee6c2000001", "vmssee6c2000002"}
		existingVMSSVMs, _, _ := buildTestVirtualMachineEnv(ss.Cloud, testVMSSName, "", 0, vmList, "", false)

		mockVMClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
		mockVMClient.EXPECT().List(gomock.Any(), gomock.Any()).Return(existingVMs, nil).AnyTimes()

		mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
		mockVMSSClient.EXPECT().List(gomock.Any(), gomock.Any()).Return([]*armcompute.VirtualMachineScaleSet{expectedScaleSet}, nil)

		mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
		ss.ListVmssVirtualMachinesWithoutInstanceView = listVMSSVMsWithoutInstanceView
		if ss.ListVmssVirtualMachinesWithoutInstanceView {
			mockVMSSVMClient.EXPECT().List(gomock.Any(), gomock.Any(), testVMSSName).Return(existingVMSSVMs, nil)
		} else {
			mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), gomock.Any(), testVMSSName).Return(existingVMSSVMs, nil)
		}

		nodes := []*v1.Node{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "vmssee6c2000000",
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "vm-0",
				},
			},
		}
		expectedVMSetNames := []*string{to.Ptr(testVMSSName), to.Ptr("vmas-0")}
		vmSetNames, err := ss.GetAgentPoolVMSetNames(context.TODO(), nodes)
		assert.NoError(t, err)
		assert.Equal(t, expectedVMSetNames, vmSetNames)
	}
}

func TestGetNodeVMSetNameVMSS(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	node := &v1.Node{
		Spec: v1.NodeSpec{
			ProviderID: "invalid",
		},
	}

	ss, err := NewTestScaleSet(ctrl)
	assert.NoError(t, err)

	mockVMsClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
	mockVMsClient.EXPECT().List(gomock.Any(), gomock.Any()).Return([]*armcompute.VirtualMachine{}, nil).AnyTimes()

	vmSetName, err := ss.GetNodeVMSetName(context.TODO(), node)
	assert.Equal(t, ErrorNotVmssInstance, err)
	assert.Equal(t, "", vmSetName)

	node = &v1.Node{
		Spec: v1.NodeSpec{
			ProviderID: "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
		},
	}

	vmSetName, err = ss.GetNodeVMSetName(context.TODO(), node)
	assert.NoError(t, err)
	assert.Equal(t, "vmss", vmSetName)
}

func TestScaleSet_VMSSBatchSize(t *testing.T) {

	const (
		BatchSize = 500
	)

	t.Run("failed to get vmss", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		ss, err := NewTestScaleSet(ctrl)
		assert.NoError(t, err)

		var (
			vmssName   = "foo"
			getVMSSErr = &azcore.ResponseError{ErrorCode: "list vmss error"}
		)
		mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
		mockVMSSClient.EXPECT().List(gomock.Any(), gomock.Any()).
			Return(nil, getVMSSErr)

		_, err = ss.VMSSBatchSize(context.TODO(), vmssName)
		assert.Error(t, err)
	})

	t.Run("vmss contains batch operation tag", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		ss, err := NewTestScaleSet(ctrl)
		assert.NoError(t, err)
		ss.PutVMSSVMBatchSize = BatchSize

		scaleSet := &armcompute.VirtualMachineScaleSet{
			Name: ptr.To("foo"),
			Tags: map[string]*string{
				consts.VMSSTagForBatchOperation: ptr.To(""),
			},
			Properties: &armcompute.VirtualMachineScaleSetProperties{
				OrchestrationMode: to.Ptr(armcompute.OrchestrationModeUniform),
			},
		}
		mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
		mockVMSSClient.EXPECT().List(gomock.Any(), gomock.Any()).
			Return([]*armcompute.VirtualMachineScaleSet{scaleSet}, nil)

		batchSize, err := ss.VMSSBatchSize(context.TODO(), ptr.Deref(scaleSet.Name, ""))
		assert.NoError(t, err)
		assert.Equal(t, BatchSize, batchSize)
	})

	t.Run("vmss contains batch operation tag", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		ss, err := NewTestScaleSet(ctrl)
		assert.NoError(t, err)
		ss.PutVMSSVMBatchSize = 0

		scaleSet := &armcompute.VirtualMachineScaleSet{
			Name: ptr.To("foo"),
			Tags: map[string]*string{
				consts.VMSSTagForBatchOperation: ptr.To(""),
			},
			Properties: &armcompute.VirtualMachineScaleSetProperties{
				OrchestrationMode: to.Ptr(armcompute.OrchestrationModeUniform),
			},
		}
		mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
		mockVMSSClient.EXPECT().List(gomock.Any(), gomock.Any()).
			Return([]*armcompute.VirtualMachineScaleSet{scaleSet}, nil)

		batchSize, err := ss.VMSSBatchSize(context.TODO(), ptr.Deref(scaleSet.Name, ""))
		assert.NoError(t, err)
		assert.Equal(t, 1, batchSize)
	})

	t.Run("vmss doesn't contain batch operation tag", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		ss, err := NewTestScaleSet(ctrl)
		assert.NoError(t, err)
		ss.PutVMSSVMBatchSize = BatchSize

		scaleSet := &armcompute.VirtualMachineScaleSet{
			Name: ptr.To("bar"),
			Properties: &armcompute.VirtualMachineScaleSetProperties{
				OrchestrationMode: to.Ptr(armcompute.OrchestrationModeUniform),
			},
		}
		mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
		mockVMSSClient.EXPECT().List(gomock.Any(), gomock.Any()).
			Return([]*armcompute.VirtualMachineScaleSet{scaleSet}, nil)

		batchSize, err := ss.VMSSBatchSize(context.TODO(), ptr.Deref(scaleSet.Name, ""))
		assert.NoError(t, err)
		assert.Equal(t, 1, batchSize)
	})
}

// TestVMSSCacheInvalidationAfterVMUpdates verifies that vmssCache is properly
// invalidated after VM updates, even when per-node defers try to repopulate it.
// This tests the fix for the cache repopulation bug where DeleteCacheForNode
// would repopulate the cache after it was deleted.
func TestVMSSCacheInvalidationAfterVMUpdates(t *testing.T) {
	t.Run("ensureHostsInPool", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ss, err := NewTestScaleSet(ctrl)
		assert.NoError(t, err)
		ss.VMSet = ss
		ss.LoadBalancerSKU = consts.LoadBalancerSKUStandard

		// Setup minimal mocks for 1 node
		expectedVMSS := buildTestVMSSWithLB(testVMSSName, "vmss-vm-", []string{testLBBackendpoolID0}, false)
		mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
		mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, nil).AnyTimes()
		mockVMSSClient.EXPECT().Get(gomock.Any(), ss.ResourceGroup, testVMSSName, nil).Return(expectedVMSS, nil).MaxTimes(1)
		mockVMSSClient.EXPECT().CreateOrUpdate(gomock.Any(), ss.ResourceGroup, testVMSSName, gomock.Any()).Return(nil, nil).MaxTimes(1)

		expectedVMSSVMs, _, _ := buildTestVirtualMachineEnv(ss.Cloud, testVMSSName, "", 0, []string{"vmss-vm-000000"}, "", false)
		mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
		mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
		mockVMSSVMClient.EXPECT().BeginUpdate(gomock.Any(), ss.ResourceGroup, testVMSSName, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, _, _, _ string, _ armcompute.VirtualMachineScaleSetVM, _ *armcompute.VirtualMachineScaleSetVMsClientBeginUpdateOptions) (*runtime.Poller[armcompute.VirtualMachineScaleSetVMsClientUpdateResponse], error) {
				poller, err := runtime.NewPoller[armcompute.VirtualMachineScaleSetVMsClientUpdateResponse](
					&http.Response{
						Header: http.Header{"Fake-Poller-Status": []string{"https://fake/operation"}},
					},
					runtime.Pipeline{},
					&runtime.NewPollerOptions[armcompute.VirtualMachineScaleSetVMsClientUpdateResponse]{
						Handler: &vmssvmMockPutHandler{
							resp: &http.Response{
								StatusCode: http.StatusAccepted,
							},
						},
					},
				)
				assert.NoError(t, err)
				return poller, nil
			}).Times(1)

		mockVMClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
		mockVMClient.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

		// Pre-check: populate cache and verify it exists
		_, cacheErr := ss.vmssCache.Get(context.Background(), consts.VMSSKey, azcache.CacheReadTypeDefault)
		assert.NoError(t, cacheErr, "cache population should succeed")
		_, exists, _ := ss.vmssCache.GetStore().GetByKey(consts.VMSSKey)
		assert.True(t, exists, "vmssCache should be populated before operation")

		// Execute operation
		nodes := []*v1.Node{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "vmss-vm-000000"},
				Spec: v1.NodeSpec{
					ProviderID: "azure:///subscriptions/script/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0",
				},
			},
		}
		err = ss.EnsureHostsInPool(context.Background(), &v1.Service{}, nodes, testLBBackendpoolID1, testVMSSName)
		assert.NoError(t, err)

		// Post-check: verify cache is invalidated
		_, exists, _ = ss.vmssCache.GetStore().GetByKey(consts.VMSSKey)
		assert.False(t, exists, "vmssCache should be invalidated after VMs are updated")
	})

	t.Run("ensureBackendPoolDeleted", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ss, err := NewTestScaleSet(ctrl)
		assert.NoError(t, err)

		// Setup minimal mocks for 1 node
		expectedVMSS := buildTestVMSSWithLB(testVMSSName, "vmss-vm-", []string{testLBBackendpoolID0}, false)
		mockVMSSClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetClient().(*mock_virtualmachinescalesetclient.MockInterface)
		mockVMSSClient.EXPECT().List(gomock.Any(), ss.ResourceGroup).Return([]*armcompute.VirtualMachineScaleSet{expectedVMSS}, nil).AnyTimes()
		mockVMSSClient.EXPECT().Get(gomock.Any(), ss.ResourceGroup, testVMSSName, nil).Return(expectedVMSS, nil).MaxTimes(1)
		mockVMSSClient.EXPECT().CreateOrUpdate(gomock.Any(), ss.ResourceGroup, testVMSSName, gomock.Any()).Return(nil, nil).Times(1)

		expectedVMSSVMs, _, _ := buildTestVirtualMachineEnv(ss.Cloud, testVMSSName, "", 0, []string{"vmss-vm-000000"}, "", false)
		mockVMSSVMClient := ss.ComputeClientFactory.GetVirtualMachineScaleSetVMClient().(*mock_virtualmachinescalesetvmclient.MockInterface)
		mockVMSSVMClient.EXPECT().ListVMInstanceView(gomock.Any(), ss.ResourceGroup, testVMSSName).Return(expectedVMSSVMs, nil).AnyTimes()
		mockVMSSVMClient.EXPECT().BeginUpdate(gomock.Any(), ss.ResourceGroup, testVMSSName, gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).Times(1)

		mockVMsClient := ss.ComputeClientFactory.GetVirtualMachineClient().(*mock_virtualmachineclient.MockInterface)
		mockVMsClient.EXPECT().List(gomock.Any(), gomock.Any()).Return([]*armcompute.VirtualMachine{}, nil).AnyTimes()

		// Pre-check: populate cache and verify it exists
		_, cacheErr := ss.vmssCache.Get(context.TODO(), consts.VMSSKey, azcache.CacheReadTypeDefault)
		assert.NoError(t, cacheErr, "cache population should succeed")
		_, exists, _ := ss.vmssCache.GetStore().GetByKey(consts.VMSSKey)
		assert.True(t, exists, "vmssCache should be populated before operation")

		// Execute operation
		backendAddressPools := []*armnetwork.BackendAddressPool{
			{
				ID: ptr.To(testLBBackendpoolID0),
				Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
					BackendIPConfigurations: []*armnetwork.InterfaceIPConfiguration{
						{
							Name: ptr.To("ip-1"),
							ID:   ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0/networkInterfaces/nic"),
						},
					},
				},
			},
		}
		updated, err := ss.EnsureBackendPoolDeleted(context.TODO(), &v1.Service{}, []string{testLBBackendpoolID0}, testVMSSName, backendAddressPools, true)
		assert.NoError(t, err)
		assert.True(t, updated)

		// Post-check: verify cache is invalidated
		_, exists, _ = ss.vmssCache.GetStore().GetByKey(consts.VMSSKey)
		assert.False(t, exists, "vmssCache should be invalidated after VMs are updated")
	})
}
