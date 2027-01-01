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
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/record"

	"sigs.k8s.io/cloud-provider-azure/pkg/consts"
)

func newInboundService(uid string) *v1.Service {
	return &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "servicegateway-external",
			UID:       types.UID(uid),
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
			},
		},
	}
}

// TestLoadBalancerEnsureTracksExternalService verifies that EnsureLoadBalancer registers an
// external LoadBalancer Service with the engine, so the Service becomes tracked and is reported
// as existing by GetLoadBalancer.
func TestLoadBalancerEnsureTracksExternalService(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	svc := newInboundService("service-uid")
	tracker := newProviderDiffTracker(t, ctrl, fake.NewSimpleClientset(svc))

	lb := NewLoadBalancer(nil)
	assert.NoError(t, lb.SetTracker(tracker))
	assert.False(t, tracker.IsServiceTracked(ServiceName(svc)))

	status, err := lb.EnsureLoadBalancer(context.Background(), "cluster", svc, nil)
	assert.NoError(t, err)
	assert.NotNil(t, status)
	assert.True(t, tracker.IsServiceTracked(ServiceName(svc)))

	_, exists, err := lb.GetLoadBalancer(context.Background(), "cluster", svc)
	assert.NoError(t, err)
	assert.True(t, exists)
}

func TestLoadBalancerCleansDesiredOnlyReservation(t *testing.T) {
	const uid = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	for _, retype := range []bool{false, true} {
		name := "delete"
		if retype {
			name = "retype"
		}
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			svc := newInboundService(uid)
			svc.Annotations = map[string]string{consts.ServiceAnnotationLoadBalancerInternal: consts.TrueAnnotationValue}
			pod := newTestPod("default", "fresh-egress", uid, "10.0.0.1", "10.244.0.5", v1.PodRunning, nil)
			pod.UID = "pod-uid"
			pod.Annotations = map[string]string{consts.PodAnnotationServiceEgressGatewayResourceGroup: "byo-rg"}
			tracker := newProviderDiffTracker(t, ctrl, fake.NewSimpleClientset(svc, pod))
			tracker.K8sResources.Services.Insert(inboundServiceName(uid))
			lb := NewLoadBalancer(nil)
			assert.NoError(t, lb.SetTracker(tracker))
			_, err := lb.EnsureLoadBalancer(context.Background(), "cluster", svc, nil)
			assert.Error(t, err)
			assert.Empty(t, tracker.pendingServiceOps)
			assert.False(t, tracker.NRPResources.LoadBalancers.Has(inboundServiceName(uid)))

			if retype {
				svc.Spec.Type = v1.ServiceTypeClusterIP
			} else {
				deleted := metav1.Now()
				svc.DeletionTimestamp = &deleted
			}
			_, exists, err := lb.GetLoadBalancer(context.Background(), "cluster", svc)
			assert.NoError(t, err)
			assert.True(t, exists, "the upstream controller must reach engine-driven cleanup")
			if exists {
				assert.NoError(t, lb.EnsureLoadBalancerDeleted(context.Background(), "cluster", svc))
			}
			assert.False(t, tracker.IsServiceTracked(inboundServiceName(uid)))
			tracker.podInformerAddPod(pod)
			if assert.Contains(t, tracker.pendingServiceOps, outboundServiceName(uid)) {
				assert.False(t, tracker.pendingServiceOps[outboundServiceName(uid)].Config.IsInbound)
			}
		})
	}
}

// TestLoadBalancerEnsureEchoesExistingStatus pins the echo. The service controller only patches
// when the returned status differs from what it captured before the call, so echoing is what keeps
// it from clearing an ingress IP that updateServiceLoadBalancerStatus already wrote.
func TestLoadBalancerEnsureEchoesExistingStatus(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	svc := newInboundService("service-uid")
	svc.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: "1.2.3.4"}}
	tracker := newProviderDiffTracker(t, ctrl, fake.NewSimpleClientset(svc))

	lb := NewLoadBalancer(nil)
	assert.NoError(t, lb.SetTracker(tracker))

	status, err := lb.EnsureLoadBalancer(context.Background(), "cluster", svc, nil)
	assert.NoError(t, err)
	if !assert.Equal(t, &svc.Status.LoadBalancer, status) {
		t.FailNow()
	}

	// A copy, not an alias: the controller must not be able to mutate the Service through it.
	status.Ingress[0].IP = "9.9.9.9"
	assert.Equal(t, "1.2.3.4", svc.Status.LoadBalancer.Ingress[0].IP)

	// A Service with no IP yet echoes empty, which is what leaves the LB pending until the
	// engine finishes provisioning.
	pending := newInboundService("pending-uid")
	pendingStatus, err := lb.EnsureLoadBalancer(context.Background(), "cluster", pending, nil)
	assert.NoError(t, err)
	assert.Empty(t, pendingStatus.Ingress)
}

