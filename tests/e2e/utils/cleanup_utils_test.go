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

package utils

import (
	"bytes"
	"errors"
	"testing"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/stretchr/testify/assert"
)

func TestRunCleanupActions(t *testing.T) {
	testcases := []struct {
		name        string
		failures    map[string]bool
		bodyFailure bool
	}{
		{name: "success"},
		{name: "IPv6 failure", failures: map[string]bool{"ipv6": true}},
		{name: "multiple failures", failures: map[string]bool{"ipv6": true, "ipv4": true}},
		{name: "service failure", failures: map[string]bool{"service": true}},
		{name: "body assertion failure", bodyFailure: true},
		{name: "body and cleanup failures", bodyFailure: true, failures: map[string]bool{"ipv6": true}},
	}
	for _, testcase := range testcases {
		t.Run(testcase.name, func(t *testing.T) {
			var attempted, reported []string
			var actions []func()
			for _, resource := range []string{"service", "ipv6", "ipv4", "resource group"} {
				resource := resource
				actions = append(actions, func() {
					attempted = append(attempted, resource)
					if testcase.failures[resource] {
						expect := gomega.NewGomega(func(message string, _ ...int) {
							reported = append(reported, resource)
							panic(message)
						})
						expect.Expect(errors.New(resource + " deletion failed")).NotTo(gomega.HaveOccurred())
					}
				})
			}

			var logs bytes.Buffer
			ginkgo.GinkgoWriter.TeeTo(&logs)
			t.Cleanup(ginkgo.GinkgoWriter.ClearTeeWriters)
			bodyErr := errors.New("connectivity timeout")
			var panicValue any
			func() {
				defer func() { panicValue = recover() }()
				defer RunCleanupActions(&actions)
				if testcase.bodyFailure {
					panic(bodyErr)
				}
			}()

			assert.Equal(t, []string{"service", "ipv6", "ipv4", "resource group"}, attempted)
			assert.Len(t, reported, len(testcase.failures))
			switch {
			case testcase.bodyFailure:
				assert.Same(t, bodyErr, panicValue)
				if len(testcase.failures) > 0 {
					assert.Contains(t, logs.String(), "ipv6 deletion failed")
				}
			case len(testcase.failures) > 0:
				msg, ok := panicValue.(string)
				assert.True(t, ok)
				assert.Contains(t, msg, firstFailingResource(testcase.failures))
			default:
				assert.Nil(t, panicValue)
			}
		})
	}
}

func firstFailingResource(failures map[string]bool) string {
	for _, resource := range []string{"service", "ipv6", "ipv4", "resource group"} {
		if failures[resource] {
			return resource
		}
	}
	return ""
}
