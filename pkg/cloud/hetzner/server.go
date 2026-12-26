// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package hetzner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/hetznercloud/hcloud-go/hcloud"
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
