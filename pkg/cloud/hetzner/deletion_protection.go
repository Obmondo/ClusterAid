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

// DisableDeletionProtection disables deletion protection on the KubeAPI LB and
// bastion host so that CAPH can delete them during cluster teardown.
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

	// Clusters bootstrapped before the bastion host replaced the NAT gateway
	// still have a protected NAT gateway server.
	for _, serverName := range []string{
		bastionServerName(clusterName),
		clusterName + "-nat-gateway",
	} {
		if err := h.disableServerDeletionProtection(ctx, serverName); err != nil {
			return err
		}
	}

	return nil
}

// disableServerDeletionProtection disables deletion protection on the HCloud
// server with the given name. No-op when the server doesn't exist or isn't
// protected.
func (h *Hetzner) disableServerDeletionProtection(ctx context.Context, serverName string) error {
	server, response, err := h.serverClient.GetByName(ctx, serverName)
	if err != nil {
		return fmt.Errorf("looking up server %q for deletion protection disable: %w", serverName, err)
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("looking up server %q: unexpected status %d", serverName, response.StatusCode)
	}
	if server == nil || !server.Protection.Delete {
		return nil
	}

	// Hetzner requires Delete and Rebuild protection flags to be
	// sent together (`'delete' and 'rebuild' field required to be
	// the same value`), so toggle both off.
	_, response, err = h.serverClient.ChangeProtection(ctx, server,
		hcloud.ServerChangeProtectionOpts{
			Delete:  ptr.To(false),
			Rebuild: ptr.To(false),
		},
	)
	if err != nil {
		return fmt.Errorf("disabling deletion protection on server %q: %w", serverName, err)
	}
	// HCloud's ChangeProtection endpoint creates an Action and
	// returns 201 Created, not 200 OK. Accept both.
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusCreated {
		return fmt.Errorf("disabling deletion protection on server %q: unexpected status %d", serverName, response.StatusCode)
	}
	slog.InfoContext(ctx, "Disabled deletion protection on server", slog.String("server", serverName))
	return nil
}
