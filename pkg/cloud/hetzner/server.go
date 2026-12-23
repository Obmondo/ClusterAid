// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package hetzner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/hetznercloud/hcloud-go/hcloud"
	"k8s.io/utils/ptr"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
)

// GetHCloudServerIDsForCluster returns IDs of the HCloud servers associated with the given
// Kubernetes cluster which was provisioned using Cluster API Provider Hetzner (CAPH).
func (h *Hetzner) GetHCloudServerIDsForCluster(ctx context.Context, name string) ([]int, error) {
	servers, response, err := h.serverClient.List(ctx, hcloud.ServerListOpts{
		ListOpts: hcloud.ListOpts{
			LabelSelector: "caph-cluster-" + name,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("listing HCloud servers for cluster %q: %w", name, err)
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("listing HCloud servers for cluster %q: unexpected status %d", name, response.StatusCode)
	}

	serverIDs := make([]int, 0, len(servers))
	for _, s := range servers {
		serverIDs = append(serverIDs, s.ID)
	}
	return serverIDs, nil
}

// bastionServerName returns the name of the bastion host's HCloud server.
func bastionServerName(clusterName string) string {
	return clusterName + "-bastion"
}

// CreateBastionHost creates the bastion host, if it doesn't already exist, and
// ensures it's attached to the given Hetzner Network.
//
// The bastion host is only an SSH jump host into the cluster's nodes :
//
//	ssh -J root@<bastion-public-ip> root@<node-private-ip>
//
// Nothing is configured on it, and no cluster traffic goes through it : HCloud
// nodes reach the internet over their own public IPv4.
func (h *Hetzner) CreateBastionHost(ctx context.Context, networkID int) error {
	serverName := bastionServerName(config.ParsedGeneralConfig.Cluster.Name)

	server, err := h.findOrCreateBastionServer(ctx, serverName, networkID)
	if err != nil {
		return err
	}

	// Without the private network, the bastion host can't reach the nodes.
	privateIP, err := h.ensureServerAttachedToNetwork(ctx, server, networkID)
	if err != nil {
		return err
	}

	slog.InfoContext(ctx, "Bastion host is ready",
		slog.String("public-ip", server.PublicNet.IPv4.IP.String()),
		slog.String("private-ip", privateIP.String()),
	)
	progress.FromCtx(ctx).Substep("Created Bastion Host")
	return nil
}

// findOrCreateBastionServer returns the existing HCloud server named
// serverName if it exists, otherwise creates a fresh bastion host using the
// configured server type (cloud.hetzner.hcloud.bastionServerType, default
// cpx22 — a small cost-optimized x86 box) attached to networkID with a public
// IPv4. Cost-optimized types can have uneven per-datacenter stock, so try each
// location in constants.HCloudBastionLocations before giving up.
func (h *Hetzner) findOrCreateBastionServer(ctx context.Context, serverName string, networkID int) (*hcloud.Server, error) {
	hetznerConfig := config.ParsedGeneralConfig.Cloud.Hetzner
	clusterName := config.ParsedGeneralConfig.Cluster.Name

	server, response, err := h.serverClient.GetByName(ctx, serverName)
	if err != nil {
		return nil, fmt.Errorf("searching for bastion host %q: %w", serverName, err)
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("searching for bastion host %q: unexpected status %d", serverName, response.StatusCode)
	}
	if server != nil {
		slog.InfoContext(ctx, "Bastion host already exists")
		return server, nil
	}

	sshKeyPair, response, err := h.hcloudClient.SSHKey.GetByName(ctx, hetznerConfig.SSHKeyPair.Name)
	if err != nil {
		return nil, fmt.Errorf("getting HCloud SSH keypair %q: %w", hetznerConfig.SSHKeyPair.Name, err)
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("getting HCloud SSH keypair %q: unexpected status %d", hetznerConfig.SSHKeyPair.Name, response.StatusCode)
	}

	opts := hcloud.ServerCreateOpts{
		Name:       serverName,
		ServerType: &hcloud.ServerType{Name: hetznerConfig.HCloud.BastionServerType},
		Image:      &hcloud.Image{Name: constants.HCloudServerImageUbuntu2604},
		SSHKeys:    []*hcloud.SSHKey{{ID: sshKeyPair.ID}},
		Networks:   []*hcloud.Network{{ID: networkID}},
		PublicNet: &hcloud.ServerCreatePublicNet{
			EnableIPv4: true,
			EnableIPv6: false,
		},
		Labels: map[string]string{
			fmt.Sprintf("caph-cluster-%s", clusterName): "owned",
		},
		StartAfterCreate: ptr.To(true),
	}

	var lastErr error
	for _, location := range constants.HCloudBastionLocations {
		opts.Location = &hcloud.Location{Name: location}

		result, response, err := h.serverClient.Create(ctx, opts)
		switch {
		case err == nil && response.StatusCode == http.StatusCreated:
			slog.InfoContext(ctx, "Created bastion host server",
				slog.String("location", location))

			// Protect the bastion host from accidental deletion AND
			// rebuild. Hetzner's API requires both flags to be sent
			// together (the action rejects requests that toggle only
			// one with `'delete' and 'rebuild' field required to be
			// the same value`).
			_, response, err = h.serverClient.ChangeProtection(ctx,
				result.Server,
				hcloud.ServerChangeProtectionOpts{
					Delete:  ptr.To(true),
					Rebuild: ptr.To(true),
				},
			)
			if err != nil {
				return nil, fmt.Errorf("enabling deletion protection on bastion host: %w", err)
			}
			// HCloud's ChangeProtection endpoint creates an Action and
			// returns 201 Created, not 200 OK. Accept both so we don't
			// flag the success case as an error.
			if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusCreated {
				return nil, fmt.Errorf("enabling deletion protection on bastion host: unexpected status %d", response.StatusCode)
			}
			slog.InfoContext(ctx, "Enabled deletion protection on bastion host")

			return result.Server, nil

		case err != nil && isHCloudResourceUnavailable(err):
			slog.WarnContext(ctx, "Bastion host placement failed at location, trying next",
				slog.String("location", location),
				slog.String("error", err.Error()),
			)
			lastErr = err
			continue

		case err != nil:
			return nil, fmt.Errorf("creating bastion host %q at %s: %w", serverName, location, err)

		default:
			return nil, fmt.Errorf("creating bastion host %q at %s: unexpected status %d", serverName, location, response.StatusCode)
		}
	}

	return nil, fmt.Errorf(
		"bastion host %q could not be created: server type %q is unavailable "+
			"(out of stock or not offered) in every tried location %v. Set "+
			"cloud.hetzner.hcloud.bastionServerType to a type available in your region "+
			"(`hcloud server-type list`), or retry once stock returns; last Hetzner error: %w",
		serverName, hetznerConfig.HCloud.BastionServerType,
		constants.HCloudBastionLocations, lastErr)
}

// isHCloudResourceUnavailable reports whether err is a Hetzner API
// error with code resource_unavailable — typically a transient
// out-of-stock condition for the requested server type at the
// chosen datacenter.
func isHCloudResourceUnavailable(err error) bool {
	var hcloudErr hcloud.Error
	if !errors.As(err, &hcloudErr) {
		return false
	}
	return hcloudErr.Code == hcloud.ErrorCodeResourceUnavailable
}

// ensureServerAttachedToNetwork resolves the server's private IP in
// networkID. Hetzner's `Server.Create` with `Networks: [...]` returns
// before the attachment action completes, so the returned server's
// `PrivateNet` is often still empty for a few seconds. Same story on
// re-runs where `Server.GetByName`'s response races with an in-flight
// attach. We poll `GetByID` until the attachment shows up, then fall
// back to an explicit `AttachToNetwork` for the genuinely-orphaned
// case (manual console deletion that left a different server stale).
func (h *Hetzner) ensureServerAttachedToNetwork(ctx context.Context, server *hcloud.Server, networkID int) (net.IP, error) {
	if ip := privateIPOnNetwork(server, networkID); ip != nil {
		return ip, nil
	}

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		fresh, _, err := h.serverClient.GetByID(ctx, server.ID)
		if err != nil {
			return nil, fmt.Errorf("re-fetching bastion host %d: %w", server.ID, err)
		}
		if fresh == nil {
			return nil, fmt.Errorf("bastion host %d not found on re-fetch", server.ID)
		}
		if ip := privateIPOnNetwork(fresh, networkID); ip != nil {
			return ip, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}

	// Hetzner's auto-attach (via Networks in CreateOpts) didn't fire
	// within the deadline — likely a stale orphan. Attempt an
	// explicit attach.
	slog.InfoContext(ctx, "Bastion host still not attached to network after polling; attaching explicitly",
		slog.Int64("server-id", int64(server.ID)),
		slog.Int("network-id", networkID),
	)
	_, _, err := h.serverClient.AttachToNetwork(ctx, server, hcloud.ServerAttachToNetworkOpts{
		Network: &hcloud.Network{ID: networkID},
	})
	if err != nil {
		return nil, fmt.Errorf("attaching bastion host %d to network %d: %w", server.ID, networkID, err)
	}

	attached, _, err := h.serverClient.GetByID(ctx, server.ID)
	if err != nil {
		return nil, fmt.Errorf("re-fetching bastion host %d after attach: %w", server.ID, err)
	}
	if ip := privateIPOnNetwork(attached, networkID); ip != nil {
		return ip, nil
	}
	return nil, fmt.Errorf("bastion host %d still not attached to network %d after explicit attach", server.ID, networkID)
}

// privateIPOnNetwork returns the server's private IP within networkID,
// or nil when the server has no attachment to that network.
func privateIPOnNetwork(server *hcloud.Server, networkID int) net.IP {
	for _, pn := range server.PrivateNet {
		if pn.Network != nil && pn.Network.ID == networkID {
			return pn.IP
		}
	}
	return nil
}

type (
	GetServerResponseBody struct {
		Server Server `json:"server"`
	}

	Server struct {
		IP string `json:"server_ip"`
	}
)

// getHetznerBareMetalServerIP fetches the public IPv4 address of the Hetzner bare-metal
// server with the given ID.
func (h *Hetzner) getHetznerBareMetalServerIP(id string) (string, error) {
	response, err := h.robotClient.R().Get("/server/" + id)
	if err != nil {
		return "", fmt.Errorf("getting server %s details: %w", id, err)
	}
	if response.StatusCode() != http.StatusOK {
		return "", fmt.Errorf("getting server %s details: unexpected status %d", id, response.StatusCode())
	}

	var body GetServerResponseBody
	if err := json.Unmarshal(response.Body(), &body); err != nil {
		return "", fmt.Errorf("unmarshalling server %s response: %w", id, err)
	}

	return body.Server.IP, nil
}
