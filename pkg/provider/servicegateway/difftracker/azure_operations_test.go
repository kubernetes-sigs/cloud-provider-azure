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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v12"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/loadbalancerclient/mock_loadbalancerclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/mock_azclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/natgatewayclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/natgatewayclient/mock_natgatewayclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/publicipaddressclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/servicegatewayclient/mock_servicegatewayclient"

	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/servicegatewayclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/consts"
)

func TestConvertServiceDTOsToServiceRequests_OutboundRemovalHasNoNatGatewayID(t *testing.T) {
	reqs, err := convertServiceDTOsToServiceRequests([]ServiceDTO{
		{Service: "egr1-natgw", ServiceType: Outbound, IsDelete: true},
	}, Config{SubscriptionID: "sub", ResourceGroup: "rg", VNetName: "vnet"})
	assert.NoError(t, err)
	assert.Len(t, reqs, 1)
	assert.Nil(t, reqs[0].Service.Properties.PublicNatGatewayID)
}

func TestConvertServiceDTOsToServiceRequests_OutboundAddHasNatGatewayID(t *testing.T) {
	natID := "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/natGateways/egr1-natgw"
	reqs, err := convertServiceDTOsToServiceRequests([]ServiceDTO{
		{Service: "egr1-natgw", ServiceType: Outbound, PublicNatGateway: NatGatewayDTO{ID: natID}},
	}, Config{SubscriptionID: "sub", ResourceGroup: "rg", VNetName: "vnet"})
	assert.NoError(t, err)
	assert.Len(t, reqs, 1)
	if assert.NotNil(t, reqs[0].Service.Properties.PublicNatGatewayID) {
		assert.Equal(t, natID, *reqs[0].Service.Properties.PublicNatGatewayID)
	}
}

func TestConvertServiceDTOsToServiceRequests_UnknownServiceTypeErrors(t *testing.T) {
	_, err := convertServiceDTOsToServiceRequests([]ServiceDTO{
		{Service: "x", ServiceType: ServiceType("")},
	}, Config{SubscriptionID: "sub", ResourceGroup: "rg", VNetName: "vnet"})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unknown ServiceType")
}

func TestExtractResourceChildName(t *testing.T) {
	id := "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/loadBalancers/lb1/backendAddressPools/pool1"
	assert.Equal(t, "pool1", extractResourceChildName(id, "backendAddressPools"))
	assert.Equal(t, "", extractResourceChildName("/subscriptions/sub/loadBalancers/lb1", "backendAddressPools"))
	assert.Equal(t, "", extractResourceChildName("", "backendAddressPools"))
}

func TestCreateOrUpdateManagedPublicIP_EmptyName(t *testing.T) {
	dt := &DiffTracker{}
	result, err := dt.createOrUpdateManagedPublicIP(context.Background(), armnetwork.PublicIPAddress{})
	assert.Nil(t, result)
	assert.ErrorContains(t, err, "pip name is empty")
}

func TestUpdateServiceLoadBalancerStatus_PreservesDualStackAndHostname(t *testing.T) {
	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns", UID: "uid-1"},
		Status: v1.ServiceStatus{
			LoadBalancer: v1.LoadBalancerStatus{
				Ingress: []v1.LoadBalancerIngress{
					{IP: "2001:db8::1"},
					{Hostname: "example.com"},
				},
			},
		},
	}
	kubeClient := fake.NewSimpleClientset(svc)
	dt := &DiffTracker{kubeClient: kubeClient}

	err := dt.updateServiceLoadBalancerStatus(context.Background(), inboundServiceName("uid-1"), "10.0.0.1")
	assert.NoError(t, err)

	got, err := kubeClient.CoreV1().Services("ns").Get(context.Background(), "svc", metav1.GetOptions{})
	assert.NoError(t, err)
	var ips, hosts []string
	for _, ing := range got.Status.LoadBalancer.Ingress {
		if ing.IP != "" {
			ips = append(ips, ing.IP)
		}
		if ing.Hostname != "" {
			hosts = append(hosts, ing.Hostname)
		}
	}
	assert.Contains(t, ips, "10.0.0.1")
	assert.Contains(t, ips, "2001:db8::1")
	assert.Contains(t, hosts, "example.com")
}

func TestUpdateServiceLoadBalancerStatus_ReplacesStaleSameFamily(t *testing.T) {
	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns", UID: "uid-2"},
		Status: v1.ServiceStatus{
			LoadBalancer: v1.LoadBalancerStatus{
				Ingress: []v1.LoadBalancerIngress{{IP: "10.0.0.9"}},
			},
		},
	}
	kubeClient := fake.NewSimpleClientset(svc)
	dt := &DiffTracker{kubeClient: kubeClient}

	err := dt.updateServiceLoadBalancerStatus(context.Background(), inboundServiceName("uid-2"), "10.0.0.1")
	assert.NoError(t, err)

	got, err := kubeClient.CoreV1().Services("ns").Get(context.Background(), "svc", metav1.GetOptions{})
	assert.NoError(t, err)
	var ips []string
	for _, ing := range got.Status.LoadBalancer.Ingress {
		ips = append(ips, ing.IP)
	}
	assert.Equal(t, []string{"10.0.0.1"}, ips)
}

// TestConvertServiceDTOsToServiceRequests_VNetResourceGroup verifies that the backend-pool VNet
// reference uses the configured VNet resource group (for BYO-VNet clusters), falling back to the
// cluster resource group when it is unset.
func TestConvertServiceDTOsToServiceRequests_VNetResourceGroup(t *testing.T) {
	dtos := []ServiceDTO{{
		Service:     "svc-lb",
		ServiceType: Inbound,
		LoadBalancerBackendPools: []LoadBalancerBackendPoolDTO{
			{ID: "/subscriptions/sub/resourceGroups/cluster-rg/providers/Microsoft.Network/loadBalancers/svc-lb/backendAddressPools/svc-lb"},
		},
	}}
	vnetID := func(c Config) string {
		reqs, err := convertServiceDTOsToServiceRequests(dtos, c)
		assert.NoError(t, err)
		return *reqs[0].Service.Properties.LoadBalancerBackendPools[0].Properties.VirtualNetwork.ID
	}

	assert.Contains(t,
		vnetID(Config{SubscriptionID: "sub", ResourceGroup: "cluster-rg", VNetName: "vnet", VNetResourceGroup: "network-rg"}),
		"/resourceGroups/network-rg/", "a configured VNet resource group must be honored")
	assert.Contains(t,
		vnetID(Config{SubscriptionID: "sub", ResourceGroup: "cluster-rg", VNetName: "vnet"}),
		"/resourceGroups/cluster-rg/", "an unset VNet resource group must fall back to the cluster resource group")
}

// serviceListerWith builds a Service lister seeded with the given services by adding them
// directly to the informer indexer, so no informer needs to be started.
func serviceListerWith(t *testing.T, svcs ...*v1.Service) corelisters.ServiceLister {
	t.Helper()
	factory := informers.NewSharedInformerFactory(fake.NewSimpleClientset(), 0)
	indexer := factory.Core().V1().Services().Informer().GetIndexer()
	for _, s := range svcs {
		if err := indexer.Add(s); err != nil {
			t.Fatalf("seed service lister: %v", err)
		}
	}
	return factory.Core().V1().Services().Lister()
}

// trackService records a namespace/name for a UID so getServiceBySGWName can resolve it through
// the lister, mirroring what EnsureLoadBalancer populates on the ServiceConfig.
func (dt *DiffTracker) trackService(uid, namespace, name string) {
	serviceName := inboundServiceName(uid)
	dt.pendingServiceOps[serviceName] = &ServiceOperationState{
		ServiceName: serviceName,
		Config:      ServiceConfig{ServiceName: serviceName, IsInbound: true, Namespace: namespace, Name: name},
	}
}

func TestGetServiceBySGWName_RejectsInvalidNamesBeforeReadingState(t *testing.T) {
	for _, tc := range []struct {
		name        string
		serviceName string
	}{
		{name: "empty"},
		{name: "missing suffix", serviceName: "payments"},
		{name: "empty inbound identity", serviceName: "-lb"},
		{name: "outbound", serviceName: outboundServiceName("payments")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dt := newTestDiffTracker()
			dt.mu.Lock()
			var svc *v1.Service
			var err error
			done := make(chan struct{})
			go func() {
				svc, err = dt.getServiceBySGWName(context.Background(), tc.serviceName)
				close(done)
			}()

			returnedWithoutLock := false
			select {
			case <-done:
				returnedWithoutLock = true
			case <-time.After(5 * time.Second):
			}
			dt.mu.Unlock()
			<-done

			assert.True(t, returnedWithoutLock, "invalid names must not wait for tracker state")
			assert.Nil(t, svc)
			assert.ErrorContains(t, err, "invalid inbound ServiceGateway name")
		})
	}
}

