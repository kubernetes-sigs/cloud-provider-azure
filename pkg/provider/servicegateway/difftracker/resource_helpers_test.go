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
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v12"
	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/cloud-provider-azure/pkg/consts"
)

func TestServiceGatewayResourceNaming(t *testing.T) {
	service := &v1.Service{ObjectMeta: metav1.ObjectMeta{UID: "SERVICE-UID"}}

	assert.Equal(t, "service-uid-lb", ServiceName(service))
	assert.Empty(t, ServiceName(nil))
	assert.Equal(t, "service-uid-lb-pip", PublicIPName(ServiceName(service)))
	assert.Equal(t, "payments-natgw", outboundServiceName("PAYMENTS"))
	assert.Equal(t, "payments-natgw-natgw", outboundServiceName("payments-natgw"))
	assert.Equal(t, "payments-lb-natgw", outboundServiceName("payments-lb"))
	assert.Empty(t, inboundServiceName(""))
	assert.Empty(t, outboundServiceName(""))
	for _, tc := range []struct {
		name     string
		identity string
		kind     ServiceType
	}{
		{"service-uid-lb", "service-uid", Inbound},
		{"payments-natgw", "payments", Outbound},
		{"payments-lb-natgw", "payments-lb", Outbound},
		{"payments-natgw-natgw", "payments-natgw", Outbound},
	} {
		identity, kind, ok := serviceIdentity(tc.name)
		assert.True(t, ok)
		assert.Equal(t, tc.identity, identity)
		assert.Equal(t, tc.kind, kind)
		fromPIP, ok := identityFromPublicIPName(tc.name + "-pip")
		assert.True(t, ok)
		assert.Equal(t, tc.name, fromPIP)
	}
	for _, oldName := range []string{"service-uid-pip", "payments-pip-v6", "service-uid-lb-pip-v6", "-lb-pip", "-natgw-pip"} {
		_, ok := identityFromPublicIPName(oldName)
		assert.False(t, ok, oldName)
	}
}

func TestExtractInboundConfigFromService_NilService(t *testing.T) {
	config := ExtractInboundConfigFromService(nil)
	assert.Nil(t, config)
}

func TestAdmitInboundServiceAllowedIPRanges(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
		wantError   bool
	}{
		{name: "absent"},
		{name: "IPv4 address", annotations: map[string]string{consts.ServiceAnnotationAllowedIPRanges: "20.1.2.3"}},
		{name: "IPv6 address", annotations: map[string]string{consts.ServiceAnnotationAllowedIPRanges: "2001:db8::1"}},
		{name: "prefixes", annotations: map[string]string{consts.ServiceAnnotationAllowedIPRanges: "20.0.0.0/8, 2001:db8::/32"}},
		{name: "empty", annotations: map[string]string{consts.ServiceAnnotationAllowedIPRanges: ""}, wantError: true},
		{name: "whitespace", annotations: map[string]string{consts.ServiceAnnotationAllowedIPRanges: " "}, wantError: true},
		{name: "invalid address", annotations: map[string]string{consts.ServiceAnnotationAllowedIPRanges: "20.0.0.999"}, wantError: true},
		{name: "invalid prefix", annotations: map[string]string{consts.ServiceAnnotationAllowedIPRanges: "20.0.0.0/33"}, wantError: true},
		{name: "unmasked prefix", annotations: map[string]string{consts.ServiceAnnotationAllowedIPRanges: "20.1.2.3/8"}, wantError: true},
		{name: "partially invalid", annotations: map[string]string{consts.ServiceAnnotationAllowedIPRanges: "20.0.0.0/8,not-an-ip"}, wantError: true},
		{name: "empty entry", annotations: map[string]string{consts.ServiceAnnotationAllowedIPRanges: "20.0.0.0/8,"}, wantError: true},
		{name: "invalid ranges take precedence over unused annotations", annotations: map[string]string{
			consts.ServiceAnnotationAllowedIPRanges:  "",
			consts.ServiceAnnotationLoadBalancerMode: "auto",
		}, wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := &v1.Service{
				ObjectMeta: metav1.ObjectMeta{Annotations: tt.annotations},
				Spec: v1.ServiceSpec{
					Type:  v1.ServiceTypeLoadBalancer,
					Ports: []v1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(8080), Protocol: v1.ProtocolTCP}},
				},
			}
			config, err := AdmitInboundService(service)
			if tt.wantError {
				var validationErr *InboundConfigValidationError
				if assert.ErrorAs(t, err, &validationErr) {
					assert.Equal(t, consts.ServiceGatewayInvalidSourceRangesReason, validationErr.Reason)
				}
				assert.Nil(t, config)
				return
			}
			assert.NoError(t, err)
			assert.NotNil(t, config)
		})
	}
}

func TestValidateInboundConfig(t *testing.T) {
	tests := []struct {
		name       string
		config     *InboundConfig
		wantReason string
	}{
		{
			name:   "nil config is valid",
			config: nil,
		},
		{
			name: "single-stack TCP and UDP is valid",
			config: &InboundConfig{
				FrontendPorts: []PortMapping{{Port: 80, Protocol: "TCP"}, {Port: 53, Protocol: "UDP"}},
				BackendPorts:  []PortMapping{{Port: 8080, Protocol: "TCP"}, {Port: 5353, Protocol: "UDP"}},
				IPFamilies:    []string{"IPv4"},
			},
		},
		{
			name: "frontend and backend port limits are inclusive",
			config: &InboundConfig{
				FrontendPorts: []PortMapping{{Port: 1, Protocol: "TCP"}, {Port: 65534, Protocol: "UDP"}},
				BackendPorts:  []PortMapping{{Port: 1, Protocol: "TCP"}, {Port: 65535, Protocol: "UDP"}},
			},
		},
		{
			name:       "zero frontend port",
			config:     &InboundConfig{FrontendPorts: []PortMapping{{Port: 0, Protocol: "TCP"}}},
			wantReason: "InvalidFrontendPort",
		},
		{
			name: "second frontend port exceeds Azure limit with default target",
			config: &InboundConfig{
				FrontendPorts: []PortMapping{{Port: 80, Protocol: "TCP"}, {Port: 65535, Protocol: "UDP"}},
			},
			wantReason: "InvalidFrontendPort",
		},
		{
			name: "zero backend port",
			config: &InboundConfig{
				FrontendPorts: []PortMapping{{Port: 80, Protocol: "TCP"}},
				BackendPorts:  []PortMapping{{Port: 0, Protocol: "TCP"}},
			},
			wantReason: "InvalidBackendPort",
		},
		{
			name: "second backend port exceeds Azure limit",
			config: &InboundConfig{
				FrontendPorts: []PortMapping{{Port: 80, Protocol: "TCP"}, {Port: 81, Protocol: "TCP"}},
				BackendPorts:  []PortMapping{{Port: 8080, Protocol: "TCP"}, {Port: 65536, Protocol: "TCP"}},
			},
			wantReason: "InvalidBackendPort",
		},
		{
			name: "backend collision still takes precedence over an invalid frontend",
			config: &InboundConfig{
				FrontendPorts: []PortMapping{{Port: 65535, Protocol: "TCP"}, {Port: 81, Protocol: "TCP"}},
				BackendPorts:  []PortMapping{{Port: 8080, Protocol: "TCP"}, {Port: 8080, Protocol: "TCP"}},
			},
			wantReason: "UnsupportedBackendPortCollision",
		},
		{
			name: "dual-stack rejected",
			config: &InboundConfig{
				FrontendPorts: []PortMapping{{Port: 80, Protocol: "TCP"}},
				BackendPorts:  []PortMapping{{Port: 80, Protocol: "TCP"}},
				IPFamilies:    []string{"IPv4", "IPv6"},
			},
			wantReason: "UnsupportedDualStack",
		},
		{
			name: "named target port rejected",
			config: &InboundConfig{
				FrontendPorts:    []PortMapping{{Port: 80, Protocol: "TCP"}},
				BackendPorts:     []PortMapping{{Port: 80, Protocol: "TCP"}},
				NamedTargetPorts: []string{"http"},
			},
			wantReason: "UnsupportedNamedTargetPort",
		},
		{
			name: "non-TCP/UDP protocol rejected",
			config: &InboundConfig{
				FrontendPorts: []PortMapping{{Port: 132, Protocol: "SCTP"}},
				BackendPorts:  []PortMapping{{Port: 132, Protocol: "SCTP"}},
			},
			wantReason: "UnsupportedProtocol",
		},
		{
			name: "two service ports colliding on one backend port rejected",
			config: &InboundConfig{
				FrontendPorts: []PortMapping{{Port: 80, Protocol: "TCP"}, {Port: 81, Protocol: "TCP"}},
				BackendPorts:  []PortMapping{{Port: 8080, Protocol: "TCP"}, {Port: 8080, Protocol: "TCP"}},
			},
			wantReason: "UnsupportedBackendPortCollision",
		},
		{
			name: "same backend port different protocol allowed",
			config: &InboundConfig{
				FrontendPorts: []PortMapping{{Port: 80, Protocol: "TCP"}, {Port: 80, Protocol: "UDP"}},
				BackendPorts:  []PortMapping{{Port: 8080, Protocol: "TCP"}, {Port: 8080, Protocol: "UDP"}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateInboundConfig(tt.config)
			if tt.wantReason == "" {
				assert.NoError(t, err)
				return
			}
			var ve *InboundConfigValidationError
			if assert.ErrorAs(t, err, &ve) {
				assert.Equal(t, tt.wantReason, ve.Reason)
				assert.NotEmpty(t, ve.Message)
			}
		})
	}
}

func TestExtractInboundConfigFromService_EmptyPorts(t *testing.T) {
	service := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-service",
			Namespace: "default",
		},
		Spec: v1.ServiceSpec{
			Ports: []v1.ServicePort{},
		},
	}
	config := ExtractInboundConfigFromService(service)
	assert.Nil(t, config)
}

func TestExtractInboundConfigFromService_SingleTCPPort(t *testing.T) {
	service := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-service",
			Namespace: "default",
		},
		Spec: v1.ServiceSpec{
			Ports: []v1.ServicePort{
				{
					Name:       "http",
					Protocol:   v1.ProtocolTCP,
					Port:       80,
					TargetPort: intstr.FromInt(8080),
				},
			},
		},
	}

	config := ExtractInboundConfigFromService(service)
	assert.NotNil(t, config)
	assert.Len(t, config.FrontendPorts, 1)
	assert.Len(t, config.BackendPorts, 1)

	// Check frontend port
	assert.Equal(t, int32(80), config.FrontendPorts[0].Port)
	assert.Equal(t, "TCP", config.FrontendPorts[0].Protocol)

	// Check backend port (should be TargetPort)
	assert.Equal(t, int32(8080), config.BackendPorts[0].Port)
	assert.Equal(t, "TCP", config.BackendPorts[0].Protocol)
}

