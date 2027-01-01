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
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v12"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	servicehelper "k8s.io/cloud-provider/service/helpers"
	"k8s.io/component-base/metrics/testutil"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/loadbalancerclient/mock_loadbalancerclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/mock_azclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/natgatewayclient/mock_natgatewayclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/publicipaddressclient/mock_publicipaddressclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/publicipprefixclient/mock_publicipprefixclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/servicegatewayclient/mock_servicegatewayclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/consts"
	utilsets "sigs.k8s.io/cloud-provider-azure/pkg/util/sets"
)

// newTestServiceUpdater builds a ServiceUpdater wired to dt for unit tests that exercise
// dispatcher logic without Azure clients (no goroutines are spawned for the cases tested).
func newTestServiceUpdater(dt *DiffTracker) *ServiceUpdater {
	return &ServiceUpdater{
		diffTracker: dt,
		onComplete:  func(string, bool, error) {},
		trigger:     dt.serviceUpdaterTrigger,
		ctx:         context.Background(),
		semaphore:   make(chan struct{}, 10),
		activeOps:   make(map[string]bool),
	}
}

// TestGuardServiceUpdater_BackoffAndTerminalCeiling verifies that a transient (non-terminal) create
// failure must schedule a backoff (NextRetryAt in the future, advancing per attempt); the dispatcher
// must skip the op while it is in backoff (no immediate re-dispatch hot-loop); and after
// maxServiceRetries the op is parked (RetriesExhausted) and no longer dispatched.
func TestGuardServiceUpdater_BackoffAndTerminalCeiling(t *testing.T) {
	dt := newTestDiffTracker()
	serviceName := inboundServiceName("svc-backoff")
	transientErr := errors.New("transient ARM 429")

	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName,
		Config:      NewInboundServiceConfig(serviceName, makeInboundConfig(80)),
		State:       StateCreationInProgress,
	}

	// failOnce puts the op back in-flight (as the dispatcher would) and signals a transient
	// failure, returning the scheduled backoff delay.
	failOnce := func() time.Duration {
		op := dt.pendingServiceOps[serviceName]
		op.State = StateCreationInProgress
		snap := op.Config
		op.InFlightConfig = &snap
		before := time.Now()
		dt.OnServiceCreationComplete(serviceName, false, transientErr)
		return dt.pendingServiceOps[serviceName].NextRetryAt.Sub(before)
	}

	// First transient failure: RetryCount advances, NextRetryAt is set in the future.
	d1 := failOnce()
	assert.Equal(t, 1, dt.pendingServiceOps[serviceName].RetryCount)
	assert.Greater(t, d1, time.Duration(0), "a transient failure must schedule a future retry")
	assert.Equal(t, StateNotStarted, dt.pendingServiceOps[serviceName].State)

	// The dispatcher must SKIP the op while it is in backoff (now < NextRetryAt): not dispatched
	// and activeOps released - i.e. no immediate re-dispatch hot-loop.
	su := newTestServiceUpdater(dt)
	su.processBatch()
	assert.Equal(t, StateNotStarted, dt.pendingServiceOps[serviceName].State, "op in backoff must not be dispatched")
	su.mu.Lock()
	_, active := su.activeOps[serviceName]
	su.mu.Unlock()
	assert.False(t, active, "activeOps must be released for a backoff-skipped op")

	// Second failure: the backoff grows per attempt.
	d2 := failOnce()
	assert.Equal(t, 2, dt.pendingServiceOps[serviceName].RetryCount)
	assert.Greater(t, d2, d1, "backoff must grow per attempt")

	// Terminal ceiling: at maxServiceRetries the op is parked and no longer dispatched.
	op := dt.pendingServiceOps[serviceName]
	op.RetryCount = maxServiceRetries
	op.NextRetryAt = time.Time{} // exercise the ceiling, not the backoff window
	su.processBatch()
	assert.True(t, dt.pendingServiceOps[serviceName].RetriesExhausted, "op must park after exhausting the retry budget")
	assert.Equal(t, StateNotStarted, dt.pendingServiceOps[serviceName].State, "parked op must not be dispatched")
}

// TestCreateInboundService_TransientServiceLookupErrorDoesNotCreatePIP verifies that a transient
// (non-NotFound) error when looking up the Service in Step 0 aborts the create and reports a
// retryable failure, rather than proceeding to create the PIP/LB/SGW with no K8s cleanup-finalizer
// anchor. A genuine NotFound is handled separately (the service is gone).
func TestCreateInboundService_TransientServiceLookupErrorDoesNotCreatePIP(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	// The Service List fails transiently, so getServiceBySGWName returns a generic wrapped error
	// (not a typed NotFound).
	kube := fake.NewSimpleClientset()
	kube.PrependReactor("list", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("transient apiserver error")
	})

	// The PIP must never be created on this path; Times(0) fails the test if it is.
	pip := mock_publicipaddressclient.NewMockInterface(ctrl)
	pip.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	factory := mock_azclient.NewMockClientFactory(ctrl)
	factory.EXPECT().GetPublicIPAddressClient().Return(pip).AnyTimes()

	dt := newTestDiffTracker()
	dt.config = testConfig()
	dt.kubeClient = kube
	dt.networkClientFactory = factory

	var gotSuccess *bool
	var gotErr error
	su := newTestServiceUpdater(dt)
	su.onComplete = func(_ string, ok bool, err error) {
		v := ok
		gotSuccess = &v
		gotErr = err
	}

	su.createInboundService(inboundServiceName("uid-x"), makeInboundConfig(80), "corr-x")

	if assert.NotNil(t, gotSuccess, "onComplete must be called") {
		assert.False(t, *gotSuccess, "a transient service-lookup error must fail the op for retry")
	}
	assert.Error(t, gotErr, "the transient error must be propagated")
}

// TestCreateInboundService_ServiceGoneNotFoundAbortsWithoutCreatingResources verifies that when the
// K8s Service is gone (getServiceBySGWName returns a typed NotFound), createInboundService must abort -
// it must NOT fall through to create the PIP/LB/SGW (which would be orphaned with no Service object
// to ever clean them up). It drops tracking and does NOT call onComplete (which would loop on
// NotFound or falsely report Created); a still-live Service is re-added on the next resync.
func TestCreateInboundService_ServiceGoneNotFoundAbortsWithoutCreatingResources(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	// Empty kube (no Services): the List succeeds but no UID matches, so getServiceBySGWName returns a
	// typed NotFound.
	kube := fake.NewSimpleClientset()

	// The PIP must never be created on the abort path.
	pip := mock_publicipaddressclient.NewMockInterface(ctrl)
	pip.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	factory := mock_azclient.NewMockClientFactory(ctrl)
	factory.EXPECT().GetPublicIPAddressClient().Return(pip).AnyTimes()

	dt := newTestDiffTracker()
	dt.config = testConfig()
	dt.kubeClient = kube
	dt.networkClientFactory = factory
	serviceName := inboundServiceName("uid-gone")
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName,
		Config:      NewInboundServiceConfig(serviceName, makeInboundConfig(80)),
		State:       StateCreationInProgress,
	}

	completeCalled := false
	su := newTestServiceUpdater(dt)
	su.onComplete = func(string, bool, error) { completeCalled = true }

	su.createInboundService(serviceName, makeInboundConfig(80), "corr-gone")

	dt.mu.Lock()
	_, tracked := dt.pendingServiceOps[serviceName]
	dt.mu.Unlock()
	assert.False(t, tracked, "a NotFound (service gone) create must drop tracking, not orphan resources")
	assert.False(t, completeCalled, "the abort path must not call onComplete")
}

// TestServiceUpdaterWorker_RecoversFromPanic verifies that a panic inside a worker operation is
// recovered (so the CCM process survives) and reported as a failed op via onComplete, rather than
// crashing the whole process.
func TestServiceUpdaterWorker_RecoversFromPanic(t *testing.T) {
	// A panicking fake client: the Service List panics, so createInboundService Step 0 panics.
	kube := fake.NewSimpleClientset()
	kube.PrependReactor("list", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
		panic("simulated apiserver client panic")
	})

	dt := newTestDiffTracker()
	dt.config = testConfig()
	dt.kubeClient = kube

	var gotSuccess *bool
	var gotErr error
	su := newTestServiceUpdater(dt)
	su.onComplete = func(_ string, ok bool, err error) {
		v := ok
		gotSuccess = &v
		gotErr = err
	}

	su.wg.Add(1)
	assert.NotPanics(t, func() {
		su.runWorker(inboundServiceName("uid-panic"), func() {
			su.createInboundService(inboundServiceName("uid-panic"), makeInboundConfig(80), "corr-panic")
		})
	}, "a panic in a worker operation must be recovered, not propagated")
	su.wg.Wait()

	if assert.NotNil(t, gotSuccess, "onComplete must be called after a recovered panic") {
		assert.False(t, *gotSuccess, "a panicking op must be reported as a failed operation")
	}
	if assert.Error(t, gotErr) {
		assert.Contains(t, gotErr.Error(), "panic", "the failure must carry the panic info")
	}
}

// TestServiceUpdaterProcessBatchFlow asserts how processBatch categorises each pending operation:
// which states it promotes and dispatches, and which it leaves untouched.
//
// The state transitions asserted below are made synchronously by processBatch while it holds the
// lock, before any worker goroutine is spawned, and the completion callback used here records
// results without mutating engine state. The Azure clients are permissive because the workers'
// outcome is not what is under test.
func TestServiceUpdaterProcessBatchFlow(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	m := newOutboundMocks(ctrl)
	mockLB := mock_loadbalancerclient.NewMockInterface(ctrl)
	mockLB.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, notFoundError()).AnyTimes()
	m.factory.EXPECT().GetLoadBalancerClient().Return(mockLB).AnyTimes()
	m.expectNoDisassociation()
	m.pip.EXPECT().Get(gomock.Any(), "rg", gomock.Any(), nil).Return(nil, notFoundError()).AnyTimes()
	m.pip.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&armnetwork.PublicIPAddress{Name: ptr.To("pip")}, nil).AnyTimes()
	m.pip.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	mockLB.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(successfulLBWrite).AnyTimes()
	mockLB.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	m.sgw.EXPECT().UpdateServices(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	m.nat.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	// The Services must exist: a dispatched operation looks its Service up by UID, and an operation
	// whose Service is gone is dropped from tracking rather than dispatched.
	serviceUIDs := []string{"not-started", "creation-in-progress", "created", "deletion-pending", "deletion-in-progress", "parked"}
	objects := make([]runtime.Object, 0, len(serviceUIDs))
	for _, uid := range serviceUIDs {
		objects = append(objects, &v1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name: uid, Namespace: "default", UID: types.UID(uid),
				Finalizers: []string{ServiceGatewayServiceCleanupFinalizer},
			},
			Spec: v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
		})
	}

	dt := newTestDiffTracker()
	dt.config = testConfig()
	dt.networkClientFactory = m.factory
	dt.kubeClient = fake.NewSimpleClientset(objects...)

	newOp := func(serviceName string, state ResourceState) *ServiceOperationState {
		return &ServiceOperationState{ServiceName: serviceName, Config: NewInboundServiceConfig(serviceName, nil), State: state}
	}
	dt.pendingServiceOps = map[string]*ServiceOperationState{
		"not-started-lb":          newOp("not-started-lb", StateNotStarted),
		"creation-in-progress-lb": newOp("creation-in-progress-lb", StateCreationInProgress),
		"created-lb":              newOp("created-lb", StateCreated),
		"deletion-pending-lb":     newOp("deletion-pending-lb", StateDeletionPending),
		"deletion-in-progress-lb": newOp("deletion-in-progress-lb", StateDeletionInProgress),
		"parked-lb":               newOp("parked-lb", StateNotStarted),
	}
	dt.pendingServiceOps["parked-lb"].CreationFailedTerminal = true

	updater := outboundUpdater(dt, &outboundCompletion{})
	updater.processBatch()
	updater.wg.Wait()

	dt.mu.Lock()
	defer dt.mu.Unlock()

	// Promoted and dispatched.
	assert.Equal(t, StateCreationInProgress, dt.pendingServiceOps["not-started-lb"].State,
		"an unstarted operation must be promoted to CreationInProgress and dispatched")
	assert.NotNil(t, dt.pendingServiceOps["not-started-lb"].InFlightConfig,
		"the dispatched config must be snapshotted as in-flight")

	// Left untouched.
	assert.Equal(t, StateCreationInProgress, dt.pendingServiceOps["creation-in-progress-lb"].State,
		"a creation already in flight must not be dispatched again")
	assert.Nil(t, dt.pendingServiceOps["creation-in-progress-lb"].InFlightConfig,
		"a skipped operation must not have a config snapshotted for it")
	assert.Equal(t, StateCreated, dt.pendingServiceOps["created-lb"].State,
		"a completed service must not be re-dispatched")
	assert.Equal(t, StateDeletionPending, dt.pendingServiceOps["deletion-pending-lb"].State,
		"a deletion still waiting for its locations to drain must not be dispatched")
	assert.Equal(t, StateNotStarted, dt.pendingServiceOps["parked-lb"].State,
		"an operation parked after a terminal failure must not be re-dispatched")
	assert.Nil(t, dt.pendingServiceOps["parked-lb"].InFlightConfig,
		"a parked operation must not have a config snapshotted for it")
}

// TestServiceUpdaterRequeueKeepsInitTriggerCounterBalanced verifies that the follow-up
// trigger emitted by requeueIfMoreWork is accounted for in the initialization in-flight
// counter. During initialization, every processBatch decrements pendingUpdaterTriggers,
// so a requeue that did not increment it would drive the counter negative and prevent
// WaitForInitialSync from ever completing.
func TestServiceUpdaterRequeueKeepsInitTriggerCounterBalanced(t *testing.T) {
	dt := newTestDiffTracker()
	atomic.StoreInt32(&dt.isInitializing, 1)
	dt.initCompletionChecker = make(chan struct{}) // production sets this in startInitialization
	su := newTestServiceUpdater(dt)

	atomic.StoreInt32(&dt.pendingUpdaterTriggers, 0)
	su.requeueIfMoreWork("svc-lb")
	assert.Equal(t, int32(1), atomic.LoadInt32(&dt.pendingUpdaterTriggers),
		"requeue during initialization should increment the in-flight trigger counter")

	<-dt.serviceUpdaterTrigger // worker consumes the follow-up trigger
	su.processBatch()
	assert.Equal(t, int32(0), atomic.LoadInt32(&dt.pendingUpdaterTriggers),
		"requeue + processBatch should net zero (no counter poisoning)")
}

// TestServiceUpdaterProcessBatchSkipsParkedService verifies that a service parked after a
// non-retryable creation error (CreationFailedTerminal) is not re-dispatched, preventing
// an infinite retry loop on deterministic (invalid-spec) failures.
func TestServiceUpdaterProcessBatchSkipsParkedService(t *testing.T) {
	dt := newTestDiffTracker()
	dt.pendingServiceOps["svc-lb"] = &ServiceOperationState{
		ServiceName:            "svc-lb",
		Config:                 NewInboundServiceConfig("svc-lb", nil),
		State:                  StateNotStarted,
		CreationFailedTerminal: true,
	}
	su := newTestServiceUpdater(dt)

	su.processBatch()

	assert.Equal(t, StateNotStarted, dt.pendingServiceOps["svc-lb"].State,
		"parked service must not be transitioned/dispatched")
	assert.Len(t, dt.serviceUpdaterTrigger, 0, "parked service must not enqueue further work")
}

// TestCreateInboundService_StatusUpdateFailureRetriesInsteadOfFalseSuccess drives createInboundService
// with all Azure steps succeeding but the Service-status update (Step 5) returning a transient non-409
// error. Because the load balancer would otherwise appear permanently pending, the op must report
// failure so the existing retry path re-runs (the Azure resources are idempotent), rather than
// reporting success and moving to StateCreated with an empty Ingress.
func TestCreateInboundService_StatusUpdateFailureRetriesInsteadOfFalseSuccess(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: "svc-status", Namespace: "default", UID: "uid-status",
			Finalizers: []string{ServiceGatewayServiceCleanupFinalizer, servicehelper.LoadBalancerCleanupFinalizer},
		},
		Spec: v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
	}
	kube := fake.NewSimpleClientset(svc)
	kube.PrependReactor("update", "services/status", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("transient apiserver error")
	})

	f := mock_azclient.NewMockClientFactory(ctrl)
	mockPIP := mock_publicipaddressclient.NewMockInterface(ctrl)
	mockLB := mock_loadbalancerclient.NewMockInterface(ctrl)
	mockLB.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, notFoundError()).AnyTimes()
	mockSGW := mock_servicegatewayclient.NewMockInterface(ctrl)
	f.EXPECT().GetPublicIPAddressClient().Return(mockPIP).AnyTimes()
	f.EXPECT().GetLoadBalancerClient().Return(mockLB).AnyTimes()
	f.EXPECT().GetServiceGatewayClient().Return(mockSGW).AnyTimes()

	mockPIP.EXPECT().Get(gomock.Any(), "rg", "uid-status-lb-pip", nil).Return(nil, notFoundError()).Times(1)
	mockPIP.EXPECT().CreateOrUpdate(gomock.Any(), "rg", "uid-status-lb-pip", gomock.Any()).DoAndReturn(allocateTestPublicIP("10.1.2.3"))
	mockLB.EXPECT().CreateOrUpdate(gomock.Any(), "rg", "uid-status-lb", gomock.Any()).DoAndReturn(successfulLBWrite)
	mockSGW.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil)

	dt := newTestDiffTracker()
	dt.config = testConfig()
	dt.kubeClient = kube
	dt.networkClientFactory = f
	serviceName := inboundServiceName("uid-status")
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName,
		Config:      NewInboundServiceConfig(serviceName, makeInboundConfig(80)),
		State:       StateCreationInProgress,
		InFlightConfig: func() *ServiceConfig {
			c := NewInboundServiceConfig(serviceName, makeInboundConfig(80))
			return &c
		}(),
	}

	var gotSuccess *bool
	var gotErr error
	su := newTestServiceUpdater(dt)
	su.onComplete = func(serviceName string, ok bool, err error) {
		b := ok
		gotSuccess = &b
		gotErr = err
		// Route through the engine completion to drive the StateCreated transition.
		dt.OnServiceCreationComplete(serviceName, ok, err)
	}

	su.createInboundService(serviceName, makeInboundConfig(80), "corr-status")

	if assert.NotNil(t, gotSuccess, "onComplete must be called") {
		assert.False(t, *gotSuccess, "a status write failure must fail the op, not report success")
	}
	if assert.Error(t, gotErr, "the status write failure must be propagated") {
		assert.Contains(t, gotErr.Error(), "failed to update service status with external IP")
	}

	op := dt.pendingServiceOps[serviceName]
	if assert.NotNil(t, op, "op must remain tracked") {
		assert.Equal(t, StateNotStarted, op.State, "a status write failure must reset the op for retry, not promote it to StateCreated")
		assert.Equal(t, 1, op.RetryCount, "a status write failure must schedule a retry")
	}

	// The status update failed, so Ingress stays empty until the scheduled retry.
	got, err := kube.CoreV1().Services("default").Get(context.Background(), "svc-status", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Empty(t, got.Status.LoadBalancer.Ingress)
}

// TestCreateInboundService_PopulatesIngressOnSuccess confirms the success path writes the allocated
// public IP into Service.Status.LoadBalancer.Ingress and promotes the op to StateCreated, so a later
// retry caused by a transient status failure eventually surfaces the external IP.
func TestCreateInboundService_PopulatesIngressOnSuccess(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: "svc-status-ok", Namespace: "default", UID: "uid-status-ok",
			Finalizers: []string{ServiceGatewayServiceCleanupFinalizer, servicehelper.LoadBalancerCleanupFinalizer},
		},
		Spec: v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
	}
	kube := fake.NewSimpleClientset(svc)

	f := mock_azclient.NewMockClientFactory(ctrl)
	mockPIP := mock_publicipaddressclient.NewMockInterface(ctrl)
	mockLB := mock_loadbalancerclient.NewMockInterface(ctrl)
	mockLB.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, notFoundError()).AnyTimes()
	mockSGW := mock_servicegatewayclient.NewMockInterface(ctrl)
	f.EXPECT().GetPublicIPAddressClient().Return(mockPIP).AnyTimes()
	f.EXPECT().GetLoadBalancerClient().Return(mockLB).AnyTimes()
	f.EXPECT().GetServiceGatewayClient().Return(mockSGW).AnyTimes()

	mockPIP.EXPECT().Get(gomock.Any(), "rg", "uid-status-ok-lb-pip", nil).Return(nil, notFoundError()).Times(1)
	mockPIP.EXPECT().CreateOrUpdate(gomock.Any(), "rg", "uid-status-ok-lb-pip", gomock.Any()).DoAndReturn(allocateTestPublicIP("10.1.2.3"))
	mockLB.EXPECT().CreateOrUpdate(gomock.Any(), "rg", "uid-status-ok-lb", gomock.Any()).DoAndReturn(successfulLBWrite)
	mockSGW.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil)

	dt := newTestDiffTracker()
	dt.config = testConfig()
	dt.kubeClient = kube
	dt.networkClientFactory = f
	serviceName := inboundServiceName("uid-status-ok")
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName,
		Config:      NewInboundServiceConfig(serviceName, makeInboundConfig(80)),
		State:       StateCreationInProgress,
		InFlightConfig: func() *ServiceConfig {
			c := NewInboundServiceConfig(serviceName, makeInboundConfig(80))
			return &c
		}(),
	}

	var gotSuccess *bool
	su := newTestServiceUpdater(dt)
	su.onComplete = func(serviceName string, ok bool, err error) {
		b := ok
		gotSuccess = &b
		dt.OnServiceCreationComplete(serviceName, ok, err)
	}

	su.createInboundService(serviceName, makeInboundConfig(80), "corr-status-ok")

	if assert.NotNil(t, gotSuccess, "onComplete must be called") {
		assert.True(t, *gotSuccess, "a create with a successful status update must report success")
	}
	op := dt.pendingServiceOps[serviceName]
	if assert.NotNil(t, op, "op must remain tracked") {
		assert.Equal(t, StateCreated, op.State, "a successful create must promote the op to StateCreated")
	}

	got, err := kube.CoreV1().Services("default").Get(context.Background(), "svc-status-ok", metav1.GetOptions{})
	assert.NoError(t, err)
	if assert.Len(t, got.Status.LoadBalancer.Ingress, 1, "the allocated IP must be written to the Service status") {
		assert.Equal(t, "10.1.2.3", got.Status.LoadBalancer.Ingress[0].IP)
	}
}

func TestCreateInboundService_UnownedPublicIPRetriesAfterRemoval(t *testing.T) {
	ctrl := gomock.NewController(t)
	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "pip-ownership", Namespace: "default", UID: "uid-pip-ownership"},
		Spec:       v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
	}
	kube := fake.NewSimpleClientset(svc)
	serviceName := inboundServiceName(string(svc.UID))
	pipName := PublicIPName(serviceName)
	factory := mock_azclient.NewMockClientFactory(ctrl)
	pipClient := mock_publicipaddressclient.NewMockInterface(ctrl)
	factory.EXPECT().GetPublicIPAddressClient().Return(pipClient).AnyTimes()
	lbClient := mock_loadbalancerclient.NewMockInterface(ctrl)
	factory.EXPECT().GetLoadBalancerClient().Return(lbClient).AnyTimes()
	lbClient.EXPECT().Get(gomock.Any(), "rg", serviceName, nil).Return(nil, notFoundError()).Times(2)
	existing := &armnetwork.PublicIPAddress{
		Name: ptr.To(pipName), Etag: ptr.To(`W/"external"`),
		Tags: map[string]*string{"team": ptr.To("customer")},
	}
	pipClient.EXPECT().Get(gomock.Any(), "rg", pipName, nil).Return(existing, nil).Times(1)

	dt := newTestDiffTracker()
	dt.config = testConfig()
	dt.kubeClient = kube
	dt.networkClientFactory = factory
	config := makeInboundConfig(80)
	serviceConfig := NewInboundServiceConfig(serviceName, config)
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName, Config: serviceConfig, State: StateCreationInProgress, InFlightConfig: &serviceConfig,
	}
	updater := newTestServiceUpdater(dt)
	completions := 0
	var succeeded bool
	var completionErr error
	updater.onComplete = func(id string, success bool, err error) {
		completions++
		succeeded, completionErr = success, err
		dt.OnServiceCreationComplete(id, success, err)
	}

	updater.createInboundService(serviceName, config, "corr")

	assert.Equal(t, 1, completions)
	assert.False(t, succeeded)
	assert.ErrorContains(t, completionErr, "not marked as CCM-managed")
	assert.False(t, isEgressRejected(completionErr))
	assert.False(t, isTerminalError(completionErr))
	assert.False(t, ownsPublicIP(existing))
	assert.False(t, dt.NRPResources.LoadBalancers.Has(serviceName))
	op := dt.pendingServiceOps[serviceName]
	assert.Equal(t, StateNotStarted, op.State)
	assert.Equal(t, 1, op.RetryCount)
	assert.False(t, op.CreationRejected)
	assert.False(t, op.NextRetryAt.IsZero())
	current, err := kube.CoreV1().Services(svc.Namespace).Get(context.Background(), svc.Name, metav1.GetOptions{})
	if !assert.NoError(t, err) {
		return
	}
	assert.Empty(t, current.Status.LoadBalancer.Ingress)
	assert.Contains(t, current.Finalizers, ServiceGatewayServiceCleanupFinalizer)

	pipClient.EXPECT().Get(gomock.Any(), "rg", pipName, nil).Return(nil, notFoundError()).Times(1)
	pipClient.EXPECT().CreateOrUpdate(gomock.Any(), "rg", pipName, gomock.Any()).
		DoAndReturn(func(_ context.Context, _, _ string, pip armnetwork.PublicIPAddress) (*armnetwork.PublicIPAddress, error) {
			assert.True(t, ownsPublicIP(&pip))
			pip.Properties.IPAddress = ptr.To("192.0.2.10")
			pip.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
			return &pip, nil
		}).Times(1)
	sgwClient := mock_servicegatewayclient.NewMockInterface(ctrl)
	factory.EXPECT().GetServiceGatewayClient().Return(sgwClient).AnyTimes()
	lbClient.EXPECT().CreateOrUpdate(gomock.Any(), "rg", serviceName, gomock.Any()).DoAndReturn(successfulLBWrite).Times(1)
	sgwClient.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil).Times(1)
	op.State = StateCreationInProgress
	op.InFlightConfig = &serviceConfig
	op.NextRetryAt = time.Time{}

	updater.createInboundService(serviceName, config, "corr")

	assert.Equal(t, 2, completions)
	assert.True(t, succeeded)
	assert.NoError(t, completionErr)
	assert.Equal(t, StateCreated, op.State)
	assert.Equal(t, 0, op.RetryCount)
	current, err = kube.CoreV1().Services(svc.Namespace).Get(context.Background(), svc.Name, metav1.GetOptions{})
	if assert.NoError(t, err) && assert.Len(t, current.Status.LoadBalancer.Ingress, 1) {
		assert.Equal(t, "192.0.2.10", current.Status.LoadBalancer.Ingress[0].IP)
	}
}

// TestCreateInboundServiceClearsBuffersWhenServiceGone verifies that aborting createInboundService
// because the Service no longer exists also drops the endpoints and pods buffered for its in-flight
// creation, so they do not leak until the next restart.
func TestCreateInboundServiceClearsBuffersWhenServiceGone(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	serviceName := inboundServiceName("11111111-1111-1111-1111-111111111111")
	dt := newTestDiffTracker()
	dt.kubeClient = fake.NewSimpleClientset() // empty: getServiceBySGWName returns a typed NotFound
	dt.networkClientFactory = mock_azclient.NewMockClientFactory(ctrl)

	dt.pendingServiceOps[serviceName] = &ServiceOperationState{ServiceName: serviceName, State: StateCreationInProgress}
	dt.pendingEndpoints[serviceName] = []PendingEndpointUpdate{{PodIPToNodeIP: map[string]string{"10.244.0.1": "10.0.0.1"}}}
	dt.pendingPods[serviceName] = []PendingPodUpdate{{PodKey: "ns/p", Location: "10.0.0.1", Address: "10.244.0.1"}}

	su := NewServiceUpdater(context.Background(), dt, func(string, bool, error) {}, dt.GetServiceUpdaterTrigger())
	su.createInboundService(serviceName, &InboundConfig{}, "corr")

	dt.mu.Lock()
	defer dt.mu.Unlock()
	if _, ok := dt.pendingServiceOps[serviceName]; ok {
		t.Fatalf("aborted create must drop the service operation")
	}
	if _, ok := dt.pendingEndpoints[serviceName]; ok {
		t.Fatalf("aborted create must drop buffered endpoints")
	}
	if _, ok := dt.pendingPods[serviceName]; ok {
		t.Fatalf("aborted create must drop buffered pods")
	}
}

// ---------------------------------------------------------------------------------------------
// Outbound (egress) lifecycle.
//
// deleteOutboundService is the most destructive operation in the feature: it disassociates the NAT
// Gateway from the ServiceGateway, unregisters it from NRP, deletes the NAT Gateway and its Public
// IP, and only then releases the last-pod finalizers holding egress pods - and therefore node
// drains and namespace deletions - open. Every failing step must report failure and retain NRP
// state so the operation is retried instead of leaking the Azure resource.
// ---------------------------------------------------------------------------------------------

// outboundMocks bundles the clients deleteOutboundService/createOutboundService drive.
type outboundMocks struct {
	factory *mock_azclient.MockClientFactory
	sgw     *mock_servicegatewayclient.MockInterface
	nat     *mock_natgatewayclient.MockInterface
	pip     *mock_publicipaddressclient.MockInterface
}

func newOutboundMocks(ctrl *gomock.Controller) *outboundMocks {
	m := &outboundMocks{
		factory: mock_azclient.NewMockClientFactory(ctrl),
		sgw:     mock_servicegatewayclient.NewMockInterface(ctrl),
		nat:     mock_natgatewayclient.NewMockInterface(ctrl),
		pip:     mock_publicipaddressclient.NewMockInterface(ctrl),
	}
	m.factory.EXPECT().GetServiceGatewayClient().Return(m.sgw).AnyTimes()
	m.factory.EXPECT().GetNatGatewayClient().Return(m.nat).AnyTimes()
	m.factory.EXPECT().GetPublicIPAddressClient().Return(m.pip).AnyTimes()
	return m
}

func (m *outboundMocks) expectOwnedPublicIPs(identity string, calls int) {
	for _, name := range OutboundPublicIPNames(identity) {
		m.pip.EXPECT().Get(gomock.Any(), "rg", name, nil).
			Return(&armnetwork.PublicIPAddress{Name: ptr.To(name), Etag: ptr.To(`W/"pip-version"`), Tags: managedResourceTags()}, nil).Times(calls)
	}
}

func (m *outboundMocks) expectNoManagedOutboundResources(identity string, calls int) {
	m.nat.EXPECT().Get(gomock.Any(), "rg", identity, nil).Return(nil, notFoundError()).Times(calls)
	for _, name := range OutboundPublicIPNames(identity) {
		m.pip.EXPECT().Get(gomock.Any(), "rg", name, nil).Return(nil, notFoundError()).Times(calls)
	}
}

