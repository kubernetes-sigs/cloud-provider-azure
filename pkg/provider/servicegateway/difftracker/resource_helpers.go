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
	"cmp"
	"fmt"
	"maps"
	"net"
	"regexp"
	"slices"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v12"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"sigs.k8s.io/cloud-provider-azure/pkg/consts"
	"sigs.k8s.io/cloud-provider-azure/pkg/log"
	"sigs.k8s.io/cloud-provider-azure/pkg/util/iputil"
	utilsets "sigs.k8s.io/cloud-provider-azure/pkg/util/sets"
)

const (
	publicIPNameSuffix    = "-pip"
	publicIPNameSuffixV6  = "-pip-v6"
	publicIPNameMaxLength = 80

	// maxEgressIdentityLength is the longest egress identity that still leaves room for the longest
	// Public IP suffix within Azure's resource-name limit. Kubernetes caps a label value at 63, so
	// this bound is not reachable through the pod label in practice.
	maxEgressIdentityLength = publicIPNameMaxLength - len(consts.ServiceGatewayOutboundNameSuffix) - len(publicIPNameSuffixV6)
)

// egressIdentityRegex validates raw labels while reserving room for the service and Public IP suffixes.
var egressIdentityRegex = regexp.MustCompile(fmt.Sprintf(
	`^[a-z0-9]([a-z0-9._-]{0,%d}[a-z0-9_])?$`,
	maxEgressIdentityLength-2,
))

// ServiceName returns the canonical inbound ServiceGateway name (<UID>-lb).
func ServiceName(service *v1.Service) string {
	if service == nil {
		return ""
	}
	return inboundServiceName(string(service.UID))
}

func inboundServiceName(uid string) string {
	if uid == "" {
		return ""
	}
	return strings.ToLower(uid) + consts.ServiceGatewayInboundNameSuffix
}

func outboundServiceName(identity string) string {
	if identity == "" {
		return ""
	}
	return strings.ToLower(identity) + consts.ServiceGatewayOutboundNameSuffix
}

// serviceIdentity reverses a canonical SGW name at Kubernetes and BYO lookup boundaries.
func serviceIdentity(name string) (identity string, kind ServiceType, ok bool) {
	name = strings.ToLower(name)
	switch {
	case strings.HasSuffix(name, consts.ServiceGatewayInboundNameSuffix):
		identity = strings.TrimSuffix(name, consts.ServiceGatewayInboundNameSuffix)
		return identity, Inbound, identity != ""
	case strings.HasSuffix(name, consts.ServiceGatewayOutboundNameSuffix):
		identity = strings.TrimSuffix(name, consts.ServiceGatewayOutboundNameSuffix)
		return identity, Outbound, identity != ""
	default:
		return "", "", false
	}
}

// PublicIPName returns the Public IP resource name associated with a ServiceGateway identity.
func PublicIPName(identity string) string {
	return identity + publicIPNameSuffix
}

// outboundWantsIPv6 reports whether an outbound config asks for an IPv6 public path.
func outboundWantsIPv6(config *OutboundConfig) bool {
	if config == nil {
		return false
	}
	for _, family := range config.IPFamilies {
		if strings.EqualFold(family, string(armnetwork.IPVersionIPv6)) {
			return true
		}
	}
	return false
}

// PublicIPNameV6 returns the IPv6 Public IP name for a canonical outbound ServiceGateway identity.
func PublicIPNameV6(identity string) string {
	return identity + publicIPNameSuffixV6
}

// derefString returns the pointed-to string, or empty when nil.
func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// OutboundPublicIPNames returns every Public IP name an outbound identity can own. Teardown must
// attempt both: the config that chose the families is not available at delete time, and deleting an
// address that was never created is a 404, which deletePublicIP already treats as success.
func OutboundPublicIPNames(identity string) []string {
	return []string{PublicIPName(identity), PublicIPNameV6(identity)}
}

// identityFromPublicIPName extracts the canonical SGW identity from a managed Public IP name.
// Matching the naming convention alone does not establish CCM ownership.
func identityFromPublicIPName(pipName string) (identity string, ok bool) {
	pipName = strings.ToLower(pipName)
	ipv6 := false
	switch {
	case strings.HasSuffix(pipName, publicIPNameSuffixV6):
		identity, ipv6 = strings.TrimSuffix(pipName, publicIPNameSuffixV6), true
	case strings.HasSuffix(pipName, publicIPNameSuffix):
		identity = strings.TrimSuffix(pipName, publicIPNameSuffix)
	default:
		return "", false
	}
	_, kind, valid := serviceIdentity(identity)
	if !valid || (ipv6 && kind != Outbound) {
		return "", false
	}
	return identity, true
}

// DefaultOutboundNATGatewayName is the RP-owned default outbound NAT Gateway. AKS provisions it
// (with IsDefault=true) before the CCM starts, and it carries the cluster's default egress Public
// IP. It is not managed by this controller and must never be created, updated or deleted by it.
const DefaultOutboundNATGatewayName = "default-natgw"

// IsReservedEgressIdentity checks an actual SGW/NAT name against the well-known RP-owned default.
func IsReservedEgressIdentity(name string) bool {
	return strings.EqualFold(name, DefaultOutboundNATGatewayName)
}

// IsValidEgressIdentity validates the raw pod label before canonical naming.
// Generated SGW, NAT Gateway and Public IP names must fit Azure's limits and avoid reserved names.
func IsValidEgressIdentity(name string) bool {
	if IsReservedEgressIdentity(name) || IsReservedEgressIdentity(outboundServiceName(name)) {
		return false
	}
	return egressIdentityRegex.MatchString(name)
}

func inboundFrontendID(serviceName string, config Config) string {
	return fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Network/loadBalancers/%s/frontendIPConfigurations/frontend",
		config.networkResourceSubscriptionID(), config.ResourceGroup, serviceName)
}

func managedPublicIPID(name string, config Config) string {
	return publicIPAddressID(config.networkResourceSubscriptionID(), config.ResourceGroup, name)
}

// The managed marker is required independently. Tags must not contradict a known owner.
func matchesInboundOwner(tags map[string]*string, service, cluster string) bool {
	for key, value := range tags {
		switch strings.ToLower(key) {
		case consts.ClusterNameKey, consts.LegacyClusterNameKey:
			if cluster == "" || !strings.EqualFold(derefString(value), cluster) {
				return false
			}
		case consts.ServiceTagKey, consts.LegacyServiceTagKey:
			if service != "" && !strings.EqualFold(derefString(value), service) {
				return false
			}
		}
	}
	return true
}