func TestGetServiceBySGWName_ResolvesThroughListerWithoutList(t *testing.T) {
	svc := &v1.Service{ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns", UID: "uid-1"}}
	dt := newTestDiffTracker()
	// Empty clientset: a List fallback would find nothing, so a successful resolve means the
	// cached lister answered the read.
	dt.kubeClient = fake.NewSimpleClientset()
	dt.serviceLister = serviceListerWith(t, svc)
	dt.trackService("uid-1", "ns", "svc")

	got, err := dt.getServiceBySGWName(context.Background(), inboundServiceName("uid-1"))
	assert.NoError(t, err)
	if assert.NotNil(t, got) {
		assert.Equal(t, "uid-1", string(got.UID))
	}
}

func TestGetServiceBySGWName_UIDMismatchReturnsNotFound(t *testing.T) {
	// The lister holds a different Service at the recorded namespace/name (a recreation that
	// reused the name). A clientset copy carrying the expected UID exists at another
	// namespace/name so a UID mismatch resolves to NotFound rather than falling through to the
	// List scan and returning it.
	current := &v1.Service{ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns", UID: "uid-current"}}
	stale := &v1.Service{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "ns", UID: "uid-expected"}}
	dt := newTestDiffTracker()
	dt.kubeClient = fake.NewSimpleClientset(stale)
	dt.serviceLister = serviceListerWith(t, current)
	dt.trackService("uid-expected", "ns", "svc")

	got, err := dt.getServiceBySGWName(context.Background(), inboundServiceName("uid-expected"))
	assert.Nil(t, got)
	assert.True(t, apierrors.IsNotFound(err), "UID mismatch must surface as NotFound, got %v", err)
}

func TestGetServiceBySGWName_NilListerFallsBackToApiserverGet(t *testing.T) {
	svc := &v1.Service{ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns", UID: "uid-1"}}
	dt := newTestDiffTracker()
	dt.kubeClient = fake.NewSimpleClientset(svc)
	dt.serviceLister = nil
	dt.trackService("uid-1", "ns", "svc")

	got, err := dt.getServiceBySGWName(context.Background(), inboundServiceName("uid-1"))
	assert.NoError(t, err)
	if assert.NotNil(t, got) {
		assert.Equal(t, "uid-1", string(got.UID))
	}
}

func TestGetServiceBySGWName_UnknownIdentityFallsBackToList(t *testing.T) {
	svc := &v1.Service{ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns", UID: "uid-1"}}
	dt := newTestDiffTracker()
	dt.kubeClient = fake.NewSimpleClientset(svc)
	dt.serviceLister = serviceListerWith(t) // lister present but empty

	got, err := dt.getServiceBySGWName(context.Background(), inboundServiceName("uid-1"))
	assert.NoError(t, err)
	if assert.NotNil(t, got) {
		assert.Equal(t, "uid-1", string(got.UID))
	}
}

func TestGetServiceBySGWName_ColdListerCacheFallsBackToApiserverGet(t *testing.T) {
	// The Service exists on the apiserver but the lister cache has not observed it yet. The
	// read must fall back rather than reporting a false NotFound.
	svc := &v1.Service{ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns", UID: "uid-1"}}
	dt := newTestDiffTracker()
	dt.kubeClient = fake.NewSimpleClientset(svc)
	dt.serviceLister = serviceListerWith(t) // empty cache
	dt.trackService("uid-1", "ns", "svc")

	got, err := dt.getServiceBySGWName(context.Background(), inboundServiceName("uid-1"))
	assert.NoError(t, err)
	if assert.NotNil(t, got) {
		assert.Equal(t, "uid-1", string(got.UID))
	}
}

func TestUpdateServiceLoadBalancerStatus_PreservesLiveIngressWithStaleLister(t *testing.T) {
	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns", UID: "uid-1"},
		Status: v1.ServiceStatus{
			LoadBalancer: v1.LoadBalancerStatus{
				Ingress: []v1.LoadBalancerIngress{
					{IP: "2001:db8::1"},
					{Hostname: "example.com"},
				},
			},
		},
	}
	cached := svc.DeepCopy()
	cached.Status.LoadBalancer.Ingress = nil
	kube := fake.NewSimpleClientset(svc)
	dt := newTestDiffTracker()
	dt.kubeClient = kube
	dt.serviceLister = serviceListerWith(t, cached)
	dt.trackService("uid-1", "ns", "svc")

	for range 2 {
		assert.NoError(t, dt.updateServiceLoadBalancerStatus(context.Background(), ServiceName(svc), "10.0.0.1"))
	}
	assert.Zero(t, serviceLists(kube))
	assert.Equal(t, 1, statusWrites(kube), "the second publication is a no-op against live status")
	got, err := kube.CoreV1().Services("ns").Get(context.Background(), "svc", metav1.GetOptions{})
	if assert.NoError(t, err) {
		assert.Equal(t, []v1.LoadBalancerIngress{{IP: "2001:db8::1"}, {Hostname: "example.com"}, {IP: "10.0.0.1"}}, got.Status.LoadBalancer.Ingress)
	}
}

func TestUpdateServiceLoadBalancerStatus_RechecksServiceOnConflict(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		t.Run(fmt.Sprintf("replaced=%t", replaced), func(t *testing.T) {
			svc := newInboundService("uid-1")
			svc.ResourceVersion = "1"
			kube := fake.NewSimpleClientset(svc)
			dt := newTestDiffTracker()
			dt.kubeClient = kube
			dt.serviceLister = serviceListerWith(t, svc)
			dt.trackService(string(svc.UID), svc.Namespace, svc.Name)
			changed := svc.DeepCopy()
			changed.ResourceVersion = "2"
			changed.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{Hostname: "concurrent.example"}}
			if replaced {
				changed.UID = "uid-2"
			}
			var versions []string
			kube.PrependReactor("update", "services", func(action k8stesting.Action) (bool, runtime.Object, error) {
				written := action.(k8stesting.UpdateAction).GetObject().(*v1.Service)
				versions = append(versions, written.ResourceVersion)
				if len(versions) == 1 {
					if err := kube.Tracker().Update(v1.SchemeGroupVersion.WithResource("services"), changed, svc.Namespace); err != nil {
						return true, nil, err
					}
					return true, nil, apierrors.NewConflict(v1.Resource("services"), svc.Name, errors.New("changed"))
				}
				return false, nil, nil
			})

			err := dt.updateServiceLoadBalancerStatus(context.Background(), ServiceName(svc), "10.0.0.1")
			want := changed.Status.LoadBalancer.Ingress
			if replaced {
				assert.True(t, apierrors.IsNotFound(err))
				assert.Equal(t, []string{"1"}, versions)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, []string{"1", "2"}, versions)
				want = append(want, v1.LoadBalancerIngress{IP: "10.0.0.1"})
			}
			got, err := kube.CoreV1().Services(svc.Namespace).Get(context.Background(), svc.Name, metav1.GetOptions{})
			if assert.NoError(t, err) {
				assert.Equal(t, want, got.Status.LoadBalancer.Ingress)
			}
		})
	}
}

// TestRemoveServiceLoadBalancerIngressIP_ReadsPastTheInformerCache pins that the withdrawal reads
// the Service from the API server: a cache that has not yet observed the published address must not
// hide it.
func TestRemoveServiceLoadBalancerIngressIP_ReadsPastTheInformerCache(t *testing.T) {
	live := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns", UID: "uid-1"},
		Status:     v1.ServiceStatus{LoadBalancer: v1.LoadBalancerStatus{Ingress: []v1.LoadBalancerIngress{{IP: "20.1.2.3"}}}},
	}
	cached := live.DeepCopy()
	cached.Status.LoadBalancer.Ingress = nil
	kube := fake.NewSimpleClientset(live)
	dt := newTestDiffTracker()
	dt.kubeClient = kube
	dt.serviceLister = serviceListerWith(t, cached)
	dt.trackService("uid-1", "ns", "svc")

	_, err := dt.removeServiceLoadBalancerIngressIP(context.Background(), inboundServiceName("uid-1"), "20.1.2.3", "")
	assert.NoError(t, err)

	assert.Zero(t, serviceLists(kube), "the Service must be read by name, not by listing every Service")
	got, err := kube.CoreV1().Services("ns").Get(context.Background(), "svc", metav1.GetOptions{})
	if assert.NoError(t, err) {
		assert.Empty(t, got.Status.LoadBalancer.Ingress)
	}
}

// TestRemoveServiceLoadBalancerIngressIP_FallsBackToListWhenTheReadFails pins that a transient
// failure to read the Service by namespace/name falls back to the UID scan instead of failing.
func TestRemoveServiceLoadBalancerIngressIP_FallsBackToListWhenTheReadFails(t *testing.T) {
	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns", UID: "uid-1"},
		Status:     v1.ServiceStatus{LoadBalancer: v1.LoadBalancerStatus{Ingress: []v1.LoadBalancerIngress{{IP: "20.1.2.3"}}}},
	}
	kube := fake.NewSimpleClientset(svc)
	kube.PrependReactor("get", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver unavailable")
	})
	dt := newTestDiffTracker()
	dt.kubeClient = kube
	dt.trackService("uid-1", "ns", "svc")

	_, err := dt.removeServiceLoadBalancerIngressIP(context.Background(), inboundServiceName("uid-1"), "20.1.2.3", "")
	assert.NoError(t, err)

	got, err := kube.Tracker().Get(v1.SchemeGroupVersion.WithResource("services"), "ns", "svc")
	if assert.NoError(t, err) {
		assert.Empty(t, got.(*v1.Service).Status.LoadBalancer.Ingress)
	}
}