func TestServiceUpdaterCreateInboundService_ChecksPublicIPPrefix(t *testing.T) {
	const uid = "44444444-4444-4444-4444-444444444444"
	serviceName := inboundServiceName(uid)
	var pipReadErr error
	prefix := func(sku armnetwork.PublicIPPrefixSKUName, version armnetwork.IPVersion, location string) *armnetwork.PublicIPPrefix {
		return &armnetwork.PublicIPPrefix{
			ID:         ptr.To(testPrefixID),
			Location:   ptr.To(location),
			SKU:        &armnetwork.PublicIPPrefixSKU{Name: ptr.To(sku)},
			Properties: &armnetwork.PublicIPPrefixPropertiesFormat{PublicIPAddressVersion: ptr.To(version), ProvisioningState: ptr.To(armnetwork.ProvisioningStateSucceeded)},
		}
	}
	run := func(t *testing.T, prefixID string, got *armnetwork.PublicIPPrefix, getErr error, expectRead bool, existing ...*armnetwork.PublicIPAddress) (created *armnetwork.PublicIPAddress, success bool, err error) {
		ctrl := gomock.NewController(t)
		svc := &v1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "default", UID: types.UID(uid)},
			Spec:       v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
		}
		f := mock_azclient.NewMockClientFactory(ctrl)
		mockPrefix := mock_publicipprefixclient.NewMockInterface(ctrl)
		mockPIP := mock_publicipaddressclient.NewMockInterface(ctrl)
		mockLB := mock_loadbalancerclient.NewMockInterface(ctrl)
		mockLB.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, notFoundError()).AnyTimes()
		mockSGW := mock_servicegatewayclient.NewMockInterface(ctrl)
		f.EXPECT().GetPublicIPPrefixClient().Return(mockPrefix).AnyTimes()
		f.EXPECT().GetPublicIPAddressClient().Return(mockPIP).AnyTimes()
		f.EXPECT().GetLoadBalancerClient().Return(mockLB).AnyTimes()
		f.EXPECT().GetServiceGatewayClient().Return(mockSGW).AnyTimes()
		if expectRead {
			mockPrefix.EXPECT().Get(gomock.Any(), "rg", "prefix", gomock.Any()).Return(got, getErr)
		}
		if len(existing) > 0 {
			mockPIP.EXPECT().Get(gomock.Any(), "rg", PublicIPName(serviceName), nil).Return(existing[0], nil)
		} else {
			readErr := notFoundError()
			if pipReadErr != nil {
				readErr = pipReadErr
			}
			mockPIP.EXPECT().Get(gomock.Any(), "rg", PublicIPName(serviceName), nil).Return(nil, readErr)
		}
		mockPIP.EXPECT().CreateOrUpdate(gomock.Any(), "rg", PublicIPName(serviceName), gomock.Any()).
			DoAndReturn(func(_ context.Context, _, _ string, pip armnetwork.PublicIPAddress) (*armnetwork.PublicIPAddress, error) {
				created = &pip
				pip.Properties.IPAddress = ptr.To("20.0.0.1")
				pip.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
				return &pip, nil
			}).MaxTimes(1)
		mockLB.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(successfulLBWrite).AnyTimes()
		mockSGW.EXPECT().UpdateServices(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

		dt := newTestDiffTracker()
		dt.config = testConfig()
		dt.kubeClient = fake.NewSimpleClientset(svc)
		dt.networkClientFactory = f
		dt.config.ClusterName = "cluster"
		config := makeInboundConfig(80)
		config.PIPPrefixID = prefixID
		su := newTestServiceUpdater(dt)
		su.onComplete = func(_ string, ok bool, e error) { success, err = ok, e }
		su.createInboundService(serviceName, config, "corr")
		return created, success, err
	}

	t.Run("a matching StandardV2 prefix is used", func(t *testing.T) {
		created, success, err := run(t, testPrefixID, prefix(armnetwork.PublicIPPrefixSKUNameStandardV2, armnetwork.IPVersionIPv4, "East US"), nil, true)
		assert.True(t, success, "%v", err)
		if assert.NotNil(t, created) {
			assert.Equal(t, testPrefixID, *created.Properties.PublicIPPrefix.ID)
			assert.True(t, ownsPublicIP(created))
			assert.Equal(t, "default/svc", derefString(created.Tags[consts.ServiceTagKey]))
			assert.Equal(t, "cluster", derefString(created.Tags[consts.ClusterNameKey]))
		}
	})

	for name, tc := range map[string]*armnetwork.PublicIPPrefix{
		"a Standard prefix":        prefix(armnetwork.PublicIPPrefixSKUNameStandard, armnetwork.IPVersionIPv4, "eastus"),
		"an IPv6 prefix":           prefix(armnetwork.PublicIPPrefixSKUNameStandardV2, armnetwork.IPVersionIPv6, "eastus"),
		"a prefix in other region": prefix(armnetwork.PublicIPPrefixSKUNameStandardV2, armnetwork.IPVersionIPv4, "westus"),
	} {
		t.Run(name+" is rejected terminally before creating the Public IP", func(t *testing.T) {
			created, success, err := run(t, testPrefixID, tc, nil, true)
			assert.False(t, success)
			assert.True(t, isTerminalError(err), "%v", err)
			assert.Nil(t, created)
		})
	}

	t.Run("a failed Public IP read is retried without creating one", func(t *testing.T) {
		pipReadErr = errors.New("throttled")
		defer func() { pipReadErr = nil }()
		created, success, err := run(t, testPrefixID, nil, nil, false)
		assert.False(t, success)
		assert.False(t, isTerminalError(err))
		assert.Nil(t, created)
	})

	t.Run("a failed prefix read is retried", func(t *testing.T) {
		created, success, err := run(t, testPrefixID, nil, notFoundError(), true)
		assert.False(t, success)
		assert.False(t, isTerminalError(err))
		assert.Nil(t, created)
	})

	t.Run("a retry cannot replace an allocated prefix", func(t *testing.T) {
		existing := userPIP(PublicIPName(serviceName), "20.0.0.9")
		existing.Tags = managedResourceTags()
		existing.Properties.PublicIPPrefix = &armnetwork.SubResource{ID: ptr.To(testPrefixID + "-other")}
		created, success, err := run(t, testPrefixID, nil, nil, false, existing)
		assert.False(t, success)
		assert.True(t, isTerminalError(err), "%v", err)
		assert.Nil(t, created)
	})

	t.Run("a retry rewrites a Public IP an earlier attempt left failed", func(t *testing.T) {
		failed := userPIP(PublicIPName(serviceName), "")
		failed.Tags, failed.Etag = managedResourceTags(), ptr.To("failed-version")
		failed.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateFailed)
		failed.Properties.PublicIPPrefix = &armnetwork.SubResource{ID: ptr.To(testPrefixID)}
		created, success, err := run(t, testPrefixID, nil, nil, false, failed)
		assert.True(t, success, "%v", err)
		if assert.NotNil(t, created, "a failed Public IP must be written again") {
			assert.Equal(t, testPrefixID, *created.Properties.PublicIPPrefix.ID)
		}
	})

	t.Run("a prefix outside the network subscription is rejected", func(t *testing.T) {
		otherSub := "/subscriptions/other/resourceGroups/rg/providers/Microsoft.Network/publicIPPrefixes/prefix"
		created, success, err := run(t, otherSub, nil, nil, false)
		assert.False(t, success)
		assert.True(t, isTerminalError(err))
		assert.Nil(t, created)
	})

	t.Run("an unsettled prefix is retried before allocating an IP", func(t *testing.T) {
		p := prefix(armnetwork.PublicIPPrefixSKUNameStandardV2, armnetwork.IPVersionIPv4, "eastus")
		p.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateUpdating)
		created, success, err := run(t, testPrefixID, p, nil, true)
		assert.False(t, success)
		assert.Error(t, err)
		assert.False(t, isTerminalError(err))
		assert.Nil(t, created)
	})
}

func TestServiceUpdaterUpdateInboundService_ReconcilesPublicIP(t *testing.T) {
	const serviceName = "svc-lb"
	clearIPTags := func(c *InboundConfig, _ *armnetwork.PublicIPAddress) { c.IPTags = map[string]string{} }
	inheritedIPTags := func(c *InboundConfig, p *armnetwork.PublicIPAddress) {
		p.Properties.PublicIPPrefix = &armnetwork.SubResource{ID: ptr.To(testPrefixID)}
		c.IPTags = map[string]string{"FirstPartyUsage": "/Prod"}
	}
	for _, tc := range []struct {
		name     string
		edit     func(*InboundConfig, *armnetwork.PublicIPAddress)
		response func(*armnetwork.PublicIPAddress) *armnetwork.PublicIPAddress
		enabled  bool
		wantPut  bool
		wantLB   bool
		retained bool
		readErr  error
		writeErr error
		terminal bool
		retry    bool
	}{
		{name: "updates metadata", wantPut: true},
		{name: "updates metadata and ports", wantPut: true, wantLB: true, edit: func(c *InboundConfig, _ *armnetwork.PublicIPAddress) {
			c.FrontendPorts[0].Port = 443
		}},
		{name: "reconciles an uncertain previous LB write", retained: true, wantPut: true, wantLB: true},
		{name: "already reconciled", edit: func(_ *InboundConfig, p *armnetwork.PublicIPAddress) {
			p.Tags["Team"] = ptr.To("new")
			p.Properties.DNSSettings.DomainNameLabel = ptr.To("app")
		}},
		{name: "absent DNS preserves it", wantPut: true, edit: func(c *InboundConfig, _ *armnetwork.PublicIPAddress) { c.DNSLabel = nil }},
		{name: "empty DNS clears it", wantPut: true, edit: func(c *InboundConfig, _ *armnetwork.PublicIPAddress) { c.DNSLabel = ptr.To("") }},
		{name: "DNS clear not applied", wantPut: true, retry: true,
			edit: func(c *InboundConfig, _ *armnetwork.PublicIPAddress) { c.DNSLabel = ptr.To("") },
			response: func(p *armnetwork.PublicIPAddress) *armnetwork.PublicIPAddress {
				p.Properties.DNSSettings = &armnetwork.PublicIPAddressDNSSettings{DomainNameLabel: ptr.To("old")}
				return p
			}},
		{name: "stale ordinary tag with matching IP tags", wantPut: true, retry: true, edit: inheritedIPTags,
			response: func(p *armnetwork.PublicIPAddress) *armnetwork.PublicIPAddress {
				p.Tags["Team"] = ptr.To("old")
				return p
			}},
		{name: "unrelated edits and DNS casing", wantPut: true,
			response: func(p *armnetwork.PublicIPAddress) *armnetwork.PublicIPAddress {
				p.Tags["foreign"] = ptr.To("concurrent")
				p.Properties.DNSSettings.DomainNameLabel = ptr.To("APP")
				return p
			}},
		{name: "metadata response loses attachment", wantPut: true, retry: true,
			response: func(p *armnetwork.PublicIPAddress) *armnetwork.PublicIPAddress {
				p.Properties.IPConfiguration = nil
				return p
			}},
		{name: "metadata response changes address", wantPut: true, retry: true,
			response: func(p *armnetwork.PublicIPAddress) *armnetwork.PublicIPAddress {
				p.Properties.IPAddress = ptr.To("20.0.0.2")
				return p
			}},
		{name: "tag mutation disabled", terminal: true, edit: func(c *InboundConfig, _ *armnetwork.PublicIPAddress) {
			c.IPTags = map[string]string{"FirstPartyUsage": "/NonProd"}
		}},
		{name: "FirstPartyUsage update", enabled: true, wantPut: true, edit: func(c *InboundConfig, _ *armnetwork.PublicIPAddress) {
			c.IPTags = map[string]string{"FirstPartyUsage": "/NonProd"}
		}},
		{name: "FirstPartyUsage removal", enabled: true, wantPut: true, edit: clearIPTags},
		{name: "no response after clear", enabled: true, wantPut: true, retry: true, edit: clearIPTags,
			response: func(*armnetwork.PublicIPAddress) *armnetwork.PublicIPAddress { return nil }},
		{name: "missing properties after clear", enabled: true, wantPut: true, retry: true, edit: clearIPTags,
			response: func(p *armnetwork.PublicIPAddress) *armnetwork.PublicIPAddress {
				p.Properties = nil
				return p
			}},
		{name: "wrong IP after clear", enabled: true, wantPut: true, retry: true, edit: clearIPTags,
			response: func(p *armnetwork.PublicIPAddress) *armnetwork.PublicIPAddress {
				p.ID = ptr.To(*p.ID + "-other")
				return p
			}},
		{name: "changed address after clear", enabled: true, wantPut: true, retry: true, edit: clearIPTags,
			response: func(p *armnetwork.PublicIPAddress) *armnetwork.PublicIPAddress {
				p.Properties.IPAddress = ptr.To("20.0.0.2")
				return p
			}},
		{name: "malformed tags after clear", enabled: true, wantPut: true, retry: true, edit: clearIPTags,
			response: func(p *armnetwork.PublicIPAddress) *armnetwork.PublicIPAddress {
				p.Properties.IPTags = []*armnetwork.IPTag{nil}
				return p
			}},
		{name: "malformed tags on retry", enabled: true, retry: true, edit: func(c *InboundConfig, p *armnetwork.PublicIPAddress) {
			c.IPTags = map[string]string{}
			p.Properties.IPTags = []*armnetwork.IPTag{nil}
		}},
		{name: "unsettled clear", enabled: true, wantPut: true, retry: true, edit: clearIPTags,
			response: func(p *armnetwork.PublicIPAddress) *armnetwork.PublicIPAddress {
				p.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateUpdating)
				return p
			}},
		{name: "stale tags after clear", enabled: true, wantPut: true, retry: true, edit: clearIPTags,
			response: func(p *armnetwork.PublicIPAddress) *armnetwork.PublicIPAddress {
				p.Properties.IPTags = ipTagsFromMap(map[string]string{"FirstPartyUsage": "/Prod"})
				return p
			}},
		{name: "other tag type added", enabled: true, terminal: true, edit: func(c *InboundConfig, _ *armnetwork.PublicIPAddress) {
			c.IPTags = map[string]string{"RoutingPreference": "Internet"}
		}},
		{name: "other tag type removed", enabled: true, terminal: true, edit: func(c *InboundConfig, p *armnetwork.PublicIPAddress) {
			p.Properties.IPTags = ipTagsFromMap(map[string]string{"RoutingPreference": "Internet"})
			c.IPTags = map[string]string{}
		}},
		{name: "other tag type changed", enabled: true, terminal: true, edit: func(c *InboundConfig, p *armnetwork.PublicIPAddress) {
			p.Properties.IPTags = ipTagsFromMap(map[string]string{"RoutingPreference": "Internet"})
			c.IPTags = map[string]string{"RoutingPreference": "MicrosoftNetwork"}
		}},
		{name: "inherited IP tags cannot change even with mutation enabled", enabled: true, terminal: true, edit: func(c *InboundConfig, p *armnetwork.PublicIPAddress) {
			p.Properties.PublicIPPrefix = &armnetwork.SubResource{ID: ptr.To(testPrefixID)}
			c.IPTags = map[string]string{"FirstPartyUsage": "/NonProd"}
		}},
		{name: "matching inherited IP tags allow metadata updates", wantPut: true, edit: inheritedIPTags},
		{name: "metadata response loses prefix", wantPut: true, retry: true, edit: inheritedIPTags,
			response: func(p *armnetwork.PublicIPAddress) *armnetwork.PublicIPAddress {
				p.Properties.PublicIPPrefix = nil
				return p
			}},
		{name: "prefix change", terminal: true, edit: func(c *InboundConfig, _ *armnetwork.PublicIPAddress) { c.PIPPrefixID = testPrefixID }},
		{name: "same prefix in different case", wantPut: true, edit: func(c *InboundConfig, p *armnetwork.PublicIPAddress) {
			p.Properties.PublicIPPrefix = &armnetwork.SubResource{ID: ptr.To(testPrefixID)}
			c.PIPPrefixID = strings.ToUpper(testPrefixID)
		}},
		{name: "prefix omission keeps allocation", wantPut: true, edit: func(_ *InboundConfig, p *armnetwork.PublicIPAddress) {
			p.Properties.PublicIPPrefix = &armnetwork.SubResource{ID: ptr.To(testPrefixID)}
		}},
		{name: "no managed marker", retry: true, edit: func(_ *InboundConfig, p *armnetwork.PublicIPAddress) {
			delete(p.Tags, consts.ServiceGatewayManagedTagKey)
		}},
		{name: "conflicting cluster", retry: true, edit: func(_ *InboundConfig, p *armnetwork.PublicIPAddress) {
			p.Tags[consts.ClusterNameKey] = ptr.To("another")
		}},
		{name: "conflicting service", retry: true, edit: func(_ *InboundConfig, p *armnetwork.PublicIPAddress) {
			p.Tags[consts.LegacyServiceTagKey] = ptr.To("ns/different")
		}},
		{name: "another frontend", retry: true, edit: func(_ *InboundConfig, p *armnetwork.PublicIPAddress) {
			p.Properties.IPConfiguration.ID = ptr.To(inboundFrontendID("other-lb", testConfig()))
		}},
		{name: "unconfirmed attachment", retry: true, edit: func(_ *InboundConfig, p *armnetwork.PublicIPAddress) {
			p.Properties.IPConfiguration.ID = nil
		}},
		{name: "wrong resource", retry: true, edit: func(_ *InboundConfig, p *armnetwork.PublicIPAddress) {
			p.ID = ptr.To(*p.ID + "-other")
		}},
		{name: "incomplete identity", retry: true, edit: func(_ *InboundConfig, p *armnetwork.PublicIPAddress) {
			p.ID = nil
		}},
		{name: "unsettled resource", retry: true, edit: func(_ *InboundConfig, p *armnetwork.PublicIPAddress) {
			p.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateUpdating)
		}},
		{name: "missing ETag", retry: true, edit: func(_ *InboundConfig, p *armnetwork.PublicIPAddress) { p.Etag = nil }},
		{name: "read failed", retry: true, readErr: errors.New("temporary read failure")},
		{name: "write failed", retry: true, wantPut: true, writeErr: &azcore.ResponseError{StatusCode: http.StatusPreconditionFailed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := makeInboundConfig(80)
			c.PIPTags = map[string]string{"team": "new"}
			c.DNSLabel = ptr.To("app")
			p := userPIP(PublicIPName(serviceName), "20.0.0.1")
			attachTestPublicIP(p, serviceName, testConfig())
			p.Etag = ptr.To("version-1")
			p.Tags = managedResourceTags()
			p.Properties.DNSSettings = &armnetwork.PublicIPAddressDNSSettings{DomainNameLabel: ptr.To("old")}
			p.Properties.IPTags = ipTagsFromMap(map[string]string{"FirstPartyUsage": "/Prod"})
			p.Tags["Team"], p.Tags["foreign"] = ptr.To("old"), ptr.To("keep")
			p.Tags[consts.ServiceTagKey], p.Tags[consts.ClusterNameKey] = ptr.To("ns/svc"), ptr.To("cluster")
			if tc.edit != nil {
				tc.edit(c, p)
			}
			before := nsgCopy(p)
			ctrl := gomock.NewController(t)
			m := newOutboundMocks(ctrl)
			m.pip.EXPECT().Get(gomock.Any(), "rg", PublicIPName(serviceName), nil).Return(p, tc.readErr)
			if tc.wantPut {
				m.pip.EXPECT().CreateOrUpdate(gomock.Any(), "rg", PublicIPName(serviceName), gomock.Any()).DoAndReturn(
					func(_ context.Context, _, _ string, sent armnetwork.PublicIPAddress) (*armnetwork.PublicIPAddress, error) {
						assert.Equal(t, p.Etag, sent.Etag)
						assert.True(t, ownsPublicIP(&sent))
						assert.Equal(t, "new", derefString(sent.Tags["Team"]))
						assert.NotContains(t, sent.Tags, "team")
						assert.Equal(t, "keep", derefString(sent.Tags["foreign"]))
						assert.Equal(t, p.Properties.IPAddress, sent.Properties.IPAddress)
						assert.Equal(t, p.Properties.PublicIPPrefix, sent.Properties.PublicIPPrefix)
						if c.IPTags == nil {
							assert.Equal(t, p.Properties.IPTags, sent.Properties.IPTags)
						} else {
							assert.NotNil(t, sent.Properties.IPTags)
							assert.Equal(t, c.IPTags, ipTagMap(sent.Properties.IPTags))
						}
						switch {
						case c.DNSLabel == nil:
							assert.Equal(t, p.Properties.DNSSettings, sent.Properties.DNSSettings)
						case *c.DNSLabel == "":
							assert.Nil(t, sent.Properties.DNSSettings)
						default:
							if assert.NotNil(t, sent.Properties.DNSSettings) {
								assert.Equal(t, c.DNSLabel, sent.Properties.DNSSettings.DomainNameLabel)
							}
						}
						if tc.response != nil {
							return tc.response(nsgCopy(&sent)), nil
						}
						return &sent, tc.writeErr
					})
			}
			wantSuccess := !tc.terminal && !tc.retry
			if tc.wantLB {
				lb := mock_loadbalancerclient.NewMockInterface(ctrl)
				m.factory.EXPECT().GetLoadBalancerClient().Return(lb).Times(2)
				expectCurrentLB(t, lb, serviceName)
				lb.EXPECT().CreateOrUpdate(gomock.Any(), "rg", serviceName, gomock.Any()).DoAndReturn(successfulLBWrite)
			}
			dt := newTestDiffTracker()
			dt.config = testConfig()
			dt.config.ClusterName = "cluster"
			dt.config.EnableIPTagMutationForExistingPublicIP = tc.enabled
			dt.networkClientFactory = m.factory
			last := NewInboundServiceConfig(serviceName, makeInboundConfig(80))
			last.Namespace, last.Name = "ns", "svc"
			op := &ServiceOperationState{Config: last, LastAppliedConfig: &last}
			if c.IPTags != nil {
				op.publicIP = &publicIPBinding{id: *p.ID, address: *p.Properties.IPAddress,
					prefixID: observedPrefixID(p.Properties.PublicIPPrefix), ipTags: ipTagMap(p.Properties.IPTags)}
			}
			if tc.retained {
				op.RetainedBackendPorts = []PortMapping{{Port: 9090, Protocol: "TCP"}}
			}
			dt.pendingServiceOps[serviceName] = op
			got := &outboundCompletion{}
			outboundUpdater(dt, got).updateInboundService(serviceName, c, "corr")
			called, success, err := got.result()
			assert.True(t, called)
			assert.Equal(t, wantSuccess, success, "%v", err)
			assert.Equal(t, tc.terminal, isTerminalError(err), "%v", err)
			assert.Equal(t, wantSuccess, err == nil)
			if tc.wantPut && c.IPTags != nil {
				if tc.retry {
					assert.Nil(t, op.publicIP.ipTags, "a retry must not trust an unconfirmed write")
					assert.Equal(t, observedPrefixID(before.Properties.PublicIPPrefix), op.publicIP.prefixID)
				} else {
					assert.Equal(t, c.IPTags, op.publicIP.ipTags)
				}
			}
			assert.Equal(t, before, p, "a failed or successful request must not mutate the observed IP")
		})
	}
}

func TestCreateInboundServiceWaitsForConfirmedPublicIP(t *testing.T) {
	const name, address = "pending-lb", "203.0.113.7"
	for _, scenario := range []string{"wrong family", "wrong resource", "missing marker", "missing address", "stale DNS"} {
		t.Run(scenario, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			m := newOutboundMocks(ctrl)
			lbs := mock_loadbalancerclient.NewMockInterface(ctrl)
			m.factory.EXPECT().GetLoadBalancerClient().Return(lbs).AnyTimes()
			svc := nsgKubeService(name, "20.0.0.0/8")
			svc.Annotations[consts.ServiceAnnotationDNSLabelName] = "requested"
			kube := fake.NewSimpleClientset(svc)
			dt := newTestDiffTracker()
			dt.config, dt.networkClientFactory, dt.kubeClient = testConfig(), m.factory, kube
			assert.NoError(t, dt.ReconcileInboundService(svc))
			op := dt.pendingServiceOps[name]
			worker := NewServiceUpdater(context.Background(), dt, dt.OnServiceCreationComplete, dt.serviceUpdaterTrigger)
			defer worker.Stop()

			lbs.EXPECT().Get(gomock.Any(), "rg", name, nil).Return(nil, notFoundError()).AnyTimes()
			m.pip.EXPECT().Get(gomock.Any(), "rg", PublicIPName(name), nil).Return(nil, notFoundError())
			var allocated, unconfirmed *armnetwork.PublicIPAddress
			m.pip.EXPECT().CreateOrUpdate(gomock.Any(), "rg", PublicIPName(name), gomock.Any()).DoAndReturn(
				func(_ context.Context, _, _ string, sent armnetwork.PublicIPAddress) (*armnetwork.PublicIPAddress, error) {
					sent = nsgCopy(sent)
					sent.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
					sent.Properties.IPAddress = ptr.To(address)
					allocated = nsgCopy(&sent)
					switch scenario {
					case "wrong family":
						sent.Properties.IPAddress = ptr.To("2001:db8::7")
						sent.Properties.PublicIPAddressVersion = ptr.To(armnetwork.IPVersionIPv6)
					case "wrong resource":
						sent.ID = ptr.To(*sent.ID + "-other")
					case "missing marker":
						delete(sent.Tags, consts.ServiceGatewayManagedTagKey)
					case "missing address":
						sent.Properties.IPAddress = nil
					case "stale DNS":
						sent.Properties.DNSSettings = nil
					}
					unconfirmed = &sent
					return &sent, nil
				})
			worker.processBatch()
			worker.wg.Wait()
			assert.Equal(t, StateNotStarted, op.State)
			assert.False(t, op.NextRetryAt.IsZero())
			assert.Nil(t, op.LastAppliedConfig)
			assert.Nil(t, op.publicIP)
			assert.Zero(t, statusWrites(kube))
			assert.False(t, dt.NRPResources.LoadBalancers.Has(name))

			if scenario == "wrong family" || scenario == "missing address" {
				m.pip.EXPECT().Get(gomock.Any(), "rg", PublicIPName(name), nil).Return(unconfirmed, nil)
				op.NextRetryAt = time.Time{}
				worker.processBatch()
				worker.wg.Wait()
				assert.Equal(t, StateNotStarted, op.State)
				assert.Nil(t, op.publicIP)
				assert.Zero(t, statusWrites(kube))
			}
			m.pip.EXPECT().Get(gomock.Any(), "rg", PublicIPName(name), nil).Return(allocated, nil)
			lbs.EXPECT().CreateOrUpdate(gomock.Any(), "rg", name, gomock.Any()).DoAndReturn(successfulLBWrite)
			m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil)
			op.NextRetryAt = time.Time{}
			worker.processBatch()
			worker.wg.Wait()
			assert.Equal(t, StateCreated, op.State)
			after, err := kube.CoreV1().Services(svc.Namespace).Get(context.Background(), svc.Name, metav1.GetOptions{})
			assert.NoError(t, err)
			assert.Equal(t, address, ingressIP(after))
		})
	}
}

func TestServiceUpdaterRetriesPublicIPMetadataWithoutLBWrite(t *testing.T) {
	const name = "svc-lb"
	svc := nsgKubeService(name, "20.0.0.0/8")
	dt, _, _ := newNSGTestTracker(t, svc)
	op := dt.pendingServiceOps[name]
	pip, _, _, err := buildInboundServiceResources(name, op.Config.InboundConfig, dt.config)
	assert.NoError(t, err)
	pip.Etag = ptr.To("ip-version")
	pip.Properties.IPAddress = ptr.To("203.0.113.7")
	attachTestPublicIP(&pip, name, dt.config)
	op.publicIP = &publicIPBinding{id: *pip.ID, address: *pip.Properties.IPAddress, ipTags: map[string]string{"FirstPartyUsage": "/Prod"}}
	svc.Annotations[consts.ServiceAnnotationPIPNameDualStack[false]] = *pip.Name
	svc.Annotations[consts.ServiceAnnotationDNSLabelName] = "new-label"
	assert.NoError(t, dt.ReconcileInboundService(svc))

	ips := mock_publicipaddressclient.NewMockInterface(gomock.NewController(t))
	dt.networkClientFactory.(*mock_azclient.MockClientFactory).EXPECT().GetPublicIPAddressClient().Return(ips).AnyTimes()
	ips.EXPECT().Get(gomock.Any(), dt.config.ResourceGroup, *pip.Name, nil).DoAndReturn(
		func(context.Context, string, string, *string) (*armnetwork.PublicIPAddress, error) {
			return nsgCopy(&pip), nil
		}).Times(2)
	ips.EXPECT().CreateOrUpdate(gomock.Any(), dt.config.ResourceGroup, *pip.Name, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ string, sent armnetwork.PublicIPAddress) (*armnetwork.PublicIPAddress, error) {
			pip = sent
			return nil, context.DeadlineExceeded
		})
	worker := NewServiceUpdater(context.Background(), dt, dt.OnServiceCreationComplete, dt.serviceUpdaterTrigger)
	defer worker.Stop()
	worker.processBatch()
	worker.wg.Wait()
	assert.False(t, op.NextRetryAt.IsZero())
	assert.Nil(t, op.LastAppliedConfig.InboundConfig.DNSLabel)
	assert.Nil(t, op.publicIP.ipTags, "an unconfirmed metadata write cannot preserve old IP tag evidence")
	assert.Equal(t, "203.0.113.7", op.publicIP.address)

	pip.Properties.IPTags = ipTagsFromMap(map[string]string{"FirstPartyUsage": "/NonProd"})
	op.NextRetryAt = time.Time{}
	worker.processBatch()
	worker.wg.Wait()
	assert.Equal(t, StateCreated, op.State)
	assert.Equal(t, "new-label", derefString(op.LastAppliedConfig.InboundConfig.DNSLabel))
	assert.Equal(t, map[string]string{"FirstPartyUsage": "/NonProd"}, op.publicIP.ipTags)
}

func TestServiceUpdaterObservesIPTagsWhenAnnotationIsOmitted(t *testing.T) {
	const name = "svc-lb"
	for _, tc := range []struct {
		name                 string
		changePort, selected bool
	}{
		{name: "DNS update"},
		{name: "DNS update before LB failure", changePort: true},
		{name: "selected IP read before LB failure", changePort: true, selected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := nsgKubeService(name, "20.0.0.0/8")
			if tc.selected {
				svc.Annotations[consts.ServiceAnnotationPIPNameDualStack[false]] = PublicIPName(name)
			}
			dt, _, _ := newNSGTestTracker(t, svc)
			op := dt.pendingServiceOps[name]
			pip, lb, _, err := buildInboundServiceResources(name, op.Config.InboundConfig, dt.config)
			assert.NoError(t, err)
			pip.Etag = ptr.To("v1")
			pip.Properties.IPAddress = ptr.To("203.0.113.7")
			attachTestPublicIP(&pip, name, dt.config)
			op.publicIP = &publicIPBinding{id: *pip.ID, address: *pip.Properties.IPAddress, ipTags: map[string]string{}}
			ctrl := gomock.NewController(t)
			factory := dt.networkClientFactory.(*mock_azclient.MockClientFactory)
			ips := mock_publicipaddressclient.NewMockInterface(ctrl)
			factory.EXPECT().GetPublicIPAddressClient().Return(ips).AnyTimes()
			ips.EXPECT().Get(gomock.Any(), dt.config.ResourceGroup, *pip.Name, nil).Return(&pip, nil)
			observed := map[string]string{"FirstPartyUsage": "/Prod"}
			if tc.selected {
				pip.Properties.IPTags = ipTagsFromMap(observed)
			} else {
				svc.Annotations[consts.ServiceAnnotationDNSLabelName] = "new-label"
				ips.EXPECT().CreateOrUpdate(gomock.Any(), dt.config.ResourceGroup, *pip.Name, gomock.Any()).DoAndReturn(
					func(_ context.Context, _, _ string, sent armnetwork.PublicIPAddress) (*armnetwork.PublicIPAddress, error) {
						result := nsgCopy(&sent)
						result.Properties.IPTags = ipTagsFromMap(observed)
						return result, nil
					})
			}
			if tc.changePort {
				svc.Spec.Ports[0].Port = 81
				lb.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
				lbs := mock_loadbalancerclient.NewMockInterface(ctrl)
				factory.EXPECT().GetLoadBalancerClient().Return(lbs).AnyTimes()
				lbs.EXPECT().Get(gomock.Any(), dt.config.ResourceGroup, name, nil).Return(&lb, nil)
				lbs.EXPECT().CreateOrUpdate(gomock.Any(), dt.config.ResourceGroup, name, gomock.Any()).Return(nil, context.DeadlineExceeded)
			}
			assert.NoError(t, dt.ReconcileInboundService(svc))
			worker := NewServiceUpdater(context.Background(), dt, dt.OnServiceCreationComplete, dt.serviceUpdaterTrigger)
			defer worker.Stop()
			worker.processBatch()
			worker.wg.Wait()
			assert.Equal(t, tc.changePort, !op.NextRetryAt.IsZero())
			assert.Equal(t, observed, op.publicIP.ipTags)
			assert.Nil(t, op.Config.InboundConfig.IPTags)
		})
	}
}

func servingLB(t *testing.T, name, pipID string, cfg Config) *armnetwork.LoadBalancer {
	t.Helper()
	_, lb, _, err := buildInboundServiceResources(name, makeInboundConfig(80), cfg)
	if err != nil {
		t.Fatal(err)
	}
	lb.Etag = ptr.To("lb-version")
	lb.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
	lb.Properties.FrontendIPConfigurations[0].Properties.PublicIPAddress.ID = ptr.To(pipID)
	return &lb
}

func successfulLBWrite(_ context.Context, _, _ string, lb armnetwork.LoadBalancer) (*armnetwork.LoadBalancer, error) {
	result := nsgCopy(&lb)
	result.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
	return result, nil
}

func expectCurrentLB(t *testing.T, lb *mock_loadbalancerclient.MockInterface, name string) {
	t.Helper()
	current := servingLB(t, name, managedPublicIPID(PublicIPName(name), testConfig()), testConfig())
	lb.EXPECT().Get(gomock.Any(), "rg", name, nil).Return(current, nil)
}

func allocateTestPublicIP(address string) func(context.Context, string, string, armnetwork.PublicIPAddress) (*armnetwork.PublicIPAddress, error) {
	return func(_ context.Context, _, _ string, pip armnetwork.PublicIPAddress) (*armnetwork.PublicIPAddress, error) {
		pip.Properties.IPAddress = ptr.To(address)
		pip.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
		return &pip, nil
	}
}

func attachTestPublicIP(pip *armnetwork.PublicIPAddress, name string, cfg Config) {
	pip.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
	pip.Properties.IPConfiguration = &armnetwork.IPConfiguration{ID: ptr.To(inboundFrontendID(name, cfg))}
}

type publicIPWorld struct {
	pips           map[string]*armnetwork.PublicIPAddress
	currentLB      *armnetwork.LoadBalancer
	skipAttachment bool
	created        []string
	deleted        []string
	lbPuts         int
	lists          int
	events         []string
	ingress        string
	lbGetErr       error
	lbPutErr       error
	statusErr      error
	listErr        error
	// ops records ServiceGateway registrations ("attach"/"detach") and load balancer writes ("lb").
	ops []string
	// tracked reports whether the run left the load balancer tracked as live in NRP.
	tracked bool
}

func pipKey(resourceGroup, name string) string { return strings.ToLower(resourceGroup + "/" + name) }

func newPublicIPWorld(pips map[string]*armnetwork.PublicIPAddress) *publicIPWorld {
	w := &publicIPWorld{pips: map[string]*armnetwork.PublicIPAddress{}}
	for key, pip := range pips {
		w.pips[strings.ToLower(key)] = pip
	}
	return w
}

func userPIP(name, address string) *armnetwork.PublicIPAddress {
	return &armnetwork.PublicIPAddress{
		Name:     ptr.To(name),
		ID:       ptr.To(publicIPAddressID("sub", "rg", name)),
		Location: ptr.To("eastus"),
		SKU:      &armnetwork.PublicIPAddressSKU{Name: ptr.To(armnetwork.PublicIPAddressSKUNameStandardV2)},
		Properties: &armnetwork.PublicIPAddressPropertiesFormat{
			IPAddress:                ptr.To(address),
			PublicIPAllocationMethod: ptr.To(armnetwork.IPAllocationMethodStatic),
			PublicIPAddressVersion:   ptr.To(armnetwork.IPVersionIPv4),
			ProvisioningState:        ptr.To(armnetwork.ProvisioningStateSucceeded),
		},
	}
}