// buildInboundServiceResources constructs the PIP, LoadBalancer, and ServicesDTO for an inbound service
func buildInboundServiceResources(serviceName string, config *InboundConfig, dtConfig Config) (
	pip armnetwork.PublicIPAddress,
	lb armnetwork.LoadBalancer,
	servicesDTO ServicesDataDTO,
	err error,
) {
	pipName := PublicIPName(serviceName)

	// Resolve the Public IP version from the Service's IP families. Dual-stack is not
	// supported for PodIP backend pools, so reject it here; the create path classifies this
	// build error as terminal (the Service is parked until its spec changes) rather than
	// silently provisioning a single-family LB. Default to IPv4 when unspecified.
	pipVersion := armnetwork.IPVersionIPv4
	if config != nil {
		if len(config.NamedTargetPorts) > 0 {
			return pip, lb, servicesDTO, fmt.Errorf("buildInboundServiceResources: named targetPort(s) %v are not supported for PodIP backend pools (service %s); use a numeric targetPort", config.NamedTargetPorts, serviceName)
		}
		if len(config.IPFamilies) > 1 {
			return pip, lb, servicesDTO, fmt.Errorf("buildInboundServiceResources: dual-stack services are not supported for PodIP backend pools (service %s, ipFamilies=%v)", serviceName, config.IPFamilies)
		}
		if len(config.IPFamilies) == 1 {
			switch {
			case strings.EqualFold(config.IPFamilies[0], string(armnetwork.IPVersionIPv6)):
				pipVersion = armnetwork.IPVersionIPv6
			case strings.EqualFold(config.IPFamilies[0], string(armnetwork.IPVersionIPv4)):
				pipVersion = armnetwork.IPVersionIPv4
			default:
				return pip, lb, servicesDTO, fmt.Errorf("buildInboundServiceResources: unknown IP family %q for service %s", config.IPFamilies[0], serviceName)
			}
		}
	}

	// Build Public IP
	pip = armnetwork.PublicIPAddress{
		Name: to.Ptr(pipName),
		ID:   to.Ptr(managedPublicIPID(pipName, dtConfig)),
		SKU: &armnetwork.PublicIPAddressSKU{
			Name: to.Ptr(armnetwork.PublicIPAddressSKUNameStandardV2),
		},
		Location: to.Ptr(dtConfig.Location),
		Tags:     managedResourceTags(),
		Properties: &armnetwork.PublicIPAddressPropertiesFormat{
			PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
			PublicIPAddressVersion:   to.Ptr(pipVersion),
		},
	}
	if config != nil {
		for key, value := range config.PIPTags {
			if slices.Contains(reservedPIPTagKeys, strings.ToLower(key)) {
				return pip, lb, servicesDTO, fmt.Errorf("cannot set controller-owned Public IP tag %q", key)
			}
			pip.Tags[key] = to.Ptr(value)
		}
		if config.PIPPrefixID != "" {
			pip.Properties.PublicIPPrefix = &armnetwork.SubResource{ID: to.Ptr(config.PIPPrefixID)}
		}
		pip.Properties.IPTags = ipTagsFromMap(config.IPTags)
		if config.DNSLabel != nil && *config.DNSLabel != "" {
			pip.Properties.DNSSettings = &armnetwork.PublicIPAddressDNSSettings{DomainNameLabel: config.DNSLabel}
		}
	}

	// Build LoadBalancer with backend pool and rules
	backendPoolName := serviceName
	frontendIPConfigID := inboundFrontendID(serviceName, dtConfig)
	backendPoolID := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Network/loadBalancers/%s/backendAddressPools/%s",
		dtConfig.networkResourceSubscriptionID(), dtConfig.ResourceGroup, serviceName, backendPoolName)

	// Build backend pool
	backendPools := []*armnetwork.BackendAddressPool{
		{
			Name:       to.Ptr(backendPoolName),
			Properties: &armnetwork.BackendAddressPoolPropertiesFormat{
				// Backend pool will be populated by ServiceGateway with pod IPs
			},
		},
	}

	// Build LB rules from config. No health probes are created: PodIP backend pools
	// don't support them, so the LB's Probes field is left nil.
	var lbRules []*armnetwork.LoadBalancingRule

	if config != nil && len(config.FrontendPorts) > 0 {
		idleTimeout := int32(inboundIdleTimeoutMinMinutes)
		if config.IdleTimeoutMinutes != nil {
			idleTimeout = *config.IdleTimeoutMinutes
			if idleTimeout < inboundIdleTimeoutMinMinutes || idleTimeout > inboundIdleTimeoutMaxMinutes {
				return pip, lb, servicesDTO, fmt.Errorf("buildInboundServiceResources: idle timeout %d out of range (%d-%d) for service %s",
					idleTimeout, inboundIdleTimeoutMinMinutes, inboundIdleTimeoutMaxMinutes, serviceName)
			}
		}
		// Azure rejects two load-balancing rules that share the same protocol and backend
		// port on the same backend pool when floating IP is disabled (always the case for
		// PodIP backends): RulesUseSameBackendPortProtocolAndPool. Detect that collision here
		// and fail the build terminally (as with named/dual-stack above) so the engine parks
		// the service instead of retrying an Azure PUT that can never succeed.
		seenBackend := make(map[string]int, len(config.FrontendPorts))
		for i, frontendPort := range config.FrontendPorts {
			backendPort := frontendPort.Port
			if i < len(config.BackendPorts) {
				backendPort = config.BackendPorts[i].Port
			}

			if err := validateInboundRulePorts(frontendPort.Port, backendPort); err != nil {
				return pip, lb, servicesDTO, fmt.Errorf("buildInboundServiceResources: %w for service %s", err, serviceName)
			}

			var protocol armnetwork.TransportProtocol
			switch {
			case strings.EqualFold(frontendPort.Protocol, "TCP"):
				protocol = armnetwork.TransportProtocolTCP
			case strings.EqualFold(frontendPort.Protocol, "UDP"):
				protocol = armnetwork.TransportProtocolUDP
			default:
				return pip, lb, servicesDTO, fmt.Errorf("buildInboundServiceResources: unsupported protocol %q for service %s", frontendPort.Protocol, serviceName)
			}

			backendKey := fmt.Sprintf("%s/%d", protocol, backendPort)
			if prev, ok := seenBackend[backendKey]; ok {
				return pip, lb, servicesDTO, fmt.Errorf("buildInboundServiceResources: service %s frontend ports %d and %d both map to backend port %d over %s; Azure rejects load-balancing rules that share a backend port and protocol on the same pool with floating IP disabled (RulesUseSameBackendPortProtocolAndPool), so distinct service ports must use distinct targetPorts", serviceName, config.FrontendPorts[prev].Port, frontendPort.Port, backendPort, protocol)
			}
			seenBackend[backendKey] = i

			ruleName := fmt.Sprintf("rule-%s-%d", strings.ToLower(frontendPort.Protocol), frontendPort.Port)

			ruleProps := &armnetwork.LoadBalancingRulePropertiesFormat{
				Protocol:             to.Ptr(protocol),
				FrontendPort:         to.Ptr(frontendPort.Port),
				BackendPort:          to.Ptr(backendPort),
				EnableFloatingIP:     to.Ptr(false), // Disabled for PodIP backend
				IdleTimeoutInMinutes: to.Ptr(idleTimeout),
				FrontendIPConfiguration: &armnetwork.SubResource{
					ID: to.Ptr(frontendIPConfigID),
				},
				BackendAddressPool: &armnetwork.SubResource{
					ID: to.Ptr(backendPoolID),
				},
				// No probe for PodIP backend pools
			}
			if protocol == armnetwork.TransportProtocolTCP {
				ruleProps.EnableTCPReset = to.Ptr(true)
			}

			lbRules = append(lbRules, &armnetwork.LoadBalancingRule{
				Name:       to.Ptr(ruleName),
				Properties: ruleProps,
			})

			log.Background().WithName("difftracker").V(5).Info("Created LB rule",
				"rule", ruleName, "frontendPort", frontendPort.Port, "backendPort", backendPort, "protocol", frontendPort.Protocol, "service", serviceName)
		}
	} else {
		log.Background().WithName("difftracker").V(5).Info("No port configuration provided, creating LB without rules", "service", serviceName)
	}

	lb = armnetwork.LoadBalancer{
		Name:     to.Ptr(serviceName),
		ID:       to.Ptr(fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Network/loadBalancers/%s", dtConfig.networkResourceSubscriptionID(), dtConfig.ResourceGroup, serviceName)),
		Location: to.Ptr(dtConfig.Location),
		SKU: &armnetwork.LoadBalancerSKU{
			Name: to.Ptr(armnetwork.LoadBalancerSKUName(consts.LoadBalancerARMSKUService)),
		},
		Properties: &armnetwork.LoadBalancerPropertiesFormat{
			Scope: to.Ptr(armnetwork.LoadBalancerScopePublic),
			FrontendIPConfigurations: []*armnetwork.FrontendIPConfiguration{
				{
					Name: to.Ptr("frontend"),
					Properties: &armnetwork.FrontendIPConfigurationPropertiesFormat{
						PublicIPAddress: &armnetwork.PublicIPAddress{ID: pip.ID},
					},
				},
			},
			BackendAddressPools: backendPools,
			LoadBalancingRules:  lbRules,
		},
	}

	// Build ServicesDTO for ServiceGateway registration
	servicesDTO = MapLoadBalancerAndNATGatewayUpdatesToServicesDataDTO(
		SyncServicesReturnType{
			Additions: newIgnoreCaseSetFromSlice([]string{serviceName}),
			Removals:  nil,
		},
		SyncServicesReturnType{
			Additions: nil,
			Removals:  nil,
		},
		dtConfig.networkResourceSubscriptionID(),
		dtConfig.ResourceGroup,
	)

	return pip, lb, servicesDTO, nil
}