// TestRemoveServiceLoadBalancerIngressIP_KeepsAConcurrentStatusWrite pins that the withdrawal never
// overwrites a status write that lands between its read and its write: the API server rejects the
// write as a conflict, and the withdrawal re-reads the Service and removes only its address.
func TestRemoveServiceLoadBalancerIngressIP_KeepsAConcurrentStatusWrite(t *testing.T) {
	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns", UID: "uid-1", ResourceVersion: "1"},
		Status: v1.ServiceStatus{LoadBalancer: v1.LoadBalancerStatus{
			Ingress: []v1.LoadBalancerIngress{{IP: "2001:db8::ab"}, {IP: "20.1.2.3"}},
		}},
	}
	kube := fake.NewSimpleClientset(svc)
	services := v1.SchemeGroupVersion.WithResource("services")
	concurrentWrite := true
	kube.PrependReactor("update", "services", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if concurrentWrite {
			concurrentWrite = false
			changed := svc.DeepCopy()
			changed.ResourceVersion = "2"
			changed.Status.LoadBalancer.Ingress[0].IP = "2001:0DB8:0:0:0:0:0:AB"
			changed.Status.LoadBalancer.Ingress = append(changed.Status.LoadBalancer.Ingress, v1.LoadBalancerIngress{Hostname: "example.com"})
			if err := kube.Tracker().Update(services, changed, "ns"); err != nil {
				return true, nil, err
			}
		}
		// Like the API server, reject a write that carries an outdated resourceVersion.
		stored, err := kube.Tracker().Get(services, "ns", "svc")
		if err != nil {
			return true, nil, err
		}
		written := action.(k8stesting.UpdateAction).GetObject().(*v1.Service)
		if written.ResourceVersion != "" && written.ResourceVersion != stored.(*v1.Service).ResourceVersion {
			return true, nil, apierrors.NewConflict(v1.Resource("services"), "svc", errors.New("the object has been modified"))
		}
		return false, nil, nil
	})
	dt := newTestDiffTracker()
	dt.kubeClient = kube
	dt.trackService("uid-1", "ns", "svc")

	_, err := dt.removeServiceLoadBalancerIngressIP(context.Background(), inboundServiceName("uid-1"),
		"2001:db8::ab", "2001:0DB8:0:0:0:0:0:AB")
	assert.NoError(t, err)

	got, err := kube.CoreV1().Services("ns").Get(context.Background(), "svc", metav1.GetOptions{})
	if assert.NoError(t, err) {
		assert.Equal(t, []v1.LoadBalancerIngress{{IP: "20.1.2.3"}, {Hostname: "example.com"}}, got.Status.LoadBalancer.Ingress)
	}
}

func TestRemoveServiceLoadBalancerIngressIP_RechecksConfirmedAddressOnConflict(t *testing.T) {
	svc := deletionTestService()
	svc.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: "2001:db8::1"}}
	kube := fake.NewSimpleClientset(svc)
	kube.PrependReactor("update", "services", func(a k8stesting.Action) (bool, runtime.Object, error) {
		changed := svc.DeepCopy()
		changed.Status.LoadBalancer.Ingress = append(changed.Status.LoadBalancer.Ingress, v1.LoadBalancerIngress{IP: "2001:0DB8::AB"})
		if err := kube.Tracker().Update(a.GetResource(), changed, svc.Namespace); err != nil {
			return true, nil, err
		}
		return true, nil, apierrors.NewConflict(v1.Resource("services"), svc.Name, errors.New("ingress changed"))
	})
	dt := newTestDiffTracker()
	dt.kubeClient = kube
	dt.trackService(string(svc.UID), svc.Namespace, svc.Name)

	advertised, err := dt.removeServiceLoadBalancerIngressIP(t.Context(), ServiceName(svc), "2001:db8::1", "2001:db8::ab")
	assert.ErrorContains(t, err, "does not confirm")
	assert.Equal(t, "2001:db8::ab", advertised)
	assert.Equal(t, 1, statusWrites(kube), "the conflicting read must stop a second withdrawal")
}

type fixedStatusTransport struct {
	status int
	header http.Header
}

func (t fixedStatusTransport) Do(req *http.Request) (*http.Response, error) {
	header := t.header
	if header == nil {
		header = http.Header{}
	}
	header.Set("Content-Type", "application/json")
	return &http.Response{
		StatusCode: t.status,
		Status:     http.StatusText(t.status),
		Header:     header,
		Body:       io.NopCloser(bytes.NewReader([]byte(`{}`))),
		Request:    req,
	}, nil
}

type fakeCredential struct{}

func (fakeCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "fake", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

func newServiceGatewayClient(t *testing.T, status int, header http.Header) servicegatewayclient.Interface {
	t.Helper()
	client, err := servicegatewayclient.New("subscription", fakeCredential{}, &arm.ClientOptions{
		ClientOptions: azcore.ClientOptions{Transport: fixedStatusTransport{status: status, header: header}},
	})
	if err != nil {
		t.Fatalf("building ServiceGateway client: %v", err)
	}
	return client
}

// TestServiceGatewayClientUpdatesAreSynchronous drives the real ServiceGateway client through the
// provider wrappers: NRP's synchronous 200 OK is a success, while a 200 that names an error code
// and a 409 reach the caller as the client's ResponseError.
func TestServiceGatewayClientUpdatesAreSynchronous(t *testing.T) {
	ctx := context.Background()

	for name, tc := range map[string]struct {
		status  int
		header  http.Header
		wantErr bool
	}{
		"200 OK succeeds": {status: http.StatusOK},
		"200 naming an error code fails": {
			status:  http.StatusOK,
			header:  http.Header{"X-Ms-Error-Code": []string{"OperationFailed"}},
			wantErr: true,
		},
		"409 Conflict fails": {status: http.StatusConflict, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			mockFactory := mock_azclient.NewMockClientFactory(ctrl)
			mockFactory.EXPECT().GetServiceGatewayClient().Return(newServiceGatewayClient(t, tc.status, tc.header)).AnyTimes()
			dt := &DiffTracker{networkClientFactory: mockFactory, config: testConfig()}

			for operation, err := range map[string]error{
				"UpdateServices":         dt.updateNRPServices(ctx, "sgw", armnetwork.ServiceGatewayUpdateServicesRequest{}),
				"UpdateAddressLocations": dt.updateNRPAddressLocations(ctx, "sgw", armnetwork.ServiceGatewayUpdateAddressLocationsRequest{}),
			} {
				if !tc.wantErr {
					assert.NoError(t, err, operation)
					continue
				}
				var respErr *azcore.ResponseError
				if assert.ErrorAs(t, err, &respErr, operation) {
					assert.Equal(t, tc.status, respErr.StatusCode, operation)
				}
			}
		})
	}
}

// serviceClientWithTypeFieldSelector returns a fake clientset whose Service List honours a
// spec.type field selector the way the apiserver does. The default fake tracker ignores field
// selectors, so without this a filtered List is indistinguishable from an unfiltered one.
func serviceClientWithTypeFieldSelector(services ...*v1.Service) *fake.Clientset {
	c := fake.NewSimpleClientset()
	c.PrependReactor("list", "services", func(action k8stesting.Action) (bool, runtime.Object, error) {
		out := &v1.ServiceList{}
		wantType, filtered := action.(k8stesting.ListAction).GetListRestrictions().Fields.RequiresExactMatch("spec.type")
		for _, svc := range services {
			if filtered && string(svc.Spec.Type) != wantType {
				continue
			}
			out.Items = append(out.Items, *svc)
		}
		return true, out, nil
	})
	return c
}

func TestGetServiceByUIDViaList_ReadErrors(t *testing.T) {
	t.Run("missing client", func(t *testing.T) {
		dt := &DiffTracker{}
		svc, err := dt.getServiceByUIDViaList(context.Background(), "uid")
		assert.Nil(t, svc)
		assert.EqualError(t, err, "getServiceByUIDViaList: no Kubernetes client")
	})

	t.Run("list failure", func(t *testing.T) {
		listErr := errors.New("list unavailable")
		kube := fake.NewSimpleClientset()
		kube.PrependReactor("list", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, listErr
		})
		dt := &DiffTracker{kubeClient: kube}
		svc, err := dt.getServiceByUIDViaList(context.Background(), "uid")
		assert.Nil(t, svc)
		assert.EqualError(t, err, "getServiceByUIDViaList: list failed: list unavailable")
		assert.ErrorIs(t, err, listErr)
	})
}

// TestGetServiceByUIDViaList_FindsServiceRetypedAwayFromLoadBalancer pins that the UID scan is not
// narrowed by spec.type. Retyping a LoadBalancer to ClusterIP is a normal way to decommission it,
// and the delete that follows still has to tear down the PIP/LB and strip the finalizer. Hiding
// such a Service makes callers read the NotFound as "gone". The LoadBalancer case is the control.
func TestGetServiceByUIDViaList_FindsServiceRetypedAwayFromLoadBalancer(t *testing.T) {
	retyped := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "was-lb", Namespace: "ns", UID: "uid-retyped"},
		Spec:       v1.ServiceSpec{Type: v1.ServiceTypeClusterIP},
	}
	stillLB := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "still-lb", Namespace: "ns", UID: "uid-lb"},
		Spec:       v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
	}

	dt := newTestDiffTracker()
	// No namespace/name recorded for either UID, so both reads take the List scan.
	dt.kubeClient = serviceClientWithTypeFieldSelector(retyped, stillLB)

	got, err := dt.getServiceBySGWName(context.Background(), inboundServiceName("uid-retyped"))
	assert.NoError(t, err,
		"a Service retyped away from LoadBalancer must still resolve: the tracker still owns its finalizer and Azure resources")
	if assert.NotNil(t, got) {
		assert.Equal(t, "uid-retyped", string(got.UID))
	}

	gotLB, err := dt.getServiceBySGWName(context.Background(), inboundServiceName("uid-lb"))
	assert.NoError(t, err, "control: a LoadBalancer Service resolves regardless of the selector")
	if assert.NotNil(t, gotLB) {
		assert.Equal(t, "uid-lb", string(gotLB.UID))
	}
}

type armNetworkTransportFunc func(*http.Request) (*http.Response, error)

func (f armNetworkTransportFunc) Do(req *http.Request) (*http.Response, error) { return f(req) }