// run creates, or when update is set updates, the inbound Service with config against the world.
func (w *publicIPWorld) run(t *testing.T, rawUID string, update bool, config *InboundConfig) (bool, *v1.Service, error) {
	t.Helper()
	uid := inboundServiceName(rawUID)
	ctrl := gomock.NewController(t)
	f := mock_azclient.NewMockClientFactory(ctrl)
	pipClient := mock_publicipaddressclient.NewMockInterface(ctrl)
	lbClient := mock_loadbalancerclient.NewMockInterface(ctrl)
	sgwClient := mock_servicegatewayclient.NewMockInterface(ctrl)
	f.EXPECT().GetPublicIPAddressClient().Return(pipClient).AnyTimes()
	f.EXPECT().GetLoadBalancerClient().Return(lbClient).AnyTimes()
	f.EXPECT().GetServiceGatewayClient().Return(sgwClient).AnyTimes()
	pipClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, rg, name string, _ *string) (*armnetwork.PublicIPAddress, error) {
			if pip, ok := w.pips[pipKey(rg, name)]; ok {
				return nsgCopy(pip), nil
			}
			return nil, notFoundError()
		}).AnyTimes()
	pipClient.EXPECT().List(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, rg string) ([]*armnetwork.PublicIPAddress, error) {
			w.lists++
			if w.listErr != nil {
				return nil, w.listErr
			}
			var pips []*armnetwork.PublicIPAddress
			for key, pip := range w.pips {
				if strings.HasPrefix(key, strings.ToLower(rg)+"/") {
					pips = append(pips, pip)
				}
			}
			return pips, nil
		}).AnyTimes()
	pipClient.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, rg, name string, pip armnetwork.PublicIPAddress) (*armnetwork.PublicIPAddress, error) {
			if derefString(pip.Properties.IPAddress) == "" {
				pip.Properties.IPAddress = ptr.To("20.0.0.1")
			}
			w.pips[pipKey(rg, name)] = &pip
			w.created = append(w.created, pipKey(rg, name))
			return &pip, nil
		}).AnyTimes()
	pipClient.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, rg, name string) error {
			delete(w.pips, pipKey(rg, name))
			w.deleted = append(w.deleted, pipKey(rg, name))
			return nil
		}).AnyTimes()
	lbClient.EXPECT().Get(gomock.Any(), "rg", uid, gomock.Any()).DoAndReturn(
		func(context.Context, string, string, *string) (*armnetwork.LoadBalancer, error) {
			if w.lbGetErr != nil {
				return nil, w.lbGetErr
			}
			if w.currentLB == nil {
				return nil, notFoundError()
			}
			return w.currentLB, nil
		}).AnyTimes()
	lbClient.EXPECT().CreateOrUpdate(gomock.Any(), "rg", uid, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ string, lb armnetwork.LoadBalancer) (*armnetwork.LoadBalancer, error) {
			w.lbPuts++
			w.ops = append(w.ops, "lb")
			w.currentLB = &lb
			lb.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
			for _, pip := range w.pips {
				if !w.skipAttachment && strings.EqualFold(derefString(pip.ID), w.frontend()) {
					attachTestPublicIP(pip, uid, testConfig())
				}
			}
			return &lb, w.lbPutErr
		}).AnyTimes()
	sgwClient.EXPECT().UpdateServices(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ string, req armnetwork.ServiceGatewayUpdateServicesRequest) error {
			op := "attach"
			if len(req.ServiceRequests) != 1 || req.ServiceRequests[0].Service == nil || derefString(req.ServiceRequests[0].Service.Name) != uid {
				op = "other-service"
			} else if props := req.ServiceRequests[0].Service.Properties; props == nil || len(props.LoadBalancerBackendPools) == 0 {
				op = "detach"
			} else if !strings.HasSuffix(derefString(props.LoadBalancerBackendPools[0].ID), "/loadBalancers/"+uid+"/backendAddressPools/"+uid) {
				op = "attach-wrong-pool"
			}
			w.ops = append(w.ops, op)
			return nil
		}).AnyTimes()

	svc := &v1.Service{ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns", UID: types.UID(rawUID)}, Spec: v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer}}
	svc.Spec.Ports = []v1.ServicePort{{Port: 80, Protocol: v1.ProtocolTCP}}
	svc.Annotations = map[string]string{
		consts.ServiceAnnotationPIPNameDualStack[false]:        config.PIPName,
		consts.ServiceAnnotationLoadBalancerIPDualStack[false]: config.LoadBalancerIP,
		consts.ServiceAnnotationLoadBalancerResourceGroup:      config.PIPResourceGroup,
	}
	if w.ingress != "" {
		svc.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: w.ingress}}
	}
	kube := fake.NewSimpleClientset(svc)
	if w.statusErr != nil {
		kube.PrependReactor("update", "services/status", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, w.statusErr
		})
	}
	dt := newTestDiffTracker()
	dt.config = testConfig()
	dt.kubeClient = kube
	dt.networkClientFactory = f
	dt.config.ClusterName = "cluster"
	desired := NewInboundServiceConfig(uid, config)
	desired.Namespace, desired.Name = "ns", "svc"
	dt.pendingServiceOps[uid] = &ServiceOperationState{ServiceName: uid, Config: desired, InFlightConfig: &desired, State: StateCreationInProgress}
	if w.ingress != "" && w.currentLB != nil && w.frontend() != "" {
		dt.pendingServiceOps[uid].publicIP = &publicIPBinding{id: w.frontend(), address: w.ingress}
	}
	recorder := record.NewFakeRecorder(20)
	dt.SetEventRecorder(recorder)
	got := &outboundCompletion{}
	su := outboundUpdater(dt, got)
	if update {
		su.updateInboundService(uid, config, "corr")
	} else {
		su.createInboundService(uid, config, "corr")
	}
	close(recorder.Events)
	for event := range recorder.Events {
		w.events = append(w.events, event)
	}
	dt.mu.Lock()
	w.tracked = dt.NRPResources.LoadBalancers.Has(uid)
	dt.mu.Unlock()
	current, _ := kube.CoreV1().Services("ns").Get(context.Background(), "svc", metav1.GetOptions{})
	w.ingress = ingressIP(current)
	_, success, err := got.result()
	return success, current, err
}

func (w *publicIPWorld) frontend() string {
	return derefString(w.currentLB.Properties.FrontendIPConfigurations[0].Properties.PublicIPAddress.ID)
}

func (w *publicIPWorld) hasEvent(reason string) bool {
	return slices.ContainsFunc(w.events, func(e string) bool { return strings.Contains(e, reason) })
}

func ingressIP(svc *v1.Service) string {
	if svc == nil || len(svc.Status.LoadBalancer.Ingress) == 0 {
		return ""
	}
	return svc.Status.LoadBalancer.Ingress[0].IP
}

func TestServiceUpdaterExistingPublicIP(t *testing.T) {
	const raw, addr = "customer", "20.0.0.7"
	name := inboundServiceName(raw)
	config := func() *InboundConfig {
		c := makeInboundConfig(80)
		c.PIPName, c.PIPResourceGroup = "mine", "other"
		return c
	}
	id := publicIPAddressID("sub", "other", "mine")
	world := func() (*publicIPWorld, *armnetwork.PublicIPAddress) {
		pip := userPIP("mine", addr)
		pip.ID = ptr.To(id)
		pip.Tags = map[string]*string{consts.ServiceTagKey: ptr.To("ns/svc"), consts.ClusterNameKey: ptr.To("cluster")}
		return newPublicIPWorld(map[string]*armnetwork.PublicIPAddress{"other/mine": pip, "rg/mine": userPIP("mine", "20.0.0.8")}), pip
	}
	t.Run("selects the detached default by address with metadata", func(t *testing.T) {
		pip := userPIP(PublicIPName(name), addr)
		pip.Tags = managedResourceTags()
		pip.Etag = ptr.To("version")
		key := pipKey("rg", *pip.Name)
		w := newPublicIPWorld(map[string]*armnetwork.PublicIPAddress{key: pip})
		c := makeInboundConfig(80)
		c.LoadBalancerIP, c.DNSLabel = addr, ptr.To("app")
		ok, svc, err := w.run(t, raw, false, c)
		if assert.NoError(t, err) && assert.True(t, ok) {
			assert.Equal(t, addr, ingressIP(svc))
			assert.Equal(t, *pip.ID, w.frontend())
			assert.Equal(t, []string{key}, w.created)
			assert.Equal(t, c.DNSLabel, w.pips[key].Properties.DNSSettings.DomainNameLabel)
			assert.Empty(t, w.deleted)
		}
	})
	for _, byAddress := range []bool{false, true} {
		t.Run(fmt.Sprintf("by address=%t", byAddress), func(t *testing.T) {
			w, pip := world()
			c := config()
			if byAddress {
				c.PIPName, c.LoadBalancerIP = "", addr
			}
			delete(w.pips, "other/mine")
			ok, svc, err := w.run(t, raw, false, c)
			assert.False(t, ok)
			assert.Error(t, err)
			assert.False(t, isTerminalError(err))
			assert.True(t, w.hasEvent("PublicIPNotFound"))
			assert.Empty(t, ingressIP(svc))
			assert.False(t, w.tracked)
			assert.Empty(t, w.ops)
			w.pips["other/mine"] = pip
			ok, svc, err = w.run(t, raw, false, c)
			assert.True(t, ok, "%v", err)
			assert.Equal(t, addr, ingressIP(svc))
			assert.Equal(t, []string{"lb", "attach"}, w.ops)
			assert.True(t, w.tracked)
			assert.Equal(t, id, w.frontend())
			lists := w.lists
			if byAddress {
				assert.Equal(t, 2, lists)
			} else {
				assert.Zero(t, lists)
			}
			c.PIPName, c.LoadBalancerIP = "", addr
			c.FrontendPorts[0].Port = 81
			ok, _, err = w.run(t, raw, true, c)
			assert.True(t, ok, "%v", err)
			assert.Equal(t, lists, w.lists, "existing frontends need no address search")
			assert.Equal(t, id, w.frontend())
			assert.Equal(t, int32(81), *w.currentLB.Properties.LoadBalancingRules[0].Properties.FrontendPort)
			assert.Empty(t, w.created)
			assert.Empty(t, w.deleted)
		})
	}
	for _, tc := range []struct {
		name   string
		change func(*publicIPWorld, *armnetwork.PublicIPAddress, *InboundConfig)
	}{
		{"unreadable LB", func(w *publicIPWorld, _ *armnetwork.PublicIPAddress, _ *InboundConfig) {
			w.lbGetErr = errors.New("unavailable")
		}},
		{"unsettled", func(_ *publicIPWorld, p *armnetwork.PublicIPAddress, _ *InboundConfig) {
			p.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateUpdating)
		}},
		{"incomplete", func(_ *publicIPWorld, p *armnetwork.PublicIPAddress, _ *InboundConfig) { p.Properties = nil }},
		{"wrong subscription", func(_ *publicIPWorld, p *armnetwork.PublicIPAddress, _ *InboundConfig) {
			p.ID = ptr.To(publicIPAddressID("wrong", "other", "mine"))
		}},
		{"wrong family", func(_ *publicIPWorld, p *armnetwork.PublicIPAddress, _ *InboundConfig) {
			p.Properties.IPAddress = ptr.To("2001:db8::1")
			p.Properties.PublicIPAddressVersion = ptr.To(armnetwork.IPVersionIPv6)
		}},
		{"Standard", func(_ *publicIPWorld, p *armnetwork.PublicIPAddress, _ *InboundConfig) {
			p.SKU.Name = ptr.To(armnetwork.PublicIPAddressSKUNameStandard)
		}},
		{"wrong region", func(_ *publicIPWorld, p *armnetwork.PublicIPAddress, _ *InboundConfig) { p.Location = ptr.To("westus") }},
		{"dynamic", func(_ *publicIPWorld, p *armnetwork.PublicIPAddress, _ *InboundConfig) {
			p.Properties.PublicIPAllocationMethod = ptr.To(armnetwork.IPAllocationMethodDynamic)
		}},
		{"NAT IP", func(_ *publicIPWorld, p *armnetwork.PublicIPAddress, _ *InboundConfig) {
			p.Properties.NatGateway = &armnetwork.NatGateway{}
		}},
		{"in use", func(_ *publicIPWorld, p *armnetwork.PublicIPAddress, _ *InboundConfig) {
			attachTestPublicIP(p, "other-lb", testConfig())
		}},
		{"another Service", func(_ *publicIPWorld, p *armnetwork.PublicIPAddress, _ *InboundConfig) {
			p.Tags[consts.ServiceTagKey] = ptr.To("ns/other")
		}},
		{"another managed IP", func(_ *publicIPWorld, p *armnetwork.PublicIPAddress, _ *InboundConfig) {
			p.Tags = managedResourceTags()
		}},
		{"stale attachment after LB 404", func(_ *publicIPWorld, p *armnetwork.PublicIPAddress, _ *InboundConfig) {
			attachTestPublicIP(p, name, testConfig())
		}},
		{"DNS clear", func(_ *publicIPWorld, _ *armnetwork.PublicIPAddress, c *InboundConfig) { c.DNSLabel = ptr.To("") }},
		{"ambiguous address", func(w *publicIPWorld, p *armnetwork.PublicIPAddress, c *InboundConfig) {
			c.PIPName, c.LoadBalancerIP = "", addr
			other := nsgCopy(p)
			other.Name, other.ID = ptr.To("second"), ptr.To(publicIPAddressID("sub", "other", "second"))
			w.pips["other/second"] = other
		}},
		{"failed list", func(w *publicIPWorld, _ *armnetwork.PublicIPAddress, c *InboundConfig) {
			c.PIPName, c.LoadBalancerIP, w.listErr = "", addr, errors.New("throttled")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, pip := world()
			c := config()
			tc.change(w, pip, c)
			ok, svc, err := w.run(t, raw, false, c)
			assert.Error(t, err)
			assert.False(t, ok)
			assert.Empty(t, ingressIP(svc))
			assert.Empty(t, w.created)
			assert.Empty(t, w.deleted)
			assert.Empty(t, w.ops)
			if tc.name == "in use" {
				assert.True(t, w.hasEvent("SharedPublicIPNotSupported"))
				assert.False(t, isTerminalError(err))
			}
			if tc.name == "Standard" {
				assert.True(t, w.hasEvent("ServiceGatewayConfigurationRejected"))
			}
		})
	}
	for _, scenario := range []string{"changed group", "replaced IP", "missing selector", "multiple frontends", "wrong type", "wrong subscription", "empty ID", "unsettled LB"} {
		t.Run(scenario, func(t *testing.T) {
			for _, update := range []bool{false, true} {
				w, pip := world()
				attachTestPublicIP(pip, name, testConfig())
				w.ingress = addr
				w.currentLB = servingLB(t, name, id, testConfig())
				lb := w.currentLB.Properties
				c := config()
				switch scenario {
				case "changed group":
					c.PIPName, c.LoadBalancerIP, c.PIPResourceGroup = "", addr, "rg"
				case "replaced IP":
					pip.Properties.IPAddress = ptr.To("20.0.0.99")
				case "missing selector":
					c.PIPName, c.PIPResourceGroup = "", ""
				case "multiple frontends":
					lb.FrontendIPConfigurations = append(lb.FrontendIPConfigurations, lb.FrontendIPConfigurations[0])
				case "wrong type":
					lb.FrontendIPConfigurations[0].Properties.PublicIPAddress.ID = ptr.To(strings.Replace(id, "publicIPAddresses", "virtualNetworks", 1))
				case "wrong subscription":
					lb.FrontendIPConfigurations[0].Properties.PublicIPAddress.ID = ptr.To(publicIPAddressID("other", "other", "mine"))
				case "empty ID":
					lb.FrontendIPConfigurations[0].Properties.PublicIPAddress.ID = nil
				case "unsettled LB":
					lb.ProvisioningState = ptr.To(armnetwork.ProvisioningStateUpdating)
				}
				ok, svc, err := w.run(t, raw, update, c)
				assert.False(t, ok)
				assert.Error(t, err)
				assert.Equal(t, addr, ingressIP(svc))
				assert.Empty(t, w.ops)
				assert.Empty(t, w.created)
				assert.Empty(t, w.deleted)
			}
		})
	}
	for _, scenario := range []string{"lost LB response", "attachment unconfirmed", "status update failure"} {
		t.Run(scenario, func(t *testing.T) {
			w, pip := world()
			switch scenario {
			case "lost LB response":
				w.lbPutErr = context.DeadlineExceeded
			case "attachment unconfirmed":
				w.skipAttachment = true
			case "status update failure":
				w.statusErr = errors.New("apiserver unavailable")
			}
			ok, svc, err := w.run(t, raw, false, config())
			assert.False(t, ok)
			assert.Error(t, err)
			assert.Empty(t, ingressIP(svc))
			assert.Equal(t, 1, w.lbPuts)
			assert.Equal(t, scenario == "status update failure", w.tracked)
			assert.Empty(t, w.deleted)
			assert.Empty(t, w.created)
			assert.Equal(t, id, w.frontend())

			w.lbPutErr, w.statusErr, w.skipAttachment = nil, nil, false
			attachTestPublicIP(pip, name, testConfig())
			ok, svc, err = w.run(t, raw, false, config())
			assert.NoError(t, err)
			assert.True(t, ok)
			assert.Equal(t, addr, ingressIP(svc))
			assert.Equal(t, id, w.frontend())
			assert.Empty(t, w.deleted)
			assert.Empty(t, w.created)
		})
	}
}

func TestReconcileInboundServiceResumesAfterRemovingEmptyPIPTags(t *testing.T) {
	const address = "203.0.113.7"
	for _, timing := range []string{"during lookup", "after rejection"} {
		t.Run(timing, func(t *testing.T) {
			ctx := context.Background()
			svc := newInboundService("by-address")
			name := ServiceName(svc)
			svc.Annotations = map[string]string{
				consts.ServiceAnnotationLoadBalancerIPDualStack[false]: address,
				consts.ServiceAnnotationAzurePIPTags:                   "",
			}
			kube := fake.NewSimpleClientset(svc)
			services := kube.CoreV1().Services(svc.Namespace)
			ctrl := gomock.NewController(t)
			m := newOutboundMocks(ctrl)
			lbs := mock_loadbalancerclient.NewMockInterface(ctrl)
			m.factory.EXPECT().GetLoadBalancerClient().Return(lbs).AnyTimes()
			dt := newTestDiffTracker()
			dt.config, dt.networkClientFactory, dt.kubeClient = testConfig(), m.factory, kube
			worker := NewServiceUpdater(ctx, dt, dt.OnServiceCreationComplete, dt.serviceUpdaterTrigger)
			defer worker.Stop()
			correct := func() {
				current, err := services.Get(ctx, svc.Name, metav1.GetOptions{})
				if !assert.NoError(t, err) {
					return
				}
				delete(current.Annotations, consts.ServiceAnnotationAzurePIPTags)
				updated, err := services.Update(ctx, current, metav1.UpdateOptions{})
				assert.NoError(t, err)
				assert.NoError(t, dt.ReconcileInboundService(updated))
			}

			pip := userPIP("mine", address)
			lbs.EXPECT().Get(gomock.Any(), "rg", name, nil).Return(nil, notFoundError()).AnyTimes()
			m.pip.EXPECT().List(gomock.Any(), "rg").Return([]*armnetwork.PublicIPAddress{pip}, nil).AnyTimes()
			m.pip.EXPECT().Get(gomock.Any(), "rg", "mine", nil).DoAndReturn(
				func(context.Context, string, string, *string) (*armnetwork.PublicIPAddress, error) {
					if timing == "during lookup" {
						correct()
					}
					return pip, nil
				})
			assert.NoError(t, dt.ReconcileInboundService(svc))
			worker.processBatch()
			worker.wg.Wait()
			op := dt.pendingServiceOps[name]
			assert.Zero(t, statusWrites(kube))
			if timing == "after rejection" {
				assert.True(t, op.CreationFailedTerminal)
				correct()
			}
			if !assert.False(t, op.CreationFailedTerminal, "the corrected request must be eligible for creation") {
				return
			}

			attached := nsgCopy(pip)
			attachTestPublicIP(attached, name, dt.config)
			m.pip.EXPECT().Get(gomock.Any(), "rg", "mine", nil).Return(pip, nil)
			m.pip.EXPECT().Get(gomock.Any(), "rg", PublicIPName(name), nil).Return(nil, notFoundError())
			lbs.EXPECT().CreateOrUpdate(gomock.Any(), "rg", name, gomock.Any()).DoAndReturn(successfulLBWrite)
			m.pip.EXPECT().Get(gomock.Any(), "rg", "mine", nil).Return(attached, nil)
			m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil)
			worker.processBatch()
			worker.wg.Wait()
			assert.Equal(t, StateCreated, op.State)
			got, err := services.Get(ctx, svc.Name, metav1.GetOptions{})
			assert.NoError(t, err)
			assert.Equal(t, address, ingressIP(got))
		})
	}
}

func TestReconcileInboundServiceAfterUncertainCreate(t *testing.T) {
	const name = "retry-lb"
	for _, scenario := range []string{"new prefix", "selector after port edit", "BYO after port edit", "retry during lookup",
		"detached default", "detached address in another group", "repair reference", "replaced reference", "stale rules"} {
		t.Run(scenario, func(t *testing.T) {
			svc := nsgKubeService(name, "20.0.0.0/8")
			pip := userPIP(PublicIPName(name), "203.0.113.1")
			pip.Tags = managedResourceTags()
			pip.Tags[consts.ServiceTagKey] = ptr.To(svc.Namespace + "/" + svc.Name)
			if scenario == "BYO after port edit" || scenario == "repair reference" || scenario == "replaced reference" {
				pip = userPIP("mine", "203.0.113.1")
				svc.Annotations[consts.ServiceAnnotationPIPNameDualStack[false]] = "mine"
			}
			ctrl := gomock.NewController(t)
			m := newOutboundMocks(ctrl)
			lbs := mock_loadbalancerclient.NewMockInterface(ctrl)
			m.factory.EXPECT().GetLoadBalancerClient().Return(lbs).AnyTimes()
			dt := newTestDiffTracker()
			dt.config, dt.networkClientFactory, dt.kubeClient = testConfig(), m.factory, fake.NewSimpleClientset(svc)
			assert.NoError(t, dt.ReconcileInboundService(svc))
			op := dt.pendingServiceOps[name]
			worker := NewServiceUpdater(context.Background(), dt, dt.OnServiceCreationComplete, dt.serviceUpdaterTrigger)
			defer worker.Stop()
			dispatch := func() {
				op.NextRetryAt = time.Time{}
				worker.processBatch()
				worker.wg.Wait()
			}

			lbs.EXPECT().Get(gomock.Any(), "rg", name, nil).Return(nil, notFoundError())
			m.pip.EXPECT().Get(gomock.Any(), "rg", *pip.Name, nil).Return(pip, nil)
			write := lbs.EXPECT().CreateOrUpdate(gomock.Any(), "rg", name, gomock.Any())
			if scenario == "stale rules" || scenario == "repair reference" {
				m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil)
			}
			if scenario == "stale rules" {
				write.Return(servingLB(t, name, *pip.ID, dt.config), nil) // 80 -> 80 instead of 80 -> 8080.
			} else {
				write.Return(nil, context.DeadlineExceeded)
			}
			dispatch()
			assert.Equal(t, StateNotStarted, op.State)
			assert.False(t, op.NextRetryAt.IsZero())

			switch scenario {
			case "repair reference", "replaced reference", "stale rules":
				assert.Zero(t, statusWrites(dt.kubeClient.(*fake.Clientset)))
				assert.False(t, dt.NRPResources.LoadBalancers.Has(name))
				if !assert.Nil(t, op.LastAppliedConfig) {
					return
				}
				current := servingLB(t, name, *pip.ID, dt.config)
				if scenario == "stale rules" {
					attachTestPublicIP(pip, name, dt.config)
				} else {
					current.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateFailed)
				}
				lbs.EXPECT().Get(gomock.Any(), "rg", name, nil).Return(current, nil)
				if scenario == "replaced reference" {
					pip.Properties.IPAddress = ptr.To("203.0.113.2")
				}
				m.pip.EXPECT().Get(gomock.Any(), "rg", *pip.Name, nil).Return(nsgCopy(pip), nil)
				repaired := scenario != "replaced reference"
				if repaired {
					attachTestPublicIP(pip, name, dt.config)
					lbs.EXPECT().CreateOrUpdate(gomock.Any(), "rg", name, gomock.Any()).DoAndReturn(successfulLBWrite)
					m.pip.EXPECT().Get(gomock.Any(), "rg", *pip.Name, nil).Return(pip, nil)
				}
				dispatch()
				assert.Equal(t, repaired, op.State == StateCreated)
				assert.Equal(t, repaired, dt.NRPResources.LoadBalancers.Has(name))
				assert.Equal(t, wantedCalls(repaired), statusWrites(dt.kubeClient.(*fake.Clientset)))
				return
			case "retry during lookup":
				lbs.EXPECT().Get(gomock.Any(), "rg", name, nil).DoAndReturn(
					func(context.Context, string, string, *string) (*armnetwork.LoadBalancer, error) {
						dispatch()
						return nil, notFoundError() // The read predates the second attempt.
					})
				lbs.EXPECT().Get(gomock.Any(), "rg", name, nil).Return(nil, notFoundError())
				gomock.InOrder(
					m.pip.EXPECT().Get(gomock.Any(), "rg", *pip.Name, nil).Return(pip, nil),
					m.pip.EXPECT().Get(gomock.Any(), "rg", *pip.Name, nil).Return(nil, notFoundError()),
				)
				lbs.EXPECT().CreateOrUpdate(gomock.Any(), "rg", name, gomock.Any()).Return(nil, context.DeadlineExceeded)
			case "detached default", "detached address in another group":
				lbs.EXPECT().Get(gomock.Any(), "rg", name, nil).Return(nil, notFoundError())
				m.pip.EXPECT().Get(gomock.Any(), "rg", *pip.Name, nil).Return(pip, nil)
			default:
				attachTestPublicIP(pip, name, dt.config)
				lbs.EXPECT().Get(gomock.Any(), "rg", name, nil).Return(servingLB(t, name, *pip.ID, dt.config), nil)
				m.pip.EXPECT().Get(gomock.Any(), "rg", *pip.Name, nil).Return(pip, nil)
			}
			if scenario == "selector after port edit" || scenario == "BYO after port edit" {
				svc.Spec.Ports[0].Port = 82
				assert.NoError(t, dt.ReconcileInboundService(svc))
				assert.Zero(t, op.RetryCount)
			}
			accepted := op.Config.InboundConfig
			svc.Spec.Ports[0].Port = 81
			svc.Annotations[consts.ServiceAnnotationAllowedIPRanges] = "40.0.0.0/8"
			switch scenario {
			case "new prefix":
				svc.Annotations[consts.ServiceAnnotationPIPPrefixIDDualStack[false]] = testPrefixID
			case "detached address in another group":
				svc.Spec.LoadBalancerIP = *pip.Properties.IPAddress
				svc.Annotations[consts.ServiceAnnotationLoadBalancerResourceGroup] = "other"
			default:
				svc.Annotations[consts.ServiceAnnotationPIPNameDualStack[false]] = "other"
			}
			err := dt.ReconcileInboundService(svc)
			if scenario == "retry during lookup" {
				assert.ErrorContains(t, err, "changed during Public IP lookup")
			} else {
				var rejected *InboundConfigValidationError
				if assert.ErrorAs(t, err, &rejected) {
					assert.Equal(t, "ServiceGatewayConfigurationRejected", rejected.Reason)
				}
			}
			assert.Same(t, accepted, op.Config.InboundConfig)
			assert.Equal(t, "20.0.0.0/8", op.Config.InboundConfig.AllowedIPRanges[0].String())
			assert.Zero(t, statusWrites(dt.kubeClient.(*fake.Clientset)))
		})
	}
}

func TestServiceUpdaterDiscardsStalePublicIPRequest(t *testing.T) {
	for _, scenario := range []string{"retyped", "another controller", "deleting", "different UID", "changed selector", "removed selector", "equivalent selector", "late default", "active"} {
		t.Run(scenario, func(t *testing.T) {
			svc := newInboundService("claim")
			name := ServiceName(svc)
			svc.Annotations = map[string]string{consts.ServiceAnnotationPIPNameDualStack[false]: "mine"}
			if scenario == "late default" {
				svc.Finalizers = []string{ServiceGatewayServiceCleanupFinalizer}
			}
			ctrl := gomock.NewController(t)
			m := newOutboundMocks(ctrl)
			lbs := mock_loadbalancerclient.NewMockInterface(ctrl)
			m.factory.EXPECT().GetLoadBalancerClient().Return(lbs).AnyTimes()
			dt := newTestDiffTracker()
			kube := fake.NewSimpleClientset(svc)
			dt.config, dt.networkClientFactory, dt.kubeClient = testConfig(), m.factory, kube
			pip := userPIP("mine", "20.0.0.7")
			lbs.EXPECT().Get(gomock.Any(), "rg", name, nil).Return(nil, notFoundError())
			if scenario == "late default" {
				allocated := userPIP(PublicIPName(name), "20.0.0.8")
				allocated.Tags = managedResourceTags()
				m.pip.EXPECT().Get(gomock.Any(), "rg", *allocated.Name, nil).Return(allocated, nil)
			}
			m.pip.EXPECT().Get(gomock.Any(), "rg", "mine", nil).DoAndReturn(
				func(ctx context.Context, _, _ string, _ *string) (*armnetwork.PublicIPAddress, error) {
					current, err := kube.CoreV1().Services(svc.Namespace).Get(ctx, svc.Name, metav1.GetOptions{})
					assert.NoError(t, err)
					switch scenario {
					case "retyped":
						current.Spec.Type = v1.ServiceTypeClusterIP
					case "another controller":
						current.Spec.LoadBalancerClass = ptr.To("example.com/other")
					case "deleting":
						current.DeletionTimestamp = ptr.To(metav1.Now())
					case "different UID":
						current.UID = "replacement"
					case "changed selector":
						current.Annotations[consts.ServiceAnnotationPIPNameDualStack[false]] = "other"
					case "removed selector":
						current.Annotations = nil
					case "equivalent selector":
						current.Annotations = nil
						current.Spec.LoadBalancerIP = *pip.Properties.IPAddress
					}
					_, err = kube.CoreV1().Services(svc.Namespace).Update(ctx, current, metav1.UpdateOptions{})
					assert.NoError(t, err)
					return pip, nil
				})
			puts := 0
			lbs.EXPECT().CreateOrUpdate(gomock.Any(), "rg", name, gomock.Any()).DoAndReturn(
				func(ctx context.Context, rg, key string, lb armnetwork.LoadBalancer) (*armnetwork.LoadBalancer, error) {
					puts++
					attachTestPublicIP(pip, name, dt.config)
					return successfulLBWrite(ctx, rg, key, lb)
				}).MaxTimes(1)
			m.pip.EXPECT().Get(gomock.Any(), "rg", "mine", nil).Return(pip, nil).MaxTimes(1)
			m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil).MaxTimes(1)
			c := makeInboundConfig(80)
			c.PIPName = "mine"
			service := NewInboundServiceConfig(name, c)
			service.Namespace, service.Name = svc.Namespace, svc.Name
			dt.pendingServiceOps[name] = &ServiceOperationState{ServiceName: name, Config: service, State: StateCreationInProgress, InFlightConfig: &service}
			got := &outboundCompletion{}
			outboundUpdater(dt, got).createInboundService(name, c, "lookup")
			_, success, err := got.result()
			valid := scenario == "active" || scenario == "equivalent selector"
			assert.Equal(t, valid, success, "%v", err)
			assert.Equal(t, wantedCalls(valid), puts, "a stale Service must not claim the frontend")
			if scenario == "late default" {
				var rejected *InboundConfigValidationError
				if assert.ErrorAs(t, err, &rejected) {
					assert.Equal(t, "ServiceGatewayConfigurationRejected", rejected.Reason)
				}
			}
		})
	}
}

func TestReconcileInboundServiceChecksTagsBeforeReplacingIntent(t *testing.T) {
	const name = "svc-lb"
	for _, scenario := range []string{"in flight", "revert during write", "unavailable", "superseded", "different allocation"} {
		t.Run(scenario, func(t *testing.T) {
			svc := nsgKubeService(name, "20.0.0.0/8")
			svc.Annotations[consts.ServiceAnnotationIPTagsForPublicIP] = "FirstPartyUsage=/Prod"
			dt, _, _ := newNSGTestTracker(t, svc)
			op := dt.pendingServiceOps[name]
			previous := op.Config
			pip, _, _, err := buildInboundServiceResources(name, previous.InboundConfig, dt.config)
			assert.NoError(t, err)
			pip.Properties.IPAddress = ptr.To("203.0.113.1")
			attachTestPublicIP(&pip, name, dt.config)
			op.publicIP = &publicIPBinding{id: *pip.ID, address: *pip.Properties.IPAddress, ipTags: ipTagMap(pip.Properties.IPTags)}
			svc.Annotations[consts.ServiceAnnotationDNSLabelName] = "new-label"
			if scenario == "in flight" || scenario == "revert during write" {
				op.State, op.InFlightConfig = StateUpdateInProgress, &previous
				if scenario == "revert during write" {
					intervening := svc.DeepCopy()
					delete(intervening.Annotations, consts.ServiceAnnotationIPTagsForPublicIP)
					assert.NoError(t, dt.ReconcileInboundService(intervening))
					delete(svc.Annotations, consts.ServiceAnnotationDNSLabelName)
				}
			} else {
				ips := mock_publicipaddressclient.NewMockInterface(gomock.NewController(t))
				dt.networkClientFactory.(*mock_azclient.MockClientFactory).EXPECT().GetPublicIPAddressClient().Return(ips)
				ips.EXPECT().Get(gomock.Any(), dt.config.ResourceGroup, *pip.Name, nil).DoAndReturn(
					func(ctx context.Context, _, _ string, _ *string) (*armnetwork.PublicIPAddress, error) {
						_, bounded := ctx.Deadline()
						assert.True(t, bounded)
						switch scenario {
						case "unavailable":
							return nil, context.DeadlineExceeded
						case "superseded":
							dt.DeleteService(name, true, false)
						case "different allocation":
							pip.Properties.IPAddress = ptr.To("203.0.113.2")
						}
						return &pip, nil
					})
			}
			accepted := op.Config.InboundConfig
			delete(svc.Annotations, consts.ServiceAnnotationAllowedIPRanges)
			assert.Error(t, dt.ReconcileInboundService(svc))
			assert.Same(t, accepted, op.Config.InboundConfig)
			assert.False(t, op.RecreateAfterDeletion)
			assert.Equal(t, "203.0.113.1", op.publicIP.address)
		})
	}
}

