/*
Copyright 2024 The Kubernetes Authors.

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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/record"

	"sigs.k8s.io/cloud-provider-azure/pkg/consts"
	utilsets "sigs.k8s.io/cloud-provider-azure/pkg/util/sets"
)

// Helper function to create a test DiffTracker
func newTestDiffTracker() *DiffTracker {
	return &DiffTracker{
		NRPResources: NRPState{
			LoadBalancers: utilsets.NewString(),
			NATGateways:   utilsets.NewString(),
			Locations:     make(map[string]NRPLocation),
		},
		K8sResources: K8sState{
			Services: utilsets.NewString(),
			Egresses: utilsets.NewString(),
			Nodes:    make(map[string]Node),
		},
		pendingServiceOps:       make(map[string]*ServiceOperationState),
		pendingEndpoints:        make(map[string][]PendingEndpointUpdate),
		pendingPods:             make(map[string][]PendingPodUpdate),
		pendingServiceDeletions: make(map[string]*PendingServiceDeletion),
		pendingPodDeletions:     make(map[string]*PendingPodDeletion),
		dirtyNICPolicies:        sets.New[string](),
		pendingLocationUpdates:  make(map[string]NRPLocation),
		serviceUpdaterTrigger:   make(chan bool, 1),
		locationsUpdaterTrigger: make(chan bool, 1),
	}
}

func TestPodCleanupNRPOnlyWakeups(t *testing.T) {
	const service = "egress-a-natgw"
	const other = "egress-b-natgw"
	dt := newTestDiffTracker()
	dt.NRPResources.NATGateways.Insert(service, other)
	dt.NRPResources.Locations["10.0.0.1"] = NRPLocation{Addresses: map[string]NRPAddress{
		"10.244.0.7": {Services: utilsets.NewString(service, other)},
		"10.244.0.8": {Services: utilsets.NewString(service)},
	}}
	woken := func() bool {
		select {
		case <-dt.locationsUpdaterTrigger:
			return true
		default:
			return false
		}
	}
	for _, step := range []struct {
		service string
		uid     string
		address string
		wake    bool
	}{
		{uid: "uid-p", address: "10.244.0.7", wake: true},
		{uid: "uid-p", address: "10.244.0.7"},
		{uid: "uid-p", address: "10.244.0.8", wake: true},
		{uid: "uid-p", address: "10.244.0.8"},
		{uid: "uid-replacement", address: "10.244.0.8", wake: true},
		{address: "10.244.0.7", wake: true},
		{service: other, uid: "uid-p", address: "10.244.0.7", wake: true},
		{service: other, uid: "uid-p", address: "10.244.0.7"},
	} {
		name := service
		if step.service != "" {
			name = step.service
		}
		result := dt.DeletePod(name, "10.0.0.1", []string{step.address}, "ns", "p", step.uid)
		assert.True(t, result.Enqueued)
		assert.True(t, result.IsLastPod)
		assert.Equal(t, step.wake, woken(), "uid=%s address=%s", step.uid, step.address)
	}
	group := dt.pendingPodDeletions["ns/p"]
	assert.NotNil(t, group.forUID("uid-replacement"))
	pending := group.forUID("uid-p")
	if !assert.NotNil(t, pending) {
		return
	}
	cleanup, found := pending.cleanupFor(service)
	assert.True(t, found)
	assert.ElementsMatch(t, []string{"10.244.0.7", "10.244.0.8"}, cleanup.Addresses)
	unresolved := *pending
	unresolved.ResolutionPending = true
	dt.pendingPodDeletions["ns/p"] = group.withUID(&unresolved)
	dt.DeletePod(service, "10.0.0.1", []string{"10.244.0.7"}, "ns", "p", "uid-p")
	assert.True(t, woken(), "the first resolution must still schedule discovered work")
	for range 2 {
		dt.DeletePod(service, "10.0.0.1", []string{"10.244.0.7"}, "ns", "legacy", "")
		assert.True(t, woken(), "unknown UIDs retain conservative wakeup behavior")
	}
	assert.Empty(t, dt.podFinalizerGuards)
}

func TestReconcileInboundService(t *testing.T) {
	newService := func(uid string, port int32) *v1.Service {
		return &v1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "test-namespace",
				Name:      "test-service",
				UID:       types.UID(uid),
			},
			Spec: v1.ServiceSpec{
				Ports: []v1.ServicePort{{
					Port:     port,
					Protocol: v1.ProtocolTCP,
				}},
			},
		}
	}

	t.Run("accepts source policies with required constructor dependencies", func(t *testing.T) {
		dt := newProviderDiffTracker(t, gomock.NewController(t), fake.NewSimpleClientset())
		service := newService("service-uid", 80)
		service.Annotations = map[string]string{consts.ServiceAnnotationAllowedIPRanges: "20.0.0.0/8"}

		assert.NoError(t, dt.ReconcileInboundService(service))
		if op := dt.pendingServiceOps[ServiceName(service)]; assert.NotNil(t, op) {
			assert.True(t, nsgPolicyEnabled(op.Config.InboundConfig))
		}
		assert.Empty(t, dt.NRPResources.Locations)
	})

	t.Run("a rejected prefix change cannot replace the serving source policy", func(t *testing.T) {
		service := nsgKubeService("svc-lb", "20.0.0.0/8")
		dt, _, _ := newNSGTestTracker(t, service)
		op := dt.pendingServiceOps["svc-lb"]
		accepted := op.Config.InboundConfig
		service.Annotations[consts.ServiceAnnotationAllowedIPRanges] = "40.0.0.0/8"
		service.Annotations[consts.ServiceAnnotationPIPPrefixIDDualStack[false]] = "/subscriptions/network-sub/resourceGroups/network-rg/providers/Microsoft.Network/publicIPPrefixes/other"
		var rejection *InboundConfigValidationError
		if assert.ErrorAs(t, dt.ReconcileInboundService(service), &rejection) {
			assert.Equal(t, "ServiceGatewayConfigurationRejected", rejection.Reason)
		}
		assert.Same(t, accepted, op.Config.InboundConfig)
		assert.Empty(t, dt.dirtyNICPolicies)
		assert.Empty(t, dt.serviceUpdaterTrigger)
		delete(service.Annotations, consts.ServiceAnnotationPIPPrefixIDDualStack[false])
		assert.NoError(t, dt.ReconcileInboundService(service))
		assert.Equal(t, "40.0.0.0/8", op.Config.InboundConfig.AllowedIPRanges[0].String())
		assert.Empty(t, dt.serviceUpdaterTrigger)
	})

	t.Run("a rejected Public IP move leaves the whole accepted request intact", func(t *testing.T) {
		service := nsgKubeService("svc-lb", "20.0.0.0/8")
		service.Annotations[consts.ServiceAnnotationPIPNameDualStack[false]] = "mine"
		service.Annotations[consts.ServiceAnnotationLoadBalancerResourceGroup] = "other"
		dt, _, _ := newNSGTestTracker(t, service)
		op := dt.pendingServiceOps["svc-lb"]
		op.publicIP = &publicIPBinding{id: publicIPAddressID("network-sub", "other", "Mine"), address: "203.0.113.1"}
		addNSGTestBackend(dt, "svc-lb", "10.0.0.1", "10.1.0.1", "")
		dt.UpdateLocationsAddresses(nsgTestLocationSync(dt, prepareNSGTest(t, dt)))
		op.NSGPrepared = true
		accepted := op.Config.InboundConfig
		for _, change := range []string{"name", "address", "group", "remove", "metadata"} {
			candidate := service.DeepCopy()
			candidate.Spec.Ports[0].Port = 81
			candidate.Annotations[consts.ServiceAnnotationAllowedIPRanges] = "40.0.0.0/8"
			switch change {
			case "name":
				candidate.Annotations[consts.ServiceAnnotationPIPNameDualStack[false]] = "theirs"
			case "address", "group":
				delete(candidate.Annotations, consts.ServiceAnnotationPIPNameDualStack[false])
				candidate.Spec.LoadBalancerIP = "203.0.113.2"
				if change == "group" {
					candidate.Spec.LoadBalancerIP = op.publicIP.address
					candidate.Annotations[consts.ServiceAnnotationLoadBalancerResourceGroup] = "network-rg"
				}
			case "remove":
				delete(candidate.Annotations, consts.ServiceAnnotationPIPNameDualStack[false])
				delete(candidate.Annotations, consts.ServiceAnnotationLoadBalancerResourceGroup)
			case "metadata":
				candidate.Annotations[consts.ServiceAnnotationDNSLabelName] = ""
			}
			var rejection *InboundConfigValidationError
			if assert.ErrorAs(t, dt.ReconcileInboundService(candidate), &rejection, change) {
				assert.Equal(t, "ServiceGatewayConfigurationRejected", rejection.Reason, change)
			}
			assert.Same(t, accepted, op.Config.InboundConfig)
			assert.True(t, op.NSGPrepared)
			assert.Empty(t, dt.dirtyNICPolicies)
			assert.Empty(t, dt.serviceUpdaterTrigger)
		}
		service.Annotations[consts.ServiceAnnotationLoadBalancerResourceGroup] = "OTHER"
		service.Annotations[consts.ServiceAnnotationAllowedIPRanges] = "40.0.0.0/8"
		assert.NoError(t, dt.ReconcileInboundService(service))
		assert.Equal(t, "40.0.0.0/8", op.Config.InboundConfig.AllowedIPRanges[0].String())
		assert.False(t, op.NSGPrepared)
		assert.True(t, dt.dirtyNICPolicies.Has("10.0.0.1"))
		assert.Empty(t, dt.serviceUpdaterTrigger)
		delete(service.Annotations, consts.ServiceAnnotationPIPNameDualStack[false])
		service.Spec.LoadBalancerIP = "203.0.113.1"
		assert.NoError(t, dt.ReconcileInboundService(service))
		assert.Empty(t, dt.serviceUpdaterTrigger, "expressing the same binding by address is not an LB change")
		service.Spec.Ports[0].Port = 81
		assert.NoError(t, dt.ReconcileInboundService(service))
		assert.NotEmpty(t, dt.serviceUpdaterTrigger)
	})

	t.Run("a conflicting selector waits for an in-flight allocation", func(t *testing.T) {
		svc := nsgKubeService("svc-lb", "20.0.0.0/8")
		dt, _, _ := newNSGTestTracker(t, svc)
		dt.NRPResources.LoadBalancers.Delete("svc-lb")
		op := dt.pendingServiceOps["svc-lb"]
		op.State, op.InFlightConfig, op.LastAppliedConfig = StateCreationInProgress, op.LastAppliedConfig, nil
		svc.Annotations[consts.ServiceAnnotationPIPNameDualStack[false]] = "different"
		svc.Annotations[consts.ServiceAnnotationAllowedIPRanges] = "40.0.0.0/8"
		assert.ErrorContains(t, dt.ReconcileInboundService(svc), "in-flight")
		assert.Same(t, op.InFlightConfig.InboundConfig, op.Config.InboundConfig)
	})

	t.Run("adds a new service with provider identity", func(t *testing.T) {
		dt := newTestDiffTracker()
		service := newService("SERVICE-UID", 80)

		err := dt.ReconcileInboundService(service)

		if !assert.NoError(t, err) {
			t.FailNow()
		}
		opState, exists := dt.pendingServiceOps["service-uid-lb"]
		if !assert.True(t, exists) {
			t.FailNow()
		}
		assert.Equal(t, service.Namespace, opState.Config.Namespace)
		assert.Equal(t, service.Name, opState.Config.Name)
		assert.Equal(t, int32(80), opState.Config.InboundConfig.FrontendPorts[0].Port)
	})

	t.Run("updates an already tracked service", func(t *testing.T) {
		dt := newTestDiffTracker()
		oldConfig := NewInboundServiceConfig("service-uid-lb", &InboundConfig{
			FrontendPorts: []PortMapping{{Port: 80, Protocol: string(v1.ProtocolTCP)}},
			BackendPorts:  []PortMapping{{Port: 80, Protocol: string(v1.ProtocolTCP)}},
		})
		dt.pendingServiceOps["service-uid-lb"] = &ServiceOperationState{
			ServiceName:       "service-uid-lb",
			Config:            oldConfig,
			LastAppliedConfig: &oldConfig,
			State:             StateCreated,
		}
		service := newService("service-uid", 443)

		err := dt.ReconcileInboundService(service)

		if !assert.NoError(t, err) {
			t.FailNow()
		}
		opState := dt.pendingServiceOps["service-uid-lb"]
		assert.Equal(t, StateUpdateInProgress, opState.State)
		assert.Equal(t, int32(443), opState.Config.InboundConfig.FrontendPorts[0].Port)
		assert.Equal(t, service.Namespace, opState.Config.Namespace)
		assert.Equal(t, service.Name, opState.Config.Name)
	})

	t.Run("rejects an internal load balancer with event metadata", func(t *testing.T) {
		dt := newTestDiffTracker()
		service := newService("service-uid", 80)
		service.Annotations = map[string]string{
			consts.ServiceAnnotationLoadBalancerInternal: consts.TrueAnnotationValue,
		}

		err := dt.ReconcileInboundService(service)

		var warningErr WarningEventError
		if assert.ErrorAs(t, err, &warningErr) {
			reason, message := warningErr.WarningEvent()
			assert.Equal(t, "UnsupportedInternalLoadBalancer", reason)
			assert.Contains(t, message, consts.ServiceAnnotationLoadBalancerInternal)
		}
		assert.False(t, dt.IsServiceTracked("service-uid-lb"))
	})

	t.Run("ignores a port-less service", func(t *testing.T) {
		dt := newTestDiffTracker()
		service := newService("service-uid", 80)
		service.Spec.Ports = nil

		err := dt.ReconcileInboundService(service)

		assert.NoError(t, err)
		assert.False(t, dt.IsServiceTracked("service-uid-lb"))
	})

	// A port-less Service is dropped without being tracked, so the reconcile that follows it must
	// take the "not yet tracked" branch and add the Service rather than issuing an update against
	// resources that were never provisioned. Only the first half of this sequence was pinned, and
	// the two subtests pass independently even if the recovery never happens.
	t.Run("provisions a previously port-less service once ports appear", func(t *testing.T) {
		dt := newTestDiffTracker()
		service := newService("service-uid", 80)
		service.Spec.Ports = nil

		assert.NoError(t, dt.ReconcileInboundService(service))
		assert.False(t, dt.IsServiceTracked("service-uid-lb"))

		withPorts := newService("service-uid", 80)
		assert.NoError(t, dt.ReconcileInboundService(withPorts))

		assert.True(t, dt.IsServiceTracked("service-uid-lb"),
			"a Service that gains ports must be provisioned, not left behind by the earlier skip")
		opState := dt.pendingServiceOps["service-uid-lb"]
		if assert.NotNil(t, opState, "the Service must be scheduled for creation") {
			assert.Equal(t, StateNotStarted, opState.State,
				"the Service was never provisioned while port-less, so it must be created, not updated")
			if assert.NotNil(t, opState.Config.InboundConfig) {
				assert.Equal(t, []PortMapping{{Port: 80, Protocol: "TCP"}},
					opState.Config.InboundConfig.FrontendPorts,
					"the newly added port must reach the config that is provisioned")
			}
		}
	})

	t.Run("rejects a missing service identity", func(t *testing.T) {
		dt := newTestDiffTracker()

		err := dt.ReconcileInboundService(newService("", 80))

		assert.Error(t, err)
	})
}

func TestDeleteInboundService(t *testing.T) {
	newService := func(uid string) *v1.Service {
		return &v1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "test-namespace",
				Name:      "test-service",
				UID:       types.UID(uid),
			},
		}
	}

	t.Run("deletes the lowercased inbound service identity", func(t *testing.T) {
		dt := newTestDiffTracker()
		dt.NRPResources.LoadBalancers.Insert("service-uid-lb")

		err := dt.DeleteInboundService(newService("SERVICE-UID"))

		if !assert.NoError(t, err) {
			t.FailNow()
		}
		opState, exists := dt.pendingServiceOps["service-uid-lb"]
		if !assert.True(t, exists) {
			t.FailNow()
		}
		assert.True(t, opState.Config.IsInbound)
		assert.Equal(t, StateDeletionInProgress, opState.State)
	})

	t.Run("ignores an inbound service absent from engine and NRP state", func(t *testing.T) {
		dt := newTestDiffTracker()

		err := dt.DeleteInboundService(newService("service-uid"))

		assert.NoError(t, err)
		assert.False(t, dt.IsServiceTracked("service-uid-lb"))
	})

	t.Run("a finalizer alone cannot start cleanup for an untracked UID", func(t *testing.T) {
		dt := newTestDiffTracker()
		svc := newService("service-uid")
		svc.Finalizers = []string{ServiceGatewayServiceCleanupFinalizer}
		assert.NoError(t, dt.DeleteInboundService(svc))
		assert.Empty(t, dt.pendingServiceOps)
		assert.Empty(t, dt.serviceUpdaterTrigger)
	})

	t.Run("the Kubernetes finalizer alone only releases the reservation", func(t *testing.T) {
		dt := newTestDiffTracker()
		svc := newService("service-uid")
		svc.Finalizers = []string{"service.kubernetes.io/load-balancer-cleanup"}
		dt.K8sResources.Services.Insert(ServiceName(svc))
		assert.NoError(t, dt.DeleteInboundService(svc))
		assert.False(t, dt.IsServiceTracked(ServiceName(svc)))
		assert.Empty(t, dt.serviceUpdaterTrigger)
	})

	t.Run("rejects a missing service identity", func(t *testing.T) {
		dt := newTestDiffTracker()

		err := dt.DeleteInboundService(newService(""))

		assert.Error(t, err)
	})
}

// TestEngineAddService_NewService tests adding a new service that doesn't exist in NRP
func TestEngineAddService_NewService(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "service-1"

	// Execute
	assert.NoError(t, dt.AddService(NewInboundServiceConfig(serviceName, nil)))

	// Verify service is tracked
	opState, exists := dt.pendingServiceOps[serviceName]
	assert.True(t, exists, "Service should be tracked")
	assert.Equal(t, serviceName, opState.ServiceName)
	assert.True(t, opState.Config.IsInbound)
	assert.Equal(t, StateNotStarted, opState.State)
	assert.Equal(t, 0, opState.RetryCount)

	// Verify trigger was sent
	select {
	case <-dt.serviceUpdaterTrigger:
		// Expected
	default:
		t.Error("Expected ServiceUpdater trigger")
	}
}

// TestEngineAddService_ExistsInNRP tests adding a service that already exists in NRP
func TestEngineAddService_ExistsInNRP(t *testing.T) {
	dt := newProviderDiffTracker(t, gomock.NewController(t), fake.NewSimpleClientset())
	serviceName := "service-2"

	// Setup: service already exists in NRP
	dt.NRPResources.LoadBalancers.Insert(serviceName)

	// Execute
	config := NewInboundServiceConfig(serviceName, makeInboundConfig(80))
	assert.NoError(t, dt.AddService(config))

	op := dt.pendingServiceOps[serviceName]
	if !assert.NotNil(t, op) {
		return
	}
	assert.Equal(t, StateCreated, op.State)
	assert.Equal(t, config, op.Config)

	// Verify no trigger
	select {
	case <-dt.serviceUpdaterTrigger:
		t.Error("Unexpected ServiceUpdater trigger")
	default:
		// Expected
	}
}

// TestEngineAddService_AlreadyTracked tests adding a service that's already being created
func TestEngineAddService_AlreadyTracked(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "service-3"

	// Setup: service already tracked
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName,
		Config:      NewInboundServiceConfig(serviceName, nil),
		State:       StateCreationInProgress,
		RetryCount:  0,
	}

	// Execute
	assert.NoError(t, dt.AddService(NewInboundServiceConfig(serviceName, nil)))

	// Verify state unchanged
	opState := dt.pendingServiceOps[serviceName]
	assert.Equal(t, StateCreationInProgress, opState.State)

	// Verify no trigger
	select {
	case <-dt.serviceUpdaterTrigger:
		t.Error("Unexpected ServiceUpdater trigger")
	default:
		// Expected
	}
}

// TestEngineDeleteService_NoLocations tests deleting a service without locations
func TestEngineDeleteService_NoLocations(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "service-4"

	// Setup: service exists in NRP
	dt.NRPResources.LoadBalancers.Insert(serviceName)

	// Execute
	dt.DeleteService(serviceName, true, false)

	// Verify service is tracked for deletion
	opState, exists := dt.pendingServiceOps[serviceName]
	assert.True(t, exists, "Service should be tracked for deletion")
	assert.Equal(t, StateDeletionInProgress, opState.State)

	// Verify trigger was sent
	select {
	case <-dt.serviceUpdaterTrigger:
		// Expected
	default:
		t.Error("Expected ServiceUpdater trigger")
	}
}

// TestEngineDeleteService_WithLocations tests deleting a service that has locations
func TestEngineDeleteService_WithLocations(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "service-5"

	// Setup: service exists in NRP
	dt.NRPResources.NATGateways.Insert(serviceName)

	// Setup: Add a location that contains this service
	locationKey := "node1-10.0.0.1"
	dt.NRPResources.Locations[locationKey] = NRPLocation{
		Addresses: map[string]NRPAddress{
			"10.0.0.1": {
				Services: utilsets.NewString(serviceName),
			},
		},
	}

	// Execute
	dt.DeleteService(serviceName, false, false)

	// Verify service is in pending deletions (not immediate deletion)
	pendingDel, exists := dt.pendingServiceDeletions[serviceName]
	assert.True(t, exists, "Service should be in pending deletions")
	if exists {
		assert.Equal(t, serviceName, pendingDel.ServiceName)
		assert.False(t, pendingDel.IsInbound)
	}

	// Verify no immediate trigger
	select {
	case <-dt.serviceUpdaterTrigger:
		t.Error("Unexpected ServiceUpdater trigger - should wait for locations to clear")
	default:
		// Expected
	}
}

// TestEngineUpdateEndpoints_ServiceCreating tests endpoint buffering during service creation
func TestEngineUpdateEndpoints_ServiceCreating(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "service-7"

	// Setup: service is being created
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName,
		Config:      NewInboundServiceConfig(serviceName, nil),
		State:       StateCreationInProgress,
		RetryCount:  0,
	}

	// Execute
	oldEndpoints := map[string]string{}
	newEndpoints := map[string]string{"10.0.0.1": "node1"}
	dt.UpdateEndpoints(serviceName, oldEndpoints, newEndpoints)

	// Verify the endpoints were buffered WITH their contents. Asserting only len>0 cannot
	// distinguish a correctly buffered update from one that dropped the address map or the
	// removal side: on promotion the engine replays exactly what was buffered, so a nil
	// OldPodIPToNodeIP would silently leak an address that should have been drained.
	buffered, exists := dt.pendingEndpoints[serviceName]
	assert.True(t, exists, "Endpoints should be buffered")
	if assert.Len(t, buffered, 1, "exactly the one update must be buffered") {
		assert.Equal(t, newEndpoints, buffered[0].PodIPToNodeIP,
			"the buffered update must carry the new endpoint map")
		assert.Equal(t, oldEndpoints, buffered[0].OldPodIPToNodeIP,
			"the buffered update must carry the old endpoint map so removals replay correctly")
	}

	// Verify no immediate trigger
	select {
	case <-dt.locationsUpdaterTrigger:
		t.Error("Unexpected LocationsUpdater trigger - endpoints should be buffered")
	default:
		// Expected
	}
}

// TestEngineOnServiceCreationComplete_Failure tests failed service creation callback
func TestEngineOnServiceCreationComplete_Failure(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "service-9"

	// Setup: service is being created
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName,
		Config:      NewInboundServiceConfig(serviceName, nil),
		State:       StateCreationInProgress,
		RetryCount:  0,
	}

	// Execute
	dt.OnServiceCreationComplete(serviceName, false, nil)

	// Verify retry count increased
	opState, exists := dt.pendingServiceOps[serviceName]
	assert.True(t, exists, "Failed service should remain in pending")
	assert.Greater(t, opState.RetryCount, 0, "Retry count should increase")
}

// TestEngineAddPod_ServiceCreating tests pod buffering during service creation
func TestPodRegistrationNoOpPreservesCleanupProgress(t *testing.T) {
	const service, location, address = "egress-a-natgw", "10.0.0.1", "10.244.0.7"
	for _, state := range []string{
		"ready", "updating", "recovered", "cleanup_only", "cleanup_other_UID",
		"identity_refresh", "gateway_revival", "unresolved", "unknown_verification", "other_service_wait",
	} {
		t.Run(state, func(t *testing.T) {
			dt := newTestDiffTracker()
			dt.NRPResources.NATGateways.Insert(service)
			dt.pendingServiceOps[service] = &ServiceOperationState{
				ServiceName: service, Config: NewOutboundServiceConfig(service, nil), State: StateCreated,
			}
			dt.AddPodWithUID(service, "ns/p", "uid-old", location, address)
			dt.UpdateLocationsAddresses(dt.GetSyncLocationsAddresses())
			uid, wantWake := "uid-old", false
			switch state {
			case "updating":
				dt.pendingServiceOps[service].State = StateUpdateInProgress
			case "recovered":
				delete(dt.pendingServiceOps, service)
			case "cleanup_only":
				dt.pendingPodDeletions["ns/p"] = &PendingPodDeletion{
					Namespace: "ns", Name: "p", UID: uid, ServiceName: service, Addresses: []string{address},
				}
				wantWake = true
			case "cleanup_other_UID":
				dt.pendingPodDeletions["ns/p"] = &PendingPodDeletion{
					Namespace: "ns", Name: "p", UID: "uid-departed", ServiceName: "earlier-natgw", IsLastPod: true,
					OtherUIDs: map[string]*PendingPodDeletion{
						uid: {Namespace: "ns", Name: "p", UID: uid, ServiceName: service, Addresses: []string{address}},
					},
				}
				wantWake = true
			case "identity_refresh":
				uid, wantWake = "uid-new", true
			case "gateway_revival":
				dt.DeletePod(service, location, []string{address}, "ns", "p", uid)
				assert.Equal(t, StateDeletionPending, dt.pendingServiceOps[service].State)
				wantWake = true
			case "unresolved":
				dt.pendingPodDeletions["ns/p"] = &PendingPodDeletion{
					Namespace: "ns", Name: "p", UID: uid, ResolutionPending: true, ResolutionAddresses: []string{address},
				}
			case "unknown_verification":
				dt.pendingPodDeletions["ns/p"] = &PendingPodDeletion{
					Namespace: "ns", Name: "p", UID: uid, VerifyUnknownEgressDrain: true,
				}
			case "other_service_wait":
				dt.pendingPodDeletions["ns/p"] = &PendingPodDeletion{
					Namespace: "ns", Name: "p", UID: uid,
					ServiceCleanup: map[string]podCleanupState{"earlier-natgw": {WaitForServiceDeletion: true}},
				}
			}
			select {
			case <-dt.locationsUpdaterTrigger:
			default:
			}
			dt.AddPodWithUID(service, "ns/p", uid, location, address)
			woke := false
			select {
			case <-dt.locationsUpdaterTrigger:
				woke = true
			default:
			}
			assert.Equal(t, wantWake, woke)
			assert.Equal(t, uid, dt.K8sResources.Nodes[location].Pods[address].OutboundPodUID)
			switch state {
			case "cleanup_only", "gateway_revival":
				assert.NotContains(t, dt.pendingPodDeletions, "ns/p")
			case "cleanup_other_UID":
				assert.Nil(t, dt.pendingPodDeletions["ns/p"].forUID(uid))
				assert.True(t, dt.pendingPodDeletions["ns/p"].waitsForService("earlier-natgw"))
			case "unresolved":
				assert.True(t, dt.pendingPodDeletions["ns/p"].ResolutionPending)
			case "unknown_verification":
				assert.True(t, dt.pendingPodDeletions["ns/p"].VerifyUnknownEgressDrain)
			case "other_service_wait":
				assert.True(t, dt.pendingPodDeletions["ns/p"].waitsForService("earlier-natgw"))
			}
			for range 8 {
				dt.AddPodWithUID(service, "ns/p", uid, location, address)
				select {
				case <-dt.locationsUpdaterTrigger:
					t.Fatal("unchanged registration must not schedule another location pass")
				default:
				}
			}
			count, _ := dt.outboundIdentityPodRefCount.Load(service)
			assert.Equal(t, 1, count)
			assert.Empty(t, dt.podFinalizerGuards)
		})
	}
}

func TestPodRegistrationBufferIsIdempotent(t *testing.T) {
	const service = "egress-a-natgw"
	for _, state := range []string{"new", "not_started", "creating", "deleting", "failed_delete"} {
		t.Run(state, func(t *testing.T) {
			dt := newTestDiffTracker()
			if state != "new" {
				op := &ServiceOperationState{
					ServiceName: service, Config: NewOutboundServiceConfig(service, nil), State: StateNotStarted,
				}
				switch state {
				case "creating":
					op.State = StateCreationInProgress
				case "deleting":
					op.State = StateDeletionInProgress
				case "failed_delete":
					op.State, op.RetryCount = StateDeletionPending, 1
				}
				dt.pendingServiceOps[service] = op
			}
			for range 32 {
				dt.AddPodWithUID(service, "ns/p", "uid-old", "10.0.0.1", "10.244.0.7")
				dt.AddPodWithUID(service, "ns/p", "uid-old", "fd00::1", "fd00::7")
			}
			assert.Len(t, dt.pendingPods[service], 2)
			dt.AddPodWithUID(service, "ns/p", "uid-new", "10.0.0.1", "10.244.0.7")
			dt.AddPodWithUID(service, "ns/p", "uid-old", "10.0.0.2", "10.244.0.7")
			dt.AddPodWithUID(service, "ns/p", "uid-old", "10.0.0.1", "10.244.0.8")
			dt.AddPod(service, "ns/legacy-p", "10.0.0.1", "10.244.0.9")
			dt.AddPod(service, "ns/legacy-q", "10.0.0.1", "10.244.0.9")
			assert.Len(t, dt.pendingPods[service], 7, "distinct UID, location, address or legacy Pod key must remain separate")
			dt.DeletePodForReplacement(service, "10.0.0.1", []string{"10.244.0.7"}, "ns", "p", "uid-old")
			assert.Len(t, dt.pendingPods[service], 6)
			foundReplacement := false
			for _, pending := range dt.pendingPods[service] {
				foundReplacement = foundReplacement || pending.PodKey == "ns/p" && pending.PodUID == "uid-new"
			}
			assert.True(t, foundReplacement)
			assert.Empty(t, dt.podFinalizerGuards)
		})
	}
}

func TestEngineAddPod_ServiceCreating(t *testing.T) {
	dt := newTestDiffTracker()
	egressName := "egress-2"

	// Setup: service is being created
	dt.pendingServiceOps[egressName] = &ServiceOperationState{
		ServiceName: egressName,
		Config:      NewOutboundServiceConfig(egressName, nil),
		State:       StateCreationInProgress,
		RetryCount:  0,
	}

	// Execute
	dt.AddPod(egressName, "ns1/pod2", "node2", "10.0.0.2")

	// Verify the pod was buffered WITH its identity and address. len>0 alone cannot detect
	// buffering the wrong pod or losing the address, either of which registers the wrong IP in
	// Azure when the buffer is replayed on promotion.
	buffered, exists := dt.pendingPods[egressName]
	assert.True(t, exists, "Pods should be buffered")
	if assert.Len(t, buffered, 1, "exactly the one pod must be buffered") {
		assert.Equal(t, "ns1/pod2", buffered[0].PodKey, "the buffered entry must identify the pod")
		assert.Equal(t, "10.0.0.2", buffered[0].Address, "the buffered entry must carry the pod address")
		assert.Equal(t, "node2", buffered[0].Location, "the buffered entry must carry the node location")
	}

	// Verify no immediate trigger
	select {
	case <-dt.locationsUpdaterTrigger:
		t.Error("Unexpected LocationsUpdater trigger - pods should be buffered")
	default:
		// Expected
	}
}

// TestDeletePod_BufferedStaleDeleteKeepsSameIPReplacement checks that a delayed delete for one
// buffered pod does not cancel a different pod that reused the same IP while both are buffered for an
// in-flight egress service, which would strand the live replacement without egress.
func TestDeletePod_BufferedStaleDeleteKeepsSameIPReplacement(t *testing.T) {
	dt := newTestDiffTracker()
	const (
		egressName = "egress-reuse"
		location   = "10.0.0.1"
		address    = "10.244.0.11"
	)

	// Service is mid-creation, so pods buffer rather than reaching live state.
	dt.pendingServiceOps[egressName] = &ServiceOperationState{
		ServiceName: egressName,
		Config:      NewOutboundServiceConfig(egressName, nil),
		State:       StateCreationInProgress,
	}

	// Old pod buffers the address; its IP is then reused by a new pod that also buffers it.
	dt.AddPod(egressName, "ns1/old-pod", location, address)
	dt.AddPod(egressName, "ns1/new-pod", location, address)
	assert.Len(t, dt.pendingPods[egressName], 2, "both pods must be buffered")

	// A delayed delete for the OLD pod arrives.
	dt.DeletePod(egressName, location, []string{address}, "ns1", "old-pod", "uid-old")

	buffered := dt.pendingPods[egressName]
	if assert.Len(t, buffered, 1, "only the old pod's buffered entry must be cancelled, not the same-IP replacement") {
		assert.Equal(t, "ns1/new-pod", buffered[0].PodKey,
			"the same-IP replacement pod must remain buffered so it still gets egress on creation")
	}
}

// TestDeletePod_BufferedDeleteWithoutIdentityCancelsByAddress checks the identity-less fallback: a
// caller with no namespace/name cancels buffered entries by (location,address).
func TestDeletePod_BufferedDeleteWithoutIdentityCancelsByAddress(t *testing.T) {
	dt := newTestDiffTracker()
	const (
		egressName = "egress-noident"
		location   = "10.0.0.1"
		address    = "10.244.0.12"
	)

	dt.pendingServiceOps[egressName] = &ServiceOperationState{
		ServiceName: egressName,
		Config:      NewOutboundServiceConfig(egressName, nil),
		State:       StateCreationInProgress,
	}
	dt.AddPod(egressName, "ns1/pod", location, address)
	assert.Len(t, dt.pendingPods[egressName], 1)

	// Empty namespace/name -> address-only cancellation.
	dt.DeletePod(egressName, location, []string{address}, "", "", "")

	assert.Empty(t, dt.pendingPods[egressName], "an identity-less delete must still cancel the buffered entry by address")
}

func TestAddPod_ReplayOfALiveStartupPodIsNotBuffered(t *testing.T) {
	const (
		identity = "byo-rejected"
		location = "10.0.0.1"
	)
	startedPending := func(parked bool, pods map[string]string) *DiffTracker {
		dt := newTestDiffTracker()
		dt.pendingServiceOps[identity] = &ServiceOperationState{ServiceName: identity, Config: NewOutboundServiceConfig(identity, nil),
			State: StateNotStarted, RetryCount: 1, CreationRejected: !parked, RetriesExhausted: parked}
		for address, name := range pods {
			assert.NoError(t, dt.updateK8sPodLocked(UpdatePodInputType{PodOperation: Add, PublicOutboundIdentity: identity,
				PodKey: "ns/" + name, PodUID: name + "-uid", Location: location, Address: address}))
		}
		for address, name := range pods {
			dt.AddPodWithUID(identity, "ns/"+name, name+"-uid", location, address)
		}
		assert.Empty(t, dt.pendingPods[identity], "a live pod must not also be buffered")
		return dt
	}

	for name, parked := range map[string]bool{"rejected": false, "parked": true} {
		t.Run(name+": deleting the only pod deletes the identity", func(t *testing.T) {
			dt := startedPending(parked, map[string]string{"10.244.0.5": "pod"})

			assert.True(t, dt.DeletePod(identity, location, []string{"10.244.0.5"}, "ns", "pod", "pod-uid").IsLastPod)
			assert.NotContains(t, dt.K8sResources.Nodes[location].Pods, "10.244.0.5")
			_, counted := dt.outboundIdentityPodRefCount.Load(identity)
			assert.False(t, counted, "the deleted pod must not keep the identity's ref-count")
			assert.Equal(t, StateDeletionPending, dt.pendingServiceOps[identity].State)
		})
	}

	t.Run("a pod that reused a start-up pod's address takes it over", func(t *testing.T) {
		dt := startedPending(false, map[string]string{"10.244.0.5": "old"})
		dt.AddPodWithUID(identity, "ns/new", "new-uid", location, "10.244.0.5")
		assert.Empty(t, dt.pendingPods[identity])

		assert.True(t, dt.DeletePod(identity, location, []string{"10.244.0.5"}, "ns", "new", "new-uid").IsLastPod,
			"the new pod's delete must remove the address it took over")
		assert.NotContains(t, dt.K8sResources.Nodes[location].Pods, "10.244.0.5")
	})

	t.Run("a deleted pod is not published once the identity is created", func(t *testing.T) {
		dt := startedPending(false, map[string]string{"10.244.0.5": "deleted", "10.244.0.6": "live"})

		assert.False(t, dt.DeletePod(identity, location, []string{"10.244.0.5"}, "ns", "deleted", "deleted-uid").IsLastPod)
		dt.pendingServiceOps[identity].State = StateCreated
		addresses := dt.GetSyncLocationsAddresses().Locations[location].Addresses
		if deleted, ok := addresses["10.244.0.5"]; ok {
			assert.False(t, deleted.ServiceRef.Has(identity), "the deleted pod's address must not be published")
		}
		if assert.Contains(t, addresses, "10.244.0.6") {
			assert.True(t, addresses["10.244.0.6"].ServiceRef.Has(identity))
		}
	})
}

// makeInboundConfig builds an InboundConfig with the given TCP frontend ports
// and matching backend ports, for tests.
func makeInboundConfig(frontendPorts ...int32) *InboundConfig {
	cfg := &InboundConfig{}
	for _, p := range frontendPorts {
		cfg.FrontendPorts = append(cfg.FrontendPorts, PortMapping{Port: p, Protocol: "TCP"})
		cfg.BackendPorts = append(cfg.BackendPorts, PortMapping{Port: p, Protocol: "TCP"})
	}
	return cfg
}

func TestInboundConfig_Equals(t *testing.T) {
	a := makeInboundConfig(80, 443)
	b := makeInboundConfig(80, 443)
	assert.True(t, a.Equals(b), "identical configs should be equal")

	c := makeInboundConfig(80, 8080)
	assert.False(t, a.Equals(c), "different ports should be unequal")

	d := makeInboundConfig(443, 80)
	assert.False(t, a.Equals(d), "ordered comparison: reversed ports must be unequal")

	assert.True(t, (*InboundConfig)(nil).Equals(nil), "nil-nil equal")
	assert.False(t, a.Equals(nil), "non-nil vs nil unequal")
}

// TestEngineUpdateService_NewServiceFallsThrough verifies UpdateService delegates
// to AddService when the service is not yet known.
func TestEngineUpdateService_NewServiceFallsThrough(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "svc-update-new"

	assert.NoError(t, dt.UpdateService(NewInboundServiceConfig(serviceName, makeInboundConfig(80))))

	opState, exists := dt.pendingServiceOps[serviceName]
	assert.True(t, exists, "service should be tracked via AddService fallthrough")
	assert.Equal(t, StateNotStarted, opState.State)

	select {
	case <-dt.serviceUpdaterTrigger:
	default:
		t.Error("expected serviceUpdater trigger")
	}
}

func assertUpdateServiceLocks(t *testing.T, dt *DiffTracker, wantMessages ...string) func() {
	t.Helper()
	lockAtMessage := map[string]bool{
		"Delegated untracked service update to add":                           false,
		"Added service request":                                               true,
		"Created tracking entry for existing service update":                  true,
		"Scheduled service update":                                            true,
		"Skipped endpoint cache replay because dependencies are unavailable":  true,
		"Buffered service recreate intent during deletion":                    false,
		"Sent service updater trigger":                                        false,
		"Overwrote desired service config":                                    true,
		"Skipped unchanged service config":                                    true,
		"Skipped parked service with unchanged spec":                          true,
		"Reattempted service creation after terminal failure and spec change": true,
		"Overwrote desired config while service is updating":                  true,
		"Found unknown service operation state while updating service":        true,
	}
	var messages []string
	dt.logger = funcr.New(func(_, message string) {
		for marker, wantLocked := range lockAtMessage {
			if !strings.Contains(message, marker) {
				continue
			}
			messages = append(messages, marker)
			unlocked := dt.mu.TryLock()
			if unlocked {
				dt.mu.Unlock()
			}
			assert.Equal(t, !wantLocked, unlocked, "lock state at %q", marker)
			break
		}
	}, funcr.Options{Verbosity: 5})
	return func() {
		t.Helper()
		assert.Equal(t, wantMessages, messages)
		if !dt.mu.TryLock() {
			t.Error("UpdateService must return without holding its state lock")
			return
		}
		dt.mu.Unlock()
	}
}

func TestEngineUpdateService_ReleasesLockOnPanic(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := inboundServiceName("svc-update-panic")
	dt.NRPResources.LoadBalancers.Insert(serviceName)
	dt.logger = funcr.New(func(_, message string) {
		if strings.Contains(message, "Created tracking entry for existing service update") {
			panic("test logger panic")
		}
	}, funcr.Options{Verbosity: 5})

	assert.PanicsWithValue(t, "test logger panic", func() {
		_ = dt.UpdateService(NewInboundServiceConfig(serviceName, makeInboundConfig(80)))
	})
	if !dt.mu.TryLock() {
		t.Fatal("UpdateService must release its state lock when unwinding a panic")
	}
	dt.mu.Unlock()
}

// TestEngineUpdateService_NoOpWhenConfigUnchanged verifies that an UpdateService call
// matching LastAppliedConfig does NOT change state and does NOT fire a trigger.
func TestEngineUpdateService_NoOpWhenConfigUnchanged(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "svc-update-noop"
	cfg := NewInboundServiceConfig(serviceName, makeInboundConfig(80))

	applied := cfg
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName:       serviceName,
		Config:            cfg,
		LastAppliedConfig: &applied,
		State:             StateCreated,
	}

	assert.NoError(t, dt.UpdateService(cfg))

	opState := dt.pendingServiceOps[serviceName]
	assert.Equal(t, StateCreated, opState.State, "state should remain Created")
	select {
	case <-dt.serviceUpdaterTrigger:
		t.Error("expected NO trigger for no-op update")
	default:
	}
}

// TestEngineUpdateService_PortChangeSchedulesUpdate verifies a port change on a
// service in StateCreated transitions to StateUpdateInProgress and triggers the updater.
func TestEngineUpdateService_PortChangeSchedulesUpdate(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "svc-update-port"
	oldCfg := NewInboundServiceConfig(serviceName, makeInboundConfig(80))

	appliedCopy := oldCfg
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName:       serviceName,
		Config:            oldCfg,
		LastAppliedConfig: &appliedCopy,
		State:             StateCreated,
	}

	newCfg := NewInboundServiceConfig(serviceName, makeInboundConfig(8080))
	assert.NoError(t, dt.UpdateService(newCfg))

	opState := dt.pendingServiceOps[serviceName]
	assert.Equal(t, StateUpdateInProgress, opState.State)
	assert.True(t, opState.Config.InboundConfig.Equals(newCfg.InboundConfig))

	select {
	case <-dt.serviceUpdaterTrigger:
	default:
		t.Error("expected serviceUpdater trigger")
	}
}

// TestEngineUpdateService_IgnoredDuringDeletion verifies UpdateService is a no-op when
// the service is already being deleted.
func TestEngineUpdateService_IgnoredDuringDeletion(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "svc-update-deleting"
	cfg := NewInboundServiceConfig(serviceName, makeInboundConfig(80))
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName,
		Config:      cfg,
		State:       StateDeletionPending,
	}

	assert.NoError(t, dt.UpdateService(NewInboundServiceConfig(serviceName, makeInboundConfig(8080))))

	opState := dt.pendingServiceOps[serviceName]
	assert.Equal(t, StateDeletionPending, opState.State, "deletion state must not be overwritten")
	select {
	case <-dt.serviceUpdaterTrigger:
		t.Error("expected NO trigger when service is being deleted")
	default:
	}
}

// TestEngineUpdateService_OverwritesConfigDuringCreation verifies that an UpdateService
// call during creation simply overwrites the desired Config, with no state change.
func TestEngineUpdateService_OverwritesConfigDuringCreation(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "svc-update-during-create"
	oldCfg := NewInboundServiceConfig(serviceName, makeInboundConfig(80))
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName,
		Config:      oldCfg,
		State:       StateCreationInProgress,
	}

	newCfg := NewInboundServiceConfig(serviceName, makeInboundConfig(8080))
	assert.NoError(t, dt.UpdateService(newCfg))

	opState := dt.pendingServiceOps[serviceName]
	assert.Equal(t, StateCreationInProgress, opState.State)
	assert.True(t, opState.Config.InboundConfig.Equals(newCfg.InboundConfig),
		"Config should be overwritten with the latest desired state")
}

// TestIsServiceTracked covers the four code paths.
func TestIsServiceTracked(t *testing.T) {
	dt := newTestDiffTracker()
	assert.False(t, dt.IsServiceTracked("missing"))

	dt.NRPResources.LoadBalancers.Insert("lb-1")
	assert.True(t, dt.IsServiceTracked("lb-1"))

	dt.NRPResources.NATGateways.Insert("nat-1")
	assert.True(t, dt.IsServiceTracked("nat-1"))

	dt.pendingServiceOps["pending-1"] = &ServiceOperationState{ServiceName: "pending-1"}
	assert.True(t, dt.IsServiceTracked("pending-1"))
}

// TestIsServiceReady_StateUpdateInProgress verifies that a service in StateUpdateInProgress
// is considered ready by the location-sync layer (LB and SGW Service entry are stable
// during port-only updates).
func TestIsServiceReady_StateUpdateInProgress(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "svc-ready-update"
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName,
		Config:      NewInboundServiceConfig(serviceName, makeInboundConfig(80)),
		State:       StateUpdateInProgress,
	}
	assert.True(t, dt.isServiceReadyToSync(serviceName, true), "StateUpdateInProgress should be ready for inbound sync")

	// And StateCreated should still work.
	dt.pendingServiceOps[serviceName].State = StateCreated
	assert.True(t, dt.isServiceReadyToSync(serviceName, true), "StateCreated should be ready for inbound sync")

	// StateCreationInProgress should NOT be ready.
	dt.pendingServiceOps[serviceName].State = StateCreationInProgress
	assert.False(t, dt.isServiceReadyToSync(serviceName, true), "StateCreationInProgress should NOT be ready")
}

// TestEngineDeleteService_DuringUpdate verifies that DeleteService transitions a
// StateUpdateInProgress service to StateDeletionPending and PRESERVES InFlightConfig.
//
// Preserving it is load-bearing: OnServiceCreationComplete's preempt uses InFlightConfig to
// recognise the in-flight update's completion and route it to deletion, clearing the field itself
// (see the StateUpdateInProgress case in DeleteService). Clearing it here instead would strand the
// completion and leak the Load Balancer, public IP and ServiceGateway registration.
func TestEngineDeleteService_DuringUpdate(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "svc-delete-during-update"
	cfg := NewInboundServiceConfig(serviceName, makeInboundConfig(80))
	inflight := cfg
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName:    serviceName,
		Config:         cfg,
		InFlightConfig: &inflight,
		State:          StateUpdateInProgress,
	}
	dt.NRPResources.LoadBalancers.Insert(serviceName)
	// Pre-populate a location so deletion goes to pending (vs immediate StateDeletionInProgress)
	dt.NRPResources.Locations["loc1"] = NRPLocation{
		Addresses: map[string]NRPAddress{
			"10.0.0.1": {Services: utilsets.NewString(serviceName)},
		},
	}

	dt.DeleteService(serviceName, true, false)

	opState := dt.pendingServiceOps[serviceName]
	assert.Equal(t, StateDeletionPending, opState.State, "should transition to DeletionPending")
	assert.NotNil(t, opState.InFlightConfig, "InFlightConfig must be preserved so OnServiceCreationComplete preempt routes to deletion")

	_, queued := dt.pendingServiceDeletions[serviceName]
	assert.True(t, queued, "service should be queued in pendingServiceDeletions")
}

// TestEngineOnServiceCreationComplete_DeletionPendingAfterUpdate verifies that when an
// update completes (success or failure) but DeleteService raced to StateDeletionPending,
// the deletion flow takes over uniformly via the preempt block at the top of
// OnServiceCreationComplete.
func TestEngineOnServiceCreationComplete_DeletionPendingAfterUpdate(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "svc-update-then-delete"
	cfg := NewInboundServiceConfig(serviceName, makeInboundConfig(80))
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName,
		Config:      cfg,
		State:       StateDeletionPending, // simulating: DeleteService ran during update
	}
	// No locations -> immediate deletion should be triggered
	dt.pendingServiceDeletions[serviceName] = &PendingServiceDeletion{ServiceName: serviceName, IsInbound: true}

	dt.OnServiceCreationComplete(serviceName, true, nil)

	opState := dt.pendingServiceOps[serviceName]
	assert.Equal(t, StateDeletionInProgress, opState.State, "should advance to DeletionInProgress when no locations remain")

	_, stillPending := dt.pendingServiceDeletions[serviceName]
	assert.False(t, stillPending, "pendingServiceDeletions entry should be consumed")
}

// TestEngineOnServiceCreationComplete_UpdateFailureKeepsState verifies that on update
// failure with state still in StateUpdateInProgress, the state is NOT reset (caller will
// retry from StateUpdateInProgress).
func TestEngineOnServiceCreationComplete_UpdateFailureKeepsState(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "svc-update-failure"
	cfg := NewInboundServiceConfig(serviceName, makeInboundConfig(80))
	inflight := cfg
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName:    serviceName,
		Config:         cfg,
		InFlightConfig: &inflight,
		State:          StateUpdateInProgress,
	}

	dt.OnServiceCreationComplete(serviceName, false, assertErr("simulated"))

	opState := dt.pendingServiceOps[serviceName]
	assert.Equal(t, StateUpdateInProgress, opState.State, "state must remain StateUpdateInProgress for retry")
	assert.Equal(t, 1, opState.RetryCount, "retry count incremented")
	assert.Nil(t, opState.InFlightConfig, "InFlightConfig cleared on failure")
}

func TestEngineOnServiceCreationComplete_RetainsOnlyDispatchedLBChanges(t *testing.T) {
	const name = "svc-lb"
	applied := NewInboundServiceConfig(name, makeInboundConfig(80))
	metadata := NewInboundServiceConfig(name, makeInboundConfig(80))
	label := "new"
	metadata.InboundConfig.DNSLabel = &label
	ports := NewInboundServiceConfig(name, makeInboundConfig(80))
	ports.InboundConfig.FrontendPorts[0].Port = 81

	for _, tc := range []struct {
		name       string
		dispatched ServiceConfig
		desired    ServiceConfig
		retain     bool
	}{
		{"port edit during IP update", metadata, ports, false},
		{"revert during LB update", ports, applied, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dt := newTestDiffTracker()
			op := &ServiceOperationState{
				ServiceName: name, State: StateUpdateInProgress, Config: tc.desired,
				InFlightConfig: &tc.dispatched, LastAppliedConfig: &applied,
			}
			dt.pendingServiceOps[name] = op
			dt.OnServiceCreationComplete(name, false, context.DeadlineExceeded)

			if tc.retain {
				assert.Equal(t, applied.InboundConfig.BackendPorts, op.RetainedBackendPorts)
			} else {
				assert.Empty(t, op.RetainedBackendPorts)
			}
			assert.Same(t, tc.desired.InboundConfig, op.Config.InboundConfig)
			assert.Same(t, &applied, op.LastAppliedConfig)
		})
	}
}

// TestEngineOnServiceCreationComplete_UpdateSuccessPersistsConfig verifies that on
// update success, LastAppliedConfig is set to the in-flight snapshot and state returns
// to StateCreated.
func TestEngineOnServiceCreationComplete_UpdateSuccessPersistsConfig(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "svc-update-success"
	cfg := NewInboundServiceConfig(serviceName, makeInboundConfig(8080))
	inflight := cfg
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName:    serviceName,
		Config:         cfg,
		InFlightConfig: &inflight,
		State:          StateUpdateInProgress,
	}

	dt.OnServiceCreationComplete(serviceName, true, nil)

	opState := dt.pendingServiceOps[serviceName]
	assert.Equal(t, StateCreated, opState.State)
	assert.Nil(t, opState.InFlightConfig)
	if assert.NotNil(t, opState.LastAppliedConfig, "LastAppliedConfig must be persisted") {
		assert.True(t, opState.LastAppliedConfig.InboundConfig.Equals(makeInboundConfig(8080)))
	}
}

// TestEngineOnServiceCreationComplete_UpdateDriftReschedules verifies that when the
// desired Config drifts during an in-flight update, the completion handler reschedules
// another StateUpdateInProgress run.
func TestEngineOnServiceCreationComplete_UpdateDriftReschedules(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "svc-update-drift"
	desired := NewInboundServiceConfig(serviceName, makeInboundConfig(8080))
	inflight := NewInboundServiceConfig(serviceName, makeInboundConfig(80)) // older
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName:    serviceName,
		Config:         desired,
		InFlightConfig: &inflight,
		State:          StateUpdateInProgress,
	}

	dt.OnServiceCreationComplete(serviceName, true, nil)

	opState := dt.pendingServiceOps[serviceName]
	assert.Equal(t, StateUpdateInProgress, opState.State, "drift should re-enter StateUpdateInProgress")
	assert.Nil(t, opState.InFlightConfig, "InFlightConfig cleared between dispatch cycles")
	if assert.NotNil(t, opState.LastAppliedConfig) {
		// What we last APPLIED is the inflight config (port 80), not the desired (port 8080).
		assert.True(t, opState.LastAppliedConfig.InboundConfig.Equals(makeInboundConfig(80)))
	}

	select {
	case <-dt.serviceUpdaterTrigger:
	default:
		t.Error("expected serviceUpdater trigger after drift detection")
	}
}

// assertErr is a tiny error helper for tests.
type assertErr string

func (a assertErr) Error() string { return string(a) }

// TestEngineUpdateEndpoints_RemovalDuringCreationIsReplayed verifies that an endpoint
// removed while a service is still being created is not resurrected once creation
// completes. Endpoint events are buffered during StateCreationInProgress and replayed
// on completion; the replay must apply both additions and removals (not a union of the
// "new" snapshots), otherwise a removed pod IP would leak into the synced state.
func TestEngineUpdateEndpoints_RemovalDuringCreationIsReplayed(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "svc-endpoints-create"
	node := "node1"
	keep, removed := "10.0.0.1", "10.0.0.2"

	assert.NoError(t, dt.AddService(NewInboundServiceConfig(serviceName, nil)))

	// While creating: both endpoints appear, then one is removed.
	dt.UpdateEndpoints(serviceName, nil, map[string]string{keep: node, removed: node})
	dt.UpdateEndpoints(serviceName, map[string]string{keep: node, removed: node}, map[string]string{keep: node})

	dt.OnServiceCreationComplete(serviceName, true, nil)

	dt.mu.Lock()
	defer dt.mu.Unlock()
	n, ok := dt.K8sResources.Nodes[node]
	assert.True(t, ok, "node should exist after promotion")
	_, hasKeep := n.Pods[keep]
	_, hasRemoved := n.Pods[removed]
	assert.True(t, hasKeep, "surviving endpoint should be present after creation completes")
	assert.False(t, hasRemoved, "endpoint removed during creation must not be present after creation completes")
}

// TestEngineAddPod_DeletedDuringCreationNotResurrected verifies that an egress pod
// deleted while its service is still being created is not resurrected when creation
// completes. Such a pod lives only in the pending buffer (no ref-count entry yet), so
// DeletePod must cancel the buffered add.
func TestEngineAddPod_DeletedDuringCreationNotResurrected(t *testing.T) {
	dt := newTestDiffTracker()
	egressName := "egress-create-delete"
	location, address := "192.168.0.1", "10.0.0.5"

	dt.AddPod(egressName, "ns/pod", location, address) // buffers + creates StateNotStarted op
	dt.DeletePod(egressName, location, []string{address}, "ns", "pod", "")
	dt.OnServiceCreationComplete(egressName, true, nil)

	dt.mu.Lock()
	defer dt.mu.Unlock()
	if n, ok := dt.K8sResources.Nodes[location]; ok {
		_, live := n.Pods[address]
		assert.False(t, live, "pod deleted during creation must not be resurrected after promotion")
	}
	if v, ok := dt.outboundIdentityPodRefCount.Load(egressName); ok {
		assert.Equal(t, 0, v.(int), "ref-count must not drift after cancelled buffered pod")
	}
}

// TestEngineAddPod_DuringDeletionPendingRevivesService verifies that a pod arriving
// while an egress service is pending deletion (e.g. the sole pod changing its IP, which
// the informer delivers as remove-then-add) revives the service instead of being dropped,
// avoiding an outbound outage when the NAT Gateway would otherwise be deleted.
func TestEngineAddPod_DuringDeletionPendingRevivesService(t *testing.T) {
	dt := newTestDiffTracker()
	egressName := "egress-revive"
	location := "192.168.0.1"
	dt.NRPResources.NATGateways.Insert(egressName)
	dt.pendingServiceOps[egressName] = &ServiceOperationState{
		ServiceName: egressName,
		Config:      NewOutboundServiceConfig(egressName, nil),
		State:       StateCreated,
	}

	dt.AddPod(egressName, "ns/pod", location, "10.0.0.10")
	res := dt.DeletePod(egressName, location, []string{"10.0.0.10"}, "ns", "pod", "")
	assert.True(t, res.IsLastPod, "removing the sole pod should be the last-pod case")
	assert.Equal(t, StateDeletionPending, dt.pendingServiceOps[egressName].State)

	// New pod (same pod, new IP) arrives while the service is pending deletion.
	dt.AddPod(egressName, "ns/pod", location, "10.0.0.11")

	dt.mu.Lock()
	defer dt.mu.Unlock()
	assert.Equal(t, StateCreated, dt.pendingServiceOps[egressName].State, "service should be revived")
	_, stillPending := dt.pendingServiceDeletions[egressName]
	assert.False(t, stillPending, "pending deletion should be cancelled on revive")
	n, ok := dt.K8sResources.Nodes[location]
	assert.True(t, ok)
	_, live := n.Pods["10.0.0.11"]
	assert.True(t, live, "the new pod should be live after revive (no egress outage)")
	v, ok := dt.outboundIdentityPodRefCount.Load(egressName)
	assert.True(t, ok)
	assert.Equal(t, 1, v.(int), "ref-count should be 1 after revive")
}

// TestEngineOnServiceCreationComplete_TerminalErrorParksAndRecovers verifies that a
// deterministic (non-retryable) creation failure parks the service rather than retrying
// forever, that a transient failure still retries, and that fixing the Service spec via
// UpdateService clears the park and re-attempts creation.
func TestEngineOnServiceCreationComplete_TerminalErrorParksAndRecovers(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "svc-terminal"
	badConfig := NewInboundServiceConfig(serviceName, &InboundConfig{
		FrontendPorts: []PortMapping{{Port: 65535, Protocol: "TCP"}},
	})
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName,
		Config:      badConfig,
		State:       StateCreationInProgress,
	}

	dt.OnServiceCreationComplete(serviceName, false, newTerminalError(errors.New("frontend port 65535 out of range")))

	op := dt.pendingServiceOps[serviceName]
	assert.True(t, op.CreationFailedTerminal, "deterministic error should park the service")
	assert.Len(t, dt.serviceUpdaterTrigger, 0, "parked service must not trigger a retry")

	// Fixing the spec re-attempts creation.
	goodConfig := NewInboundServiceConfig(serviceName, &InboundConfig{
		FrontendPorts: []PortMapping{{Port: 80, Protocol: "TCP"}},
	})
	assert.NoError(t, dt.UpdateService(goodConfig))
	assert.False(t, dt.pendingServiceOps[serviceName].CreationFailedTerminal, "spec fix should clear the park")
	assert.Len(t, dt.serviceUpdaterTrigger, 1, "spec fix should trigger a fresh creation attempt")
}

// TestEngineOnServiceCreationComplete_TerminalParkPromotesEndpointsOfALiveLoadBalancer pins that a create
// parked after its load balancer was attached replays the buffered endpoints: the load balancer serves them
// while parked, and a later successful create must not replay a stale buffer over live changes.
func TestEngineOnServiceCreationComplete_TerminalParkPromotesEndpointsOfALiveLoadBalancer(t *testing.T) {
	for _, tc := range []struct {
		name         string
		live, drift  bool
		completeWith error
	}{
		{name: "parked with a live load balancer", live: true, completeWith: newTerminalError(errors.New("unsupported protocol"))},
		{name: "parked without a load balancer", completeWith: newTerminalError(errors.New("unsupported protocol"))},
		{name: "re-dispatched after the spec changed", live: true, drift: true, completeWith: newTerminalError(errors.New("unsupported protocol"))},
		{name: "retried after a transient failure", live: true, completeWith: errors.New("throttled")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dt := newTestDiffTracker()
			uid := inboundServiceName("svc-parked-live")
			cfg := NewInboundServiceConfig(uid, makeInboundConfig(80))
			inflight := cfg
			if tc.drift {
				inflight = NewInboundServiceConfig(uid, makeInboundConfig(81))
			}
			dt.pendingServiceOps[uid] = &ServiceOperationState{ServiceName: uid, Config: cfg, InFlightConfig: &inflight, State: StateCreationInProgress}
			dt.UpdateEndpoints(uid, nil, map[string]string{"10.244.0.7": "10.0.0.1"})
			if tc.live {
				dt.UpdateNRPLoadBalancers(SyncServicesReturnType{Additions: newIgnoreCaseSetFromSlice([]string{uid})})
			}
			for len(dt.locationsUpdaterTrigger) > 0 {
				<-dt.locationsUpdaterTrigger
			}

			dt.OnServiceCreationComplete(uid, false, tc.completeWith)

			_, registered := dt.K8sResources.Nodes["10.0.0.1"].Pods["10.244.0.7"]
			assert.Equal(t, tc.live, registered, "only a live load balancer gets its buffered endpoints")
			assert.Equal(t, !tc.live, len(dt.pendingEndpoints[uid]) > 0, "a buffer is kept only while nothing serves it")
			if tc.live {
				assert.Len(t, dt.locationsUpdaterTrigger, 1, "the promoted endpoints are published")
				// A removal while the Service waits for its next attempt applies directly, and the next
				// successful create must not bring the pod back.
				dt.UpdateEndpoints(uid, map[string]string{"10.244.0.7": "10.0.0.1"}, nil)
				dt.pendingServiceOps[uid].State = StateCreationInProgress
				dt.OnServiceCreationComplete(uid, true, nil)
				_, resurrected := dt.K8sResources.Nodes["10.0.0.1"].Pods["10.244.0.7"]
				assert.False(t, resurrected, "a stale buffer must not be replayed over a live removal")
			}
		})
	}
}

// TestEngineOnServiceCreationComplete_TransientErrorRetries verifies a transient failure
// is still retried (not parked).
func TestEngineOnServiceCreationComplete_TransientErrorRetries(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "svc-transient"
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName,
		Config:      NewInboundServiceConfig(serviceName, nil),
		State:       StateCreationInProgress,
	}

	dt.OnServiceCreationComplete(serviceName, false, errors.New("throttled, try again"))

	op := dt.pendingServiceOps[serviceName]
	assert.False(t, op.CreationFailedTerminal, "transient error must not park the service")
	assert.Greater(t, op.RetryCount, 0, "transient error should increment retry count")
	assert.Len(t, dt.serviceUpdaterTrigger, 1, "transient error should trigger a retry")
}

// TestEngineOnServiceCreationComplete_DeleteDuringCreateRoutesToDeletion verifies that when a
// Delete arrives while a create is in flight (and the service has no NRP locations yet, so it
// is moved straight to StateDeletionInProgress), the create's success completion is routed to a
// real delete rather than being mistaken for a delete success. Otherwise the freshly created
// LB/PIP would be leaked and the Service left stuck terminating.
func TestEngineOnServiceCreationComplete_DeleteDuringCreateRoutesToDeletion(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "svc-delete-during-create"
	cfg := NewInboundServiceConfig(serviceName, makeInboundConfig(80))
	inflight := cfg
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName:    serviceName,
		Config:         cfg,
		InFlightConfig: &inflight,
		State:          StateCreationInProgress,
	}

	dt.DeleteService(serviceName, true, false)
	assert.Equal(t, StateDeletionInProgress, dt.pendingServiceOps[serviceName].State)

	dt.NRPResources.LoadBalancers.Insert(serviceName) // the in-flight create produced an LB
	drainTrigger(dt.serviceUpdaterTrigger)
	dt.OnServiceCreationComplete(serviceName, true, nil)

	opState, tracked := dt.pendingServiceOps[serviceName]
	assert.True(t, tracked, "tracking must not be dropped as a phantom delete success")
	assert.Equal(t, StateDeletionInProgress, opState.State, "the create success must be routed to a real delete")
	assert.Len(t, dt.serviceUpdaterTrigger, 1, "a delete must be dispatched")
}

// TestEngineOnServiceCreationComplete_GenuineDeletionCleansUp verifies that a real delete
// completion (no in-flight create/update config) still clears all tracking.
func TestEngineOnServiceCreationComplete_GenuineDeletionCleansUp(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "svc-genuine-delete"
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName,
		Config:      NewInboundServiceConfig(serviceName, nil),
		State:       StateDeletionInProgress,
	}
	dt.pendingServiceDeletions[serviceName] = &PendingServiceDeletion{ServiceName: serviceName, IsInbound: true}

	dt.OnServiceCreationComplete(serviceName, true, nil)

	_, tracked := dt.pendingServiceOps[serviceName]
	assert.False(t, tracked, "a genuine delete success must clear tracking")
}

// TestEngineOnServiceCreationComplete_LateLastPodFinalizerRedispatches verifies that a last-pod
// record inserted after the deletion worker's finalizer snapshot cannot be lost when the successful
// completion callback clears service state. The idempotent delete must run again and sweep it first.
func TestEngineOnServiceCreationComplete_LateLastPodFinalizerRedispatches(t *testing.T) {
	for _, tc := range []struct {
		name              string
		bufferReplacement bool
		upperIdentity     bool
	}{
		{name: "without replacement pod"},
		{name: "before recreating for a replacement pod", bufferReplacement: true},
		{name: "case-insensitive binding", upperIdentity: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dt := newTestDiffTracker()
			serviceName := "svc-late-last-pod"
			if tc.upperIdentity {
				serviceName = strings.ToUpper(serviceName)
			}
			natGatewayID := byoNATGatewayARMID("late-last-pod")
			dt.setBYONATGatewayID(serviceName, natGatewayID)
			dt.pendingServiceOps[serviceName] = &ServiceOperationState{
				ServiceName: serviceName,
				Config:      NewOutboundServiceConfig(serviceName, nil),
				State:       StateDeletionInProgress,
			}
			dt.pendingPodDeletions["ns/deleted"] = &PendingPodDeletion{
				Namespace:   "ns",
				Name:        "deleted",
				ServiceName: serviceName,
				IsLastPod:   true,
			}
			if tc.bufferReplacement {
				dt.pendingPods[serviceName] = []PendingPodUpdate{{
					PodKey:   "ns/replacement",
					Location: "10.0.0.1",
					Address:  "10.244.0.8",
				}}
			}

			dt.OnServiceCreationComplete(serviceName, true, nil)

			op, tracked := dt.pendingServiceOps[serviceName]
			if assert.True(t, tracked, "late last-pod work must keep service tracking alive") {
				assert.Equal(t, StateDeletionInProgress, op.State)
			}
			assert.Len(t, dt.pendingPodDeletions, 1)
			assert.Equal(t, natGatewayID, dt.byoNATGatewayID(serviceName))
			assert.Len(t, dt.serviceUpdaterTrigger, 1, "the idempotent delete must be re-dispatched for a final sweep")

			drainTrigger(dt.serviceUpdaterTrigger)
			delete(dt.pendingPodDeletions, "ns/deleted") // Simulate the re-dispatched worker's successful sweep.
			dt.OnServiceCreationComplete(serviceName, true, nil)
			assert.Empty(t, dt.byoNATGatewayID(serviceName))

			op, tracked = dt.pendingServiceOps[serviceName]
			if tc.bufferReplacement {
				if assert.True(t, tracked, "the replacement pod must be recreated after the final sweep") {
					assert.Equal(t, StateNotStarted, op.State)
				}
				assert.Len(t, dt.serviceUpdaterTrigger, 1)
			} else {
				assert.False(t, tracked, "tracking can be removed once no late last-pod work remains")
			}
		})
	}
}

func TestPodCleanupRevivalAcrossUIDs(t *testing.T) {
	const a, b = "egress-a-natgw", "egress-b-natgw"
	ctx := context.Background()
	pod := unlabelledFinalizerPod(nil, "uid-current", "10.244.0.7")
	pod.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	kube := fake.NewSimpleClientset(pod)
	dt := newTestDiffTracker()
	dt.kubeClient = kube
	dt.NRPResources.NATGateways.Insert(a, b)
	dt.pendingServiceOps[a] = &ServiceOperationState{
		ServiceName: a, Config: NewOutboundServiceConfig(a, nil), State: StateDeletionPending,
	}
	dt.pendingServiceOps[b] = &ServiceOperationState{
		ServiceName: b, Config: NewOutboundServiceConfig(b, nil), State: StateDeletionInProgress,
	}
	dt.pendingPodDeletions["ns/p"] = &PendingPodDeletion{
		Namespace: "ns", Name: "p", UID: "uid-old", ServiceName: b, IsLastPod: true,
		OtherUIDs: map[string]*PendingPodDeletion{
			"uid-current": {
				Namespace: "ns", Name: "p", UID: "uid-current",
				ServiceName: a, Addresses: []string{"10.244.0.7"}, IsLastPod: true,
			},
		},
	}
	dt.AddPodWithUID(a, "ns/other", "other-uid", "10.0.0.1", "10.244.0.9")
	pending := dt.pendingPodDeletions["ns/p"]
	assert.False(t, pending.forUID("uid-current").waitsForService(a), "revival must demote every matching UID's service wait")
	assert.True(t, pending.forUID("uid-old").waitsForService(b))
	assert.False(t, dt.CheckPendingPodDeletions(ctx))
	got, err := kube.CoreV1().Pods("ns").Get(ctx, "p", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.False(t, hasPodFinalizer(got))
	assert.Empty(t, dt.pendingPodDeletions)
	assert.Equal(t, StateCreated, dt.pendingServiceOps[a].State)
	assert.Equal(t, StateDeletionInProgress, dt.pendingServiceOps[b].State)
	assert.Equal(t, a, dt.K8sResources.Nodes["10.0.0.1"].Pods["10.244.0.9"].PublicOutboundIdentity)
}

func TestMultiIdentityCleanupRevivalAndBYORetention(t *testing.T) {
	const a, b = "egress-a-natgw", "egress-b-natgw"
	ctx := context.Background()
	pod := unlabelledFinalizerPod(nil, "uid-p", "10.244.0.7")
	kube := fake.NewSimpleClientset(pod)
	dt := newTestDiffTracker()
	dt.kubeClient = kube
	dt.NRPResources.NATGateways.Insert(a, b)
	dt.setBYONATGatewayID(a, byoNATGatewayARMID("external-a"))
	dt.setBYONATGatewayID(b, byoNATGatewayARMID("external-b"))
	for _, service := range []string{a, b} {
		dt.pendingServiceOps[service] = &ServiceOperationState{
			ServiceName: service, Config: NewOutboundServiceConfig(service, nil), State: StateDeletionInProgress,
		}
	}
	dt.pendingPodDeletions["ns/p"] = &PendingPodDeletion{
		Namespace: "ns", Name: "p", UID: "uid-p",
		ServiceCleanup: map[string]podCleanupState{
			a: {Addresses: []string{"10.244.0.7"}, WaitForServiceDeletion: true},
			b: {Addresses: []string{"10.244.0.7"}, WaitForServiceDeletion: true},
		},
	}
	dt.OnServiceCreationComplete(a, true, nil)
	assert.Equal(t, byoNATGatewayARMID("external-a"), dt.byoNATGatewayID(a), "late A work retains A's full target")
	if !assert.Contains(t, dt.pendingServiceOps, a) {
		return
	}
	dt.pendingServiceOps[a].State = StateDeletionPending
	dt.AddPodWithUID(a, "ns/other", "other-uid", "10.0.0.1", "10.244.0.9")
	pending := dt.pendingPodDeletions["ns/p"]
	if !assert.NotNil(t, pending) {
		return
	}
	assert.False(t, pending.waitsForService(a), "reviving A demotes only A")
	assert.True(t, pending.waitsForService(b))
	assert.False(t, dt.CheckPendingPodDeletions(ctx))
	got, err := kube.CoreV1().Pods("ns").Get(ctx, "p", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.True(t, hasPodFinalizer(got))
	completeEgressCleanup(t, dt, b)
	dt.OnServiceCreationComplete(b, true, nil)
	assert.Empty(t, dt.byoNATGatewayID(b))
	assert.Equal(t, byoNATGatewayARMID("external-a"), dt.byoNATGatewayID(a), "B's completion cannot retire revived A")
	got, err = kube.CoreV1().Pods("ns").Get(ctx, "p", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.False(t, hasPodFinalizer(got))
	assert.Equal(t, a, dt.K8sResources.Nodes["10.0.0.1"].Pods["10.244.0.9"].PublicOutboundIdentity)
}

// TestEngineDeletePod_StaleDuplicateRemovalIsNoOp verifies that a delete event for a pod that
// is not in live state (a stale or duplicate informer delivery) is a no-op even when another
// pod still holds the ref-count at one, instead of being mistaken for the last-pod removal.
func TestEngineDeletePod_StaleDuplicateRemovalIsNoOp(t *testing.T) {
	dt := newTestDiffTracker()
	egressName := "egress-stale-delete"
	dt.NRPResources.NATGateways.Insert(egressName)
	dt.pendingServiceOps[egressName] = &ServiceOperationState{
		ServiceName: egressName,
		Config:      NewOutboundServiceConfig(egressName, nil),
		State:       StateCreated,
	}
	dt.AddPod(egressName, "ns/live", "192.168.0.1", "10.0.0.1")

	res := dt.DeletePod(egressName, "192.168.0.2", []string{"10.0.0.2"}, "ns", "gone", "")
	assert.False(t, res.IsLastPod, "a removal matching no live pod must not be the last-pod case")
	assert.False(t, res.Enqueued, "a stale/untracked delete must NOT enqueue a pending pod deletion; the caller removes the finalizer directly so the pod is not stranded")
	_, marked := dt.pendingServiceDeletions[egressName]
	assert.False(t, marked, "the service must not be marked for deletion while a live pod remains")
	assert.Equal(t, StateCreated, dt.pendingServiceOps[egressName].State)

	res = dt.DeletePod(egressName, "192.168.0.1", []string{"10.0.0.1"}, "ns", "live", "")
	assert.True(t, res.IsLastPod, "the genuine last-pod removal must still tear the service down")
	assert.True(t, res.Enqueued, "a tracked pod removal must enqueue a pending pod deletion for drain-gated finalizer removal")
	_, marked = dt.pendingServiceDeletions[egressName]
	assert.True(t, marked)
}

// TestEngineDeletePod_DualStackRemovesAllAddressesAtomically verifies that a dual-stack egress pod,
// registered as one AddPod call per IP family, is removed by a single atomic DeletePod call carrying
// every address, producing exactly one drain-gated PendingPodDeletion (one pod object carries one
// finalizer). The record must carry both addresses and be marked last-pod once the ref-count empties.
func TestEngineDeletePod_DualStackRemovesAllAddressesAtomically(t *testing.T) {
	dt := newTestDiffTracker()
	egressName := "egress-dualstack"
	dt.NRPResources.NATGateways.Insert(egressName)
	dt.pendingServiceOps[egressName] = &ServiceOperationState{
		ServiceName: egressName,
		Config:      NewOutboundServiceConfig(egressName, nil),
		State:       StateCreated,
	}

	const nodeIP, v4, v6 = "192.168.0.1", "10.0.0.1", "fd00::1"
	dt.AddPod(egressName, "ns/ds", nodeIP, v4)
	dt.AddPod(egressName, "ns/ds", nodeIP, v6)

	refCount, ok := dt.outboundIdentityPodRefCount.Load(egressName)
	assert.True(t, ok)
	assert.Equal(t, 2, refCount.(int), "a dual-stack pod registers one address per IP family")
	assert.Len(t, dt.K8sResources.Nodes[nodeIP].Pods, 2, "both pod addresses must be tracked under the node")

	res := dt.DeletePod(egressName, nodeIP, []string{v4, v6}, "ns", "ds", "uid-ds")
	assert.True(t, res.IsLastPod, "removing every address empties the service")
	assert.True(t, res.Enqueued)

	assert.Len(t, dt.pendingPodDeletions, 1, "both addresses must be recorded once (one pod, one finalizer)")
	entry := dt.pendingPodDeletions["ns/ds"]
	if assert.NotNil(t, entry) {
		assert.ElementsMatch(t, []string{v4, v6}, entry.Addresses, "the record must carry every address of the pod")
		assert.True(t, entry.IsLastPod, "IsLastPod must be set once the pod's removal empties the ref-count")
		assert.Equal(t, "uid-ds", entry.UID)
	}
	_, refExists := dt.outboundIdentityPodRefCount.Load(egressName)
	assert.False(t, refExists, "the egress ref-count must be fully drained after both addresses are removed")
}

// TestEngineAddPod_DuringDeletionInProgressBuffersForRecreate verifies that a pod arriving
// while a NAT Gateway delete is in flight is buffered (not dropped), and that the service is
// re-created and the pod promoted once the deletion completes, avoiding an egress outage.
func TestEngineAddPod_DuringDeletionInProgressBuffersForRecreate(t *testing.T) {
	dt := newTestDiffTracker()
	egressName := "egress-recreate"
	dt.NRPResources.NATGateways.Insert(egressName)
	dt.pendingServiceOps[egressName] = &ServiceOperationState{
		ServiceName: egressName,
		Config:      NewOutboundServiceConfig(egressName, nil),
		State:       StateDeletionInProgress,
	}
	dt.pendingServiceDeletions[egressName] = &PendingServiceDeletion{ServiceName: egressName, IsInbound: false}

	dt.AddPod(egressName, "ns/pod", "192.168.0.1", "10.0.0.9")
	assert.Len(t, dt.pendingPods[egressName], 1, "the pod must be buffered for re-creation")

	drainTrigger(dt.serviceUpdaterTrigger)
	dt.OnServiceCreationComplete(egressName, true, nil)
	op, tracked := dt.pendingServiceOps[egressName]
	assert.True(t, tracked, "a service with a buffered pod must be re-created, not torn down")
	assert.Equal(t, StateNotStarted, op.State)
	assert.Len(t, dt.pendingPods[egressName], 1)
	assert.Len(t, dt.serviceUpdaterTrigger, 1)

	op.State = StateCreationInProgress
	dt.OnServiceCreationComplete(egressName, true, nil)
	v, ok := dt.outboundIdentityPodRefCount.Load(egressName)
	assert.True(t, ok)
	assert.Equal(t, 1, v.(int), "the buffered pod must be promoted to live egress after re-creation")
}

// TestEngineDeletePod_LastBufferedPodSchedulesDeletion verifies that deleting the only buffered
// (pre-creation) pod while creation is in flight schedules a deletion, so the create's success
// is routed to a real delete and the NAT Gateway is not leaked as a pod-less orphan.
func TestEngineDeletePod_LastBufferedPodSchedulesDeletion(t *testing.T) {
	dt := newTestDiffTracker()
	egressName := "egress-buffered-last"

	dt.AddPod(egressName, "ns/pod", "192.168.0.1", "10.0.0.5")
	dt.pendingServiceOps[egressName].State = StateCreationInProgress
	snap := dt.pendingServiceOps[egressName].Config
	dt.pendingServiceOps[egressName].InFlightConfig = &snap

	dt.DeletePod(egressName, "192.168.0.1", []string{"10.0.0.5"}, "ns", "pod", "")
	assert.Equal(t, StateDeletionInProgress, dt.pendingServiceOps[egressName].State,
		"cancelling the only buffered pod mid-create must schedule deletion")

	drainTrigger(dt.serviceUpdaterTrigger)
	dt.OnServiceCreationComplete(egressName, true, nil)
	assert.Equal(t, StateDeletionInProgress, dt.pendingServiceOps[egressName].State)
	assert.Len(t, dt.serviceUpdaterTrigger, 1)
}

// TestEngineDeletePod_LastBufferedPodBeforeCreateAbortsService verifies that deleting the only
// buffered pod before creation is dispatched aborts the service entirely (no Azure resource was
// ever created).
func TestEngineDeletePod_LastBufferedPodBeforeCreateAbortsService(t *testing.T) {
	dt := newTestDiffTracker()
	egressName := "egress-buffered-abort"

	dt.AddPod(egressName, "ns/pod", "192.168.0.1", "10.0.0.6")
	dt.DeletePod(egressName, "192.168.0.1", []string{"10.0.0.6"}, "ns", "pod", "")

	_, tracked := dt.pendingServiceOps[egressName]
	assert.False(t, tracked, "cancelling the only buffered pod before creation must abort the service")
}

// TestEngineOnServiceCreationComplete_UpdateTerminalErrorParks verifies that a deterministic
// (non-retryable) failure during an update parks the service rather than retrying forever.
func TestEngineOnServiceCreationComplete_UpdateTerminalErrorParks(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "svc-update-terminal"
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName,
		Config:      NewInboundServiceConfig(serviceName, makeInboundConfig(80)),
		State:       StateUpdateInProgress,
	}

	dt.OnServiceCreationComplete(serviceName, false, newTerminalError(errors.New("unsupported protocol SCTP")))

	op := dt.pendingServiceOps[serviceName]
	assert.True(t, op.CreationFailedTerminal, "a deterministic update failure must park the service")
	assert.Equal(t, StateNotStarted, op.State)
	assert.Len(t, dt.serviceUpdaterTrigger, 0, "a parked service must not trigger a retry")
}

// TestEngineInitializationCompletesWithConcurrentTriggers exercises the in-flight trigger
// accounting that gates WaitForInitialSync: a trigger fired during initialization must be
// counted before its token is observable, so a consumer that decrements and checks for
// completion concurrently can never observe a transient negative count and strand init.
func TestEngineInitializationCompletesWithConcurrentTriggers(t *testing.T) {
	const rounds = 20000
	for i := 0; i < rounds; i++ {
		dt := newTestDiffTracker()
		dt.initCompletionChecker = make(chan struct{})
		atomic.StoreInt32(&dt.isInitializing, 1)

		done := make(chan struct{})
		go func() {
			<-dt.locationsUpdaterTrigger
			atomic.AddInt32(&dt.pendingUpdaterTriggers, -1)
			dt.checkInitializationComplete()
			close(done)
		}()

		dt.triggerLocationsUpdater()
		<-done

		select {
		case <-dt.initCompletionChecker:
		default:
			t.Fatalf("round %d: initialization did not complete (in-flight counter=%d)",
				i, atomic.LoadInt32(&dt.pendingUpdaterTriggers))
		}
	}
}

// drainTrigger empties a cap-1 updater trigger channel so a test can assert whether a
// subsequent operation enqueues a fresh trigger.
func drainTrigger(ch chan bool) {
	for len(ch) > 0 {
		<-ch
	}
}

// TestOnServiceCreationCompleteClearsInFlightConfigOnFailure verifies that a failed create clears the
// in-flight config snapshot, matching the update path, so a later delete-completion is not misread as
// an in-flight create.
func TestOnServiceCreationCompleteClearsInFlightConfigOnFailure(t *testing.T) {
	dt := newTestDiffTracker()
	const serviceName = "svc-inflight"

	cfg := NewInboundServiceConfig(serviceName, makeInboundConfig(8080))
	op := &ServiceOperationState{
		ServiceName:    serviceName,
		Config:         cfg,
		InFlightConfig: &cfg,
		State:          StateCreationInProgress,
	}
	dt.pendingServiceOps[serviceName] = op

	dt.OnServiceCreationComplete(serviceName, false, errors.New("transient failure"))

	assert.Nil(t, op.InFlightConfig, "a failed create must clear the in-flight config snapshot")
}

// TestRecreateAfterDeletion_ClearsCreationFailedTerminal asserts that deleting and recreating a
// service parked with a non-retryable creation error clears the terminal park, so the dispatcher
// provisions the new LoadBalancer instead of skipping it.
func TestRecreateAfterDeletion_ClearsCreationFailedTerminal(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "svc-recreate-after-terminal-park"

	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName:            serviceName,
		Config:                 NewInboundServiceConfig(serviceName, makeInboundConfig(80)),
		State:                  StateDeletionInProgress,
		CreationFailedTerminal: true,
		RecreateAfterDeletion:  true,
	}

	dt.OnServiceCreationComplete(serviceName, true, nil)

	op, ok := dt.pendingServiceOps[serviceName]
	if !assert.True(t, ok, "op must remain tracked to drive the recreate") {
		return
	}
	assert.Equal(t, StateNotStarted, op.State, "recreate branch must reset State to NotStarted")
	assert.False(t, op.RecreateAfterDeletion, "recreate flag must be cleared once consumed")
	assert.False(t, op.CreationFailedTerminal,
		"terminal park must be cleared on recreate, otherwise the dispatcher skips the op")

	su := newTestServiceUpdater(dt)
	su.processBatch()

	assert.Equal(t, StateCreationInProgress, dt.pendingServiceOps[serviceName].State,
		"dispatcher must transition the recreated op to CreationInProgress")
}

// TestDeleteService_RedundantDeleteDoesNotResurrectService asserts a second DeleteService on an
// already-deleting service clears recreate intent buffered by an interleaved UpdateService, so the
// deletion-success path does not resurrect a service meant to be deleted.
func TestDeleteService_RedundantDeleteDoesNotResurrectService(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "svc-redundant-delete"

	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName:           serviceName,
		Config:                NewInboundServiceConfig(serviceName, makeInboundConfig(80)),
		State:                 StateDeletionInProgress,
		RecreateAfterDeletion: true,
	}

	dt.DeleteService(serviceName, true, false)

	op, ok := dt.pendingServiceOps[serviceName]
	if !assert.True(t, ok, "op stays tracked while deletion is in flight") {
		return
	}
	assert.False(t, op.RecreateAfterDeletion,
		"a redundant delete of an already-deleting service must clear the recreate intent")

	dt.OnServiceCreationComplete(serviceName, true, nil)

	_, stillTracked := dt.pendingServiceOps[serviceName]
	assert.False(t, stillTracked,
		"deletion success must tear the service down after a user-issued delete, not recreate it")
}

// TestUpdateEndpoints_UntrackedServiceIsNotBuffered verifies endpoints for a Service that is neither
// tracked nor in NRP are dropped, not buffered: the informer fires for every Service, so buffering
// would grow pendingEndpoints unbounded. AddService re-seeds from the EndpointSlice cache.
func TestUpdateEndpoints_UntrackedServiceIsNotBuffered(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "svc-untracked-clusterip"

	dt.UpdateEndpoints(serviceName, nil, map[string]string{"10.244.0.1": "10.0.0.1"})

	assert.Empty(t, dt.pendingEndpoints, "endpoints for an untracked, non-NRP service must not be buffered")
	assert.NotContains(t, dt.pendingEndpoints, serviceName)
}

// A terminating egress pod is delivered to the informer several times (deletionTimestamp
// set, then terminating status updates, duplicate deletes). Only the first event drains
// addresses; later events drain nothing but must still report Enqueued so the cleanup
// finalizer stays held until NRP drain completes. Otherwise the pod (and its egress IP)
// is reclaimed while NRP still maps the address to the NAT Gateway.
func TestEngineDeletePod_DuplicateEventKeepsDrainGate(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "egress-nat"
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName, Config: NewOutboundServiceConfig(serviceName, nil), State: StateCreated,
	}
	dt.NRPResources.NATGateways.Insert(serviceName)
	dt.AddPod(serviceName, "ns/pod-a", "10.0.0.1", "10.244.0.5")

	first := dt.DeletePod(serviceName, "10.0.0.1", []string{"10.244.0.5"}, "ns", "pod-a", "pod-a-uid")
	assert.True(t, first.Enqueued, "first delete drains the address and must drain-gate the finalizer")

	second := dt.DeletePod(serviceName, "10.0.0.1", []string{"10.244.0.5"}, "ns", "pod-a", "pod-a-uid")
	assert.False(t, second.IsLastPod, "duplicate delete drains nothing new")
	assert.True(t, second.Enqueued, "duplicate delete must keep the finalizer gated while the prior drain is pending")
	assert.Contains(t, dt.pendingPodDeletions, "ns/pod-a", "pending drain record must survive the duplicate event")
}

// A duplicate delete carrying a different UID (same-name replacement pod) must not be
// gated by the stale record left by the original pod, or the replacement's finalizer
// would be held against a drain that isn't its own.
func TestEngineDeletePod_ReplacementUIDNotGatedByStaleRecord(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "egress-nat"
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName, Config: NewOutboundServiceConfig(serviceName, nil), State: StateCreated,
	}
	dt.NRPResources.NATGateways.Insert(serviceName)
	dt.AddPod(serviceName, "ns/pod-a", "10.0.0.1", "10.244.0.5")
	dt.DeletePod(serviceName, "10.0.0.1", []string{"10.244.0.5"}, "ns", "pod-a", "pod-a-uid")

	replacement := dt.DeletePod(serviceName, "10.0.0.1", []string{"10.244.0.5"}, "ns", "pod-a", "pod-b-uid")
	assert.False(t, replacement.Enqueued, "a different-UID delete must not inherit the prior pod's drain gate")
}

// TestEngineOnServiceCreationComplete_DriftDuringTerminalFailureReDispatches proves a terminal CREATE
// failure does not park the service when a mid-flight UpdateService already replaced the desired spec.
// The in-flight attempt used the old (invalid) spec; the failure is for that stale spec, so the new
// desired config must be re-dispatched (it may be valid) rather than parked forever.
func TestEngineOnServiceCreationComplete_DriftDuringTerminalFailureReDispatches(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "svc-create-drift"
	inflight := NewInboundServiceConfig(serviceName, makeInboundConfig(80))  // stale spec that fails terminally
	desired := NewInboundServiceConfig(serviceName, makeInboundConfig(8080)) // new spec that landed mid-flight
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName, Config: desired, InFlightConfig: &inflight, State: StateCreationInProgress,
	}

	dt.OnServiceCreationComplete(serviceName, false, newTerminalError(errors.New("unsupported protocol")))

	op := dt.pendingServiceOps[serviceName]
	if op == nil {
		t.Fatalf("service must remain tracked after a terminal failure")
	}
	assert.False(t, op.CreationFailedTerminal,
		"a terminal failure for a stale spec must not park the service when the desired config drifted mid-flight")
	assert.Equal(t, StateNotStarted, op.State, "the drifted config must be re-dispatched")
	assert.True(t, configsEqualForUpdate(&op.Config, &desired), "the re-dispatch must target the new desired config")
}

// TestEngineOnServiceCreationComplete_DriftDuringTerminalUpdateReDispatches is the update-path analogue.
func TestEngineOnServiceCreationComplete_DriftDuringTerminalUpdateReDispatches(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := "svc-update-drift"
	inflight := NewInboundServiceConfig(serviceName, makeInboundConfig(80))
	desired := NewInboundServiceConfig(serviceName, makeInboundConfig(8080))
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName, Config: desired, InFlightConfig: &inflight, State: StateUpdateInProgress,
	}

	dt.OnServiceCreationComplete(serviceName, false, newTerminalError(errors.New("unsupported protocol")))

	op := dt.pendingServiceOps[serviceName]
	if op == nil {
		t.Fatalf("service must remain tracked after a terminal update failure")
	}
	assert.False(t, op.CreationFailedTerminal,
		"a terminal update failure for a stale spec must not park when the desired config drifted mid-flight")
	assert.Equal(t, StateNotStarted, op.State, "the drifted config must be re-dispatched")
	assert.True(t, configsEqualForUpdate(&op.Config, &desired), "the re-dispatch must target the new desired config")
}

// TestDeletePod_StaleDeleteDoesNotDrainReplacementAddress pins the rapid pod-recreate guard on the
// address delete path.
//
// A pod can be deleted and recreated under the same name with a new UID while the outbound service
// is still provisioning, so its addresses are buffered rather than live. The replacement's Add can
// be processed before the original's Delete arrives, leaving the buffer holding the address under
// the NEW UID when a delete for the OLD UID shows up.
//
// NRP is seeded with the address here because that is what makes the two paths diverge: without the
// guard the delete falls through to the local-state-miss recovery, which sees the address still
// mapped in NRP and reconstructs a drain-gated finalizer record keyed by namespace/name. That record
// belongs to the live replacement pod, so CheckPendingPodDeletions would strip its cleanup finalizer
// while it is still backing the egress service.
func TestDeletePod_StaleDeleteDoesNotDrainReplacementAddress(t *testing.T) {
	const (
		serviceName = "egress-a"
		podKey      = "ns/egress-pod"
		location    = "10.0.0.1"
		address     = "10.244.0.9"
		oldUID      = "uid-old"
		newUID      = "uid-new"
	)

	dt := newTestDiffTracker()
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName,
		Config:      NewOutboundServiceConfig(serviceName, nil),
		State:       StateCreationInProgress,
	}
	// The replacement pod has already buffered the address under its own UID.
	dt.pendingPods[serviceName] = []PendingPodUpdate{
		{PodKey: podKey, PodUID: newUID, Location: location, Address: address},
	}
	// NRP still maps the address to the service, as it would once the create reached it.
	dt.NRPResources.Locations[location] = NRPLocation{
		Addresses: map[string]NRPAddress{address: {Services: utilsets.NewString(serviceName)}},
	}

	result := dt.DeletePod(serviceName, location, []string{address}, "ns", "egress-pod", oldUID)

	assert.False(t, result.Enqueued,
		"a stale delete must not drain-gate the live replacement pod")
	assert.Equal(t, PodFinalizerDecisionReleaseNoDrain, result.FinalizerDecision,
		"the stale delete must release the dead pod's OWN finalizer without draining: it owns no live "+
			"address, so holding would wedge the old pod object in Terminating forever")

	dt.mu.Lock()
	defer dt.mu.Unlock()
	buffered := dt.pendingPods[serviceName]
	if assert.Len(t, buffered, 1, "the replacement's buffered address must survive a stale delete") {
		assert.Equal(t, newUID, buffered[0].PodUID, "the surviving entry must be the replacement's")
		assert.Equal(t, address, buffered[0].Address)
	}
	assert.NotContains(t, dt.pendingPodDeletions, podKey,
		"a stale delete must not enqueue a finalizer removal against the live replacement pod")
}

// TestDeletePod_MatchingUIDStillCancelsBufferedAddress is the control for the guard above: a delete
// carrying the same UID as the buffered entry is the pod's own delete and must still take effect.
func TestDeletePod_MatchingUIDStillCancelsBufferedAddress(t *testing.T) {
	const (
		serviceName = "egress-b"
		podKey      = "ns/egress-pod"
		location    = "10.0.0.1"
		address     = "10.244.0.9"
		podUID      = "uid-1"
	)

	dt := newTestDiffTracker()
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName,
		Config:      NewOutboundServiceConfig(serviceName, nil),
		State:       StateCreationInProgress,
	}
	dt.pendingPods[serviceName] = []PendingPodUpdate{
		{PodKey: podKey, PodUID: podUID, Location: location, Address: address},
	}

	dt.DeletePod(serviceName, location, []string{address}, "ns", "egress-pod", podUID)

	dt.mu.Lock()
	defer dt.mu.Unlock()
	assert.Empty(t, dt.pendingPods[serviceName],
		"a pod's own delete must still cancel its buffered address")
}

// TestDeletePodWithoutAddresses_KeepsReplacementBufferedAddresses pins the same rapid-recreate
// guard on the no-IP delete path.
//
// A pod observed terminating before it ever reported a PodIP is deleted by key rather than by
// address. Cancelling every buffered entry for that key would also cancel the addresses a same-name
// replacement has already buffered under a different UID, silently removing a live pod's egress.
func TestDeletePodWithoutAddresses_KeepsReplacementBufferedAddresses(t *testing.T) {
	const (
		serviceName = "egress-c"
		podKey      = "ns/egress-pod"
		location    = "10.0.0.1"
		oldUID      = "uid-old"
		newUID      = "uid-new"
	)

	dt := newTestDiffTracker()
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName,
		Config:      NewOutboundServiceConfig(serviceName, nil),
		State:       StateCreationInProgress,
	}
	dt.pendingPods[serviceName] = []PendingPodUpdate{
		{PodKey: podKey, PodUID: newUID, Location: location, Address: "10.244.0.9"},
	}

	dt.DeletePodWithoutAddresses(serviceName, "ns", "egress-pod", oldUID)

	dt.mu.Lock()
	defer dt.mu.Unlock()
	buffered := dt.pendingPods[serviceName]
	if assert.Len(t, buffered, 1, "a no-IP delete for the old pod must not cancel the replacement") {
		assert.Equal(t, newUID, buffered[0].PodUID)
	}
}

// TestDeletePodWithoutAddresses_MatchingUIDCancelsBufferedAddresses is the control: the pod's own
// no-IP delete must still clear its buffered entries.
func TestDeletePodWithoutAddresses_MatchingUIDCancelsBufferedAddresses(t *testing.T) {
	const (
		serviceName = "egress-d"
		podKey      = "ns/egress-pod"
		podUID      = "uid-1"
	)

	dt := newTestDiffTracker()
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName,
		Config:      NewOutboundServiceConfig(serviceName, nil),
		State:       StateCreationInProgress,
	}
	dt.pendingPods[serviceName] = []PendingPodUpdate{
		{PodKey: podKey, PodUID: podUID, Location: "10.0.0.1", Address: "10.244.0.9"},
	}

	dt.DeletePodWithoutAddresses(serviceName, "ns", "egress-pod", podUID)

	dt.mu.Lock()
	defer dt.mu.Unlock()
	assert.Empty(t, dt.pendingPods[serviceName],
		"a pod's own no-IP delete must still cancel its buffered addresses")
}

func TestInboundTeardownDoesNotBlockSameRawEgressIdentity(t *testing.T) {
	const uid, hostIP, oldIP = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "10.0.0.1", "10.244.0.5"
	serviceName, egressName := inboundServiceName(uid), outboundServiceName(uid)
	for _, source := range []string{"registration", "operation", "untracked"} {
		t.Run(source, func(t *testing.T) {
			pod := newTestPod("ns", "fresh-egress", uid, hostIP, "10.244.0.9", v1.PodRunning, nil)
			pod.UID = "fresh-uid"
			pod.Annotations = map[string]string{consts.PodAnnotationServiceEgressGatewayResourceGroup: "byo-rg"}
			dt := newTestDiffTracker()
			dt.kubeClient = fake.NewSimpleClientset(pod)
			dt.K8sResources.Services.Insert(serviceName)
			dt.K8sResources.Nodes[hostIP] = Node{Pods: map[string]Pod{oldIP: {InboundIdentities: utilsets.NewString(serviceName)}}}
			switch source {
			case "registration":
				dt.NRPResources.LoadBalancers.Insert(serviceName)
				dt.NRPResources.Locations[hostIP] = NRPLocation{Addresses: map[string]NRPAddress{oldIP: {Services: utilsets.NewString(serviceName)}}}
			case "operation":
				dt.pendingServiceOps[serviceName] = &ServiceOperationState{
					ServiceName: serviceName, Config: NewInboundServiceConfig(serviceName, nil), State: StateNotStarted,
				}
			}
			dt.DeleteService(serviceName, true, false)
			assert.False(t, dt.K8sResources.Services.Has(serviceName))
			assert.False(t, podIPTracked(&dt.K8sResources, oldIP), "untracked deletion must also remove old inbound desired addresses")
			dt.podInformerAddPod(pod)
			assert.Contains(t, dt.pendingServiceOps, egressName, "egress must not wait for inbound cleanup")
			if _, tracked := dt.pendingServiceOps[serviceName]; tracked {
				dt.NRPResources.Locations = map[string]NRPLocation{}
				dt.CheckPendingServiceDeletions()
				dt.UpdateNRPLoadBalancers(SyncServicesReturnType{Removals: utilsets.NewString(serviceName)})
				dt.OnServiceCreationComplete(serviceName, true, nil)
			}
			if assert.Contains(t, dt.pendingServiceOps, egressName) {
				assert.False(t, dt.pendingServiceOps[egressName].Config.IsInbound)
				assert.Equal(t, StateNotStarted, dt.pendingServiceOps[egressName].State)
			}
			current, err := dt.kubeClient.CoreV1().Pods("ns").Get(context.Background(), pod.Name, metav1.GetOptions{})
			assert.NoError(t, err)
			assert.True(t, hasPodFinalizer(current), "fresh outbound admission must no longer be rejected")
		})
	}
}

func TestInboundDesiredMembershipTracksRecreation(t *testing.T) {
	const uid = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	dt := newTestDiffTracker()
	config := NewInboundServiceConfig(uid, makeInboundConfig(80))
	assert.NoError(t, dt.AddService(config))
	assert.True(t, dt.K8sResources.Services.Has(uid))
	dt.DeleteService(uid, true, false)
	assert.False(t, dt.K8sResources.Services.Has(uid))
	assert.NoError(t, dt.UpdateService(config))
	assert.True(t, dt.K8sResources.Services.Has(uid))
	assert.True(t, dt.pendingServiceOps[uid].RecreateAfterDeletion)
	dt.DeleteService(uid, true, false)
	assert.False(t, dt.K8sResources.Services.Has(uid))
	assert.False(t, dt.pendingServiceOps[uid].RecreateAfterDeletion)
}

func TestInboundAndOutboundNamesCoexist(t *testing.T) {
	const uid = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	inboundName, outboundName := inboundServiceName(uid), outboundServiceName(uid)
	for _, inboundFirst := range []bool{true, false} {
		dt := newTestDiffTracker()
		inbound := NewInboundServiceConfig(inboundName, makeInboundConfig(80))
		outbound := NewOutboundServiceConfig(outboundName, &OutboundConfig{})
		first, second := inbound, outbound
		if !inboundFirst {
			first, second = outbound, inbound
		}
		assert.NoError(t, dt.AddService(first))
		assert.NoError(t, dt.AddService(second))
		assert.Len(t, dt.pendingServiceOps, 2)
		beforeOutbound := *dt.pendingServiceOps[outboundName]
		assert.NoError(t, dt.UpdateService(NewInboundServiceConfig(inboundName, makeInboundConfig(8080))))
		assert.Equal(t, beforeOutbound, *dt.pendingServiceOps[outboundName])
		dt.DeleteService(inboundName, true, false)
		assert.Equal(t, beforeOutbound, *dt.pendingServiceOps[outboundName])
		assert.NotEqual(t, PublicIPName(inboundName), PublicIPName(outboundName))
	}
}

func TestReservedServiceNamesStayProtected(t *testing.T) {
	for _, name := range []string{
		DefaultOutboundNATGatewayName,
		inboundServiceName("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"),
		outboundServiceName("rp-owned"),
	} {
		t.Run(name, func(t *testing.T) {
			dt := newTestDiffTracker()
			dt.NRPResources.ReservedOutboundServices = utilsets.NewString(name)
			dt.K8sResources.Services.Insert(name)
			dt.K8sResources.Egresses.Insert(name)
			assert.Error(t, dt.AddService(NewInboundServiceConfig(name, nil)))
			assert.Error(t, dt.AddService(NewOutboundServiceConfig(name, nil)))
			assert.Error(t, dt.UpdateService(NewInboundServiceConfig(name, makeInboundConfig(80))))
			dt.UpdateEndpoints(name, nil, map[string]string{"10.244.0.1": "10.0.0.1"})
			dt.AddPodWithUID(name, "ns/pod", "pod-uid", "10.0.0.1", "10.244.0.1")
			dt.DeleteService(name, true, true)
			dt.DeleteService(name, false, true)
			assert.Empty(t, dt.pendingServiceOps)
			assert.Empty(t, dt.pendingServiceDeletions)
			assert.Empty(t, dt.pendingEndpoints)
			assert.Empty(t, dt.pendingPods)
			assert.Empty(t, dt.K8sResources.Nodes)
		})
	}
}

func TestInboundAdmissionPreservesOutboundOwner(t *testing.T) {
	const uid = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	inboundName, serviceName := inboundServiceName(uid), outboundServiceName(uid)
	for name, state := range map[string]ResourceState{
		"not started": StateNotStarted, "creating": StateCreationInProgress, "created": StateCreated,
		"deletion pending": StateDeletionPending, "deleting": StateDeletionInProgress,
	} {
		t.Run(name, func(t *testing.T) {
			dt := newTestDiffTracker()
			op := &ServiceOperationState{ServiceName: serviceName, Config: NewOutboundServiceConfig(serviceName, &OutboundConfig{}), State: state}
			dt.pendingServiceOps[serviceName] = op
			before := *op
			dt.pendingPods[serviceName] = []PendingPodUpdate{{PodKey: "ns/egress", PodUID: "pod-uid", Address: "10.244.0.5", Location: "10.0.0.1"}}
			assert.NoError(t, dt.AddService(NewInboundServiceConfig(inboundName, makeInboundConfig(80))))
			svc := &v1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "service", Namespace: "ns", UID: types.UID(uid)},
				Spec:       v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer, Ports: []v1.ServicePort{{Port: 80, Protocol: v1.ProtocolTCP}}},
			}
			assert.NoError(t, dt.ReconcileInboundService(svc))
			assert.Equal(t, before, *op)
			dt.UpdateEndpoints(inboundName, nil, map[string]string{"10.244.0.9": "10.0.0.1"})
			assert.Empty(t, dt.pendingEndpoints[serviceName])
			assert.NotEmpty(t, dt.pendingEndpoints[inboundName])
			dt.DeleteService(inboundName, true, false)
			assert.Equal(t, before, *op)
			assert.Len(t, dt.pendingPods[serviceName], 1, "inbound deletion must not discard the outbound member")
			assert.Empty(t, dt.pendingServiceDeletions)

			distinct := svc.DeepCopy()
			distinct.UID = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
			assert.NoError(t, dt.ReconcileInboundService(distinct))
			assert.True(t, dt.pendingServiceOps[ServiceName(distinct)].Config.IsInbound)
		})
	}
}

func TestOutboundCleanupPreservesSameRawInboundService(t *testing.T) {
	const uid, hostIP, podIP = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "10.0.0.1", "10.244.0.5"
	inboundName, serviceName := inboundServiceName(uid), outboundServiceName(uid)
	deletionTime := metav1.Now()
	pod := newTestPod("ns", "egress", uid, hostIP, podIP, v1.PodRunning, &deletionTime)
	pod.UID = "pod-uid"
	pod.Finalizers = []string{ServiceGatewayPodCleanupFinalizer}
	dt := newTestDiffTracker()
	dt.kubeClient = fake.NewSimpleClientset(pod)
	dt.NRPResources.NATGateways.Insert(serviceName)
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName, Config: NewOutboundServiceConfig(serviceName, &OutboundConfig{}), State: StateCreated,
	}
	dt.setBYONATGatewayID(serviceName, byoNATGatewayARMID(serviceName))
	dt.AddPodWithUID(serviceName, "ns/egress", string(pod.UID), hostIP, podIP)
	dt.NRPResources.Locations[hostIP] = NRPLocation{Addresses: map[string]NRPAddress{podIP: {Services: utilsets.NewString(serviceName)}}}
	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "service", Namespace: "ns", UID: types.UID(uid)},
		Spec:       v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer, Ports: []v1.ServicePort{{Port: 80, Protocol: v1.ProtocolTCP}}},
	}
	assert.NoError(t, dt.ReconcileInboundService(svc))
	beforeInbound := *dt.pendingServiceOps[inboundName]
	result := dt.DeletePod(serviceName, hostIP, []string{podIP}, "ns", pod.Name, string(pod.UID))
	assert.True(t, result.IsLastPod)
	assert.False(t, dt.pendingServiceOps[serviceName].Config.IsInbound)
	assert.False(t, dt.outboundServiceHasLiveOrBufferedPodLocked(serviceName), "outbound deletion must still drain its desired address")
	assert.NoError(t, dt.ReconcileInboundService(svc), "inbound is independent of outbound cleanup")

	dt.NRPResources.Locations = map[string]NRPLocation{}
	dt.CheckPendingServiceDeletions()
	dt.UpdateNRPNATGateways(SyncServicesReturnType{Removals: utilsets.NewString(serviceName)})
	assert.NoError(t, dt.RemoveLastPodFinalizers(context.Background(), serviceName))
	assert.Equal(t, byoNATGatewayARMID(serviceName), dt.byoNATGatewayID(serviceName))
	dt.OnServiceCreationComplete(serviceName, true, nil)
	assert.Empty(t, dt.byoNATGatewayID(serviceName))
	assert.NotContains(t, dt.pendingServiceOps, serviceName)
	assert.Equal(t, beforeInbound, *dt.pendingServiceOps[inboundName])
	assert.NoError(t, dt.ReconcileInboundService(svc))
	assert.True(t, dt.pendingServiceOps[inboundName].Config.IsInbound)
	assert.Equal(t, StateNotStarted, dt.pendingServiceOps[inboundName].State)
}

func TestInboundAdmissionPreservesRecoveredOutboundOwner(t *testing.T) {
	const uid = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	inboundName, serviceName := inboundServiceName(uid), outboundServiceName(uid)
	for _, source := range []string{"registration", "cleanup record", "RP default"} {
		t.Run(source, func(t *testing.T) {
			dt := newTestDiffTracker()
			switch source {
			case "registration":
				dt.NRPResources.NATGateways.Insert(serviceName)
			case "cleanup record":
				dt.setBYONATGatewayID(serviceName, byoNATGatewayARMID(serviceName))
			case "RP default":
				dt.NRPResources.ReservedOutboundServices = utilsets.NewString(serviceName)
			}
			svc := &v1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "service", Namespace: "ns", UID: types.UID(uid)},
				Spec:       v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer, Ports: []v1.ServicePort{{Port: 80, Protocol: v1.ProtocolTCP}}},
			}
			assert.NoError(t, dt.ReconcileInboundService(svc))
			assert.NoError(t, dt.AddService(NewInboundServiceConfig(inboundName, makeInboundConfig(80))))
			assert.True(t, dt.pendingServiceOps[inboundName].Config.IsInbound)
			assert.NotContains(t, dt.pendingServiceOps, serviceName)
			switch source {
			case "registration":
				assert.True(t, dt.NRPResources.NATGateways.Has(serviceName))
			case "cleanup record":
				assert.Equal(t, byoNATGatewayARMID(serviceName), dt.byoNATGatewayID(serviceName))
			case "RP default":
				assert.Error(t, dt.AddService(NewOutboundServiceConfig(serviceName, nil)))
				assert.True(t, dt.NRPResources.ReservedOutboundServices.Has(serviceName))
			}
		})
	}
}

func TestRecoveredInboundIdentityAllowsSameRawOutboundWork(t *testing.T) {
	const uid = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	inboundName, serviceName := inboundServiceName(uid), outboundServiceName(uid)
	for _, source := range []string{"NRP", "Kubernetes"} {
		for _, entry := range []string{"AddService", "AddPod", "orphan deletion", "diff addition", "diff removal", "no-IP deletion"} {
			t.Run(source+"/"+entry, func(t *testing.T) {
				dt := newTestDiffTracker()
				if source == "NRP" {
					dt.NRPResources.LoadBalancers.Insert(inboundName)
				} else {
					dt.K8sResources.Services.Insert(inboundName)
				}
				switch entry {
				case "AddService":
					assert.NoError(t, dt.AddService(NewOutboundServiceConfig(serviceName, &OutboundConfig{})))
				case "AddPod":
					dt.AddPodWithUID(serviceName, "ns/pod", "pod-uid", "10.0.0.1", "10.244.0.5")
				case "orphan deletion":
					dt.DeleteService(serviceName, false, true)
				case "diff addition":
					dt.K8sResources.Egresses.Insert(serviceName)
				case "diff removal":
					dt.NRPResources.NATGateways.Insert(serviceName)
				case "no-IP deletion":
					dt.NRPResources.NATGateways.Insert(serviceName)
					dt.NRPResources.Locations["10.0.0.1"] = NRPLocation{
						Addresses: map[string]NRPAddress{"10.244.0.5": {Services: utilsets.NewString(serviceName)}},
					}
					result := dt.DeletePodWithoutAddresses(serviceName, "ns", "pod", "pod-uid")
					assert.True(t, result.Enqueued)
					assert.True(t, result.IsLastPod)
					assert.Equal(t, PodFinalizerDecisionHoldForServiceDeletion, result.FinalizerDecision)
					pending := dt.pendingPodDeletions["ns/pod"]
					if !assert.NotNil(t, pending) {
						return
					}
					assert.Equal(t, serviceName, pending.ServiceName)
					assert.Equal(t, "pod-uid", pending.UID)
					assert.True(t, pending.VerifyServiceDrain)
					assert.Len(t, dt.locationsUpdaterTrigger, 1)
				}
				diff := dt.GetSyncNRPNATGateways()
				assert.Equal(t, entry == "diff addition", diff.Additions.Has(serviceName))
				assert.Equal(t, entry == "diff removal" || entry == "no-IP deletion", diff.Removals.Has(serviceName))
				assert.NotContains(t, dt.pendingServiceOps, inboundName)
				switch entry {
				case "AddService", "AddPod", "orphan deletion", "no-IP deletion":
					op := dt.pendingServiceOps[serviceName]
					if !assert.NotNil(t, op) {
						return
					}
					assert.False(t, op.Config.IsInbound)
					switch entry {
					case "AddService", "AddPod":
						assert.Equal(t, StateNotStarted, op.State)
						assert.Len(t, dt.serviceUpdaterTrigger, 1)
						if entry == "AddPod" {
							assert.Len(t, dt.pendingPods[serviceName], 1)
						}
					case "orphan deletion":
						assert.True(t, op.IsOrphan)
						assert.Equal(t, StateDeletionInProgress, op.State)
						assert.Len(t, dt.serviceUpdaterTrigger, 1)
					case "no-IP deletion":
						assert.Equal(t, StateDeletionPending, op.State)
					}
				default:
					assert.NotContains(t, dt.pendingServiceOps, serviceName)
				}
				if source == "NRP" {
					assert.True(t, dt.NRPResources.LoadBalancers.Has(inboundName))
				} else {
					assert.True(t, dt.K8sResources.Services.Has(inboundName))
				}
			})
		}
	}
}

func TestAddPod_SeparatesSameRawInboundIdentity(t *testing.T) {
	const uid = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	inboundName, sameRawEgress := inboundServiceName(uid), outboundServiceName(uid)
	egressName := outboundServiceName("team-egress")

	dt := newTestDiffTracker()
	dt.pendingServiceOps[inboundName] = &ServiceOperationState{
		ServiceName: inboundName,
		Config:      NewInboundServiceConfig(inboundName, nil),
		State:       StateCreated,
	}
	dt.NRPResources.LoadBalancers.Insert(inboundName)

	dt.AddPodWithUID(sameRawEgress, "shared/pod", "pod-uid-1", "10.0.0.1", "10.244.0.5")

	dt.mu.Lock()
	op := dt.pendingServiceOps[inboundName]
	_, nodeTracked := dt.K8sResources.Nodes["10.0.0.1"]
	bufferedPods := len(dt.pendingPods[inboundName])
	readyAsOutbound := dt.isServiceReadyToSync(inboundName, false)
	dt.mu.Unlock()

	assert.True(t, op.Config.IsInbound, "the inbound operation must be left untouched")
	assert.Equal(t, StateCreated, op.State, "the inbound operation must not be re-purposed as outbound")
	assert.False(t, nodeTracked, "the egress pod must not be published under the inbound service's identity")
	assert.Zero(t, bufferedPods, "the colliding pod must not be buffered against the inbound operation")
	assert.Contains(t, dt.pendingServiceOps, sameRawEgress)
	assert.Len(t, dt.pendingPods[sameRawEgress], 1)
	assert.False(t, readyAsOutbound,
		"an inbound LoadBalancer must never satisfy an outbound readiness check for the same key")

	// Control: a non-colliding egress identity registers as normal.
	dt.AddPodWithUID(egressName, "team/pod", "pod-uid-2", "10.0.0.2", "10.244.0.6")
	dt.mu.Lock()
	ctlOp, ctlExists := dt.pendingServiceOps[egressName]
	ctlBuffered := len(dt.pendingPods[egressName])
	dt.mu.Unlock()
	if assert.True(t, ctlExists, "control: an ordinary egress identity must create its own operation") {
		assert.False(t, ctlOp.Config.IsInbound, "control: that operation must be outbound")
	}
	assert.Equal(t, 1, ctlBuffered, "control: the egress pod must be buffered for its own service")
}

// TestAddPod_DoesNotReviveOutboundServiceWhoseDeleteWasAttempted pins that the revive only fires
// while nothing has been dispatched to Azure. deleteOutboundService is not transactional: on failure
// it still deletes the NAT Gateway and Public IP, so reviving would publish pods to a gateway that
// no longer exists. RetryCount==0 is the control: an untouched deletion still revives.
func TestAddPod_DoesNotReviveOutboundServiceWhoseDeleteWasAttempted(t *testing.T) {
	newTrackerWithPendingDelete := func(retryCount int) *DiffTracker {
		dt := newTestDiffTracker()

		dt.pendingServiceOps["egress"] = &ServiceOperationState{
			ServiceName: "egress",
			Config:      NewOutboundServiceConfig("egress", nil),
			State:       StateDeletionPending,
			RetryCount:  retryCount,
		}
		dt.pendingServiceDeletions["egress"] = &PendingServiceDeletion{ServiceName: "egress"}
		return dt
	}

	attempted := newTrackerWithPendingDelete(1)
	attempted.AddPodWithUID("egress", "ns/replacement", "uid-1", "10.0.0.1", "10.244.0.5")
	attempted.mu.Lock()
	attemptedState := attempted.pendingServiceOps["egress"].State
	_, attemptedStillDeleting := attempted.pendingServiceDeletions["egress"]
	attemptedBuffered := len(attempted.pendingPods["egress"])
	attempted.mu.Unlock()

	assert.Equal(t, StateDeletionPending, attemptedState,
		"a deletion that already ran against Azure must not be revived: its NAT Gateway and PIP may be gone")
	assert.True(t, attemptedStillDeleting, "the pending deletion record must survive so the delete completes")
	assert.Equal(t, 1, attemptedBuffered,
		"the pod must be buffered so the delete-success path re-creates the service for it")

	fresh := newTrackerWithPendingDelete(0)
	fresh.AddPodWithUID("egress", "ns/replacement", "uid-1", "10.0.0.1", "10.244.0.5")
	fresh.mu.Lock()
	freshState := fresh.pendingServiceOps["egress"].State
	_, freshStillDeleting := fresh.pendingServiceDeletions["egress"]
	fresh.mu.Unlock()

	assert.Equal(t, StateCreated, freshState,
		"control: an undispatched deletion must still revive so a sole egress pod's IP change keeps egress")
	assert.False(t, freshStillDeleting, "control: reviving must clear the pending deletion record")
}

// TestReconcileInboundService_SkipsServiceBeingDeleted pins that a Service carrying a
// DeletionTimestamp is never provisioned and never records a recreate intent against its own
// in-flight deletion. Upstream keeps calling EnsureLoadBalancer for one, because it drops its own
// cleanup finalizer as soon as EnsureLoadBalancerDeleted returns. Rebuilding from there strands the
// resources once our finalizer clears. The live Service is the control.
func TestReconcileInboundService_SkipsServiceBeingDeleted(t *testing.T) {
	newSvc := func(uid string, deleting bool) *v1.Service {
		svc := &v1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "ns", UID: types.UID(uid)},
			Spec: v1.ServiceSpec{
				Type:  v1.ServiceTypeLoadBalancer,
				Ports: []v1.ServicePort{{Port: 80, Protocol: v1.ProtocolTCP}},
			},
		}
		if deleting {
			now := metav1.Now()
			svc.DeletionTimestamp = &now
		}
		return svc
	}

	// A deletion is already in flight for this UID.
	const uid = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	deleting := newTestDiffTracker()
	deleting.pendingServiceOps[inboundServiceName(uid)] = &ServiceOperationState{
		ServiceName: inboundServiceName(uid),
		Config:      NewInboundServiceConfig(inboundServiceName(uid), nil),
		State:       StateDeletionInProgress,
	}

	assert.NoError(t, deleting.ReconcileInboundService(newSvc(uid, true)))

	deleting.mu.Lock()
	op := deleting.pendingServiceOps[inboundServiceName(uid)]
	deleting.mu.Unlock()
	assert.Equal(t, StateDeletionInProgress, op.State,
		"a Terminating Service must not disturb its own in-flight deletion")
	assert.False(t, op.RecreateAfterDeletion,
		"a Terminating Service must not arm RecreateAfterDeletion: the rebuilt Azure resources would never be deleted")

	// Control: the same Service, still live, records the recreate intent as designed.
	live := newTestDiffTracker()
	live.pendingServiceOps[inboundServiceName(uid)] = &ServiceOperationState{
		ServiceName: inboundServiceName(uid),
		Config:      NewInboundServiceConfig(inboundServiceName(uid), nil),
		State:       StateDeletionInProgress,
	}

	assert.NoError(t, live.ReconcileInboundService(newSvc(uid, false)))

	live.mu.Lock()
	ctlOp := live.pendingServiceOps[inboundServiceName(uid)]
	live.mu.Unlock()
	assert.True(t, ctlOp.RecreateAfterDeletion,
		"control: a live Service redeclared during deletion must still be re-created")
}

// TestReconcileInboundService_DeletingServiceIsNotProvisionedFromScratch covers the same guard for
// an untracked Service, the shape a CCM restart produces.
func TestReconcileInboundService_DeletingServiceIsNotProvisionedFromScratch(t *testing.T) {
	now := metav1.Now()
	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: "web", Namespace: "ns", UID: types.UID("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"),
			DeletionTimestamp: &now,
		},
		Spec: v1.ServiceSpec{
			Type:  v1.ServiceTypeLoadBalancer,
			Ports: []v1.ServicePort{{Port: 80, Protocol: v1.ProtocolTCP}},
		},
	}

	dt := newTestDiffTracker()
	assert.NoError(t, dt.ReconcileInboundService(svc))

	dt.mu.Lock()
	tracked := len(dt.pendingServiceOps)
	dt.mu.Unlock()
	assert.Zero(t, tracked, "a Terminating Service must not be provisioned from scratch after a restart")
}

// TestOnServiceCreationComplete_TerminalParkEmitsWarningEvent verifies a terminal park reaches the
// Service as a Warning Event. A transient failure is the control: it retries, so it must stay
// silent.
func TestOnServiceCreationComplete_TerminalParkEmitsWarningEvent(t *testing.T) {
	newTracker := func(uid string) (*DiffTracker, *record.FakeRecorder) {
		svc := &v1.Service{ObjectMeta: metav1.ObjectMeta{
			Namespace: "default", Name: "svc", UID: types.UID(uid),
		}}
		dt := newTestDiffTracker()
		dt.kubeClient = fake.NewSimpleClientset(svc)
		recorder := record.NewFakeRecorder(10)
		dt.eventRecorder = recorder

		config := NewInboundServiceConfig(inboundServiceName(uid), &InboundConfig{
			FrontendPorts: []PortMapping{{Port: 65535, Protocol: "TCP"}},
		})
		config.Namespace = "default"
		config.Name = "svc"
		dt.pendingServiceOps[inboundServiceName(uid)] = &ServiceOperationState{
			ServiceName: inboundServiceName(uid),
			Config:      config,
			State:       StateCreationInProgress,
		}
		return dt, recorder
	}

	// The park is decided under dt.mu and the Event needs it again, so a regression deadlocks
	// rather than fails.
	completeWithin := func(t *testing.T, dt *DiffTracker, uid string, err error) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			dt.OnServiceCreationComplete(inboundServiceName(uid), false, err)
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("OnServiceCreationComplete deadlocked emitting the parked-service Event")
		}
	}

	t.Run("terminal failure reports the reason on the Service", func(t *testing.T) {
		dt, recorder := newTracker("svc-parked")
		completeWithin(t, dt, "svc-parked", newTerminalError(errors.New("frontend port 65535 out of range")))

		assert.True(t, dt.pendingServiceOps[inboundServiceName("svc-parked")].CreationFailedTerminal)
		select {
		case event := <-recorder.Events:
			assert.Contains(t, event, "Warning")
			assert.Contains(t, event, "ServiceGatewayConfigurationRejected")
			assert.Contains(t, event, "frontend port 65535 out of range")
			assert.Contains(t, event, "will not be retried until the Service spec changes")
		default:
			t.Fatal("a parked service must report the reason as an Event on the Service")
		}
	})

	t.Run("a parked update reports the reason on the Service", func(t *testing.T) {
		dt, recorder := newTracker("svc-parked-update")
		dt.pendingServiceOps[inboundServiceName("svc-parked-update")].State = StateUpdateInProgress
		completeWithin(t, dt, "svc-parked-update", newTerminalError(errors.New("unsupported protocol SCTP")))

		assert.True(t, dt.pendingServiceOps[inboundServiceName("svc-parked-update")].CreationFailedTerminal)
		select {
		case event := <-recorder.Events:
			assert.Contains(t, event, "ServiceGatewayConfigurationRejected")
			assert.Contains(t, event, "unsupported protocol SCTP")
		default:
			t.Fatal("a parked update must report the reason as an Event on the Service")
		}
	})

	t.Run("transient failure stays silent", func(t *testing.T) {
		dt, recorder := newTracker("svc-transient")
		completeWithin(t, dt, "svc-transient", errors.New("throttled, try again"))

		assert.False(t, dt.pendingServiceOps[inboundServiceName("svc-transient")].CreationFailedTerminal)
		select {
		case event := <-recorder.Events:
			t.Fatalf("a retryable failure must not raise an Event, got %q", event)
		default:
		}
	})
}

// TestPublicEntryPointsAlwaysReleaseLock drives every early-return branch of the entry points that
// unlock manually rather than by defer, and asserts the mutex is free afterwards. A branch that
// returns without unlocking would otherwise surface as a deadlock elsewhere.
func TestPublicEntryPointsAlwaysReleaseLock(t *testing.T) {
	const uid = "11111111-1111-1111-1111-111111111111"

	inbound := func() ServiceConfig {
		return NewInboundServiceConfig(uid, &InboundConfig{
			FrontendPorts: []PortMapping{{Port: 80, Protocol: "TCP"}},
			BackendPorts:  []PortMapping{{Port: 8080, Protocol: "TCP"}},
		})
	}

	cases := []struct {
		name string
		run  func(dt *DiffTracker)
	}{
		{"AddService invalid config", func(dt *DiffTracker) {
			assert.Error(t, dt.AddService(ServiceConfig{}))
		}},
		{"AddService LB already in NRP", func(dt *DiffTracker) {
			dt.NRPResources.LoadBalancers.Insert(uid)
			assert.NoError(t, dt.AddService(inbound()))
		}},
		{"AddService NAT already in NRP", func(dt *DiffTracker) {
			dt.NRPResources.NATGateways.Insert(uid)
			assert.NoError(t, dt.AddService(NewOutboundServiceConfig(uid, nil)))
		}},
		{"AddService already tracked", func(dt *DiffTracker) {
			dt.pendingServiceOps[uid] = &ServiceOperationState{ServiceName: uid, Config: inbound(), State: StateCreated}
			assert.NoError(t, dt.AddService(inbound()))
		}},
		{"AddService creates", func(dt *DiffTracker) {
			assert.NoError(t, dt.AddService(inbound()))
		}},
		{"UpdateService invalid config", func(dt *DiffTracker) {
			assert.Error(t, dt.UpdateService(ServiceConfig{}))
		}},
		{"UpdateService outbound is ignored", func(dt *DiffTracker) {
			assert.NoError(t, dt.UpdateService(NewOutboundServiceConfig(uid, nil)))
		}},
		{"UpdateService untracked delegates to add", func(dt *DiffTracker) {
			defer assertUpdateServiceLocks(t, dt,
				"Delegated untracked service update to add", "Added service request",
				"Skipped endpoint cache replay because dependencies are unavailable", "Sent service updater trigger")()
			assert.NoError(t, dt.UpdateService(inbound()))
		}},
		{"UpdateService name reserved before delegated add", func(dt *DiffTracker) {
			dt.logger = funcr.New(func(_, message string) {
				if strings.Contains(message, "Delegated untracked service update to add") {
					if !dt.mu.TryLock() {
						t.Error("delegation must release the state lock")
						return
					}
					dt.NRPResources.ReservedOutboundServices = utilsets.NewString(uid)
					dt.mu.Unlock()
				}
			}, funcr.Options{Verbosity: 5})
			assert.ErrorContains(t, dt.UpdateService(inbound()), "reserved")
			assert.NotContains(t, dt.pendingServiceOps, uid)
			assert.Empty(t, dt.serviceUpdaterTrigger)
		}},
		{"UpdateService reserved name", func(dt *DiffTracker) {
			defer assertUpdateServiceLocks(t, dt)()
			dt.NRPResources.ReservedOutboundServices = utilsets.NewString(uid)
			assert.ErrorContains(t, dt.UpdateService(inbound()), "reserved")
			assert.NotContains(t, dt.pendingServiceOps, uid)
			assert.Empty(t, dt.serviceUpdaterTrigger)
		}},
		{"UpdateService untracked but in NRP", func(dt *DiffTracker) {
			defer assertUpdateServiceLocks(t, dt,
				"Created tracking entry for existing service update", "Sent service updater trigger")()
			dt.NRPResources.LoadBalancers.Insert(uid)
			assert.NoError(t, dt.UpdateService(inbound()))
		}},
		{"UpdateService parked with unchanged spec", func(dt *DiffTracker) {
			defer assertUpdateServiceLocks(t, dt, "Skipped parked service with unchanged spec")()
			dt.pendingServiceOps[uid] = &ServiceOperationState{
				ServiceName: uid, Config: inbound(), State: StateNotStarted, CreationFailedTerminal: true,
			}
			assert.NoError(t, dt.UpdateService(inbound()))
		}},
		{"UpdateService parked with changed spec", func(dt *DiffTracker) {
			defer assertUpdateServiceLocks(t, dt,
				"Reattempted service creation after terminal failure and spec change", "Sent service updater trigger")()
			dt.pendingServiceOps[uid] = &ServiceOperationState{
				ServiceName: uid, Config: inbound(), State: StateNotStarted, CreationFailedTerminal: true,
			}
			changed := NewInboundServiceConfig(uid, &InboundConfig{
				FrontendPorts: []PortMapping{{Port: 443, Protocol: "TCP"}},
				BackendPorts:  []PortMapping{{Port: 8443, Protocol: "TCP"}},
			})
			assert.NoError(t, dt.UpdateService(changed))
		}},
		{"UpdateService created and unchanged", func(dt *DiffTracker) {
			defer assertUpdateServiceLocks(t, dt, "Skipped unchanged service config")()
			applied := inbound()
			dt.pendingServiceOps[uid] = &ServiceOperationState{
				ServiceName: uid, Config: applied, LastAppliedConfig: &applied, State: StateCreated,
			}
			assert.NoError(t, dt.UpdateService(inbound()))
		}},
		{"UpdateService while deleting", func(dt *DiffTracker) {
			defer assertUpdateServiceLocks(t, dt,
				"Skipped endpoint cache replay because dependencies are unavailable", "Buffered service recreate intent during deletion")()
			dt.pendingServiceOps[uid] = &ServiceOperationState{ServiceName: uid, Config: inbound(), State: StateDeletionInProgress}
			assert.NoError(t, dt.UpdateService(inbound()))
		}},
		{"DeleteService untracked", func(dt *DiffTracker) {
			dt.DeleteService(uid, true, false)
		}},
		{"DeleteService tracked", func(dt *DiffTracker) {
			dt.pendingServiceOps[uid] = &ServiceOperationState{ServiceName: uid, Config: inbound(), State: StateCreated}
			dt.DeleteService(uid, true, false)
		}},
		{"DeleteService already deleting", func(dt *DiffTracker) {
			dt.pendingServiceOps[uid] = &ServiceOperationState{ServiceName: uid, Config: inbound(), State: StateDeletionInProgress}
			dt.DeleteService(uid, true, false)
		}},
		{"UpdateEndpoints untracked", func(dt *DiffTracker) {
			dt.UpdateEndpoints(uid, nil, map[string]string{"10.0.0.1": "10.1.0.1"})
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dt := newTestDiffTracker()
			done := make(chan struct{})
			go func() {
				defer close(done)
				tc.run(dt)
			}()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("entry point did not return; a branch is holding the lock")
			}

			if !dt.mu.TryLock() {
				t.Fatal("the lock was still held after the call returned")
			}
			dt.mu.Unlock()
		})
	}
}

// TestHandleEmptyOutboundService_FailedCreateSchedulesTeardown pins that a create which already
// reached Azure is torn down when its last pod goes away. createOutboundService creates the Public
// IP and NAT Gateway before the NRP registration that records them, and a failed create returns to
// StateNotStarted, so treating that state as "nothing was dispatched" drops the only tracking that
// could delete them.
func TestHandleEmptyOutboundService_FailedCreateSchedulesTeardown(t *testing.T) {
	const egress = "egress-partial-create"

	newTrackerWithPod := func() *DiffTracker {
		dt := newTestDiffTracker()
		dt.AddPodWithUID(egress, "ns/pod1", "pod-uid-1", "10.1.0.1", "10.0.0.1")
		return dt
	}

	t.Run("a create that already reached Azure is torn down", func(t *testing.T) {
		dt := newTrackerWithPod()
		// One failed attempt: the Public IP and NAT Gateway may exist in Azure, but the NRP
		// registration that records them never ran.
		dt.OnServiceCreationComplete(egress, false, errors.New("NAT Gateway create failed"))
		op := dt.pendingServiceOps[egress]
		assert.Equal(t, StateNotStarted, op.State)
		assert.Greater(t, op.RetryCount, 0)
		assert.False(t, dt.NRPResources.NATGateways.Has(egress), "NRP never recorded the resources")

		dt.DeletePod(egress, "10.1.0.1", []string{"10.0.0.1"}, "ns", "pod1", "pod-uid-1")

		op, tracked := dt.pendingServiceOps[egress]
		assert.True(t, tracked, "tracking must survive so the Azure resources can be deleted")
		assert.Equal(t, StateDeletionInProgress, op.State)
		assert.Contains(t, dt.pendingServiceDeletions, egress)
	})

	t.Run("a create that was never dispatched is still aborted", func(t *testing.T) {
		dt := newTrackerWithPod()
		op := dt.pendingServiceOps[egress]
		assert.Equal(t, StateNotStarted, op.State)
		assert.Equal(t, 0, op.RetryCount, "nothing was dispatched, so nothing exists in Azure")

		dt.DeletePod(egress, "10.1.0.1", []string{"10.0.0.1"}, "ns", "pod1", "pod-uid-1")

		_, tracked := dt.pendingServiceOps[egress]
		assert.False(t, tracked, "with no Azure resources there is nothing to tear down")
		assert.NotContains(t, dt.pendingServiceDeletions, egress)
	})
}