func TestGetNatGatewayByID(t *testing.T) {
	const resourceID = "/subscriptions/sub/resourceGroups/byo-rg/providers/Microsoft.Network/natGateways/payments"
	response := byoNATGateway("payments")
	response.ID = ptr.To("/subscriptions/sub/resourceGroups/BYO-RG/providers/Microsoft.Network/natGateways/Payments")
	response.Name = ptr.To("Payments")

	for _, tc := range []struct {
		name      string
		status    int
		resource  *armnetwork.NatGateway
		invalidID bool
		canceled  bool
		wantErr   bool
		wantCalls int
	}{
		{name: "returns the Azure response unchanged", status: http.StatusOK, resource: response, wantCalls: 1},
		{name: "an empty successful response is a non-nil resource", status: http.StatusOK, resource: &armnetwork.NatGateway{}, wantCalls: 1},
		{name: "not found", status: http.StatusNotFound, wantCalls: 1},
		{name: "read forbidden", status: http.StatusForbidden, wantErr: true, wantCalls: 1},
		{name: "server error", status: http.StatusInternalServerError, wantErr: true, wantCalls: 1},
		{name: "invalid ARM ID", invalidID: true, wantErr: true},
		{name: "canceled context", canceled: true, wantErr: true, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type contextKey struct{}
			ctx, cancel := context.WithCancel(context.WithValue(context.Background(), contextKey{}, "requested"))
			defer cancel()
			if tc.canceled {
				cancel()
			}
			calls := 0
			client, err := natgatewayclient.New("sub", fakeCredential{}, &arm.ClientOptions{
				ClientOptions: azcore.ClientOptions{
					Retry: policy.RetryOptions{MaxRetries: -1},
					Transport: armNetworkTransportFunc(func(req *http.Request) (*http.Response, error) {
						calls++
						assert.Equal(t, http.MethodGet, req.Method)
						assert.Equal(t, resourceID, req.URL.Path)
						assert.Equal(t, "requested", req.Context().Value(contextKey{}))
						if err := req.Context().Err(); err != nil {
							return nil, err
						}
						body := []byte(`{"error":{"code":"TestError","message":"test error"}}`)
						if tc.status == http.StatusOK {
							var marshalErr error
							body, marshalErr = json.Marshal(tc.resource)
							if marshalErr != nil {
								return nil, marshalErr
							}
						}
						return &http.Response{
							StatusCode: tc.status,
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       io.NopCloser(bytes.NewReader(body)),
							Request:    req,
						}, nil
					}),
				},
			})
			if !assert.NoError(t, err) {
				return
			}
			ctrl := gomock.NewController(t)
			factory := mock_azclient.NewMockClientFactory(ctrl)
			id := resourceID
			if tc.invalidID {
				id = "not-an-arm-id"
			} else {
				factory.EXPECT().GetNatGatewayClient().Return(client).Times(1)
			}
			dt := &DiffTracker{networkClientFactory: factory, config: testConfig()}
			got, exists, err := dt.getNatGatewayByID(ctx, id)
			if tc.wantErr {
				assert.Error(t, err)
				if tc.canceled {
					assert.ErrorIs(t, err, context.Canceled)
				} else if tc.status >= http.StatusBadRequest {
					var responseErr *azcore.ResponseError
					if assert.ErrorAs(t, err, &responseErr) {
						assert.Equal(t, tc.status, responseErr.StatusCode)
					}
				}
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tc.resource != nil, exists)
			assert.Equal(t, tc.resource, got)
			assert.Equal(t, tc.wantCalls, calls)
		})
	}
}

func initialNATPutError(err error) error {
	var responseErr *azcore.ResponseError
	if !errors.As(err, &responseErr) || responseErr.RawResponse != nil {
		return err
	}
	result := *responseErr
	result.RawResponse = &http.Response{
		StatusCode: result.StatusCode, Request: &http.Request{Method: http.MethodPut},
	}
	return &result
}

func TestResponseForMethod(t *testing.T) {
	assert.False(t, isResponseForMethod(nil, http.MethodPut))
	assert.False(t, isResponseForMethod(&azcore.ResponseError{StatusCode: http.StatusForbidden}, http.MethodPut))
	assert.False(t, isResponseForMethod(&azcore.ResponseError{RawResponse: &http.Response{}}, http.MethodPut))
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete} {
		err := &azcore.ResponseError{StatusCode: http.StatusForbidden,
			RawResponse: &http.Response{Request: &http.Request{Method: method}}}
		assert.Equal(t, method == http.MethodPut, isResponseForMethod(err, http.MethodPut))
		assert.Equal(t, method == http.MethodDelete, isResponseForMethod(err, http.MethodDelete))
		assert.Equal(t, method == http.MethodPut, isLinkRefusal(err))
	}
}

func TestPublicIPConditionalDeletion(t *testing.T) {
	for _, pipName := range []string{"payments-lb-pip", "payments-natgw-pip", "payments-natgw-pip-v6"} {
		t.Run(pipName, func(t *testing.T) {
			for _, tc := range []struct {
				name                  string
				wantGets, wantDeletes int
				wantPolls             int
				wantDeleted, wantGone bool
				wantStatus            int
				wantErrText           string
				callerRetries         bool
			}{
				{name: "unchanged", wantGets: 1, wantDeletes: 1, wantDeleted: true, wantGone: true},
				{name: "stale version is returned", wantGets: 1, wantDeletes: 1, wantStatus: http.StatusPreconditionFailed},
				{name: "version changed", callerRetries: true, wantGets: 2, wantDeletes: 2, wantDeleted: true, wantGone: true},
				{name: "owner changed on retry", callerRetries: true, wantGets: 2, wantDeletes: 2, wantStatus: http.StatusPreconditionFailed},
				{name: "owner changed", callerRetries: true, wantGets: 2, wantDeletes: 1},
				{name: "owner removed", callerRetries: true, wantGets: 2, wantDeletes: 1},
				{name: "replacement", callerRetries: true, wantGets: 2, wantDeletes: 1},
				{name: "ambiguous delete with replacement", callerRetries: true, wantGets: 2, wantDeletes: 2},
				{name: "already deleted", wantGets: 1, wantDeletes: 1, wantDeleted: true, wantGone: true},
				{name: "two conflicts", callerRetries: true, wantGets: 2, wantDeletes: 2, wantStatus: http.StatusPreconditionFailed},
				{name: "server retry", wantGets: 1, wantDeletes: 2, wantDeleted: true, wantGone: true},
				{name: "server failure", wantGets: 1, wantDeletes: 4, wantStatus: http.StatusInternalServerError},
				{name: "poll success", wantGets: 1, wantDeletes: 1, wantPolls: 1, wantDeleted: true, wantGone: true},
				{name: "poll retry", wantGets: 1, wantDeletes: 1, wantPolls: 2, wantDeleted: true, wantGone: true},
				{name: "poll precondition failure", wantGets: 1, wantDeletes: 1, wantPolls: 1, wantStatus: http.StatusPreconditionFailed},
				{name: "missing etag", wantGets: 1, wantErrText: "usable ETag"},
				{name: "wildcard etag", wantGets: 1, wantErrText: "usable ETag"},
				{name: "etag lost on refresh", callerRetries: true, wantGets: 2, wantDeletes: 1, wantErrText: "usable ETag"},
				{name: "refresh forbidden", callerRetries: true, wantGets: 2, wantDeletes: 1, wantStatus: http.StatusForbidden},
				{name: "gone on refresh", callerRetries: true, wantGets: 2, wantDeletes: 1, wantGone: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					live := &armnetwork.PublicIPAddress{
						Name: ptr.To(pipName), Etag: ptr.To(`W/"v1"`),
						Tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To(consts.ServiceGatewayManagedTagValue)},
					}
					switch tc.name {
					case "missing etag":
						live.Etag = nil
					case "wildcard etag":
						live.Etag = ptr.To("*")
					}
					gets, deletes, polls := 0, 0, 0
					lastReadETag := ""
					transport := armNetworkTransportFunc(func(req *http.Request) (*http.Response, error) {
						status := http.StatusOK
						headers := http.Header{"Content-Type": {"application/json"}}
						var value any
						if strings.HasSuffix(req.URL.Path, "/operations/pip-delete") {
							polls++
							assert.Equal(t, http.MethodGet, req.Method)
							assert.Equal(t, lastReadETag, req.Header.Get("If-Match"))
							if tc.name == "poll precondition failure" {
								status = http.StatusPreconditionFailed
							} else if tc.name == "poll retry" && polls == 1 {
								status = http.StatusInternalServerError
							} else {
								live = nil
								value = map[string]string{"status": "Succeeded"}
							}
						} else {
							assert.Contains(t, req.URL.Path, "/resourceGroups/rg/providers/Microsoft.Network/publicIPAddresses/"+pipName)
							switch req.Method {
							case http.MethodGet:
								gets++
								assert.Empty(t, req.Header.Get("If-Match"), "ownership refresh must not reuse the DELETE's precondition")
								if tc.name == "gone on refresh" && gets == 2 {
									live = nil
								}
								if tc.name == "refresh forbidden" && gets == 2 {
									status = http.StatusForbidden
								} else if live == nil {
									status = http.StatusNotFound
								} else {
									lastReadETag = derefString(live.Etag)
									value = live
								}
							case http.MethodDelete:
								deletes++
								assert.Equal(t, lastReadETag, req.Header.Get("If-Match"))
								if deletes == 1 {
									switch tc.name {
									case "stale version is returned", "version changed", "owner changed on retry", "refresh forbidden", "gone on refresh":
										live.Etag = ptr.To(`W/"v2"`)
									case "owner changed":
										live.Tags[consts.ServiceGatewayManagedTagKey] = ptr.To("other-owner")
										live.Etag = ptr.To(`W/"v2"`)
									case "owner removed":
										delete(live.Tags, consts.ServiceGatewayManagedTagKey)
										live.Etag = ptr.To(`W/"v2"`)
									case "replacement", "ambiguous delete with replacement":
										live = &armnetwork.PublicIPAddress{Name: ptr.To(pipName), Etag: ptr.To(`W/"replacement"`),
											Tags: map[string]*string{consts.ServiceGatewayManagedTagKey: ptr.To("other-owner")}}
									case "already deleted":
										live = nil
									case "etag lost on refresh":
										live.Etag = nil
									}
								}
								if tc.name == "two conflicts" {
									live.Etag = ptr.To(fmt.Sprintf(`W/"conflict-%d"`, deletes))
								}
								if tc.name == "owner changed on retry" && deletes == 2 {
									live.Tags[consts.ServiceGatewayManagedTagKey] = ptr.To("other-owner")
									live.Etag = ptr.To(`W/"v3"`)
								}
								switch {
								case tc.name == "server failure":
									status = http.StatusInternalServerError
								case (tc.name == "server retry" || tc.name == "ambiguous delete with replacement") && deletes == 1:
									status = http.StatusInternalServerError
								case live == nil:
									status = http.StatusNotFound
								case req.Header.Get("If-Match") != "" && req.Header.Get("If-Match") != derefString(live.Etag):
									status = http.StatusPreconditionFailed
								case strings.HasPrefix(tc.name, "poll "):
									status = http.StatusAccepted
									headers.Set("Azure-AsyncOperation", "https://management.azure.com/operations/pip-delete")
								default:
									live = nil
									status = http.StatusNoContent
								}
							default:
								t.Fatalf("unexpected request method %s", req.Method)
							}
						}
						if status >= 400 {
							value = map[string]any{"error": map[string]string{"code": http.StatusText(status), "message": "test response"}}
						}
						var body []byte
						if value != nil {
							var err error
							body, err = json.Marshal(value)
							if !assert.NoError(t, err) {
								return nil, err
							}
						}
						return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(bytes.NewReader(body)), Request: req}, nil
					})
					client, err := publicipaddressclient.New("sub", fakeCredential{}, &arm.ClientOptions{
						ClientOptions: azcore.ClientOptions{
							Transport: transport,
							Retry:     policy.RetryOptions{MaxRetries: 3, RetryDelay: time.Millisecond, MaxRetryDelay: time.Millisecond},
						},
					})
					if !assert.NoError(t, err) {
						return
					}
					ctrl := gomock.NewController(t)
					defer ctrl.Finish()
					factory := mock_azclient.NewMockClientFactory(ctrl)
					factory.EXPECT().GetPublicIPAddressClient().Return(client).AnyTimes()
					dt := &DiffTracker{config: testConfig(), networkClientFactory: factory}
					deleted, err := dt.deleteOwnedPublicIP(context.Background(), pipName)
					if tc.callerRetries {
						assert.False(t, deleted)
						assert.Equal(t, 1, gets, "a helper call must not refresh after a conflict")
						var responseErr *azcore.ResponseError
						if !assert.ErrorAs(t, err, &responseErr) {
							return
						}
						assert.Equal(t, http.StatusPreconditionFailed, responseErr.StatusCode)
						deleted, err = dt.deleteOwnedPublicIP(context.Background(), pipName)
					}
					assert.Equal(t, tc.wantDeleted, deleted)
					assert.Equal(t, tc.wantGone, live == nil)
					assert.Equal(t, tc.wantGets, gets)
					assert.Equal(t, tc.wantDeletes, deletes)
					assert.Equal(t, tc.wantPolls, polls)
					switch {
					case tc.wantErrText != "":
						assert.ErrorContains(t, err, tc.wantErrText)
					case tc.wantStatus != 0:
						var responseErr *azcore.ResponseError
						if assert.ErrorAs(t, err, &responseErr) {
							assert.Equal(t, tc.wantStatus, responseErr.StatusCode)
						}
					default:
						assert.NoError(t, err)
					}
					if live != nil && (tc.name == "owner changed" || tc.name == "owner changed on retry" || tc.name == "replacement" || tc.name == "ambiguous delete with replacement") {
						assert.Equal(t, "other-owner", derefString(live.Tags[consts.ServiceGatewayManagedTagKey]))
					}
					if live != nil && tc.name == "owner removed" {
						assert.NotContains(t, live.Tags, consts.ServiceGatewayManagedTagKey)
					}
				})
			}
		})
	}
}

