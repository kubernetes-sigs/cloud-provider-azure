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
	"fmt"
	"strings"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"sigs.k8s.io/cloud-provider-azure/pkg/consts"
)

type KubernetesFixture struct{}

// TCPPort uses the provider tests' NodePort convention, not the default Service ports.
func (f *KubernetesFixture) TCPPort(port int32) v1.ServicePort {
	return v1.ServicePort{
		Name:     fmt.Sprintf("port-tcp-%d", port),
		Protocol: v1.ProtocolTCP,
		Port:     port,
		NodePort: port + 10000,
	}
}

func (f *KubernetesFixture) Service() *KubernetesServiceFixture {
	return &KubernetesServiceFixture{
		svc: v1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "foo",
				Annotations: make(map[string]string),
			},
			Spec: v1.ServiceSpec{
				Type: v1.ServiceTypeLoadBalancer,
				Ports: []v1.ServicePort{
					{
						Name:     "http",
						Protocol: v1.ProtocolTCP,
						Port:     80,
						NodePort: 50080,
					},
					{
						Name:     "https",
						Protocol: v1.ProtocolTCP,
						Port:     443,
						NodePort: 50443,
					},
					{
						Name:     "dns-tcp",
						Protocol: v1.ProtocolTCP,
						Port:     53,
						NodePort: 50053,
					},
					{
						Name:     "dns-udp",
						Protocol: v1.ProtocolUDP,
						Port:     53,
						NodePort: 50053,
					},
				},
			},
		},
	}
}

type KubernetesServiceFixture struct {
	svc v1.Service
}

func (f *KubernetesServiceFixture) WithNamespace(ns string) *KubernetesServiceFixture {
	f.svc.Namespace = ns
	return f
}

func (f *KubernetesServiceFixture) WithName(name string) *KubernetesServiceFixture {
	f.svc.Name = name
	return f
}

func (f *KubernetesServiceFixture) WithUID(uid types.UID) *KubernetesServiceFixture {
	f.svc.UID = uid
	return f
}

func (f *KubernetesServiceFixture) WithLabels(labels map[string]string) *KubernetesServiceFixture {
	f.svc.Labels = labels
	return f
}

// WithAnnotations retains the supplied map. A nil map becomes writable.
func (f *KubernetesServiceFixture) WithAnnotations(annotations map[string]string) *KubernetesServiceFixture {
	if annotations == nil {
		annotations = make(map[string]string)
	}
	f.svc.Annotations = annotations
	return f
}

func (f *KubernetesServiceFixture) WithPorts(ports ...v1.ServicePort) *KubernetesServiceFixture {
	f.svc.Spec.Ports = ports
	return f
}

func (f *KubernetesServiceFixture) WithExternalTrafficPolicy(policy v1.ServiceExternalTrafficPolicy) *KubernetesServiceFixture {
	f.svc.Spec.ExternalTrafficPolicy = policy
	return f
}

func (f *KubernetesServiceFixture) WithHealthCheckNodePort(port int32) *KubernetesServiceFixture {
	f.svc.Spec.HealthCheckNodePort = port
	return f
}

func (f *KubernetesServiceFixture) WithSessionAffinity(affinity v1.ServiceAffinity) *KubernetesServiceFixture {
	f.svc.Spec.SessionAffinity = affinity
	return f
}

func (f *KubernetesServiceFixture) WithInternalEnabled() *KubernetesServiceFixture {
	f.svc.Annotations[consts.ServiceAnnotationLoadBalancerInternal] = "true"
	return f
}

func (f *KubernetesServiceFixture) WithInternalSubnet(subnet string) *KubernetesServiceFixture {
	f.svc.Annotations[consts.ServiceAnnotationLoadBalancerInternalSubnet] = subnet
	return f
}

func (f *KubernetesServiceFixture) WithLoadBalancerResourceGroup(rg string) *KubernetesServiceFixture {
	f.svc.Annotations[consts.ServiceAnnotationLoadBalancerResourceGroup] = rg
	return f
}

// WithSpecLoadBalancerIP sets the legacy spec field rather than an IP-family annotation.
func (f *KubernetesServiceFixture) WithSpecLoadBalancerIP(ip string) *KubernetesServiceFixture {
	f.svc.Spec.LoadBalancerIP = ip
	return f
}

func (f *KubernetesServiceFixture) WithAdditionalPublicIPs(ips ...string) *KubernetesServiceFixture {
	f.svc.Annotations[consts.ServiceAnnotationAdditionalPublicIPs] = strings.Join(ips, ",")
	return f
}

func (f *KubernetesServiceFixture) WithLoadBalancerIP(family v1.IPFamily, ip string) *KubernetesServiceFixture {
	switch family {
	case v1.IPv4Protocol:
		f.svc.Annotations[consts.ServiceAnnotationLoadBalancerIPDualStack[false]] = ip
	case v1.IPv6Protocol:
		f.svc.Annotations[consts.ServiceAnnotationLoadBalancerIPDualStack[true]] = ip
	default:
		panic("unsupported IP family: " + string(family))
	}
	return f
}

