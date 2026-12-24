// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package hetzner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/hetznercloud/hcloud-go/hcloud"
	"k8s.io/utils/ptr"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
)

// bastionName returns the name of the bastion host's HCloud server and firewall.
func bastionName(clusterName string) string {
	return clusterName + "-bastion"
}

// CreateBastionHost creates the bastion host in the given Hetzner Network, if it
// doesn't already exist.
//
// The bastion host is only an SSH jump host into the cluster's nodes :
//
//	ssh -J root@<bastion-public-ip> root@<node-private-ip>
//
// No cluster traffic goes through it : every node reaches the internet over its
// own public IPv4.
func (h *Hetzner) CreateBastionHost(ctx context.Context, networkID int) error {
	firewall, err := h.ensureBastionFirewall(ctx)
	if err != nil {
		return err
	}

	server, err := h.findOrCreateBastionServer(ctx, networkID, firewall)
	if err != nil {
		return err
	}

	slog.InfoContext(ctx, "Bastion host is ready",
		slog.String("public-ip", server.PublicNet.IPv4.IP.String()),
	)
	progress.FromCtx(ctx).Substep("Created Bastion Host")
	return nil
}

// ensureBastionFirewall creates the HCloud Firewall guarding the bastion host, or
// updates its rules when it already exists. It only lets SSH in, from
// cloud.hetzner.hcloud.bastion.allowSshFrom (anywhere, when that's empty). HCloud
// Firewalls don't filter private network traffic.
func (h *Hetzner) ensureBastionFirewall(ctx context.Context) (*hcloud.Firewall, error) {
	clusterName := config.ParsedGeneralConfig.Cluster.Name
	name := bastionName(clusterName)

	allowSSHFrom := config.ParsedGeneralConfig.Cloud.Hetzner.HCloud.Bastion.AllowSSHFrom
	if len(allowSSHFrom) == 0 {
		slog.WarnContext(ctx, "cloud.hetzner.hcloud.bastion.allowSshFrom is empty, "+
			"so the bastion host accepts SSH from anywhere")
		allowSSHFrom = []string{"0.0.0.0/0"}
	}

	sourceIPs := make([]net.IPNet, 0, len(allowSSHFrom))
	for _, source := range allowSSHFrom {
		if !strings.Contains(source, "/") {
			source += "/32"
		}
		_, sourceCIDR, err := net.ParseCIDR(source)
		if err != nil {
			return nil, fmt.Errorf("parsing cloud.hetzner.hcloud.bastion.allowSshFrom entry %q: %w", source, err)
		}
		sourceIPs = append(sourceIPs, *sourceCIDR)
	}
	rules := []hcloud.FirewallRule{{
		Direction:   hcloud.FirewallRuleDirectionIn,
		Protocol:    hcloud.FirewallRuleProtocolTCP,
		Port:        ptr.To("22"),
		SourceIPs:   sourceIPs,
		Description: ptr.To("SSH"),
	}}

	firewall, _, err := h.firewallClient.GetByName(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("searching for bastion firewall %q: %w", name, err)
	}
	if firewall != nil {
		if _, _, err := h.firewallClient.SetRules(ctx, firewall, hcloud.FirewallSetRulesOpts{Rules: rules}); err != nil {
			return nil, fmt.Errorf("updating bastion firewall %q: %w", name, err)
		}
		return firewall, nil
	}

	result, _, err := h.firewallClient.Create(ctx, hcloud.FirewallCreateOpts{
		Name:   name,
		Labels: map[string]string{fmt.Sprintf("caph-cluster-%s", clusterName): ownedLabelValue},
		Rules:  rules,
	})
	if err != nil {
		return nil, fmt.Errorf("creating bastion firewall %q: %w", name, err)
	}
	slog.InfoContext(ctx, "Created bastion firewall")
	return result.Firewall, nil
}

// ensureBastionFirewallApplied applies the firewall to an already existing
// bastion host, in case it isn't.
func (h *Hetzner) ensureBastionFirewallApplied(ctx context.Context, server *hcloud.Server, firewall *hcloud.Firewall) error {
	for _, applied := range server.PublicNet.Firewalls {
		if applied.Firewall.ID == firewall.ID {
			return nil
		}
	}

	_, _, err := h.firewallClient.ApplyResources(ctx, firewall, []hcloud.FirewallResource{{
		Type:   hcloud.FirewallResourceTypeServer,
		Server: &hcloud.FirewallResourceServer{ID: server.ID},
	}})
	if err != nil {
		return fmt.Errorf("applying firewall to bastion host %q: %w", server.Name, err)
	}
	return nil
}