// buildOutboundServiceResources constructs the PIP, NAT Gateway, and ServicesDTO for an outbound service
func buildOutboundServiceResources(serviceName string, config *OutboundConfig, dtConfig Config) (
	pips []armnetwork.PublicIPAddress,
	natGateway armnetwork.NatGateway,
	servicesDTO ServicesDataDTO,
) {
	pipID := func(name string) string {
		return fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Network/publicIPAddresses/%s",
			dtConfig.networkResourceSubscriptionID(), dtConfig.ResourceGroup, name)
	}
	buildPIP := func(name string, version armnetwork.IPVersion) armnetwork.PublicIPAddress {
		return armnetwork.PublicIPAddress{
			Name: to.Ptr(name),
			ID:   to.Ptr(pipID(name)),
			SKU: &armnetwork.PublicIPAddressSKU{
				Name: to.Ptr(armnetwork.PublicIPAddressSKUNameStandardV2),
			},
			Location: to.Ptr(dtConfig.Location),
			Tags:     managedResourceTags(),
			Properties: &armnetwork.PublicIPAddressPropertiesFormat{
				PublicIPAllocationMethod: to.Ptr(armnetwork.IPAllocationMethodStatic),
				PublicIPAddressVersion:   to.Ptr(version),
			},
		}
	}

	// IPv4 is always provisioned; its name and shape are unchanged so existing NAT Gateways are
	// untouched. IPv6 is added only when the config asks for it.
	v4Name := PublicIPName(serviceName)
	pips = []armnetwork.PublicIPAddress{buildPIP(v4Name, armnetwork.IPVersionIPv4)}
	v4Refs := []*armnetwork.SubResource{{ID: to.Ptr(pipID(v4Name))}}

	var v6Refs []*armnetwork.SubResource
	if outboundWantsIPv6(config) {
		v6Name := PublicIPNameV6(serviceName)
		pips = append(pips, buildPIP(v6Name, armnetwork.IPVersionIPv6))
		v6Refs = []*armnetwork.SubResource{{ID: to.Ptr(pipID(v6Name))}}
	}

	// Build NAT Gateway
	natGateway = armnetwork.NatGateway{
		Name: to.Ptr(serviceName),
		ID: to.Ptr(fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Network/natGateways/%s",
			dtConfig.networkResourceSubscriptionID(), dtConfig.ResourceGroup, serviceName)),
		SKU: &armnetwork.NatGatewaySKU{
			Name: to.Ptr(armnetwork.NatGatewaySKUNameStandardV2),
		},
		Location: to.Ptr(dtConfig.Location),
		Tags:     managedResourceTags(),
		Properties: &armnetwork.NatGatewayPropertiesFormat{
			ServiceGateway: &armnetwork.SubResource{
				ID: to.Ptr(dtConfig.ServiceGatewayResourceID()),
			},
			PublicIPAddresses:   v4Refs,
			PublicIPAddressesV6: v6Refs,
		},
	}

	// Build ServicesDTO for ServiceGateway registration
	servicesDTO = MapLoadBalancerAndNATGatewayUpdatesToServicesDataDTO(
		SyncServicesReturnType{
			Additions: nil,
			Removals:  nil,
		},
		SyncServicesReturnType{
			Additions: newIgnoreCaseSetFromSlice([]string{serviceName}),
			Removals:  nil,
		},
		dtConfig.networkResourceSubscriptionID(),
		dtConfig.ResourceGroup,
	)

	return pips, natGateway, servicesDTO
}

func managedResourceTags() map[string]*string {
	return map[string]*string{consts.ServiceGatewayManagedTagKey: to.Ptr(consts.ServiceGatewayManagedTagValue)}
}

// ownsNATGateway checks the CCM-managed marker, not exclusive use.
// Callers must also check other Service Gateway users.
func ownsNATGateway(natGateway *armnetwork.NatGateway) bool {
	if natGateway == nil {
		return false
	}
	return derefString(natGateway.Tags[consts.ServiceGatewayManagedTagKey]) == consts.ServiceGatewayManagedTagValue
}

func ownsPublicIP(pip *armnetwork.PublicIPAddress) bool {
	if pip == nil {
		return false
	}
	return derefString(pip.Tags[consts.ServiceGatewayManagedTagKey]) == consts.ServiceGatewayManagedTagValue
}

// newIgnoreCaseSetFromSlice creates an IgnoreCaseSet from a slice of strings
func newIgnoreCaseSetFromSlice(items []string) *utilsets.IgnoreCaseSet {
	set := utilsets.NewString()
	for _, item := range items {
		set.Insert(item)
	}
	return set
}

// ExtractInboundConfigFromService creates InboundConfig from a Kubernetes Service
// This is shared between initialization and the provider layer
//
// A nil return means "nothing to provision" and the callers skip the Service without tracking it.
// For a type=LoadBalancer Service the empty-ports case is defensive rather than reachable:
// Kubernetes requires spec.ports on any Service that is not headless or ExternalName, and rejects
// a headless LoadBalancer, so a LoadBalancer Service can neither be created nor updated into
// having zero ports. Ports can therefore only be removed down to a smaller non-empty set, which
// is an ordinary update: the LoadBalancer is rebuilt from the new config and PUT whole, so a
// removed port's rule disappears by omission while the Public IP and ServiceGateway registration
// are left alone.
func ExtractInboundConfigFromService(service *v1.Service) *InboundConfig {
	if service == nil || len(service.Spec.Ports) == 0 {
		return nil
	}

	config := &InboundConfig{
		FrontendPorts: make([]PortMapping, 0, len(service.Spec.Ports)),
		BackendPorts:  make([]PortMapping, 0, len(service.Spec.Ports)),
	}

	// Extract port mappings from service
	for _, port := range service.Spec.Ports {
		protocol := string(port.Protocol)
		if protocol == "" {
			protocol = "TCP"
		}

		// Frontend port (service port)
		config.FrontendPorts = append(config.FrontendPorts, PortMapping{
			Port:     port.Port,
			Protocol: protocol,
		})

		// Backend port (target port)
		// For SLB with PodIP backend, we use TargetPort
		// If TargetPort is not specified, default to Port
		backendPort := port.Port
		switch port.TargetPort.Type {
		case intstr.Int:
			if port.TargetPort.IntVal > 0 {
				backendPort = port.TargetPort.IntVal
			}
		case intstr.String:
			// A named targetPort cannot be resolved to a concrete PodIP backend port here.
			// Record it so buildInboundServiceResources rejects the service with a terminal
			// error instead of silently sending traffic to the wrong backend port. The
			// backendPort value below is a placeholder; it is never programmed because the
			// build fails first.
			log.Background().WithName("difftracker").V(4).Info("Named targetPort is not supported, service will be rejected until it uses a numeric targetPort",
				"targetPort", port.TargetPort.StrVal, "namespace", service.Namespace, "service", service.Name)
			config.NamedTargetPorts = append(config.NamedTargetPorts, port.TargetPort.StrVal)
			backendPort = port.Port
		}

		config.BackendPorts = append(config.BackendPorts, PortMapping{
			Port:     backendPort,
			Protocol: protocol,
		})
	}

	// Capture the Service's IP families so the LB Public IP is created with the correct
	// version (single-stack) and dual-stack can be rejected at build time. Stored as the
	// raw v1.IPFamily strings ("IPv4"/"IPv6").
	if len(service.Spec.IPFamilies) > 0 {
		config.IPFamilies = make([]string, 0, len(service.Spec.IPFamilies))
		for _, fam := range service.Spec.IPFamilies {
			config.IPFamilies = append(config.IPFamilies, string(fam))
		}
	}

	// buildInboundServiceResources programs IdleTimeoutInMinutes from this field and falls back to
	// the Azure default when it is nil, so leaving it unset makes the annotation inert: the user
	// asks for a different timeout and silently keeps the default. Bounds match the standard
	// LoadBalancer path so the same annotation behaves identically with ServiceGateway enabled.
	// A malformed or out-of-range value is left nil here and rejected by ValidateInboundConfig,
	// which carries the Event reason.
	if idleTimeout, err := consts.Getint32ValueFromK8sSvcAnnotation(service.Annotations, consts.ServiceAnnotationLoadBalancerIdleTimeout, func(val *int32) error {
		if *val < inboundIdleTimeoutMinMinutes || *val > inboundIdleTimeoutMaxMinutes {
			return fmt.Errorf("idle timeout must be a whole number of minutes between %d and %d, got %d",
				inboundIdleTimeoutMinMinutes, inboundIdleTimeoutMaxMinutes, *val)
		}
		return nil
	}); err != nil {
		config.InvalidIdleTimeout = to.Ptr(service.Annotations[consts.ServiceAnnotationLoadBalancerIdleTimeout])
	} else if idleTimeout != nil {
		config.IdleTimeoutMinutes = idleTimeout
	}

	if value, present := service.Annotations[consts.ServiceAnnotationAllowedIPRanges]; present {
		var err error
		config.AllowedIPRanges, err = parseNSGSourceRanges(value)
		if err != nil {
			config.InvalidAllowedRanges = err.Error()
		}
	}

	if label, found := service.Annotations[consts.ServiceAnnotationDNSLabelName]; found {
		config.DNSLabel = to.Ptr(strings.TrimSpace(label))
	}
	config.PIPPrefixID = publicIPPrefixID(service)
	config.PIPName = selectedPublicIPName(service)
	config.LoadBalancerIP = selectedLoadBalancerIP(service)
	config.PIPResourceGroup = strings.TrimSpace(service.Annotations[consts.ServiceAnnotationLoadBalancerResourceGroup])
	return config
}

