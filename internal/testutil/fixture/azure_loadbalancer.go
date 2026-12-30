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

package fixture

import (
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v12"
	"k8s.io/utils/ptr"
)

func (f *AzureFixture) LoadBalancer() *AzureLoadBalancerFixture {
	return &AzureLoadBalancerFixture{
		lb: &armnetwork.LoadBalancer{
			Name:       ptr.To("lb"),
			Properties: &armnetwork.LoadBalancerPropertiesFormat{},
		},
	}
}

type AzureLoadBalancerFixture struct {
	lb *armnetwork.LoadBalancer
}

func (f *AzureLoadBalancerFixture) WithName(name string) *AzureLoadBalancerFixture {
	f.lb.Name = ptr.To(name)
	return f
}

func (f *AzureLoadBalancerFixture) WithFrontends(frontends ...*armnetwork.FrontendIPConfiguration) *AzureLoadBalancerFixture {
	f.lb.Properties.FrontendIPConfigurations = frontends
	return f
}

type AzureFrontendIPConfigurationFixture struct {
	frontend *armnetwork.FrontendIPConfiguration
}

func (f *AzureFixture) FrontendIPConfig(name string) *AzureFrontendIPConfigurationFixture {
	return &AzureFrontendIPConfigurationFixture{
		frontend: &armnetwork.FrontendIPConfiguration{
			Name:       ptr.To(name),
			Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{},
		},
	}
}

func (f *AzureFrontendIPConfigurationFixture) WithPublicIP(pip *armnetwork.PublicIPAddress) *AzureFrontendIPConfigurationFixture {
	f.frontend.Properties.PublicIPAddress = pip
	return f
}

func (f *AzureFrontendIPConfigurationFixture) WithPublicIPID(id string) *AzureFrontendIPConfigurationFixture {
	f.frontend.Properties.PublicIPAddress = &armnetwork.PublicIPAddress{ID: ptr.To(id)}
	return f
}

func (f *AzureFrontendIPConfigurationFixture) WithPublicIPPrefixID(id string) *AzureFrontendIPConfigurationFixture {
	f.frontend.Properties.PublicIPPrefix = &armnetwork.SubResource{ID: ptr.To(id)}
	return f
}

func (f *AzureFrontendIPConfigurationFixture) WithPrivateIP(ip string) *AzureFrontendIPConfigurationFixture {
	f.frontend.Properties.PrivateIPAddress = ptr.To(ip)
	return f
}

func (f *AzureFrontendIPConfigurationFixture) WithPrivateIPAllocationMethod(method armnetwork.IPAllocationMethod) *AzureFrontendIPConfigurationFixture {
	f.frontend.Properties.PrivateIPAllocationMethod = ptr.To(method)
	return f
}

func (f *AzureFrontendIPConfigurationFixture) WithSubnetID(id string) *AzureFrontendIPConfigurationFixture {
	f.frontend.Properties.Subnet = &armnetwork.Subnet{ID: ptr.To(id)}
	return f
}

func (f *AzureFrontendIPConfigurationFixture) Build() *armnetwork.FrontendIPConfiguration {
	return f.frontend
}

func (f *AzureLoadBalancerFixture) Build() *armnetwork.LoadBalancer {
	return f.lb
}

func (f *AzureLoadBalancerFixture) IPv4Addresses() []string {
	return []string{
		"10.0.0.1",
		"10.0.0.2",
	}
}

func (f *AzureLoadBalancerFixture) IPv6Addresses() []string {
	return []string{
		"2001:db8:ac10:fe01::",
		"2001:db8:ac10:fe01::1",
	}
}

func (f *AzureLoadBalancerFixture) Addresses() []string {
	return append(f.IPv4Addresses(), f.IPv6Addresses()...)
}

func (f *AzureLoadBalancerFixture) BackendPoolIPv4Addresses() []string {
	return []string{
		"192.168.10.1",
		"192.168.10.2",
		"192.168.10.3",
	}
}

func (f *AzureLoadBalancerFixture) BackendPoolIPv6Addresses() []string {
	return []string{
		"2001:db8:85a3::8a2e:370:7331",
		"2001:db8:85a3::8a2e:370:7332",
		"2001:db8:85a3::8a2e:370:7333",
	}
}

