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

package node

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/cloud-provider-azure/pkg/consts"
	"sigs.k8s.io/cloud-provider-azure/tests/e2e/utils"
)

var _ = Describe("Azure standalone VM workers", Label(utils.TestSuiteLabelNode, utils.TestSuiteLabelStandaloneVM), func() {
	optIn, set := os.LookupEnv(utils.ExpectStandaloneVMWorkers)
	if !set || strings.EqualFold(optIn, utils.FalseValue) {
		return
	}

	It("should run on distinct standalone virtual machines", func() {
		Expect(strings.EqualFold(optIn, utils.TrueValue)).To(BeTrue(),
			"%s must be true or false, got %q", utils.ExpectStandaloneVMWorkers, optIn)
		count, err := strconv.Atoi(os.Getenv(utils.WorkerMachineCount))
		Expect(err).NotTo(HaveOccurred(), "%s must be a positive integer", utils.WorkerMachineCount)
		Expect(count).To(BeNumerically(">", 0), "%s must be a positive integer", utils.WorkerMachineCount)
		subscription := os.Getenv(utils.SubscriptionEnv)
		group := os.Getenv(utils.AzureResourceGroupEnv)
		Expect(subscription).NotTo(BeEmpty(), "%s must be set", utils.SubscriptionEnv)
		Expect(group).NotTo(BeEmpty(), "%s must be set", utils.AzureResourceGroupEnv)

		cs, err := utils.CreateKubeClientSet()
		Expect(err).NotTo(HaveOccurred())
		workers, err := utils.GetAgentNodes(cs)
		Expect(err).NotTo(HaveOccurred())
		Expect(workers).To(HaveLen(count), "unexpected number of worker nodes")

		tc, err := utils.CreateAzureTestClient()
		Expect(err).NotTo(HaveOccurred())
		// The test client infers its resource group from a worker, so compare it with the configured one.
		Expect(strings.EqualFold(tc.GetResourceGroup(), group)).To(BeTrue(),
			"workers are in resource group %q, expected %q", tc.GetResourceGroup(), group)
		vms, err := utils.ListVMs(tc)
		Expect(err).NotTo(HaveOccurred())
		vmsByID := make(map[string]int, len(vms))
		for i, vm := range vms {
			Expect(vm).NotTo(BeNil())
			Expect(vm.ID).NotTo(BeNil())
			vmsByID[strings.ToLower(consts.CloudProviderName+"://"+*vm.ID)] = i
		}

		matched := make(map[string]bool, len(workers))
		for _, worker := range workers {
			i, found := vmsByID[strings.ToLower(worker.Spec.ProviderID)]
			Expect(found).To(BeTrue(), "worker %q provider ID %q has no matching top-level VM", worker.Name, worker.Spec.ProviderID)
			vm := vms[i]
			expectedID := strings.ToLower(fmt.Sprintf(consts.MachineIDTemplate, subscription, group, ptr.Deref(vm.Name, "")))
			Expect(strings.ToLower(*vm.ID)).To(Equal(expectedID), "worker %q VM is outside the expected subscription and resource group", worker.Name)
			Expect(matched[expectedID]).To(BeFalse(), "worker %q shares VM %q with another worker", worker.Name, *vm.ID)
			matched[expectedID] = true
			Expect(vm.Properties).NotTo(BeNil(), "worker %q VM has no properties", worker.Name)
			Expect(vm.Properties.VirtualMachineScaleSet).To(BeNil(), "worker %q VM belongs to a scale set", worker.Name)
			Expect(vm.Properties.AvailabilitySet).To(BeNil(), "worker %q VM belongs to an availability set", worker.Name)
		}
	})
})