// InboundConfigValidationError reports an inbound Service spec the PodIP backend pool cannot
// support. Reason is the Kubernetes Event reason the caller surfaces on the Service.
type InboundConfigValidationError struct {
	Reason  string
	Message string
}

func (e *InboundConfigValidationError) Error() string { return e.Message }

// WarningEventError describes an error that the provider should surface as a Kubernetes warning Event.
type WarningEventError interface {
	error
	WarningEvent() (reason, message string)
}

// WarningEvent returns the Kubernetes Event metadata for this validation error.
func (e *InboundConfigValidationError) WarningEvent() (reason, message string) {
	return e.Reason, e.Message
}

var reservedPIPTagKeys = []string{
	consts.ServiceGatewayManagedTagKey,
	consts.ClusterNameKey, consts.LegacyClusterNameKey,
	consts.ServiceTagKey, consts.LegacyServiceTagKey,
	consts.ServiceUsingDNSKey, consts.LegacyServiceUsingDNSKey,
}

func parsePublicIPTags(annotations map[string]string, annotation string) (map[string]string, error) {
	value, found := annotations[annotation]
	if !found {
		return nil, nil
	}
	tags := make(map[string]string)
	value = strings.TrimSpace(value)
	if value == "" {
		return tags, nil
	}
	value = strings.TrimSuffix(value, consts.TagsDelimiter)
	seen := make(map[string]bool)
	for pair := range strings.SplitSeq(value, consts.TagsDelimiter) {
		key, val, ok := strings.Cut(pair, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" || strings.Contains(val, "=") {
			return nil, fmt.Errorf("%s requires comma-separated key=value pairs", annotation)
		}
		lower := strings.ToLower(key)
		if seen[lower] {
			return nil, fmt.Errorf("%s repeats key %q", annotation, key)
		}
		if annotation == consts.ServiceAnnotationAzurePIPTags && slices.Contains(reservedPIPTagKeys, lower) {
			return nil, fmt.Errorf("%s cannot set controller-owned key %q", annotation, key)
		}
		seen[lower] = true
		tags[key] = strings.TrimSpace(val)
	}
	return tags, nil
}

// A single-stack IPv6 Service can use the plain name or prefix as a fallback.
func publicIPAnnotationKey(service *v1.Service, keys map[bool]string) string {
	return keys[isIPv6Service(service) && strings.TrimSpace(service.Annotations[keys[true]]) != ""]
}

func publicIPPrefixID(service *v1.Service) string {
	return strings.TrimSpace(service.Annotations[publicIPAnnotationKey(service, consts.ServiceAnnotationPIPPrefixIDDualStack)])
}

func isIPv6Service(service *v1.Service) bool {
	return len(service.Spec.IPFamilies) > 0 && service.Spec.IPFamilies[0] == v1.IPv6Protocol
}

// selectedPublicIPName returns the Public IP name annotation for the Service's family, picked like the prefix.
func selectedPublicIPName(service *v1.Service) string {
	return strings.TrimSpace(service.Annotations[publicIPAnnotationKey(service, consts.ServiceAnnotationPIPNameDualStack)])
}

// selectedLoadBalancerIP returns the address annotation of the Service's family, else spec.loadBalancerIP,
// in the canonical form Azure reports addresses in. An unparsable value is kept for validation to reject.
func selectedLoadBalancerIP(service *v1.Service) string {
	ip := strings.TrimSpace(service.Annotations[consts.ServiceAnnotationLoadBalancerIPDualStack[isIPv6Service(service)]])
	if ip == "" {
		ip = strings.TrimSpace(service.Spec.LoadBalancerIP)
	}
	if parsed := net.ParseIP(ip); parsed != nil {
		return parsed.String()
	}
	return ip
}

func ipTagsFromMap(tags map[string]string) []*armnetwork.IPTag {
	if tags == nil {
		return nil
	}
	ipTags := make([]*armnetwork.IPTag, 0, len(tags))
	for tagType, tag := range tags {
		ipTags = append(ipTags, &armnetwork.IPTag{IPTagType: to.Ptr(tagType), Tag: to.Ptr(tag)})
	}
	slices.SortFunc(ipTags, func(a, b *armnetwork.IPTag) int { return strings.Compare(*a.IPTagType, *b.IPTagType) })
	return ipTags
}

// sourceRestriction returns the setting that stops some sources from reaching the Service, judged the
// way the Azure provider applies it: ranges are parsed strictly, a present but empty annotation is an
// invalid range, and only a /0 of the Service's own family allows every source.
func sourceRestriction(service *v1.Service) (string, bool) {
	if strings.TrimSpace(service.Annotations[consts.ServiceAnnotationAllowedServiceTags]) != "" {
		return consts.ServiceAnnotationAllowedServiceTags, true
	}
	if strings.EqualFold(service.Annotations[consts.ServiceAnnotationDenyAllExceptLoadBalancerSourceRanges], "true") {
		return consts.ServiceAnnotationDenyAllExceptLoadBalancerSourceRanges, true
	}
	ipv6 := len(service.Spec.IPFamilies) > 0 && service.Spec.IPFamilies[0] == v1.IPv6Protocol
	if len(service.Spec.LoadBalancerSourceRanges) > 0 && !allowsAllSources(service.Spec.LoadBalancerSourceRanges, ipv6) {
		return "spec.loadBalancerSourceRanges", true
	}
	if value, ok := service.Annotations[v1.AnnotationLoadBalancerSourceRangesKey]; ok && !allowsAllSources(strings.Split(value, ","), ipv6) {
		return v1.AnnotationLoadBalancerSourceRangesKey, true
	}
	for _, port := range service.Spec.Ports {
		if disabled, _ := consts.IsLBRuleOnK8sServicePortDisabled(service.Annotations, port.Port); disabled {
			return consts.BuildAnnotationKeyForPort(port.Port, consts.PortAnnotationNoLBRule), true
		}
	}
	return "", false
}

// allowsAllSources reports whether every range is valid and one of them is the /0 of the family.
func allowsAllSources(ranges []string, ipv6 bool) bool {
	allowsAll := false
	for _, r := range ranges {
		prefix, err := iputil.ParsePrefix(strings.TrimSpace(r))
		if err != nil {
			return false
		}
		if prefix.Bits() == 0 && prefix.Addr().Is6() == ipv6 {
			allowsAll = true
		}
	}
	return allowsAll
}