func TestExtractInboundConfigFromService_MultiplePortsWithUDP(t *testing.T) {
	service := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-service",
			Namespace: "default",
		},
		Spec: v1.ServiceSpec{
			Ports: []v1.ServicePort{
				{
					Name:       "http",
					Protocol:   v1.ProtocolTCP,
					Port:       80,
					TargetPort: intstr.FromInt(8080),
				},
				{
					Name:       "dns",
					Protocol:   v1.ProtocolUDP,
					Port:       53,
					TargetPort: intstr.FromInt(5353),
				},
				{
					Name:       "https",
					Protocol:   v1.ProtocolTCP,
					Port:       443,
					TargetPort: intstr.FromInt(8443),
				},
			},
		},
	}

	config := ExtractInboundConfigFromService(service)
	assert.NotNil(t, config)
	assert.Len(t, config.FrontendPorts, 3)
	assert.Len(t, config.BackendPorts, 3)

	// Verify HTTP
	assert.Equal(t, int32(80), config.FrontendPorts[0].Port)
	assert.Equal(t, "TCP", config.FrontendPorts[0].Protocol)
	assert.Equal(t, int32(8080), config.BackendPorts[0].Port)

	// Verify DNS (UDP)
	assert.Equal(t, int32(53), config.FrontendPorts[1].Port)
	assert.Equal(t, "UDP", config.FrontendPorts[1].Protocol)
	assert.Equal(t, int32(5353), config.BackendPorts[1].Port)

	// Verify HTTPS
	assert.Equal(t, int32(443), config.FrontendPorts[2].Port)
	assert.Equal(t, "TCP", config.FrontendPorts[2].Protocol)
	assert.Equal(t, int32(8443), config.BackendPorts[2].Port)
}

func TestExtractInboundConfigFromService_NoTargetPort(t *testing.T) {
	service := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-service",
			Namespace: "default",
		},
		Spec: v1.ServiceSpec{
			Ports: []v1.ServicePort{
				{
					Name:     "http",
					Protocol: v1.ProtocolTCP,
					Port:     80,
					// TargetPort not specified
				},
			},
		},
	}

	config := ExtractInboundConfigFromService(service)
	assert.NotNil(t, config)

	// When TargetPort is not specified, backend port should equal frontend port
	assert.Equal(t, int32(80), config.FrontendPorts[0].Port)
	assert.Equal(t, int32(80), config.BackendPorts[0].Port)
}

func TestExtractInboundConfigFromService_NamedTargetPort(t *testing.T) {
	service := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-service",
			Namespace: "default",
		},
		Spec: v1.ServiceSpec{
			Ports: []v1.ServicePort{
				{
					Name:       "http",
					Protocol:   v1.ProtocolTCP,
					Port:       80,
					TargetPort: intstr.FromString("http-port"), // Named port
				},
			},
		},
	}

	config := ExtractInboundConfigFromService(service)
	assert.NotNil(t, config)
	assert.Len(t, config.FrontendPorts, 1)
	assert.Len(t, config.BackendPorts, 1)

	assert.Equal(t, int32(80), config.FrontendPorts[0].Port)
	assert.Equal(t, config.FrontendPorts[0].Port, config.BackendPorts[0].Port)
}

func TestExtractInboundConfigFromService_EmptyProtocol(t *testing.T) {
	service := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-service",
			Namespace: "default",
		},
		Spec: v1.ServiceSpec{
			Ports: []v1.ServicePort{
				{
					Name: "http",
					Port: 80,
					// Protocol not specified
				},
			},
		},
	}

	config := ExtractInboundConfigFromService(service)
	assert.NotNil(t, config)

	// Default protocol should be TCP
	assert.Equal(t, "TCP", config.FrontendPorts[0].Protocol)
	assert.Equal(t, "TCP", config.BackendPorts[0].Protocol)
}

func TestBuildInboundServiceResources_WithConfig(t *testing.T) {
	config := &InboundConfig{
		FrontendPorts: []PortMapping{
			{Port: 80, Protocol: "TCP"},
			{Port: 443, Protocol: "TCP"},
		},
		BackendPorts: []PortMapping{
			{Port: 8080, Protocol: "TCP"},
			{Port: 8443, Protocol: "TCP"},
		},
	}

	dtConfig := Config{
		SubscriptionID:                "test-sub",
		NetworkResourceSubscriptionID: "network-sub",
		ResourceGroup:                 "test-rg",
		Location:                      "eastus",
		ServiceGatewayResourceName:    "test-sgw",
	}

	pip, lb, servicesDTO, err := buildInboundServiceResources("service-uid-123-lb", config, dtConfig)
	assert.NoError(t, err)

	// Verify PIP
	assert.NotNil(t, pip.Name)
	assert.Equal(t, "service-uid-123-lb-pip", *pip.Name)
	assert.Equal(t, map[string]*string{"k8s-azure-ccm-managed": ptr.To("true")}, pip.Tags)
	assert.Empty(t, lb.Tags)
	assert.Contains(t, *pip.ID, "/subscriptions/network-sub/")
	assert.Equal(t, armnetwork.PublicIPAddressSKUNameStandardV2, *pip.SKU.Name)
	assert.Equal(t, "eastus", *pip.Location)

	// Verify LoadBalancer
	assert.NotNil(t, lb.Name)
	assert.Equal(t, "service-uid-123-lb", *lb.Name)
	assert.Contains(t, *lb.ID, "/subscriptions/network-sub/")
	assert.Equal(t, "Service", string(*lb.SKU.Name))
	assert.Equal(t, "eastus", *lb.Location)

	// Verify backend pool
	assert.Len(t, lb.Properties.BackendAddressPools, 1)
	assert.Equal(t, "service-uid-123-lb", *lb.Properties.BackendAddressPools[0].Name)

	// Verify LB rules
	assert.Len(t, lb.Properties.LoadBalancingRules, 2)

	// Rule 1: port 80 -> 8080
	rule1 := lb.Properties.LoadBalancingRules[0]
	assert.Equal(t, "rule-tcp-80", *rule1.Name)
	assert.Equal(t, armnetwork.TransportProtocolTCP, *rule1.Properties.Protocol)
	assert.Equal(t, int32(80), *rule1.Properties.FrontendPort)
	assert.Equal(t, int32(8080), *rule1.Properties.BackendPort)
	assert.False(t, *rule1.Properties.EnableFloatingIP)

	// Rule 2: port 443 -> 8443
	rule2 := lb.Properties.LoadBalancingRules[1]
	assert.Equal(t, "rule-tcp-443", *rule2.Name)
	assert.Equal(t, int32(443), *rule2.Properties.FrontendPort)
	assert.Equal(t, int32(8443), *rule2.Properties.BackendPort)

	// Verify ServicesDTO
	assert.Len(t, servicesDTO.Services, 1)
	assert.Contains(t, servicesDTO.Services[0].LoadBalancerBackendPools[0].ID, "/subscriptions/network-sub/")
	assert.Contains(t, servicesDTO.Services[0].Service, "service-uid-123-lb")
	assert.Equal(t, Inbound, servicesDTO.Services[0].ServiceType)
}

const testPrefixID = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPPrefixes/prefix"

func TestPublicIPPrefixID_FollowsTheServiceFamily(t *testing.T) {
	svc := func(family v1.IPFamily, annotations map[string]string) *v1.Service {
		return &v1.Service{
			ObjectMeta: metav1.ObjectMeta{Annotations: annotations},
			Spec:       v1.ServiceSpec{IPFamilies: []v1.IPFamily{family}},
		}
	}
	both := map[string]string{
		consts.ServiceAnnotationPIPPrefixIDDualStack[false]: "v4-prefix",
		consts.ServiceAnnotationPIPPrefixIDDualStack[true]:  "v6-prefix",
	}
	assert.Equal(t, "v4-prefix", publicIPPrefixID(svc(v1.IPv4Protocol, both)))
	assert.Equal(t, "v6-prefix", publicIPPrefixID(svc(v1.IPv6Protocol, both)))
	assert.Equal(t, "v4-prefix", publicIPPrefixID(svc(v1.IPv6Protocol, map[string]string{
		consts.ServiceAnnotationPIPPrefixIDDualStack[false]: "v4-prefix",
	})), "an IPv6 Service falls back to the plain annotation")
	assert.Empty(t, publicIPPrefixID(svc(v1.IPv4Protocol, map[string]string{
		consts.ServiceAnnotationPIPPrefixIDDualStack[true]: "v6-prefix",
	})))
}

func TestBuildInboundServiceResources_PublicIPSettings(t *testing.T) {
	config := &InboundConfig{
		FrontendPorts: []PortMapping{{Port: 80, Protocol: "TCP"}},
		BackendPorts:  []PortMapping{{Port: 8080, Protocol: "TCP"}},
		PIPTags:       map[string]string{"team": "a"},
		IPTags:        map[string]string{"RoutingPreference": "Internet"},
		DNSLabel:      ptr.To("app"),
	}

	pip, _, _, err := buildInboundServiceResources("svc-uid-lb", config, testConfig())
	assert.NoError(t, err)
	assert.Equal(t, map[string]*string{
		"team":                             ptr.To("a"),
		consts.ServiceGatewayManagedTagKey: ptr.To(consts.ServiceGatewayManagedTagValue),
	}, pip.Tags)
	assert.Equal(t, []*armnetwork.IPTag{{IPTagType: ptr.To("RoutingPreference"), Tag: ptr.To("Internet")}}, pip.Properties.IPTags)
	assert.Equal(t, "app", *pip.Properties.DNSSettings.DomainNameLabel)
	assert.Nil(t, pip.Properties.PublicIPPrefix)

	config.IPTags, config.DNSLabel, config.PIPPrefixID = nil, ptr.To(""), testPrefixID
	pip, _, _, err = buildInboundServiceResources("svc-uid-lb", config, testConfig())
	assert.NoError(t, err)
	assert.Nil(t, pip.Properties.IPTags)
	assert.Nil(t, pip.Properties.DNSSettings)
	assert.True(t, ownsPublicIP(&pip))
	assert.Equal(t, testPrefixID, *pip.Properties.PublicIPPrefix.ID)
}

func TestAdmitInboundService_PublicIPSettings(t *testing.T) {
	svc := newInboundService("service-uid")
	svc.Annotations = map[string]string{
		consts.ServiceAnnotationAzurePIPTags:      "team = a",
		consts.ServiceAnnotationIPTagsForPublicIP: "RoutingPreference=Internet",
		consts.ServiceAnnotationDNSLabelName:      " app ",
		consts.ServiceAnnotationAllowedIPRanges:   "10.0.0.0/8",
	}
	config, err := AdmitInboundService(svc)
	if !assert.NoError(t, err) || !assert.NotNil(t, config) {
		return
	}
	assert.Equal(t, map[string]string{"team": "a"}, config.PIPTags)
	assert.Equal(t, map[string]string{"RoutingPreference": "Internet"}, config.IPTags)
	assert.Equal(t, ptr.To("app"), config.DNSLabel)
	if assert.Len(t, config.AllowedIPRanges, 1) {
		assert.Equal(t, "10.0.0.0/8", config.AllowedIPRanges[0].String())
	}

	svc.Annotations = map[string]string{consts.ServiceAnnotationIPTagsForPublicIP: ""}
	config, err = AdmitInboundService(svc)
	if assert.NoError(t, err) && assert.NotNil(t, config) {
		assert.Equal(t, map[string]string{}, config.IPTags)
		assert.Nil(t, config.DNSLabel)
		assert.Nil(t, config.PIPTags)
	}
}

