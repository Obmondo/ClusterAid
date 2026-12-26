// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package hetzner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hetznercloud/hcloud-go/hcloud"
)

const (
	// clusterLabelPrefix, with a cluster's name, is the label CAPH puts on everything it creates for it.
	clusterLabelPrefix = "caph-cluster-"
	clusterLabelOwned  = "owned"

	// DrillVolumeLabel is the label the drill's CSI driver puts on every volume it creates, with the
	// drill's name as its value: a volume's own name is only pvc-<uid>.
	DrillVolumeLabel = "clusteraid.io/drill"

	csiVolumeNamePrefix = "pvc-"
)

// How long a drill's deleted servers may take to go. Volumes and the network are free to delete after.
var (
	drillServersGoneTimeout = 10 * time.Minute
	drillPollInterval       = 5 * time.Second
)

// hcloudResource is what a deletion needs to know of a cloud resource.
type hcloudResource struct {
	kind, name string
	labels     map[string]string
	remove     func(context.Context) error
}

func (r hcloudResource) String() string { return r.kind + " " + r.name }

// resourceKind lists one kind of cloud resource. An empty label selector lists them all.
type resourceKind struct {
	name string
	list func(ctx context.Context, opts hcloud.ListOpts) ([]hcloudResource, error)
}

// DrillNameTaken returns the project's resources that have the drill's name, or a name that starts
// with it and a dash, as "kind name". A drill may start only when there are none: its cleanup deletes
// by that name.
func (h *Hetzner) DrillNameTaken(ctx context.Context, drill string) ([]string, error) {
	kinds := append(h.drillClusterKinds(), h.sshKeys())

	var taken []string
	for _, kind := range kinds {
		resources, err := kind.list(ctx, hcloud.ListOpts{})
		if err != nil {
			return nil, fmt.Errorf("listing %ss: %w", kind.name, err)
		}
		for _, resource := range resources {
			_, labelled := resource.labels[clusterLabelPrefix+drill]
			if labelled || carriesName(resource.name, drill) {
				taken = append(taken, resource.String())
			}
		}
	}

	volumes, err := h.volumes().list(ctx, hcloud.ListOpts{LabelSelector: DrillVolumeLabel + "==" + drill})
	if err != nil {
		return nil, fmt.Errorf("listing volumes: %w", err)
	}
	for _, volume := range volumes {
		taken = append(taken, volume.String())
	}
	return taken, nil
}

// DeleteDrillResources deletes the cloud resources of one drill, and returns what it deleted. Each is
// picked by a label holding the drill's exact name, and checked again before it's deleted. The k3d
// cluster that manages the drill must be gone first, or Cluster API creates them again. Running it
// again deletes what an earlier run left.
func (h *Hetzner) DeleteDrillResources(ctx context.Context, drill, live string) ([]string, error) {
	if drill == "" || live == "" || strings.EqualFold(drill, live) {
		return nil, fmt.Errorf("the drill's name %q isn't different from the live cluster's, %q", drill, live)
	}

	var deleted []string
	for _, kind := range h.drillClusterKinds() {
		names, err := deleteOwned(ctx, kind, clusterLabelPrefix+drill+"=="+clusterLabelOwned,
			func(resource hcloudResource) error { return checkOwnedByDrill(resource, drill) })
		deleted = append(deleted, names...)
		if err != nil {
			return deleted, err
		}
		if kind.name != serverKind {
			continue
		}

		if err := waitForDrillServersGone(ctx, kind, drill); err != nil {
			return deleted, err
		}
		names, err = deleteOwned(ctx, h.volumes(), DrillVolumeLabel+"=="+drill,
			func(volume hcloudResource) error { return checkDrillVolume(volume, drill) })
		deleted = append(deleted, names...)
		if err != nil {
			return deleted, err
		}
	}

	keys, err := h.sshKeys().list(ctx, hcloud.ListOpts{})
	if err != nil {
		return deleted, fmt.Errorf("listing SSH keys: %w", err)
	}
	for _, key := range keys {
		if key.name != drill {
			continue
		}
		if err := key.remove(ctx); err != nil {
			return deleted, fmt.Errorf("deleting %s: %w", key, err)
		}
		deleted = append(deleted, key.String())
	}
	return deleted, nil
}

func deleteOwned(
	ctx context.Context, kind resourceKind, labelSelector string, check func(hcloudResource) error,
) ([]string, error) {
	resources, err := kind.list(ctx, hcloud.ListOpts{LabelSelector: labelSelector})
	if err != nil {
		return nil, fmt.Errorf("listing %ss: %w", kind.name, err)
	}
	// All are checked before the first is deleted.
	for _, resource := range resources {
		if err := check(resource); err != nil {
			return nil, err
		}
	}

	var deleted []string
	for _, resource := range resources {
		if err := resource.remove(ctx); err != nil {
			return deleted, fmt.Errorf("deleting %s: %w", resource, err)
		}
		deleted = append(deleted, resource.String())
	}
	return deleted, nil
}

// checkOwnedByDrill refuses a resource that isn't the drill's alone, whatever the API's label
// selector returned.
func checkOwnedByDrill(resource hcloudResource, drill string) error {
	if resource.labels[clusterLabelPrefix+drill] != clusterLabelOwned || !carriesName(resource.name, drill) {
		return fmt.Errorf("%s isn't the drill %s's: nothing of this kind was deleted", resource, drill)
	}
	for label := range resource.labels {
		if strings.HasPrefix(label, clusterLabelPrefix) && label != clusterLabelPrefix+drill {
			return fmt.Errorf("%s also belongs to cluster %s: nothing of this kind was deleted",
				resource, strings.TrimPrefix(label, clusterLabelPrefix))
		}
	}
	return nil
}