func TestReconcileInboundServiceDiscardsStaleFrontendRead(t *testing.T) {
	const name = "lookup-lb"
	svc := newInboundService("lookup")
	svc.Annotations = map[string]string{consts.ServiceAnnotationPIPNameDualStack[false]: "mine", consts.ServiceAnnotationAllowedIPRanges: "40.0.0.0/8"}
	ctrl := gomock.NewController(t)
	m := newOutboundMocks(ctrl)
	lb := mock_loadbalancerclient.NewMockInterface(ctrl)
	m.factory.EXPECT().GetLoadBalancerClient().Return(lb)
	dt := newTestDiffTracker()
	dt.config, dt.networkClientFactory = testConfig(), m.factory
	dt.NRPResources.LoadBalancers.Insert(name)
	pip := userPIP("mine", "203.0.113.1")
	attachTestPublicIP(pip, name, dt.config)
	lb.EXPECT().Get(gomock.Any(), "rg", name, nil).Return(servingLB(t, name, *pip.ID, dt.config), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	m.pip.EXPECT().Get(gomock.Any(), "rg", "mine", nil).DoAndReturn(
		func(ctx context.Context, _, _ string, _ *string) (*armnetwork.PublicIPAddress, error) {
			close(entered)
			select {
			case <-release:
				return pip, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
	result := make(chan error, 1)
	go func() { result <- dt.reconcileInboundService(ctx, svc) }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("frontend lookup did not start")
	}
	if !dt.mu.TryLock() {
		cancel()
		t.Fatalf("frontend lookup held the tracker lock: %v", <-result)
	}
	dt.mu.Unlock()
	dt.DeleteService(name, true, false)
	close(release)
	assert.ErrorContains(t, <-result, "changed during Public IP lookup")
	op := dt.pendingServiceOps[name]
	assert.Equal(t, StateDeletionInProgress, op.State)
	assert.Nil(t, op.Config.InboundConfig)
	assert.False(t, op.RecreateAfterDeletion)
	assert.False(t, dt.mayHaveNICPolicies)
}

func TestServiceUpdaterFailedLBRepairRequiresSameFrontend(t *testing.T) {
	const name = "repair-lb"
	for _, scenario := range []string{"unprepared", "different frontend", "unknown binding", "updating", "no version",
		"replaced IP", "different owner", "new UID", "stale ports", "stale preparation", "failed response", "detached response",
		"stale rule", "deleted during repair", "confirmed repair", "reordered rules", "no backends", "unchanged backend"} {
		t.Run(scenario, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			m := newOutboundMocks(ctrl)
			lbs := mock_loadbalancerclient.NewMockInterface(ctrl)
			m.factory.EXPECT().GetLoadBalancerClient().Return(lbs).AnyTimes()
			svc := nsgKubeService(name, "20.0.0.0/8")
			svc.Finalizers = []string{ServiceGatewayServiceCleanupFinalizer}
			svc.Spec.Ports[0].Port = 81
			if scenario == "reordered rules" {
				svc.Spec.Ports = append(svc.Spec.Ports, v1.ServicePort{Port: 53, Protocol: v1.ProtocolUDP})
			}
			dt := newTestDiffTracker()
			dt.config, dt.networkClientFactory = testConfig(), m.factory
			dt.NRPResources.LoadBalancers.Insert(name)
			dt.mayHaveNICPolicies = true
			if scenario != "no backends" {
				dt.NRPResources.Locations["10.0.0.1"] = NRPLocation{Addresses: map[string]NRPAddress{"10.1.0.1": {Services: utilsets.NewString(name)}}}
			}
			inbound := ExtractInboundConfigFromService(svc)
			service := NewInboundServiceConfig(name, inbound)
			service.Namespace, service.Name = svc.Namespace, svc.Name
			pip := userPIP(PublicIPName(name), "203.0.113.1")
			pip.Tags = managedResourceTags()
			attachTestPublicIP(pip, name, dt.config)
			pip.Properties.IPTags = ipTagsFromMap(map[string]string{"FirstPartyUsage": "/NonProd"})
			binding := &publicIPBinding{id: *pip.ID, address: *pip.Properties.IPAddress, ipTags: map[string]string{"FirstPartyUsage": "/Prod"}}
			op := &ServiceOperationState{ServiceName: name, Config: service, InFlightConfig: &service, State: StateUpdateInProgress, NSGPrepared: true, publicIP: binding}
			dt.pendingServiceOps[name] = op
			current := servingLB(t, name, binding.id, dt.config)
			current.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateFailed)
			want := scenario == "confirmed repair" || scenario == "reordered rules" || scenario == "no backends" || scenario == "unchanged backend"
			switch scenario {
			case "unprepared", "no backends":
				op.NSGPrepared = false
			case "unchanged backend":
				op.NSGPrepared = false
				last := NewInboundServiceConfig(name, ExtractInboundConfigFromService(nsgKubeService(name, "20.0.0.0/8")))
				op.LastAppliedConfig = &last
			case "different frontend":
				current.Properties.FrontendIPConfigurations[0].Properties.PublicIPAddress.ID = ptr.To(publicIPAddressID("sub", "rg", "another"))
			case "unknown binding":
				op.publicIP = nil
			case "updating":
				current.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateUpdating)
			case "no version":
				current.Etag = nil
			case "replaced IP":
				pip.Properties.IPAddress = ptr.To("203.0.113.2")
			case "different owner":
				pip.Tags[consts.ServiceTagKey] = ptr.To("other/owner")
			case "new UID":
				svc.UID = "replacement"
			case "stale ports":
				svc.Spec.Ports[0].Port = 82
			}
			dt.kubeClient = fake.NewSimpleClientset(svc)
			lbs.EXPECT().Get(gomock.Any(), "rg", name, nil).Return(current, nil)
			m.pip.EXPECT().Get(gomock.Any(), "rg", *pip.Name, nil).DoAndReturn(
				func(context.Context, string, string, *string) (*armnetwork.PublicIPAddress, error) {
					if scenario == "stale preparation" {
						op.NSGPrepared = false
					}
					return nsgCopy(pip), nil
				}).AnyTimes()
			if want || scenario == "failed response" || scenario == "detached response" || scenario == "stale rule" || scenario == "deleted during repair" {
				lbs.EXPECT().CreateOrUpdate(gomock.Any(), "rg", name, gomock.Any()).DoAndReturn(
					func(_ context.Context, _, _ string, lb armnetwork.LoadBalancer) (*armnetwork.LoadBalancer, error) {
						assert.Equal(t, current.Etag, lb.Etag)
						assert.Equal(t, binding.id, *lb.Properties.FrontendIPConfigurations[0].Properties.PublicIPAddress.ID)
						assert.Equal(t, int32(81), *lb.Properties.LoadBalancingRules[0].Properties.FrontendPort)
						switch scenario {
						case "failed response":
							return current, nil
						case "detached response":
							pip.Properties.IPConfiguration = nil
						case "stale rule":
							lb.Properties.LoadBalancingRules[0].Properties.BackendPort = ptr.To(int32(9090))
						case "reordered rules":
							slices.Reverse(lb.Properties.LoadBalancingRules)
						case "deleted during repair":
							dt.DeleteService(name, true, false)
						}
						lb.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
						return &lb, nil
					})
			}
			got := &outboundCompletion{}
			outboundUpdater(dt, got).updateInboundService(name, inbound, "repair")
			called, ok, err := got.result()
			assert.True(t, called)
			assert.Equal(t, want, ok, "%v", err)
			if !want {
				assert.Zero(t, statusWrites(dt.kubeClient.(*fake.Clientset)))
			}
			switch scenario {
			case "different owner", "replaced IP", "detached response":
				assert.Nil(t, op.publicIP.ipTags)
				assert.Equal(t, binding.address, op.publicIP.address)
				assert.Equal(t, "/Prod", binding.ipTags["FirstPartyUsage"])
			case "stale preparation", "failed response":
				assert.Equal(t, "/NonProd", op.publicIP.ipTags["FirstPartyUsage"])
			}
			if scenario == "detached response" {
				assert.Equal(t, binding.address, op.publicIP.pendingAddress)
				dt.OnServiceCreationComplete(name, ok, err)
				current.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
				lbs.EXPECT().Get(gomock.Any(), "rg", name, nil).Return(current, nil)
				op.NextRetryAt = time.Time{}
				worker := NewServiceUpdater(context.Background(), dt, dt.OnServiceCreationComplete, dt.serviceUpdaterTrigger)
				defer worker.Stop()
				worker.processBatch()
				worker.wg.Wait()
				assert.False(t, op.NextRetryAt.IsZero(), "the IP is still detached even though the LB now reports success")
				assert.Nil(t, op.LastAppliedConfig)
				assert.Zero(t, statusWrites(dt.kubeClient.(*fake.Clientset)))
			}
		})
	}
}

func TestServiceUpdaterPublicIPClaimByNameAndAddress(t *testing.T) {
	ctrl := gomock.NewController(t)
	m := newOutboundMocks(ctrl)
	lb := mock_loadbalancerclient.NewMockInterface(ctrl)
	m.factory.EXPECT().GetLoadBalancerClient().Return(lb).AnyTimes()
	a, b := newInboundService("a"), newInboundService("b")
	b.Name = "second"
	a.Annotations = map[string]string{consts.ServiceAnnotationPIPNameDualStack[false]: "SHARED"}
	b.Spec.LoadBalancerIP = "20.0.0.7"
	kube := fake.NewSimpleClientset(a, b)
	dt := newTestDiffTracker()
	dt.config, dt.networkClientFactory, dt.kubeClient = testConfig(), m.factory, kube
	addr := "20.0.0.7"
	pip := userPIP("shared", addr)
	first, second := makeInboundConfig(80), makeInboundConfig(80)
	first.PIPName, second.LoadBalancerIP = "SHARED", addr
	for _, svc := range []*v1.Service{a, b} {
		cfg := NewInboundServiceConfig(ServiceName(svc), first)
		if svc == b {
			cfg.InboundConfig = second
		}
		cfg.Namespace, cfg.Name = svc.Namespace, svc.Name
		dt.pendingServiceOps[cfg.ServiceName] = &ServiceOperationState{ServiceName: cfg.ServiceName, Config: cfg, InFlightConfig: &cfg, State: StateCreationInProgress}
	}
	entered, release := make(chan struct{}), make(chan struct{})
	lb.EXPECT().Get(gomock.Any(), "rg", gomock.Any(), nil).Return(nil, notFoundError()).AnyTimes()
	m.pip.EXPECT().List(gomock.Any(), "rg").DoAndReturn(func(context.Context, string) ([]*armnetwork.PublicIPAddress, error) {
		return []*armnetwork.PublicIPAddress{nsgCopy(pip)}, nil
	}).AnyTimes()
	m.pip.EXPECT().Get(gomock.Any(), "rg", PublicIPName(ServiceName(b)), nil).Return(nil, notFoundError())
	m.pip.EXPECT().Get(gomock.Any(), "rg", gomock.Any(), nil).DoAndReturn(func(_ context.Context, _, name string, _ *string) (*armnetwork.PublicIPAddress, error) {
		assert.True(t, strings.EqualFold(name, *pip.Name))
		return nsgCopy(pip), nil
	}).AnyTimes()
	lb.EXPECT().CreateOrUpdate(gomock.Any(), "rg", gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, rg, name string, value armnetwork.LoadBalancer) (*armnetwork.LoadBalancer, error) {
			if name == ServiceName(a) {
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			attachTestPublicIP(pip, name, dt.config)
			return successfulLBWrite(ctx, rg, name, value)
		}).Times(2)
	m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil).Times(2)
	done := make(chan error, 3)
	s := newTestServiceUpdater(dt)
	s.onComplete = func(_ string, _ bool, err error) { done <- err }
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.ctx = ctx
	go s.createInboundService(ServiceName(a), first, "first")
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first Service did not start attaching the Public IP")
	}
	s.createInboundService(ServiceName(b), second, "contended")
	var warning *InboundConfigValidationError
	if assert.ErrorAs(t, <-done, &warning) {
		assert.Equal(t, "SharedPublicIPNotSupported", warning.Reason)
	}
	close(release)
	assert.NoError(t, <-done)
	get := func(svc *v1.Service) string {
		got, err := kube.CoreV1().Services(svc.Namespace).Get(ctx, svc.Name, metav1.GetOptions{})
		assert.NoError(t, err)
		return ingressIP(got)
	}
	assert.Equal(t, addr, get(a))
	assert.Empty(t, get(b))
	s.createInboundService(ServiceName(b), second, "attached")
	assert.ErrorAs(t, <-done, &warning)
	assert.Empty(t, get(b))
	pip.Properties.IPConfiguration = nil
	s.createInboundService(ServiceName(b), second, "released")
	assert.NoError(t, <-done)
	assert.Equal(t, addr, get(b))
	s.publicIPClaims.Range(func(key, _ any) bool {
		t.Errorf("finished worker retained claim %v", key)
		return true
	})
}

// expectNoDisassociation makes Step 1 of deleteOutboundService a clean no-op: the ServiceGateway
// reports no matching service and the NAT Gateway is already gone.
func (m *outboundMocks) expectNoDisassociation() {
	m.sgw.EXPECT().GetServices(gomock.Any(), gomock.Any(), gomock.Any()).
		Return([]*armnetwork.ServiceGatewayService{}, nil).AnyTimes()
	m.nat.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nil, notFoundError()).AnyTimes()
}

func newOutboundDiffTracker(serviceName string, m *outboundMocks, kube *fake.Clientset) *DiffTracker {
	dt := newTestDiffTracker()
	dt.config = testConfig()
	dt.networkClientFactory = m.factory
	if kube != nil {
		dt.kubeClient = kube
	}
	dt.NRPResources.NATGateways = utilsets.NewString(serviceName)
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName, Config: NewOutboundServiceConfig(serviceName, nil), State: StateDeletionInProgress,
	}
	return dt
}

// outboundCompletion records the completion callback. It is mutex-guarded because processBatch can
// dispatch several operations concurrently, so more than one worker may report into it.
type outboundCompletion struct {
	mu      sync.Mutex
	called  bool
	success bool
	err     error
}

func (c *outboundCompletion) record(success bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.called, c.success, c.err = true, success, err
}

func (c *outboundCompletion) result() (called, success bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.called, c.success, c.err
}

func outboundUpdater(dt *DiffTracker, got *outboundCompletion) *ServiceUpdater {
	return &ServiceUpdater{
		diffTracker: dt,
		onComplete: func(_ string, success bool, err error) {
			got.record(success, err)
		},
		trigger:   dt.serviceUpdaterTrigger,
		ctx:       context.Background(),
		semaphore: make(chan struct{}, 10),
		activeOps: make(map[string]bool),
	}
}

func assertOutboundRegistrationOrder(t *testing.T, dt *DiffTracker, identity string) {
	t.Helper()
	assert.False(t, dt.NRPResources.NATGateways.Has(identity), "registration must precede publication")
	unlocked := dt.mu.TryLock()
	assert.True(t, unlocked, "registration must not hold the state lock")
	if unlocked {
		dt.mu.Unlock()
	}
}

func assertOutboundCreationOrder(t *testing.T, updater *ServiceUpdater, identity string, operationCtx *context.Context, rec *record.FakeRecorder, wantBinding bool) func() {
	t.Helper()
	callbacks := 0
	onComplete := updater.onComplete
	updater.onComplete = func(serviceName string, success bool, err error) {
		callbacks++
		assert.Equal(t, identity, serviceName)
		assert.Equal(t, success, err == nil)
		assert.Equal(t, success, updater.diffTracker.NRPResources.NATGateways.Has(identity))
		assert.Equal(t, wantBinding, updater.diffTracker.byoNATGatewayID(identity) != "", "binding disposition follows the callback")
		if assert.NotNil(t, *operationCtx) {
			assert.NoError(t, (*operationCtx).Err(), "context cancellation follows completion")
		}
		assert.Len(t, rec.Events, wantedCalls(wantBinding && success), "events must precede completion")
		onComplete(serviceName, success, err)
	}
	return func() {
		t.Helper()
		assert.Equal(t, 1, callbacks)
		if assert.NotNil(t, *operationCtx) {
			assert.ErrorIs(t, (*operationCtx).Err(), context.Canceled)
		}
		if !wantBinding {
			assert.Empty(t, updater.diffTracker.byoNATGatewayID(identity))
			assert.Empty(t, rec.Events)
		}
	}
}

// TestServiceUpdaterDeleteOutboundService_HappyPath asserts the exact Azure teardown sequence and
// that NRP state is only cleared once every step succeeded.
// TestGuardDeleteOutboundService_RemovesLastPodFinalizerOnlyAfterNATGatewayDeletion pins the
// ordering that the whole egress teardown design rests on: the last pod's cleanup finalizer must
// not be released until the NAT Gateway is actually gone from Azure.
//
// Releasing it first hands the pod (and its IP) back to Kubernetes while NRP still routes that IP
// through a live NAT Gateway, which is exactly the stranding the finalizer exists to prevent.
//
// Every other last-pod test hand-calls RemoveLastPodFinalizers, so none of them observes the
// ordering; this drives the real deleteOutboundService and asserts, from inside the NAT delete
// call itself, that the finalizer is still attached at that moment.
func TestGuardDeleteOutboundService_RemovesLastPodFinalizerOnlyAfterNATGatewayDeletion(t *testing.T) {
	const (
		serviceName = "egress-ordering-natgw"
		podNS       = "default"
		podName     = "egress-last-pod"
		podUID      = "pod-uid-1"
		podKey      = podNS + "/" + podName
	)

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:       podName,
			Namespace:  podNS,
			UID:        types.UID(podUID),
			Finalizers: []string{ServiceGatewayPodCleanupFinalizer},
		},
	}
	kube := fake.NewSimpleClientset(pod)

	m := newOutboundMocks(ctrl)
	m.expectNoDisassociation()
	m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil).Times(1)

	// Captured at the instant the NAT Gateway delete runs.
	var finalizerHeldDuringNATDelete bool
	m.nat.EXPECT().Delete(gomock.Any(), "rg", serviceName).DoAndReturn(func(ctx context.Context, _, _ string) error {
		live, err := kube.CoreV1().Pods(podNS).Get(ctx, podName, metav1.GetOptions{})
		if err == nil {
			finalizerHeldDuringNATDelete = hasPodFinalizer(live)
		}
		return nil
	}).Times(1)

	m.expectOwnedPublicIPs(serviceName, 1)
	m.pip.EXPECT().Delete(gomock.Any(), "rg", PublicIPName(serviceName)).Return(nil).Times(1)
	m.pip.EXPECT().Delete(gomock.Any(), "rg", PublicIPNameV6(serviceName)).Return(nil).Times(1)

	dt := newOutboundDiffTracker(serviceName, m, kube)
	dt.pendingPodDeletions[podKey] = &PendingPodDeletion{
		Namespace:   podNS,
		Name:        podName,
		UID:         podUID,
		ServiceName: serviceName,
		Addresses:   []string{"10.244.0.5"},
		IsLastPod:   true,
	}

	got := &outboundCompletion{}
	outboundUpdater(dt, got).deleteOutboundService(serviceName, "corr")

	called, success, completionErr := got.result()
	assert.True(t, called)
	assert.True(t, success, "a fully successful teardown must report success: %v", completionErr)

	assert.True(t, finalizerHeldDuringNATDelete,
		"the last pod must still carry its cleanup finalizer while the NAT Gateway is being deleted")

	live, err := kube.CoreV1().Pods(podNS).Get(context.Background(), podName, metav1.GetOptions{})
	assert.NoError(t, err)
	assert.False(t, hasPodFinalizer(live),
		"the last pod's finalizer must be released once the NAT Gateway is gone")
}

// TestGuardDeleteOutboundService_FinalizerRemovalFailureReportsFailure pins the other half of the
// contract: if the finalizer sweep cannot complete, the delete must be reported as failed so it is
// retried (the NAT/PIP deletes are idempotent on 404). Reporting success would drop the operation
// while the pod stays stuck Terminating forever.
func TestGuardDeleteOutboundService_FinalizerRemovalFailureReportsFailure(t *testing.T) {
	const (
		serviceName = "egress-ordering-fail-natgw"
		podNS       = "default"
		podName     = "egress-last-pod"
		podUID      = "pod-uid-2"
	)

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	kube := fake.NewSimpleClientset(&v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:       podName,
			Namespace:  podNS,
			UID:        types.UID(podUID),
			Finalizers: []string{ServiceGatewayPodCleanupFinalizer},
		},
	})
	// Every attempt to strip the finalizer fails, exhausting the retry budget.
	kube.PrependReactor("update", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver down")
	})

	m := newOutboundMocks(ctrl)
	m.expectNoDisassociation()
	m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil).Times(1)
	m.nat.EXPECT().Delete(gomock.Any(), "rg", serviceName).Return(nil).Times(1)
	m.expectOwnedPublicIPs(serviceName, 1)
	m.pip.EXPECT().Delete(gomock.Any(), "rg", PublicIPName(serviceName)).Return(nil).Times(1)
	m.pip.EXPECT().Delete(gomock.Any(), "rg", PublicIPNameV6(serviceName)).Return(nil).Times(1)

	dt := newOutboundDiffTracker(serviceName, m, kube)
	dt.pendingPodDeletions[podNS+"/"+podName] = &PendingPodDeletion{
		Namespace:   podNS,
		Name:        podName,
		UID:         podUID,
		ServiceName: serviceName,
		Addresses:   []string{"10.244.0.5"},
		IsLastPod:   true,
	}

	got := &outboundCompletion{}
	outboundUpdater(dt, got).deleteOutboundService(serviceName, "corr")

	called, success, completionErr := got.result()
	assert.True(t, called)
	assert.False(t, success,
		"a delete whose last-pod finalizer sweep failed must be reported as failed so it retries")
	assert.Error(t, completionErr)
}

func TestServiceUpdaterDeleteOutboundService_HappyPath(t *testing.T) {
	const serviceName = "egress-a-natgw"
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	m := newOutboundMocks(ctrl)
	m.expectNoDisassociation()
	m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil).Times(1)
	m.nat.EXPECT().Delete(gomock.Any(), "rg", serviceName).Return(nil).Times(1)
	m.expectOwnedPublicIPs(serviceName, 1)
	m.pip.EXPECT().Delete(gomock.Any(), "rg", PublicIPName(serviceName)).Return(nil).Times(1)
	m.pip.EXPECT().Delete(gomock.Any(), "rg", PublicIPNameV6(serviceName)).Return(nil).Times(1)

	dt := newOutboundDiffTracker(serviceName, m, fake.NewSimpleClientset())
	got := &outboundCompletion{}
	outboundUpdater(dt, got).deleteOutboundService(serviceName, "corr")

	called, success, completionErr := got.result()
	assert.True(t, called)
	assert.True(t, success, "a fully successful teardown must report success: %v", completionErr)
	assert.False(t, dt.NRPResources.NATGateways.Has(serviceName),
		"NRP NAT Gateway state must be cleared after a successful delete")
}

// TestServiceUpdaterDeleteOutboundService_StepFailuresRetain covers every failing Azure step. Each
// must report failure so the operation is retried, and must NOT clear the NRP entry - clearing it
// would make the retried delete a no-op and leak the Azure resource while the pod finalizer stays.
func TestServiceUpdaterDeleteOutboundService_StepFailuresRetain(t *testing.T) {
	const serviceName = "egress-b-natgw"
	boom := errors.New("ARM failure")

	for _, tc := range []struct {
		name                       string
		unregister, natDel, pipDel error
	}{
		{name: "ServiceGateway unregister fails", unregister: boom},
		{name: "NAT Gateway delete fails", natDel: boom},
		{name: "Public IP delete fails", pipDel: boom},
		{name: "every step fails", unregister: boom, natDel: boom, pipDel: boom},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			m := newOutboundMocks(ctrl)
			m.expectNoDisassociation()
			m.sgw.EXPECT().UpdateServices(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(tc.unregister).AnyTimes()
			m.nat.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).Return(tc.natDel).AnyTimes()
			m.expectOwnedPublicIPs(serviceName, 1)
			m.pip.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).Return(tc.pipDel).AnyTimes()

			dt := newOutboundDiffTracker(serviceName, m, fake.NewSimpleClientset())
			got := &outboundCompletion{}
			outboundUpdater(dt, got).deleteOutboundService(serviceName, "corr")

			called, success, completionErr := got.result()
			assert.True(t, called)
			assert.False(t, success, "a failed teardown step must report failure so it is retried")
			assert.Error(t, completionErr)
			assert.True(t, dt.NRPResources.NATGateways.Has(serviceName),
				"NRP state must be retained on failure, otherwise the retry is a no-op and Azure leaks")
		})
	}
}

// TestServiceUpdaterDeleteOutboundService_ToleratesAlreadyDeleted asserts crash-after-delete
// convergence: an already-absent NAT Gateway and Public IP are a successful teardown, not a
// permanent failure that would strand the egress pod finalizer.
func TestServiceUpdaterDeleteOutboundService_ToleratesAlreadyDeleted(t *testing.T) {
	const serviceName = "egress-c-natgw"
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	m := newOutboundMocks(ctrl)
	m.expectNoDisassociation()
	m.sgw.EXPECT().UpdateServices(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&azcore.ResponseError{StatusCode: http.StatusNotFound}).AnyTimes()
	m.nat.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).Return(notFoundError()).AnyTimes()
	for _, name := range OutboundPublicIPNames(serviceName) {
		m.pip.EXPECT().Get(gomock.Any(), "rg", name, nil).Return(nil, notFoundError()).Times(1)
	}
	m.pip.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	dt := newOutboundDiffTracker(serviceName, m, fake.NewSimpleClientset())
	got := &outboundCompletion{}
	outboundUpdater(dt, got).deleteOutboundService(serviceName, "corr")

	called, success, completionErr := got.result()
	assert.True(t, called)
	assert.True(t, success, "404 on every resource means the teardown is already complete: %v", completionErr)
	assert.False(t, dt.NRPResources.NATGateways.Has(serviceName))
}

func TestServiceUpdaterDeleteOutboundService_RejectedBYOKeepsUnownedPublicIPs(t *testing.T) {
	const egressIdentity = "payments"
	serviceName := outboundServiceName(egressIdentity)
	for _, tc := range []struct {
		name    string
		linkErr error
		tags    map[string]*string
	}{
		{name: "missing gateway and untagged Public IPs"},
		{name: "missing gateway and obsolete inbound marker on Public IPs",
			tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("inbound")}},
		{name: "refused link and old-tagged Public IPs",
			linkErr: &azcore.ResponseError{StatusCode: http.StatusForbidden},
			tags:    map[string]*string{"k8s-azure-egress-identity": ptr.To(egressIdentity)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			m := newOutboundMocks(ctrl)
			if tc.linkErr == nil {
				m.nat.EXPECT().Get(gomock.Any(), byoNATGatewayRG, egressIdentity, gomock.Any()).Return(nil, notFoundError()).Times(1)
			} else {
				m.nat.EXPECT().Get(gomock.Any(), byoNATGatewayRG, egressIdentity, gomock.Any()).Return(byoNATGateway(egressIdentity), nil).Times(1)
				m.nat.EXPECT().CreateOrUpdate(gomock.Any(), byoNATGatewayRG, egressIdentity, gomock.Any()).Return(nil, initialNATPutError(tc.linkErr)).Times(1)
			}
			m.expectNoDisassociation()
			m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil).Times(1)
			m.nat.EXPECT().Delete(gomock.Any(), "rg", serviceName).Return(notFoundError()).Times(1)
			for _, name := range OutboundPublicIPNames(serviceName) {
				m.pip.EXPECT().Get(gomock.Any(), "rg", name, gomock.Any()).
					Return(&armnetwork.PublicIPAddress{Name: ptr.To(name), Tags: tc.tags}, nil).Times(1 + wantedCalls(tc.linkErr != nil))
			}
			m.pip.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

			dt := newTestDiffTracker()
			dt.config = testConfig()
			dt.networkClientFactory = m.factory
			dt.kubeClient = fake.NewSimpleClientset(byoPod(egressIdentity, byoNATGatewayRG))
			created := &outboundCompletion{}
			outboundUpdater(dt, created).createOutboundService(serviceName, &OutboundConfig{}, "corr", "ns", "pod")
			called, success, err := created.result()
			assert.True(t, called)
			assert.False(t, success)
			assert.True(t, isEgressRejected(err), "%v", err)
			assert.Empty(t, dt.byoNATGatewayID(serviceName))

			deleted := &outboundCompletion{}
			outboundUpdater(dt, deleted).deleteOutboundService(serviceName, "corr")
			called, success, err = deleted.result()
			assert.True(t, called)
			assert.True(t, success, "%v", err)
		})
	}
}

// TestServiceUpdaterCreateOutboundService_HappyPath asserts the provisioning order (PIP, then NAT
// Gateway, then ServiceGateway registration) and that NRP state is recorded only on success.
func TestServiceUpdaterCreateOutboundService_HappyPath(t *testing.T) {
	const serviceName = "egress-d-natgw"
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	m := newOutboundMocks(ctrl)
	var operationCtx context.Context
	m.nat.EXPECT().Get(gomock.Any(), "rg", serviceName, gomock.Any()).
		DoAndReturn(func(ctx context.Context, _, _ string, _ *string) (*armnetwork.NatGateway, error) {
			operationCtx = ctx
			return nil, notFoundError()
		}).Times(1)
	m.pip.EXPECT().Get(gomock.Any(), "rg", PublicIPName(serviceName), nil).Return(nil, notFoundError()).Times(1)
	pipCall := m.pip.EXPECT().CreateOrUpdate(gomock.Any(), "rg", PublicIPName(serviceName), gomock.Any()).
		Return(&armnetwork.PublicIPAddress{Name: ptr.To(PublicIPName(serviceName))}, nil).Times(1)
	natCall := m.nat.EXPECT().CreateOrUpdate(gomock.Any(), "rg", serviceName, gomock.Any()).
		Return(nil, nil).Times(1).After(pipCall)
	registrationCall := m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).
		Return(nil).Times(1).After(natCall)

	dt := newTestDiffTracker()
	dt.config = testConfig()
	dt.networkClientFactory = m.factory
	dt.kubeClient = fake.NewSimpleClientset(byoPod("egress-d", ""))
	rec := record.NewFakeRecorder(10)
	dt.eventRecorder = rec
	registrationCall.Do(func(context.Context, string, string, armnetwork.ServiceGatewayUpdateServicesRequest) {
		assertOutboundRegistrationOrder(t, dt, serviceName)
	})
	got := &outboundCompletion{}
	updater := outboundUpdater(dt, got)
	defer assertOutboundCreationOrder(t, updater, serviceName, &operationCtx, rec, false)()
	updater.createOutboundService(serviceName, &OutboundConfig{}, "corr", "ns", "pod")

	called, success, completionErr := got.result()
	assert.True(t, called)
	assert.True(t, success, "a fully successful create must report success: %v", completionErr)
	assert.True(t, dt.NRPResources.NATGateways.Has(serviceName),
		"NRP NAT Gateway state must be recorded after a successful create")
}

// TestServiceUpdaterCreateOutboundService_StepFailuresDoNotRecordNRPState covers each failing
// provisioning step. Recording NRP state after a partial create would make the tracker believe NRP
// holds a service it does not, and the diff would never re-create it.
func TestServiceUpdaterCreateOutboundService_StepFailuresDoNotRecordNRPState(t *testing.T) {
	const serviceName = "egress-e-natgw"
	boom := errors.New("ARM failure")

	for _, tc := range []struct {
		name                   string
		pipErr, natErr, sgwErr error
	}{
		{name: "Public IP create fails", pipErr: boom},
		{name: "NAT Gateway create fails", natErr: boom},
		{name: "ServiceGateway registration fails", sgwErr: boom},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			m := newOutboundMocks(ctrl)
			var operationCtx context.Context
			m.nat.EXPECT().Get(gomock.Any(), "rg", serviceName, gomock.Any()).
				DoAndReturn(func(ctx context.Context, _, _ string, _ *string) (*armnetwork.NatGateway, error) {
					operationCtx = ctx
					return nil, notFoundError()
				}).Times(1)
			m.pip.EXPECT().Get(gomock.Any(), "rg", PublicIPName(serviceName), nil).Return(nil, notFoundError()).Times(1)
			m.pip.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(&armnetwork.PublicIPAddress{Name: ptr.To(PublicIPName(serviceName))}, tc.pipErr).AnyTimes()
			m.nat.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(nil, tc.natErr).AnyTimes()
			registrationCall := m.sgw.EXPECT().UpdateServices(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(tc.sgwErr).AnyTimes()

			dt := newTestDiffTracker()
			dt.config = testConfig()
			dt.networkClientFactory = m.factory
			dt.kubeClient = fake.NewSimpleClientset(byoPod("egress-e", ""))
			rec := record.NewFakeRecorder(10)
			dt.eventRecorder = rec
			registrationCall.Do(func(context.Context, string, string, armnetwork.ServiceGatewayUpdateServicesRequest) {
				assertOutboundRegistrationOrder(t, dt, serviceName)
			})
			got := &outboundCompletion{}
			updater := outboundUpdater(dt, got)
			defer assertOutboundCreationOrder(t, updater, serviceName, &operationCtx, rec, false)()
			updater.createOutboundService(serviceName, &OutboundConfig{}, "corr", "ns", "pod")

			called, success, completionErr := got.result()
			assert.True(t, called)
			assert.False(t, success, "a failed create step must report failure so it is retried")
			assert.Error(t, completionErr)
			assert.False(t, dt.NRPResources.NATGateways.Has(serviceName),
				"a partially created outbound service must not be recorded as present in NRP")
		})
	}
}