func TestBuildInboundServiceResources_NilConfig(t *testing.T) {
	dtConfig := Config{
		SubscriptionID:             "test-sub",
		ResourceGroup:              "test-rg",
		Location:                   "eastus",
		ServiceGatewayResourceName: "test-sgw",
	}

	pip, lb, servicesDTO, err := buildInboundServiceResources("service-uid-123-lb", nil, dtConfig)
	assert.NoError(t, err)

	// Should still create LB, just without rules
	assert.NotNil(t, lb.Name)
	assert.Equal(t, "service-uid-123-lb", *lb.Name)

	// Should have backend pool but no rules
	assert.Len(t, lb.Properties.BackendAddressPools, 1)
	assert.Empty(t, lb.Properties.LoadBalancingRules)

	// PIP should still be created
	assert.NotNil(t, pip.Name)
	assert.Equal(t, map[string]*string{"k8s-azure-ccm-managed": ptr.To("true")}, pip.Tags)
	assert.Empty(t, lb.Tags)

	// ServicesDTO should still be valid
	assert.Len(t, servicesDTO.Services, 1)
	assert.Equal(t, Inbound, servicesDTO.Services[0].ServiceType)
}

func TestBuildInboundServiceResources_UDPProtocol(t *testing.T) {
	config := &InboundConfig{
		FrontendPorts: []PortMapping{
			{Port: 53, Protocol: "UDP"},
		},
		BackendPorts: []PortMapping{
			{Port: 5353, Protocol: "UDP"},
		},
	}

	dtConfig := Config{
		SubscriptionID:             "test-sub",
		ResourceGroup:              "test-rg",
		Location:                   "westus",
		ServiceGatewayResourceName: "test-sgw",
	}

	_, lb, _, err := buildInboundServiceResources("service-uid-udp", config, dtConfig)
	assert.NoError(t, err)

	// Verify UDP rule
	assert.Len(t, lb.Properties.LoadBalancingRules, 1)
	rule := lb.Properties.LoadBalancingRules[0]
	assert.Equal(t, "rule-udp-53", *rule.Name)
	assert.Equal(t, armnetwork.TransportProtocolUDP, *rule.Properties.Protocol)
	assert.Equal(t, int32(53), *rule.Properties.FrontendPort)
	assert.Nil(t, rule.Properties.EnableTCPReset)
	assert.Equal(t, int32(5353), *rule.Properties.BackendPort)
}

func TestBuildOutboundServiceResources_Basic(t *testing.T) {
	dtConfig := Config{
		SubscriptionID:                "test-sub",
		NetworkResourceSubscriptionID: "network-sub",
		ResourceGroup:                 "test-rg",
		Location:                      "centralus",
		ServiceGatewayResourceName:    "test-sgw",
	}

	pips, natGw, servicesDTO := buildOutboundServiceResources("egress-uid-456-natgw", nil, dtConfig)
	pip := pips[0]

	// Verify PIP
	assert.NotNil(t, pip.Name)
	assert.Equal(t, "egress-uid-456-natgw-pip", *pip.Name)
	assert.Contains(t, *pip.ID, "/subscriptions/network-sub/")
	assert.Equal(t, armnetwork.PublicIPAddressSKUNameStandardV2, *pip.SKU.Name)
	assert.Equal(t, "centralus", *pip.Location)

	// Verify NAT Gateway
	assert.NotNil(t, natGw.Name)
	assert.Equal(t, "egress-uid-456-natgw", *natGw.Name)
	assert.Contains(t, *natGw.ID, "/subscriptions/network-sub/")
	assert.Equal(t, armnetwork.NatGatewaySKUNameStandardV2, *natGw.SKU.Name)
	assert.Equal(t, "centralus", *natGw.Location)

	// Verify NAT Gateway has ServiceGateway reference
	assert.NotNil(t, natGw.Properties.ServiceGateway)
	assert.Equal(t, dtConfig.ServiceGatewayResourceID(), *natGw.Properties.ServiceGateway.ID)

	// Verify NAT Gateway has PIP reference
	assert.Len(t, natGw.Properties.PublicIPAddresses, 1)
	assert.Contains(t, *natGw.Properties.PublicIPAddresses[0].ID, "egress-uid-456-natgw-pip")

	expectedTags := map[string]*string{"k8s-azure-ccm-managed": ptr.To("true")}
	assert.Equal(t, expectedTags, natGw.Tags)
	assert.Equal(t, expectedTags, pip.Tags)

	// Verify ServicesDTO
	assert.Len(t, servicesDTO.Services, 1)
	assert.Contains(t, servicesDTO.Services[0].PublicNatGateway.ID, "/subscriptions/network-sub/")
	assert.Contains(t, servicesDTO.Services[0].Service, "egress-uid-456-natgw")
	assert.Equal(t, Outbound, servicesDTO.Services[0].ServiceType)
}

func TestBuildInboundServiceResources_BackendPoolNaming(t *testing.T) {
	config := &InboundConfig{
		FrontendPorts: []PortMapping{{Port: 80, Protocol: "TCP"}},
		BackendPorts:  []PortMapping{{Port: 8080, Protocol: "TCP"}},
	}

	dtConfig := Config{
		SubscriptionID:             "test-sub",
		ResourceGroup:              "test-rg",
		Location:                   "eastus",
		ServiceGatewayResourceName: "test-sgw",
	}

	_, lb, _, err := buildInboundServiceResources("my-service-uid", config, dtConfig)
	assert.NoError(t, err)

	// Backend pool name must match serviceUID for SLB mode
	assert.Len(t, lb.Properties.BackendAddressPools, 1)
	backendPool := lb.Properties.BackendAddressPools[0]
	assert.Equal(t, "my-service-uid", *backendPool.Name)

	// LB rule should reference the correct backend pool
	rule := lb.Properties.LoadBalancingRules[0]
	assert.Contains(t, *rule.Properties.BackendAddressPool.ID, "my-service-uid")
}

func TestBuildInboundServiceResources_NoProbesForPodIPBackend(t *testing.T) {
	config := &InboundConfig{
		FrontendPorts: []PortMapping{{Port: 80, Protocol: "TCP"}},
		BackendPorts:  []PortMapping{{Port: 8080, Protocol: "TCP"}},
	}

	dtConfig := Config{
		SubscriptionID:             "test-sub",
		ResourceGroup:              "test-rg",
		Location:                   "eastus",
		ServiceGatewayResourceName: "test-sgw",
	}

	_, lb, _, err := buildInboundServiceResources("service-uid", config, dtConfig)
	assert.NoError(t, err)

	// For PodIP backend pools, no health probes should be created
	assert.Empty(t, lb.Properties.Probes)

	// LB rules should have no probe reference
	rule := lb.Properties.LoadBalancingRules[0]
	assert.Nil(t, rule.Properties.Probe)
}

func TestBuildInboundServiceResources_ResourceIDs(t *testing.T) {
	config := &InboundConfig{
		FrontendPorts: []PortMapping{{Port: 80, Protocol: "TCP"}},
		BackendPorts:  []PortMapping{{Port: 8080, Protocol: "TCP"}},
	}

	dtConfig := Config{
		SubscriptionID:             "sub-123",
		ResourceGroup:              "rg-456",
		Location:                   "eastus",
		ServiceGatewayResourceName: "sgw-789",
	}

	pip, lb, _, err := buildInboundServiceResources("svc-abc", config, dtConfig)
	assert.NoError(t, err)

	// Verify PIP ID format
	expectedPIPID := "/subscriptions/sub-123/resourceGroups/rg-456/providers/Microsoft.Network/publicIPAddresses/svc-abc-pip"
	assert.Equal(t, expectedPIPID, *pip.ID)

	// Verify LB references PIP correctly
	frontendConfig := lb.Properties.FrontendIPConfigurations[0]
	assert.Equal(t, expectedPIPID, *frontendConfig.Properties.PublicIPAddress.ID)

	// Verify backend pool ID reference in rule
	rule := lb.Properties.LoadBalancingRules[0]
	expectedBackendPoolID := "/subscriptions/sub-123/resourceGroups/rg-456/providers/Microsoft.Network/loadBalancers/svc-abc/backendAddressPools/svc-abc"
	assert.Equal(t, expectedBackendPoolID, *rule.Properties.BackendAddressPool.ID)
}

func TestBuildInboundServiceResources_LowercaseUDP(t *testing.T) {
	config := &InboundConfig{
		FrontendPorts: []PortMapping{{Port: 53, Protocol: "udp"}},
		BackendPorts:  []PortMapping{{Port: 5353, Protocol: "udp"}},
	}
	dtConfig := Config{SubscriptionID: "sub", ResourceGroup: "rg", Location: "westus"}

	_, lb, _, err := buildInboundServiceResources("svc", config, dtConfig)
	assert.NoError(t, err)
	assert.Len(t, lb.Properties.LoadBalancingRules, 1)
	assert.Equal(t, armnetwork.TransportProtocolUDP, *lb.Properties.LoadBalancingRules[0].Properties.Protocol)
}

func TestBuildInboundServiceResources_UnsupportedProtocolErrors(t *testing.T) {
	config := &InboundConfig{
		FrontendPorts: []PortMapping{{Port: 53, Protocol: "SCTP"}},
	}
	dtConfig := Config{SubscriptionID: "sub", ResourceGroup: "rg", Location: "westus"}

	_, _, _, err := buildInboundServiceResources("svc", config, dtConfig)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported protocol")
}

func TestBuildInboundServiceResources_PortOutOfRangeErrors(t *testing.T) {
	config := &InboundConfig{
		FrontendPorts: []PortMapping{{Port: 65535, Protocol: "TCP"}},
	}
	dtConfig := Config{SubscriptionID: "sub", ResourceGroup: "rg", Location: "westus"}

	_, _, _, err := buildInboundServiceResources("svc", config, dtConfig)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "out of range")
}

func TestBuildInboundServiceResources_TCPHasResetEnabled(t *testing.T) {
	config := &InboundConfig{
		FrontendPorts: []PortMapping{{Port: 80, Protocol: "TCP"}},
		BackendPorts:  []PortMapping{{Port: 8080, Protocol: "TCP"}},
	}
	dtConfig := Config{SubscriptionID: "sub", ResourceGroup: "rg", Location: "westus"}

	_, lb, _, err := buildInboundServiceResources("svc", config, dtConfig)
	assert.NoError(t, err)
	assert.Len(t, lb.Properties.LoadBalancingRules, 1)
	if assert.NotNil(t, lb.Properties.LoadBalancingRules[0].Properties.EnableTCPReset) {
		assert.True(t, *lb.Properties.LoadBalancingRules[0].Properties.EnableTCPReset)
	}
}

func TestBuildInboundServiceResources_BackendPortMaxIsValid(t *testing.T) {
	config := &InboundConfig{
		FrontendPorts: []PortMapping{{Port: 80, Protocol: "TCP"}},
		BackendPorts:  []PortMapping{{Port: 65535, Protocol: "TCP"}},
	}
	dtConfig := Config{SubscriptionID: "sub", ResourceGroup: "rg", Location: "westus"}

	_, lb, _, err := buildInboundServiceResources("svc", config, dtConfig)
	assert.NoError(t, err)
	if assert.Len(t, lb.Properties.LoadBalancingRules, 1) {
		assert.Equal(t, int32(65535), *lb.Properties.LoadBalancingRules[0].Properties.BackendPort)
	}
}