// TestLoadBalancerEmitsWarningEventForRejectedService pins the user-visible half of a rejection:
// the Service controller only reports a generic SyncLoadBalancerFailed, so without this Event the
// specific reason (which part of the spec is unsupported) never reaches the user.
func TestLoadBalancerEmitsWarningEventForRejectedService(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*v1.Service)
		reason string
	}{
		{
			name: "frontend port exceeds Azure limit",
			mutate: func(svc *v1.Service) {
				svc.Spec.Ports[0].Port = 65535
			},
			reason: "InvalidFrontendPort",
		},
		{
			name: "named targetPort",
			mutate: func(svc *v1.Service) {
				svc.Spec.Ports[0].TargetPort = intstr.FromString("http")
			},
			reason: "UnsupportedNamedTargetPort",
		},
		{
			name: "internal load balancer",
			mutate: func(svc *v1.Service) {
				svc.Annotations = map[string]string{
					consts.ServiceAnnotationLoadBalancerInternal: consts.TrueAnnotationValue,
				}
			},
			reason: "UnsupportedInternalLoadBalancer",
		},
		{
			name: "source ranges",
			mutate: func(svc *v1.Service) {
				svc.Spec.LoadBalancerSourceRanges = []string{"203.0.113.0/24"}
			},
			reason: "UnsupportedAccessRestriction",
		},
		{
			name: "private link service",
			mutate: func(svc *v1.Service) {
				svc.Annotations = map[string]string{consts.ServiceAnnotationPLSCreation: consts.TrueAnnotationValue}
			},
			reason: "UnsupportedPrivateLinkService",
		},
		{
			name: "load balancer health probes",
			mutate: func(svc *v1.Service) {
				svc.Annotations = map[string]string{
					consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProtocol): "http",
					consts.ServiceAnnotationLoadBalancerHealthProbeRequestPath:                        "/healthz",
				}
			},
			reason: "UnsupportedHealthProbe",
		},
		{
			name: "invalid load balancer IP",
			mutate: func(svc *v1.Service) {
				svc.Annotations = map[string]string{consts.ServiceAnnotationLoadBalancerIPDualStack[false]: "not-an-ip"}
			},
			reason: "InvalidLoadBalancerIP",
		},
		{
			name: "only ineffective annotations appear in sorted order",
			mutate: func(svc *v1.Service) {
				svc.Annotations = map[string]string{
					consts.BuildAnnotationKeyForPort(8080, consts.PortAnnotationNoLBRule): "false",
					consts.ServiceAnnotationLoadBalancerMode:                              "auto",
					consts.ServiceAnnotationDisableLoadBalancerFloatingIP:                 "true",
					consts.ServiceAnnotationAllowedIPRanges:                               "20.0.0.0/8",
					consts.BuildAnnotationKeyForPort(80, consts.PortAnnotationNoLBRule):   "False",
					"example.com/azure-annotation":                                        "ignored",
				}
			},
			reason: "UnsupportedAnnotations",
		},
		{
			name: "reserved public IP tag",
			mutate: func(svc *v1.Service) {
				svc.Annotations = map[string]string{consts.ServiceAnnotationAzurePIPTags: "team=a,K8S-Azure-CCM-Managed=false"}
			},
			reason: "InvalidPIPTags",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			svc := newInboundService("service-uid")
			tt.mutate(svc)

			tracker := newProviderDiffTracker(t, ctrl, fake.NewSimpleClientset(svc))
			recorder := record.NewFakeRecorder(10)
			tracker.SetEventRecorder(recorder)

			lb := NewLoadBalancer(nil)
			assert.NoError(t, lb.SetTracker(tracker))

			_, err := lb.EnsureLoadBalancer(context.Background(), "cluster", svc, nil)
			assert.Error(t, err)
			assert.False(t, tracker.IsServiceTracked(ServiceName(svc)))

			select {
			case event := <-recorder.Events:
				assert.Contains(t, event, v1.EventTypeWarning)
				assert.Contains(t, event, tt.reason)
				if tt.reason == "UnsupportedPrivateLinkService" {
					assert.Contains(t, event, consts.ServiceAnnotationPLSCreation)
				}
				if tt.reason == "UnsupportedHealthProbe" {
					assert.Contains(t, event, consts.ServiceAnnotationLoadBalancerHealthProbeRequestPath+", "+
						consts.BuildHealthProbeAnnotationKeyForPort(80, consts.HealthProbeParamsProtocol))
					assert.Contains(t, event, "readinessProbe")
				}
				if tt.reason == "UnsupportedAnnotations" {
					assert.Contains(t, event, "remove them: "+consts.ServiceAnnotationDisableLoadBalancerFloatingIP+", "+
						consts.ServiceAnnotationLoadBalancerMode+", "+consts.BuildAnnotationKeyForPort(8080, consts.PortAnnotationNoLBRule))
					assert.NotContains(t, event, consts.ServiceAnnotationAllowedIPRanges)
					assert.NotContains(t, event, consts.BuildAnnotationKeyForPort(80, consts.PortAnnotationNoLBRule))
					assert.NotContains(t, event, "example.com")
				}
				assert.Empty(t, recorder.Events, "one rejection must not also emit an ignored-annotation warning")
			default:
				t.Fatalf("expected a %s warning event on the Service", tt.reason)
			}
		})
	}
}