func TestInboundPublicIPVersionedUpdate(t *testing.T) {
	const name = "svc-lb"
	for _, tc := range []struct {
		name     string
		replaced bool
		staleDNS bool
	}{
		{name: "clear IP tags with asynchronous completion"},
		{name: "concurrent edit", replaced: true},
		{name: "final GET contradicts DNS clear", staleDNS: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := testConfig()
			config.ClusterName = "cluster"
			config.EnableIPTagMutationForExistingPublicIP = true
			request := makeInboundConfig(80)
			if tc.staleDNS {
				request.DNSLabel = ptr.To("")
			} else {
				request.IPTags = map[string]string{}
			}
			desired, _, _, err := buildInboundServiceResources(name, request, config)
			if !assert.NoError(t, err) {
				return
			}
			current := nsgCopy(desired)
			current.Etag = ptr.To("current")
			current.Properties.IPAddress = ptr.To("192.0.2.10")
			current.Properties.DNSSettings = &armnetwork.PublicIPAddressDNSSettings{DomainNameLabel: ptr.To("old")}
			current.Properties.IPTags = ipTagsFromMap(map[string]string{"FirstPartyUsage": "/Prod"})
			current.Properties.IPConfiguration = &armnetwork.IPConfiguration{ID: ptr.To(inboundFrontendID(name, config))}
			current.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
			var methods []string
			transport := armNetworkTransportFunc(func(req *http.Request) (*http.Response, error) {
				methods = append(methods, req.Method)
				status := http.StatusOK
				headers := http.Header{"Content-Type": {"application/json"}}
				var response any = current
				switch req.Method {
				case http.MethodGet:
					assert.Empty(t, req.Header.Get("If-Match"))
					if req.URL.Path == "/operations/pip-update" {
						if tc.staleDNS {
							current.Properties.DNSSettings = &armnetwork.PublicIPAddressDNSSettings{DomainNameLabel: ptr.To("old")}
							current.Etag = ptr.To("concurrent")
						}
						response = map[string]string{"status": "Succeeded"}
					} else {
						assert.Equal(t, *desired.ID, req.URL.Path)
					}
				case http.MethodPut:
					assert.Equal(t, *desired.ID, req.URL.Path)
					assert.Equal(t, "current", req.Header.Get("If-Match"))
					var sent armnetwork.PublicIPAddress
					if err := json.NewDecoder(req.Body).Decode(&sent); err != nil {
						return nil, err
					}
					assert.True(t, ownsPublicIP(&sent))
					assert.Equal(t, "ns/svc", derefString(sent.Tags[consts.ServiceTagKey]))
					assert.Equal(t, "cluster", derefString(sent.Tags[consts.ClusterNameKey]))
					if assert.NotNil(t, sent.Properties) {
						if tc.staleDNS {
							assert.Nil(t, sent.Properties.DNSSettings)
							assert.Equal(t, current.Properties.IPTags, sent.Properties.IPTags)
						} else {
							assert.Equal(t, []*armnetwork.IPTag{}, sent.Properties.IPTags)
							assert.Equal(t, current.Properties.DNSSettings, sent.Properties.DNSSettings)
						}
					}
					if tc.replaced {
						status = http.StatusPreconditionFailed
					} else {
						status = http.StatusCreated
						headers.Set("Azure-AsyncOperation", "https://management.azure.com/operations/pip-update")
						current = sent
						current.Etag = ptr.To("new")
						response = map[string]any{"properties": map[string]string{"provisioningState": "Updating"}}
					}
				default:
					return nil, fmt.Errorf("unexpected request %s", req.Method)
				}
				if status >= 400 {
					response = map[string]any{"error": map[string]string{"code": http.StatusText(status), "message": "test response"}}
				}
				body, err := json.Marshal(response)
				if err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: status, Header: headers,
					Body: io.NopCloser(bytes.NewReader(body)), Request: req}, nil
			})
			client, err := publicipaddressclient.New("sub", fakeCredential{}, &arm.ClientOptions{
				ClientOptions: azcore.ClientOptions{Transport: transport, Retry: policy.RetryOptions{MaxRetries: -1}},
			})
			if !assert.NoError(t, err) {
				return
			}
			factory := mock_azclient.NewMockClientFactory(gomock.NewController(t))
			factory.EXPECT().GetPublicIPAddressClient().Return(client).AnyTimes()
			dt := &DiffTracker{networkClientFactory: factory, config: config}
			result, err := newTestServiceUpdater(dt).reconcileInboundPublicIP(context.Background(), desired, request, "ns/svc", nil, true)
			if tc.replaced {
				assert.Equal(t, []string{http.MethodGet, http.MethodPut}, methods)
				var conflict *azcore.ResponseError
				if assert.ErrorAs(t, err, &conflict) {
					assert.Equal(t, http.StatusPreconditionFailed, conflict.StatusCode)
				}
				assert.False(t, isTerminalError(err))
			} else if tc.staleDNS {
				assert.Equal(t, []string{http.MethodGet, http.MethodPut, http.MethodGet, http.MethodGet}, methods)
				assert.Nil(t, result)
				assert.ErrorContains(t, err, "did not confirm the requested metadata")
				assert.False(t, isTerminalError(err))
			} else if assert.NoError(t, err) && assert.NotNil(t, result) {
				assert.Equal(t, []string{http.MethodGet, http.MethodPut, http.MethodGet, http.MethodGet}, methods)
				assert.Equal(t, "new", derefString(result.Etag))
				assert.Equal(t, []*armnetwork.IPTag{}, result.Properties.IPTags)
			}
		})
	}
}