func TestBuildInboundServiceResources_BackendPortOutOfRangeErrors(t *testing.T) {
	config := &InboundConfig{
		FrontendPorts: []PortMapping{{Port: 80, Protocol: "TCP"}},
		BackendPorts:  []PortMapping{{Port: 65536, Protocol: "TCP"}},
	}
	dtConfig := Config{SubscriptionID: "sub", ResourceGroup: "rg", Location: "westus"}

	_, _, _, err := buildInboundServiceResources("svc", config, dtConfig)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "backend port")
}

func TestBuildInboundServiceResources_AppliesIdleTimeout(t *testing.T) {
	idle := int32(30)
	config := &InboundConfig{
		FrontendPorts:      []PortMapping{{Port: 80, Protocol: "TCP"}},
		BackendPorts:       []PortMapping{{Port: 8080, Protocol: "TCP"}},
		IdleTimeoutMinutes: &idle,
	}
	dtConfig := Config{SubscriptionID: "sub", ResourceGroup: "rg", Location: "westus"}

	_, lb, _, err := buildInboundServiceResources("svc", config, dtConfig)
	assert.NoError(t, err)
	assert.Len(t, lb.Properties.LoadBalancingRules, 1)
	assert.Equal(t, int32(30), *lb.Properties.LoadBalancingRules[0].Properties.IdleTimeoutInMinutes)
}

func TestBuildInboundServiceResources_IdleTimeoutOutOfRangeErrors(t *testing.T) {
	idle := int32(99)
	config := &InboundConfig{
		FrontendPorts:      []PortMapping{{Port: 80, Protocol: "TCP"}},
		IdleTimeoutMinutes: &idle,
	}
	dtConfig := Config{SubscriptionID: "sub", ResourceGroup: "rg", Location: "westus"}

	_, _, _, err := buildInboundServiceResources("svc", config, dtConfig)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "idle timeout")
}

func TestBuildInboundResourceNames(t *testing.T) {
	lbName, pipName, backendPoolName := buildInboundResourceNames("uid")
	assert.Equal(t, "uid", lbName)
	assert.Equal(t, "uid-pip", pipName)
	assert.Equal(t, "uid", backendPoolName)
}

func TestBuildOutboundResourceNames(t *testing.T) {
	natGatewayName, pipName := buildOutboundResourceNames("uid")
	assert.Equal(t, "uid", natGatewayName)
	assert.Equal(t, "uid-pip", pipName)
}

func TestBuildServiceGatewayRemovalDTO(t *testing.T) {
	dtConfig := Config{SubscriptionID: "sub", ResourceGroup: "rg"}

	t.Run("inbound removal", func(t *testing.T) {
		dto := buildServiceGatewayRemovalDTO("uid", true, dtConfig)
		assert.Equal(t, PartialUpdate, dto.Action)
		if assert.Len(t, dto.Services, 1) {
			assert.Equal(t, "uid", dto.Services[0].Service)
			assert.Equal(t, Inbound, dto.Services[0].ServiceType)
			assert.True(t, dto.Services[0].IsDelete)
		}
	})

	t.Run("outbound removal", func(t *testing.T) {
		dto := buildServiceGatewayRemovalDTO("uid", false, dtConfig)
		assert.Equal(t, PartialUpdate, dto.Action)
		if assert.Len(t, dto.Services, 1) {
			assert.Equal(t, "uid", dto.Services[0].Service)
			assert.Equal(t, Outbound, dto.Services[0].ServiceType)
			assert.True(t, dto.Services[0].IsDelete)
		}
	})
}

// newIgnoreCaseSetFromSlice is used by the service updater and resource builders, so its
// coverage stays here.
func TestNewIgnoreCaseSetFromSlice_Empty(t *testing.T) {
	set := newIgnoreCaseSetFromSlice([]string{})
	assert.NotNil(t, set)
	assert.Equal(t, 0, set.Len())
}

func TestNewIgnoreCaseSetFromSlice_WithItems(t *testing.T) {
	items := []string{"service1", "service2", "SERVICE3"}
	set := newIgnoreCaseSetFromSlice(items)

	assert.Equal(t, 3, set.Len())
	assert.True(t, set.Has("service1"))
	assert.True(t, set.Has("service2"))
	assert.True(t, set.Has("service3")) // Case insensitive
	assert.True(t, set.Has("SERVICE3"))
}

// TestBuildInboundServiceResources_IPFamilies verifies that the Public IP version follows the
// Service IP family, and that dual-stack (unsupported for PodIP backend pools) is rejected.
func TestBuildInboundServiceResources_IPFamilies(t *testing.T) {
	build := func(fams ...v1.IPFamily) (armnetwork.PublicIPAddress, error) {
		cfg := ExtractInboundConfigFromService(&v1.Service{Spec: v1.ServiceSpec{
			IPFamilies: fams,
			Ports:      []v1.ServicePort{{Port: 80, Protocol: v1.ProtocolTCP, TargetPort: intstr.FromInt(80)}},
		}})
		pip, _, _, err := buildInboundServiceResources("svc", cfg, testConfig())
		return pip, err
	}

	pip4, err := build(v1.IPv4Protocol)
	assert.NoError(t, err)
	assert.Equal(t, armnetwork.IPVersionIPv4, *pip4.Properties.PublicIPAddressVersion)

	pip6, err := build(v1.IPv6Protocol)
	assert.NoError(t, err)
	assert.Equal(t, armnetwork.IPVersionIPv6, *pip6.Properties.PublicIPAddressVersion)

	_, err = build(v1.IPv4Protocol, v1.IPv6Protocol)
	assert.Error(t, err, "dual-stack services must be rejected for PodIP backend pools")
}

// TestExtractInboundConfigFromService_NamedTargetPortRecorded verifies that a named (string)
// targetPort is recorded so it can be rejected rather than silently mapped to the Service port.
func TestExtractInboundConfigFromService_NamedTargetPortRecorded(t *testing.T) {
	cfg := ExtractInboundConfigFromService(&v1.Service{Spec: v1.ServiceSpec{
		Ports: []v1.ServicePort{{Port: 80, Protocol: v1.ProtocolTCP, TargetPort: intstr.FromString("http")}},
	}})
	assert.Equal(t, []string{"http"}, cfg.NamedTargetPorts)
}

// TestBuildInboundServiceResources_NamedTargetPortRejected verifies that a named targetPort,
// which cannot be resolved to a PodIP backend port, is rejected at build time.
func TestBuildInboundServiceResources_NamedTargetPortRejected(t *testing.T) {
	cfg := ExtractInboundConfigFromService(&v1.Service{Spec: v1.ServiceSpec{
		Ports: []v1.ServicePort{{Port: 80, Protocol: v1.ProtocolTCP, TargetPort: intstr.FromString("http")}},
	}})
	_, _, _, err := buildInboundServiceResources("svc", cfg, testConfig())
	assert.Error(t, err, "a named targetPort must be rejected for PodIP backend pools")
}

// Two service ports that resolve to the same protocol + backend port collide on the shared
// PodIP backend pool (floating IP is always disabled), which Azure rejects with
// RulesUseSameBackendPortProtocolAndPool. The build must fail terminally rather than emit an
// LB the Azure PUT can never accept.
func TestBuildInboundServiceResources_DuplicateBackendPortRejected(t *testing.T) {
	cfg := ExtractInboundConfigFromService(&v1.Service{Spec: v1.ServiceSpec{
		Ports: []v1.ServicePort{
			{Port: 80, Protocol: v1.ProtocolTCP, TargetPort: intstr.FromInt(8080)},
			{Port: 443, Protocol: v1.ProtocolTCP, TargetPort: intstr.FromInt(8080)},
		},
	}})
	_, _, _, err := buildInboundServiceResources("svc", cfg, testConfig())
	assert.Error(t, err, "two ports sharing a backend port and protocol must be rejected")
	assert.Contains(t, err.Error(), "RulesUseSameBackendPortProtocolAndPool")
}

// Distinct backend ports (or differing protocol) are a valid multi-port LB and must build two
// rules without error. This is the shape the add/remove e2e exercises.
func TestBuildInboundServiceResources_DistinctBackendPortsAllowed(t *testing.T) {
	cfg := ExtractInboundConfigFromService(&v1.Service{Spec: v1.ServiceSpec{
		Ports: []v1.ServicePort{
			{Port: 80, Protocol: v1.ProtocolTCP, TargetPort: intstr.FromInt(8080)},
			{Port: 443, Protocol: v1.ProtocolTCP, TargetPort: intstr.FromInt(8443)},
		},
	}})
	_, lb, _, err := buildInboundServiceResources("svc", cfg, testConfig())
	assert.NoError(t, err, "distinct backend ports must build a valid multi-rule LB")
	assert.Len(t, lb.Properties.LoadBalancingRules, 2)
}

// Same backend port but different protocol (TCP vs UDP) does not collide: Azure scopes the
// constraint per protocol, so this must build two rules.
func TestBuildInboundServiceResources_SameBackendPortDifferentProtocolAllowed(t *testing.T) {
	cfg := &InboundConfig{
		FrontendPorts: []PortMapping{
			{Port: 80, Protocol: "TCP"},
			{Port: 80, Protocol: "UDP"},
		},
		BackendPorts: []PortMapping{
			{Port: 8080, Protocol: "TCP"},
			{Port: 8080, Protocol: "UDP"},
		},
	}
	_, lb, _, err := buildInboundServiceResources("svc", cfg, testConfig())
	assert.NoError(t, err, "same backend port over different protocols must be allowed")
	assert.Len(t, lb.Properties.LoadBalancingRules, 2)
}

func TestIsValidEgressIdentity(t *testing.T) {
	valid := []string{
		"egress-gateway-a",
		"tenant-a-egress",
		"my_egress.gw-1",
		"a",
		"e0",
		strings.Repeat("a", maxEgressIdentityLength),
	}
	for _, n := range valid {
		assert.True(t, IsValidEgressIdentity(n), "expected %q to be a valid egress identity", n)
	}

	invalid := []string{
		"",                 // empty
		"../hijacked-nat",  // path traversal
		"egress/gateway",   // slash
		"-leading-hyphen",  // must start with an alphanumeric
		".leading-dot",     // must start with an alphanumeric
		"trailing-dot.",    // must end with an alphanumeric or underscore
		"trailing-hyphen-", // must end with an alphanumeric or underscore
		"has space",        // whitespace
		"UPPER",            // callers lowercase first; raw uppercase is rejected
		strings.Repeat("a", maxEgressIdentityLength+1),
		strings.Repeat("a", 81), // too long
	}
	for _, n := range invalid {
		assert.False(t, IsValidEgressIdentity(n), "expected %q to be an invalid egress identity", n)
	}

	// A max-length egress identity must yield BOTH Public IP names within Azure's 80-char limit.
	for _, pipName := range OutboundPublicIPNames(outboundServiceName(strings.Repeat("a", maxEgressIdentityLength))) {
		assert.LessOrEqual(t, len(pipName), 80,
			"PIP name %q derived from a max-length egress identity must fit Azure's 80-char publicIPAddresses limit", pipName)
	}
}

