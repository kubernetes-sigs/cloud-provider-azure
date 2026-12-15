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

// Generate mocks for the repository interface
//go:generate mockgen -destination=./mock_repo.go -package=zone -copyright_file ../../../hack/boilerplate/boilerplate.generatego.txt -source=repo.go Repository

import (
	"context"
	"strings"

	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/providerclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/consts"
)

type Repository interface {
	// ListZones returns supported public-IP zones by normalized region.
	ListZones(ctx context.Context) (map[string][]string, error)
}

type repo struct {
	client providerclient.Interface
}

func NewRepo(client providerclient.Interface) (Repository, error) {
	return &repo{client: client}, nil
}

// NormalizeRegion returns the cache key for an Azure location or display name.
func NormalizeRegion(location string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(location), " ", ""))
}

func (r *repo) ListZones(ctx context.Context) (map[string][]string, error) {
	provider, err := r.client.GetProvider(ctx, consts.NetworkProviderNamespace)
	if err != nil {
		return nil, err
	}

	rv := make(map[string][]string)
	for _, resource := range provider.ResourceTypes {
		if resource == nil || resource.ResourceType == nil ||
			!strings.EqualFold(*resource.ResourceType, consts.PublicIPAddressResourceType) {
			continue
		}
		for _, mapping := range resource.ZoneMappings {
			if mapping == nil || mapping.Location == nil {
				continue
			}
			region := NormalizeRegion(*mapping.Location)
			if region == "" {
				continue
			}
			zones := make([]string, 0, len(mapping.Zones))
			for _, zone := range mapping.Zones {
				if zone != nil && strings.TrimSpace(*zone) != "" {
					zones = append(zones, *zone)
				}
			}
			rv[region] = zones
		}
	}

	return rv, nil
}