func TestInboundPublicIPWithdrawalPreservesOwnershipAndVersion(t *testing.T) {
	const address = "20.1.2.3"
	for _, tc := range []struct {
		name        string
		confirmed   string
		wantWrites  int
		wantDeletes int
		wantGone    bool
		wantErr     bool
	}{
		{name: "owned", wantWrites: 1, wantDeletes: 1, wantGone: true},
		{name: "failed LB", wantWrites: 1, wantDeletes: 1, wantGone: true},
		{name: "matching owners", wantWrites: 1, wantDeletes: 1, wantGone: true},
		{name: "foreign cluster"},
		{name: "foreign service"},
		{name: "another frontend"},
		{name: "untagged"},
		{name: "legacy marker"},
		{name: "missing ETag", wantErr: true},
		{name: "wildcard ETag", wantErr: true},
		{name: "owner changed after withdrawal", wantWrites: 1, wantDeletes: 1, wantErr: true},
		{name: "no allocated address", wantDeletes: 1, wantGone: true},
		{name: "no properties", wantDeletes: 1, wantGone: true},
		{name: "no properties after publication", confirmed: address, wantErr: true},
		{name: "changed address after publication", confirmed: address, wantErr: true},
		{name: "missing address after failed repair", confirmed: address, wantErr: true},
		{name: "pending allocation only", wantDeletes: 1, wantGone: true},
		{name: "confirmed address already withdrawn", confirmed: "20.1.2.4", wantDeletes: 1, wantGone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := deletionTestService()
			svc.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: address}, {IP: "2001:db8::1"}, {Hostname: "example.com"}}
			kube := fake.NewSimpleClientset(svc)
			serviceName := ServiceName(svc)
			pipName := PublicIPName(serviceName)
			live := publicIPWithAddress(address)
			switch tc.name {
			case "matching owners":
				live.Tags[consts.ClusterNameKey] = ptr.To("cluster")
				live.Tags[consts.ServiceTagKey] = ptr.To(svc.Namespace + "/" + svc.Name)
			case "foreign cluster":
				live.Tags[consts.LegacyClusterNameKey] = ptr.To("not-our-cluster")
			case "foreign service":
				live.Tags[consts.ServiceTagKey] = ptr.To("other/svc")
			case "another frontend":
				live.Properties.IPConfiguration = &armnetwork.IPConfiguration{ID: ptr.To(inboundFrontendID("other-lb", testConfig()))}
			case "untagged":
				live.Tags = nil
			case "legacy marker":
				live.Tags[consts.ServiceGatewayManagedTagKey] = ptr.To("inbound")
			case "missing ETag":
				live.Etag = nil
			case "wildcard ETag":
				live.Etag = ptr.To("*")
			case "no allocated address", "missing address after failed repair", "pending allocation only", "confirmed address already withdrawn":
				live.Properties.IPAddress = nil
			case "no properties", "no properties after publication":
				live.Properties = nil
			case "changed address after publication":
				live.Properties.IPAddress = ptr.To("20.1.2.4")
			}
			kube.PrependReactor("update", "services", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if tc.name == "owner changed after withdrawal" && action.GetSubresource() == "status" {
					live.Tags[consts.ServiceGatewayManagedTagKey] = ptr.To("customer")
					live.Etag = ptr.To(`W/"replacement-version"`)
				}
				return false, nil, nil
			})
			gets, deletes := 0, 0
			transport := armNetworkTransportFunc(func(req *http.Request) (*http.Response, error) {
				assert.Contains(t, req.URL.Path, "/publicIPAddresses/"+pipName)
				status := http.StatusOK
				var value any
				switch req.Method {
				case http.MethodGet:
					gets++
					assert.Empty(t, req.Header.Get("If-Match"))
					value = live
				case http.MethodDelete:
					deletes++
					assert.Equal(t, tc.wantWrites, statusWrites(kube))
					assert.Equal(t, `W/"pip-version"`, req.Header.Get("If-Match"))
					if req.Header.Get("If-Match") != derefString(live.Etag) {
						status = http.StatusPreconditionFailed
						value = map[string]any{"error": map[string]string{"code": "PreconditionFailed", "message": "resource changed"}}
					} else {
						live = nil
						status = http.StatusNoContent
					}
				default:
					t.Fatalf("unexpected Public IP request %s", req.Method)
				}
				var body []byte
				if value != nil {
					var err error
					body, err = json.Marshal(value)
					if err != nil {
						return nil, err
					}
				}
				return &http.Response{
					StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(bytes.NewReader(body)), Request: req,
				}, nil
			})
			client, err := publicipaddressclient.New("sub", fakeCredential{}, &arm.ClientOptions{
				ClientOptions: azcore.ClientOptions{Transport: transport, Retry: policy.RetryOptions{MaxRetries: -1}},
			})
			if !assert.NoError(t, err) {
				return
			}
			ctrl := gomock.NewController(t)
			factory := mock_azclient.NewMockClientFactory(ctrl)
			lb := mock_loadbalancerclient.NewMockInterface(ctrl)
			sgw := mock_servicegatewayclient.NewMockInterface(ctrl)
			factory.EXPECT().GetPublicIPAddressClient().Return(client).AnyTimes()
			factory.EXPECT().GetLoadBalancerClient().Return(lb).AnyTimes()
			factory.EXPECT().GetServiceGatewayClient().Return(sgw).AnyTimes()
			pending := tc.name == "missing address after failed repair" || tc.name == "pending allocation only"
			if tc.name == "failed LB" || pending {
				failed := servingLB(t, serviceName, managedPublicIPID(pipName, testConfig()), testConfig())
				failed.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateFailed)
				lb.EXPECT().Get(gomock.Any(), "rg", serviceName, nil).Return(failed, nil)
			} else if tc.confirmed == "" {
				lb.EXPECT().Get(gomock.Any(), "rg", serviceName, nil).Return(nil, notFoundError())
			}
			lb.EXPECT().Delete(gomock.Any(), "rg", serviceName).Return(nil)
			sgw.EXPECT().UpdateServices(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(2)
			dt := deletionTestDiffTracker(kube, factory)
			dt.config.ClusterName = "cluster"
			op := dt.pendingServiceOps[serviceName]
			op.Config.Namespace, op.Config.Name = svc.Namespace, svc.Name
			if tc.confirmed != "" || pending {
				op.publicIP = &publicIPBinding{id: managedPublicIPID(pipName, dt.config), address: tc.confirmed}
				if pending {
					op.publicIP.pendingAddress = address
				}
			}
			called := false
			su := deletionTestUpdater(dt, func(name string, ok bool, err error) {
				called = true
				assert.Equal(t, serviceName, name)
				assert.Equal(t, !tc.wantErr, ok)
				assert.Equal(t, tc.wantErr, err != nil)
			})
			su.deleteInboundService(serviceName, "withdrawal-ownership")
			assert.True(t, called)
			assert.Equal(t, 1, gets, "withdrawal and deletion must use the same owned-resource snapshot")
			assert.Equal(t, tc.wantDeletes, deletes)
			assert.Equal(t, tc.wantGone, live == nil)
			assert.Equal(t, tc.wantWrites, statusWrites(kube))
			got, err := kube.CoreV1().Services(svc.Namespace).Get(context.Background(), svc.Name, metav1.GetOptions{})
			assert.NoError(t, err)
			wantIngress := svc.Status.LoadBalancer.Ingress
			if tc.wantWrites != 0 {
				wantIngress = wantIngress[1:]
			}
			assert.Equal(t, wantIngress, got.Status.LoadBalancer.Ingress)
			if tc.name == "owner changed after withdrawal" {
				assert.Equal(t, "customer", derefString(live.Tags[consts.ServiceGatewayManagedTagKey]))
			}
		})
	}
}

