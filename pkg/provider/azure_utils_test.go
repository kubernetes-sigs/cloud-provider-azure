/*
Copyright 2020 The Kubernetes Authors.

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

package provider

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v12"
	"github.com/stretchr/testify/assert"

	"go.uber.org/mock/gomock"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	azcache "sigs.k8s.io/cloud-provider-azure/pkg/cache"
	"sigs.k8s.io/cloud-provider-azure/pkg/consts"
)

func TestReconcileTags(t *testing.T) {
	for _, testCase := range []struct {
		description, systemTags                      string
		currentTagsOnResource, newTags, expectedTags map[string]*string
		expectedChanged                              bool
	}{
		{
			description: "reconcileTags should add missing tags and update existing tags",
			currentTagsOnResource: map[string]*string{
				"a": ptr.To("b"),
			},
			newTags: map[string]*string{
				"a": ptr.To("c"),
				"b": ptr.To("d"),
			},
			expectedTags: map[string]*string{
				"a": ptr.To("c"),
				"b": ptr.To("d"),
			},
			expectedChanged: true,
		},
		{
			description: "reconcileTags should remove the tags that are not included in systemTags",
			currentTagsOnResource: map[string]*string{
				"a": ptr.To("b"),
				"c": ptr.To("d"),
			},
			newTags: map[string]*string{
				"a": ptr.To("c"),
			},
			systemTags: "a, b",
			expectedTags: map[string]*string{
				"a": ptr.To("c"),
			},
			expectedChanged: true,
		},
		{
			description: "reconcileTags should ignore the case of keys when comparing",
			currentTagsOnResource: map[string]*string{
				"A": ptr.To("b"),
				"c": ptr.To("d"),
			},
			newTags: map[string]*string{
				"a": ptr.To("b"),
				"C": ptr.To("d"),
			},
			expectedTags: map[string]*string{
				"A": ptr.To("b"),
				"c": ptr.To("d"),
			},
		},
		{
			description: "reconcileTags should ignore the case of values when comparing",
			currentTagsOnResource: map[string]*string{
				"A": ptr.To("b"),
				"c": ptr.To("d"),
			},
			newTags: map[string]*string{
				"a": ptr.To("B"),
				"C": ptr.To("D"),
			},
			expectedTags: map[string]*string{
				"A": ptr.To("b"),
				"c": ptr.To("d"),
			},
		},
		{
			description: "reconcileTags should ignore the case of keys when checking systemTags",
			currentTagsOnResource: map[string]*string{
				"a": ptr.To("b"),
				"c": ptr.To("d"),
			},
			newTags: map[string]*string{
				"a": ptr.To("c"),
			},
			systemTags: "A, b",
			expectedTags: map[string]*string{
				"a": ptr.To("c"),
			},
			expectedChanged: true,
		},
		{
			description: "reconcileTags should support prefix matching in systemTags",
			currentTagsOnResource: map[string]*string{
				"prefix-a": ptr.To("b"),
				"c":        ptr.To("d"),
			},
			systemTags: "prefix",
			expectedTags: map[string]*string{
				"prefix-a": ptr.To("b"),
			},
			expectedChanged: true,
		},
		{
			description: "reconcileTags should support prefix matching in systemTags case insensitive",
			currentTagsOnResource: map[string]*string{
				"prefix-a": ptr.To("b"),
				"c":        ptr.To("d"),
			},
			systemTags: "PrEFiX",
			expectedTags: map[string]*string{
				"prefix-a": ptr.To("b"),
			},
			expectedChanged: true,
		},
		{
			description: "reconcileTags should support prefix matching in systemTags with multiple prefixes",
			currentTagsOnResource: map[string]*string{
				"prefix-a": ptr.To("b"),
				"sys-b":    ptr.To("c"),
			},
			systemTags: "prefix, sys",
			expectedTags: map[string]*string{
				"prefix-a": ptr.To("b"),
				"sys-b":    ptr.To("c"),
			},
			expectedChanged: false,
		},
		{
			description: "reconcileTags should work with full length aks managed cluster tags",
			currentTagsOnResource: map[string]*string{
				"aks-managed-cluster-name": ptr.To("test-name"),
				"aks-managed-cluster-rg":   ptr.To("test-rg"),
			},
			systemTags: "aks-managed-cluster-name, aks-managed-cluster-rg",
			expectedTags: map[string]*string{
				"aks-managed-cluster-name": ptr.To("test-name"),
				"aks-managed-cluster-rg":   ptr.To("test-rg"),
			},
			expectedChanged: false,
		},
		{
			description: "real case test for systemTags",
			currentTagsOnResource: map[string]*string{
				"aks-managed-cluster-name": ptr.To("test-name"),
				"aks-managed-cluster-rg":   ptr.To("test-rg"),
			},
			systemTags: "aks-managed",
			expectedTags: map[string]*string{
				"aks-managed-cluster-name": ptr.To("test-name"),
				"aks-managed-cluster-rg":   ptr.To("test-rg"),
			},
			expectedChanged: false,
		},
		{
			description: "reconcileTags should preserve distinct Unicode characters",
			currentTagsOnResource: map[string]*string{
				"S": ptr.To("first"),
			},
			newTags: map[string]*string{
				"ſ": ptr.To("second"),
			},
			expectedTags: map[string]*string{
				"S": ptr.To("first"),
				"ſ": ptr.To("second"),
			},
			expectedChanged: true,
		},
		{
			description: "reconcileTags should keep existing tag unchanged when duplicate case-insensitive keys exist in tags and systemTags is set",
			currentTagsOnResource: map[string]*string{
				"OWNER": ptr.To("team"),
			},
			newTags: func() map[string]*string {
				tags, _ := parseTags("owner=team,OWNER=team", nil)
				return tags
			}(),
			systemTags: "aks-managed",
			expectedTags: map[string]*string{
				"OWNER": ptr.To("team"),
			},
			expectedChanged: false,
		},
		{
			description: "reconcileTags should update tag value while preserving existing key casing when systemTags is set",
			currentTagsOnResource: map[string]*string{
				"OWNER": ptr.To("oldteam"),
			},
			newTags: map[string]*string{
				"owner": ptr.To("newteam"),
			},
			systemTags: "aks-managed",
			expectedTags: map[string]*string{
				"OWNER": ptr.To("newteam"),
			},
			expectedChanged: true,
		},
		{
			description: "reconcileTags should ignore key casing and not delete existing tags when systemTags is set",
			currentTagsOnResource: map[string]*string{
				"A": ptr.To("b"),
				"c": ptr.To("d"),
			},
			newTags: map[string]*string{
				"a": ptr.To("b"),
				"C": ptr.To("d"),
			},
			systemTags: "aks-managed",
			expectedTags: map[string]*string{
				"A": ptr.To("b"),
				"c": ptr.To("d"),
			},
			expectedChanged: false,
		},
	} {
		t.Run(testCase.description, func(t *testing.T) {
			cloud := &Cloud{}
			if testCase.systemTags != "" {
				cloud.SystemTags = testCase.systemTags
			}

			tags, changed := cloud.reconcileTags(testCase.currentTagsOnResource, testCase.newTags)
			assert.Equal(t, testCase.expectedChanged, changed)
			assert.Equal(t, testCase.expectedTags, tags)
		})
	}
}

func TestParseTags(t *testing.T) {
	for _, testCase := range []struct {
		description, tags   string
		tagsMap             map[string]string
		expectedTags        map[string]*string
		expectedDroppedKeys []string
	}{
		{
			description: "parseTags should return a map of tags",
			tags:        "a=b, c=d",
			tagsMap: map[string]string{
				"e": "f",
				"g": "h",
			},
			expectedTags: map[string]*string{
				"a": ptr.To("b"),
				"c": ptr.To("d"),
				"e": ptr.To("f"),
				"g": ptr.To("h"),
			},
		},
		{
			description:  "parseTags should work when `tags` and `tagsMap` are all empty",
			tags:         "",
			tagsMap:      map[string]string{},
			expectedTags: map[string]*string{},
		},
		{
			description: "parseTags should let the tagsMap override the tags",
			tags:        "a=e, c=f",
			tagsMap: map[string]string{
				"a": "b",
				"c": "d",
			},
			expectedTags: map[string]*string{
				"a": ptr.To("b"),
				"c": ptr.To("d"),
			},
		},
		{
			description: "parseTags override should ignore the case of keys and values",
			tags:        "A=e, C=f",
			tagsMap: map[string]string{
				"a": "b",
				"c": "d",
			},
			expectedTags: map[string]*string{
				"a": ptr.To("b"),
				"c": ptr.To("d"),
			},
		},
		{
			description: "parseTags should keep the blank character after or before string 'Null', eg. 'Null '",
			tags:        "a=b, c=Null , d= null",
			expectedTags: map[string]*string{
				"a": ptr.To("b"),
				"c": ptr.To("Null "),
				"d": ptr.To(" null"),
			},
		},
		{
			description: "parseTags should also keep blank character of values from tagsMap, case insensitive as well",
			tags:        "",
			tagsMap: map[string]string{
				"a": "b",
				"c": "Null ",
				"d": " nuLl",
			},
			expectedTags: map[string]*string{
				"a": ptr.To("b"),
				"c": ptr.To("Null "),
				"d": ptr.To(" nuLl"),
			},
		},
		{
			description: "parseTags should trim the blank character of values from tags other than 'Null'",
			tags:        "a=b, c= d , d= e",
			tagsMap: map[string]string{
				"x": " y ",
				"z": " z",
			},
			expectedTags: map[string]*string{
				"a": ptr.To("b"),
				"c": ptr.To("d"),
				"d": ptr.To("e"),
				"x": ptr.To("y"),
				"z": ptr.To("z"),
			},
		},
		{
			description: "parseTags should keep first occurrence when duplicate case-insensitive keys are in tags",
			tags:        "foo=bar, FOO=baz, FOO=qux, bar=1",
			expectedTags: map[string]*string{
				"foo": ptr.To("bar"),
				"bar": ptr.To("1"),
			},
			expectedDroppedKeys: []string{"FOO", "FOO"},
		},
		{
			description: "parseTags should keep first occurrence when duplicate case-insensitive keys are in tagsMap",
			tagsMap: map[string]string{
				"foo": "bar",
				"FOO": "baz",
			},
			expectedTags: map[string]*string{
				"FOO": ptr.To("baz"),
			},
			expectedDroppedKeys: []string{"foo"},
		},
		{
			description: "parseTags should handle Unicode characters in tagsMap",
			tagsMap: map[string]string{
				"S": "first",
				"ſ": "second",
			},
			expectedTags: map[string]*string{
				"S": ptr.To("first"),
				"ſ": ptr.To("second"),
			},
		},
		{
			description: "parseTags should let tagsMap override tags while discarding duplicates in both",
			tags:        "foo=1, FOO=2",
			tagsMap: map[string]string{
				"Foo": "3",
				"fOO": "4",
			},
			expectedTags: map[string]*string{
				"Foo": ptr.To("3"),
			},
			expectedDroppedKeys: []string{"FOO", "fOO"},
		},
	} {
		t.Run(testCase.description, func(t *testing.T) {
			tags, droppedKeys := parseTags(testCase.tags, testCase.tagsMap)
			assert.Equal(t, testCase.expectedTags, tags)
			assert.Equal(t, testCase.expectedDroppedKeys, droppedKeys)
		})
	}
}

func TestFindKeyInMapCaseInsensitive(t *testing.T) {
	targetMap := map[string]*string{
		"Foo": ptr.To("1"),
		"S":   ptr.To("2"),
	}

	found, k := findKeyInMapCaseInsensitive(targetMap, "foo")
	assert.True(t, found)
	assert.Equal(t, "Foo", k)

	found, k = findKeyInMapCaseInsensitive(targetMap, "FOO")
	assert.True(t, found)
	assert.Equal(t, "Foo", k)

	found, k = findKeyInMapCaseInsensitive(targetMap, "s")
	assert.True(t, found)
	assert.Equal(t, "S", k)

	found, k = findKeyInMapCaseInsensitive(targetMap, "ſ")
	assert.False(t, found)
	assert.Equal(t, "", k)

	found, k = findKeyInMapCaseInsensitive(targetMap, "bar")
	assert.False(t, found)
	assert.Equal(t, "", k)
}

func TestGetNodePrivateIPAddress(t *testing.T) {
	testcases := []struct {
		desc       string
		node       *v1.Node
		isIPv6     bool
		expectedIP string
	}{
		{
			"IPv4",
			&v1.Node{
				Status: v1.NodeStatus{
					Addresses: []v1.NodeAddress{
						{
							Type:    v1.NodeExternalIP,
							Address: "10.244.0.1",
						},
						{
							Type:    v1.NodeInternalIP,
							Address: "10.0.0.1",
						},
						{
							Type:    v1.NodeInternalIP,
							Address: "2001::1",
						},
					},
				},
			},
			false,
			"10.0.0.1",
		},
		{
			"IPv6",
			&v1.Node{
				Status: v1.NodeStatus{
					Addresses: []v1.NodeAddress{
						{
							Type:    v1.NodeExternalIP,
							Address: "2f00::1",
						},
						{
							Type:    v1.NodeInternalIP,
							Address: "10.0.0.1",
						},
						{
							Type:    v1.NodeInternalIP,
							Address: "2001::1",
						},
					},
				},
			},
			true,
			"2001::1",
		},
	}
	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			ip := getNodePrivateIPAddress(tc.node, tc.isIPv6)
			assert.Equal(t, tc.expectedIP, ip)
		})
	}
}

func TestGetNodePrivateIPAddresses(t *testing.T) {
	testcases := []struct {
		desc       string
		node       *v1.Node
		expetedIPs []string
	}{
		{
			"default",
			&v1.Node{
				Status: v1.NodeStatus{
					Addresses: []v1.NodeAddress{
						{
							Type:    v1.NodeExternalIP,
							Address: "2f00::1",
						},
						{
							Type:    v1.NodeInternalIP,
							Address: "10.0.0.1",
						},
						{
							Type:    v1.NodeInternalIP,
							Address: "2001::1",
						},
					},
				},
			},
			[]string{"10.0.0.1", "2001::1"},
		},
	}
	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			ips := getNodePrivateIPAddresses(tc.node)
			assert.Equal(t, tc.expetedIPs, ips)
		})
	}
}

func TestRemoveDuplicatedSecurityRules(t *testing.T) {
	for _, testCase := range []struct {
		description string
		rules       []*armnetwork.SecurityRule
		expected    []*armnetwork.SecurityRule
	}{
		{
			description: "no duplicated rules",
			rules: []*armnetwork.SecurityRule{
				{
					Name: ptr.To("rule1"),
				},
				{
					Name: ptr.To("rule2"),
				},
			},
			expected: []*armnetwork.SecurityRule{
				{
					Name: ptr.To("rule1"),
				},
				{
					Name: ptr.To("rule2"),
				},
			},
		},
		{
			description: "duplicated rules",
			rules: []*armnetwork.SecurityRule{
				{
					Name: ptr.To("rule1"),
				},
				{
					Name: ptr.To("rule2"),
				},
				{
					Name: ptr.To("rule1"),
				},
			},
			expected: []*armnetwork.SecurityRule{
				{
					Name: ptr.To("rule2"),
				},
				{
					Name: ptr.To("rule1"),
				},
			},
		},
	} {
		t.Run(testCase.description, func(t *testing.T) {
			rules := testCase.rules
			rules = removeDuplicatedSecurityRules(rules)
			assert.Equal(t, testCase.expected, rules)
		})
	}
}

func TestGetVMSSVMCacheKey(t *testing.T) {
	tests := []struct {
		description       string
		resourceGroupName string
		vmssName          string
		cacheKey          string
	}{
		{
			description:       "Resource group and Vmss Name are in lower case",
			resourceGroupName: "resgrp",
			vmssName:          "vmss",
			cacheKey:          "resgrp/vmss",
		},
		{
			description:       "Resource group has upper case and Vmss Name is in lower case",
			resourceGroupName: "Resgrp",
			vmssName:          "vmss",
			cacheKey:          "resgrp/vmss",
		},
		{
			description:       "Resource group is in lower case and Vmss Name has upper case",
			resourceGroupName: "resgrp",
			vmssName:          "Vmss",
			cacheKey:          "resgrp/vmss",
		},
		{
			description:       "Resource group and Vmss Name are both in upper case",
			resourceGroupName: "Resgrp",
			vmssName:          "Vmss",
			cacheKey:          "resgrp/vmss",
		},
	}

	for _, test := range tests {
		result := getVMSSVMCacheKey(test.resourceGroupName, test.vmssName)
		assert.Equal(t, result, test.cacheKey, test.description)
	}
}

func TestIsNodeInVMSSVMCache(t *testing.T) {
	getter := func(_ context.Context, _ string) (interface{}, error) {
		return nil, nil
	}
	emptyCacheEntryTimedCache, _ := azcache.NewTimedCache(fakeCacheTTL, getter, false)
	emptyCacheEntryTimedCache.Set("key", nil)

	cacheEntryTimedCache, _ := azcache.NewTimedCache(fakeCacheTTL, getter, false)
	syncMap := &sync.Map{}
	syncMap.Store("node", nil)
	cacheEntryTimedCache.Set("key", syncMap)

	tests := []struct {
		description    string
		nodeName       string
		vmssVMCache    azcache.Resource
		expectedResult bool
	}{
		{
			description:    "nil cache",
			vmssVMCache:    nil,
			expectedResult: false,
		},
		{
			description:    "empty CacheEntry timed cache",
			vmssVMCache:    emptyCacheEntryTimedCache.(*azcache.TimedCache),
			expectedResult: false,
		},
		{
			description:    "node name in the cache",
			nodeName:       "node",
			vmssVMCache:    cacheEntryTimedCache.(*azcache.TimedCache),
			expectedResult: true,
		},
		{
			description:    "node name not in the cache",
			nodeName:       "node2",
			vmssVMCache:    cacheEntryTimedCache.(*azcache.TimedCache),
			expectedResult: false,
		},
	}

	for _, test := range tests {
		t.Run(test.description, func(t *testing.T) {
			result := isNodeInVMSSVMCache(test.nodeName, test.vmssVMCache)
			assert.Equal(t, test.expectedResult, result)
		})
	}
}

func TestIsServiceDualStack(t *testing.T) {
	singleStackSvc := v1.Service{
		Spec: v1.ServiceSpec{IPFamilies: []v1.IPFamily{v1.IPv4Protocol}},
	}
	assert.False(t, isServiceDualStack(&singleStackSvc))

	dualStackSvc := v1.Service{
		Spec: v1.ServiceSpec{IPFamilies: []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol}},
	}
	assert.True(t, isServiceDualStack(&dualStackSvc))
}

func TestGetIPFamiliesEnabled(t *testing.T) {
	testcases := []struct {
		desc              string
		svc               *v1.Service
		ExpectedV4Enabled bool
		ExpectedV6Enabled bool
	}{
		{
			"IPv4",
			&v1.Service{
				Spec: v1.ServiceSpec{IPFamilies: []v1.IPFamily{v1.IPv4Protocol}},
			},
			true,
			false,
		},
		{
			"IPv6",
			&v1.Service{
				Spec: v1.ServiceSpec{IPFamilies: []v1.IPFamily{v1.IPv6Protocol}},
			},
			false,
			true,
		},
		{
			"DualStack",
			&v1.Service{
				Spec: v1.ServiceSpec{IPFamilies: []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol}},
			},
			true,
			true,
		},
		{
			"DualStack IPv6 first",
			&v1.Service{
				Spec: v1.ServiceSpec{IPFamilies: []v1.IPFamily{v1.IPv6Protocol, v1.IPv4Protocol}},
			},
			true,
			true,
		},
		{
			"Empty IPFamilies - defaults to IPv4",
			&v1.Service{
				Spec: v1.ServiceSpec{IPFamilies: []v1.IPFamily{}},
			},
			true,
			false,
		},
		{
			"No IPFamilies field - defaults to IPv4",
			&v1.Service{
				Spec: v1.ServiceSpec{},
			},
			true,
			false,
		},
		{
			"Multiple IPv4 entries",
			&v1.Service{
				Spec: v1.ServiceSpec{IPFamilies: []v1.IPFamily{v1.IPv4Protocol, v1.IPv4Protocol}},
			},
			true,
			false,
		},
		{
			"Multiple IPv6 entries",
			&v1.Service{
				Spec: v1.ServiceSpec{IPFamilies: []v1.IPFamily{v1.IPv6Protocol, v1.IPv6Protocol}},
			},
			false,
			true,
		},
		{
			"Mixed multiple entries",
			&v1.Service{
				Spec: v1.ServiceSpec{IPFamilies: []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol, v1.IPv4Protocol}},
			},
			true,
			true,
		},
	}
	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			v4Enabled, v6Enabled := getIPFamiliesEnabled(tc.svc)
			assert.Equal(t, tc.ExpectedV4Enabled, v4Enabled)
			assert.Equal(t, tc.ExpectedV6Enabled, v6Enabled)
		})
	}
}

func TestGetServiceLoadBalancerIP(t *testing.T) {
	testcases := []struct {
		desc       string
		svc        *v1.Service
		isIPv6     bool
		expectedIP string
	}{
		{
			"IPv6",
			&v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						consts.ServiceAnnotationLoadBalancerIPDualStack[false]: "10.0.0.1",
						consts.ServiceAnnotationLoadBalancerIPDualStack[true]:  "2001::1",
					},
				},
				Spec: v1.ServiceSpec{
					LoadBalancerIP: "10.0.0.2",
				},
			},
			true,
			"2001::1",
		},
		{
			"IPv4 but from LoadBalancerIP",
			&v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{},
				},
				Spec: v1.ServiceSpec{
					LoadBalancerIP: "10.0.0.2",
				},
			},
			false,
			"10.0.0.2",
		},
	}
	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			ip := getServiceLoadBalancerIP(tc.svc, tc.isIPv6)
			assert.Equal(t, tc.expectedIP, ip)
		})
	}
}

func TestGetServiceLoadBalancerIPs(t *testing.T) {
	testcases := []struct {
		desc        string
		svc         *v1.Service
		expectedIPs []string
	}{
		{
			"Get IPv4 and IPv6 IPs",
			&v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						consts.ServiceAnnotationLoadBalancerIPDualStack[false]: "10.0.0.1",
						consts.ServiceAnnotationLoadBalancerIPDualStack[true]:  "2001::1",
					},
				},
			},
			[]string{"10.0.0.1", "2001::1"},
		},
	}
	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			ips := getServiceLoadBalancerIPs(tc.svc)
			assert.Equal(t, tc.expectedIPs, ips)
		})
	}
}

func TestSetServiceLoadBalancerIP(t *testing.T) {
	testcases := []struct {
		desc        string
		ip          string
		svc         *v1.Service
		expectedSvc *v1.Service
	}{
		{
			"IPv4",
			"10.0.0.1",
			&v1.Service{},
			&v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						consts.ServiceAnnotationLoadBalancerIPDualStack[consts.IPVersionIPv4]: "10.0.0.1",
					},
				},
			},
		},
		{
			"IPv6",
			"2001::1",
			&v1.Service{},
			&v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						consts.ServiceAnnotationLoadBalancerIPDualStack[consts.IPVersionIPv6]: "2001::1",
					},
				},
			},
		},
		{
			"empty IP",
			"",
			&v1.Service{},
			&v1.Service{
				ObjectMeta: metav1.ObjectMeta{},
			},
		},
		{
			"invalid IP",
			"invalid-ip",
			&v1.Service{},
			&v1.Service{
				ObjectMeta: metav1.ObjectMeta{},
			},
		},
		{
			"empty Service",
			"10.0.0.1",
			nil,
			nil,
		},
	}
	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			setServiceLoadBalancerIP(tc.svc, tc.ip)
			assert.Equal(t, tc.expectedSvc, tc.svc)
		})
	}
}

func TestGetServicePIPName(t *testing.T) {
	testcases := []struct {
		desc         string
		svc          *v1.Service
		isIPv6       bool
		expectedName string
	}{
		{
			"From ServiceAnnotationPIPName IPv4 single stack",
			&v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						consts.ServiceAnnotationPIPNameDualStack[false]: "pip-name",
					},
				},
				Spec: v1.ServiceSpec{
					IPFamilies: []v1.IPFamily{v1.IPv4Protocol},
				},
			},
			false,
			"pip-name",
		},
		{
			"From ServiceAnnotationPIPName IPv6 request on IPv4 single stack",
			&v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						consts.ServiceAnnotationPIPNameDualStack[false]: "pip-name",
					},
				},
				Spec: v1.ServiceSpec{
					IPFamilies: []v1.IPFamily{v1.IPv4Protocol},
				},
			},
			true,
			"",
		},
		{
			"From ServiceAnnotationPIPName IPv6 single stack",
			&v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						consts.ServiceAnnotationPIPNameDualStack[true]: "pip-name-ipv6",
					},
				},
				Spec: v1.ServiceSpec{
					IPFamilies: []v1.IPFamily{v1.IPv6Protocol},
				},
			},
			true,
			"pip-name-ipv6",
		},
		{
			"From ServiceAnnotationPIPName IPv4",
			&v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						consts.ServiceAnnotationPIPNameDualStack[false]: "pip-name",
						consts.ServiceAnnotationPIPNameDualStack[true]:  "pip-name-ipv6",
					},
				},
				Spec: v1.ServiceSpec{
					IPFamilies: []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
				},
			},
			false,
			"pip-name",
		},
		{
			"From ServiceAnnotationPIPName IPv6",
			&v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						consts.ServiceAnnotationPIPNameDualStack[false]: "pip-name",
						consts.ServiceAnnotationPIPNameDualStack[true]:  "pip-name-ipv6",
					},
				},
				Spec: v1.ServiceSpec{
					IPFamilies: []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
				},
			},
			true,
			"pip-name-ipv6",
		},
		{
			"From ServiceAnnotationPIPName IPv6 single stack fallback",
			&v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						consts.ServiceAnnotationPIPNameDualStack[false]: "pip-name-ipv6",
					},
				},
				Spec: v1.ServiceSpec{
					IPFamilies: []v1.IPFamily{v1.IPv6Protocol},
				},
			},
			true,
			"pip-name-ipv6",
		},
	}
	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			name := getServicePIPName(tc.svc, tc.isIPv6)
			assert.Equal(t, tc.expectedName, name)
		})
	}
}

func TestGetServicePIPPrefixID(t *testing.T) {
	testcases := []struct {
		desc       string
		svc        *v1.Service
		isIPv6     bool
		expectedID string
	}{
		{
			"From ServiceAnnotationPIPPrefixIDDualStack IPv4 single stack",
			&v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						consts.ServiceAnnotationPIPPrefixIDDualStack[false]: "pip-prefix-id",
					},
				},
				Spec: v1.ServiceSpec{
					IPFamilies: []v1.IPFamily{v1.IPv4Protocol},
				},
			},
			false,
			"pip-prefix-id",
		},
		{
			"From ServiceAnnotationPIPPrefixIDDualStack IPv6 request on IPv4 single stack",
			&v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						consts.ServiceAnnotationPIPPrefixIDDualStack[false]: "pip-prefix-id",
					},
				},
				Spec: v1.ServiceSpec{
					IPFamilies: []v1.IPFamily{v1.IPv4Protocol},
				},
			},
			true,
			"",
		},
		{
			"From ServiceAnnotationPIPPrefixIDDualStack IPv6 single stack",
			&v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						consts.ServiceAnnotationPIPPrefixIDDualStack[true]: "pip-prefix-id-ipv6",
					},
				},
				Spec: v1.ServiceSpec{
					IPFamilies: []v1.IPFamily{v1.IPv6Protocol},
				},
			},
			true,
			"pip-prefix-id-ipv6",
		},
		{
			"From ServiceAnnotationPIPPrefixIDDualStack IPv4",
			&v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						consts.ServiceAnnotationPIPPrefixIDDualStack[false]: "pip-prefix-id",
						consts.ServiceAnnotationPIPPrefixIDDualStack[true]:  "pip-prefix-id-ipv6",
					},
				},
				Spec: v1.ServiceSpec{
					IPFamilies: []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
				},
			},
			false,
			"pip-prefix-id",
		},
		{
			"From ServiceAnnotationPIPPrefixIDDualStack IPv6",
			&v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						consts.ServiceAnnotationPIPPrefixIDDualStack[false]: "pip-prefix-id",
						consts.ServiceAnnotationPIPPrefixIDDualStack[true]:  "pip-prefix-id-ipv6",
					},
				},
				Spec: v1.ServiceSpec{
					IPFamilies: []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
				},
			},
			true,
			"pip-prefix-id-ipv6",
		},
		{
			"From ServiceAnnotationPIPPrefixIDDualStack IPv6 single stack fallback",
			&v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						consts.ServiceAnnotationPIPPrefixIDDualStack[false]: "pip-prefix-id-ipv6",
					},
				},
				Spec: v1.ServiceSpec{
					IPFamilies: []v1.IPFamily{v1.IPv6Protocol},
				},
			},
			true,
			"pip-prefix-id-ipv6",
		},
	}
	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			id := getServicePIPPrefixID(tc.svc, tc.isIPv6)
			assert.Equal(t, tc.expectedID, id)
		})
	}
}

func TestGetServicePIPNames(t *testing.T) {
	testcases := []struct {
		desc        string
		annotations map[string]string
		ipFamilies  []v1.IPFamily
		expected    []string
	}{
		{
			desc:       "no annotations returns empty slice",
			ipFamilies: []v1.IPFamily{v1.IPv4Protocol},
			expected:   nil,
		},
		{
			desc: "IPv4 only",
			annotations: map[string]string{
				consts.ServiceAnnotationPIPNameDualStack[false]: "pip-name-ipv4",
			},
			ipFamilies: []v1.IPFamily{v1.IPv4Protocol},
			expected:   []string{"pip-name-ipv4"},
		},
		{
			desc: "IPv6 only",
			annotations: map[string]string{
				consts.ServiceAnnotationPIPNameDualStack[true]: "pip-name-ipv6",
			},
			ipFamilies: []v1.IPFamily{v1.IPv6Protocol},
			expected:   []string{"pip-name-ipv6"},
		},
		{
			desc: "dual-stack both set",
			annotations: map[string]string{
				consts.ServiceAnnotationPIPNameDualStack[false]: "pip-name-ipv4",
				consts.ServiceAnnotationPIPNameDualStack[true]:  "pip-name-ipv6",
			},
			ipFamilies: []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
			expected:   []string{"pip-name-ipv4", "pip-name-ipv6"},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			svc := &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: tc.annotations,
				},
				Spec: v1.ServiceSpec{
					IPFamilies: tc.ipFamilies,
				},
			}
			assert.Equal(t, tc.expected, getServicePIPNames(svc))
		})
	}
}

func TestValidateServiceResourceNameAnnotationValues(t *testing.T) {
	type testCase struct {
		desc        string
		value       string
		expectedErr bool
	}
	ruleGroups := []struct {
		name        string
		annotations []string
		cases       []testCase
	}{
		{
			name: "resource group",
			annotations: []string{
				consts.ServiceAnnotationLoadBalancerResourceGroup,
				consts.ServiceAnnotationPLSResourceGroup,
			},
			cases: []testCase{
				{desc: "allow empty annotation for default fallback", value: ""},
				{desc: "allow whitespace-only annotation for default fallback", value: " \t "},
				{desc: "allow surrounding whitespace to be trimmed", value: " \t0PLS..name-_\t "},
				{desc: "reject internal space", value: "name child", expectedErr: true},
				{desc: "reject internal newline", value: "name\nchild", expectedErr: true},
				{desc: "reject internal tab", value: "name\tchild", expectedErr: true},
				{desc: "allow name at minimum length", value: "a"},
				{desc: "allow name at maximum length", value: strings.Repeat("a", 90)},
				{desc: "reject name above maximum length", value: strings.Repeat("a", 91), expectedErr: true},
				{desc: "allow Unicode name at maximum character count", value: strings.Repeat("\u8cc7", 90)},
				{desc: "reject Unicode name above maximum character count", value: strings.Repeat("\u8cc7", 91), expectedErr: true},
				{desc: "allow leading digit", value: "0name"},
				{desc: "allow leading underscore", value: "_name"},
				{desc: "allow leading hyphen", value: "-name"},
				{desc: "allow leading period", value: ".name"},
				{desc: "allow trailing underscore", value: "a_"},
				{desc: "allow trailing hyphen", value: "name-"},
				{desc: "reject trailing period", value: "name.", expectedErr: true},
				{desc: "allow single digit as a name", value: "0"},
				{desc: "allow single underscore as a name", value: "_"},
				{desc: "allow single hyphen as a name", value: "-"},
				{desc: "allow parentheses", value: "(name)"},
				{desc: "allow mixed punctuation", value: "RG.name_(1)"},
				{desc: "allow consecutive periods within a name", value: "name..part"},
				{desc: "reject single period as a name", value: ".", expectedErr: true},
				{desc: "reject two periods as a name", value: "..", expectedErr: true},
				{desc: "allow mixed underscores hyphens and periods", value: "0PLS..name-_"},
				{desc: "allow Unicode letters", value: "\u8cc7\u6e90"},
				{desc: "allow Unicode decimal digit", value: "name-\u0661"},
				{desc: "reject nondecimal numeric character", value: "name\u00b2", expectedErr: true},
				{desc: "reject slash", value: "name/child", expectedErr: true},
				{desc: "reject backslash", value: "name\\child", expectedErr: true},
				{desc: "reject slash alongside allowed punctuation", value: "0PLS..name-_/child", expectedErr: true},
				{desc: "reject backslash alongside allowed punctuation", value: "0PLS..name-_\\child", expectedErr: true},
				{desc: "reject path segments", value: "name/../other", expectedErr: true},
				{desc: "reject leading path segments", value: "../other-name", expectedErr: true},
				{desc: "reject encoded slash", value: "name%2fchild", expectedErr: true},
				{desc: "reject uppercase encoded slash", value: "name%2Fchild", expectedErr: true},
				{desc: "reject double encoded slash", value: "name%252fchild", expectedErr: true},
				{desc: "reject query delimiter", value: "name?child", expectedErr: true},
				{desc: "reject fragment delimiter", value: "name#child", expectedErr: true},
			},
		},
		{
			name:        "private link service",
			annotations: []string{consts.ServiceAnnotationPLSName},
			cases: []testCase{
				{desc: "reject empty name", value: "", expectedErr: true},
				{desc: "reject whitespace-only name", value: " \t ", expectedErr: true},
				{desc: "allow surrounding whitespace to be trimmed", value: " \t0PLS..name-_\t "},
				{desc: "reject internal space", value: "name child", expectedErr: true},
				{desc: "reject internal newline", value: "name\nchild", expectedErr: true},
				{desc: "reject internal tab", value: "name\tchild", expectedErr: true},
				{desc: "reject name below minimum length", value: "a", expectedErr: true},
				{desc: "allow name at minimum length", value: "ab"},
				{desc: "allow name at maximum length", value: strings.Repeat("a", 64)},
				{desc: "reject name above maximum length", value: strings.Repeat("a", 65), expectedErr: true},
				{desc: "allow leading digit", value: "0name"},
				{desc: "reject leading underscore", value: "_name", expectedErr: true},
				{desc: "reject leading hyphen", value: "-name", expectedErr: true},
				{desc: "reject leading period", value: ".name", expectedErr: true},
				{desc: "allow trailing underscore", value: "a_"},
				{desc: "reject trailing hyphen", value: "name-", expectedErr: true},
				{desc: "reject trailing period", value: "name.", expectedErr: true},
				{desc: "reject parentheses", value: "(name)", expectedErr: true},
				{desc: "reject parentheses alongside allowed punctuation", value: "RG.name_(1)", expectedErr: true},
				{desc: "allow consecutive periods within a name", value: "name..part"},
				{desc: "reject single period as a name", value: ".", expectedErr: true},
				{desc: "reject two periods as a name", value: "..", expectedErr: true},
				{desc: "allow mixed underscores hyphens and periods", value: "0PLS..name-_"},
				{desc: "reject Unicode letters", value: "\u8cc7\u6e90", expectedErr: true},
				{desc: "reject Unicode decimal digit", value: "name-\u0661", expectedErr: true},
				{desc: "reject nondecimal numeric character", value: "name\u00b2", expectedErr: true},
				{desc: "reject slash", value: "name/child", expectedErr: true},
				{desc: "reject backslash", value: "name\\child", expectedErr: true},
				{desc: "reject slash alongside allowed punctuation", value: "0PLS..name-_/child", expectedErr: true},
				{desc: "reject backslash alongside allowed punctuation", value: "0PLS..name-_\\child", expectedErr: true},
				{desc: "reject path segments", value: "name/../other", expectedErr: true},
				{desc: "reject leading path segments", value: "../other-name", expectedErr: true},
				{desc: "reject encoded slash", value: "name%2fchild", expectedErr: true},
				{desc: "reject uppercase encoded slash", value: "name%2Fchild", expectedErr: true},
				{desc: "reject double encoded slash", value: "name%252fchild", expectedErr: true},
				{desc: "reject query delimiter", value: "name?child", expectedErr: true},
				{desc: "reject fragment delimiter", value: "name#child", expectedErr: true},
			},
		},
		{
			name: "subnet",
			annotations: []string{
				consts.ServiceAnnotationLoadBalancerInternalSubnet,
				consts.ServiceAnnotationPLSIpConfigurationSubnet,
			},
			cases: []testCase{
				{desc: "allow empty annotation for default fallback", value: ""},
				{desc: "allow whitespace-only annotation for default fallback", value: " \t "},
				{desc: "allow surrounding whitespace to be trimmed", value: " \t0Subnet..name-_\t "},
				{desc: "allow name at minimum length", value: "a"},
				{desc: "allow single digit as a name", value: "0"},
				{desc: "allow name at maximum length", value: strings.Repeat("a", 80)},
				{desc: "reject name above maximum length", value: strings.Repeat("a", 81), expectedErr: true},
				{desc: "allow leading digit", value: "0subnet"},
				{desc: "allow trailing underscore", value: "a_"},
				{desc: "allow mixed underscores hyphens and periods", value: "0Subnet..name-_"},
				{desc: "reject single underscore", value: "_", expectedErr: true},
				{desc: "reject leading underscore", value: "_subnet", expectedErr: true},
				{desc: "reject leading hyphen", value: "-subnet", expectedErr: true},
				{desc: "reject leading period", value: ".subnet", expectedErr: true},
				{desc: "reject trailing hyphen", value: "subnet-", expectedErr: true},
				{desc: "reject trailing period", value: "subnet.", expectedErr: true},
				{desc: "reject single period", value: ".", expectedErr: true},
				{desc: "reject two periods", value: "..", expectedErr: true},
				{desc: "reject internal space", value: "subnet child", expectedErr: true},
				{desc: "reject internal newline", value: "subnet\nchild", expectedErr: true},
				{desc: "reject internal tab", value: "subnet\tchild", expectedErr: true},
				{desc: "reject parentheses", value: "subnet(1)", expectedErr: true},
				{desc: "reject Unicode letters", value: "\u8cc7\u6e90", expectedErr: true},
				{desc: "reject Unicode decimal digit", value: "subnet-\u0661", expectedErr: true},
				{desc: "reject nondecimal numeric character", value: "subnet\u00b2", expectedErr: true},
				{desc: "reject slash", value: "subnet/child", expectedErr: true},
				{desc: "reject backslash", value: "subnet\\child", expectedErr: true},
				{desc: "reject path segments", value: "subnet/../other", expectedErr: true},
				{desc: "reject leading path segments", value: "../other-subnet", expectedErr: true},
				{desc: "reject encoded slash", value: "subnet%2fchild", expectedErr: true},
				{desc: "reject uppercase encoded slash", value: "subnet%2Fchild", expectedErr: true},
				{desc: "reject double encoded slash", value: "subnet%252fchild", expectedErr: true},
				{desc: "reject query delimiter", value: "subnet?child", expectedErr: true},
				{desc: "reject fragment delimiter", value: "subnet#child", expectedErr: true},
			},
		},
	}
	for _, group := range ruleGroups {
		t.Run(group.name, func(t *testing.T) {
			for _, test := range group.cases {
				t.Run(test.desc, func(t *testing.T) {
					for _, annotation := range group.annotations {
						t.Run(annotation, func(t *testing.T) {
							service := &v1.Service{ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{annotation: test.value},
							}}
							if annotation == consts.ServiceAnnotationPLSResourceGroup || annotation == consts.ServiceAnnotationPLSName || annotation == consts.ServiceAnnotationPLSIpConfigurationSubnet {
								service.Annotations[consts.ServiceAnnotationPLSCreation] = "true"
							}
							if annotation == consts.ServiceAnnotationLoadBalancerInternalSubnet {
								service.Annotations[consts.ServiceAnnotationLoadBalancerInternal] = "true"
							}
							err := validateServiceResourceNameAnnotations(service)
							if test.expectedErr {
								assert.ErrorContains(t, err, fmt.Sprintf("%q=%q", annotation, strings.TrimSpace(test.value)))
							} else {
								assert.NoError(t, err)
							}
						})
					}
				})
			}
		})
	}
}

func TestValidateServiceResourceNameAnnotations(t *testing.T) {
	tests := []struct {
		desc                     string
		annotations              map[string]string
		expectedErrorAnnotations []string
		expectedRuleMessages     []string
	}{
		{desc: "allow nil annotations"},
		{desc: "allow empty annotations", annotations: map[string]string{}},
		{
			desc:        "ignore unrelated annotations",
			annotations: map[string]string{"example.com/setting": "name/child"},
		},
		{
			desc: "allow missing optional name annotations when internal LB and PLS are enabled",
			annotations: map[string]string{
				consts.ServiceAnnotationLoadBalancerInternal: "true",
				consts.ServiceAnnotationPLSCreation:          "true",
			},
		},
		{
			desc: "allow valid resource names",
			annotations: map[string]string{
				consts.ServiceAnnotationLoadBalancerResourceGroup:  "rg-one",
				consts.ServiceAnnotationLoadBalancerInternal:       "true",
				consts.ServiceAnnotationLoadBalancerInternalSubnet: "lb-subnet",
				consts.ServiceAnnotationPLSCreation:                "true",
				consts.ServiceAnnotationPLSResourceGroup:           "rg-two",
				consts.ServiceAnnotationPLSName:                    "pls-name",
				consts.ServiceAnnotationPLSIpConfigurationSubnet:   "pls-subnet",
			},
		},
		{
			desc: "ignore invalid PLS annotations when PLS creation annotation is absent",
			annotations: map[string]string{
				consts.ServiceAnnotationPLSResourceGroup:         "pls-rg/child",
				consts.ServiceAnnotationPLSName:                  "pls/name",
				consts.ServiceAnnotationPLSIpConfigurationSubnet: "pls/subnet",
			},
		},
		{
			desc: "ignore invalid PLS annotations when PLS creation is false",
			annotations: map[string]string{
				consts.ServiceAnnotationPLSCreation:              "false",
				consts.ServiceAnnotationPLSResourceGroup:         "pls-rg/child",
				consts.ServiceAnnotationPLSName:                  "pls/name",
				consts.ServiceAnnotationPLSIpConfigurationSubnet: "pls/subnet",
			},
		},
		{
			desc: "ignore empty PLS name when PLS creation is false",
			annotations: map[string]string{
				consts.ServiceAnnotationPLSCreation: "false",
				consts.ServiceAnnotationPLSName:     "",
			},
		},
		{
			desc: "report empty PLS name when PLS creation is true",
			annotations: map[string]string{
				consts.ServiceAnnotationPLSCreation: "true",
				consts.ServiceAnnotationPLSName:     "",
			},
			expectedErrorAnnotations: []string{consts.ServiceAnnotationPLSName},
			expectedRuleMessages:     []string{"a private link service name must"},
		},
		{
			desc: "report only invalid PLS name when other resource names are valid",
			annotations: map[string]string{
				consts.ServiceAnnotationLoadBalancerResourceGroup: "rg-one",
				consts.ServiceAnnotationPLSCreation:               "true",
				consts.ServiceAnnotationPLSResourceGroup:          "rg-two",
				consts.ServiceAnnotationPLSName:                   "pls/name",
				consts.ServiceAnnotationPLSIpConfigurationSubnet:  "pls-subnet",
			},
			expectedErrorAnnotations: []string{consts.ServiceAnnotationPLSName},
			expectedRuleMessages:     []string{"a private link service name must"},
		},
		{
			desc: "report only invalid public IP resource group when PLS creation is false",
			annotations: map[string]string{
				consts.ServiceAnnotationLoadBalancerResourceGroup: "rg/child",
				consts.ServiceAnnotationPLSCreation:               "false",
				consts.ServiceAnnotationPLSResourceGroup:          "pls-rg/child",
				consts.ServiceAnnotationPLSName:                   "pls/name",
				consts.ServiceAnnotationPLSIpConfigurationSubnet:  "pls/subnet",
			},
			expectedErrorAnnotations: []string{consts.ServiceAnnotationLoadBalancerResourceGroup},
			expectedRuleMessages:     []string{"a resource group name must"},
		},
		{
			desc: "ignore invalid internal subnet when internal load balancer annotation is absent",
			annotations: map[string]string{
				consts.ServiceAnnotationLoadBalancerInternalSubnet: "lb/subnet",
			},
		},
		{
			desc: "ignore invalid internal subnet when internal load balancer annotation is false",
			annotations: map[string]string{
				consts.ServiceAnnotationLoadBalancerInternal:       "false",
				consts.ServiceAnnotationLoadBalancerInternalSubnet: "lb/subnet",
			},
		},
		{
			desc: "report only invalid internal subnet when PLS creation annotation is absent",
			annotations: map[string]string{
				consts.ServiceAnnotationLoadBalancerInternal:       "true",
				consts.ServiceAnnotationLoadBalancerInternalSubnet: "lb/subnet",
				consts.ServiceAnnotationPLSIpConfigurationSubnet:   "pls/subnet",
			},
			expectedErrorAnnotations: []string{consts.ServiceAnnotationLoadBalancerInternalSubnet},
			expectedRuleMessages:     []string{"a subnet name must"},
		},
		{
			desc: "report only invalid PLS subnet when internal load balancer annotation is absent",
			annotations: map[string]string{
				consts.ServiceAnnotationLoadBalancerInternalSubnet: "lb/subnet",
				consts.ServiceAnnotationPLSCreation:                "true",
				consts.ServiceAnnotationPLSIpConfigurationSubnet:   "pls/subnet",
			},
			expectedErrorAnnotations: []string{consts.ServiceAnnotationPLSIpConfigurationSubnet},
			expectedRuleMessages:     []string{"a subnet name must"},
		},
		{
			desc: "group invalid resource groups under one naming rule",
			annotations: map[string]string{
				consts.ServiceAnnotationLoadBalancerResourceGroup: "rg/one",
				consts.ServiceAnnotationPLSCreation:               "true",
				consts.ServiceAnnotationPLSResourceGroup:          "rg/two",
				consts.ServiceAnnotationPLSName:                   "pls-name",
				consts.ServiceAnnotationPLSIpConfigurationSubnet:  "pls-subnet",
			},
			expectedErrorAnnotations: []string{
				consts.ServiceAnnotationLoadBalancerResourceGroup,
				consts.ServiceAnnotationPLSResourceGroup,
			},
			expectedRuleMessages: []string{"a resource group name must"},
		},
		{
			desc: "group invalid subnets under one naming rule",
			annotations: map[string]string{
				consts.ServiceAnnotationLoadBalancerInternal:       "true",
				consts.ServiceAnnotationLoadBalancerInternalSubnet: "lb/subnet",
				consts.ServiceAnnotationPLSCreation:                "true",
				consts.ServiceAnnotationPLSIpConfigurationSubnet:   "pls/subnet",
			},
			expectedErrorAnnotations: []string{consts.ServiceAnnotationLoadBalancerInternalSubnet, consts.ServiceAnnotationPLSIpConfigurationSubnet},
			expectedRuleMessages:     []string{"a subnet name must"},
		},
		{
			desc: "report invalid PLS resource group, name, and subnet",
			annotations: map[string]string{
				consts.ServiceAnnotationLoadBalancerResourceGroup: "rg-one",
				consts.ServiceAnnotationPLSCreation:               "true",
				consts.ServiceAnnotationPLSResourceGroup:          "rg/two",
				consts.ServiceAnnotationPLSName:                   "pls/name",
				consts.ServiceAnnotationPLSIpConfigurationSubnet:  "pls/subnet",
			},
			expectedErrorAnnotations: []string{
				consts.ServiceAnnotationPLSResourceGroup,
				consts.ServiceAnnotationPLSName,
				consts.ServiceAnnotationPLSIpConfigurationSubnet,
			},
			expectedRuleMessages: []string{"a resource group name must", "a private link service name must", "a subnet name must"},
		},
		{
			desc: "report all invalid resource names",
			annotations: map[string]string{
				consts.ServiceAnnotationLoadBalancerResourceGroup:  "rg/one",
				consts.ServiceAnnotationLoadBalancerInternal:       "true",
				consts.ServiceAnnotationLoadBalancerInternalSubnet: "lb/subnet",
				consts.ServiceAnnotationPLSCreation:                "true",
				consts.ServiceAnnotationPLSResourceGroup:           "rg/two",
				consts.ServiceAnnotationPLSName:                    "pls/name",
				consts.ServiceAnnotationPLSIpConfigurationSubnet:   "pls/subnet",
			},
			expectedErrorAnnotations: []string{
				consts.ServiceAnnotationLoadBalancerResourceGroup,
				consts.ServiceAnnotationPLSResourceGroup,
				consts.ServiceAnnotationPLSName,
				consts.ServiceAnnotationLoadBalancerInternalSubnet,
				consts.ServiceAnnotationPLSIpConfigurationSubnet,
			},
			expectedRuleMessages: []string{"a resource group name must", "a private link service name must", "a subnet name must"},
		},
	}
	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			service := &v1.Service{ObjectMeta: metav1.ObjectMeta{Annotations: test.annotations}}
			err := validateServiceResourceNameAnnotations(service)
			if len(test.expectedErrorAnnotations) == 0 {
				assert.NoError(t, err)
				return
			}
			if !assert.Error(t, err) {
				return
			}
			for _, annotation := range test.expectedErrorAnnotations {
				assert.Contains(t, err.Error(), fmt.Sprintf("%q=%q", annotation, strings.TrimSpace(test.annotations[annotation])))
			}
			expectedAnnotations := sets.NewString(test.expectedErrorAnnotations...)
			for annotation := range test.annotations {
				if !expectedAnnotations.Has(annotation) {
					assert.NotContains(t, err.Error(), fmt.Sprintf("%q=", annotation))
				}
			}
			for _, rule := range test.expectedRuleMessages {
				assert.Equal(t, 1, strings.Count(err.Error(), rule), "rule %q must appear once", rule)
			}
		})
	}
}

func TestGetNICIDFromIPConfigurationID(t *testing.T) {
	testCases := []struct {
		desc              string
		ipConfigurationID string
		expectedNICID     string
	}{
		{
			desc:              "standard standalone/NAP IP configuration ID",
			ipConfigurationID: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/aks-aksmanagedap-d4s1-69vwl-35668088-vmnic-c7ee1387/ipConfigurations/ipconfig1",
			expectedNICID:     "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/aks-aksmanagedap-d4s1-69vwl-35668088-vmnic-c7ee1387",
		},
		{
			desc:              "mixed-case ARM segments",
			ipConfigurationID: "/SUBSCRIPTIONS/Sub-1/RESOURCEGROUPS/MC_RG/providers/microsoft.network/NETWORKINTERFACES/My-NIC/IPCONFIGURATIONS/IPConfig2",
			expectedNICID:     "/SUBSCRIPTIONS/Sub-1/RESOURCEGROUPS/MC_RG/providers/microsoft.network/NETWORKINTERFACES/My-NIC",
		},
		{
			desc:              "unicode resource group name preserves exact prefix",
			ipConfigurationID: "/subscriptions/sub/resourceGroups/\u0130stanbul-rg/providers/Microsoft.Network/networkInterfaces/nic-1/ipConfigurations/ipconfig1",
			expectedNICID:     "/subscriptions/sub/resourceGroups/\u0130stanbul-rg/providers/Microsoft.Network/networkInterfaces/nic-1",
		},
		{
			desc:              "VMSS uniform IP configuration ID returns empty",
			ipConfigurationID: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/0/networkInterfaces/nic/ipConfigurations/ipconfig1",
			expectedNICID:     "",
		},
		{
			desc:              "malformed ID returns empty",
			ipConfigurationID: "invalid-id",
			expectedNICID:     "",
		},
		{
			desc:              "missing ipConfigurations segment returns empty",
			ipConfigurationID: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/nic-1",
			expectedNICID:     "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			assert.Equal(t, tc.expectedNICID, getNICIDFromIPConfigurationID(tc.ipConfigurationID))
		})
	}
}

func TestGetResourceByIPFamily(t *testing.T) {
	testcases := []struct {
		desc             string
		resource         string
		isIPv6           bool
		isDualStack      bool
		expectedResource string
	}{
		{
			"DualStack - IPv4",
			"resource0",
			false,
			true,
			"resource0",
		},
		{
			"DualStack - IPv6",
			"resource0",
			true,
			true,
			"resource0-IPv6",
		},
		{
			"SingleStack - IPv4",
			"resource0",
			false,
			false,
			"resource0",
		},
		{
			"SingleStack - IPv6",
			"resource0",
			true,
			false,
			"resource0",
		},
	}
	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			resource := getResourceByIPFamily(tc.resource, tc.isDualStack, tc.isIPv6)
			assert.Equal(t, tc.expectedResource, resource)
		})
	}
}

func TestIsFIPIPv6(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	testcases := []struct {
		desc           string
		svc            v1.Service
		fip            *armnetwork.FrontendIPConfiguration
		expectedIsIPv6 bool
	}{
		{
			desc: "IPv4",
			svc: v1.Service{
				Spec: v1.ServiceSpec{
					IPFamilies: []v1.IPFamily{v1.IPv4Protocol},
				},
			},
			fip:            nil,
			expectedIsIPv6: false,
		},
		{
			desc: "IPv6",
			svc: v1.Service{
				Spec: v1.ServiceSpec{
					IPFamilies: []v1.IPFamily{v1.IPv6Protocol},
				},
			},
			fip:            nil,
			expectedIsIPv6: true,
		},
		{
			desc: "DualStack IPv4",
			svc: v1.Service{
				Spec: v1.ServiceSpec{
					IPFamilies: []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
				},
			},
			fip: &armnetwork.FrontendIPConfiguration{
				Name: ptr.To("fip"),
			},
			expectedIsIPv6: false,
		},
		{
			desc: "DualStack IPv6",
			svc: v1.Service{
				Spec: v1.ServiceSpec{
					IPFamilies: []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
				},
			},
			fip: &armnetwork.FrontendIPConfiguration{
				Name: ptr.To("fip-IPv6"),
			},
			expectedIsIPv6: true,
		},
		{
			desc: "enpty ip families",
			svc: v1.Service{
				Spec: v1.ServiceSpec{
					IPFamilies: []v1.IPFamily{},
				},
			},
			expectedIsIPv6: false,
		},
	}
	for _, tc := range testcases {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			az := GetTestCloud(ctrl)
			isIPv6, err := az.isFIPIPv6(&tc.svc, tc.fip)
			assert.Nil(t, err)
			assert.Equal(t, tc.expectedIsIPv6, isIPv6)
		})
	}
}

func TestGetResourceIDPrefix(t *testing.T) {
	testcases := []struct {
		desc           string
		id             string
		expectedPrefix string
	}{
		{"normal", "a/b/c", "a/b"},
		{"no-slash", "ab", "ab"},
	}
	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			prefix := getResourceIDPrefix(tc.id)
			assert.Equal(t, tc.expectedPrefix, prefix)
		})
	}
}

func TestIsInternalLoadBalancer(t *testing.T) {
	tests := []struct {
		name     string
		lb       armnetwork.LoadBalancer
		expected bool
	}{
		{
			name: "internal load balancer",
			lb: armnetwork.LoadBalancer{
				Name: ptr.To("test-internal"),
			},
			expected: true,
		},
		{
			name: "internal load balancer",
			lb: armnetwork.LoadBalancer{
				Name: ptr.To("TEST-INTERNAL"),
			},
			expected: true,
		},
		{
			name: "not internal load balancer",
			lb: armnetwork.LoadBalancer{
				Name: ptr.To("test"),
			},
			expected: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			lb := test.lb
			result := isInternalLoadBalancer(&lb)
			assert.Equal(t, test.expected, result)
		})
	}
}