// findOrCreateBastionServer returns the bastion host if it already exists,
// otherwise creates it behind the given firewall, using the configured server
// type (cloud.hetzner.hcloud.bastion.serverType, default cpx22 — a small
// cost-optimized x86 box) attached to networkID with a public
// v4. Cost-optimized types can have uneven per-datacenter stock, so try each
// location in constants.HCloudBastionLocations before giving up.
func (h *Hetzner) findOrCreateBastionServer(ctx context.Context, networkID int, firewall *hcloud.Firewall) (*hcloud.Server, error) {
	hetznerConfig := config.ParsedGeneralConfig.Cloud.Hetzner
	clusterName := config.ParsedGeneralConfig.Cluster.Name
	serverName := bastionName(clusterName)

	server, response, err := h.serverClient.GetByName(ctx, serverName)
	if err != nil {
		return nil, fmt.Errorf("searching for bastion host %q: %w", serverName, err)
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("searching for bastion host %q: unexpected status %d", serverName, response.StatusCode)
	}
	if server != nil {
		slog.InfoContext(ctx, "Bastion host already exists")
		if err := h.ensureBastionFirewallApplied(ctx, server, firewall); err != nil {
			return nil, err
		}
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
		ServerType: &hcloud.ServerType{Name: hetznerConfig.HCloud.Bastion.ServerType},
		Image:      &hcloud.Image{Name: constants.HCloudServerImageUbuntu2604},
		SSHKeys:    []*hcloud.SSHKey{{ID: sshKeyPair.ID}},
		Networks:   []*hcloud.Network{{ID: networkID}},
		Firewalls:  []*hcloud.ServerCreateFirewall{{Firewall: hcloud.Firewall{ID: firewall.ID}}},
		PublicNet: &hcloud.ServerCreatePublicNet{
			EnableIPv4: true,
			EnableIPv6: false,
		},
		Labels: map[string]string{
			fmt.Sprintf("caph-cluster-%s", clusterName): ownedLabelValue,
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
			"cloud.hetzner.hcloud.bastion.serverType to a type available in your region "+
			"(`hcloud server-type list`), or retry once stock returns; last Hetzner error: %w",
		serverName, hetznerConfig.HCloud.Bastion.ServerType,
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

// DeleteBastionHost deletes the bastion host and its firewall, if they exist.
// Cluster API doesn't know about them : CAPH only deletes the servers it created.
//
// The same goes for the NAT gateway of a cluster bootstrapped before nodes got
// their own public IPv4, so that gets deleted too.
func (h *Hetzner) DeleteBastionHost(ctx context.Context) error {
	clusterName := config.ParsedGeneralConfig.Cluster.Name

	for _, serverName := range []string{bastionName(clusterName), clusterName + "-nat-gateway"} {
		if err := h.deleteProtectedServer(ctx, serverName); err != nil {
			return err
		}
	}

	firewall, _, err := h.firewallClient.GetByName(ctx, bastionName(clusterName))
	if err != nil {
		return fmt.Errorf("searching for bastion firewall: %w", err)
	}
	if firewall == nil {
		return nil
	}

	// The firewall stays in use until HCloud is done deleting the server.
	const maxAttempts = 12
	for attempt := 1; ; attempt++ {
		_, err = h.firewallClient.Delete(ctx, firewall)
		if err == nil {
			slog.InfoContext(ctx, "Deleted bastion firewall")
			return nil
		}
		if !hcloud.IsError(err, hcloud.ErrorCodeResourceInUse) || attempt == maxAttempts {
			return fmt.Errorf("deleting bastion firewall: %w", err)
		}
		h.sleepFunc(5 * time.Second)
	}
}

// deleteProtectedServer lifts the deletion protection of the HCloud server with the
// given name, and deletes it. No-op when the server doesn't exist.
func (h *Hetzner) deleteProtectedServer(ctx context.Context, name string) error {
	server, _, err := h.serverClient.GetByName(ctx, name)
	if err != nil {
		return fmt.Errorf("searching for server %q: %w", name, err)
	}
	if server == nil {
		return nil
	}

	if server.Protection.Delete {
		// Hetzner requires the Delete and Rebuild protection flags to have the
		// same value, so toggle both off.
		_, _, err := h.serverClient.ChangeProtection(ctx, server, hcloud.ServerChangeProtectionOpts{
			Delete:  ptr.To(false),
			Rebuild: ptr.To(false),
		})
		if err != nil {
			return fmt.Errorf("disabling deletion protection on server %q: %w", name, err)
		}
	}

	if _, err := h.serverClient.Delete(ctx, server); err != nil {
		return fmt.Errorf("deleting server %q: %w", name, err)
	}
	slog.InfoContext(ctx, "Deleted server", slog.String("server", name))
	return nil
}