func TestExtractInboundConfigFromService_ExtractsIdleTimeout(t *testing.T) {
	newService := func(annotations map[string]string) *v1.Service {
		return &v1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "test-service", Namespace: "default", Annotations: annotations},
			Spec: v1.ServiceSpec{
				Ports: []v1.ServicePort{
					{Name: "http", Protocol: v1.ProtocolTCP, Port: 80, TargetPort: intstr.FromInt(8080)},
				},
			},
		}
	}

	// buildInboundServiceResources programs IdleTimeoutInMinutes from this field, so leaving it
	// unset makes the annotation inert and the Service silently keeps the Azure default.
	t.Run("annotation reaches the config", func(t *testing.T) {
		config := ExtractInboundConfigFromService(newService(
			map[string]string{consts.ServiceAnnotationLoadBalancerIdleTimeout: "30"}))
		if assert.NotNil(t, config) {
			assert.Equal(t, int32(30), ptr.Deref(config.IdleTimeoutMinutes, 0))
			assert.Nil(t, config.InvalidIdleTimeout)
			assert.NoError(t, ValidateInboundConfig(config))
		}
	})

	t.Run("absent annotation leaves the builder default in place", func(t *testing.T) {
		config := ExtractInboundConfigFromService(newService(nil))
		if assert.NotNil(t, config) {
			assert.Nil(t, config.IdleTimeoutMinutes)
			assert.NoError(t, ValidateInboundConfig(config))
		}
	})

	// An unusable value must be rejected with a reason rather than silently falling back to the
	// default, which would report a timeout the Service is not running with.
	for _, value := range []string{"0", "3", "101", "not-a-number"} {
		t.Run("invalid value "+value+" is rejected", func(t *testing.T) {
			config := ExtractInboundConfigFromService(newService(
				map[string]string{consts.ServiceAnnotationLoadBalancerIdleTimeout: value}))
			if !assert.NotNil(t, config) {
				return
			}
			assert.Nil(t, config.IdleTimeoutMinutes)
			err := ValidateInboundConfig(config)
			var validationErr *InboundConfigValidationError
			if assert.ErrorAs(t, err, &validationErr) {
				assert.Equal(t, "InvalidIdleTimeout", validationErr.Reason)
			}
		})
	}
}

