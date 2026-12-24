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

package fixture

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/cloud-provider-azure/pkg/consts"
)

func TestServiceWithAnnotations(t *testing.T) {
	k8s := NewFixture().Kubernetes()
	annotations := map[string]string{"original": "value"}
	f := k8s.Service().WithAnnotation("replaced", "value").WithAnnotations(annotations)
	service := f.WithAnnotation("added", "value").Build()
	assert.NotContains(t, service.Annotations, "replaced")
	assert.Equal(t, "value", annotations["added"])
	annotations["original"] = "updated"
	assert.Equal(t, "updated", service.Annotations["original"])

	copied := k8s.Service().WithAnnotations(maps.Clone(annotations)).WithAnnotation("copy-only", "value").Build()
	assert.NotContains(t, annotations, "copy-only")
	annotations["original"] = "changed again"
	assert.Equal(t, "updated", copied.Annotations["original"])

	reset := f.WithAnnotations(nil).WithInternalEnabled().Build()
	assert.Equal(t, map[string]string{consts.ServiceAnnotationLoadBalancerInternal: "true"}, reset.Annotations)
	assert.NotContains(t, annotations, consts.ServiceAnnotationLoadBalancerInternal)
	other := k8s.Service().WithAnnotations(nil).Build()
	assert.Equal(t, map[string]string{}, other.Annotations)
}

func TestServicePortOverrides(t *testing.T) {
	k8s := NewFixture().Kubernetes()
	f := k8s.Service().WithPorts(k8s.TCPPort(80))
	assert.Equal(t, []v1.ServicePort{{
		Name: "port-tcp-80", Protocol: v1.ProtocolTCP, Port: 80, NodePort: 10080,
	}}, f.Build().Spec.Ports)

	cleared := f.WithPorts([]v1.ServicePort{}...).Build()
	assert.Equal(t, []v1.ServicePort{}, cleared.Spec.Ports)
}

func TestServiceLoadBalancerIPInputsAreIndependent(t *testing.T) {
	service := NewFixture().Kubernetes().Service().
		WithSpecLoadBalancerIP("192.0.2.1").
		WithLoadBalancerIP(v1.IPv4Protocol, "192.0.2.2").
		WithLoadBalancerIP(v1.IPv6Protocol, "2001:db8::1").
		WithPIPName(v1.IPv4Protocol, "pip-v4").
		WithPIPName(v1.IPv6Protocol, "pip-v6").
		WithPIPPrefixID(v1.IPv4Protocol, "prefix-v4").
		WithPIPPrefixID(v1.IPv6Protocol, "prefix-v6").
		WithAdditionalPublicIPs("192.0.2.3", "2001:db8::2").
		Build()

	assert.Equal(t, "192.0.2.1", service.Spec.LoadBalancerIP)
	assert.Equal(t, map[string]string{
		consts.ServiceAnnotationLoadBalancerIPDualStack[consts.IPVersionIPv4]: "192.0.2.2",
		consts.ServiceAnnotationLoadBalancerIPDualStack[consts.IPVersionIPv6]: "2001:db8::1",
		consts.ServiceAnnotationPIPNameDualStack[consts.IPVersionIPv4]:        "pip-v4",
		consts.ServiceAnnotationPIPNameDualStack[consts.IPVersionIPv6]:        "pip-v6",
		consts.ServiceAnnotationPIPPrefixIDDualStack[consts.IPVersionIPv4]:    "prefix-v4",
		consts.ServiceAnnotationPIPPrefixIDDualStack[consts.IPVersionIPv6]:    "prefix-v6",
		consts.ServiceAnnotationAdditionalPublicIPs:                           "192.0.2.3,2001:db8::2",
	}, service.Annotations)
}

func TestLoadBalancingRuleBooleanOverrides(t *testing.T) {
	azure := NewFixture().Azure()
	f := azure.LoadBalancingRule("rule")
	rule := f.WithEnableFloatingIP(true).WithDisableOutboundSnat(false).Build()
	assert.Equal(t, ptr.To(true), rule.Properties.EnableFloatingIP)
	assert.Equal(t, ptr.To(false), rule.Properties.DisableOutboundSnat)
	assert.Nil(t, rule.Properties.EnableTCPReset)

	rule = f.WithEnableFloatingIP(false).WithDisableOutboundSnat(true).WithEnableTCPReset(false).Build()
	assert.Equal(t, ptr.To(false), rule.Properties.EnableFloatingIP)
	assert.Equal(t, ptr.To(true), rule.Properties.DisableOutboundSnat)
	assert.Equal(t, ptr.To(false), rule.Properties.EnableTCPReset)

	other := azure.LoadBalancingRule("other").Build()
	assert.Nil(t, other.Properties.EnableFloatingIP)
	assert.Nil(t, other.Properties.DisableOutboundSnat)
	assert.Nil(t, other.Properties.EnableTCPReset)
}
