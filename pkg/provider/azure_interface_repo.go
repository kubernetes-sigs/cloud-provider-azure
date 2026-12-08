/*
Copyright 2023 The Kubernetes Authors.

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

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v12"
	v1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/cloud-provider-azure/pkg/consts"
	"sigs.k8s.io/cloud-provider-azure/pkg/log"
	"sigs.k8s.io/cloud-provider-azure/pkg/util/errutils"
)

var (
	errNICNotAttachedToVM = errors.New("NIC is not attached to a VM")
	errNICNotFound        = errors.New("NIC not found")
)

func wrapNICNotFound(err error) error {
	if exists, checkErr := errutils.CheckResourceExistsFromAzcoreError(err); !exists && checkErr == nil {
		return fmt.Errorf("%w: %w", errNICNotFound, err)
	}
	return err
}

// updateInterface updates the NIC but will not create it if it doesn't exist.
func (az *Cloud) updateInterface(ctx context.Context, nic *armnetwork.Interface) (*armnetwork.Interface, error) {
	return az.updateInterfaceInResourceGroup(ctx, az.ResourceGroup, nic)
}

func (az *Cloud) updateInterfaceInResourceGroup(ctx context.Context, resourceGroup string, nic *armnetwork.Interface) (*armnetwork.Interface, error) {
	ctx = policy.WithHTTPHeader(ctx, http.Header{
		consts.IfMatchHeader: []string{consts.ETagAny},
	})
	return az.ComputeClientFactory.GetInterfaceClient().CreateOrUpdate(ctx, resourceGroup, ptr.Deref(nic.Name, ""), *nic)
}

// CreateOrUpdateInterface invokes az.ComputeClientFactory.GetInterfaceClient().CreateOrUpdate with exponential backoff retry
func (az *Cloud) CreateOrUpdateInterface(ctx context.Context, service *v1.Service, nic *armnetwork.Interface) error {
	logger := log.FromContextOrBackground(ctx).WithName("CreateOrUpdateInterface")
	_, rerr := az.updateInterface(ctx, nic)
	logger.V(10).Info("InterfacesClient.CreateOrUpdate: end", "nicName", *nic.Name)
	if rerr != nil {
		logger.Error(rerr, "InterfacesClient.CreateOrUpdate failed", "nicName", *nic.Name)
		az.Event(service, v1.EventTypeWarning, "CreateOrUpdateInterface", rerr.Error())
		return rerr
	}

	return nil
}