// Reject settings the PodIP data path cannot honour rather than silently ignoring them.
func TestAdmitInboundService_RejectsUnimplementedSpecFields(t *testing.T) {
	base := func() *v1.Service {
		return &v1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns", UID: "abc"},
			Spec: v1.ServiceSpec{
				Type:  v1.ServiceTypeLoadBalancer,
				Ports: []v1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(8080), Protocol: v1.ProtocolTCP}},
			},
		}
	}

	for _, tc := range []struct {
		name   string
		mutate func(*v1.Service)
		reason string
	}{
		{"sessionAffinity ClientIP", func(s *v1.Service) { s.Spec.SessionAffinity = v1.ServiceAffinityClientIP }, "UnsupportedSessionAffinity"},
		{"Private Link Service", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationPLSCreation: "True"}
		}, "UnsupportedPrivateLinkService"},
		{"loadBalancerIP that is not an address", func(s *v1.Service) { s.Spec.LoadBalancerIP = "not-an-ip" }, "InvalidLoadBalancerIP"},
		{"IPv6 loadBalancerIP on an IPv4 Service", func(s *v1.Service) { s.Spec.LoadBalancerIP = "2001:db8::1" }, "InvalidLoadBalancerIP"},
		{"loadBalancerSourceRanges", func(s *v1.Service) { s.Spec.LoadBalancerSourceRanges = []string{"203.0.113.0/24"} }, "UnsupportedAccessRestriction"},
		{"source ranges mixing allow-all with a restriction", func(s *v1.Service) {
			s.Spec.LoadBalancerSourceRanges = []string{"::/0", "203.0.113.0/24"}
		}, "UnsupportedAccessRestriction"},
		{"IPv6 allow-all on an IPv4 Service", func(s *v1.Service) { s.Spec.LoadBalancerSourceRanges = []string{"::/0"} }, "UnsupportedAccessRestriction"},
		{"unmasked /0", func(s *v1.Service) { s.Spec.LoadBalancerSourceRanges = []string{"10.0.0.0/0"} }, "UnsupportedAccessRestriction"},
		{"source ranges annotation", func(s *v1.Service) {
			s.Annotations = map[string]string{v1.AnnotationLoadBalancerSourceRangesKey: "203.0.113.0/24"}
		}, "UnsupportedAccessRestriction"},
		{"restrictive annotation next to an allow-all spec", func(s *v1.Service) {
			s.Spec.LoadBalancerSourceRanges = []string{"0.0.0.0/0"}
			s.Annotations = map[string]string{v1.AnnotationLoadBalancerSourceRangesKey: "203.0.113.0/24"}
		}, "UnsupportedAccessRestriction"},
		{"empty source ranges annotation", func(s *v1.Service) {
			s.Annotations = map[string]string{v1.AnnotationLoadBalancerSourceRangesKey: ""}
		}, "UnsupportedAccessRestriction"},
		{"unparsable source range", func(s *v1.Service) {
			s.Annotations = map[string]string{v1.AnnotationLoadBalancerSourceRangesKey: "not-a-range"}
		}, "UnsupportedAccessRestriction"},
		{"NIC allow-all does not override a legacy restriction", func(s *v1.Service) {
			s.Annotations = map[string]string{
				v1.AnnotationLoadBalancerSourceRangesKey: "10.0.0.0/8",
				consts.ServiceAnnotationAllowedIPRanges:  "0.0.0.0/0",
			}
		}, "UnsupportedAccessRestriction"},
		{"deny all except source ranges", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationDenyAllExceptLoadBalancerSourceRanges: "true"}
		}, "UnsupportedAccessRestriction"},
		{"allowed service tags", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationAllowedServiceTags: "AzureCloud"}
		}, "UnsupportedAccessRestriction"},
		{"port without a load-balancing rule", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.BuildAnnotationKeyForPort(80, consts.PortAnnotationNoLBRule): "true"}
		}, "UnsupportedAccessRestriction"},
		{"IPv4 address annotation that is not an address", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationLoadBalancerIPDualStack[false]: "203.0.113"}
		}, "InvalidLoadBalancerIP"},
		{"IPv4 address on an IPv6 Service", func(s *v1.Service) {
			s.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol}
			s.Annotations = map[string]string{consts.ServiceAnnotationLoadBalancerIPDualStack[true]: "203.0.113.10"}
		}, "InvalidLoadBalancerIP"},
		{"PIP name and address", func(s *v1.Service) {
			s.Spec.LoadBalancerIP = "203.0.113.10"
			s.Annotations = map[string]string{consts.ServiceAnnotationPIPNameDualStack[false]: "my-pip"}
		}, "ConflictingPublicIPSettings"},
		{"address annotation for the wrong family", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationLoadBalancerIPDualStack[true]: "2001:db8::1"}
		}, "UnsupportedAnnotations"},
		{"name and prefix", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationPIPNameDualStack[false]: "mine", consts.ServiceAnnotationPIPPrefixIDDualStack[false]: testPrefixID}
		}, "ConflictingPublicIPSettings"},
		{"resource ID instead of name", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationPIPNameDualStack[false]: "rg/mine"}
		}, "InvalidPublicIPName"},
		{"invalid group", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationLoadBalancerResourceGroup: "bad/group", consts.ServiceAnnotationPIPNameDualStack[false]: "mine"}
		}, "ConflictingPublicIPSettings"},
		{"address and PIP prefix", func(s *v1.Service) {
			s.Annotations = map[string]string{
				consts.ServiceAnnotationLoadBalancerIPDualStack[false]: "203.0.113.10",
				consts.ServiceAnnotationPIPPrefixIDDualStack[false]:    testPrefixID,
			}
		}, "ConflictingPublicIPSettings"},
		{"malformed PIP prefix", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationPIPPrefixIDDualStack[false]: "/subscriptions/s/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/p"}
		}, "InvalidPublicIPPrefix"},
		{"PIP prefix with IP tags", func(s *v1.Service) {
			s.Annotations = map[string]string{
				consts.ServiceAnnotationPIPPrefixIDDualStack[false]: testPrefixID,
				consts.ServiceAnnotationIPTagsForPublicIP:           "RoutingPreference=Internet",
			}
		}, "ConflictingPublicIPSettings"},
		{"PIP prefix with empty IP tags annotation", func(s *v1.Service) {
			s.Annotations = map[string]string{
				consts.ServiceAnnotationPIPPrefixIDDualStack[false]: testPrefixID,
				consts.ServiceAnnotationIPTagsForPublicIP:           "",
			}
		}, "ConflictingPublicIPSettings"},
		{"deny all except the source ranges", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationDenyAllExceptLoadBalancerSourceRanges: "True"}
		}, "UnsupportedAccessRestriction"},
		{"deny all with allow-all source ranges", func(s *v1.Service) {
			s.Spec.LoadBalancerSourceRanges = []string{"0.0.0.0/0", "::/0"}
			s.Annotations = map[string]string{consts.ServiceAnnotationDenyAllExceptLoadBalancerSourceRanges: "true"}
		}, "UnsupportedAccessRestriction"},
		{"dual-stack with an IPv6 Public IP name", func(s *v1.Service) {
			s.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol}
			s.Annotations = map[string]string{consts.ServiceAnnotationPIPNameDualStack[true]: "my-pip-v6"}
		}, "UnsupportedDualStack"},
		{"Private Link Service creation with a value that does not disable it", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationPLSCreation: "no"}
		}, "UnsupportedAnnotations"},
		{"internal load balancer with a value that has no effect", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationLoadBalancerInternal: "yes"}
		}, "UnsupportedAnnotations"},
		{"deny all with an empty value", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationDenyAllExceptLoadBalancerSourceRanges: ""}
		}, "UnsupportedAnnotations"},
		{"Private Link Service settings without creation", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationPLSCreation: "false", consts.ServiceAnnotationPLSName: "pls"}
		}, "UnsupportedAnnotations"},
		{"floating IP disabled", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationDisableLoadBalancerFloatingIP: "true"}
		}, "UnsupportedAnnotations"},
		{"floating IP enabled", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationDisableLoadBalancerFloatingIP: "false"}
		}, "UnsupportedAnnotations"},
		{"port without a health probe", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.BuildAnnotationKeyForPort(80, consts.PortAnnotationNoHealthProbeRule): "true"}
		}, "UnsupportedAnnotations"},
		{"no load-balancing rule for a non-service port", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.BuildAnnotationKeyForPort(8080, consts.PortAnnotationNoLBRule): "true"}
		}, "UnsupportedAnnotations"},
		{"no load-balancing rule with a value that does not disable it", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.BuildAnnotationKeyForPort(80, consts.PortAnnotationNoLBRule): "1"}
		}, "UnsupportedAnnotations"},
		{"no load-balancing rule with a padded value", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.BuildAnnotationKeyForPort(80, consts.PortAnnotationNoLBRule): " true"}
		}, "UnsupportedAnnotations"},
		{"no load-balancing rule for a zero-padded port", func(s *v1.Service) {
			s.Annotations = map[string]string{"service.beta.kubernetes.io/port_080_no_lb_rule": "true"}
		}, "UnsupportedAnnotations"},
		{"no load-balancing rule for a named port", func(s *v1.Service) {
			s.Annotations = map[string]string{"service.beta.kubernetes.io/port_http_no_lb_rule": "true"}
		}, "UnsupportedAnnotations"},
		{"no load-balancing rule kept for a non-service port", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.BuildAnnotationKeyForPort(8080, consts.PortAnnotationNoLBRule): "false"}
		}, "UnsupportedAnnotations"},
		{"no load-balancing rule kept for a zero-padded port", func(s *v1.Service) {
			s.Annotations = map[string]string{"service.beta.kubernetes.io/port_080_no_lb_rule": "false"}
		}, "UnsupportedAnnotations"},
		{"no load-balancing rule kept for a named port", func(s *v1.Service) {
			s.Annotations = map[string]string{"service.beta.kubernetes.io/port_http_no_lb_rule": "false"}
		}, "UnsupportedAnnotations"},
		{"additional Public IPs", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationAdditionalPublicIPs: "203.0.113.20"}
		}, "UnsupportedAnnotations"},
		{"TCP reset disabled", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationDisableTCPReset: "true"}
		}, "UnsupportedAnnotations"},
		{"load balancer mode", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationLoadBalancerMode: "auto"}
		}, "UnsupportedAnnotations"},
		{"obsolete backend pool type", func(s *v1.Service) {
			s.Annotations = map[string]string{"service.beta.kubernetes.io/azure-load-balancer-backend-pool-type": "slb"}
		}, "UnsupportedAnnotations"},
		{"resource group without a chosen Public IP", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationLoadBalancerResourceGroup: "rg"}
		}, "UnsupportedAnnotations"},
		{"IPv6 Public IP name on an IPv4 Service", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationPIPNameDualStack[true]: "my-pip-v6"}
		}, "UnsupportedAnnotations"},
		{"health probe request path", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationLoadBalancerHealthProbeRequestPath: "/healthz"}
		}, "UnsupportedHealthProbe"},
		{"per-port health probe protocol", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProtocol): "http"}
		}, "UnsupportedHealthProbe"},
		{"reserved Public IP tag key", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationAzurePIPTags: "team=a,K8S-Azure-Service=spoof"}
		}, "InvalidPIPTags"},
		{"malformed Public IP tag", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationAzurePIPTags: "team:a"}
		}, "InvalidPIPTags"},
		{"malformed Public IP tag with empty key", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationAzurePIPTags: "=value"}
		}, "InvalidPIPTags"},
		{"malformed Public IP IP tag", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationIPTagsForPublicIP: "FirstPartyUsage:/Unprivileged"}
		}, "InvalidIPTags"},
		{"malformed Public IP IP tag with empty key", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationIPTagsForPublicIP: "=/Unprivileged"}
		}, "InvalidIPTags"},
		{"malformed Public IP IP tag with extra separator", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationIPTagsForPublicIP: "FirstPartyUsage=/Unprivileged=extra"}
		}, "InvalidIPTags"},
		{"repeated Public IP tag", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationAzurePIPTags: "team=a,Team=b"}
		}, "InvalidPIPTags"},
		{"repeated Public IP IP tag type", func(s *v1.Service) {
			s.Annotations = map[string]string{consts.ServiceAnnotationIPTagsForPublicIP: "FirstPartyUsage=/a,FirstPartyUsage=/b"}
		}, "InvalidIPTags"},
		{"load balancer IP annotation with an invalid spec.loadBalancerIP", func(s *v1.Service) {
			s.Spec.LoadBalancerIP = "garbage"
			s.Annotations = map[string]string{consts.ServiceAnnotationLoadBalancerIPDualStack[false]: "203.0.113.20"}
		}, "ConflictingPublicIPSettings"},
		{"conflicting load balancer IP annotation and spec", func(s *v1.Service) {
			s.Spec.LoadBalancerIP = "203.0.113.10"
			s.Annotations = map[string]string{consts.ServiceAnnotationLoadBalancerIPDualStack[false]: "203.0.113.20"}
		}, "ConflictingPublicIPSettings"},
		{"conflicting IPv6 load balancer IP annotation and spec", func(s *v1.Service) {
			s.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol}
			s.Spec.LoadBalancerIP = "2001:db8::10"
			s.Annotations = map[string]string{consts.ServiceAnnotationLoadBalancerIPDualStack[true]: "2001:db8::20"}
		}, "ConflictingPublicIPSettings"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := base()
			tc.mutate(svc)
			config, err := AdmitInboundService(svc)
			assert.Nil(t, config)
			var validationErr *InboundConfigValidationError
			if assert.ErrorAs(t, err, &validationErr) {
				assert.Equal(t, tc.reason, validationErr.Reason)
			}
		})
	}

	t.Run("IPv6-specific Public IP name makes the plain name unsupported", func(t *testing.T) {
		svc := base()
		svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol}
		svc.Annotations = map[string]string{
			consts.ServiceAnnotationPIPNameDualStack[false]: "plain-pip",
			consts.ServiceAnnotationPIPNameDualStack[true]:  "ipv6-pip",
		}
		config, err := AdmitInboundService(svc)
		assert.Nil(t, config)
		var validationErr *InboundConfigValidationError
		if assert.ErrorAs(t, err, &validationErr) {
			assert.Equal(t, "UnsupportedAnnotations", validationErr.Reason)
			assert.True(t, strings.HasSuffix(validationErr.Message, consts.ServiceAnnotationPIPNameDualStack[false]), validationErr.Message)
		}
	})

	t.Run("IPv6-specific Public IP prefix makes the plain prefix unsupported", func(t *testing.T) {
		svc := base()
		svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol}
		svc.Annotations = map[string]string{
			consts.ServiceAnnotationPIPPrefixIDDualStack[false]: testPrefixID,
			consts.ServiceAnnotationPIPPrefixIDDualStack[true]:  strings.Replace(testPrefixID, "prefix", "prefix-v6", 1),
		}
		config, err := AdmitInboundService(svc)
		assert.Nil(t, config)
		var validationErr *InboundConfigValidationError
		if assert.ErrorAs(t, err, &validationErr) {
			assert.Equal(t, "UnsupportedAnnotations", validationErr.Reason)
			assert.True(t, strings.HasSuffix(validationErr.Message, consts.ServiceAnnotationPIPPrefixIDDualStack[false]), validationErr.Message)
		}

		svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol}
		config, err = AdmitInboundService(svc)
		assert.Nil(t, config)
		if assert.ErrorAs(t, err, &validationErr) {
			assert.Equal(t, "UnsupportedAnnotations", validationErr.Reason)
			assert.Contains(t, validationErr.Message, consts.ServiceAnnotationPIPPrefixIDDualStack[true])
		}
	})

	t.Run("IPv6 Services can fall back to the plain Public IP prefix", func(t *testing.T) {
		svc := base()
		svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol}
		svc.Annotations = map[string]string{consts.ServiceAnnotationPIPPrefixIDDualStack[false]: testPrefixID}
		config, err := AdmitInboundService(svc)
		assert.NoError(t, err)
		if assert.NotNil(t, config) {
			assert.Equal(t, testPrefixID, config.PIPPrefixID)
		}
	})

	t.Run("defaults are still admitted", func(t *testing.T) {
		svc := base()
		svc.Spec.SessionAffinity = v1.ServiceAffinityNone
		svc.Spec.ExternalTrafficPolicy = v1.ServiceExternalTrafficPolicyTypeCluster
		config, err := AdmitInboundService(svc)
		assert.NoError(t, err)
		assert.NotNil(t, config)
	})

	t.Run("settings that restrict nothing are admitted", func(t *testing.T) {
		svc := base()
		svc.Spec.LoadBalancerSourceRanges = []string{"0.0.0.0/0", "::/0"}
		svc.Annotations = map[string]string{
			consts.ServiceAnnotationDenyAllExceptLoadBalancerSourceRanges:       "false",
			consts.ServiceAnnotationPLSCreation:                                 "False",
			consts.ServiceAnnotationLoadBalancerInternal:                        "FALSE",
			consts.ServiceAnnotationPIPNameDualStack[false]:                     "",
			consts.BuildAnnotationKeyForPort(80, consts.PortAnnotationNoLBRule): "False",
		}
		config, err := AdmitInboundService(svc)
		assert.NoError(t, err)
		assert.NotNil(t, config)
	})

	t.Run("blank IP tags annotation is admitted as remove", func(t *testing.T) {
		svc := base()
		svc.Annotations = map[string]string{consts.ServiceAnnotationIPTagsForPublicIP: "  "}
		config, err := AdmitInboundService(svc)
		assert.NoError(t, err)
		if assert.NotNil(t, config) {
			assert.NotNil(t, config.IPTags)
			assert.Empty(t, config.IPTags)
		}
	})

	t.Run("valid IP tags annotation is admitted", func(t *testing.T) {
		svc := base()
		svc.Annotations = map[string]string{consts.ServiceAnnotationIPTagsForPublicIP: "FirstPartyUsage=/Unprivileged"}
		config, err := AdmitInboundService(svc)
		assert.NoError(t, err)
		if assert.NotNil(t, config) {
			assert.Equal(t, map[string]string{"FirstPartyUsage": "/Unprivileged"}, config.IPTags)
		}
	})

	t.Run("trailing blank tag pairs are admitted", func(t *testing.T) {
		svc := base()
		svc.Annotations = map[string]string{
			consts.ServiceAnnotationAzurePIPTags:      "team=a,",
			consts.ServiceAnnotationIPTagsForPublicIP: "FirstPartyUsage=/Unprivileged,",
		}
		config, err := AdmitInboundService(svc)
		assert.NoError(t, err)
		if assert.NotNil(t, config) {
			assert.Equal(t, map[string]string{"team": "a"}, config.PIPTags)
			assert.Equal(t, map[string]string{"FirstPartyUsage": "/Unprivileged"}, config.IPTags)
		}
	})

	t.Run("equal load balancer IP annotation and spec are admitted", func(t *testing.T) {
		svc := base()
		svc.Spec.LoadBalancerIP = "203.0.113.10"
		svc.Annotations = map[string]string{consts.ServiceAnnotationLoadBalancerIPDualStack[false]: "203.0.113.10"}
		config, err := AdmitInboundService(svc)
		assert.NoError(t, err)
		if assert.NotNil(t, config) {
			assert.Equal(t, "203.0.113.10", config.LoadBalancerIP)
		}
	})

	t.Run("equal IPv6 load balancer IP annotation and spec are admitted", func(t *testing.T) {
		svc := base()
		svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol}
		svc.Spec.LoadBalancerIP = "2001:DB8::10"
		svc.Annotations = map[string]string{consts.ServiceAnnotationLoadBalancerIPDualStack[true]: "2001:db8:0::10"}
		config, err := AdmitInboundService(svc)
		assert.NoError(t, err)
		if assert.NotNil(t, config) {
			assert.Equal(t, "2001:db8::10", config.LoadBalancerIP)
		}
	})

	t.Run("allow-all annotations are admitted", func(t *testing.T) {
		svc := base()
		svc.Annotations = map[string]string{
			v1.AnnotationLoadBalancerSourceRangesKey: " 0.0.0.0/0 ",
			consts.ServiceAnnotationAllowedIPRanges:  "0.0.0.0/0, ::/0",
		}
		config, err := AdmitInboundService(svc)
		assert.NoError(t, err)
		assert.NotNil(t, config)
	})

	t.Run("a PIP prefix is admitted", func(t *testing.T) {
		svc := base()
		svc.Annotations = map[string]string{consts.ServiceAnnotationPIPPrefixIDDualStack[false]: testPrefixID}
		config, err := AdmitInboundService(svc)
		assert.NoError(t, err)
		if assert.NotNil(t, config) {
			assert.Equal(t, testPrefixID, config.PIPPrefixID)
		}
	})

	t.Run("Public IP selection is read for the Service's family", func(t *testing.T) {
		for _, tc := range []struct {
			name                     string
			ipv6                     bool
			loadBalancerIP           string
			annotations              map[string]string
			wantName, wantIP, wantRG string
		}{
			{name: "name with resource group", annotations: map[string]string{
				consts.ServiceAnnotationPIPNameDualStack[false]:   " my-pip ",
				consts.ServiceAnnotationLoadBalancerResourceGroup: "other-rg",
			}, wantName: "my-pip", wantRG: "other-rg"},
			{name: "IPv6 name annotation", ipv6: true, annotations: map[string]string{
				consts.ServiceAnnotationPIPNameDualStack[true]: "my-pip-v6",
			}, wantName: "my-pip-v6"},
			{name: "IPv6 falls back to the plain name", ipv6: true, annotations: map[string]string{
				consts.ServiceAnnotationPIPNameDualStack[false]: "my-pip",
			}, wantName: "my-pip"},
			{name: "IPv4 address annotation", annotations: map[string]string{
				consts.ServiceAnnotationLoadBalancerIPDualStack[false]: "203.0.113.10",
			}, wantIP: "203.0.113.10"},
			{name: "IPv6 address annotation", ipv6: true, annotations: map[string]string{
				consts.ServiceAnnotationLoadBalancerIPDualStack[true]: "2001:db8::1",
			}, wantIP: "2001:db8::1"},
			{name: "spec.loadBalancerIP", loadBalancerIP: "203.0.113.10", wantIP: "203.0.113.10"},
			{name: "address with resource group", annotations: map[string]string{
				consts.ServiceAnnotationLoadBalancerIPDualStack[false]: "203.0.113.10",
				consts.ServiceAnnotationLoadBalancerResourceGroup:      "other-rg",
			}, wantIP: "203.0.113.10", wantRG: "other-rg"},
			{name: "equivalent IPv6 address in both fields", ipv6: true, loadBalancerIP: "2001:db8::10", annotations: map[string]string{
				consts.ServiceAnnotationLoadBalancerIPDualStack[true]: " 2001:DB8:0:0::10 ",
			}, wantIP: "2001:db8::10"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				svc := base()
				if tc.ipv6 {
					svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol}
				}
				svc.Spec.LoadBalancerIP = tc.loadBalancerIP
				svc.Annotations = tc.annotations
				config, err := AdmitInboundService(svc)
				assert.NoError(t, err)
				if assert.NotNil(t, config) {
					assert.Equal(t, tc.wantName, config.PIPName)
					assert.Equal(t, tc.wantIP, config.LoadBalancerIP)
					assert.Equal(t, tc.wantRG, config.PIPResourceGroup)
				}
			})
		}
	})

	t.Run("IPv6 allow-all on an IPv6 Service is admitted", func(t *testing.T) {
		svc := base()
		svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol}
		svc.Spec.LoadBalancerSourceRanges = []string{"::/0"}
		config, err := AdmitInboundService(svc)
		assert.NoError(t, err)
		assert.NotNil(t, config)
	})
}