var publicIPNameRE = regexp.MustCompile(fmt.Sprintf(`^[a-zA-Z0-9]([a-zA-Z0-9._-]{0,%d}[a-zA-Z0-9_])?$`, publicIPNameMaxLength-2))

func validateInboundAnnotations(service *v1.Service, config *InboundConfig) error {
	address := consts.ServiceAnnotationLoadBalancerIPDualStack[isIPv6Service(service)]
	if raw := strings.TrimSpace(service.Spec.LoadBalancerIP); raw != "" && strings.TrimSpace(service.Annotations[address]) != "" {
		if ip := net.ParseIP(raw); ip == nil || ip.String() != config.LoadBalancerIP {
			return &InboundConfigValidationError{
				Reason: "ConflictingPublicIPSettings", Message: fmt.Sprintf("spec.loadBalancerIP and %q must select the same address", address),
			}
		}
	}

	name := publicIPAnnotationKey(service, consts.ServiceAnnotationPIPNameDualStack)
	prefix := publicIPAnnotationKey(service, consts.ServiceAnnotationPIPPrefixIDDualStack)
	var unsupported []string
	for key, value := range service.Annotations {
		switch key {
		case address, name, prefix, consts.ServiceAnnotationAllowedIPRanges,
			consts.ServiceAnnotationLoadBalancerIdleTimeout, consts.ServiceAnnotationAzurePIPTags,
			consts.ServiceAnnotationIPTagsForPublicIP, consts.ServiceAnnotationDNSLabelName:
			continue
		case consts.ServiceAnnotationLoadBalancerResourceGroup:
			if config.selectsPublicIP() {
				continue
			}
		case consts.ServiceAnnotationLoadBalancerInternal, consts.ServiceAnnotationPLSCreation,
			consts.ServiceAnnotationDenyAllExceptLoadBalancerSourceRanges:
			if strings.EqualFold(value, "false") {
				continue
			}
		default:
			if strings.HasPrefix(key, consts.PortAnnotationPrefix) {
				if strings.EqualFold(value, "false") && slices.ContainsFunc(service.Spec.Ports, func(port v1.ServicePort) bool {
					return key == consts.BuildAnnotationKeyForPort(port.Port, consts.PortAnnotationNoLBRule)
				}) {
					continue
				}
			} else if !strings.HasPrefix(key, consts.ServiceAnnotationAzurePrefix) {
				continue
			}
		}
		unsupported = append(unsupported, key)
	}
	if len(unsupported) != 0 {
		slices.Sort(unsupported)
		return &InboundConfigValidationError{
			Reason:  "UnsupportedAnnotations",
			Message: fmt.Sprintf("these annotations have no effect for this Service with ServiceGateway enabled; remove them: %s", strings.Join(unsupported, ", ")),
		}
	}
	return nil
}

var portHealthProbeRE = regexp.MustCompile(`^service\.beta\.kubernetes\.io/port_[0-9]+_health-probe_`)

func healthProbeAnnotations(annotations map[string]string) []string {
	var probes []string
	for key := range annotations {
		switch key {
		case consts.ServiceAnnotationLoadBalancerHealthProbeProtocol, consts.ServiceAnnotationLoadBalancerHealthProbeInterval,
			consts.ServiceAnnotationLoadBalancerHealthProbeNumOfProbe, consts.ServiceAnnotationLoadBalancerHealthProbeRequestPath:
		default:
			if !portHealthProbeRE.MatchString(key) {
				continue
			}
		}
		probes = append(probes, key)
	}
	slices.Sort(probes)
	return probes
}

// Supported bounds for the idle-timeout annotation. Azure Load Balancer accepts 4-30 minutes, and
// buildInboundServiceResources enforces the same range when it builds the rule; admission uses these
// constants so a value cannot pass here and then park the Service when the build rejects it.
const (
	inboundIdleTimeoutMinMinutes = 4
	inboundIdleTimeoutMaxMinutes = 30
)

// AdmitInboundService is the single decision point for whether this controller may provision a
// LoadBalancer Service, and with what desired config. It returns the extracted config on success,
// (nil, nil) when there is nothing to provision, and an *InboundConfigValidationError when the
// Service must be rejected.
//
// Both the runtime path (ReconcileInboundService) and the startup path (reconcileServices) must
// call this. A Service admitted by only one of them is provisioned inconsistently across a CCM
// restart: an internal-LB request rejected at runtime would be rebuilt with Scope="Public".
//
// The internal-LB annotation is matched case-insensitively through the shared consts helper, as
// every other Azure annotation in this provider is. An exact string comparison would treat "True"
// as absent and let the request through.
func AdmitInboundService(service *v1.Service) (*InboundConfig, error) {
	if service == nil {
		return nil, fmt.Errorf("cannot admit a nil Service")
	}

	if consts.IsK8sServiceUsingInternalLoadBalancer(service) {
		return nil, &InboundConfigValidationError{
			Reason:  "UnsupportedInternalLoadBalancer",
			Message: fmt.Sprintf("internal load balancer is not supported when ServiceGateway is enabled; remove the %q annotation", consts.ServiceAnnotationLoadBalancerInternal),
		}
	}

	if setting, ok := sourceRestriction(service); ok {
		return nil, &InboundConfigValidationError{
			Reason:  "UnsupportedAccessRestriction",
			Message: fmt.Sprintf("%s is not supported when ServiceGateway is enabled; use %q for source filtering and expose only the required Service ports", setting, consts.ServiceAnnotationAllowedIPRanges),
		}
	}

	if consts.IsPLSEnabled(service.Annotations) {
		return nil, &InboundConfigValidationError{
			Reason:  "UnsupportedPrivateLinkService",
			Message: fmt.Sprintf("ServiceGateway does not support Private Link Services; remove %q or set it to false", consts.ServiceAnnotationPLSCreation),
		}
	}

	if probes := healthProbeAnnotations(service.Annotations); len(probes) != 0 {
		return nil, &InboundConfigValidationError{
			Reason:  "UnsupportedHealthProbe",
			Message: fmt.Sprintf("ServiceGateway load balancers do not support health probes; remove %s and use a pod readinessProbe to control which backends receive traffic", strings.Join(probes, ", ")),
		}
	}

	// Reject spec fields the PodIP data path does not implement. Accepting them silently is the
	// dangerous option: sessionAffinity would report ClientIP while traffic is balanced per
	// connection, so the Service looks configured in a way it is not.
	//
	// externalTrafficPolicy is deliberately NOT rejected. It selects between routing to a local
	// pod and hopping to another node, a distinction that only exists for node-IP backend pools.
	// The PodIP backend pool registers Ready pod IPs directly (see endpointSliceAddresses), so
	// the load balancer always reaches the pod without a second hop and both policies describe
	// the behaviour the data path already has.
	if service.Spec.SessionAffinity == v1.ServiceAffinityClientIP {
		return nil, &InboundConfigValidationError{
			Reason:  "UnsupportedSessionAffinity",
			Message: "sessionAffinity: ClientIP is not implemented when ServiceGateway is enabled; the Service would be balanced as sessionAffinity: None",
		}
	}

	inboundConfig := ExtractInboundConfigFromService(service)
	if inboundConfig == nil {
		return nil, nil
	}
	var err error
	inboundConfig.PIPTags, err = parsePublicIPTags(service.Annotations, consts.ServiceAnnotationAzurePIPTags)
	if err != nil {
		return nil, &InboundConfigValidationError{Reason: "InvalidPIPTags", Message: err.Error()}
	}
	inboundConfig.IPTags, err = parsePublicIPTags(service.Annotations, consts.ServiceAnnotationIPTagsForPublicIP)
	if err != nil {
		return nil, &InboundConfigValidationError{Reason: "InvalidIPTags", Message: err.Error()}
	}
	if len(inboundConfig.IPFamilies) <= 1 && inboundConfig.InvalidAllowedRanges == "" {
		if err := validateInboundAnnotations(service, inboundConfig); err != nil {
			return nil, err
		}
	}
	if err := ValidateInboundConfig(inboundConfig); err != nil {
		return nil, err
	}
	return inboundConfig, nil
}

