// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package hetzner

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/hetznercloud/hcloud-go/hcloud"
	"k8s.io/utils/ptr"

	"github.com/Obmondo/clusteraid/pkg/config"
)

// DisableDeletionProtection disables deletion protection on the KubeAPI LB, so that
// CAPH can delete it during cluster teardown.
func (h *Hetzner) DisableDeletionProtection(ctx context.Context) error {
	clusterName := config.ParsedGeneralConfig.Cluster.Name

	// Disable deletion protection on the KubeAPI LB.
	lb, response, err := h.loadBalancerClient.Get(ctx, clusterName)
	if err != nil {
		return fmt.Errorf("looking up Hetzner LB for deletion protection disable: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("looking up Hetzner LB: unexpected status %d", response.StatusCode)
	}
	if lb != nil && lb.Protection.Delete {
		_, response, err = h.loadBalancerClient.ChangeProtection(ctx, lb,
			hcloud.LoadBalancerChangeProtectionOpts{Delete: ptr.To(false)},
		)
		if err != nil {
			return fmt.Errorf("disabling deletion protection on Hetzner LB: %w", err)
		}
		// HCloud's ChangeProtection endpoint creates an Action and
		// returns 201 Created, not 200 OK. Accept both.
		if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusCreated {
			return fmt.Errorf("disabling deletion protection on Hetzner LB: unexpected status %d", response.StatusCode)
		}
		slog.InfoContext(ctx, "Disabled deletion protection on Hetzner LB")
	}

	return nil
}
