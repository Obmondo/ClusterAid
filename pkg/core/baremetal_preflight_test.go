// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// A stale kernel stops a host whose node isn't Ready, and an upgrade without a healthy Ready node.
// Otherwise it only warns.
func TestStaleKernelVerdict(t *testing.T) {
	stale := func(address string, ready bool) hostKernel {
		return hostKernel{address: address, staleKernel: "6.8.0-50", nodeReady: ready}
	}
	healthy := hostKernel{address: "10.0.0.2", nodeReady: true}

	tests := []struct {
		name         string
		hosts        []hostKernel
		upgrading    bool
		wantWarnings int
		wantProblem  string
	}{
		{name: "no stale kernel", hosts: []hostKernel{healthy}, upgrading: true},
		{name: "new host", hosts: []hostKernel{stale("10.0.0.1", false), healthy}, wantProblem: "Host 10.0.0.1 runs kernel 6.8.0-50, but its modules are gone"},
		{name: "single node, sync", hosts: []hostKernel{stale("10.0.0.1", true)}, wantWarnings: 1},
		{name: "single node, upgrade", hosts: []hostKernel{stale("10.0.0.1", true)}, upgrading: true, wantProblem: noOtherReadyNode},
		{name: "upgrade with a healthy node", hosts: []hostKernel{stale("10.0.0.1", true), healthy}, upgrading: true, wantWarnings: 1},
		{name: "upgrade, every node stale", hosts: []hostKernel{stale("10.0.0.1", true), stale("10.0.0.3", true)}, upgrading: true, wantProblem: noOtherReadyNode},
		{name: "upgrade, the healthy node not Ready", hosts: []hostKernel{stale("10.0.0.1", true), {address: "10.0.0.2"}}, upgrading: true, wantProblem: noOtherReadyNode},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			warnings, problem := staleKernelVerdict(tt.hosts, tt.upgrading)
			assert.Len(t, warnings, tt.wantWarnings)
			if tt.wantProblem == "" {
				assert.Empty(t, problem)
				return
			}
			assert.Contains(t, problem, tt.wantProblem)
		})
	}
}