func (f *AzureLoadBalancerFixture) BackendPoolAddresses() []string {
	return append(f.BackendPoolIPv4Addresses(), f.BackendPoolIPv6Addresses()...)
}

func (f *AzureLoadBalancerFixture) AdditionalIPv4Addresses() []string {
	return []string{
		"172.55.0.1",
		"172.55.0.2",
	}
}

func (f *AzureLoadBalancerFixture) AdditionalIPv6Addresses() []string {
	return []string{
		"1001:db4::1",
		"1001:db4::2",
	}
}

func (f *AzureLoadBalancerFixture) AdditionalAddresses() []string {
	return append(f.AdditionalIPv4Addresses(), f.AdditionalIPv6Addresses()...)
}

type AzureLoadBalancingRuleFixture struct {
	rule *armnetwork.LoadBalancingRule
}

func (f *AzureFixture) LoadBalancingRule(name string) *AzureLoadBalancingRuleFixture {
	return &AzureLoadBalancingRuleFixture{
		rule: &armnetwork.LoadBalancingRule{
			Name:       ptr.To(name),
			Properties: &armnetwork.LoadBalancingRulePropertiesFormat{},
		},
	}
}

func (f *AzureLoadBalancingRuleFixture) WithProtocol(protocol armnetwork.TransportProtocol) *AzureLoadBalancingRuleFixture {
	f.rule.Properties.Protocol = ptr.To(protocol)
	return f
}

func (f *AzureLoadBalancingRuleFixture) WithEnableTCPReset(enabled bool) *AzureLoadBalancingRuleFixture {
	f.rule.Properties.EnableTCPReset = ptr.To(enabled)
	return f
}

func (f *AzureLoadBalancingRuleFixture) WithEnableFloatingIP(enabled bool) *AzureLoadBalancingRuleFixture {
	f.rule.Properties.EnableFloatingIP = ptr.To(enabled)
	return f
}

func (f *AzureLoadBalancingRuleFixture) WithDisableOutboundSnat(disabled bool) *AzureLoadBalancingRuleFixture {
	f.rule.Properties.DisableOutboundSnat = ptr.To(disabled)
	return f
}

func (f *AzureLoadBalancingRuleFixture) WithFrontendPort(port int32) *AzureLoadBalancingRuleFixture {
	f.rule.Properties.FrontendPort = ptr.To(port)
	return f
}

func (f *AzureLoadBalancingRuleFixture) WithBackendPort(port int32) *AzureLoadBalancingRuleFixture {
	f.rule.Properties.BackendPort = ptr.To(port)
	return f
}

func (f *AzureLoadBalancingRuleFixture) WithIdleTimeoutInMinutes(timeout int32) *AzureLoadBalancingRuleFixture {
	f.rule.Properties.IdleTimeoutInMinutes = ptr.To(timeout)
	return f
}

func (f *AzureLoadBalancingRuleFixture) WithLoadDistribution(dist armnetwork.LoadDistribution) *AzureLoadBalancingRuleFixture {
	f.rule.Properties.LoadDistribution = ptr.To(dist)
	return f
}

func (f *AzureLoadBalancingRuleFixture) WithProbeID(id string) *AzureLoadBalancingRuleFixture {
	f.rule.Properties.Probe = &armnetwork.SubResource{ID: ptr.To(id)}
	return f
}

func (f *AzureLoadBalancingRuleFixture) WithFrontendIPConfigID(id string) *AzureLoadBalancingRuleFixture {
	f.rule.Properties.FrontendIPConfiguration = &armnetwork.SubResource{ID: ptr.To(id)}
	return f
}

func (f *AzureLoadBalancingRuleFixture) WithBackendAddressPoolID(id string) *AzureLoadBalancingRuleFixture {
	f.rule.Properties.BackendAddressPool = &armnetwork.SubResource{ID: ptr.To(id)}
	return f
}

func (f *AzureLoadBalancingRuleFixture) Build() *armnetwork.LoadBalancingRule {
	return f.rule
}