func TestAdmitInboundService_HealthProbeAnnotations(t *testing.T) {
	for _, key := range []string{
		consts.ServiceAnnotationLoadBalancerHealthProbeProtocol,
		consts.ServiceAnnotationLoadBalancerHealthProbeInterval,
		consts.ServiceAnnotationLoadBalancerHealthProbeNumOfProbe,
		consts.ServiceAnnotationLoadBalancerHealthProbeRequestPath,
		consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProtocol),
		consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsPort),
		consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProbeInterval),
		consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsNumOfProbe),
		consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsRequestPath),
	} {
		t.Run(key, func(t *testing.T) {
			svc := newInboundService("probe")
			svc.Annotations = map[string]string{key: "", consts.ServiceAnnotationAllowedIPRanges: "20.0.0.0/8"}
			config, err := AdmitInboundService(svc)
			assert.Nil(t, config)
			var rejection *InboundConfigValidationError
			if assert.ErrorAs(t, err, &rejection) {
				assert.Equal(t, "UnsupportedHealthProbe", rejection.Reason)
				assert.Contains(t, rejection.Message, key)
				assert.Contains(t, rejection.Message, "readinessProbe")
			}
		})
	}

	svc := newInboundService("unrelated")
	svc.Annotations = map[string]string{
		"example.com/port_80_health-probe_protocol": "https",
		consts.ServiceAnnotationAllowedIPRanges:     "20.0.0.0/8",
		consts.ServiceAnnotationPLSCreation:         "false",
	}
	config, err := AdmitInboundService(svc)
	assert.NoError(t, err)
	assert.True(t, nsgPolicyEnabled(config))
}

func TestAdmitInboundService_InvalidPublicIPTags(t *testing.T) {
	for _, tc := range []struct{ annotation, value, reason string }{
		{consts.ServiceAnnotationAzurePIPTags, "a=b,broken", "InvalidPIPTags"},
		{consts.ServiceAnnotationAzurePIPTags, "team=a,,app=b", "InvalidPIPTags"},
		{consts.ServiceAnnotationIPTagsForPublicIP, "FirstPartyUsage=/Unprivileged,,", "InvalidIPTags"},
		{consts.ServiceAnnotationAzurePIPTags, "team=a, Team=b", "InvalidPIPTags"},
		{consts.ServiceAnnotationAzurePIPTags, "k8s-Azure-Service=other", "InvalidPIPTags"},
		{consts.ServiceAnnotationAzurePIPTags, "kubernetes-cluster-name=other", "InvalidPIPTags"},
		{consts.ServiceAnnotationAzurePIPTags, "k8s-azure-ccm-managed=false", "InvalidPIPTags"},
		{consts.ServiceAnnotationIPTagsForPublicIP, "FirstPartyUsage=a,firstpartyusage=b", "InvalidIPTags"},
		{consts.ServiceAnnotationIPTagsForPublicIP, "=empty", "InvalidIPTags"},
	} {
		t.Run(tc.value, func(t *testing.T) {
			svc := newInboundService("service-uid")
			svc.Annotations = map[string]string{tc.annotation: tc.value}
			config, err := AdmitInboundService(svc)
			assert.Nil(t, config)
			var validationErr *InboundConfigValidationError
			if assert.ErrorAs(t, err, &validationErr) {
				assert.Equal(t, tc.reason, validationErr.Reason)
				assert.Contains(t, validationErr.Message, tc.annotation)
			}
		})
	}
}

// TestAdmitInboundService_RejectsInternalLoadBalancerCaseInsensitively pins the shared admission
// gate used by both the runtime path (ReconcileInboundService) and the startup path
// (reconcileServices).
//
// An exact "true" comparison treats "True"/"TRUE" as absent and lets the request through, and the
// builder then hardcodes Scope="Public" - so the user asks for an internal load balancer and
// receives a public, internet-facing one. Every other Azure annotation in this provider is matched
// case-insensitively.
func TestAdmitInboundService_RejectsInternalLoadBalancerCaseInsensitively(t *testing.T) {
	for _, value := range []string{"true", "True", "TRUE", "TrUe"} {
		svc := &v1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "svc",
				Namespace:   "ns",
				UID:         "11111111-1111-1111-1111-111111111111",
				Annotations: map[string]string{consts.ServiceAnnotationLoadBalancerInternal: value},
			},
			Spec: v1.ServiceSpec{
				Type:  v1.ServiceTypeLoadBalancer,
				Ports: []v1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(8080), Protocol: v1.ProtocolTCP}},
			},
		}

		config, err := AdmitInboundService(svc)
		assert.Nil(t, config, "an internal-LB request must not yield a provisionable config (value %q)", value)
		assert.Error(t, err, "internal load balancer annotation %q must be rejected", value)

		var validationErr *InboundConfigValidationError
		if assert.ErrorAs(t, err, &validationErr) {
			assert.Equal(t, "UnsupportedInternalLoadBalancer", validationErr.Reason)
		}
	}
}

// TestAdmitInboundService_RejectsNilService pins that a nil Service is an error, not a skip. A
// (nil, nil) return is how admission reports "nothing to provision", so callers would silently
// drop the Service instead of surfacing the programming error.
func TestAdmitInboundService_RejectsNilService(t *testing.T) {
	config, err := AdmitInboundService(nil)

	assert.EqualError(t, err, "cannot admit a nil Service")
	assert.Nil(t, config)
}

// TestAdmitInboundService_AdmitsSupportedService is the control: a plain LoadBalancer Service must
// still be admitted, so the guard above cannot pass by rejecting everything.
func TestAdmitInboundService_AdmitsSupportedService(t *testing.T) {
	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns", UID: "22222222-2222-2222-2222-222222222222"},
		Spec: v1.ServiceSpec{
			Type:  v1.ServiceTypeLoadBalancer,
			Ports: []v1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(8080), Protocol: v1.ProtocolTCP}},
		},
	}

	config, err := AdmitInboundService(svc)
	assert.NoError(t, err)
	assert.NotNil(t, config, "a supported LoadBalancer Service must still be admitted")
}

// TestAdmitInboundService_AdmitsBothExternalTrafficPolicies pins that externalTrafficPolicy is not
// an admission input. Local only differs from Cluster for node-IP backend pools, where it avoids a
// second hop to a node without a local pod; the PodIP backend pool registers Ready pod IPs
// directly, so the load balancer already reaches the pod without that hop under either policy.
// Rejecting Local would also strand Services that are already running: AdmitInboundService gates
// the startup path too, so a CCM restart would tear their load balancers down.
func TestAdmitInboundService_AdmitsBothExternalTrafficPolicies(t *testing.T) {
	for _, policy := range []v1.ServiceExternalTrafficPolicyType{
		v1.ServiceExternalTrafficPolicyTypeCluster,
		v1.ServiceExternalTrafficPolicyTypeLocal,
	} {
		t.Run(string(policy), func(t *testing.T) {
			svc := &v1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns", UID: "33333333-3333-3333-3333-333333333333"},
				Spec: v1.ServiceSpec{
					Type:                  v1.ServiceTypeLoadBalancer,
					ExternalTrafficPolicy: policy,
					Ports:                 []v1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(8080), Protocol: v1.ProtocolTCP}},
				},
			}

			config, err := AdmitInboundService(svc)
			assert.NoError(t, err, "externalTrafficPolicy %s must be admitted", policy)
			assert.NotNil(t, config, "externalTrafficPolicy %s must be admitted", policy)
		})
	}
}