// TestServiceUpdaterUpdateInboundService covers the path that applies a spec change to a live
// LoadBalancer. It re-PUTs only the LoadBalancer: the Public IP allocation is independent of the
// rules, and the ServiceGateway registration references the backend pool by an ID that is stable
// across port edits.
func TestServiceUpdaterUpdateInboundService(t *testing.T) {
	serviceName := inboundServiceName("11111111-1111-1111-1111-111111111111")

	validConfig := func() *InboundConfig {
		return &InboundConfig{
			FrontendPorts: []PortMapping{{Port: 80, Protocol: "TCP"}},
			BackendPorts:  []PortMapping{{Port: 8080, Protocol: "TCP"}},
		}
	}

	t.Run("re-PUTs the LoadBalancer and reports success", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		m := newOutboundMocks(ctrl)
		mockLB := mock_loadbalancerclient.NewMockInterface(ctrl)
		m.factory.EXPECT().GetLoadBalancerClient().Return(mockLB).AnyTimes()
		expectCurrentLB(t, mockLB, serviceName)
		mockLB.EXPECT().CreateOrUpdate(gomock.Any(), "rg", serviceName, gomock.Any()).DoAndReturn(successfulLBWrite).Times(1)
		// A port-only update must not touch the Public IP or re-register with the ServiceGateway.
		m.pip.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
		m.sgw.EXPECT().UpdateServices(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

		dt := newTestDiffTracker()
		dt.config = testConfig()
		dt.networkClientFactory = m.factory
		got := &outboundCompletion{}
		outboundUpdater(dt, got).updateInboundService(serviceName, validConfig(), "corr")

		called, success, completionErr := got.result()
		assert.True(t, called)
		assert.True(t, success, "a successful LoadBalancer update must report success: %v", completionErr)
	})

	for _, scenario := range []string{"missing response", "unsettled", "wrong frontend", "wrong timeout", "swapped targets",
		"reordered rules", "default backend", "no rules", "unexpected rule"} {
		t.Run(scenario, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			m := newOutboundMocks(ctrl)
			lbs := mock_loadbalancerclient.NewMockInterface(ctrl)
			m.factory.EXPECT().GetLoadBalancerClient().Return(lbs).AnyTimes()
			expectCurrentLB(t, lbs, serviceName)
			config := makeInboundConfig(80, 443)
			config.BackendPorts[0].Port = 8080
			switch scenario {
			case "no rules", "unexpected rule":
				config = nil
			case "default backend":
				config.BackendPorts = config.BackendPorts[:1]
				config.FrontendPorts[1].Protocol = "udp"
			}
			lbs.EXPECT().CreateOrUpdate(gomock.Any(), "rg", serviceName, gomock.Any()).DoAndReturn(
				func(ctx context.Context, rg, name string, lb armnetwork.LoadBalancer) (*armnetwork.LoadBalancer, error) {
					result, _ := successfulLBWrite(ctx, rg, name, lb)
					p := result.Properties
					switch scenario {
					case "missing response":
						return nil, nil
					case "unsettled":
						p.ProvisioningState = ptr.To(armnetwork.ProvisioningStateUpdating)
					case "wrong frontend":
						p.FrontendIPConfigurations[0].Properties.PublicIPAddress.ID = ptr.To(publicIPAddressID("sub", "rg", "other"))
					case "wrong timeout":
						for _, rule := range p.LoadBalancingRules {
							rule.Properties.IdleTimeoutInMinutes = ptr.To(int32(15))
						}
					case "swapped targets":
						a, b := p.LoadBalancingRules[0].Properties, p.LoadBalancingRules[1].Properties
						a.BackendPort, b.BackendPort = b.BackendPort, a.BackendPort
					case "reordered rules":
						slices.Reverse(p.LoadBalancingRules)
					case "unexpected rule":
						return servingLB(t, name, managedPublicIPID(PublicIPName(name), testConfig()), testConfig()), nil
					}
					return result, nil
				})
			dt := newTestDiffTracker()
			dt.config, dt.networkClientFactory = testConfig(), m.factory
			got := &outboundCompletion{}
			outboundUpdater(dt, got).updateInboundService(serviceName, config, "corr")
			called, ok, err := got.result()
			want := scenario == "reordered rules" || scenario == "default backend" || scenario == "no rules"
			assert.True(t, called)
			assert.Equal(t, want, ok, "%v", err)
			assert.Equal(t, want, err == nil)
			assert.False(t, isTerminalError(err))
		})
	}

	t.Run("transient ARM failure is retryable, not terminal", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		m := newOutboundMocks(ctrl)
		mockLB := mock_loadbalancerclient.NewMockInterface(ctrl)
		m.factory.EXPECT().GetLoadBalancerClient().Return(mockLB).AnyTimes()
		expectCurrentLB(t, mockLB, serviceName)
		mockLB.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil, errors.New("boom")).AnyTimes()

		dt := newTestDiffTracker()
		dt.config = testConfig()
		dt.networkClientFactory = m.factory
		got := &outboundCompletion{}
		outboundUpdater(dt, got).updateInboundService(serviceName, validConfig(), "corr")

		called, success, completionErr := got.result()
		assert.True(t, called)
		assert.False(t, success)
		assert.False(t, isTerminalError(completionErr),
			"an ARM failure must stay retryable so the update is re-attempted")
	})

	t.Run("unsupported spec parks instead of retrying forever", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		m := newOutboundMocks(ctrl)
		mockLB := mock_loadbalancerclient.NewMockInterface(ctrl)
		m.factory.EXPECT().GetLoadBalancerClient().Return(mockLB).AnyTimes()
		// The build fails first, so the LoadBalancer must never be PUT with an unsupported spec.
		mockLB.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
		mockLB.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, notFoundError()).AnyTimes()

		dualStack := validConfig()
		dualStack.IPFamilies = []string{"IPv4", "IPv6"}

		dt := newTestDiffTracker()
		dt.config = testConfig()
		dt.networkClientFactory = m.factory
		got := &outboundCompletion{}
		outboundUpdater(dt, got).updateInboundService(serviceName, dualStack, "corr")

		called, success, completionErr := got.result()
		assert.True(t, called)
		assert.False(t, success)
		assert.True(t, isTerminalError(completionErr),
			"a deterministic spec failure must be terminal so the engine parks instead of looping")
	})
}

// TestServiceUpdaterUpdateInboundService_PortRemovalDropsOnlyThatRule pins the ARM payload for a
// port removal, which is the only way a Service can lose a load-balancing rule: Kubernetes rejects
// a type=LoadBalancer Service with an empty spec.ports, so a Service can never transition to
// "no ports at all" and the rule set can only shrink to a smaller non-empty set.
//
// updateInboundService rebuilds the LoadBalancer from the new config and PUTs it whole, so the
// rules it sends are the complete desired set and the removed port's rule disappears by omission.
// The sibling subtests above assert only that CreateOrUpdate happened, with gomock.Any() for the
// body; that still passes if the stale rule is carried into the payload, which would leave the
// removed port reachable on the frontend IP. This asserts the body itself.
func TestServiceUpdaterUpdateInboundService_PortRemovalDropsOnlyThatRule(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	serviceName := inboundServiceName("22222222-2222-2222-2222-222222222222")

	m := newOutboundMocks(ctrl)
	mockLB := mock_loadbalancerclient.NewMockInterface(ctrl)
	m.factory.EXPECT().GetLoadBalancerClient().Return(mockLB).AnyTimes()
	expectCurrentLB(t, mockLB, serviceName)

	var puts []armnetwork.LoadBalancer
	mockLB.EXPECT().CreateOrUpdate(gomock.Any(), "rg", serviceName, gomock.Any()).
		DoAndReturn(func(ctx context.Context, rg, name string, lb armnetwork.LoadBalancer) (*armnetwork.LoadBalancer, error) {
			puts = append(puts, lb)
			return successfulLBWrite(ctx, rg, name, lb)
		}).Times(1)

	// Dropping a port changes only the rule list. Re-allocating the Public IP would move the
	// Service's external address, and re-registering with the ServiceGateway is unnecessary
	// because the backend pool ID the registration points at does not change.
	m.pip.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	m.sgw.EXPECT().UpdateServices(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	dt := newTestDiffTracker()
	dt.config = testConfig()
	dt.networkClientFactory = m.factory

	// The Service previously published 80->8080 and 443->8443; 443 has been removed from spec.ports.
	remaining := &InboundConfig{
		FrontendPorts: []PortMapping{{Port: 80, Protocol: "TCP"}},
		BackendPorts:  []PortMapping{{Port: 8080, Protocol: "TCP"}},
	}

	got := &outboundCompletion{}
	outboundUpdater(dt, got).updateInboundService(serviceName, remaining, "corr-port-removal")

	called, success, completionErr := got.result()
	assert.True(t, called)
	assert.True(t, success, "removing a port must report success: %v", completionErr)

	if assert.Len(t, puts, 1, "the update must PUT the LoadBalancer exactly once") &&
		assert.NotNil(t, puts[0].Properties) {
		rules := puts[0].Properties.LoadBalancingRules
		if assert.Len(t, rules, 1, "the PUT must carry only the surviving rule, so the removed one is deleted by omission") {
			assert.Equal(t, "rule-tcp-80", *rules[0].Name)
			assert.Equal(t, int32(80), *rules[0].Properties.FrontendPort)
			assert.Equal(t, int32(8080), *rules[0].Properties.BackendPort)
		}
		for _, rule := range rules {
			assert.NotEqual(t, "rule-tcp-443", *rule.Name,
				"the removed port's rule must not survive in the payload sent to Azure")
		}
		// The frontend and backend pool are the anchors the surviving rule and the ServiceGateway
		// registration reference; a port edit that dropped either would tear down the data path.
		assert.Len(t, puts[0].Properties.FrontendIPConfigurations, 1,
			"a port removal must keep the frontend IP configuration")
		assert.Len(t, puts[0].Properties.BackendAddressPools, 1,
			"a port removal must keep the backend address pool")
	}
}

// TestServiceUpdaterOutboundUpdateIsCountedAsSkipped pins that an outbound update dispatched by
// processBatch is counted as skipped. The updater has no way to apply it, so the requested spec
// change is silently dropped and the service keeps its existing Azure configuration; this counter
// is the only signal an operator gets that the change was not applied.
func TestServiceUpdaterOutboundUpdateIsCountedAsSkipped(t *testing.T) {
	RegisterMetrics()

	dt := newTestDiffTracker()
	serviceName := outboundServiceName("outbound-update")
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName,
		Config:      NewOutboundServiceConfig(serviceName, &OutboundConfig{}),
		State:       StateUpdateInProgress,
	}

	before, err := testutil.GetCounterMetricValue(outboundServiceUpdatesSkippedTotal)
	assert.NoError(t, err)

	got := &outboundCompletion{}
	updater := outboundUpdater(dt, got)
	updater.processBatch()
	updater.wg.Wait()

	called, success, opErr := got.result()
	assert.True(t, called, "the operation must be completed so the state machine does not strand")
	assert.True(t, success, "the completion is reported as success to release the operation")
	assert.NoError(t, opErr)

	after, err := testutil.GetCounterMetricValue(outboundServiceUpdatesSkippedTotal)
	assert.NoError(t, err)
	assert.Equal(t, 1.0, after-before, "a dropped outbound update must be counted exactly once")
}

// newRetryTimerTestUpdater builds an updater whose fired timer is observable as a buffered token.
func newRetryTimerTestUpdater(t *testing.T) (*ServiceUpdater, *DiffTracker) {
	t.Helper()
	dt := newTestDiffTracker()
	ctx, cancel := context.WithCancel(context.Background())
	s := &ServiceUpdater{
		diffTracker: dt,
		ctx:         ctx,
		cancel:      cancel,
		activeOps:   make(map[string]bool),
		retryTimers: make(map[string]*time.Timer),
		logger:      dt.logger,
	}
	return s, dt
}

// TestServiceUpdaterStop_CancelsPendingRetryTimers pins that a parked operation's self-arm cannot
// outlive the updater. Those timers are not tracked by wg nor bound to ctx, so unless Stop cancels
// them each keeps the whole DiffTracker reachable and then fires into a stopped updater. The
// still-running case is the control: the timer is the only thing that re-arms a parked service.
func TestServiceUpdaterStop_CancelsPendingRetryTimers(t *testing.T) {
	stopped, stoppedDT := newRetryTimerTestUpdater(t)
	stopped.scheduleRetry("svc-lb", 60*time.Millisecond)
	stopped.Stop()

	time.Sleep(200 * time.Millisecond)
	assert.Empty(t, stoppedDT.serviceUpdaterTrigger,
		"a retry timer must not push a trigger token into a stopped updater")
	assert.Empty(t, len(stopped.retryTimers), "Stop must release the retained timers")

	// Control: an updater that is still running must still be re-armed by the same mechanism.
	running, runningDT := newRetryTimerTestUpdater(t)
	defer running.Stop()
	running.scheduleRetry("svc-lb", 60*time.Millisecond)

	assert.Eventually(t, func() bool {
		return len(runningDT.serviceUpdaterTrigger) > 0
	}, 2*time.Second, 20*time.Millisecond,
		"control: the self-arm is the only driver for a parked service and must still fire")
}

// TestServiceUpdaterScheduleRetry_ReplacesPendingTimer pins that repeated backoff passes for the
// same service do not accumulate timers, each holding the DiffTracker until it fires.
func TestServiceUpdaterScheduleRetry_ReplacesPendingTimer(t *testing.T) {
	s, _ := newRetryTimerTestUpdater(t)
	defer s.Stop()

	for i := 0; i < 5; i++ {
		s.scheduleRetry("svc-lb", time.Hour)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	assert.Len(t, s.retryTimers, 1, "re-arming the same service must replace its pending revisit, not add one")
}

// TestGuardDeleteOutboundService_NATDeleteFailureRetainsLastPodFinalizer pins the failure half of
// the drain-before-release ordering.
//
// The happy path is guarded by RemovesLastPodFinalizerOnlyAfterNATGatewayDeletion, but nothing
// covered the case where the NAT Gateway delete FAILS. The finalizer must stay attached: releasing
// it lets the pod disappear while its NAT Gateway is still live in Azure, which is exactly the
// traffic-blackhole the finalizer exists to prevent. Structurally the sweep sits inside the
// lastErr == nil branch, but without this test that guard can be deleted with no signal.
func TestGuardDeleteOutboundService_NATDeleteFailureRetainsLastPodFinalizer(t *testing.T) {
	const (
		serviceName = "egress-nat-fail-natgw"
		podNS       = "default"
		podName     = "egress-last-pod"
		podUID      = "pod-uid-nat-fail"
	)

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:       podName,
			Namespace:  podNS,
			UID:        types.UID(podUID),
			Finalizers: []string{ServiceGatewayPodCleanupFinalizer},
		},
	}
	kube := fake.NewSimpleClientset(pod)

	m := newOutboundMocks(ctrl)
	m.expectNoDisassociation()
	m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil).AnyTimes()
	// The NAT Gateway teardown fails, so the Azure resource is still live afterwards.
	m.nat.EXPECT().Delete(gomock.Any(), "rg", serviceName).Return(errors.New("nat gateway delete failed")).Times(1)
	m.expectOwnedPublicIPs(serviceName, 1)
	m.pip.EXPECT().Delete(gomock.Any(), "rg", PublicIPName(serviceName)).Return(nil).AnyTimes()
	m.pip.EXPECT().Delete(gomock.Any(), "rg", PublicIPNameV6(serviceName)).Return(nil).AnyTimes()

	dt := newOutboundDiffTracker(serviceName, m, kube)
	dt.pendingPodDeletions[podNS+"/"+podName] = &PendingPodDeletion{
		Namespace:   podNS,
		Name:        podName,
		UID:         podUID,
		ServiceName: serviceName,
		Addresses:   []string{"10.244.0.5"},
		IsLastPod:   true,
	}

	got := &outboundCompletion{}
	outboundUpdater(dt, got).deleteOutboundService(serviceName, "corr")

	called, success, _ := got.result()
	assert.True(t, called)
	assert.False(t, success, "a delete whose NAT Gateway teardown failed must be reported as failed")

	live, err := kube.CoreV1().Pods(podNS).Get(context.Background(), podName, metav1.GetOptions{})
	assert.NoError(t, err)
	assert.True(t, hasPodFinalizer(live),
		"the last pod must keep its cleanup finalizer while the NAT Gateway is still live in Azure")

	_, stillPending := dt.pendingPodDeletions[podNS+"/"+podName]
	assert.True(t, stillPending,
		"the last-pod entry must survive so the retried delete can release the finalizer")
}

// TestGuardDeleteOutboundService_FinalizerReleasedOnRetryAfterNATFailure pins the other direction of
// the same invariant: the pod must not be stranded Terminating forever.
//
// Holding the finalizer through a failed teardown is only correct if a later successful attempt
// actually releases it. Without this, a fix that permanently held the finalizer on any prior failure
// would look correct to the test above while blocking node drain and namespace deletion indefinitely.
func TestGuardDeleteOutboundService_FinalizerReleasedOnRetryAfterNATFailure(t *testing.T) {
	const (
		serviceName = "egress-nat-retry-natgw"
		podNS       = "default"
		podName     = "egress-last-pod"
		podUID      = "pod-uid-nat-retry"
	)

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	kube := fake.NewSimpleClientset(&v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:       podName,
			Namespace:  podNS,
			UID:        types.UID(podUID),
			Finalizers: []string{ServiceGatewayPodCleanupFinalizer},
		},
	})

	m := newOutboundMocks(ctrl)
	m.expectNoDisassociation()
	m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil).AnyTimes()
	// First attempt fails, second succeeds.
	gomock.InOrder(
		m.nat.EXPECT().Delete(gomock.Any(), "rg", serviceName).Return(errors.New("nat gateway delete failed")).Times(1),
		m.nat.EXPECT().Delete(gomock.Any(), "rg", serviceName).Return(nil).Times(1),
	)
	m.expectOwnedPublicIPs(serviceName, 2)
	m.pip.EXPECT().Delete(gomock.Any(), "rg", PublicIPName(serviceName)).Return(nil).AnyTimes()
	m.pip.EXPECT().Delete(gomock.Any(), "rg", PublicIPNameV6(serviceName)).Return(nil).AnyTimes()

	dt := newOutboundDiffTracker(serviceName, m, kube)
	entry := &PendingPodDeletion{
		Namespace:   podNS,
		Name:        podName,
		UID:         podUID,
		ServiceName: serviceName,
		Addresses:   []string{"10.244.0.5"},
		IsLastPod:   true,
	}
	dt.pendingPodDeletions[podNS+"/"+podName] = entry

	updater := outboundUpdater(dt, &outboundCompletion{})
	updater.deleteOutboundService(serviceName, "corr-1")

	live, err := kube.CoreV1().Pods(podNS).Get(context.Background(), podName, metav1.GetOptions{})
	assert.NoError(t, err)
	assert.True(t, hasPodFinalizer(live), "precondition: the failed attempt must retain the finalizer")

	got := &outboundCompletion{}
	outboundUpdater(dt, got).deleteOutboundService(serviceName, "corr-2")

	_, success, completionErr := got.result()
	assert.True(t, success, "the retried delete must succeed: %v", completionErr)

	live, err = kube.CoreV1().Pods(podNS).Get(context.Background(), podName, metav1.GetOptions{})
	assert.NoError(t, err)
	assert.False(t, hasPodFinalizer(live),
		"a successful retry must release the finalizer, or the pod stays Terminating forever")
}

// TestRefreshOperationGauges_ReflectsPodDrivenAndAbortedOperations pins that the periodic recompute
// converges on the truth for operations the four event-driven refresh points never see.
//
// Outbound services are created only by pod events, so a gauge refreshed solely from
// AddService/UpdateService/DeleteService/OnServiceCreationComplete never counts the egress fleet.
// The abort path is the mirror: it untracks the operation, so a stale count has nothing left to
// bring it back down and pages forever on an idle cluster.
func TestRefreshOperationGauges_ReflectsPodDrivenAndAbortedOperations(t *testing.T) {
	RegisterMetrics()
	pendingServiceOperations.Reset()

	s, dt := newRetryTimerTestUpdater(t)
	defer s.Stop()

	// A pod-driven outbound operation: created by AddPod, which does not refresh the gauges.
	dt.AddPodWithUID(outboundServiceName("team-egress"), "team/pod", "pod-uid", "10.0.0.1", "10.244.0.5")

	dt.mu.Lock()
	tracked := len(dt.pendingServiceOps)
	dt.mu.Unlock()
	assert.Equal(t, 1, tracked, "the pod must have created an outbound operation")

	s.refreshOperationGauges()
	after, err := testutil.GetGaugeMetricValue(pendingServiceOperations.WithLabelValues("not_started", "outbound"))
	assert.NoError(t, err)
	assert.Equal(t, float64(1), after, "the recompute must count a pod-driven outbound operation")

	// Aborting untracks it; the recompute must drop the count rather than leave a phantom.
	dt.mu.Lock()
	delete(dt.pendingServiceOps, outboundServiceName("team-egress"))
	dt.mu.Unlock()

	s.refreshOperationGauges()
	cleared, err := testutil.GetGaugeMetricValue(pendingServiceOperations.WithLabelValues("not_started", "outbound"))
	assert.NoError(t, err)
	assert.Zero(t, cleared, "an untracked operation must not leave a phantom count")
}

// TestCreateInboundService_StatusUpdateFailureKeepsLoadBalancerLive pins that a failed Kubernetes
// status write does not un-provision a service Azure and NRP have already accepted.
//
// The status write touches only Kubernetes, so failing it leaves the PIP, the LoadBalancer and the
// ServiceGateway registration in place. Recording the registration only after that write would
// demote the operation to StateNotStarted with no LoadBalancer tracked, and isServiceReadyToSync
// then withholds the service's endpoints - leaving a public IP with no backends until the write
// eventually succeeds. The successful write is the control.
func TestCreateInboundService_StatusUpdateFailureKeepsLoadBalancerLive(t *testing.T) {
	const uid = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	serviceName := inboundServiceName(uid)

	run := func(t *testing.T, statusWriteFails bool) *DiffTracker {
		t.Helper()
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		svc := &v1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default", UID: types.UID(uid)},
			Spec: v1.ServiceSpec{
				Type:  v1.ServiceTypeLoadBalancer,
				Ports: []v1.ServicePort{{Port: 80, Protocol: v1.ProtocolTCP}},
			},
		}
		kube := fake.NewSimpleClientset(svc)
		if statusWriteFails {
			kube.PrependReactor("update", "services/status", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("apiserver unavailable")
			})
		}

		m := newOutboundMocks(ctrl)
		mockLB := mock_loadbalancerclient.NewMockInterface(ctrl)
		mockLB.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, notFoundError()).AnyTimes()
		m.factory.EXPECT().GetLoadBalancerClient().Return(mockLB).AnyTimes()

		// PIP and LoadBalancer create succeed, and the ServiceGateway registration succeeds, so the
		// service is genuinely live in Azure before the status write is attempted.
		m.pip.EXPECT().Get(gomock.Any(), "rg", PublicIPName(serviceName), nil).Return(nil, notFoundError()).Times(1)
		m.pip.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(allocateTestPublicIP("20.30.40.50")).AnyTimes()
		mockLB.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(successfulLBWrite).AnyTimes()
		m.sgw.EXPECT().UpdateServices(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil).AnyTimes()

		dt := newTestDiffTracker()
		dt.config = testConfig()
		dt.networkClientFactory = m.factory
		dt.kubeClient = kube

		s := NewServiceUpdater(context.Background(), dt, func(string, bool, error) {}, dt.serviceUpdaterTrigger)
		s.createInboundService(serviceName, makeInboundConfig(80), "corr")
		return dt
	}

	failed := run(t, true)
	failed.mu.Lock()
	liveAfterFailure := failed.NRPResources.LoadBalancers.Has(serviceName)
	readyAfterFailure := failed.isServiceReadyToSync(serviceName, true)
	failed.mu.Unlock()
	assert.True(t, liveAfterFailure,
		"the LoadBalancer is registered in NRP, so a failed Kubernetes status write must not un-track it")
	assert.True(t, readyAfterFailure,
		"its endpoints must still publish, or the public IP serves nothing")

	ok := run(t, false)
	ok.mu.Lock()
	liveAfterSuccess := ok.NRPResources.LoadBalancers.Has(serviceName)
	ok.mu.Unlock()
	assert.True(t, liveAfterSuccess, "control: a successful create tracks the LoadBalancer")
}

// TestDeleteOutboundService_CountsSwallowedDisassociationFailure pins that a delete sub-step which
// fails and is continued past is still counted.
//
// The deletion proceeds deliberately, because the later steps free the resources, and it is recorded
// as a successful delete. Logging that at V(4) left a sustained NRP failure invisible in both metrics
// and production logs while every deleted service kept a stale ServiceGateway association. The
// successful disassociation is the control.
func TestDeleteOutboundService_CountsSwallowedDisassociationFailure(t *testing.T) {
	const serviceName = "egress-uid-natgw"
	cfg := testConfig()

	run := func(t *testing.T, disassociationFails bool) float64 {
		t.Helper()
		RegisterMetrics()
		deleteSubstepFailuresTotal.Reset()

		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		m := newOutboundMocks(ctrl)

		gateway := &armnetwork.NatGateway{
			Name: ptr.To(serviceName), Tags: managedResourceTags(),
			Properties: &armnetwork.NatGatewayPropertiesFormat{
				ServiceGateway: &armnetwork.SubResource{ID: ptr.To(cfg.ServiceGatewayResourceID())},
			},
		}
		var unlinkErr error
		if disassociationFails {
			unlinkErr = errors.New("NRP unavailable")
		}
		m.nat.EXPECT().Get(gomock.Any(), "rg", serviceName, nil).Return(gateway, nil).Times(1)
		m.sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return(nil, nil).Times(1)
		m.nat.EXPECT().CreateOrUpdate(gomock.Any(), "rg", serviceName, gomock.Any()).Return(nil, unlinkErr).Times(1)
		m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil).Times(1)
		m.nat.EXPECT().Delete(gomock.Any(), "rg", serviceName).Return(nil).Times(1)
		m.expectOwnedPublicIPs(serviceName, 1)
		m.pip.EXPECT().Delete(gomock.Any(), "rg", gomock.Any()).Return(nil).Times(2)

		dt := newOutboundDiffTracker(serviceName, m, fake.NewSimpleClientset())
		completion := &outboundCompletion{}
		s := outboundUpdater(dt, completion)
		s.deleteOutboundService(serviceName, "corr")
		called, success, completionErr := completion.result()
		assert.True(t, called)
		assert.True(t, success)
		assert.NoError(t, completionErr)

		got, err := testutil.GetCounterMetricValue(deleteSubstepFailuresTotal.WithLabelValues(deleteStepDisassociateNAT))
		assert.NoError(t, err)
		return got
	}

	assert.Equal(t, float64(1), run(t, true),
		"a swallowed disassociation failure must be counted, or a sustained NRP failure is invisible")
	assert.Zero(t, run(t, false), "control: a successful disassociation counts nothing")
}

const byoNATGatewayRG = "byo-rg"

func byoNATGatewayARMID(name string) string {
	return "/subscriptions/sub/resourceGroups/" + byoNATGatewayRG + "/providers/Microsoft.Network/natGateways/" + name
}

func wantedCalls(wanted bool) int {
	if wanted {
		return 1
	}
	return 0
}

func byoNATGateway(name string) *armnetwork.NatGateway {
	return &armnetwork.NatGateway{
		ID:       ptr.To(byoNATGatewayARMID(name)),
		Name:     ptr.To(name),
		Etag:     ptr.To(`W/"byo-etag"`),
		SKU:      &armnetwork.NatGatewaySKU{Name: ptr.To(armnetwork.NatGatewaySKUNameStandardV2)},
		Location: ptr.To("eastus"),
		Tags:     map[string]*string{"owner": ptr.To("team-a")},
		Zones:    []*string{ptr.To("1")},
		Properties: &armnetwork.NatGatewayPropertiesFormat{
			IdleTimeoutInMinutes: ptr.To[int32](10),
			Nat64:                ptr.To(armnetwork.Nat64StateEnabled),
			SourceVirtualNetwork: &armnetwork.SubResource{ID: ptr.To("/subscriptions/sub/resourceGroups/owner-rg/providers/Microsoft.Network/virtualNetworks/owner-vnet")},
			PublicIPAddresses:    []*armnetwork.SubResource{{ID: ptr.To("pip-v4")}},
			PublicIPAddressesV6:  []*armnetwork.SubResource{{ID: ptr.To("pip-v6")}},
			PublicIPPrefixes:     []*armnetwork.SubResource{{ID: ptr.To("prefix-v4")}},
			PublicIPPrefixesV6:   []*armnetwork.SubResource{{ID: ptr.To("prefix-v6")}},
			ProvisioningState:    ptr.To(armnetwork.ProvisioningStateSucceeded),
		},
	}
}

func byoPod(rawLabel, resourceGroup string) *v1.Pod {
	return egressTestPod("pod", "pod-uid", rawLabel, resourceGroup)
}

func egressTestPod(name string, uid types.UID, identity, resourceGroup string) *v1.Pod {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name, UID: uid},
		Status:     v1.PodStatus{Phase: v1.PodPending},
	}
	if identity != "" {
		pod.Labels = map[string]string{consts.PodLabelServiceEgressGateway: identity}
	}
	if resourceGroup != "" {
		pod.Annotations = map[string]string{consts.PodAnnotationServiceEgressGatewayResourceGroup: resourceGroup}
	}
	return pod
}

func drainEvents(rec *record.FakeRecorder) []string {
	var events []string
	for {
		select {
		case e := <-rec.Events:
			events = append(events, e)
		default:
			return events
		}
	}
}

func TestSetBYONATGatewayID(t *testing.T) {
	dt := newTestDiffTracker()
	identity := outboundServiceName("payments")
	id := byoNATGatewayARMID("payments")
	const contenders = 8
	start := make(chan struct{})
	results := make(chan bool, contenders)
	for i := 0; i < contenders; i++ {
		go func() {
			<-start
			target := id
			if i%2 == 0 {
				target = strings.ToUpper(target)
			}
			results <- dt.setBYONATGatewayID(strings.ToUpper(identity), target)
		}()
	}
	close(start)
	freshRecords := 0
	for i := 0; i < contenders; i++ {
		if <-results {
			freshRecords++
		}
	}
	assert.Equal(t, 1, freshRecords)
	assert.Equal(t, strings.ToLower(id), strings.ToLower(dt.byoNATGatewayID(identity)))
	assert.False(t, dt.setBYONATGatewayID(identity, id))
	assert.False(t, dt.setBYONATGatewayID(strings.ToUpper(identity), ""))
	assert.Empty(t, dt.byoNATGatewayID(identity))
	assert.True(t, dt.setBYONATGatewayID(identity, id))
}

func TestManagedCreationCannotManufacturePublicIPOwnership(t *testing.T) {
	const rawLabel = "payments"
	identity := outboundServiceName(rawLabel)
	for _, tc := range []struct {
		name  string
		tags  map[string]*string
		owned bool
	}{
		{name: "untagged"},
		{name: "unknown marker", tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("other")}},
		{name: "nil marker", tags: map[string]*string{consts.ServiceGatewayManagedTagKey: nil}},
		{name: "empty marker", tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("")}},
		{name: "uppercase marker", tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("TRUE")}},
		{name: "marker with whitespace", tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("true ")}},
		{name: "old identity tag", tags: map[string]*string{"k8s-azure-egress-identity": ptr.To(rawLabel)}},
		{name: "old inbound marker", tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("inbound")}},
		{name: "old outbound marker", tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("outbound")}},
		{name: "false marker", tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("false")}},
		{name: "managed marker", tags: managedResourceTags(), owned: true},
		{name: "owned retry", tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To(consts.ServiceGatewayManagedTagValue), "extra": ptr.To("keep")}, owned: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			m := newOutboundMocks(ctrl)
			m.expectNoDisassociation()
			stored := &armnetwork.PublicIPAddress{Name: ptr.To(PublicIPName(identity)), Etag: ptr.To(`W/"pip-version"`), Tags: tc.tags}
			pipWrites, natWrites, pipDeletes := 0, 0, 0
			m.pip.EXPECT().Get(gomock.Any(), "rg", gomock.Any(), nil).DoAndReturn(
				func(_ context.Context, _, name string, _ *string) (*armnetwork.PublicIPAddress, error) {
					if name != PublicIPName(identity) {
						return nil, notFoundError()
					}
					result := *stored
					return &result, nil
				}).AnyTimes()
			m.pip.EXPECT().CreateOrUpdate(gomock.Any(), "rg", PublicIPName(identity), gomock.Any()).DoAndReturn(
				func(_ context.Context, _, _ string, value armnetwork.PublicIPAddress) (*armnetwork.PublicIPAddress, error) {
					pipWrites++
					stored = &value
					return stored, nil
				}).AnyTimes()
			m.nat.EXPECT().CreateOrUpdate(gomock.Any(), "rg", identity, gomock.Any()).DoAndReturn(
				func(context.Context, string, string, armnetwork.NatGateway) (*armnetwork.NatGateway, error) {
					natWrites++
					return nil, nil
				}).AnyTimes()
			m.nat.EXPECT().Delete(gomock.Any(), "rg", identity).Return(nil).AnyTimes()
			m.pip.EXPECT().Delete(gomock.Any(), "rg", PublicIPName(identity)).DoAndReturn(
				func(context.Context, string, string) error { pipDeletes++; return nil }).AnyTimes()
			m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil).AnyTimes()
			dt := newTestDiffTracker()
			dt.config, dt.networkClientFactory = testConfig(), m.factory
			dt.kubeClient = fake.NewSimpleClientset(byoPod(rawLabel, ""))
			created := &outboundCompletion{}
			outboundUpdater(dt, created).createOutboundService(identity, &OutboundConfig{}, "corr", "ns", "pod")
			_, success, err := created.result()
			assert.Equal(t, tc.owned, success, "%v", err)
			assert.Equal(t, wantedCalls(tc.owned), pipWrites)
			assert.Equal(t, wantedCalls(tc.owned), natWrites)
			assert.Equal(t, tc.tags, stored.Tags, "a managed request must not adopt an existing PIP or discard its tags")
			assert.Equal(t, `W/"pip-version"`, derefString(stored.Etag))
			if !tc.owned {
				assert.True(t, isEgressRejected(err), "%v", err)
			}
			deleted := &outboundCompletion{}
			outboundUpdater(dt, deleted).deleteOutboundService(identity, "corr")
			_, success, err = deleted.result()
			assert.True(t, success, "%v", err)
			assert.Equal(t, wantedCalls(tc.owned), pipDeletes, "only an address already owned before creation may be deleted")
		})
	}
}

