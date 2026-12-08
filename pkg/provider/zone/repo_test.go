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

package zone

import (
	"context"
	"fmt"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/providerclient/mock_providerclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/consts"
)

func TestRepo_ListZones(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider *armresources.Provider
		expected map[string][]string
	}{
		{
			name: "public IP zones are independent of other resources",
			provider: &armresources.Provider{ResourceTypes: []*armresources.ProviderResourceType{
				{
					ResourceType: to.Ptr("loadBalancers"),
					ZoneMappings: []*armresources.ZoneMapping{{
						Location: to.Ptr("East US 2"),
						Zones:    to.SliceOfPtrs("1", "2", "3", "4"),
					}},
				},
				{
					ResourceType: to.Ptr("PUBLICIPADDRESSES"),
					ZoneMappings: []*armresources.ZoneMapping{{
						Location: to.Ptr("East US 2"),
						Zones:    to.SliceOfPtrs("1", "2", "3"),
					}},
				},
			}},
			expected: map[string][]string{"eastus2": {"1", "2", "3"}},
		},
		{
			name:     "absent resource metadata",
			provider: &armresources.Provider{},
			expected: map[string][]string{},
		},
		{
			name: "absent zone mappings",
			provider: &armresources.Provider{ResourceTypes: []*armresources.ProviderResourceType{{
				ResourceType: to.Ptr(consts.PublicIPAddressResourceType),
			}}},
			expected: map[string][]string{},
		},
		{
			name: "mixed validity retains valid zones",
			provider: &armresources.Provider{ResourceTypes: []*armresources.ProviderResourceType{
				nil,
				{},
				{
					ResourceType: to.Ptr(consts.PublicIPAddressResourceType),
					ZoneMappings: []*armresources.ZoneMapping{
						nil,
						{Zones: to.SliceOfPtrs("4")},
						{Location: to.Ptr(""), Zones: to.SliceOfPtrs("4")},
						{Location: to.Ptr(" \t "), Zones: to.SliceOfPtrs("4")},
						{
							Location: to.Ptr(" East US 2 "),
							Zones:    []*string{to.Ptr("1"), nil, to.Ptr(""), to.Ptr(" "), to.Ptr("2"), to.Ptr("3")},
						},
						{Location: to.Ptr("West US")},
					},
				},
			}},
			expected: map[string][]string{"eastus2": {"1", "2", "3"}, "westus": {}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			client := mock_providerclient.NewMockInterface(ctrl)
			repo, err := NewRepo(client)
			assert.NoError(t, err)

			client.EXPECT().GetProvider(gomock.Any(), consts.NetworkProviderNamespace).Return(tc.provider, nil).Times(1)

			zones, err := repo.ListZones(context.Background())
			assert.NoError(t, err)
			assert.Equal(t, tc.expected, zones)
		})
	}

	t.Run("return error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		client := mock_providerclient.NewMockInterface(ctrl)
		repo, err := NewRepo(client)
		assert.NoError(t, err)

		expectedErr := fmt.Errorf("error")
		client.EXPECT().GetProvider(gomock.Any(), consts.NetworkProviderNamespace).Return(nil, expectedErr).Times(1)

		_, err = repo.ListZones(context.Background())
		assert.ErrorIs(t, err, expectedErr)
	})
}
