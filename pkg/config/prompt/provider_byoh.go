// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package prompt

import (
	"fmt"
	"net"
	"slices"
	"strings"

	"github.com/charmbracelet/huh"

	"github.com/Obmondo/clusteraid/pkg/cloud/byoh"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// byohPrompter collects a Platform9 BYOH cluster. Hosts are collected with the generic bare-metal
// flow (same fields), then the BYOH specifics.
type byohPrompter struct{}

func newBYOHProvider() *byohPrompter {
	return &byohPrompter{}
}

func (p *byohPrompter) SummaryLines(cfg *PromptedConfig) []string {
	// Labels pad to 15 columns, like every other summary line.
	return []string{
		fmt.Sprintf("  Endpoint:      %s:%s (virtual IP)", cfg.BareMetalEndpointHost, cfg.BareMetalEndpointPort),
		fmt.Sprintf("  Control plane: %d host(s)", len(cfg.BareMetalControlPlaneHosts)),
		fmt.Sprintf("  Workers:       %d host(s)", len(cfg.BareMetalWorkerHosts)),
		fmt.Sprintf("  Ubuntu:        %s", cfg.BYOHOSVersion),
		fmt.Sprintf("  This machine:  %s, as the hosts reach it", cfg.BYOHManagementAPIHost),
	}
}

func (p *byohPrompter) RunCredentialsForm(cfg *PromptedConfig, _ *autoDetectedConfig) error {
	if cfg.BareMetalSSHPort == "" {
		cfg.BareMetalSSHPort = "22"
	}
	if cfg.BareMetalEndpointPort == "" {
		cfg.BareMetalEndpointPort = "6443"
	}
	// The version step asks it : a resumed config that skipped it may not have it.
	if cfg.BYOHOSVersion == "" {
		if err := promptBYOHOSVersion(cfg); err != nil {
			return err
		}
	}
	if cfg.BYOHManagementAPIHost == "" {
		cfg.BYOHManagementAPIHost = outboundIP()
	}

	if err := ui.NewForm(
		huh.NewGroup(
			huh.NewNote().
				Title("Experimental").
				Description("BYOH (Platform9 Cluster API Provider Bring Your Own Host) builds the cluster "+
					"on Ubuntu hosts you already have, with Cluster API. The hosts must reach this machine "+
					"during bootstrap; after it, the cluster manages itself."),
			huh.NewInput().
				Title("This machine's address, as the hosts see it:").
				Description("The BYOH agent on every host talks to the management cluster's API here (port 6550).").
				Value(&cfg.BYOHManagementAPIHost).
				Validate(NonEmpty),
		).Title("BYOH"),
	).Run(); err != nil {
		return err
	}

	phase := genericBMPhaseCP
	for phase != genericBMPhaseDone {
		next, err := runGenericBareMetalPhase(cfg, phase)
		if err != nil {
			return err
		}
		phase = next
	}
	return nil
}

// promptBYOHEndpoint asks for the kube-vip virtual IP. Unlike the KubeOne flow, it can't default
// to a control-plane host : it must be a free address.
func promptBYOHEndpoint(cfg *PromptedConfig) error {
	return ui.NewForm(
		huh.NewGroup(
			huh.NewInput().
				Title("Control-plane virtual IP:").
				Description("A free IP on the hosts' subnet, outside any DHCP range. kube-vip holds it on one " +
					"control-plane host at a time, and it can't change later.").
				Value(&cfg.BareMetalEndpointHost).
				Validate(func(s string) error {
					if err := IPv4(s); err != nil {
						return err
					}
					for _, host := range slices.Concat(cfg.BareMetalControlPlaneHosts, cfg.BareMetalWorkerHosts) {
						if strings.TrimSpace(s) == host {
							return fmt.Errorf("%s is a host : the virtual IP must be a free address", host)
						}
					}
					return nil
				}),
		).Title("BYOH — API endpoint"),
	).Run()
}

// outboundIP is the source address this machine uses for outbound traffic : a reasonable guess
// for the address the hosts reach it on. Nothing is sent.
func outboundIP() string {
	conn, err := net.Dial("udp", "192.0.2.1:9")
	if err != nil {
		return ""
	}
	defer func() { _ = conn.Close() }()

	addr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		return ""
	}
	return addr.IP.String()
}

// promptBYOHOSVersion asks the hosts' Ubuntu release. It comes before the version step : Platform9
// publishes Kubernetes bundles per release, so it decides which versions BYOH can install.
func promptBYOHOSVersion(cfg *PromptedConfig) error {
	if cfg.BYOHOSVersion == "" {
		cfg.BYOHOSVersion = byoh.OSVersions[0]
	}
	return ui.NewForm(
		huh.NewGroup(
			huh.NewSelect[string]().
				Title("Ubuntu release on the BYOH hosts:").
				Description("Platform9 publishes Kubernetes bundles per release, so it decides the versions offered next.").
				Options(huh.NewOptions(byoh.OSVersions...)...).
				Value(&cfg.BYOHOSVersion),
		),
	).Run()
}