func TestServiceUpdaterCleanupManagedOutboundResources(t *testing.T) {
	identity := outboundServiceName("leftover")
	cfg := testConfig()
	boom := errors.New("ARM unavailable")
	owned := &armnetwork.NatGateway{
		Name: ptr.To(identity), Tags: managedResourceTags(), Properties: &armnetwork.NatGatewayPropertiesFormat{},
	}
	missingPIPs := func(m *outboundMocks) {
		for _, name := range OutboundPublicIPNames(identity) {
			m.pip.EXPECT().Get(gomock.Any(), "rg", name, nil).Return(nil, notFoundError()).Times(1)
		}
	}
	for _, tc := range []struct {
		name    string
		setup   func(*outboundMocks)
		wantErr bool
	}{
		{name: "no leftovers require no writes", setup: func(m *outboundMocks) {
			m.expectNoManagedOutboundResources(identity, 1)
		}},
		{name: "foreign NAT and its Public IPs are untouched", setup: func(m *outboundMocks) {
			m.nat.EXPECT().Get(gomock.Any(), "rg", identity, nil).
				Return(&armnetwork.NatGateway{Name: ptr.To(identity)}, nil).Times(1)
		}},
		{name: "NAT used by the default service is untouched", setup: func(m *outboundMocks) {
			m.nat.EXPECT().Get(gomock.Any(), "rg", identity, nil).Return(owned, nil).Times(1)
			m.sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return([]*armnetwork.ServiceGatewayService{{
				Name: ptr.To("default-natgw"), Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{
					IsDefault: ptr.To(true),
					PublicNatGatewayID: ptr.To(fmt.Sprintf(consts.NatGatewayIDTemplate,
						cfg.networkResourceSubscriptionID(), cfg.ResourceGroup, identity)),
				},
			}}, nil).Times(1)
		}},
		{name: "unreadable NAT is retried", wantErr: true, setup: func(m *outboundMocks) {
			m.nat.EXPECT().Get(gomock.Any(), "rg", identity, nil).Return(nil, boom).Times(1)
		}},
		{name: "unknown NAT users are retried", wantErr: true, setup: func(m *outboundMocks) {
			m.nat.EXPECT().Get(gomock.Any(), "rg", identity, nil).Return(owned, nil).Times(1)
			m.sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return(nil, boom).Times(1)
		}},
		{name: "failed disassociation prevents deletion", wantErr: true, setup: func(m *outboundMocks) {
			linked := *owned
			linked.Properties = &armnetwork.NatGatewayPropertiesFormat{
				ServiceGateway: &armnetwork.SubResource{ID: ptr.To(cfg.ServiceGatewayResourceID())},
			}
			m.nat.EXPECT().Get(gomock.Any(), "rg", identity, nil).Return(&linked, nil).Times(1)
			m.sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return(nil, nil).Times(1)
			m.nat.EXPECT().CreateOrUpdate(gomock.Any(), "rg", identity, gomock.Any()).Return(nil, boom).Times(1)
		}},
		{name: "failed NAT deletion remains retryable after Public IP checks", wantErr: true, setup: func(m *outboundMocks) {
			m.nat.EXPECT().Get(gomock.Any(), "rg", identity, nil).Return(owned, nil).Times(1)
			m.sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return(nil, nil).Times(1)
			m.nat.EXPECT().Delete(gomock.Any(), "rg", identity).Return(boom).Times(1)
			missingPIPs(m)
		}},
		{name: "NAT disappears after inspection and its owned Public IPs are still cleaned", setup: func(m *outboundMocks) {
			m.nat.EXPECT().Get(gomock.Any(), "rg", identity, nil).Return(owned, nil).Times(1)
			m.sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return(nil, nil).Times(1)
			m.nat.EXPECT().Delete(gomock.Any(), "rg", identity).Return(notFoundError()).Times(1)
			m.expectOwnedPublicIPs(identity, 1)
			for _, name := range OutboundPublicIPNames(identity) {
				m.pip.EXPECT().Delete(gomock.Any(), "rg", name).Return(nil).Times(1)
			}
		}},
		{name: "failed Public IP read is retried", wantErr: true, setup: func(m *outboundMocks) {
			m.nat.EXPECT().Get(gomock.Any(), "rg", identity, nil).Return(nil, notFoundError()).Times(1)
			m.pip.EXPECT().Get(gomock.Any(), "rg", PublicIPName(identity), nil).Return(nil, boom).Times(1)
			m.pip.EXPECT().Get(gomock.Any(), "rg", PublicIPNameV6(identity), nil).Return(nil, notFoundError()).Times(1)
		}},
		{name: "failed Public IP deletion is retried", wantErr: true, setup: func(m *outboundMocks) {
			m.nat.EXPECT().Get(gomock.Any(), "rg", identity, nil).Return(nil, notFoundError()).Times(1)
			m.pip.EXPECT().Get(gomock.Any(), "rg", PublicIPName(identity), nil).
				Return(&armnetwork.PublicIPAddress{Tags: managedResourceTags(), Etag: ptr.To(`W/"pip"`)}, nil).Times(1)
			m.pip.EXPECT().Get(gomock.Any(), "rg", PublicIPNameV6(identity), nil).Return(nil, notFoundError()).Times(1)
			m.pip.EXPECT().Delete(gomock.Any(), "rg", PublicIPName(identity)).Return(boom).Times(1)
		}},
		{name: "unowned Public IPs are not deleted", setup: func(m *outboundMocks) {
			m.nat.EXPECT().Get(gomock.Any(), "rg", identity, nil).Return(nil, notFoundError()).Times(1)
			for _, name := range OutboundPublicIPNames(identity) {
				m.pip.EXPECT().Get(gomock.Any(), "rg", name, nil).
					Return(&armnetwork.PublicIPAddress{Name: ptr.To(name)}, nil).Times(1)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newOutboundMocks(gomock.NewController(t))
			tc.setup(m)
			dt := newTestDiffTracker()
			dt.config, dt.networkClientFactory = cfg, m.factory
			err := outboundUpdater(dt, &outboundCompletion{}).cleanupManagedOutboundResources(context.Background(), identity, "cleanup")
			if tc.wantErr {
				assert.ErrorIs(t, err, boom)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestServiceUpdaterCreateOutboundService_ManagedToBYORetry(t *testing.T) {
	for _, failure := range []string{"nat-create", "sgw-register", "sgw-register-applied"} {
		for _, mode := range []string{"managed", "byo", "byo-cleanup-retry", "byo-prelinked-delete"} {
			for _, dualStack := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/dual=%t", failure, mode, dualStack), func(t *testing.T) {
					ctx := context.Background()
					config := testConfig()
					raw := "retry-egress"
					identity := outboundServiceName(raw)
					switchToBYO := mode != "managed"
					cleanupFailure := mode == "byo-cleanup-retry" || mode == "byo-prelinked-delete"
					pod := egressTestPod("pod", "pod-uid", raw, "")
					pod.Spec.NodeName = "node"
					pod.Status.HostIP, pod.Status.PodIP = "10.0.0.1", "10.244.0.9"
					pod.Status.HostIPs = []v1.HostIP{{IP: pod.Status.HostIP}}
					pod.Status.PodIPs = []v1.PodIP{{IP: pod.Status.PodIP}}
					if dualStack {
						pod.Status.HostIPs = append(pod.Status.HostIPs, v1.HostIP{IP: "fd00::1"})
						pod.Status.PodIPs = append(pod.Status.PodIPs, v1.PodIP{IP: "fd01::9"})
					}
					kube := fake.NewSimpleClientset(pod)
					m := newOutboundMocks(gomock.NewController(t))
					nats := map[string]*armnetwork.NatGateway{
						byoNATGatewayRG + "/" + raw: byoNATGateway(raw),
					}
					if mode == "byo-prelinked-delete" {
						nats[byoNATGatewayRG+"/"+raw].Properties.ServiceGateway = &armnetwork.SubResource{ID: ptr.To(config.ServiceGatewayResourceID())}
					}
					pips := map[string]*armnetwork.PublicIPAddress{}
					services := map[string]*armnetwork.ServiceGatewayService{}
					injected := false
					cleanupFailures := 0
					deleting := false
					byoLinks := 0
					m.nat.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), nil).DoAndReturn(
						func(_ context.Context, rg, name string, _ *string) (*armnetwork.NatGateway, error) {
							stored := nats[rg+"/"+name]
							if stored == nil {
								return nil, notFoundError()
							}
							result := *stored
							if stored.Properties != nil {
								properties := *stored.Properties
								result.Properties = &properties
							}
							return &result, nil
						}).AnyTimes()
					m.nat.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
						func(_ context.Context, rg, name string, nat armnetwork.NatGateway) (*armnetwork.NatGateway, error) {
							if rg == "rg" && failure == "nat-create" && !injected {
								injected = true
								return nil, errors.New("transient NAT creation failure")
							}
							if rg == byoNATGatewayRG && natGatewayServiceGatewayID(&nat) != "" {
								byoLinks++
								assert.Empty(t, pips, "managed Public IPs must be cleaned before linking BYO")
								assert.NotContains(t, nats, "rg/"+identity, "managed NAT must be cleaned before linking BYO")
							}
							nat.Etag = ptr.To(`W/"nat-version"`)
							nats[rg+"/"+name] = &nat
							return &nat, nil
						}).AnyTimes()
					m.nat.EXPECT().Delete(gomock.Any(), "rg", identity).DoAndReturn(
						func(context.Context, string, string) error {
							if nat := nats["rg/"+identity]; nat != nil {
								assert.Empty(t, natGatewayServiceGatewayID(nat), "unlink the managed NAT before deleting it")
							}
							if service := services[identity]; service != nil {
								assert.NotEqual(t, fmt.Sprintf(consts.NatGatewayIDTemplate, config.networkResourceSubscriptionID(), "rg", identity),
									ptr.Deref(service.Properties.PublicNatGatewayID, ""), "clear the managed registration before deleting its NAT")
							}
							delete(nats, "rg/"+identity)
							return nil
						}).AnyTimes()
					m.pip.EXPECT().Get(gomock.Any(), "rg", gomock.Any(), nil).DoAndReturn(
						func(_ context.Context, _, name string, _ *string) (*armnetwork.PublicIPAddress, error) {
							if pip := pips[name]; pip != nil {
								result := *pip
								return &result, nil
							}
							return nil, notFoundError()
						}).AnyTimes()
					m.pip.EXPECT().CreateOrUpdate(gomock.Any(), "rg", gomock.Any(), gomock.Any()).DoAndReturn(
						func(_ context.Context, _, name string, pip armnetwork.PublicIPAddress) (*armnetwork.PublicIPAddress, error) {
							pip.Etag = ptr.To(`W/"pip-version"`)
							pips[name] = &pip
							return &pip, nil
						}).AnyTimes()
					m.pip.EXPECT().Delete(gomock.Any(), "rg", gomock.Any()).DoAndReturn(
						func(_ context.Context, _, name string) error {
							if cleanupFailure && (cleanupFailures == 0 || mode == "byo-prelinked-delete" && deleting && cleanupFailures == 1) {
								cleanupFailures++
								return errors.New("transient Public IP cleanup failure")
							}
							delete(pips, name)
							return nil
						}).AnyTimes()
					m.sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").DoAndReturn(
						func(context.Context, string, string) ([]*armnetwork.ServiceGatewayService, error) {
							var result []*armnetwork.ServiceGatewayService
							for _, service := range services {
								serviceCopy := *service
								properties := *service.Properties
								serviceCopy.Properties = &properties
								result = append(result, &serviceCopy)
							}
							return result, nil
						}).AnyTimes()
					m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).DoAndReturn(
						func(_ context.Context, _, _ string, request armnetwork.ServiceGatewayUpdateServicesRequest) error {
							failAfterWrite := failure == "sgw-register-applied" && !injected
							if failure == "sgw-register" && !injected {
								injected = true
								return errors.New("transient SGW registration failure")
							}
							for _, entry := range request.ServiceRequests {
								name := ptr.Deref(entry.Service.Name, "")
								if ptr.Deref(entry.IsDelete, false) {
									delete(services, name)
								} else {
									services[name] = entry.Service
								}
							}
							if failAfterWrite {
								injected = true
								return errors.New("registration applied before its response failed")
							}
							return nil
						}).AnyTimes()

					dt := newTestDiffTracker()
					dt.config, dt.kubeClient, dt.networkClientFactory = config, kube, m.factory
					dt.clusterHasIPv6.Store(dualStack)
					updater := outboundUpdater(dt, &outboundCompletion{})
					updater.onComplete = dt.OnServiceCreationComplete
					dt.podInformerAddPod(pod)
					dispatchCreate := func() {
						op := dt.pendingServiceOps[identity]
						op.State = StateCreationInProgress
						snapshot := op.Config
						op.InFlightConfig = &snapshot
						updater.createOutboundService(identity, snapshot.OutboundConfig, "retry", "ns", "pod")
					}
					dispatchCreate()
					assert.True(t, injected)
					assert.Equal(t, StateNotStarted, dt.pendingServiceOps[identity].State)
					assert.Equal(t, 1, dt.pendingServiceOps[identity].RetryCount)
					assert.Empty(t, dt.byoNATGatewayID(identity))
					assert.NotEmpty(t, pips)

					pod, err := kube.CoreV1().Pods("ns").Get(ctx, "pod", metav1.GetOptions{})
					assert.NoError(t, err)
					if switchToBYO {
						pod.Annotations = map[string]string{consts.PodAnnotationServiceEgressGatewayResourceGroup: byoNATGatewayRG}
						_, err = kube.CoreV1().Pods("ns").Update(ctx, pod, metav1.UpdateOptions{})
						assert.NoError(t, err)
					}
					dispatchCreate()
					if cleanupFailure {
						assert.Equal(t, 1, cleanupFailures)
						assert.Equal(t, StateNotStarted, dt.pendingServiceOps[identity].State)
						assert.Equal(t, 2, dt.pendingServiceOps[identity].RetryCount)
						assert.Zero(t, byoLinks, "cleanup failures must prevent a new BYO link")
						assert.NotEmpty(t, pips)
						assert.Equal(t, mode == "byo-prelinked-delete", dt.byoNATGatewayID(identity) != "")
						if mode == "byo-cleanup-retry" {
							dispatchCreate()
						}
					}
					if mode != "byo-prelinked-delete" {
						assert.Equal(t, StateCreated, dt.pendingServiceOps[identity].State)
						if switchToBYO {
							assert.Equal(t, byoNATGatewayARMID(raw), dt.byoNATGatewayID(identity))
							assert.Equal(t, byoNATGatewayARMID(raw), ptr.Deref(services[identity].Properties.PublicNatGatewayID, ""))
						}
						for _, address := range PodEgressAddresses(pod) {
							location, ok := NodeLocationForAddress(PodNodeLocationsByFamily(pod), address)
							assert.True(t, ok)
							dt.NRPResources.Locations[location] = NRPLocation{
								Addresses: map[string]NRPAddress{address: {Services: utilsets.NewString(identity)}},
							}
						}
					}
					now := metav1.Now()
					pod.DeletionTimestamp = &now
					_, err = kube.CoreV1().Pods("ns").Update(ctx, pod, metav1.UpdateOptions{})
					assert.NoError(t, err)
					dt.podInformerRemovePod(pod)
					if mode != "byo-prelinked-delete" {
						assert.Equal(t, StateDeletionPending, dt.pendingServiceOps[identity].State)
						if assert.Contains(t, dt.pendingPodDeletions, "ns/pod") {
							assert.True(t, dt.pendingPodDeletions["ns/pod"].IsLastPod)
						}
						dt.NRPResources.Locations = map[string]NRPLocation{}
						dt.CheckPendingServiceDeletions()
					}
					assert.Equal(t, StateDeletionInProgress, dt.pendingServiceOps[identity].State)
					deleting = true
					updater.deleteOutboundService(identity, "delete")
					if mode == "byo-prelinked-delete" {
						assert.Equal(t, 2, cleanupFailures)
						assert.Contains(t, dt.pendingServiceOps, identity)
						assert.Equal(t, byoNATGatewayARMID(raw), dt.byoNATGatewayID(identity))
						assert.NotEmpty(t, pips, "a failed cleanup must keep its retry obligation")
						updater.deleteOutboundService(identity, "delete-retry")
					}
					assert.NotContains(t, dt.pendingServiceOps, identity)
					assert.Empty(t, dt.pendingPodDeletions)
					assert.Empty(t, dt.byoNATGatewayID(identity))
					assert.Empty(t, services)
					deleted, err := kube.CoreV1().Pods("ns").Get(ctx, "pod", metav1.GetOptions{})
					assert.NoError(t, err)
					assert.False(t, hasPodFinalizer(deleted))
					assert.Contains(t, nats, byoNATGatewayRG+"/"+raw)
					assert.Empty(t, natGatewayServiceGatewayID(nats[byoNATGatewayRG+"/"+raw]))
					assert.Empty(t, pips, "successful deletion must not forget the earlier managed Public IPs")
					assert.NotContains(t, nats, "rg/"+identity, "successful deletion must not forget the earlier managed NAT")
				})
			}
		}
	}
}

func TestServiceUpdaterCreateOutboundService_BYONATGateway(t *testing.T) {
	const egressIdentity = "byo-egress"
	serviceName := outboundServiceName(egressIdentity)
	cfg := testConfig()
	serviceGatewayID := cfg.ServiceGatewayResourceID()
	forbidden := &azcore.ResponseError{StatusCode: http.StatusForbidden}
	boom := errors.New("ARM failure")
	named := byoNATGatewayRG

	for _, tc := range []struct {
		name                string
		annotation          string
		networkSubscription string
		explicitEmpty       bool
		families            []string
		nodeRGExists        bool
		nodeRGForeign       bool
		nodeRGErr           error
		staleSnapshot       bool
		byo                 func() *armnetwork.NatGateway
		byoErr              error
		// noRead: the annotation is rejected before any Azure call.
		noRead       bool
		services     []*armnetwork.ServiceGatewayService
		servicesErr  error
		linkErr      error
		registerErr  error
		wantManaged  bool
		wantLink     bool
		wantRegister bool
		wantSuccess  bool
		wantRecorded bool
		checkOrder   bool
		wantEvent    string
		wantErrText  string

		wantEventTexts []string
	}{
		{name: "without the annotation its own cluster resource group NAT Gateway is reused", nodeRGExists: true, wantManaged: true, wantSuccess: true},
		{name: "without the annotation a managed NAT Gateway is created and nothing else is read", wantManaged: true, wantSuccess: true},
		{name: "a removed unmanaged gateway no longer blocks managed creation", staleSnapshot: true, wantManaged: true, wantSuccess: true},
		{name: "without the annotation a transient cluster resource group lookup error is retried without an event", nodeRGErr: boom},
		{name: "without the annotation a cluster resource group NAT Gateway not created by this controller is rejected", nodeRGForeign: true,
			wantEvent: egressNATGatewayRejectedReason},
		{name: "links and registers the annotated NAT Gateway", annotation: named, wantRecorded: true, checkOrder: true, byo: func() *armnetwork.NatGateway { return byoNATGateway(egressIdentity) },
			wantLink: true, wantRegister: true, wantSuccess: true, wantEvent: egressNATGatewayLinkedReason},
		{name: "selection uses the configured network subscription", annotation: named, networkSubscription: "network-sub",
			byo: func() *armnetwork.NatGateway {
				n := byoNATGateway(egressIdentity)
				n.ID = ptr.To(fmt.Sprintf(consts.NatGatewayIDTemplate, "network-sub", byoNATGatewayRG, egressIdentity))
				return n
			},
			wantRecorded: true, wantLink: true, wantRegister: true, wantSuccess: true, wantEvent: egressNATGatewayLinkedReason},
		{name: "an unrelated node resource group name does not block explicit BYO", annotation: named, staleSnapshot: true,
			wantRecorded: true, byo: func() *armnetwork.NatGateway { return byoNATGateway(egressIdentity) },
			wantLink: true, wantRegister: true, wantSuccess: true, wantEvent: egressNATGatewayLinkedReason},
		{name: "whitespace around the annotation, as a YAML block scalar leaves it, is ignored", annotation: " " + named + "\n", wantRecorded: true,
			byo:      func() *armnetwork.NatGateway { return byoNATGateway(egressIdentity) },
			wantLink: true, wantRegister: true, wantSuccess: true, wantEvent: egressNATGatewayLinkedReason},
		{name: "a fresh claim reasserts an already linked gateway", annotation: named, wantRecorded: true, byo: func() *armnetwork.NatGateway {
			n := byoNATGateway(egressIdentity)
			n.Properties.ServiceGateway = &armnetwork.SubResource{ID: ptr.To(strings.ToUpper(serviceGatewayID))}
			return n
		}, wantLink: true, wantRegister: true, wantSuccess: true, wantEvent: egressNATGatewayLinkedReason},
		{name: "linked gateway that is not Succeeded is written again", annotation: named, wantRecorded: true, byo: func() *armnetwork.NatGateway {
			n := byoNATGateway(egressIdentity)
			n.Properties.ServiceGateway = &armnetwork.SubResource{ID: ptr.To(serviceGatewayID)}
			n.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateFailed)
			return n
		}, wantLink: true, wantRegister: true, wantSuccess: true, wantEvent: egressNATGatewayLinkedReason},
		{name: "a missing same-named gateway is rejected without alternate lookup or managed fallback", annotation: named, byoErr: notFoundError(),
			wantEvent: egressNATGatewayRejectedReason, wantEventTexts: []string{`NAT Gateway "byo-egress" not found in resource group "byo-rg"`}},
		{name: "an annotated NAT Gateway that cannot be read is rejected, never replaced by a managed one", annotation: named, byoErr: forbidden,
			wantEvent: egressNATGatewayRejectedReason, wantEventTexts: []string{`Egress identity "byo-egress-natgw" cannot be used`, "access denied when reading"}},
		{name: "a transient read failure of the annotated NAT Gateway is retried without an event", annotation: named, byoErr: boom},
		{name: "an explicitly empty resource group does not select managed egress", explicitEmpty: true, noRead: true,
			wantEvent: egressNATGatewayRejectedReason, wantEventTexts: []string{"valid Azure resource group name"}},
		{name: "whitespace-only resource group is rejected", annotation: " \n", noRead: true,
			wantEvent: egressNATGatewayRejectedReason, wantEventTexts: []string{"valid Azure resource group name"}},
		{name: "a full ID is not a resource group name", annotation: byoNATGatewayARMID(egressIdentity), noRead: true,
			wantEvent: egressNATGatewayRejectedReason, wantEventTexts: []string{"valid Azure resource group name"}},
		{name: "the node resource group is rejected case-insensitively", annotation: "RG", noRead: true,
			wantEvent: egressNATGatewayRejectedReason, wantEventTexts: []string{"is the cluster resource group"}},
		{name: "wrong SKU is rejected, also while the Service Gateway services cannot be read", annotation: named, byo: func() *armnetwork.NatGateway {
			n := byoNATGateway(egressIdentity)
			n.SKU.Name = ptr.To(armnetwork.NatGatewaySKUNameStandard)
			return n
		}, servicesErr: boom, wantEvent: egressNATGatewayRejectedReason},
		{name: "gateway linked to another Service Gateway is rejected", annotation: named, byo: func() *armnetwork.NatGateway {
			n := byoNATGateway(egressIdentity)
			n.Properties.ServiceGateway = &armnetwork.SubResource{ID: ptr.To("/subscriptions/sub/resourceGroups/other/providers/Microsoft.Network/serviceGateways/sgw")}
			return n
		}, wantEvent: egressNATGatewayRejectedReason},
		{name: "a gateway without IPv6 addresses is linked on a dual-stack cluster, its owner adds them", annotation: named, wantRecorded: true,
			families: []string{"IPv4", "IPv6"}, byo: func() *armnetwork.NatGateway {
				n := byoNATGateway(egressIdentity)
				n.Properties.PublicIPAddressesV6, n.Properties.PublicIPPrefixesV6 = nil, nil
				return n
			}, wantLink: true, wantRegister: true, wantSuccess: true, wantEvent: egressNATGatewayLinkedReason},
		{name: "a gateway without addresses is linked, its owner adds them", annotation: named, wantRecorded: true, byo: func() *armnetwork.NatGateway {
			n := byoNATGateway(egressIdentity)
			n.Properties.PublicIPAddresses, n.Properties.PublicIPAddressesV6 = nil, nil
			n.Properties.PublicIPPrefixes, n.Properties.PublicIPPrefixesV6 = nil, nil
			return n
		}, wantLink: true, wantRegister: true, wantSuccess: true, wantEvent: egressNATGatewayLinkedReason},
		{name: "default outbound gateway is rejected", annotation: named, byo: func() *armnetwork.NatGateway { return byoNATGateway(egressIdentity) },
			services: []*armnetwork.ServiceGatewayService{{Name: ptr.To("default-natgw"), Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{
				IsDefault: ptr.To(true), PublicNatGatewayID: ptr.To(strings.ToLower(byoNATGatewayARMID(egressIdentity)))}}},
			wantEvent: egressNATGatewayRejectedReason},
		{name: "a prelinked default outbound gateway is rejected but remains recorded for cleanup", annotation: named, wantRecorded: true,
			byo: func() *armnetwork.NatGateway {
				n := byoNATGateway(egressIdentity)
				n.Properties.ServiceGateway = &armnetwork.SubResource{ID: ptr.To(serviceGatewayID)}
				return n
			},
			services: []*armnetwork.ServiceGatewayService{{Name: ptr.To("default-natgw"), Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{
				IsDefault: ptr.To(true), PublicNatGatewayID: ptr.To(byoNATGatewayARMID(egressIdentity))}}},
			wantEvent: egressNATGatewayRejectedReason},
		{name: "an invalid response ID is rejected without writes", annotation: named, byo: func() *armnetwork.NatGateway {
			n := byoNATGateway(egressIdentity)
			n.ID = ptr.To("not-an-arm-id")
			n.Name = ptr.To("wrong-response-name")
			return n
		}, wantErrText: "parsing NAT Gateway ID"},
		{name: "a missing response ID is rejected without writes", annotation: named, byo: func() *armnetwork.NatGateway {
			n := byoNATGateway(egressIdentity)
			n.ID = nil
			return n
		}, wantErrText: "parsing NAT Gateway ID"},
		{name: "an empty successful response never falls back to managed creation", annotation: named,
			byo: func() *armnetwork.NatGateway { return &armnetwork.NatGateway{} }, wantErrText: "parsing NAT Gateway ID"},
		{name: "its own earlier registration does not block a retry", annotation: named, wantRecorded: true, byo: func() *armnetwork.NatGateway { return byoNATGateway(egressIdentity) },
			services: []*armnetwork.ServiceGatewayService{{Name: ptr.To(serviceName), Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{PublicNatGatewayID: ptr.To(byoNATGatewayARMID(egressIdentity))}}},
			wantLink: true, wantRegister: true, wantSuccess: true, wantEvent: egressNATGatewayLinkedReason},
		{name: "a transient link failure is retried without an event", annotation: named, wantRecorded: true, checkOrder: true, byo: func() *armnetwork.NatGateway { return byoNATGateway(egressIdentity) },
			linkErr: boom, wantLink: true},
		{name: "unreadable Service Gateway services are retried, nothing linked", annotation: named, byo: func() *armnetwork.NatGateway { return byoNATGateway(egressIdentity) },
			servicesErr: boom},
		{name: "a throttled read of the annotated NAT Gateway is retried without an event", annotation: named,
			byoErr: &azcore.ResponseError{StatusCode: http.StatusTooManyRequests}},
		{name: "a gateway already linked here that cannot be used is rejected and stays recorded for the unlink", annotation: named,
			wantRecorded: true, byo: func() *armnetwork.NatGateway {
				n := byoNATGateway(egressIdentity)
				n.SKU.Name = ptr.To(armnetwork.NatGatewaySKUNameStandard)
				n.Properties.ServiceGateway = &armnetwork.SubResource{ID: ptr.To(serviceGatewayID)}
				return n
			}, wantEvent: egressNATGatewayRejectedReason},
		{name: "a gateway already linked here stays recorded for the unlink when the Service Gateway services cannot be read", annotation: named,
			wantRecorded: true, byo: func() *armnetwork.NatGateway {
				n := byoNATGateway(egressIdentity)
				n.Properties.ServiceGateway = &armnetwork.SubResource{ID: ptr.To(serviceGatewayID)}
				return n
			}, servicesErr: boom},
		{name: "a link denied by Azure is rejected and forgotten, so the annotation is read again", annotation: named,
			byo: func() *armnetwork.NatGateway { return byoNATGateway(egressIdentity) }, linkErr: forbidden, wantLink: true, wantEvent: egressNATGatewayRejectedReason,
			wantEventTexts: []string{`Egress identity "byo-egress-natgw" cannot use NAT Gateway`, "access denied when linking"}},
		{name: "a link refused with another 4xx is rejected with Azure's error code and forgotten", annotation: named,
			byo:     func() *armnetwork.NatGateway { return byoNATGateway(egressIdentity) },
			linkErr: &azcore.ResponseError{StatusCode: http.StatusBadRequest, ErrorCode: "InvalidNatGatewayReference"}, wantLink: true,
			wantEvent: egressNATGatewayRejectedReason, wantEventTexts: []string{"Azure refused to link it to the Service Gateway (HTTP 400 InvalidNatGatewayReference)"}},
		{name: "a refused link of a gateway already linked here keeps it recorded for the unlink", annotation: named, wantRecorded: true,
			byo: func() *armnetwork.NatGateway {
				n := byoNATGateway(egressIdentity)
				n.Properties.ServiceGateway = &armnetwork.SubResource{ID: ptr.To(serviceGatewayID)}
				n.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateFailed)
				return n
			}, linkErr: forbidden, wantLink: true, wantEvent: egressNATGatewayRejectedReason},
		{name: "a link timeout is retried without an event and stays recorded", annotation: named, wantRecorded: true,
			byo:     func() *armnetwork.NatGateway { return byoNATGateway(egressIdentity) },
			linkErr: &azcore.ResponseError{StatusCode: http.StatusRequestTimeout}, wantLink: true},
		{name: "a conflicting operation on the link is retried without an event and stays recorded", annotation: named, wantRecorded: true,
			byo:     func() *armnetwork.NatGateway { return byoNATGateway(egressIdentity) },
			linkErr: &azcore.ResponseError{StatusCode: http.StatusConflict, ErrorCode: "AnotherOperationInProgress"}, wantLink: true},
		{name: "a stale first link is retried without an event or ownership record", annotation: named, checkOrder: true,
			byo:     func() *armnetwork.NatGateway { return byoNATGateway(egressIdentity) },
			linkErr: &azcore.ResponseError{StatusCode: http.StatusPreconditionFailed, ErrorCode: "PreconditionFailed"}, wantLink: true},
		{name: "a gateway without an ETag is retried without writing or recording a new link", annotation: named, checkOrder: true,
			byo: func() *armnetwork.NatGateway {
				n := byoNATGateway(egressIdentity)
				n.Etag = nil
				return n
			}},
		{name: "a link answered 404, its resource group gone, is rejected and forgotten", annotation: named,
			byo:     func() *armnetwork.NatGateway { return byoNATGateway(egressIdentity) },
			linkErr: &azcore.ResponseError{StatusCode: http.StatusNotFound, ErrorCode: "ResourceGroupNotFound"}, wantLink: true,
			wantEvent: egressNATGatewayRejectedReason, wantEventTexts: []string{"(HTTP 404 ResourceGroupNotFound)"}},
		{name: "a link blocked by a resource lock is rejected and forgotten", annotation: named,
			byo:     func() *armnetwork.NatGateway { return byoNATGateway(egressIdentity) },
			linkErr: &azcore.ResponseError{StatusCode: http.StatusConflict, ErrorCode: "ScopeLocked"}, wantLink: true,
			wantEvent: egressNATGatewayRejectedReason, wantEventTexts: []string{"Azure refused to link it to the Service Gateway (HTTP 409 ScopeLocked)"}},
		{name: "a throttled link is retried without an event and stays recorded", annotation: named, wantRecorded: true,
			byo:     func() *armnetwork.NatGateway { return byoNATGateway(egressIdentity) },
			linkErr: &azcore.ResponseError{StatusCode: http.StatusTooManyRequests}, wantLink: true},
		{name: "a server error on the link is retried without an event and stays recorded, as the write may have been applied", annotation: named,
			wantRecorded: true, byo: func() *armnetwork.NatGateway { return byoNATGateway(egressIdentity) },
			linkErr: &azcore.ResponseError{StatusCode: http.StatusInternalServerError, ErrorCode: "InternalServerError"}, wantLink: true},
		{name: "a gateway read without its properties is rejected, nothing written", annotation: named, byo: func() *armnetwork.NatGateway {
			n := byoNATGateway(egressIdentity)
			n.Properties = nil
			return n
		}, wantEvent: egressNATGatewayRejectedReason, wantEventTexts: []string{"was read without its properties"}},
		{name: "registration failure is retried", annotation: named, wantRecorded: true, checkOrder: true, byo: func() *armnetwork.NatGateway { return byoNATGateway(egressIdentity) },
			wantLink: true, registerErr: boom, wantRegister: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			config := cfg
			config.NetworkResourceSubscriptionID = tc.networkSubscription
			expectedID := fmt.Sprintf(consts.NatGatewayIDTemplate, config.networkResourceSubscriptionID(), byoNATGatewayRG, egressIdentity)
			m := newOutboundMocks(ctrl)
			var operationCtx context.Context
			if tc.annotation != "" {
				m.expectNoManagedOutboundResources(serviceName, wantedCalls(tc.wantLink))
			}
			switch {
			case tc.noRead:
			case tc.annotation == "" && tc.nodeRGExists:
				m.nat.EXPECT().Get(gomock.Any(), "rg", serviceName, gomock.Any()).Return(&armnetwork.NatGateway{Name: ptr.To(serviceName), Tags: managedResourceTags()}, nil).Times(1)
			case tc.annotation == "" && tc.nodeRGErr != nil:
				m.nat.EXPECT().Get(gomock.Any(), "rg", serviceName, gomock.Any()).Return(nil, tc.nodeRGErr).Times(1)
			case tc.annotation == "" && tc.nodeRGForeign:
				m.nat.EXPECT().Get(gomock.Any(), "rg", serviceName, gomock.Any()).Return(&armnetwork.NatGateway{Name: ptr.To(serviceName)}, nil).Times(1)
			case tc.annotation == "":
				m.nat.EXPECT().Get(gomock.Any(), "rg", serviceName, gomock.Any()).Return(nil, notFoundError()).Times(1)
			case !tc.noRead:
				var gateway *armnetwork.NatGateway
				if tc.byo != nil {
					gateway = tc.byo()
				}
				m.nat.EXPECT().Get(gomock.Any(), byoNATGatewayRG, egressIdentity, gomock.Any()).
					DoAndReturn(func(ctx context.Context, _, _ string, _ *string) (*armnetwork.NatGateway, error) {
						operationCtx = ctx
						return gateway, tc.byoErr
					}).Times(1)
			}
			servicesReads := 0
			m.sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").DoAndReturn(func(context.Context, string, string) ([]*armnetwork.ServiceGatewayService, error) {
				servicesReads++
				return tc.services, tc.servicesErr
			}).MaxTimes(1)

			linkCalls := 0
			m.nat.EXPECT().CreateOrUpdate(gomock.Any(), byoNATGatewayRG, egressIdentity, gomock.Any()).
				DoAndReturn(func(_ context.Context, _, _ string, n armnetwork.NatGateway) (*armnetwork.NatGateway, error) {
					linkCalls++
					want := tc.byo()
					want.ID = ptr.To(expectedID)
					want.Name = ptr.To(egressIdentity)
					want.Properties.ServiceGateway = &armnetwork.SubResource{ID: ptr.To(config.ServiceGatewayResourceID())}
					assert.Equal(t, *want, n, "only the link may change on the owner's NAT Gateway")
					return &n, initialNATPutError(tc.linkErr)
				}).AnyTimes()
			registered := 0
			var registrationCall *gomock.Call
			if tc.wantManaged {
				m.pip.EXPECT().Get(gomock.Any(), "rg", PublicIPName(serviceName), nil).Return(nil, notFoundError()).Times(1)
				m.pip.EXPECT().CreateOrUpdate(gomock.Any(), "rg", PublicIPName(serviceName), gomock.Any()).
					Return(&armnetwork.PublicIPAddress{Name: ptr.To(PublicIPName(serviceName))}, nil).Times(1)
				m.nat.EXPECT().CreateOrUpdate(gomock.Any(), "rg", serviceName, gomock.Any()).Return(nil, nil).Times(1)
				registrationCall = m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil).Times(1)
			} else {
				registrationCall = m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).
					DoAndReturn(func(_ context.Context, _, _ string, req armnetwork.ServiceGatewayUpdateServicesRequest) error {
						registered++
						assert.Equal(t, serviceName, derefString(req.ServiceRequests[0].Service.Name))
						assert.Equal(t, expectedID, derefString(req.ServiceRequests[0].Service.Properties.PublicNatGatewayID))
						return tc.registerErr
					}).AnyTimes()
			}

			dt := newTestDiffTracker()
			dt.config = config
			dt.networkClientFactory = m.factory
			pod := byoPod(egressIdentity, tc.annotation)
			if tc.explicitEmpty {
				pod.Annotations = map[string]string{consts.PodAnnotationServiceEgressGatewayResourceGroup: ""}
			}
			dt.kubeClient = fake.NewSimpleClientset(pod)
			if tc.staleSnapshot {
				dt.NRPResources.UnmanagedNATGateways = utilsets.NewString(serviceName)
			}
			rec := &captureRecorder{FakeRecorder: *record.NewFakeRecorder(10)}
			dt.eventRecorder = rec
			got := &outboundCompletion{}
			updater := outboundUpdater(dt, got)
			if tc.checkOrder {
				defer assertOutboundCreationOrder(t, updater, serviceName, &operationCtx, &rec.FakeRecorder, true)()
				registrationCall.Do(func(context.Context, string, string, armnetwork.ServiceGatewayUpdateServicesRequest) {
					assertOutboundRegistrationOrder(t, dt, serviceName)
				})
			}
			updater.createOutboundService(serviceName, &OutboundConfig{IPFamilies: tc.families}, "corr", "ns", "pod")
			for _, object := range rec.objects {
				assert.Equal(t, types.UID("pod-uid"), object.(*v1.Pod).UID, "events must be recorded on the pod whose annotation decided")
			}

			called, success, err := got.result()
			assert.True(t, called)
			assert.Equal(t, tc.wantSuccess, success, "completion error: %v", err)
			if tc.wantSuccess {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
				assert.False(t, isTerminalError(err), "a failed attempt must be retried, so a fixed annotation is used: %v", err)
				assert.Equal(t, tc.wantEvent == egressNATGatewayRejectedReason, isEgressRejected(err),
					"only BYO admission rejections are classified as egressRejectedError: %v", err)
			}
			if tc.wantErrText != "" {
				assert.ErrorContains(t, err, tc.wantErrText)
			}
			assert.Equal(t, tc.wantSuccess, dt.NRPResources.NATGateways.Has(serviceName))
			assert.Equal(t, wantedCalls(tc.wantLink), linkCalls, "link writes")
			if tc.noRead || tc.byoErr != nil {
				assert.Zero(t, servicesReads, "the Service Gateway is read only for a NAT Gateway that was read")
			}
			if !tc.wantManaged {
				assert.Equal(t, wantedCalls(tc.wantRegister), registered, "registrations")
			}
			if tc.wantRecorded {
				assert.Equal(t, expectedID, dt.byoNATGatewayID(serviceName), "a linked gateway must be recorded so a delete unlinks it")
			} else {
				assert.Empty(t, dt.byoNATGatewayID(serviceName), "a gateway that was never linked must not be unlinked on delete")
			}
			events := drainEvents(&rec.FakeRecorder)
			if tc.wantEvent == "" {
				assert.Empty(t, events)
			} else if assert.Len(t, events, 1) {
				assert.Contains(t, events[0], tc.wantEvent)
				for _, text := range tc.wantEventTexts {
					assert.Contains(t, events[0], text)
				}
				wantType := v1.EventTypeWarning
				if tc.wantEvent != egressNATGatewayRejectedReason {
					wantType = v1.EventTypeNormal
				}
				assert.True(t, strings.HasPrefix(events[0], wantType), "event %q should be %s", events[0], wantType)
			}
		})
	}
}