// ValidateInboundConfig rejects inbound Service specs the PodIP backend pool cannot support,
// returning an *InboundConfigValidationError before the engine accepts ports or source policy.
// A nil config (a port-less Service) is treated as valid; the caller handles that case separately.
func ValidateInboundConfig(config *InboundConfig) error {
	if config == nil {
		return nil
	}

	if config.InvalidAllowedRanges != "" {
		return &InboundConfigValidationError{
			Reason:  consts.ServiceGatewayInvalidSourceRangesReason,
			Message: fmt.Sprintf("annotation %q: %s", consts.ServiceAnnotationAllowedIPRanges, config.InvalidAllowedRanges),
		}
	}

	if config.PIPPrefixID != "" {
		id, err := arm.ParseResourceID(config.PIPPrefixID)
		if err != nil || !strings.EqualFold(id.ResourceType.String(), "Microsoft.Network/publicIPPrefixes") ||
			id.Parent == nil || !strings.EqualFold(id.Parent.ResourceType.String(), arm.ResourceGroupResourceType.String()) ||
			id.SubscriptionID == "" || !byoResourceGroupNameRE.MatchString(id.ResourceGroupName) {
			return &InboundConfigValidationError{
				Reason:  "InvalidPublicIPPrefix",
				Message: fmt.Sprintf("%q is not a Public IP prefix resource ID", config.PIPPrefixID),
			}
		}
		if config.IPTags != nil {
			return &InboundConfigValidationError{
				Reason:  "ConflictingPublicIPSettings",
				Message: fmt.Sprintf("the %q annotation cannot be combined with a Public IP prefix; a Public IP allocated from a prefix takes the prefix's IP tags", consts.ServiceAnnotationIPTagsForPublicIP),
			}
		}
	}

	// ipFamilies has at most two entries (two == dual-stack); PodIP backends are single-stack.
	if len(config.IPFamilies) > 1 {
		return &InboundConfigValidationError{
			Reason:  "UnsupportedDualStack",
			Message: fmt.Sprintf("dual-stack Services are not supported when ServiceGateway is enabled (ipFamilies=%v); use a single-stack Service", config.IPFamilies),
		}
	}

	if config.PIPName != "" && !publicIPNameRE.MatchString(config.PIPName) {
		return &InboundConfigValidationError{Reason: "InvalidPublicIPName", Message: fmt.Sprintf("%q is not a valid Public IP name", config.PIPName)}
	}
	if config.PIPResourceGroup != "" && (!config.selectsPublicIP() || !byoResourceGroupNameRE.MatchString(config.PIPResourceGroup)) {
		return &InboundConfigValidationError{
			Reason: "ConflictingPublicIPSettings", Message: fmt.Sprintf("%q requires a valid resource group and a Public IP name or address", consts.ServiceAnnotationLoadBalancerResourceGroup),
		}
	}
	if config.PIPPrefixID != "" && config.selectsPublicIP() {
		return &InboundConfigValidationError{Reason: "ConflictingPublicIPSettings", Message: "a Public IP selected by name or address cannot also be allocated from a prefix"}
	}
	if config.LoadBalancerIP != "" {
		ipv6 := len(config.IPFamilies) == 1 && strings.EqualFold(config.IPFamilies[0], string(v1.IPv6Protocol))
		if ip := net.ParseIP(config.LoadBalancerIP); ip == nil || (ip.To4() == nil) != ipv6 {
			family := "IPv4"
			if ipv6 {
				family = "IPv6"
			}
			return &InboundConfigValidationError{
				Reason:  "InvalidLoadBalancerIP",
				Message: fmt.Sprintf("%q is not an %s address; the requested load balancer IP must be the address of an existing %s Public IP", config.LoadBalancerIP, family, family),
			}
		}
		if config.PIPName != "" {
			return &InboundConfigValidationError{
				Reason:  "ConflictingPublicIPSettings",
				Message: fmt.Sprintf("a Public IP name (%q) and a load balancer IP (%q) are both set; choose the Public IP by one of them", config.PIPName, config.LoadBalancerIP),
			}
		}
	}

	// A malformed or out-of-range idle timeout was recorded rather than applied, so the Service is
	// rejected with a visible reason instead of silently running on the Azure default.
	if config.InvalidIdleTimeout != nil {
		return &InboundConfigValidationError{
			Reason: "InvalidIdleTimeout",
			Message: fmt.Sprintf("annotation %q value %q is invalid; it must be a whole number of minutes between %d and %d",
				consts.ServiceAnnotationLoadBalancerIdleTimeout, *config.InvalidIdleTimeout,
				inboundIdleTimeoutMinMinutes, inboundIdleTimeoutMaxMinutes),
		}
	}

	// A named targetPort cannot be resolved to a concrete PodIP backend port.
	if len(config.NamedTargetPorts) > 0 {
		return &InboundConfigValidationError{
			Reason:  "UnsupportedNamedTargetPort",
			Message: fmt.Sprintf("named targetPort(s) %v are not supported when ServiceGateway is enabled; use a numeric targetPort", config.NamedTargetPorts),
		}
	}

	// The PodIP backend only programs TCP and UDP load-balancing rules.
	for _, fp := range config.FrontendPorts {
		if !strings.EqualFold(fp.Protocol, "TCP") && !strings.EqualFold(fp.Protocol, "UDP") {
			return &InboundConfigValidationError{
				Reason:  "UnsupportedProtocol",
				Message: fmt.Sprintf("protocol %q is not supported when ServiceGateway is enabled (service port %d); use TCP or UDP", fp.Protocol, fp.Port),
			}
		}
	}

	// Two service ports mapping to the same (protocol, backend port) collide on the PodIP backend
	// pool (Azure's RulesUseSameBackendPortProtocolAndPool with floating IP disabled).
	seenBackend := make(map[string]int32, len(config.FrontendPorts))
	var portErr error
	for i, fp := range config.FrontendPorts {
		backendPort := fp.Port
		if i < len(config.BackendPorts) {
			backendPort = config.BackendPorts[i].Port
		}
		key := fmt.Sprintf("%s/%d", strings.ToUpper(fp.Protocol), backendPort)
		if prevPort, ok := seenBackend[key]; ok {
			return &InboundConfigValidationError{
				Reason:  "UnsupportedBackendPortCollision",
				Message: fmt.Sprintf("service ports %d and %d both map to backend port %d over %s, which is not supported when ServiceGateway is enabled; distinct service ports must use distinct targetPorts", prevPort, fp.Port, backendPort, strings.ToUpper(fp.Protocol)),
			}
		}
		seenBackend[key] = fp.Port
		// Keep reporting collisions first, even if an earlier port is out of range.
		if portErr == nil {
			portErr = validateInboundRulePorts(fp.Port, backendPort)
		}
	}
	return portErr
}

// Azure permits 65535 as a backend port, but not as a frontend port.
func validateInboundRulePorts(frontendPort, backendPort int32) error {
	if frontendPort < 1 || frontendPort > 65534 {
		return &InboundConfigValidationError{
			Reason:  "InvalidFrontendPort",
			Message: fmt.Sprintf("frontend port %d out of range (1-65534)", frontendPort),
		}
	}
	if backendPort < 1 || backendPort > 65535 {
		return &InboundConfigValidationError{
			Reason:  "InvalidBackendPort",
			Message: fmt.Sprintf("backend port %d out of range (1-65535)", backendPort),
		}
	}
	return nil
}

func publicIPAddressID(subscriptionID, resourceGroup, name string) string {
	return fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Network/publicIPAddresses/%s", subscriptionID, resourceGroup, name)
}

// A binding is observed Azure state, not a copy of the user's desired selector.
type publicIPBinding struct {
	id, address string
	// While the attachment is pending, address retains only a previously confirmed ingress.
	pendingAddress string
	// A prefix still supplies the IP tags when Azure omits its ID.
	prefixID *string
	// Nil means unobserved; an empty map means Azure reported no IP tags.
	ipTags map[string]string
}

func observedPrefixID(prefix *armnetwork.SubResource) *string {
	if prefix == nil {
		return nil
	}
	return to.Ptr(derefString(prefix.ID))
}

func samePrefixID(a, b *string) bool {
	return (a == nil) == (b == nil) && strings.EqualFold(derefString(a), derefString(b))
}