func TestBYONATGatewayConditionalWrites(t *testing.T) {
	const identity = "conditional-nat"
	serviceName := outboundServiceName(identity)
	cfg := testConfig()
	for _, unlink := range []bool{false, true} {
		for _, tc := range []struct {
			name        string
			conflict    bool
			missingETag bool
		}{
			{name: "matching ETag"},
			{name: "stale ETag", conflict: true},
			{name: "missing ETag", missingETag: true},
		} {
			t.Run(fmt.Sprintf("unlink=%t/%s", unlink, tc.name), func(t *testing.T) {
				live := byoNATGateway(identity)
				var serviceNATID *string
				if tc.missingETag {
					live.Etag = nil
				}
				if unlink {
					live.Properties.ServiceGateway = &armnetwork.SubResource{ID: ptr.To(cfg.ServiceGatewayResourceID())}
					serviceNATID = ptr.To(byoNATGatewayARMID(identity))
				}
				lastReadETag := ""
				gets, puts := 0, 0
				transport := armNetworkTransportFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/natGateways/"+serviceName {
						assert.Equal(t, http.MethodGet, req.Method, "an unowned node-RG namesake must not be changed")
						return &http.Response{
							StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
							Body: io.NopCloser(strings.NewReader(`{"name":"` + serviceName + `","properties":{}}`)), Request: req,
						}, nil
					}
					assert.Contains(t, req.URL.Path, "/resourceGroups/"+byoNATGatewayRG+"/providers/Microsoft.Network/natGateways/"+identity)
					status := http.StatusOK
					var body []byte
					switch req.Method {
					case http.MethodGet:
						if req.Header.Get("If-Match") == "" {
							gets++
							lastReadETag = derefString(live.Etag)
						}
						var err error
						body, err = json.Marshal(live)
						assert.NoError(t, err)
					case http.MethodPut:
						puts++
						if tc.conflict && !unlink && puts == 1 {
							live.Etag = ptr.To(`W/"owner-edited"`)
							live.Tags["owner"] = ptr.To("owner-changed")
						}
						assert.Equal(t, lastReadETag, req.Header.Get("If-Match"), "every BYO write must carry the ETag of its GET")
						if req.Header.Get("If-Match") != "" && req.Header.Get("If-Match") != derefString(live.Etag) {
							status = http.StatusPreconditionFailed
							body = []byte(`{"error":{"code":"PreconditionFailed","message":"the owner changed the gateway"}}`)
						} else {
							data, err := io.ReadAll(req.Body)
							assert.NoError(t, err)
							var written armnetwork.NatGateway
							assert.NoError(t, json.Unmarshal(data, &written))
							assert.Equal(t, live.Tags, written.Tags, "owner edits must survive the retry")
							assert.Equal(t, live.Zones, written.Zones)
							assert.Equal(t, live.Properties.Nat64, written.Properties.Nat64)
							assert.Equal(t, live.Properties.SourceVirtualNetwork, written.Properties.SourceVirtualNetwork)
							if unlink {
								assert.Nil(t, written.Properties.ServiceGateway)
							} else {
								assert.Equal(t, cfg.ServiceGatewayResourceID(), natGatewayServiceGatewayID(&written))
							}
							live = &written
							live.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
							live.Etag = ptr.To(`W/"updated"`)
							body, err = json.Marshal(live)
							assert.NoError(t, err)
						}
					default:
						t.Errorf("unexpected method %s", req.Method)
						return nil, fmt.Errorf("unexpected method %s", req.Method)
					}
					return &http.Response{
						StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
						Body: io.NopCloser(bytes.NewReader(body)), Request: req,
					}, nil
				})
				client, err := natgatewayclient.New("sub", fakeCredential{}, &arm.ClientOptions{
					ClientOptions: azcore.ClientOptions{Transport: transport},
				})
				if !assert.NoError(t, err) {
					return
				}
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()
				factory := mock_azclient.NewMockClientFactory(ctrl)
				sgw := mock_servicegatewayclient.NewMockInterface(ctrl)
				factory.EXPECT().GetNatGatewayClient().Return(client).AnyTimes()
				factory.EXPECT().GetServiceGatewayClient().Return(sgw).AnyTimes()
				sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").
					DoAndReturn(func(context.Context, string, string) ([]*armnetwork.ServiceGatewayService, error) {
						if !unlink {
							return nil, nil
						}
						return []*armnetwork.ServiceGatewayService{{
							Name: ptr.To(serviceName),
							Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{
								ServiceType: ptr.To(armnetwork.ServiceTypeOutbound), PublicNatGatewayID: serviceNATID,
							},
						}}, nil
					}).AnyTimes()
				sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).
					DoAndReturn(func(_ context.Context, _, _ string, req armnetwork.ServiceGatewayUpdateServicesRequest) error {
						if unlink && !ptr.Deref(req.ServiceRequests[0].IsDelete, false) {
							assert.Equal(t, 1, gets, "read the NAT before clearing the service reference")
							assert.Equal(t, azcore.NullValue[*string](), req.ServiceRequests[0].Service.Properties.PublicNatGatewayID)
							serviceNATID = nil
							if tc.conflict {
								live.Etag = ptr.To(`W/"owner-edited"`)
								live.Tags["owner"] = ptr.To("owner-changed")
							}
						}
						return nil
					}).Times(wantedCalls(unlink) + wantedCalls(!tc.missingETag))
				dt := newTestDiffTracker()
				dt.config, dt.networkClientFactory = testConfig(), factory
				dt.kubeClient = fake.NewSimpleClientset(byoPod(identity, byoNATGatewayRG))
				if unlink || tc.conflict {
					dt.setBYONATGatewayID(serviceName, byoNATGatewayARMID(identity))
				}
				if unlink {
					dt.NRPResources.NATGateways.Insert(serviceName)
				}
				attempt := func() (bool, error) {
					completed := &outboundCompletion{}
					updater := outboundUpdater(dt, completed)
					if unlink {
						updater.deleteOutboundService(serviceName, "corr")
					} else {
						updater.createOutboundService(serviceName, &OutboundConfig{}, "corr", "ns", "pod")
					}
					called, success, result := completed.result()
					assert.True(t, called)
					return success, result
				}
				success, err := attempt()
				if tc.missingETag {
					assert.False(t, success)
					assert.ErrorContains(t, err, fmt.Sprintf("BYO NAT Gateway %q was read without a usable ETag", identity))
					assert.Zero(t, puts)
					assert.Equal(t, 1, gets)
					return
				}
				if tc.conflict {
					assert.False(t, success)
					var responseErr *azcore.ResponseError
					if assert.ErrorAs(t, err, &responseErr) {
						assert.Equal(t, http.StatusPreconditionFailed, responseErr.StatusCode)
					}
					assert.False(t, isEgressRejected(err), "a stale precondition is retried, not a user configuration rejection")
					assert.Equal(t, "owner-changed", derefString(live.Tags["owner"]))
					assert.Equal(t, byoNATGatewayARMID(identity), dt.byoNATGatewayID(serviceName), "a stale retry must not forget an earlier possible link")
					success, err = attempt()
				}
				assert.True(t, success, "%v", err)
				assert.NoError(t, err)
				assert.Equal(t, 1+wantedCalls(tc.conflict), puts)
				assert.Equal(t, puts, gets, "each retry must re-read the gateway")
			})
		}
	}
}

func TestBYOLinkFailureRetainsCleanupAndRequiresAnotherWrite(t *testing.T) {
	const identity = "link-failure"
	serviceName := outboundServiceName(identity)
	cfg := testConfig()
	for _, tc := range []struct {
		name         string
		prelinked    bool
		status       int
		code         string
		transportErr error
		attempts     int
	}{
		{name: "prelinked forbidden", prelinked: true, status: http.StatusForbidden, code: "AuthorizationFailed", attempts: 2},
		{name: "prelinked locked", prelinked: true, status: http.StatusConflict, code: "ScopeLocked", attempts: 2},
		{name: "applied then 500", status: http.StatusInternalServerError, code: "InternalServerError", attempts: 1},
		{name: "applied then 504", status: http.StatusGatewayTimeout, code: "GatewayTimeout", attempts: 1},
		{name: "applied then EOF", transportErr: io.ErrUnexpectedEOF, attempts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := byoNATGateway(identity)
			if tc.prelinked {
				live.Properties.ServiceGateway = &armnetwork.SubResource{ID: ptr.To(cfg.ServiceGatewayResourceID())}
			}
			writes := 0
			client, err := natgatewayclient.New("sub", fakeCredential{}, &arm.ClientOptions{
				ClientOptions: azcore.ClientOptions{
					Retry: policy.RetryOptions{RetryDelay: time.Millisecond, MaxRetryDelay: time.Millisecond},
					Transport: armNetworkTransportFunc(func(req *http.Request) (*http.Response, error) {
						status := http.StatusOK
						body, marshalErr := json.Marshal(live)
						assert.NoError(t, marshalErr)
						if req.Method == http.MethodPut {
							writes++
							switch {
							case req.Header.Get("If-Match") != derefString(live.Etag):
								status = http.StatusPreconditionFailed
								body = []byte(`{"error":{"code":"PreconditionFailed"}}`)
							default:
								if !tc.prelinked {
									live.Properties.ServiceGateway = &armnetwork.SubResource{ID: ptr.To(cfg.ServiceGatewayResourceID())}
									live.Etag = ptr.To(`W/"applied"`)
								}
								if tc.transportErr != nil {
									return nil, tc.transportErr
								}
								status = tc.status
								body = []byte(fmt.Sprintf(`{"error":{"code":%q}}`, tc.code))
							}
						}
						return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
							Body: io.NopCloser(bytes.NewReader(body)), Request: req}, nil
					}),
				},
			})
			if !assert.NoError(t, err) {
				return
			}
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			factory := mock_azclient.NewMockClientFactory(ctrl)
			sgw := mock_servicegatewayclient.NewMockInterface(ctrl)
			factory.EXPECT().GetNatGatewayClient().Return(client).AnyTimes()
			factory.EXPECT().GetServiceGatewayClient().Return(sgw).AnyTimes()
			sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return(nil, nil).AnyTimes()
			dt := newTestDiffTracker()
			dt.config, dt.networkClientFactory = cfg, factory
			dt.kubeClient = fake.NewSimpleClientset(byoPod(identity, byoNATGatewayRG))
			for i := 0; i < tc.attempts; i++ {
				result := &outboundCompletion{}
				outboundUpdater(dt, result).createOutboundService(serviceName, &OutboundConfig{}, "corr", "ns", "pod")
				called, success, resultErr := result.result()
				assert.True(t, called)
				assert.False(t, success, "a failed reassertion must not become successful registration on retry")
				assert.Error(t, resultErr)
				assert.Equal(t, byoNATGatewayARMID(identity), dt.byoNATGatewayID(serviceName), "a possibly applied link remains recorded")
			}
			assert.Equal(t, tc.attempts, writes, "the controller, not SDK retries, must re-read before the next mutation")
		})
	}
}