func TestServiceUpdaterCreateOutboundService_KeepsLinkedBYONATGateway(t *testing.T) {
	const egressIdentity = "byo-linked"
	serviceName := outboundServiceName(egressIdentity)
	forbidden := &azcore.ResponseError{StatusCode: http.StatusForbidden}
	cfg := testConfig()
	linkedHere := func() *armnetwork.NatGateway {
		n := byoNATGateway(egressIdentity)
		n.Properties.ServiceGateway = &armnetwork.SubResource{ID: ptr.To(cfg.ServiceGatewayResourceID())}
		return n
	}

	recorded := byoNATGatewayARMID(egressIdentity)
	gone := func() (*armnetwork.NatGateway, error) { return nil, notFoundError() }

	for _, tc := range []struct {
		name     string
		linked   func() (*armnetwork.NatGateway, error)
		services []*armnetwork.ServiceGatewayService
		// Read the current annotation only after the recorded gateway is gone.
		resourceGroup string
		namedErr      error
		readsNamed    bool
		wantManaged   bool
		wantSuccess   bool
		wantRecord    string
		wantRejected  bool
	}{
		{name: "reuses the linked gateway without resolving again", linked: func() (*armnetwork.NatGateway, error) { return linkedHere(), nil },
			resourceGroup: "other-rg", wantSuccess: true, wantRecord: recorded},
		{name: "missing properties do not erase the recorded gateway", linked: func() (*armnetwork.NatGateway, error) {
			n := linkedHere()
			n.Properties = nil
			return n, nil
		}, wantRecord: recorded, wantRejected: true},
		{name: "missing response ID does not erase the recorded gateway", linked: func() (*armnetwork.NatGateway, error) {
			n := linkedHere()
			n.ID = nil
			return n, nil
		}, wantRecord: recorded},
		{name: "an empty successful read retains the recorded gateway", linked: func() (*armnetwork.NatGateway, error) {
			return &armnetwork.NatGateway{}, nil
		}, wantRecord: recorded},
		{name: "a gateway its owner deleted is forgotten and pods without the annotation get a managed one", linked: gone,
			wantManaged: true, wantSuccess: true},
		{name: "a gateway its owner deleted is forgotten and the gateway the pods name now is used", linked: gone,
			resourceGroup: "replacement-rg", readsNamed: true, wantSuccess: true,
			wantRecord: fmt.Sprintf(consts.NatGatewayIDTemplate, "sub", "replacement-rg", egressIdentity)},
		{name: "a gateway its owner deleted is forgotten, and a missing gateway the pods name is rejected, never replaced by a managed one",
			linked: gone, resourceGroup: "missing-rg", namedErr: notFoundError(), readsNamed: true, wantRejected: true},
		{name: "a recorded gateway now used by another service is rejected but stays recorded for the unlink",
			linked: func() (*armnetwork.NatGateway, error) { return linkedHere(), nil },
			services: []*armnetwork.ServiceGatewayService{{Name: ptr.To("other-natgw"), Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{
				PublicNatGatewayID: ptr.To(byoNATGatewayARMID(egressIdentity))}}},
			wantRecord: recorded, wantRejected: true},
		{name: "an unusable recorded gateway that carries no link of ours is rejected and forgotten", linked: func() (*armnetwork.NatGateway, error) {
			n := byoNATGateway(egressIdentity)
			n.SKU.Name = ptr.To(armnetwork.NatGatewaySKUNameStandard)
			return n, nil
		}, wantRejected: true},
		{name: "a recorded gateway its owner linked to another Service Gateway is rejected and forgotten", linked: func() (*armnetwork.NatGateway, error) {
			n := byoNATGateway(egressIdentity)
			n.Properties.ServiceGateway = &armnetwork.SubResource{ID: ptr.To("/subscriptions/sub/resourceGroups/other-rg/providers/Microsoft.Network/serviceGateways/other")}
			return n, nil
		}, wantRejected: true},
		{name: "an unreadable recorded gateway is rejected, stays recorded, and is never replaced by a managed one",
			linked: func() (*armnetwork.NatGateway, error) { return nil, forbidden }, wantRecord: recorded, wantRejected: true},
		{name: "a recorded gateway that cannot be read for now is retried and stays recorded",
			linked: func() (*armnetwork.NatGateway, error) {
				return nil, &azcore.ResponseError{StatusCode: http.StatusInternalServerError, ErrorCode: "InternalServerError"}
			}, wantRecord: recorded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			m := newOutboundMocks(ctrl)
			linked, linkedErr := tc.linked()
			m.nat.EXPECT().Get(gomock.Any(), byoNATGatewayRG, egressIdentity, gomock.Any()).Return(linked, linkedErr).Times(1)
			m.sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return(tc.services, nil).AnyTimes()
			if tc.wantSuccess && !tc.wantManaged {
				m.expectNoManagedOutboundResources(serviceName, 1)
			}
			// The recorded gateway stays selected, but creation still requires a successful reassertion.
			if tc.wantSuccess && !tc.wantManaged && !tc.readsNamed {
				m.nat.EXPECT().CreateOrUpdate(gomock.Any(), byoNATGatewayRG, egressIdentity, gomock.Any()).Return(nil, nil).Times(1)
			}
			if tc.readsNamed {
				var named *armnetwork.NatGateway
				if tc.namedErr == nil {
					named = byoNATGateway(egressIdentity)
					named.ID = ptr.To(fmt.Sprintf(consts.NatGatewayIDTemplate, cfg.networkResourceSubscriptionID(), tc.resourceGroup, egressIdentity))
				}
				m.nat.EXPECT().Get(gomock.Any(), tc.resourceGroup, egressIdentity, gomock.Any()).Return(named, tc.namedErr).Times(1)
				m.nat.EXPECT().CreateOrUpdate(gomock.Any(), tc.resourceGroup, egressIdentity, gomock.Any()).Return(nil, nil).Times(wantedCalls(tc.namedErr == nil))
			}
			if tc.wantManaged {
				m.nat.EXPECT().Get(gomock.Any(), "rg", serviceName, gomock.Any()).Return(nil, notFoundError()).Times(1)
				m.pip.EXPECT().Get(gomock.Any(), "rg", PublicIPName(serviceName), nil).Return(nil, notFoundError()).Times(1)
				m.pip.EXPECT().CreateOrUpdate(gomock.Any(), "rg", PublicIPName(serviceName), gomock.Any()).Return(&armnetwork.PublicIPAddress{}, nil).Times(1)
				m.nat.EXPECT().CreateOrUpdate(gomock.Any(), "rg", serviceName, gomock.Any()).Return(nil, nil).Times(1)
			}
			m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil).AnyTimes()

			dt := newTestDiffTracker()
			dt.config = testConfig()
			dt.networkClientFactory = m.factory
			dt.kubeClient = fake.NewSimpleClientset(byoPod(egressIdentity, tc.resourceGroup))
			rec := &captureRecorder{FakeRecorder: *record.NewFakeRecorder(10)}
			dt.eventRecorder = rec
			dt.setBYONATGatewayID(serviceName, recorded)
			got := &outboundCompletion{}
			outboundUpdater(dt, got).createOutboundService(serviceName, &OutboundConfig{}, "corr", "ns", "pod")

			_, success, err := got.result()
			assert.Equal(t, tc.wantSuccess, success, "completion error: %v", err)
			if tc.wantSuccess {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
			assert.Equal(t, tc.wantRejected, isEgressRejected(err), "%v", err)
			assert.Equal(t, tc.wantRecord, dt.byoNATGatewayID(serviceName))
			events := drainEvents(&rec.FakeRecorder)
			switch {
			case tc.wantRejected:
				if assert.Len(t, events, 1) {
					assert.Contains(t, events[0], egressNATGatewayRejectedReason)
				}
			case tc.wantSuccess && !tc.wantManaged:
				if assert.Len(t, events, 1) {
					assert.Contains(t, events[0], egressNATGatewayLinkedReason)
				}
			default:
				assert.Empty(t, events)
			}
			for _, object := range rec.objects {
				assert.Equal(t, types.UID("pod-uid"), object.(*v1.Pod).UID, "the identity's events go to its member pod")
			}
		})
	}
}

func TestBYOCreationCoexistsWithRecoveredInboundIdentity(t *testing.T) {
	for _, rawIdentity := range []string{"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "payments-lb", "payments-natgw", "default-natgw"} {
		for _, source := range []string{"NRP", "Kubernetes"} {
			t.Run(rawIdentity+"/"+source, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()
				m := newOutboundMocks(ctrl)
				dt := newTestDiffTracker()
				dt.config, dt.networkClientFactory = testConfig(), m.factory
				inboundName := inboundServiceName(rawIdentity)
				outboundName := outboundServiceName(rawIdentity)
				m.expectNoManagedOutboundResources(outboundName, 2)
				dt.kubeClient = fake.NewSimpleClientset(byoPod(rawIdentity, byoNATGatewayRG))
				inboundOp := &ServiceOperationState{
					ServiceName: inboundName, Config: NewInboundServiceConfig(inboundName, makeInboundConfig(80)), State: StateCreated,
				}
				dt.pendingServiceOps[inboundName] = inboundOp
				if source == "NRP" {
					dt.NRPResources.LoadBalancers.Insert(inboundName)
				} else {
					dt.K8sResources.Services.Insert(inboundName)
				}
				gateway := byoNATGateway(rawIdentity)
				m.nat.EXPECT().Get(gomock.Any(), byoNATGatewayRG, rawIdentity, gomock.Any()).
					DoAndReturn(func(context.Context, string, string, *string) (*armnetwork.NatGateway, error) {
						return gateway, nil
					}).Times(2)
				m.nat.EXPECT().CreateOrUpdate(gomock.Any(), byoNATGatewayRG, rawIdentity, gomock.Any()).
					DoAndReturn(func(_ context.Context, _, _ string, value armnetwork.NatGateway) (*armnetwork.NatGateway, error) {
						gateway = &value
						return gateway, nil
					}).Times(2)
				m.sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return(nil, nil).AnyTimes()
				m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).
					DoAndReturn(func(_ context.Context, _, _ string, request armnetwork.ServiceGatewayUpdateServicesRequest) error {
						assert.Equal(t, outboundName, derefString(request.ServiceRequests[0].Service.Name))
						return nil
					}).Times(2)
				result := &outboundCompletion{}
				outboundUpdater(dt, result).createOutboundService(outboundName, &OutboundConfig{}, "corr", "ns", "pod")
				called, success, err := result.result()
				assert.True(t, called)
				assert.True(t, success, "%v", err)
				assert.NoError(t, err)
				assert.Equal(t, byoNATGatewayARMID(rawIdentity), dt.byoNATGatewayID(outboundName))
				assert.True(t, dt.NRPResources.NATGateways.Has(outboundName))
				assert.NotEqual(t, inboundName, outboundName)
				assert.Same(t, inboundOp, dt.pendingServiceOps[inboundName])

				dt.pendingServiceOps[outboundName] = &ServiceOperationState{
					ServiceName: outboundName, Config: NewOutboundServiceConfig(outboundName, nil), State: StateDeletionInProgress,
				}
				outboundUpdater(dt, result).deleteOutboundService(outboundName, "corr-delete")
				_, success, err = result.result()
				assert.True(t, success, "%v", err)
				assert.NoError(t, err)
				dt.OnServiceCreationComplete(outboundName, success, err)
				assert.Empty(t, dt.byoNATGatewayID(outboundName))
				assert.False(t, dt.NRPResources.NATGateways.Has(outboundName))
				assert.Same(t, inboundOp, dt.pendingServiceOps[inboundName])
				assert.Equal(t, StateCreated, inboundOp.State)
				assert.Equal(t, source == "NRP", dt.NRPResources.LoadBalancers.Has(inboundName))
				assert.Equal(t, source == "Kubernetes", dt.K8sResources.Services.Has(inboundName))
			})
		}
	}
}

func TestServiceUpdaterCreateOutboundService_RejectsReservedOutboundService(t *testing.T) {
	const egressIdentity = "custom-default"
	serviceName := outboundServiceName(egressIdentity)
	for name, annotation := range map[string]string{"managed": "", "BYO": byoNATGatewayRG} {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			m := newOutboundMocks(ctrl)

			dt := newTestDiffTracker()
			dt.config = testConfig()
			dt.networkClientFactory = m.factory
			dt.NRPResources.ReservedOutboundServices = utilsets.NewString(strings.ToUpper(serviceName))
			dt.kubeClient = fake.NewSimpleClientset(byoPod(egressIdentity, annotation))
			rec := &captureRecorder{FakeRecorder: *record.NewFakeRecorder(10)}
			dt.eventRecorder = rec
			got := &outboundCompletion{}
			outboundUpdater(dt, got).createOutboundService(serviceName, &OutboundConfig{}, "corr", "ns", "pod")

			_, success, err := got.result()
			assert.False(t, success)
			assert.True(t, isEgressRejected(err), "only the user can resolve it, so it must not hold the initial sync open: %v", err)
			assert.False(t, dt.NRPResources.NATGateways.Has(serviceName))
			events := drainEvents(&rec.FakeRecorder)
			if assert.Len(t, events, 1) {
				assert.Contains(t, events[0], egressNATGatewayRejectedReason)
				assert.True(t, strings.HasPrefix(events[0], v1.EventTypeWarning), events[0])
				assert.Equal(t, types.UID("pod-uid"), rec.objects[0].(*v1.Pod).UID, "the event must be on the pod whose annotation decided")
			}
		})
	}
}

func TestServiceUpdaterCreateOutboundService_RetriesWithoutAMemberPod(t *testing.T) {
	const egressIdentity = "byo-egress"
	serviceName := outboundServiceName(egressIdentity)
	for _, tc := range []struct {
		name    string
		pods    []runtime.Object
		readErr error
		wantErr string
	}{
		{name: "the triggering pod cannot be read", pods: []runtime.Object{byoPod(egressIdentity, byoNATGatewayRG)},
			readErr: errors.New("apiserver down"), wantErr: "apiserver down"},
		{name: "no pod of the identity is left", wantErr: `no active member pod: "byo-egress-natgw"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			m := newOutboundMocks(ctrl)

			kube := fake.NewSimpleClientset(tc.pods...)
			if tc.readErr != nil {
				kube.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, tc.readErr })
			}
			dt := newTestDiffTracker()
			dt.config = testConfig()
			dt.networkClientFactory = m.factory
			dt.kubeClient = kube
			rec := &captureRecorder{FakeRecorder: *record.NewFakeRecorder(10)}
			dt.eventRecorder = rec
			got := &outboundCompletion{}
			outboundUpdater(dt, got).createOutboundService(serviceName, &OutboundConfig{}, "corr", "ns", "pod")

			_, success, err := got.result()
			assert.False(t, success)
			assert.ErrorContains(t, err, tc.wantErr)
			assert.Equal(t, tc.readErr == nil, errors.Is(err, errNoEgressMember))
			assert.False(t, isEgressRejected(err), "%v", err)
			assert.False(t, isTerminalError(err), "%v", err)
			assert.False(t, dt.NRPResources.NATGateways.Has(serviceName))
			assert.Empty(t, drainEvents(&rec.FakeRecorder))
		})
	}
}

func TestServiceUpdaterCreateOutboundService_NoBYOLookupWithoutTheAnnotation(t *testing.T) {
	const rawLabel = "egress-managed"
	serviceName := outboundServiceName(rawLabel)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	m := newOutboundMocks(ctrl)
	m.nat.EXPECT().Get(gomock.Any(), "rg", serviceName, gomock.Any()).Return(nil, notFoundError()).Times(1)
	m.pip.EXPECT().Get(gomock.Any(), "rg", PublicIPName(serviceName), nil).Return(nil, notFoundError()).Times(1)
	m.pip.EXPECT().CreateOrUpdate(gomock.Any(), "rg", PublicIPName(serviceName), gomock.Any()).
		Return(&armnetwork.PublicIPAddress{Name: ptr.To(PublicIPName(serviceName))}, nil).Times(1)
	m.nat.EXPECT().CreateOrUpdate(gomock.Any(), "rg", serviceName, gomock.Any()).Return(nil, nil).Times(1)
	m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil).Times(1)

	dt := newTestDiffTracker()
	dt.config = testConfig()
	dt.config.VNetResourceGroup = "vnet-rg"
	dt.networkClientFactory = m.factory
	dt.kubeClient = fake.NewSimpleClientset(byoPod(rawLabel, ""))
	got := &outboundCompletion{}
	outboundUpdater(dt, got).createOutboundService(serviceName, &OutboundConfig{}, "corr", "ns", "pod")

	_, success, err := got.result()
	assert.True(t, success, "%v", err)
}

// TestServiceUpdaterCreateOutboundService_UsesAFixedAnnotationAfterARejection checks
// that rejections allow annotation edits, while an ambiguous write keeps the original
// gateway selected so deletion can unlink it.
func TestServiceUpdaterCreateOutboundService_UsesAFixedAnnotationAfterARejection(t *testing.T) {
	const egressIdentity = "byo-fixed"
	serviceName := outboundServiceName(egressIdentity)
	for _, tc := range []struct {
		name         string
		firstGetErr  error
		firstLinkErr error
		want         string
		triggerPhase v1.PodPhase
	}{
		{name: "after a NAT Gateway that does not exist", firstGetErr: notFoundError(), want: "second"},
		{name: "after a refused link", firstLinkErr: initialNATPutError(&azcore.ResponseError{StatusCode: http.StatusForbidden}), want: "second"},
		{name: "a 403 without request provenance keeps its gateway", firstLinkErr: &azcore.ResponseError{StatusCode: http.StatusForbidden}, want: "first"},
		{name: "a 412 without request provenance keeps its gateway", firstLinkErr: &azcore.ResponseError{StatusCode: http.StatusPreconditionFailed}, want: "first"},
		{name: "a link failure that may have been applied keeps its gateway", firstLinkErr: errors.New("ARM failure"), want: "first"},
		{name: "a succeeded trigger cannot keep the old RG", firstGetErr: notFoundError(), want: "second", triggerPhase: v1.PodSucceeded},
		{name: "a failed trigger cannot keep the old RG", firstGetErr: notFoundError(), want: "second", triggerPhase: v1.PodFailed},
		{name: "an unknown-phase trigger cannot keep the old RG", firstGetErr: notFoundError(), want: "second", triggerPhase: v1.PodUnknown},
		{name: "a completed trigger does not retarget a possibly linked gateway", firstLinkErr: errors.New("ARM failure"), want: "first", triggerPhase: v1.PodSucceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			m := newOutboundMocks(ctrl)
			m.expectNoManagedOutboundResources(serviceName, 1+wantedCalls(tc.firstLinkErr != nil))
			m.nat.EXPECT().Get(gomock.Any(), gomock.Any(), egressIdentity, gomock.Any()).DoAndReturn(
				func(_ context.Context, resourceGroup, _ string, _ *string) (*armnetwork.NatGateway, error) {
					if resourceGroup == "first" && tc.firstGetErr != nil {
						return nil, tc.firstGetErr
					}
					n := byoNATGateway(egressIdentity)
					n.ID = ptr.To(fmt.Sprintf(consts.NatGatewayIDTemplate, "sub", resourceGroup, egressIdentity))
					return n, nil
				}).AnyTimes()
			links := map[string]int{}
			m.nat.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), egressIdentity, gomock.Any()).DoAndReturn(
				func(_ context.Context, resourceGroup, _ string, n armnetwork.NatGateway) (*armnetwork.NatGateway, error) {
					links[resourceGroup]++
					if resourceGroup == "first" && links[resourceGroup] == 1 && tc.firstLinkErr != nil {
						return nil, tc.firstLinkErr
					}
					return &n, nil
				}).AnyTimes()
			m.sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return(nil, nil).AnyTimes()
			m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil).AnyTimes()

			dt := newTestDiffTracker()
			dt.config = testConfig()
			dt.networkClientFactory = m.factory
			kube := fake.NewSimpleClientset(byoPod(egressIdentity, "first"))
			dt.kubeClient = kube
			if tc.triggerPhase != "" {
				_, err := kube.CoreV1().Pods("ns").Create(context.Background(), egressTestPod("remaining", "member-uid", egressIdentity, "first"), metav1.CreateOptions{})
				if !assert.NoError(t, err) {
					return
				}
				dt.pendingPods[serviceName] = []PendingPodUpdate{{PodKey: "ns/remaining"}}
			}
			got := &outboundCompletion{}
			updater := outboundUpdater(dt, got)

			updater.createOutboundService(serviceName, &OutboundConfig{}, "corr", "ns", "pod")
			_, success, err := got.result()
			if !assert.False(t, success, "the first attempt must fail") {
				return
			}
			assert.False(t, isTerminalError(err), "%v", err)

			trigger := byoPod(egressIdentity, "second")
			if tc.triggerPhase != "" {
				trigger = byoPod(egressIdentity, "first")
				trigger.Status.Phase = tc.triggerPhase
				_, err = kube.CoreV1().Pods("ns").Update(context.Background(), egressTestPod("remaining", "member-uid", egressIdentity, "second"), metav1.UpdateOptions{})
				if !assert.NoError(t, err) {
					return
				}
			}
			_, err = kube.CoreV1().Pods("ns").Update(context.Background(), trigger, metav1.UpdateOptions{})
			if !assert.NoError(t, err) {
				return
			}
			updater.createOutboundService(serviceName, &OutboundConfig{}, "corr", "ns", "pod")
			_, success, err = got.result()
			assert.True(t, success, "%v", err)
			assert.Equal(t, fmt.Sprintf(consts.NatGatewayIDTemplate, "sub", tc.want, egressIdentity), dt.byoNATGatewayID(serviceName))
			assert.Equal(t, tc.want == "second", links["second"] > 0, "links of the same-named gateway in the second resource group")
		})
	}
}

func TestServiceUpdaterCreateOutboundService_RecordsEventsOnTheDecidingPod(t *testing.T) {
	const egressIdentity = "byo-events"
	serviceName := outboundServiceName(egressIdentity)
	named := byoNATGatewayRG
	for _, tc := range []struct {
		name     string
		trigger  string
		pods     []runtime.Object
		buffered []string
		known    []string
	}{
		{name: "a creation started at start-up", pods: []runtime.Object{egressTestPod("member", "member-uid", egressIdentity, named)}, known: []string{"ns/member"}},
		{name: "a triggering pod that left the identity", trigger: "pod",
			pods:     []runtime.Object{egressTestPod("pod", "pod-uid", "other", ""), egressTestPod("member", "member-uid", egressIdentity, named)},
			buffered: []string{"ns/member"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			m := newOutboundMocks(ctrl)
			m.nat.EXPECT().Get(gomock.Any(), byoNATGatewayRG, egressIdentity, gomock.Any()).Return(nil, notFoundError()).Times(1)

			dt := newTestDiffTracker()
			dt.config = testConfig()
			dt.networkClientFactory = m.factory
			dt.kubeClient = fake.NewSimpleClientset(tc.pods...)
			for _, key := range tc.buffered {
				dt.pendingPods[serviceName] = append(dt.pendingPods[serviceName], PendingPodUpdate{PodKey: key})
			}
			node := newNode()
			for i, key := range tc.known {
				node.Pods[fmt.Sprintf("10.0.0.%d", i+1)] = Pod{PublicOutboundIdentity: serviceName, OutboundPodKey: key}
			}
			dt.K8sResources.Nodes = map[string]Node{"10.1.0.1": node}
			rec := &captureRecorder{FakeRecorder: *record.NewFakeRecorder(10)}
			dt.eventRecorder = rec
			got := &outboundCompletion{}
			podNS := ""
			if tc.trigger != "" {
				podNS = "ns"
			}
			outboundUpdater(dt, got).createOutboundService(serviceName, &OutboundConfig{}, "corr", podNS, tc.trigger)

			_, success, err := got.result()
			assert.False(t, success)
			assert.True(t, isEgressRejected(err), "%v", err)
			if assert.Len(t, rec.objects, 1) {
				assert.Equal(t, types.UID("member-uid"), rec.objects[0].(*v1.Pod).UID)
			}
			events := drainEvents(&rec.FakeRecorder)
			if assert.Len(t, events, 1) {
				assert.Contains(t, events[0], "not found in resource group")
			}
		})
	}
}

// TestEgressMemberPod verifies API read failures do not fall through to another member or managed creation.
func TestEgressMemberPod(t *testing.T) {
	identity := outboundServiceName("egress-a")
	member := func(name string) *v1.Pod { return egressTestPod(name, types.UID(name+"-uid"), "Egress-A", "id-"+name) }
	relabelled := func(name string) *v1.Pod { return egressTestPod(name, types.UID(name+"-uid"), "egress-b", "id-other") }
	phased := func(name string, phase v1.PodPhase) *v1.Pod {
		pod := member(name)
		pod.Status.Phase = phase
		return pod
	}
	deleting := member("deleting")
	deleting.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	deleting.Finalizers = []string{"test"}
	for _, tc := range []struct {
		name     string
		pods     []runtime.Object
		trigger  string
		buffered []string
		// known maps the keys of pods in the Kubernetes state (found at start-up) to their identity.
		known      map[string]string
		unreadable string
		noClient   bool
		want       string
		wantReads  int
		wantOrder  []string
		wantErr    string
	}{
		{name: "the triggering pod decides and is the only pod read", trigger: "a", pods: []runtime.Object{member("a"), member("b"), member("k")},
			buffered: []string{"ns/b"}, known: map[string]string{"ns/k": identity}, want: "a", wantReads: 1},
		{name: "a buffered pod decides when the triggering pod is gone", trigger: "gone", pods: []runtime.Object{member("b")},
			buffered: []string{"ns/gone", "ns/b"}, want: "b", wantReads: 2},
		{name: "a triggering pod relabelled to another identity no longer decides", trigger: "a",
			pods: []runtime.Object{relabelled("a"), member("b")}, buffered: []string{"ns/b"}, want: "b", wantReads: 2},
		{name: "a triggering pod that lost the label no longer decides", trigger: "a",
			pods: []runtime.Object{egressTestPod("a", "a-uid", "", "id-a"), member("b")}, buffered: []string{"ns/b"}, want: "b", wantReads: 2},
		{name: "a triggering pod being deleted no longer decides", trigger: "deleting", pods: []runtime.Object{deleting, member("b")},
			buffered: []string{"ns/b"}, want: "b", wantReads: 2},
		{name: "a running trigger decides", trigger: "a", pods: []runtime.Object{phased("a", v1.PodRunning)}, want: "a", wantReads: 1},
		{name: "a succeeded trigger no longer decides", trigger: "a", pods: []runtime.Object{phased("a", v1.PodSucceeded), member("b")},
			buffered: []string{"ns/b"}, want: "b", wantReads: 2},
		{name: "a failed trigger no longer decides", trigger: "a", pods: []runtime.Object{phased("a", v1.PodFailed), member("b")},
			buffered: []string{"ns/b"}, want: "b", wantReads: 2},
		{name: "an unknown-phase trigger no longer decides", trigger: "a", pods: []runtime.Object{phased("a", v1.PodUnknown), member("b")},
			buffered: []string{"ns/b"}, want: "b", wantReads: 2},
		{name: "a completed buffered member is skipped", pods: []runtime.Object{phased("a", v1.PodSucceeded), member("b")},
			buffered: []string{"ns/a", "ns/b"}, want: "b", wantReads: 2},
		{name: "completed pods are not active members", trigger: "a", pods: []runtime.Object{phased("a", v1.PodSucceeded)},
			wantErr: "no active member pod", wantReads: 1},
		{name: "buffered pods come before the pods found at start-up", trigger: "gone", pods: []runtime.Object{member("b"), member("a0")},
			buffered: []string{"ns/b"}, known: map[string]string{"ns/a0": identity}, want: "b", wantReads: 2},
		{name: "at start-up, without a triggering pod, the pods are read in name order and the first member decides",
			pods:  []runtime.Object{relabelled("k1"), relabelled("k2"), relabelled("k3"), relabelled("k4"), member("k5"), member("k6")},
			known: map[string]string{"ns/k6": identity, "ns/k3": identity, "ns/k5": identity, "ns/k1": identity, "ns/k4": identity, "ns/k2": identity},
			want:  "k5", wantReads: 5, wantOrder: []string{"k1", "k2", "k3", "k4", "k5"}},
		{name: "a pod both buffered and found at start-up is read once", trigger: "gone",
			pods: []runtime.Object{relabelled("b"), member("c")}, buffered: []string{"ns/b"},
			known: map[string]string{"ns/b": identity, "ns/c": identity}, want: "c", wantReads: 3},
		{name: "pods of another identity are not read", pods: []runtime.Object{member("k1"), relabelled("a0")},
			known: map[string]string{"ns/a0": outboundServiceName("egress-b"), "ns/k1": identity}, want: "k1", wantReads: 1},
		{name: "no member left is an error", trigger: "gone", wantErr: "no active member pod", wantReads: 1},
		{name: "a pod key without a name is never read", pods: []runtime.Object{member("k1")}, buffered: []string{"ns/"},
			known: map[string]string{"": identity, "ns/k1": identity}, want: "k1", wantReads: 1},
		{name: "a pod that cannot be read is an error", trigger: "a", pods: []runtime.Object{member("a")}, unreadable: "a",
			wantErr: "apiserver down", wantReads: 1},
		{name: "a buffered pod that cannot be read is an error, not skipped for a later pod", trigger: "gone",
			pods: []runtime.Object{member("a"), member("b")}, buffered: []string{"ns/a", "ns/b"}, unreadable: "a", wantErr: "apiserver down", wantReads: 2},
		{name: "without a Kubernetes client nothing decides", trigger: "a", noClient: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kube := fake.NewSimpleClientset(tc.pods...)
			kube.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
				name := action.(k8stesting.GetAction).GetName()
				if name == "" {
					// A real API server refuses an empty name, where the fake would answer NotFound.
					return true, nil, errors.New("resource name may not be empty")
				}
				if name == tc.unreadable {
					return true, nil, errors.New("apiserver down")
				}
				return false, nil, nil
			})
			dt := newTestDiffTracker()
			if !tc.noClient {
				dt.kubeClient = kube
			}
			for _, key := range tc.buffered {
				dt.pendingPods[identity] = append(dt.pendingPods[identity], PendingPodUpdate{PodKey: key})
			}
			node := newNode()
			for key, id := range tc.known {
				node.Pods["10.0.0."+strings.TrimPrefix(key, "ns/")] = Pod{PublicOutboundIdentity: id, OutboundPodKey: key}
			}
			dt.K8sResources.Nodes = map[string]Node{"10.1.0.1": node}

			podNS := ""
			if tc.trigger != "" {
				podNS = "ns"
			}
			got, err := dt.egressMemberPod(context.Background(), identity, podNS, tc.trigger)
			var reads []string
			for _, action := range kube.Actions() {
				if action.GetVerb() == "get" {
					reads = append(reads, action.(k8stesting.GetAction).GetName())
				}
			}
			assert.Len(t, reads, tc.wantReads, "pods read: %v", reads)
			if tc.wantOrder != nil {
				assert.Equal(t, tc.wantOrder, reads, "read order")
			}
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
				return
			}
			assert.NoError(t, err)
			if tc.want == "" {
				assert.Nil(t, got)
			} else if assert.NotNil(t, got) {
				assert.Equal(t, tc.want, got.Name)
			}
		})
	}
}

// TestEgressMemberPod_ReadsTheTriggeringPodWithoutTheLock verifies Pod API reads do not hold dt.mu.
func TestEgressMemberPod_ReadsTheTriggeringPodWithoutTheLock(t *testing.T) {
	dt := newTestDiffTracker()
	dt.kubeClient = fake.NewSimpleClientset(egressTestPod("a", "a-uid", "egress-a", "id-a"))
	dt.mu.Lock()
	defer dt.mu.Unlock()
	result := make(chan *v1.Pod, 1)
	go func() {
		pod, _ := dt.egressMemberPod(context.Background(), outboundServiceName("egress-a"), "ns", "a")
		result <- pod
	}()
	select {
	case pod := <-result:
		if assert.NotNil(t, pod) {
			assert.Equal(t, "a", pod.Name)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the triggering pod was read only once dt.mu was released")
	}
}

func TestEgressMemberPod_ReadsOtherPodsWithoutTheLock(t *testing.T) {
	kube := fake.NewSimpleClientset(egressTestPod("b", "b-uid", "egress-a", "id-b"))
	reading, release := make(chan struct{}), make(chan struct{})
	kube.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.(k8stesting.GetAction).GetName() == "b" {
			close(reading)
			<-release
		}
		return false, nil, nil
	})
	dt := newTestDiffTracker()
	dt.kubeClient = kube
	dt.pendingPods[outboundServiceName("egress-a")] = []PendingPodUpdate{{PodKey: "ns/b"}}
	result := make(chan *v1.Pod, 1)
	go func() {
		pod, _ := dt.egressMemberPod(context.Background(), outboundServiceName("egress-a"), "ns", "gone")
		result <- pod
	}()

	<-reading
	if dt.mu.TryLock() {
		dt.mu.Unlock()
	} else {
		t.Error("dt.mu was held while a buffered pod was read")
	}
	close(release)
	if pod := <-result; assert.NotNil(t, pod) {
		assert.Equal(t, "b", pod.Name)
	}
}

func TestValidateBYONATGatewayResourceGroup(t *testing.T) {
	for _, group := range []string{"customer-rg", "Customer.RG", "r\u00e9seau_1", strings.Repeat("a", 90)} {
		assert.Empty(t, validateBYONATGatewayResourceGroup(group, testConfig()), group)
	}
	for _, group := range []string{"", " ", "RG", "bad/group", `bad\group`, "trailing.", strings.Repeat("a", 91), byoNATGatewayARMID("id")} {
		assert.NotEmpty(t, validateBYONATGatewayResourceGroup(group, testConfig()), group)
	}
}

func TestValidateBYONATGatewayID(t *testing.T) {
	cfg := testConfig()
	netCfg := cfg
	netCfg.NetworkResourceSubscriptionID = "netsub"
	natID := func(sub, rg string) string {
		return "/subscriptions/" + sub + "/resourceGroups/" + rg + "/providers/Microsoft.Network/natGateways/n"
	}
	const notInResourceGroup = "is not the ID of a NAT Gateway in a resource group"
	for _, tc := range []struct {
		id     string
		config Config
		want   string
	}{
		{id: natID("sub", "byo-rg"), config: cfg},
		{id: natID("SUB", "BYO-RG"), config: cfg},
		{id: "/subscriptions/sub/resourceGroups/byo-rg/providers/microsoft.network/NATGATEWAYS/n", config: cfg},
		{id: natID("netsub", "byo-rg"), config: netCfg},
		{id: "n", config: cfg, want: "is not an Azure resource ID"},
		{id: "/subscriptions/sub/resourceGroups/byo-rg/providers/Microsoft.Network/publicIPAddresses/n", config: cfg, want: notInResourceGroup},
		{id: natID("sub", "byo-rg") + "/child/x", config: cfg, want: notInResourceGroup},
		{id: "/subscriptions/sub/providers/Microsoft.Network/natGateways/n", config: cfg, want: notInResourceGroup},
		{id: natID("sub", "byo-rg") + "/providers/Microsoft.Network/natGateways/m", config: cfg, want: notInResourceGroup},
		{id: "/subscriptions/sub/resourceGroups/byo-rg/providers/Microsoft.Resources/deployments/d/providers/Microsoft.Network/natGateways/n", config: cfg,
			want: notInResourceGroup},
		{id: natID("other", "byo-rg"), config: cfg, want: `is not in the cluster's network subscription "sub"`},
		{id: natID("sub", "byo-rg"), config: netCfg, want: `is not in the cluster's network subscription "netsub"`},
		{id: natID("sub", "RG"), config: cfg, want: "is in the cluster resource group"},
	} {
		got := validateBYONATGatewayID(tc.id, tc.config)
		if tc.want == "" {
			assert.Empty(t, got, tc.id)
		} else {
			assert.Contains(t, got, tc.want, tc.id)
		}
	}
}

func TestServiceUpdaterDeleteOutboundService_BYONATGateway(t *testing.T) {
	const egressIdentity = "byo-egress"
	serviceName := outboundServiceName(egressIdentity)
	cfg := testConfig()
	serviceGatewayID := cfg.ServiceGatewayResourceID()
	boom := errors.New("ARM failure")

	for _, tc := range []struct {
		name          string
		linkedTo      string
		natGetErr     error
		servicesErr   error
		unregisterErr error
		linkErr       error
		noETag        bool
		noProperties  bool
		clearErr      error

		referenceCleared bool
		noRegistration   bool
		sharedWith       string
		wantNATCleared   bool
		wantUnregister   bool
		wantSuccess      bool
		// NRP requires reference-clear before unlink; unregister follows.
		wantWrites []string
	}{
		{name: "unlinks and unregisters without deleting", linkedTo: strings.ToUpper(serviceGatewayID), wantNATCleared: true, wantUnregister: true, wantSuccess: true,
			wantWrites: []string{"clear the reference", "unlink", "unregister"}},
		{name: "a failed clear of the registration's reference is retried before anything else is written", linkedTo: serviceGatewayID, clearErr: boom,
			wantWrites: []string{"clear the reference"}},
		{name: "a retry after the registration's reference was cleared still unlinks the gateway", linkedTo: serviceGatewayID, referenceCleared: true,
			wantNATCleared: true, wantUnregister: true, wantSuccess: true, wantWrites: []string{"unlink", "unregister"}},
		{name: "gateway linked elsewhere is left alone", linkedTo: "/subscriptions/sub/resourceGroups/x/providers/Microsoft.Network/serviceGateways/other",
			wantUnregister: true, wantSuccess: true},
		{name: "gateway already gone", natGetErr: notFoundError(), wantUnregister: true, wantSuccess: true,
			wantWrites: []string{"unregister"}},
		{name: "gateway used by the default outbound service is left untouched", linkedTo: serviceGatewayID, sharedWith: "default-natgw",
			wantUnregister: true, wantSuccess: true, wantWrites: []string{"unregister"}},
		{name: "unregistered identity leaves the default outbound gateway untouched", linkedTo: serviceGatewayID, noRegistration: true, sharedWith: "default-natgw",
			wantUnregister: true, wantSuccess: true, wantWrites: []string{"unregister"}},
		{name: "unlink failure is retried before unregistering", natGetErr: boom},
		{name: "service reference read failure is retried", linkedTo: serviceGatewayID, servicesErr: boom},
		{name: "access denied while unlinking does not block the delete", natGetErr: &azcore.ResponseError{StatusCode: http.StatusForbidden},
			wantUnregister: true, wantSuccess: true},
		{name: "write access denied while unlinking does not block the delete", linkedTo: serviceGatewayID, linkErr: &azcore.ResponseError{StatusCode: http.StatusForbidden},
			wantNATCleared: true, wantUnregister: true, wantSuccess: true},
		{name: "a resource lock while unlinking does not block the delete", linkedTo: serviceGatewayID, linkErr: &azcore.ResponseError{StatusCode: http.StatusConflict, ErrorCode: "ScopeLocked"},
			wantNATCleared: true, wantUnregister: true, wantSuccess: true},
		{name: "a conflict while unlinking is retried", linkedTo: serviceGatewayID, linkErr: &azcore.ResponseError{StatusCode: http.StatusConflict, ErrorCode: "AnotherOperationInProgress"},
			wantNATCleared: true},
		{name: "a stale unlink is retried without unregistering", linkedTo: serviceGatewayID,
			linkErr: &azcore.ResponseError{StatusCode: http.StatusPreconditionFailed}, wantNATCleared: true},
		{name: "missing ETag prevents an unprotected unlink", linkedTo: serviceGatewayID, noETag: true},
		{name: "missing properties leave link state unknown and retain the record", noProperties: true,
			wantWrites: []string{"clear the reference"}},
		{name: "unregister failure is retried", linkedTo: serviceGatewayID, wantNATCleared: true, unregisterErr: boom, wantUnregister: true},
		{name: "already unregistered", linkedTo: serviceGatewayID, wantNATCleared: true, unregisterErr: notFoundError(), wantUnregister: true, wantSuccess: true},
		{name: "Service Gateway gone: still unlinked and released", linkedTo: serviceGatewayID, servicesErr: notFoundError(), wantNATCleared: true,
			unregisterErr: notFoundError(), wantUnregister: true, wantSuccess: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			m := newOutboundMocks(ctrl)

			services := []*armnetwork.ServiceGatewayService{
				{Name: ptr.To(inboundServiceName("11111111-1111-1111-1111-111111111111")), Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{ServiceType: ptr.To(armnetwork.ServiceTypeInbound)}},
				{Name: ptr.To(strings.ToUpper(serviceName)), Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{
					ServiceType: ptr.To(armnetwork.ServiceTypeOutbound), PublicNatGatewayID: ptr.To(byoNATGatewayARMID(egressIdentity))}},
			}
			if tc.referenceCleared {
				services[1].Properties.PublicNatGatewayID = nil
			}
			if tc.noRegistration {
				services = services[:1]
			}
			if tc.sharedWith != "" {
				services = append(services, &armnetwork.ServiceGatewayService{Name: ptr.To(tc.sharedWith), Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{
					IsDefault: ptr.To(true), PublicNatGatewayID: ptr.To(strings.ToUpper(byoNATGatewayARMID(egressIdentity)))}})
			}
			if tc.servicesErr != nil {
				services = nil
			}
			var natGateway *armnetwork.NatGateway
			if tc.natGetErr == nil {
				natGateway = byoNATGateway(egressIdentity)
				natGateway.Properties.ServiceGateway = &armnetwork.SubResource{ID: ptr.To(tc.linkedTo)}
				if tc.noETag {
					natGateway.Etag = nil
				}
				if tc.noProperties {
					natGateway.Properties = nil
				}
			}
			natRead := m.nat.EXPECT().Get(gomock.Any(), byoNATGatewayRG, egressIdentity, gomock.Any()).Return(natGateway, tc.natGetErr).Times(1)
			m.sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return(services, tc.servicesErr).
				Times(wantedCalls(tc.natGetErr == nil)).After(natRead)
			m.expectNoManagedOutboundResources(serviceName, wantedCalls(tc.wantSuccess))
			cleared := false
			var writes []string
			m.nat.EXPECT().CreateOrUpdate(gomock.Any(), byoNATGatewayRG, egressIdentity, gomock.Any()).
				DoAndReturn(func(_ context.Context, _, _ string, n armnetwork.NatGateway) (*armnetwork.NatGateway, error) {
					cleared = true
					writes = append(writes, "unlink")
					want := byoNATGateway(egressIdentity)
					want.Properties.ServiceGateway = azcore.NullValue[*armnetwork.SubResource]()
					assert.Equal(t, *want, n, "only the link may change on the owner's NAT Gateway")
					return &n, tc.linkErr
				}).AnyTimes()
			unregistered := false
			m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).
				DoAndReturn(func(_ context.Context, _, _ string, req armnetwork.ServiceGatewayUpdateServicesRequest) error {
					if !ptr.Deref(req.ServiceRequests[0].IsDelete, false) {
						writes = append(writes, "clear the reference")
						assert.Equal(t, armnetwork.ServiceGatewayUpdateServicesRequest{
							Action: ptr.To(armnetwork.ServiceUpdateActionPartialUpdate),
							ServiceRequests: []*armnetwork.ServiceGatewayServiceRequest{{IsDelete: ptr.To(false), Service: &armnetwork.ServiceGatewayService{
								Name: ptr.To(strings.ToUpper(serviceName)), Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{
									ServiceType: ptr.To(armnetwork.ServiceTypeOutbound), PublicNatGatewayID: azcore.NullValue[*string]()}}}},
						}, req)
						return tc.clearErr
					}
					writes = append(writes, "unregister")
					unregistered = true
					assert.Len(t, req.ServiceRequests, 1)
					assert.Equal(t, serviceName, derefString(req.ServiceRequests[0].Service.Name))
					return tc.unregisterErr
				}).AnyTimes()

			dt := newOutboundDiffTracker(serviceName, m, fake.NewSimpleClientset())
			dt.config = testConfig()
			if tc.noRegistration {
				dt.NRPResources.NATGateways.Delete(serviceName)
			}
			dt.setBYONATGatewayID(serviceName, byoNATGatewayARMID(egressIdentity))
			got := &outboundCompletion{}
			updater := outboundUpdater(dt, got)
			updater.onComplete = func(identity string, success bool, err error) {
				assert.Equal(t, byoNATGatewayARMID(egressIdentity), dt.byoNATGatewayID(identity),
					"the worker must leave binding retirement to the engine")
				got.record(success, err)
				dt.OnServiceCreationComplete(identity, success, err)
			}
			updater.deleteOutboundService(serviceName, "corr")

			_, success, err := got.result()
			assert.Equal(t, tc.wantSuccess, success, "completion error: %v", err)
			assert.Equal(t, tc.wantNATCleared, cleared, "NAT Gateway link cleared")
			assert.Equal(t, tc.wantUnregister, unregistered, "unregistered")
			if tc.wantWrites != nil {
				assert.Equal(t, tc.wantWrites, writes)
			}
			if tc.sharedWith != "" {
				otherService := services[len(services)-1]
				assert.Equal(t, tc.sharedWith, derefString(otherService.Name))
				assert.Equal(t, strings.ToUpper(byoNATGatewayARMID(egressIdentity)), derefString(otherService.Properties.PublicNatGatewayID))
			}
			assert.Equal(t, !tc.wantSuccess, dt.NRPResources.NATGateways.Has(serviceName))
			if tc.wantSuccess {
				assert.Empty(t, dt.byoNATGatewayID(serviceName))
			} else {
				assert.Equal(t, byoNATGatewayARMID(egressIdentity), dt.byoNATGatewayID(serviceName), "a failed delete must keep the BYO gateway so the retry unlinks it")
			}
		})
	}
}