func (b *publicIPBinding) managed(serviceName string, cfg Config) bool {
	return strings.EqualFold(b.id, managedPublicIPID(PublicIPName(serviceName), cfg))
}

func (b *publicIPBinding) allocatedAddress() string {
	return cmp.Or(b.address, b.pendingAddress)
}

func (b publicIPBinding) pending() *publicIPBinding {
	b.pendingAddress, b.address = b.allocatedAddress(), ""
	return &b
}

func (b *publicIPBinding) matchesAllocation(other *publicIPBinding) bool {
	address := b.allocatedAddress()
	return other != nil && strings.EqualFold(b.id, other.id) && samePrefixID(b.prefixID, other.prefixID) &&
		(address == "" || address == other.allocatedAddress())
}

func (b *publicIPBinding) replacementError() error {
	return &InboundConfigValidationError{Reason: "ServiceGatewayConfigurationRejected",
		Message: fmt.Sprintf("cannot change the allocated Public IP %q; restore the selector or recreate the Service", b.id)}
}

func detachedPublicIPBinding(serviceName, owner string, pip *armnetwork.PublicIPAddress, cfg Config, selecting bool) (*publicIPBinding, error) {
	name := PublicIPName(serviceName)
	id := managedPublicIPID(name, cfg)
	if !strings.EqualFold(derefString(pip.Name), name) || !strings.EqualFold(derefString(pip.ID), id) {
		return nil, fmt.Errorf("cannot confirm the identity of Public IP %q", id)
	}
	if !ownsPublicIP(pip) || !matchesInboundOwner(pip.Tags, owner, cfg.ClusterName) {
		if selecting {
			// An unrelated IP with the generated name does not reserve a different selector.
			return nil, nil
		}
		return nil, fmt.Errorf("public IP %q does not have compatible ownership", id)
	}
	p := pip.Properties
	if p == nil || p.IPConfiguration != nil || p.NatGateway != nil || p.ProvisioningState == nil ||
		(*p.ProvisioningState != armnetwork.ProvisioningStateSucceeded && *p.ProvisioningState != armnetwork.ProvisioningStateFailed) {
		return nil, fmt.Errorf("cannot confirm a detached Public IP %q", id)
	}
	prefixID := observedPrefixID(p.PublicIPPrefix)
	if prefixID != nil && *prefixID == "" {
		return nil, fmt.Errorf("cannot confirm the prefix of Public IP %q", id)
	}
	return &publicIPBinding{id: id, pendingAddress: canonicalIP(derefString(p.IPAddress)), prefixID: prefixID, ipTags: ipTagMap(p.IPTags)}, nil
}

func (b *publicIPBinding) validate(serviceName string, c *InboundConfig, cfg Config) error {
	managed := b.managed(serviceName, cfg)
	match := managed
	if c.selectsPublicIP() {
		group := c.PIPResourceGroup
		if group == "" {
			group = cfg.ResourceGroup
		}
		if c.PIPName != "" {
			match = strings.EqualFold(b.id, publicIPAddressID(cfg.networkResourceSubscriptionID(), group, c.PIPName))
		} else {
			id, err := arm.ParseResourceID(b.id)
			match = err == nil && strings.EqualFold(id.SubscriptionID, cfg.networkResourceSubscriptionID()) &&
				strings.EqualFold(id.ResourceGroupName, group) && c.LoadBalancerIP == b.allocatedAddress()
		}
	}
	if !match {
		return b.replacementError()
	}
	if !managed && c.requestsPublicIPChanges() {
		return &InboundConfigValidationError{Reason: "ServiceGatewayConfigurationRejected",
			Message: "a referenced Public IP is read-only; remove the Public IP tags, IP tags, DNS label and prefix settings"}
	}
	if c != nil && c.PIPPrefixID != "" && !strings.EqualFold(c.PIPPrefixID, derefString(b.prefixID)) {
		return &InboundConfigValidationError{Reason: "ServiceGatewayConfigurationRejected",
			Message: "cannot change the Public IP prefix of an existing Service; revert the annotation or recreate the Service"}
	}
	if address := b.allocatedAddress(); c != nil && address != "" && !matchesIPFamily(c, address) {
		return &InboundConfigValidationError{Reason: "ServiceGatewayConfigurationRejected",
			Message: "the allocated Public IP does not match the Service IP family"}
	}
	if c != nil && c.IPTags != nil {
		if b.ipTags == nil {
			return fmt.Errorf("waiting for verified IP tags on Public IP %q", b.id)
		}
		_, err := checkIPTagChange(b.ipTags, c.IPTags, b.prefixID != nil, cfg.EnableIPTagMutationForExistingPublicIP)
		return err
	}
	return nil
}

func checkIPTagChange(current, desired map[string]string, fromPrefix, enabled bool) (bool, error) {
	if desired == nil || maps.Equal(current, desired) {
		return false, nil
	}
	if !enabled || fromPrefix || !onlyFirstPartyUsageChanged(current, desired) {
		return false, &InboundConfigValidationError{Reason: "ServiceGatewayConfigurationRejected",
			Message: fmt.Sprintf("remove %q to preserve existing IP tags; only FirstPartyUsage can change on a managed Public IP without a prefix when enableIPTagMutationForExistingPublicIP is enabled", consts.ServiceAnnotationIPTagsForPublicIP)}
	}
	return true, nil
}

func hasIngressForFamily(svc *v1.Service, config *InboundConfig) bool {
	return slices.ContainsFunc(svc.Status.LoadBalancer.Ingress, func(i v1.LoadBalancerIngress) bool {
		return matchesIPFamily(config, i.IP)
	})
}

func matchesIPFamily(c *InboundConfig, address string) bool {
	ip := net.ParseIP(address)
	ipv6 := c != nil && len(c.IPFamilies) == 1 && strings.EqualFold(c.IPFamilies[0], string(v1.IPv6Protocol))
	return ip != nil && (ip.To4() == nil) == ipv6
}

func servingInboundFrontend(serviceName string, lb *armnetwork.LoadBalancer, cfg Config) (*arm.ResourceID, error) {
	id, err := inboundFrontendIdentity(serviceName, lb, cfg)
	if err != nil {
		return nil, err
	}
	if *lb.Properties.ProvisioningState != armnetwork.ProvisioningStateSucceeded {
		return nil, fmt.Errorf("load balancer %q has an unconfirmed frontend in state %q", serviceName, *lb.Properties.ProvisioningState)
	}
	return id, nil
}

// A failed LB can identify a repair or deletion target without proving it serves traffic.
func inboundFrontendIdentity(serviceName string, lb *armnetwork.LoadBalancer, cfg Config) (*arm.ResourceID, error) {
	id, err := inboundFrontendReference(serviceName, lb, cfg)
	if err != nil {
		return nil, err
	}
	if state := *lb.Properties.ProvisioningState; state != armnetwork.ProvisioningStateSucceeded &&
		state != armnetwork.ProvisioningStateFailed {
		return nil, fmt.Errorf("load balancer %q has an unconfirmed frontend in state %q", serviceName, state)
	}
	return id, nil
}

// The reference alone does not establish that the frontend is serving.
func inboundFrontendReference(serviceName string, lb *armnetwork.LoadBalancer, cfg Config) (*arm.ResourceID, error) {
	expected := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Network/loadBalancers/%s",
		cfg.networkResourceSubscriptionID(), cfg.ResourceGroup, serviceName)
	if lb == nil || !strings.EqualFold(derefString(lb.ID), expected) || lb.Properties == nil ||
		lb.Properties.ProvisioningState == nil ||
		lb.SKU == nil || lb.SKU.Name == nil || !strings.EqualFold(string(*lb.SKU.Name), consts.LoadBalancerARMSKUService) ||
		lb.Properties.Scope != nil && *lb.Properties.Scope != armnetwork.LoadBalancerScopePublic ||
		len(lb.Properties.FrontendIPConfigurations) != 1 {
		return nil, fmt.Errorf("load balancer %q has no settled single public frontend", serviceName)
	}
	f := lb.Properties.FrontendIPConfigurations[0]
	if f == nil || !strings.EqualFold(derefString(f.Name), "frontend") || f.Properties == nil ||
		f.Properties.PublicIPAddress == nil || f.Properties.Subnet != nil || f.Properties.PrivateIPAddress != nil {
		return nil, fmt.Errorf("load balancer %q has no matching public frontend", serviceName)
	}
	raw := derefString(f.Properties.PublicIPAddress.ID)
	id, err := arm.ParseResourceID(raw)
	if err != nil || !byoResourceGroupNameRE.MatchString(id.ResourceGroupName) || !publicIPNameRE.MatchString(id.Name) ||
		!strings.EqualFold(raw, publicIPAddressID(cfg.networkResourceSubscriptionID(), id.ResourceGroupName, id.Name)) {
		return nil, fmt.Errorf("load balancer %q has an invalid Public IP ID %q", serviceName, raw)
	}
	return id, nil
}

