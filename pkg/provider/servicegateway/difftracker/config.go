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
	"fmt"
	"time"
)

// Config holds the configuration values needed by DiffTracker
// to perform Azure operations without depending on the entire AzureCloud struct
// This allows DiffTracker to be more modular and testable
type Config struct {
	// Azure subscription ID
	SubscriptionID string

	// Subscription that hosts network resources. Defaults to SubscriptionID.
	NetworkResourceSubscriptionID string

	// Azure resource group name
	ResourceGroup string

	ClusterName                            string
	EnableIPTagMutationForExistingPublicIP bool

	// Azure location/region (e.g. "eastus2"). Distinct from the difftracker
	// Location type, which identifies a node by IP.
	Location string

	// Service Gateway resource name
	ServiceGatewayResourceName string

	// Virtual Network name (required for backend pool configuration)
	VNetName string

	// Resource group that contains the Virtual Network. Optional: when empty, the VNet is
	// assumed to live in ResourceGroup (the common case). Set this for BYO-VNet clusters whose
	// VNet is in a separate resource group (mirrors the cloud config's vnetResourceGroup).
	VNetResourceGroup string

	// LocationsUpdateInterval is the minimum time between the return of an address-location update sent
	// to NRP and the start of the next LocationsUpdater run. Zero disables the spacing.
	LocationsUpdateInterval time.Duration

	// SecurityGroupName identifies the cluster NSG whose NIC association SGW may replace.
	SecurityGroupName          string
	SecurityGroupResourceGroup string
}

func (c *Config) networkResourceSubscriptionID() string {
	if c.NetworkResourceSubscriptionID != "" {
		return c.NetworkResourceSubscriptionID
	}
	return c.SubscriptionID
}

// VNetResourceGroupOrDefault returns the resource group that contains the Virtual Network,
// falling back to ResourceGroup when VNetResourceGroup is unset. This mirrors how the rest of
// the cloud provider resolves the VNet resource group (see azure_loadbalancer.go), and keeps
// callers from building resource IDs with an empty resource group segment.
func (c *Config) VNetResourceGroupOrDefault() string {
	if c.VNetResourceGroup != "" {
		return c.VNetResourceGroup
	}
	return c.ResourceGroup
}

// Validate checks if the configuration has all required fields
func (c *Config) Validate() error {
	if c.SubscriptionID == "" {
		return fmt.Errorf("config validation failed: SubscriptionID is required")
	}
	if c.ResourceGroup == "" {
		return fmt.Errorf("config validation failed: ResourceGroup is required")
	}
	if c.Location == "" {
		return fmt.Errorf("config validation failed: Location is required")
	}
	if c.ServiceGatewayResourceName == "" {
		return fmt.Errorf("config validation failed: ServiceGatewayResourceName is required")
	}
	if c.VNetName == "" {
		return fmt.Errorf("config validation failed: VNetName is required")
	}
	if c.LocationsUpdateInterval < 0 {
		return fmt.Errorf("config validation failed: LocationsUpdateInterval must not be negative (got %s)", c.LocationsUpdateInterval)
	}
	return nil
}

// ServiceGatewayResourceID returns the ARM resource ID of the configured Service Gateway.
func (c *Config) ServiceGatewayResourceID() string {
	return fmt.Sprintf(
		"/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Network/serviceGateways/%s",
		c.networkResourceSubscriptionID(),
		c.ResourceGroup,
		c.ServiceGatewayResourceName,
	)
}