// TestLoadBalancerDoesNotEmitEventWithoutReason keeps the Event path from turning every failure
// into a Service Event: only errors carrying a reason are surfaced.
func TestLoadBalancerDoesNotEmitEventWithoutReason(t *testing.T) {
	ctrl := gomock.NewController(t)
	svc := newInboundService("service-uid")
	tracker := newProviderDiffTracker(t, ctrl, fake.NewSimpleClientset(svc))
	recorder := record.NewFakeRecorder(10)
	tracker.SetEventRecorder(recorder)

	recordWarningEvent(tracker, svc, errors.New("some transient failure"))

	select {
	case event := <-recorder.Events:
		t.Fatalf("unexpected event recorded: %s", event)
	default:
	}
}

// TestRecordWarningEventWithoutRecorder covers the window before the runtime publishes a recorder.
func TestRecordWarningEventWithoutRecorder(t *testing.T) {
	ctrl := gomock.NewController(t)
	svc := newInboundService("service-uid")
	tracker := newProviderDiffTracker(t, ctrl, fake.NewSimpleClientset(svc))

	assert.NotPanics(t, func() {
		recordWarningEvent(tracker, svc, &InboundConfigValidationError{Reason: "R", Message: "m"})
	})
}

// TestLoadBalancerEnsureDeletedSchedulesTeardown pins the cloud-provider deletion entry point.
//
// The Service controller removes its own load-balancer finalizer as soon as this returns nil, so a
// nil return that did not actually schedule teardown loses the deletion: the Azure resources are
// left behind with no Kubernetes object driving their removal.
func TestLoadBalancerEnsureDeletedSchedulesTeardown(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	svc := newInboundService("service-uid")
	tracker := newProviderDiffTracker(t, ctrl, fake.NewSimpleClientset(svc))

	lb := NewLoadBalancer(nil)
	assert.NoError(t, lb.SetTracker(tracker))

	_, err := lb.EnsureLoadBalancer(context.Background(), "cluster", svc, nil)
	assert.NoError(t, err)
	assert.True(t, tracker.IsServiceTracked(ServiceName(svc)))

	assert.NoError(t, lb.EnsureLoadBalancerDeleted(context.Background(), "cluster", svc))

	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	opState, tracked := tracker.pendingServiceOps[ServiceName(svc)]
	if assert.True(t, tracked, "deletion must leave the engine tracking the teardown") {
		assert.Contains(t,
			[]ResourceState{StateDeletionPending, StateDeletionInProgress},
			opState.State,
			"the Service must be moved into a deleting state, not left as-is")
	}
}

// TestLoadBalancerEnsureDeletedRequiresTracker pins that deletion fails loudly when the runtime has
// not published a tracker. Returning nil here would let the Service controller drop its finalizer
// and consider the load balancer deleted while nothing ever tore it down.
func TestLoadBalancerEnsureDeletedRequiresTracker(t *testing.T) {
	lb := NewLoadBalancer(nil)
	err := lb.EnsureLoadBalancerDeleted(context.Background(), "cluster", newInboundService("service-uid"))
	assert.Error(t, err, "an unbound tracker must not report a successful deletion")
}

// TestLoadBalancerEnsureDeletedRejectsUnusableService pins that a Service the engine cannot identify
// is reported as an error rather than silently reported deleted.
func TestLoadBalancerEnsureDeletedRejectsUnusableService(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	tracker := newProviderDiffTracker(t, ctrl, fake.NewSimpleClientset())
	lb := NewLoadBalancer(nil)
	assert.NoError(t, lb.SetTracker(tracker))

	assert.Error(t, lb.EnsureLoadBalancerDeleted(context.Background(), "cluster", nil),
		"a nil Service must be an error, not a silent success")

	noUID := newInboundService("")
	noUID.UID = ""
	assert.Error(t, lb.EnsureLoadBalancerDeleted(context.Background(), "cluster", noUID),
		"a Service without a UID cannot be identified and must not report success")
}