func (f *KubernetesServiceFixture) WithPIPName(family v1.IPFamily, name string) *KubernetesServiceFixture {
	switch family {
	case v1.IPv4Protocol:
		f.svc.Annotations[consts.ServiceAnnotationPIPNameDualStack[false]] = name
	case v1.IPv6Protocol:
		f.svc.Annotations[consts.ServiceAnnotationPIPNameDualStack[true]] = name
	default:
		panic("unsupported IP family: " + string(family))
	}
	return f
}

func (f *KubernetesServiceFixture) WithPIPPrefixID(family v1.IPFamily, id string) *KubernetesServiceFixture {
	switch family {
	case v1.IPv4Protocol:
		f.svc.Annotations[consts.ServiceAnnotationPIPPrefixIDDualStack[false]] = id
	case v1.IPv6Protocol:
		f.svc.Annotations[consts.ServiceAnnotationPIPPrefixIDDualStack[true]] = id
	default:
		panic("unsupported IP family: " + string(family))
	}
	return f
}

func (f *KubernetesServiceFixture) WithDenyAllExceptLoadBalancerSourceRanges() *KubernetesServiceFixture {
	f.svc.Annotations[consts.ServiceAnnotationDenyAllExceptLoadBalancerSourceRanges] = "true"
	return f
}

func (f *KubernetesServiceFixture) WithAllowedIPRanges(parts ...string) *KubernetesServiceFixture {
	f.svc.Annotations[consts.ServiceAnnotationAllowedIPRanges] = strings.Join(parts, ",")
	return f
}

func (f *KubernetesServiceFixture) WithAllowedServiceTags(parts ...string) *KubernetesServiceFixture {
	f.svc.Annotations[consts.ServiceAnnotationAllowedServiceTags] = strings.Join(parts, ",")
	return f
}

func (f *KubernetesServiceFixture) WithDisableFloatingIP() *KubernetesServiceFixture {
	f.svc.Annotations[consts.ServiceAnnotationDisableLoadBalancerFloatingIP] = "true"
	return f
}

func (f *KubernetesServiceFixture) WithDisableLoadBalancerNSGRule() *KubernetesServiceFixture {
	f.svc.Annotations[consts.ServiceAnnotationDisableLoadBalancerNSGRule] = "true"
	return f
}

// WithAnnotation sets annotations for one off test cases
func (f *KubernetesServiceFixture) WithAnnotation(key, value string) *KubernetesServiceFixture {
	f.svc.Annotations[key] = value
	return f
}

func (f *KubernetesServiceFixture) WithLoadBalancerSourceRanges(parts ...string) *KubernetesServiceFixture {
	f.svc.Spec.LoadBalancerSourceRanges = parts
	return f
}

func (f *KubernetesServiceFixture) WithIPFamilies(families ...v1.IPFamily) *KubernetesServiceFixture {
	f.svc.Spec.IPFamilies = families
	return f
}

func (f *KubernetesServiceFixture) WithClusterIP(ip string) *KubernetesServiceFixture {
	f.svc.Spec.ClusterIP = ip
	return f
}

func (f *KubernetesServiceFixture) WithClusterIPs(ips ...string) *KubernetesServiceFixture {
	f.svc.Spec.ClusterIPs = ips
	return f
}

func (f *KubernetesServiceFixture) TCPPorts() []int32 {
	var rv []int32
	for _, p := range f.svc.Spec.Ports {
		if p.Protocol == v1.ProtocolTCP {
			rv = append(rv, p.Port)
		}
	}
	return rv
}

func (f *KubernetesServiceFixture) UDPPorts() []int32 {
	var rv []int32
	for _, p := range f.svc.Spec.Ports {
		if p.Protocol == v1.ProtocolUDP {
			rv = append(rv, p.Port)
		}
	}
	return rv
}

func (f *KubernetesServiceFixture) TCPNodePorts() []int32 {
	var rv []int32
	for _, p := range f.svc.Spec.Ports {
		if p.Protocol == v1.ProtocolTCP {
			rv = append(rv, p.NodePort)
		}
	}
	return rv
}

func (f *KubernetesServiceFixture) UDPNodePorts() []int32 {
	var rv []int32
	for _, p := range f.svc.Spec.Ports {
		if p.Protocol == v1.ProtocolUDP {
			rv = append(rv, p.NodePort)
		}
	}
	return rv
}

func (f *KubernetesServiceFixture) WithIngressIPs(ips []string) *KubernetesServiceFixture {
	f.svc.Status.LoadBalancer.Ingress = make([]v1.LoadBalancerIngress, len(ips))
	for i, ip := range ips {
		f.svc.Status.LoadBalancer.Ingress[i].IP = ip
	}
	return f
}

func (f *KubernetesServiceFixture) Build() v1.Service {
	return f.svc
}
