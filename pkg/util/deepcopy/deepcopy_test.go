/*
Copyright 2022 The Kubernetes Authors.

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

package deepcopy

import (
	"sync"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
	"github.com/stretchr/testify/assert"

	"k8s.io/utils/ptr"
)

type fakeStruct struct {
	Name string
}

type fakeIntf interface {
	Get() string
}

func (f fakeStruct) Get() string {
	return f.Name
}

// TestCopyBasic tests object with pointer, struct, map, slice, interface.
func TestCopyBasic(t *testing.T) {
	zones := to.SliceOfPtrs("zone0", "zone1")
	var vmOriginal = &armcompute.VirtualMachine{
		Properties: &armcompute.VirtualMachineProperties{
			ProvisioningState: ptr.To("Failed"),
		},
		Name:  ptr.To("vmOriginal"),
		Zones: zones,
		Tags: map[string]*string{
			"tag0": ptr.To("tagVal0"),
		},
	}
	vmCopied := Copy(vmOriginal).(*armcompute.VirtualMachine)

	psOriginal := vmOriginal.Properties.ProvisioningState
	psCopied := vmCopied.Properties.ProvisioningState
	assert.Equal(t, psOriginal, psCopied)
	assert.Equal(t, vmOriginal.Name, vmCopied.Name)
	assert.Equal(t, vmOriginal.Zones, vmCopied.Zones)
	assert.Equal(t, vmOriginal.Tags, vmCopied.Tags)

	var fakeOriginal fakeIntf = fakeStruct{Name: "fakeOriginal"}
	fakeCopied := Copy(fakeOriginal).(fakeIntf)
	assert.Equal(t, fakeOriginal.Get(), fakeCopied.Get())
}

// TestCopyVMInSyncMap tests object like armcompute.VirtualMachine in a sync.Map.
func TestCopyVMInSyncMap(t *testing.T) {
	var vmOriginal = &armcompute.VirtualMachine{
		Properties: &armcompute.VirtualMachineProperties{
			ProvisioningState: ptr.To("Failed"),
		},
		Name: ptr.To("vmOriginal"),
	}
	vmCacheOriginal := &sync.Map{}
	vmCacheOriginal.Store("vmOriginal", vmOriginal)
	vmCacheCopied := Copy(vmCacheOriginal).(*sync.Map)

	psOriginal := vmOriginal.Properties.ProvisioningState
	vCopied, ok := vmCacheCopied.Load("vmOriginal")
	assert.True(t, ok)
	vmCopied := vCopied.(*armcompute.VirtualMachine)
	psCopied := vmCopied.Properties.ProvisioningState
	assert.Equal(t, psOriginal, psCopied)
	assert.Equal(t, vmOriginal.Name, vmCopied.Name)
}

type vmssEntry struct {
	*armcompute.VirtualMachineScaleSet
	Name *string
}

// TestCopyVMSSEntryInSyncMap tests object like vmssEntry in sync.Map.
func TestCopyVMSSEntryInSyncMap(t *testing.T) {
	vmssEntryOriginal := &vmssEntry{
		Name: ptr.To("vmssEntryName"),
		VirtualMachineScaleSet: &armcompute.VirtualMachineScaleSet{
			Name: ptr.To("vmssOriginal"),
		},
	}
	vmssCacheOriginal := &sync.Map{}
	vmssCacheOriginal.Store("vmssEntry", vmssEntryOriginal)
	vmssCacheCopied := Copy(vmssCacheOriginal)

	vCopied, ok := vmssCacheCopied.(*sync.Map).Load("vmssEntry")
	assert.True(t, ok)
	vmssEntryCopied := vCopied.(*vmssEntry)
	entryNameOriginal := vmssEntryOriginal.Name
	entryNameCopied := vmssEntryCopied.Name
	assert.Equal(t, entryNameOriginal, entryNameCopied)
	vmNameOriginal := vmssEntryOriginal.VirtualMachineScaleSet.Name
	vmNameCopied := vmssEntryCopied.VirtualMachineScaleSet.Name
	assert.Equal(t, vmNameOriginal, vmNameCopied)
}

func TestCopyArrayElements(t *testing.T) {
	type entry struct {
		Zones      []string
		generation int
	}
	original := [2]entry{
		{Zones: []string{"east"}, generation: 1},
		{Zones: []string{"west"}, generation: 2},
	}
	copied := Copy(original).([2]entry)
	assert.Equal(t, original, copied)

	copied[1].Zones[0] = "north"
	assert.Equal(t, "west", original[1].Zones[0])
}

func TestCopyArrayInSyncMap(t *testing.T) {
	count := 3
	original := &sync.Map{}
	original.Store("counts", [2]*int{&count, nil})

	copied := Copy(original).(*sync.Map)
	value, ok := copied.Load("counts")
	assert.True(t, ok)
	counts := value.([2]*int)
	assert.Equal(t, [2]*int{&count, nil}, counts)

	*counts[0] = 5
	assert.Equal(t, 3, count)
}
