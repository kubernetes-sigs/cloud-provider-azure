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

// RunCleanupActions runs each cleanup action, preserving an in-flight panic and
// logging cleanup failures that would otherwise hide it.
func RunCleanupActions(actions *[]func()) {
	primary := recover()
	for _, action := range *actions {
		if p := runAndRecover(action); p != nil {
			if primary == nil {
				primary = p
			} else {
				Logf("cleanup action failed while another panic was in progress: %v", p)
			}
		}
	}
	if primary != nil {
		panic(primary)
	}
}

func runAndRecover(action func()) (recovered any) {
	defer func() { recovered = recover() }()
	action()
	return nil
}