type inboundFrontend struct {
	ip     *arm.ResourceID
	etag   *string
	failed bool
	repair bool
}

func observeInboundFrontend(name string, lb *armnetwork.LoadBalancer, cfg Config, previous *publicIPBinding) (*inboundFrontend, error) {
	id, err := inboundFrontendIdentity(name, lb, cfg)
	if err != nil {
		return nil, err
	}
	f := &inboundFrontend{ip: id, etag: lb.Etag, failed: *lb.Properties.ProvisioningState == armnetwork.ProvisioningStateFailed}
	// The LB may have settled before the worker could confirm the IP attachment.
	f.repair = f.failed || previous != nil && previous.pendingAddress != ""
	if f.repair {
		if !strings.EqualFold(derefString(lb.Name), name) {
			return nil, fmt.Errorf("load balancer %q returned an unexpected name", name)
		}
		version, err := resourceETag(fmt.Sprintf("load balancer %q", name), lb.Etag)
		if err != nil {
			return nil, err
		}
		f.etag = &version
	}
	return f, nil
}

func (f *inboundFrontend) allocation(name, owner string, svc *v1.Service, pip *armnetwork.PublicIPAddress, cfg Config) (*publicIPBinding, error) {
	binding, err := observedPublicIP(name, owner, f.ip, pip, cfg, f.attached(pip))
	if err != nil || !f.repair {
		return binding, err
	}
	if err := binding.checkRepairService(name, svc); err != nil {
		return nil, err
	}
	return binding.pending(), nil
}

// Only a failed write may leave the frontend and IP disagreeing about attachment.
func (f *inboundFrontend) attached(pip *armnetwork.PublicIPAddress) bool {
	return f != nil && (!f.failed || pip != nil && pip.Properties != nil && pip.Properties.IPConfiguration != nil)
}

func (b *publicIPBinding) checkRepairService(name string, svc *v1.Service) error {
	if svc == nil || ServiceName(svc) != name || serviceNeedsFinalizerRecovery(svc) || !hasServiceGatewayFinalizer(svc) {
		return fmt.Errorf("cannot verify the Service for failed load balancer %q", name)
	}
	return b.checkServiceAllocation(svc)
}

func (b *publicIPBinding) checkServiceAllocation(svc *v1.Service) error {
	if b.prefixID != nil && *b.prefixID == "" {
		return fmt.Errorf("cannot confirm the prefix of Public IP %q", b.id)
	}
	address := net.ParseIP(b.allocatedAddress())
	for _, ingress := range svc.Status.LoadBalancer.Ingress {
		if ingress.IP == "" {
			continue
		}
		ip := net.ParseIP(ingress.IP)
		if ip == nil || (ip.To4() == nil) == (address.To4() == nil) && !ip.Equal(address) {
			return fmt.Errorf("public IP %q does not match the Service ingress", b.id)
		}
	}
	return nil
}

func observedPublicIP(serviceName, owner string, id *arm.ResourceID, pip *armnetwork.PublicIPAddress, cfg Config, attached bool) (*publicIPBinding, error) {
	if pip == nil || !strings.EqualFold(derefString(pip.ID), id.String()) || !strings.EqualFold(derefString(pip.Name), id.Name) ||
		pip.Properties == nil || pip.Properties.ProvisioningState == nil || *pip.Properties.ProvisioningState != armnetwork.ProvisioningStateSucceeded {
		return nil, fmt.Errorf("public IP %q has no matching settled resource", id.String())
	}
	p := pip.Properties
	b := &publicIPBinding{id: id.String(), address: canonicalIP(derefString(p.IPAddress)), prefixID: observedPrefixID(p.PublicIPPrefix)}
	if p.NatGateway != nil || p.IPConfiguration != nil && !strings.EqualFold(derefString(p.IPConfiguration.ID), inboundFrontendID(serviceName, cfg)) {
		return nil, &InboundConfigValidationError{Reason: "SharedPublicIPNotSupported",
			Message: fmt.Sprintf("Public IP %q is already attached to another resource", b.id)}
	}
	if attached != (p.IPConfiguration != nil) {
		return nil, fmt.Errorf("public IP %q attachment disagrees with the load balancer", b.id)
	}
	if !matchesInboundOwner(pip.Tags, owner, cfg.ClusterName) || b.managed(serviceName, cfg) != ownsPublicIP(pip) {
		return nil, &InboundConfigValidationError{Reason: "SharedPublicIPNotSupported",
			Message: fmt.Sprintf("Public IP %q does not have compatible ownership", b.id)}
	}
	addr := net.ParseIP(b.address)
	if addr == nil || p.PublicIPAddressVersion == nil || *p.PublicIPAddressVersion != armnetwork.IPVersionIPv4 && *p.PublicIPAddressVersion != armnetwork.IPVersionIPv6 ||
		(addr.To4() == nil) != (*p.PublicIPAddressVersion == armnetwork.IPVersionIPv6) {
		return nil, fmt.Errorf("public IP %q has no valid allocation", b.id)
	}
	if pip.SKU == nil || pip.SKU.Name == nil || *pip.SKU.Name != armnetwork.PublicIPAddressSKUNameStandardV2 ||
		p.PublicIPAllocationMethod == nil || *p.PublicIPAllocationMethod != armnetwork.IPAllocationMethodStatic ||
		!strings.EqualFold(strings.ReplaceAll(derefString(pip.Location), " ", ""), strings.ReplaceAll(cfg.Location, " ", "")) {
		return nil, &InboundConfigValidationError{Reason: "ServiceGatewayConfigurationRejected",
			Message: fmt.Sprintf("Public IP %q must be a static StandardV2 address in %q", b.id, cfg.Location)}
	}
	if b.managed(serviceName, cfg) {
		b.ipTags = ipTagMap(p.IPTags)
	}
	return b, nil
}

// buildInboundResourceNames returns the resource names for an inbound service
func buildInboundResourceNames(serviceName string) (lbName string, pipName string, backendPoolName string) {
	return serviceName, PublicIPName(serviceName), serviceName
}

// buildOutboundResourceNames returns the resource names for an outbound service
func buildOutboundResourceNames(serviceName string) (natGatewayName string, pipName string) {
	return serviceName, PublicIPName(serviceName)
}

// buildServiceGatewayRemovalDTO creates a ServicesDTO for removing a service from ServiceGateway
func buildServiceGatewayRemovalDTO(serviceName string, isInbound bool, dtConfig Config) ServicesDataDTO {
	if isInbound {
		return MapLoadBalancerAndNATGatewayUpdatesToServicesDataDTO(
			SyncServicesReturnType{
				Additions: nil,
				Removals:  newIgnoreCaseSetFromSlice([]string{serviceName}),
			},
			SyncServicesReturnType{
				Additions: nil,
				Removals:  nil,
			},
			dtConfig.networkResourceSubscriptionID(),
			dtConfig.ResourceGroup,
		)
	}
	return MapLoadBalancerAndNATGatewayUpdatesToServicesDataDTO(
		SyncServicesReturnType{
			Additions: nil,
			Removals:  nil,
		},
		SyncServicesReturnType{
			Additions: nil,
			Removals:  newIgnoreCaseSetFromSlice([]string{serviceName}),
		},
		dtConfig.networkResourceSubscriptionID(),
		dtConfig.ResourceGroup,
	)
}