func TestServiceUpdaterDeleteOutboundService_BYOBindingSurvivesLateFinalizers(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		late, dual, noIP, revive bool
	}{
		{name: "ordinary completion"},
		{name: "late single-stack pod", late: true},
		{name: "late dual-stack pod", late: true, dual: true},
		{name: "late pod without IPs", late: true, noIP: true},
		{name: "fresh creation after deletion", revive: true},
		{name: "late finalizer before fresh creation", late: true, dual: true, revive: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			raw := "byo-late"
			config := testConfig()
			identity, natGatewayID := outboundServiceName(raw), byoNATGatewayARMID(raw)
			deleting := metav1.Now()
			old := egressTestPod("old", "old-uid", raw, byoNATGatewayRG)
			old.Finalizers = []string{ServiceGatewayPodCleanupFinalizer}
			old.DeletionTimestamp = &deleting
			late := egressTestPod("late", "late-uid", raw, byoNATGatewayRG)
			late.Finalizers = []string{ServiceGatewayPodCleanupFinalizer}
			late.DeletionTimestamp = &deleting
			late.Status.HostIP, late.Status.PodIP = "10.0.0.1", "10.244.0.9"
			late.Status.HostIPs = []v1.HostIP{{IP: late.Status.HostIP}}
			late.Status.PodIPs = []v1.PodIP{{IP: late.Status.PodIP}}
			if tc.dual {
				late.Status.HostIPs = append(late.Status.HostIPs, v1.HostIP{IP: "fd00::1"})
				late.Status.PodIPs = append(late.Status.PodIPs, v1.PodIP{IP: "fd01::9"})
			}
			if tc.noIP {
				late.Status.HostIP, late.Status.PodIP = "", ""
				late.Status.HostIPs, late.Status.PodIPs = nil, nil
			}
			kube := fake.NewSimpleClientset(old, late)
			ctrl := gomock.NewController(t)
			m := newOutboundMocks(ctrl)
			m.sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return(nil, nil).AnyTimes()
			m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil).AnyTimes()
			nat := byoNATGateway(raw)
			nat.Properties.ServiceGateway = &armnetwork.SubResource{ID: ptr.To(config.ServiceGatewayResourceID())}
			m.nat.EXPECT().Get(gomock.Any(), byoNATGatewayRG, raw, nil).Return(nat, nil).Times(1 + wantedCalls(tc.late))
			m.nat.EXPECT().CreateOrUpdate(gomock.Any(), byoNATGatewayRG, raw, gomock.Any()).Return(nat, nil).AnyTimes()
			managedReads := 0
			m.nat.EXPECT().Get(gomock.Any(), "rg", identity, nil).
				DoAndReturn(func(context.Context, string, string, *string) (*armnetwork.NatGateway, error) {
					managedReads++
					return &armnetwork.NatGateway{Name: ptr.To(identity)}, nil
				}).AnyTimes()

			dt := newOutboundDiffTracker(identity, m, kube)
			dt.setBYONATGatewayID(identity, natGatewayID)
			dt.pendingPodDeletions["ns/old"] = &PendingPodDeletion{
				Namespace: "ns", Name: "old", UID: string(old.UID), ServiceName: identity, IsLastPod: true,
			}
			injected := false
			kube.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if injected || action.(k8stesting.GetAction).GetName() != "old" {
					return false, nil, nil
				}
				injected = true
				if tc.late {
					var result DeletePodResult
					if tc.noIP {
						result = dt.DeletePodWithoutAddresses(identity, "ns", "late", string(late.UID))
					} else {
						for _, address := range PodEgressAddresses(late) {
							location, ok := NodeLocationForAddress(PodNodeLocationsByFamily(late), address)
							assert.True(t, ok)
							dt.AddPodWithUID(identity, "ns/late", string(late.UID), location, address)
						}
						result = dt.DeletePod(identity, late.Status.HostIP, PodEgressAddresses(late), "ns", "late", string(late.UID))
					}
					assert.True(t, result.IsLastPod)
					assert.True(t, result.Enqueued)
				}
				if tc.revive {
					dt.AddPodWithUID(identity, "ns/replacement", "replacement-uid", "10.0.0.1", "10.244.0.10")
				}
				return false, nil, nil
			})
			updater := outboundUpdater(dt, &outboundCompletion{})
			updater.onComplete = dt.OnServiceCreationComplete
			updater.deleteOutboundService(identity, "first-delete")
			assert.True(t, injected, "the interleaving must run after the worker's finalizer snapshot")
			if tc.late {
				assert.Equal(t, natGatewayID, dt.byoNATGatewayID(identity))
				assert.Contains(t, dt.pendingPodDeletions, "ns/late")
				assert.Equal(t, StateDeletionInProgress, dt.pendingServiceOps[identity].State)
				updater.deleteOutboundService(identity, "late-finalizer-retry")
				pod, err := kube.CoreV1().Pods("ns").Get(ctx, "late", metav1.GetOptions{})
				assert.NoError(t, err)
				assert.NotContains(t, pod.Finalizers, ServiceGatewayPodCleanupFinalizer)
			}
			assert.Equal(t, 1+wantedCalls(tc.late), managedReads, "each BYO cleanup must preserve the foreign node-RG gateway")
			assert.Empty(t, dt.pendingPodDeletions)
			assert.Empty(t, dt.byoNATGatewayID(identity))
			if tc.revive {
				assert.Equal(t, StateNotStarted, dt.pendingServiceOps[identity].State)
				assert.Len(t, dt.pendingPods[identity], 1)
			} else {
				assert.NotContains(t, dt.pendingServiceOps, identity)
			}
		})
	}
}

// TestServiceUpdaterDeleteOutboundService_BYONATGatewayKeptUntilFinalizersReleased checks
// that a finalizer retry retains the selected BYO gateway.
func TestServiceUpdaterDeleteOutboundService_BYONATGatewayKeptUntilFinalizersReleased(t *testing.T) {
	const (
		egressIdentity = "byo-finalizer"
		podNS          = "default"
		podName        = "egress-last-pod"
	)
	serviceName := outboundServiceName(egressIdentity)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	m := newOutboundMocks(ctrl)
	m.nat.EXPECT().Get(gomock.Any(), byoNATGatewayRG, egressIdentity, nil).Return(nil, notFoundError()).Times(1)
	m.expectNoManagedOutboundResources(serviceName, 1)
	m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil).Times(1)

	kube := fake.NewSimpleClientset(&v1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: podName, Namespace: podNS, UID: "pod-uid", Finalizers: []string{ServiceGatewayPodCleanupFinalizer},
	}})
	kube.PrependReactor("update", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver down")
	})
	dt := newOutboundDiffTracker(serviceName, m, kube)
	dt.config = testConfig()
	dt.setBYONATGatewayID(serviceName, byoNATGatewayARMID(egressIdentity))
	dt.pendingPodDeletions[podNS+"/"+podName] = &PendingPodDeletion{
		Namespace: podNS, Name: podName, UID: "pod-uid", ServiceName: serviceName, Addresses: []string{"10.244.0.5"}, IsLastPod: true,
	}
	got := &outboundCompletion{}
	outboundUpdater(dt, got).deleteOutboundService(serviceName, "corr")

	_, success, _ := got.result()
	assert.False(t, success, "a failed finalizer release must be retried")
	assert.Equal(t, byoNATGatewayARMID(egressIdentity), dt.byoNATGatewayID(serviceName), "the retry must still take the unlink-only path")
}

func TestServiceUpdaterDeleteOutboundService_KeepsNATGatewayNotOwnedByIdentity(t *testing.T) {
	serviceName := outboundServiceName("custom-default")
	usedByDefault := []*armnetwork.ServiceGatewayService{{
		Name: ptr.To("default-natgw"),
		Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{
			IsDefault: ptr.To(true), PublicNatGatewayID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/natGateways/" + serviceName)},
	}}
	ownAddressesOnly := &armnetwork.NatGateway{Name: ptr.To(serviceName), Properties: &armnetwork.NatGatewayPropertiesFormat{PublicIPAddresses: []*armnetwork.SubResource{
		{ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/" + PublicIPName(serviceName))}}}}
	tagged := &armnetwork.NatGateway{Name: ptr.To(serviceName), Tags: managedResourceTags(), Properties: &armnetwork.NatGatewayPropertiesFormat{}}
	// An RP-prelinked gateway is not controller-owned.
	foreign := &armnetwork.NatGateway{Name: ptr.To(serviceName), Properties: &armnetwork.NatGatewayPropertiesFormat{
		ServiceGateway: &armnetwork.SubResource{ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/serviceGateways/sgw")}}}
	userModified := &armnetwork.NatGateway{Name: ptr.To(serviceName), Properties: &armnetwork.NatGatewayPropertiesFormat{
		PublicIPAddresses: ownAddressesOnly.Properties.PublicIPAddresses,
		PublicIPPrefixes:  []*armnetwork.SubResource{{ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPPrefixes/user")}}}}

	for _, tc := range []struct {
		name        string
		services    []*armnetwork.ServiceGatewayService
		servicesErr error
		gateway     *armnetwork.NatGateway
		unmanaged   bool
		rejected    bool
		reserved    bool
		wantRetry   bool
	}{
		{name: "untagged with only its own <name>-pip, as created before tagging", gateway: ownAddressesOnly},
		{name: "tagged as ours but used by the default outbound service", services: usedByDefault, gateway: tagged},
		{name: "tagged as ours but its users unreadable: retried, nothing deleted", gateway: tagged, servicesErr: errors.New("NRP unavailable"), wantRetry: true},
		{name: "created after start-up by someone else", gateway: foreign},
		{name: "recorded at start-up as not ours, creation rejected: live ownership keeps the gateway", unmanaged: true, rejected: true, gateway: userModified},
		{name: "recorded at start-up as not ours but registered: only its registration is removed", unmanaged: true, gateway: userModified},
		{name: "RP-owned service identity is never cleaned up", reserved: true, rejected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			m := newOutboundMocks(ctrl)
			unregistered := 0
			if !tc.reserved {
				m.nat.EXPECT().Get(gomock.Any(), "rg", serviceName, gomock.Any()).Return(tc.gateway, nil).AnyTimes()
				m.sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return(tc.services, tc.servicesErr).AnyTimes()
				m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).
					DoAndReturn(func(_ context.Context, _, _ string, req armnetwork.ServiceGatewayUpdateServicesRequest) error {
						unregistered++
						assert.True(t, ptr.Deref(req.ServiceRequests[0].IsDelete, false), "only the identity's own registration may be removed")
						return nil
					}).AnyTimes()
			}
			dt := newOutboundDiffTracker(serviceName, m, fake.NewSimpleClientset())
			if tc.unmanaged {
				dt.NRPResources.UnmanagedNATGateways = utilsets.NewString(serviceName)
			}
			if tc.reserved {
				dt.NRPResources.ReservedOutboundServices = utilsets.NewString(serviceName)
			}
			if tc.rejected {
				dt.NRPResources.NATGateways.Delete(serviceName)
			}
			got := &outboundCompletion{}
			outboundUpdater(dt, got).deleteOutboundService(serviceName, "corr")

			_, success, err := got.result()
			assert.Equal(t, !tc.wantRetry, success, "%v", err)
			assert.Equal(t, tc.wantRetry, dt.NRPResources.NATGateways.Has(serviceName))
			wantUnregistered := 1
			if tc.reserved || tc.wantRetry {
				wantUnregistered = 0
			}
			assert.Equal(t, wantUnregistered, unregistered, "the identity's own registration must still be removed")
		})
	}
}

func TestServiceUpdaterDeleteOutboundService_DeletesItsOwnNATGateway(t *testing.T) {
	serviceName := outboundServiceName("managed-egress")
	own := &armnetwork.NatGateway{Name: ptr.To(serviceName), Tags: managedResourceTags(), Properties: &armnetwork.NatGatewayPropertiesFormat{}}
	for _, tc := range []struct {
		name          string
		services      []*armnetwork.ServiceGatewayService
		servicesErr   error
		wantDeleted   bool
		wantSuccess   bool
		staleSnapshot bool
	}{
		{name: "nothing registered any more: deleted", wantDeleted: true, wantSuccess: true},
		{name: "a stale unmanaged snapshot cannot veto live ownership", staleSnapshot: true, wantDeleted: true, wantSuccess: true},
		{name: "its own registration still names it: deleted", services: []*armnetwork.ServiceGatewayService{{Name: ptr.To(serviceName),
			Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{
				PublicNatGatewayID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/natGateways/" + serviceName)}}},
			wantDeleted: true, wantSuccess: true},
		{name: "its users cannot be read: retried, nothing deleted", servicesErr: errors.New("NRP unavailable")},
		{name: "the Service Gateway is gone: deleted", servicesErr: &azcore.ResponseError{StatusCode: http.StatusNotFound}, wantDeleted: true, wantSuccess: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			m := newOutboundMocks(ctrl)
			m.nat.EXPECT().Get(gomock.Any(), "rg", serviceName, gomock.Any()).Return(own, nil).AnyTimes()
			m.sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return(tc.services, tc.servicesErr).AnyTimes()
			m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil).AnyTimes()
			if tc.wantDeleted {
				m.nat.EXPECT().Delete(gomock.Any(), "rg", serviceName).Return(nil).Times(1)
				m.expectOwnedPublicIPs(serviceName, 1)
				m.pip.EXPECT().Delete(gomock.Any(), "rg", PublicIPName(serviceName)).Return(nil).Times(1)
				m.pip.EXPECT().Delete(gomock.Any(), "rg", PublicIPNameV6(serviceName)).Return(nil).Times(1)
			}

			dt := newOutboundDiffTracker(serviceName, m, fake.NewSimpleClientset())
			if tc.staleSnapshot {
				dt.NRPResources.UnmanagedNATGateways = utilsets.NewString(serviceName)
				dt.NRPResources.NATGateways.Delete(serviceName)
			}
			got := &outboundCompletion{}
			outboundUpdater(dt, got).deleteOutboundService(serviceName, "corr")

			_, success, err := got.result()
			assert.Equal(t, tc.wantSuccess, success, "%v", err)
		})
	}
}

func TestServiceUpdaterCreateOutboundService_RejectsClusterNATGatewayNotOurs(t *testing.T) {
	const rawLabel = "custom-default"
	serviceName := outboundServiceName(rawLabel)
	ownAddresses := &armnetwork.NatGatewayPropertiesFormat{PublicIPAddresses: []*armnetwork.SubResource{
		{ID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/" + PublicIPName(serviceName))}}}
	usedByDefault := []*armnetwork.ServiceGatewayService{{Name: ptr.To("default-natgw"), Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{
		IsDefault: ptr.To(true), PublicNatGatewayID: ptr.To("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/natGateways/" + serviceName)}}}
	for _, tc := range []struct {
		name     string
		gateway  *armnetwork.NatGateway
		services []*armnetwork.ServiceGatewayService
	}{
		{name: "untagged with only its own address, as created before tagging", gateway: &armnetwork.NatGateway{Name: ptr.To(serviceName), Properties: ownAddresses}},
		{name: "tagged as ours but used by the default outbound service", services: usedByDefault,
			gateway: &armnetwork.NatGateway{Name: ptr.To(serviceName), Tags: managedResourceTags(), Properties: ownAddresses}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			m := newOutboundMocks(ctrl)
			m.nat.EXPECT().Get(gomock.Any(), "rg", serviceName, gomock.Any()).Return(tc.gateway, nil)
			if tc.services != nil {
				m.sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return(tc.services, nil)
			}
			dt := newTestDiffTracker()
			dt.config = testConfig()
			dt.networkClientFactory = m.factory
			dt.kubeClient = fake.NewSimpleClientset(byoPod(rawLabel, ""))
			rec := &captureRecorder{FakeRecorder: *record.NewFakeRecorder(10)}
			dt.eventRecorder = rec
			got := &outboundCompletion{}
			outboundUpdater(dt, got).createOutboundService(serviceName, &OutboundConfig{}, "corr", "ns", "pod")

			_, success, err := got.result()
			assert.False(t, success)
			assert.ErrorIs(t, err, errNATGatewayNotOwned)
			events := drainEvents(&rec.FakeRecorder)
			if assert.Len(t, events, 1) {
				assert.Contains(t, events[0], egressNATGatewayRejectedReason)
			}
		})
	}
}

// TestDeleteBYOOutboundService_CountsSwallowedUnlinkFailure checks that leftover links
// from non-retried permission/lock refusals are counted.
func TestDeleteBYOOutboundService_CountsSwallowedUnlinkFailure(t *testing.T) {
	const egressIdentity = "byo-metric"
	serviceName := outboundServiceName(egressIdentity)
	run := func(t *testing.T, readErr error, completesUnlink bool) float64 {
		t.Helper()
		RegisterMetrics()
		deleteSubstepFailuresTotal.Reset()
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		m := newOutboundMocks(ctrl)
		m.expectNoManagedOutboundResources(serviceName, wantedCalls(completesUnlink))
		m.nat.EXPECT().Get(gomock.Any(), byoNATGatewayRG, egressIdentity, gomock.Any()).Return(nil, readErr)
		m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil).AnyTimes()

		dt := newOutboundDiffTracker(serviceName, m, fake.NewSimpleClientset())
		dt.config = testConfig()
		dt.setBYONATGatewayID(serviceName, byoNATGatewayARMID(egressIdentity))
		NewServiceUpdater(context.Background(), dt, func(string, bool, error) {}, dt.serviceUpdaterTrigger).deleteOutboundService(serviceName, "corr")

		got, err := testutil.GetCounterMetricValue(deleteSubstepFailuresTotal.WithLabelValues(deleteStepDisassociateNAT))
		assert.NoError(t, err)
		return got
	}

	assert.Equal(t, float64(1), run(t, &azcore.ResponseError{StatusCode: http.StatusForbidden}, true), "a left-behind link must be counted")
	assert.Zero(t, run(t, errors.New("transient"), false), "control: a retried unlink failure is not a left-behind link")
	assert.Zero(t, run(t, notFoundError(), true), "control: an already-gone gateway counts nothing")
}

type captureRecorder struct {
	record.FakeRecorder
	objects []runtime.Object
}

func (r *captureRecorder) Event(object runtime.Object, eventType, reason, message string) {
	r.objects = append(r.objects, object)
	r.FakeRecorder.Event(object, eventType, reason, message)
}

// TestOutboundServiceWithSeparateNetworkSubscription verifies other-user checks use
// the network subscription, not the cluster subscription.
func TestOutboundServiceWithSeparateNetworkSubscription(t *testing.T) {
	const egressIdentity = "custom-default"
	serviceName := outboundServiceName(egressIdentity)
	defaultUsing := func(natGatewayID string) []*armnetwork.ServiceGatewayService {
		return []*armnetwork.ServiceGatewayService{{Name: ptr.To("default-natgw"), Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{
			IsDefault: ptr.To(true), PublicNatGatewayID: ptr.To(natGatewayID)}}}
	}
	netConfig := func(c Config) Config {
		c.NetworkResourceSubscriptionID = "netsub"
		return c
	}

	t.Run("managed delete keeps a gateway the default uses", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		m := newOutboundMocks(ctrl)
		m.nat.EXPECT().Get(gomock.Any(), "rg", serviceName, gomock.Any()).Return(&armnetwork.NatGateway{Name: ptr.To(serviceName), Tags: managedResourceTags()}, nil).AnyTimes()
		m.sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").
			Return(defaultUsing("/subscriptions/netsub/resourceGroups/rg/providers/Microsoft.Network/natGateways/"+serviceName), nil).AnyTimes()
		m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil).AnyTimes()
		dt := newOutboundDiffTracker(serviceName, m, fake.NewSimpleClientset())
		dt.config = netConfig(dt.config)
		got := &outboundCompletion{}
		outboundUpdater(dt, got).deleteOutboundService(serviceName, "corr")
		_, success, err := got.result()
		assert.True(t, success, "%v", err)
	})

	t.Run("BYO unlink keeps a gateway the default uses", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		m := newOutboundMocks(ctrl)
		m.expectNoManagedOutboundResources(serviceName, 1)
		byoID := "/subscriptions/netsub/resourceGroups/" + byoNATGatewayRG + "/providers/Microsoft.Network/natGateways/" + egressIdentity
		cfg := netConfig(testConfig())
		gateway := byoNATGateway(egressIdentity)
		gateway.ID = ptr.To(byoID)
		gateway.Properties.ServiceGateway = &armnetwork.SubResource{ID: ptr.To(cfg.ServiceGatewayResourceID())}
		m.nat.EXPECT().Get(gomock.Any(), byoNATGatewayRG, egressIdentity, gomock.Any()).Return(gateway, nil).Times(1)
		m.sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return(defaultUsing(byoID), nil).Times(1)
		m.sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).Return(nil).Times(1)
		dt := newOutboundDiffTracker(serviceName, m, fake.NewSimpleClientset())
		dt.config = cfg
		dt.setBYONATGatewayID(serviceName, byoID)
		got := &outboundCompletion{}
		outboundUpdater(dt, got).deleteOutboundService(serviceName, "corr")
		_, success, err := got.result()
		assert.True(t, success, "%v", err)
	})
}
