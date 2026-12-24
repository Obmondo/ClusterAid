// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package hetzner

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hetznercloud/hcloud-go/hcloud"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/config"
)

// newTestHCloudClient returns an HCloud client talking to a fake API which only
// knows about the SSH key with the given name.
func newTestHCloudClient(t *testing.T, sshKeyName string, sshKeyID int) *hcloud.Client {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/ssh_keys", r.URL.Path)
		assert.Equal(t, sshKeyName, r.URL.Query().Get("name"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"ssh_keys":[{"id":%d,"name":%q}]}`, sshKeyID, sshKeyName)
	}))
	t.Cleanup(server.Close)

	return hcloud.NewClient(hcloud.WithEndpoint(server.URL), hcloud.WithToken("test"))
}

// Mutates config.ParsedGeneralConfig — sequential only.
func TestCreateBastionHost(t *testing.T) {
	const (
		networkID = 42
		sshKeyID  = 7
	)

	saved := config.ParsedGeneralConfig
	t.Cleanup(func() { config.ParsedGeneralConfig = saved })
	config.ParsedGeneralConfig = &config.GeneralConfig{
		Cluster: config.ClusterConfig{Name: "demo"},
		Cloud: config.CloudConfig{
			Hetzner: &config.HetznerConfig{
				SSHKeyPair: config.HetznerSSHKeyPair{Name: "demo-key"},
				HCloud: &config.HCloudConfig{Bastion: config.BastionConfig{
					ServerType:   "cpx22",
					AllowSSHFrom: []string{"192.0.2.1", "198.51.100.0/24"},
				}},
			},
		},
	}

	bastion := &hcloud.Server{
		ID:   1,
		Name: "demo-bastion",
		PrivateNet: []hcloud.ServerPrivateNet{
			{Network: &hcloud.Network{ID: networkID}, IP: net.IPv4(10, 0, 0, 2)},
		},
	}

	t.Run("creates a protected and firewalled server with a public IPv4 on the network", func(t *testing.T) {
		firewalls := &fakeFirewallClient{}
		var created []hcloud.ServerCreateOpts
		var protection hcloud.ServerChangeProtectionOpts

		h := &Hetzner{
			firewallClient: firewalls,
			hcloudClient:   newTestHCloudClient(t, "demo-key", sshKeyID),
			serverClient: &fakeServerClient{
				createFn: func(_ context.Context, opts hcloud.ServerCreateOpts) (hcloud.ServerCreateResult, *hcloud.Response, error) {
					created = append(created, opts)
					// Out of stock at the first location.
					if len(created) == 1 {
						return hcloud.ServerCreateResult{}, nil, hcloud.Error{Code: hcloud.ErrorCodeResourceUnavailable}
					}
					return hcloud.ServerCreateResult{Server: bastion}, hcloudResponse(http.StatusCreated), nil
				},
				changeProtectionFn: func(_ context.Context, _ *hcloud.Server, opts hcloud.ServerChangeProtectionOpts) (*hcloud.Action, *hcloud.Response, error) {
					protection = opts
					return nil, hcloudResponse(http.StatusCreated), nil
				},
			},
		}

		require.NoError(t, h.CreateBastionHost(context.Background(), networkID))

		require.Len(t, created, 2)
		assert.NotEqual(t, created[0].Location.Name, created[1].Location.Name)

		opts := created[1]
		assert.Equal(t, "demo-bastion", opts.Name)
		assert.Equal(t, "cpx22", opts.ServerType.Name)
		assert.True(t, opts.PublicNet.EnableIPv4)
		assert.Equal(t, "owned", opts.Labels["caph-cluster-demo"])
		require.Len(t, opts.SSHKeys, 1)
		assert.Equal(t, sshKeyID, opts.SSHKeys[0].ID)
		require.Len(t, opts.Networks, 1)
		assert.Equal(t, networkID, opts.Networks[0].ID)

		require.Len(t, opts.Firewalls, 1)
		assert.Equal(t, firewalls.existing.ID, opts.Firewalls[0].Firewall.ID)
		assert.Equal(t, "demo-bastion", firewalls.existing.Name)
		require.Len(t, firewalls.rules, 1)
		assert.Equal(t, "22", *firewalls.rules[0].Port)
		assert.Equal(t, []string{"192.0.2.1/32", "198.51.100.0/24"}, sourceCIDRs(firewalls.rules[0]))

		require.NotNil(t, protection.Delete)
		require.NotNil(t, protection.Rebuild)
		assert.True(t, *protection.Delete)
		assert.True(t, *protection.Rebuild)
	})

	t.Run("reuses the existing server and firewall, bringing them up to date", func(t *testing.T) {
		firewalls := &fakeFirewallClient{existing: &hcloud.Firewall{ID: 9, Name: "demo-bastion"}}
		h := &Hetzner{
			firewallClient: firewalls,
			serverClient: &fakeServerClient{
				getByNameFn: func(_ context.Context, name string) (*hcloud.Server, *hcloud.Response, error) {
					assert.Equal(t, "demo-bastion", name)
					return bastion, hcloudResponse(http.StatusOK), nil
				},
				createFn: func(_ context.Context, _ hcloud.ServerCreateOpts) (hcloud.ServerCreateResult, *hcloud.Response, error) {
					t.Error("must not create a second bastion host")
					return hcloud.ServerCreateResult{}, nil, fmt.Errorf("unexpected call")
				},
			},
		}

		require.NoError(t, h.CreateBastionHost(context.Background(), networkID))
		assert.Equal(t, []string{"192.0.2.1/32", "198.51.100.0/24"}, sourceCIDRs(firewalls.rules[0]))
		assert.Equal(t, []int{bastion.ID}, firewalls.appliedTo)
	})

	t.Run("allows SSH from anywhere when allowSshFrom is empty", func(t *testing.T) {
		config.ParsedGeneralConfig.Cloud.Hetzner.HCloud.Bastion.AllowSSHFrom = nil
		firewalls := &fakeFirewallClient{}

		_, err := (&Hetzner{firewallClient: firewalls}).ensureBastionFirewall(context.Background())
		require.NoError(t, err)
		assert.Equal(t, []string{"0.0.0.0/0"}, sourceCIDRs(firewalls.rules[0]))
	})
}

// Cluster API doesn't know about the bastion host, nor about the NAT gateway of a
// cluster bootstrapped before nodes got their own public IPv4. Both are protected.
//
// Mutates config.ParsedGeneralConfig — sequential only.
func TestDeleteBastionHost(t *testing.T) {
	saved := config.ParsedGeneralConfig
	t.Cleanup(func() { config.ParsedGeneralConfig = saved })
	config.ParsedGeneralConfig = &config.GeneralConfig{Cluster: config.ClusterConfig{Name: "demo"}}

	for _, existing := range []string{"demo-bastion", "demo-nat-gateway", ""} {
		t.Run("existing server: "+existing, func(t *testing.T) {
			var unprotected []string
			servers := &fakeServerClient{
				getByNameFn: func(_ context.Context, name string) (*hcloud.Server, *hcloud.Response, error) {
					if name != existing {
						return nil, hcloudResponse(http.StatusOK), nil
					}
					return &hcloud.Server{
						Name:       name,
						Protection: hcloud.ServerProtection{Delete: true, Rebuild: true},
					}, hcloudResponse(http.StatusOK), nil
				},
				changeProtectionFn: func(_ context.Context, server *hcloud.Server, opts hcloud.ServerChangeProtectionOpts) (*hcloud.Action, *hcloud.Response, error) {
					assert.False(t, *opts.Delete)
					assert.False(t, *opts.Rebuild)
					unprotected = append(unprotected, server.Name)
					return nil, hcloudResponse(http.StatusCreated), nil
				},
			}
			// In use until the server is gone.
			firewalls := &fakeFirewallClient{existing: &hcloud.Firewall{ID: 9}, inUseFor: 2}

			h := &Hetzner{serverClient: servers, firewallClient: firewalls, sleepFunc: noopSleep}
			require.NoError(t, h.DeleteBastionHost(context.Background()))

			var want []string
			if existing != "" {
				want = []string{existing}
			}
			assert.Equal(t, want, unprotected)
			assert.Equal(t, want, servers.deleted)
			assert.Nil(t, firewalls.existing)
		})
	}
}

// fakeFirewallClient is an HCloud project with at most one firewall.
type fakeFirewallClient struct {
	existing  *hcloud.Firewall
	rules     []hcloud.FirewallRule
	appliedTo []int
	inUseFor  int // Number of times Delete fails since the firewall is in use.
}

func (f *fakeFirewallClient) GetByName(context.Context, string) (*hcloud.Firewall, *hcloud.Response, error) {
	return f.existing, hcloudResponse(http.StatusOK), nil
}

func (f *fakeFirewallClient) Create(_ context.Context, opts hcloud.FirewallCreateOpts) (hcloud.FirewallCreateResult, *hcloud.Response, error) {
	f.existing = &hcloud.Firewall{ID: 9, Name: opts.Name}
	f.rules = opts.Rules
	return hcloud.FirewallCreateResult{Firewall: f.existing}, hcloudResponse(http.StatusCreated), nil
}

func (f *fakeFirewallClient) SetRules(_ context.Context, _ *hcloud.Firewall, opts hcloud.FirewallSetRulesOpts) ([]*hcloud.Action, *hcloud.Response, error) {
	f.rules = opts.Rules
	return nil, hcloudResponse(http.StatusCreated), nil
}

func (f *fakeFirewallClient) ApplyResources(_ context.Context, _ *hcloud.Firewall, resources []hcloud.FirewallResource) ([]*hcloud.Action, *hcloud.Response, error) {
	for _, resource := range resources {
		f.appliedTo = append(f.appliedTo, resource.Server.ID)
	}
	return nil, hcloudResponse(http.StatusCreated), nil
}

func (f *fakeFirewallClient) Delete(context.Context, *hcloud.Firewall) (*hcloud.Response, error) {
	if f.inUseFor > 0 {
		f.inUseFor--
		return nil, hcloud.Error{Code: hcloud.ErrorCodeResourceInUse}
	}
	f.existing = nil
	return hcloudResponse(http.StatusNoContent), nil
}

func sourceCIDRs(rule hcloud.FirewallRule) []string {
	cidrs := make([]string, 0, len(rule.SourceIPs))
	for _, source := range rule.SourceIPs {
		cidrs = append(cidrs, source.String())
	}
	return cidrs
}