func checkDrillVolume(volume hcloudResource, drill string) error {
	if volume.labels[DrillVolumeLabel] != drill || !strings.HasPrefix(volume.name, csiVolumeNamePrefix) {
		return fmt.Errorf("%s isn't the drill %s's: no volume was deleted", volume, drill)
	}
	return nil
}

// carriesName reports whether a resource's name is the cluster's, or starts with it and a dash.
func carriesName(name, cluster string) bool {
	return name == cluster || strings.HasPrefix(name, cluster+"-")
}

func waitForDrillServersGone(ctx context.Context, servers resourceKind, drill string) error {
	ctx, cancel := context.WithTimeout(ctx, drillServersGoneTimeout)
	defer cancel()
	for {
		left, err := servers.list(ctx, hcloud.ListOpts{LabelSelector: clusterLabelPrefix + drill})
		if err != nil {
			return fmt.Errorf("listing servers: %w", err)
		}
		if len(left) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%d of the drill's servers are still there: %w", len(left), ctx.Err())
		case <-time.After(drillPollInterval):
		}
	}
}

const serverKind = "server"

// drillClusterKinds are the kinds CAPH creates for a cluster, in the order they can be deleted.
func (h *Hetzner) drillClusterKinds() []resourceKind {
	client := h.hcloudClient
	return []resourceKind{
		{name: serverKind, list: func(ctx context.Context, opts hcloud.ListOpts) ([]hcloudResource, error) {
			servers, err := client.Server.AllWithOpts(ctx, hcloud.ServerListOpts{ListOpts: withPageSize(opts)})
			return toResources(servers, func(server *hcloud.Server) hcloudResource {
				return hcloudResource{kind: serverKind, name: server.Name, labels: server.Labels, remove: func(ctx context.Context) error {
					_, _, err := client.Server.DeleteWithResult(ctx, server)
					return ignoreNotFound(err)
				}}
			}), err
		}},
		{name: "load balancer", list: func(ctx context.Context, opts hcloud.ListOpts) ([]hcloudResource, error) {
			balancers, err := client.LoadBalancer.AllWithOpts(ctx, hcloud.LoadBalancerListOpts{ListOpts: withPageSize(opts)})
			return toResources(balancers, func(balancer *hcloud.LoadBalancer) hcloudResource {
				return hcloudResource{kind: "load balancer", name: balancer.Name, labels: balancer.Labels, remove: func(ctx context.Context) error {
					_, err := client.LoadBalancer.Delete(ctx, balancer)
					return ignoreNotFound(err)
				}}
			}), err
		}},
		{name: "placement group", list: func(ctx context.Context, opts hcloud.ListOpts) ([]hcloudResource, error) {
			groups, err := client.PlacementGroup.AllWithOpts(ctx, hcloud.PlacementGroupListOpts{ListOpts: withPageSize(opts)})
			return toResources(groups, func(group *hcloud.PlacementGroup) hcloudResource {
				return hcloudResource{kind: "placement group", name: group.Name, labels: group.Labels, remove: func(ctx context.Context) error {
					_, err := client.PlacementGroup.Delete(ctx, group)
					return ignoreNotFound(err)
				}}
			}), err
		}},
		{name: "network", list: func(ctx context.Context, opts hcloud.ListOpts) ([]hcloudResource, error) {
			networks, err := client.Network.AllWithOpts(ctx, hcloud.NetworkListOpts{ListOpts: withPageSize(opts)})
			return toResources(networks, func(network *hcloud.Network) hcloudResource {
				return hcloudResource{kind: "network", name: network.Name, labels: network.Labels, remove: func(ctx context.Context) error {
					_, err := client.Network.Delete(ctx, network)
					return ignoreNotFound(err)
				}}
			}), err
		}},
	}
}

func (h *Hetzner) volumes() resourceKind {
	client := h.hcloudClient
	return resourceKind{name: "volume", list: func(ctx context.Context, opts hcloud.ListOpts) ([]hcloudResource, error) {
		volumes, err := client.Volume.AllWithOpts(ctx, hcloud.VolumeListOpts{ListOpts: withPageSize(opts)})
		return toResources(volumes, func(volume *hcloud.Volume) hcloudResource {
			return hcloudResource{kind: "volume", name: volume.Name, labels: volume.Labels, remove: func(ctx context.Context) error {
				_, err := client.Volume.Delete(ctx, volume)
				return ignoreNotFound(err)
			}}
		}), err
	}}
}

func (h *Hetzner) sshKeys() resourceKind {
	client := h.hcloudClient
	return resourceKind{name: "SSH key", list: func(ctx context.Context, opts hcloud.ListOpts) ([]hcloudResource, error) {
		keys, err := client.SSHKey.AllWithOpts(ctx, hcloud.SSHKeyListOpts{ListOpts: withPageSize(opts)})
		return toResources(keys, func(key *hcloud.SSHKey) hcloudResource {
			return hcloudResource{kind: "SSH key", name: key.Name, labels: key.Labels, remove: func(ctx context.Context) error {
				_, err := client.SSHKey.Delete(ctx, key)
				return ignoreNotFound(err)
			}}
		}), err
	}}
}

func toResources[T any](items []T, convert func(T) hcloudResource) []hcloudResource {
	resources := make([]hcloudResource, 0, len(items))
	for _, item := range items {
		resources = append(resources, convert(item))
	}
	return resources
}

func withPageSize(opts hcloud.ListOpts) hcloud.ListOpts {
	opts.PerPage = 50
	return opts
}

func ignoreNotFound(err error) error {
	var apiError hcloud.Error
	if errors.As(err, &apiError) && apiError.Code == hcloud.ErrorCodeNotFound {
		return nil
	}
	return err
}