// TestIsValidEgressIdentity_RejectsReservedNames pins the built-in reserved-name check
// used during startup egress discovery.
func TestIsValidEgressIdentity_RejectsReservedNames(t *testing.T) {
	for _, name := range []string{"default", "Default", "DEFAULT"} {
		assert.True(t, IsReservedEgressIdentity(outboundServiceName(name)), "%q generates a reserved name", name)
		assert.False(t, IsValidEgressIdentity(strings.ToLower(name)),
			"%q generates the RP-owned default gateway name", name)
	}
	for _, name := range []string{"default-natgw", "Default-Natgw", "DEFAULT-NATGW"} {
		assert.True(t, IsReservedEgressIdentity(name))
		assert.False(t, IsValidEgressIdentity(strings.ToLower(name)), "%q is a reserved raw label", name)
	}

	// Controls: shape-valid identities that merely resemble the reserved name stay usable.
	for _, name := range []string{"team-egress", "team-natgw", "default-natgw2", "my-default-natgw", "default-natgateway"} {
		assert.False(t, IsReservedEgressIdentity(outboundServiceName(name)), "%q must not generate a reserved name", name)
		assert.True(t, IsValidEgressIdentity(name), "%q must remain a usable egress identity", name)
	}
}

// TestIdleTimeout_AdmissionAndBuildAgree pins that every idle timeout admission accepts can also be
// built. Admission and buildInboundServiceResources enforce the same range from shared constants; if
// they diverge, a value passes admission, EnsureLoadBalancer reports success, and the build then
// fails terminally so the Service never provisions and nothing retries it.
func TestIdleTimeout_AdmissionAndBuildAgree(t *testing.T) {
	newService := func(minutes string) *v1.Service {
		return &v1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name: "svc", Namespace: "default", UID: "idle-uid",
				Annotations: map[string]string{consts.ServiceAnnotationLoadBalancerIdleTimeout: minutes},
			},
			Spec: v1.ServiceSpec{
				Type:  v1.ServiceTypeLoadBalancer,
				Ports: []v1.ServicePort{{Name: "http", Protocol: v1.ProtocolTCP, Port: 80, TargetPort: intstr.FromInt(8080)}},
			},
		}
	}

	for _, minutes := range []string{"4", "5", "30", "31", "60", "100", "101"} {
		t.Run(minutes, func(t *testing.T) {
			config, admitErr := AdmitInboundService(newService(minutes))
			if admitErr != nil {
				return // Rejected up front, with a synchronous error the user sees.
			}
			if !assert.NotNil(t, config, "an admitted Service must carry a config") {
				return
			}
			_, _, _, buildErr := buildInboundServiceResources("idle-uid", config, testConfig())
			assert.NoError(t, buildErr,
				"idle timeout %s passed admission, so the build must accept it too or the Service parks terminally", minutes)
		})
	}
}

// TestBuildOutboundServiceResources_DualStack pins the exact wire shape of a dual-stack egress
// NAT Gateway: an IPv4 and an IPv6 Public IP, each with its version set, attached to the matching
// NAT Gateway list. An IPv6 pod address registered against a gateway with no V6 public path has no
// egress at all, and there is no outbound update path to correct it later.
func TestBuildOutboundServiceResources_DualStack(t *testing.T) {
	const serviceName = "team-egress-natgw"
	dtConfig := testConfig()

	versions := func(pips []armnetwork.PublicIPAddress) map[string]string {
		got := map[string]string{}
		for _, pip := range pips {
			version := ""
			if pip.Properties != nil && pip.Properties.PublicIPAddressVersion != nil {
				version = string(*pip.Properties.PublicIPAddressVersion)
			}
			got[ptr.Deref(pip.Name, "")] = version
		}
		return got
	}
	refNames := func(refs []*armnetwork.SubResource) []string {
		names := []string{}
		for _, ref := range refs {
			parts := strings.Split(ptr.Deref(ref.ID, ""), "/")
			names = append(names, parts[len(parts)-1])
		}
		return names
	}

	t.Run("dual-stack provisions both families", func(t *testing.T) {
		pips, natGw, _ := buildOutboundServiceResources(serviceName, &OutboundConfig{
			IPFamilies: []string{"IPv4", "IPv6"},
		}, dtConfig)

		assert.Equal(t, map[string]string{
			"team-egress-natgw-pip":    "IPv4",
			"team-egress-natgw-pip-v6": "IPv6",
		}, versions(pips))
		expectedTags := map[string]*string{"k8s-azure-ccm-managed": ptr.To("true")}
		assert.Equal(t, expectedTags, natGw.Tags)
		for _, pip := range pips {
			assert.Equal(t, expectedTags, pip.Tags)
		}
		assert.Equal(t, []string{"team-egress-natgw-pip"}, refNames(natGw.Properties.PublicIPAddresses))
		assert.Equal(t, []string{"team-egress-natgw-pip-v6"}, refNames(natGw.Properties.PublicIPAddressesV6),
			"the IPv6 address must be attached to the V6 list; the V4 list is a different field")
	})

	t.Run("IPv4-only is unchanged", func(t *testing.T) {
		pips, natGw, _ := buildOutboundServiceResources(serviceName, &OutboundConfig{
			IPFamilies: []string{"IPv4"},
		}, dtConfig)

		assert.Equal(t, map[string]string{"team-egress-natgw-pip": "IPv4"}, versions(pips))
		assert.Equal(t, []string{"team-egress-natgw-pip"}, refNames(natGw.Properties.PublicIPAddresses))
		assert.Empty(t, natGw.Properties.PublicIPAddressesV6,
			"an IPv4-only cluster must not be charged for an unused IPv6 address")
	})

	t.Run("a nil config stays IPv4-only", func(t *testing.T) {
		pips, natGw, _ := buildOutboundServiceResources(serviceName, nil, dtConfig)

		assert.Equal(t, map[string]string{"team-egress-natgw-pip": "IPv4"}, versions(pips))
		assert.Empty(t, natGw.Properties.PublicIPAddressesV6)
	})
}

func TestManagedResourceOwnership(t *testing.T) {
	for _, tc := range []struct {
		name        string
		tags        map[string]*string
		wantManaged bool
	}{
		{name: "no tags"},
		{name: "nil marker", tags: map[string]*string{consts.ServiceGatewayManagedTagKey: nil}},
		{name: "empty marker", tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("")}},
		{name: "managed", tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("true")}, wantManaged: true},
		{name: "false", tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("false")}},
		{name: "old inbound", tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("inbound")}},
		{name: "old outbound", tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("outbound")}},
		{name: "uppercase", tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("TRUE")}},
		{name: "mixed case", tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("True")}},
		{name: "whitespace", tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("true ")}},
		{name: "unknown type", tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("managed")}},
		{name: "identity instead of type", tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("payments")}},
		{name: "old identity tags", tags: map[string]*string{
			"k8s-azure-egress-identity": ptr.To("payments"), "k8s-azure-service-uid": ptr.To("payments")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.wantManaged, ownsNATGateway(&armnetwork.NatGateway{Name: ptr.To("payments-natgw"), Tags: tc.tags}))
			pip := &armnetwork.PublicIPAddress{Name: ptr.To("payments-pip"), Tags: tc.tags}
			assert.Equal(t, tc.wantManaged, ownsPublicIP(pip))
		})
	}
	assert.False(t, ownsNATGateway(nil))
}

func TestBYONATGatewayHelpers(t *testing.T) {
	cfg := Config{SubscriptionID: "sub", ResourceGroup: "rg", ServiceGatewayResourceName: "sgw"}
	natID := func(sub, rg string) string {
		return "/subscriptions/" + sub + "/resourceGroups/" + rg + "/providers/Microsoft.Network/natGateways/n"
	}

	t.Run("cluster resource group", func(t *testing.T) {
		inClusterRG := func(id string, config Config) bool {
			parsed, err := arm.ParseResourceID(id)
			return assert.NoError(t, err) && isClusterResourceGroup(parsed, config)
		}
		assert.True(t, inClusterRG(natID("SUB", "RG"), cfg))
		assert.False(t, inClusterRG(natID("sub", "vnet-rg"), cfg))
		assert.False(t, inClusterRG(natID("other", "rg"), cfg))

		netCfg := cfg
		netCfg.NetworkResourceSubscriptionID = "netsub"
		assert.True(t, inClusterRG(natID("netsub", "rg"), netCfg))
		assert.False(t, inClusterRG(natID("sub", "rg"), netCfg))
	})

	t.Run("registration uses the BYO NAT Gateway", func(t *testing.T) {
		dto := byoOutboundServicesDTO("byo", natID("sub", "vnet-rg"), cfg)
		if assert.Len(t, dto.Services, 1) {
			assert.Equal(t, "byo", dto.Services[0].Service)
			assert.Equal(t, Outbound, dto.Services[0].ServiceType)
			assert.Equal(t, natID("sub", "vnet-rg"), dto.Services[0].PublicNatGateway.ID)
		}
	})

	t.Run("other services using a NAT Gateway", func(t *testing.T) {
		services := []*armnetwork.ServiceGatewayService{
			{Name: ptr.To("inbound"), Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{}},
			{Name: ptr.To("SELF"), Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{PublicNatGatewayID: ptr.To(natID("sub", "vnet-rg"))}},
			{Name: ptr.To("default-natgw"), Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{PublicNatGatewayID: ptr.To(natID("sub", "rg"))}},
		}
		assert.Empty(t, otherServiceUsingNATGateway(services, "self", natID("SUB", "VNET-RG")), "the identity's own service does not count")
		assert.Equal(t, "default-natgw", otherServiceUsingNATGateway(services, "self", natID("sub", "rg")))
		assert.Empty(t, otherServiceUsingNATGateway(services, "self", ""), "an unknown ID must not match services without a NAT Gateway")
	})

	t.Run("BYO NAT Gateway validation", func(t *testing.T) {
		sgwID := cfg.ServiceGatewayResourceID()
		gw := func(mutate func(*armnetwork.NatGateway)) *armnetwork.NatGateway {
			n := &armnetwork.NatGateway{
				Name:       ptr.To("n"),
				SKU:        &armnetwork.NatGatewaySKU{Name: ptr.To(armnetwork.NatGatewaySKUNameStandardV2)},
				Properties: &armnetwork.NatGatewayPropertiesFormat{PublicIPPrefixes: []*armnetwork.SubResource{{ID: ptr.To("p")}}},
			}
			if mutate != nil {
				mutate(n)
			}
			return n
		}
		assert.Empty(t, validateBYONATGateway(gw(nil), sgwID))
		assert.Empty(t, validateBYONATGateway(gw(func(n *armnetwork.NatGateway) {
			n.Properties.ServiceGateway = &armnetwork.SubResource{ID: ptr.To(sgwID)}
		}), sgwID))
		assert.Contains(t, validateBYONATGateway(gw(func(n *armnetwork.NatGateway) { n.SKU = nil }), sgwID), "SKU")
		assert.Contains(t, validateBYONATGateway(gw(func(n *armnetwork.NatGateway) {
			n.Properties.ServiceGateway = &armnetwork.SubResource{ID: ptr.To("other")}
		}), sgwID), "already linked")
		assert.Empty(t, validateBYONATGateway(gw(func(n *armnetwork.NatGateway) { n.Properties = &armnetwork.NatGatewayPropertiesFormat{} }), sgwID),
			"a NAT Gateway without addresses is its owner's to complete")
		assert.Contains(t, validateBYONATGateway(gw(func(n *armnetwork.NatGateway) { n.Properties = nil }), sgwID), "without its properties",
			"a gateway read without its properties cannot be linked without writing over what it has")
	})
}