func TestBYOLinkPollingFailureRetainsAppliedLinkForDeletion(t *testing.T) {
	const identity = "poll-failure"
	serviceName := outboundServiceName(identity)
	cfg := testConfig()
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound, http.StatusPreconditionFailed} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			live := byoNATGateway(identity)
			linkWrites, unlinkWrites := 0, 0
			client, err := natgatewayclient.New("sub", fakeCredential{}, &arm.ClientOptions{
				ClientOptions: azcore.ClientOptions{Transport: armNetworkTransportFunc(func(req *http.Request) (*http.Response, error) {
					responseStatus := http.StatusOK
					header := http.Header{"Content-Type": {"application/json"}}
					body, marshalErr := json.Marshal(live)
					assert.NoError(t, marshalErr)
					switch {
					case req.URL.Path == "/operations/poll-failure":
						responseStatus = status
						body = []byte(`{"error":{"code":"OperationStatusUnavailable"}}`)
					case req.Method == http.MethodPut:
						assert.Equal(t, derefString(live.Etag), req.Header.Get("If-Match"))
						data, readErr := io.ReadAll(req.Body)
						assert.NoError(t, readErr)
						var value armnetwork.NatGateway
						assert.NoError(t, json.Unmarshal(data, &value))
						live = &value
						live.Etag = ptr.To(`W/"new-version"`)
						live.Properties.ProvisioningState = ptr.To(armnetwork.ProvisioningStateSucceeded)
						if natGatewayServiceGatewayID(live) != "" {
							linkWrites++
							responseStatus = http.StatusAccepted
							header.Set("Azure-AsyncOperation", "https://management.azure.com/operations/poll-failure")
							body = []byte(`{"properties":{"provisioningState":"Updating"}}`)
						} else {
							unlinkWrites++
							body, marshalErr = json.Marshal(live)
							assert.NoError(t, marshalErr)
						}
					}
					return &http.Response{StatusCode: responseStatus, Header: header,
						Body: io.NopCloser(bytes.NewReader(body)), Request: req}, nil
				})},
			})
			if !assert.NoError(t, err) {
				return
			}
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			factory := mock_azclient.NewMockClientFactory(ctrl)
			sgw := mock_servicegatewayclient.NewMockInterface(ctrl)
			factory.EXPECT().GetNatGatewayClient().Return(client).AnyTimes()
			factory.EXPECT().GetServiceGatewayClient().Return(sgw).AnyTimes()
			sgw.EXPECT().GetServices(gomock.Any(), "rg", "sgw").Return(nil, nil).AnyTimes()
			sgw.EXPECT().UpdateServices(gomock.Any(), "rg", "sgw", gomock.Any()).DoAndReturn(
				func(_ context.Context, _, _ string, request armnetwork.ServiceGatewayUpdateServicesRequest) error {
					assert.True(t, ptr.Deref(request.ServiceRequests[0].IsDelete, false), "failed creation must not register")
					return nil
				}).Times(1)
			dt := newTestDiffTracker()
			dt.config, dt.networkClientFactory = cfg, factory
			dt.kubeClient = fake.NewSimpleClientset(byoPod(identity, byoNATGatewayRG))
			created := &outboundCompletion{}
			outboundUpdater(dt, created).createOutboundService(serviceName, &OutboundConfig{}, "corr", "ns", "pod")
			_, success, createErr := created.result()
			assert.False(t, success)
			assert.Error(t, createErr)
			assert.False(t, isEgressRejected(createErr), "a polling GET is not a refused PUT")
			assert.Equal(t, cfg.ServiceGatewayResourceID(), natGatewayServiceGatewayID(live))
			if !assert.Equal(t, byoNATGatewayARMID(identity), dt.byoNATGatewayID(serviceName), "an applied link must remain recorded") {
				return
			}
			deleted := &outboundCompletion{}
			dt.pendingServiceOps[serviceName] = &ServiceOperationState{
				ServiceName: serviceName, Config: NewOutboundServiceConfig(serviceName, nil), State: StateDeletionInProgress,
			}
			outboundUpdater(dt, deleted).deleteOutboundService(serviceName, "corr")
			_, success, deleteErr := deleted.result()
			assert.True(t, success, "%v", deleteErr)
			assert.Equal(t, 1, linkWrites)
			assert.Equal(t, 1, unlinkWrites)
			assert.Empty(t, natGatewayServiceGatewayID(live))
			dt.OnServiceCreationComplete(serviceName, success, deleteErr)
			assert.Empty(t, dt.byoNATGatewayID(serviceName))
		})
	}
}

func TestWithResourceETag_RejectsUnprotectedWrites(t *testing.T) {
	for _, resource := range []string{"BYO NAT Gateway", "Public IP"} {
		for _, etag := range []*string{nil, ptr.To(""), ptr.To(" "), ptr.To("*"), ptr.To(" * ")} {
			ctx, err := withResourceETag(context.Background(), resource, etag)
			assert.ErrorContains(t, err, resource+" was read without a usable ETag")
			assert.Nil(t, ctx)
		}
	}
}

// TestUnlinkNatGateway_ClearsReferencesOnTheWire pins the marshalled request bodies, not just
// that the calls happen. Assigning a plain typed nil to clear a field is silently dropped by the
// generated marshaller, and ARM reads an absent field as "leave unchanged", so both clears become
// no-ops that still report success.
func TestUnlinkNatGateway_ClearsReferencesOnTheWire(t *testing.T) {
	const sgwName, natName = "sgw", "egress-uid-natgw"
	sgwID := "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/serviceGateways/" + sgwName
	natID := "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/natGateways/" + natName

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	var sgwBody, natBody []byte
	mockFactory := mock_azclient.NewMockClientFactory(ctrl)

	mockSGW := mock_servicegatewayclient.NewMockInterface(ctrl)
	mockFactory.EXPECT().GetServiceGatewayClient().Return(mockSGW).AnyTimes()
	mockSGW.EXPECT().GetServices(gomock.Any(), gomock.Any(), gomock.Any()).
		Return([]*armnetwork.ServiceGatewayService{{
			Name: ptr.To(natName),
			Properties: &armnetwork.ServiceGatewayServicePropertiesFormat{
				ServiceType:        ptr.To(armnetwork.ServiceTypeOutbound),
				PublicNatGatewayID: ptr.To(natID),
			},
		}}, nil).Times(1)
	mockSGW.EXPECT().UpdateServices(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _, _ string, req armnetwork.ServiceGatewayUpdateServicesRequest) error {
			sgwBody, _ = json.Marshal(req)
			return nil
		}).AnyTimes()

	mockNAT := mock_natgatewayclient.NewMockInterface(ctrl)
	mockFactory.EXPECT().GetNatGatewayClient().Return(mockNAT).AnyTimes()
	mockNAT.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&armnetwork.NatGateway{
			Name: ptr.To(natName), Tags: managedResourceTags(),
			Properties: &armnetwork.NatGatewayPropertiesFormat{
				IdleTimeoutInMinutes: ptr.To[int32](4),
				ServiceGateway:       &armnetwork.SubResource{ID: ptr.To(sgwID)},
			},
		}, nil).Times(1)
	mockNAT.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _, _ string, ng armnetwork.NatGateway) (*armnetwork.NatGateway, error) {
			natBody, _ = json.Marshal(ng)
			return &ng, nil
		}).AnyTimes()

	dt := newTestDiffTracker()
	dt.networkClientFactory = mockFactory
	dt.config = testConfig()

	exists, canManage, err := dt.unlinkNatGateway(context.Background(), sgwName, natName, "rg", natName)
	assert.NoError(t, err)
	assert.True(t, exists)
	assert.True(t, canManage)

	assert.Contains(t, string(sgwBody), `"publicNatGatewayId":null`,
		"the ServiceGateway-side reference must be cleared explicitly, not omitted")
	assert.Contains(t, string(natBody), `"serviceGateway":null`,
		"the NAT-gateway-side reference must be cleared explicitly, not omitted")
	// Control: unrelated fields are still sent, so the null above is a real clear rather than an
	// empty body.
	assert.Contains(t, string(natBody), `"idleTimeoutInMinutes":4`,
		"control: sibling fields must survive the clear")
}

// TestConvertServiceDTOsToServiceRequests_MapsServiceType pins the field that decides whether NRP
// registers a service as an inbound LoadBalancer or an outbound NAT Gateway, and that an outbound
// service carries its NAT Gateway reference. Asserting the call happened while matching the payload
// with gomock.Any() cannot see either.
func TestConvertServiceDTOsToServiceRequests_MapsServiceType(t *testing.T) {
	requests, err := convertServiceDTOsToServiceRequests([]ServiceDTO{
		{Service: "lb-uid-lb", ServiceType: Inbound},
		{Service: "nat-uid-natgw", ServiceType: Outbound, PublicNatGateway: NatGatewayDTO{ID: "/nat/id"}},
	}, testConfig())
	assert.NoError(t, err)

	if assert.Len(t, requests, 2) {
		assert.Equal(t, armnetwork.ServiceTypeInbound, *requests[0].Service.Properties.ServiceType,
			"an inbound service must register as a LoadBalancer")
		assert.Nil(t, requests[0].Service.Properties.PublicNatGatewayID,
			"an inbound service must not carry a NAT Gateway reference")

		assert.Equal(t, armnetwork.ServiceTypeOutbound, *requests[1].Service.Properties.ServiceType,
			"an outbound service must register as a NAT Gateway")
		if assert.NotNil(t, requests[1].Service.Properties.PublicNatGatewayID) {
			assert.Equal(t, "/nat/id", *requests[1].Service.Properties.PublicNatGatewayID)
		}
	}

	_, err = convertServiceDTOsToServiceRequests([]ServiceDTO{{Service: "x", ServiceType: "Sideways"}}, testConfig())
	assert.Error(t, err, "an unknown service type must not be silently mapped")
}
