// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
)

// drillNodeGroup is the name of the copy's one node group.
const drillNodeGroup = "drill"

// drillConfig is the config of the copy: a plain workload cluster on servers like the live ones, with
// nothing that has a hostname, a backup, an alert or a login. The live config isn't changed: whatever
// differs is a new value.
func drillConfig(live *config.GeneralConfig, plan drillPlan) *config.GeneralConfig {
	liveHetzner := live.Cloud.Hetzner

	keyPair := liveHetzner.SSHKeyPair
	keyPair.Name = plan.Name

	forks := live.Forks
	forks.KubeaidConfigFork.Directory = plan.Name

	return &config.GeneralConfig{
		Git:   live.Git,
		Forks: forks,
		Cluster: config.ClusterConfig{
			Type:       constants.ClusterTypeWorkload,
			Name:       plan.Name,
			K8sVersion: live.Cluster.K8sVersion,
			ArgoCD:     live.Cluster.ArgoCD,
			APIServer: config.APIServerConfig{
				ExtraArgs:    map[string]string{},
				ExtraVolumes: []config.HostPathMountConfig{},
				Files:        []config.FileConfig{},
			},
		},
		Cloud: config.CloudConfig{Hetzner: &config.HetznerConfig{
			Mode:       constants.HetznerModeHCloud,
			SSHKeyPair: keyPair,
			HCloud:     liveHetzner.HCloud,
			ControlPlane: config.HetznerControlPlane{
				Regions: liveHetzner.ControlPlane.Regions,
				HCloud: &config.HCloudControlPlane{
					MachineType: liveHetzner.ControlPlane.HCloud.MachineType,
					Replicas:    1,
					// Cluster API creates this load balancer, and names it after the drill.
					LoadBalancer: config.HCloudControlPlaneLoadBalancer{
						Enabled: true,
						Region:  liveHetzner.ControlPlane.HCloud.LoadBalancer.Region,
					},
				},
			},
			NodeGroups: config.HetznerNodeGroups{HCloud: []config.HCloudAutoScalableNodeGroup{plan.worker}},
		}},
	}
}

// drillWorker is one server like the live cluster's first cloud worker, or like its control plane
// when it has none.
func drillWorker(ctx context.Context, provider drillCloud, live *config.HetznerConfig) (config.HCloudAutoScalableNodeGroup, error) {
	worker := config.HCloudAutoScalableNodeGroup{
		AutoScalableNodeGroup: config.AutoScalableNodeGroup{
			NodeGroup: config.NodeGroup{Name: drillNodeGroup, Labels: map[string]string{}, Taints: []*config.Taint{}},
			MinSize:   1,
			Maxsize:   1,
		},
		MachineType: live.ControlPlane.HCloud.MachineType,
	}
	if len(live.NodeGroups.HCloud) > 0 {
		like := live.NodeGroups.HCloud[0]
		worker.MachineType, worker.CPU, worker.Memory, worker.RootVolumeSize = like.MachineType, like.CPU, like.Memory, like.RootVolumeSize
		return worker, nil
	}

	specs, err := provider.GetVMSpecs(ctx, worker.MachineType)
	if err != nil {
		return worker, err
	}
	if specs.RootVolumeSize == nil {
		return worker, fmt.Errorf("no disk size known for Hetzner's %s", worker.MachineType)
	}
	worker.CPU, worker.Memory, worker.RootVolumeSize = specs.CPU, specs.Memory, *specs.RootVolumeSize
	return worker, nil
}

const (
	drillsFolder    = "drills"
	drillRecordFile = "drill.yaml"
)

// drillRecord says what a drill may have created, so a later run can delete it.
type drillRecord struct {
	Name    string    `json:"name"`
	Live    string    `json:"live"`
	Created time.Time `json:"created"`
	// Branch is set just before the drill's branch is pushed, once it's known that no one else has it.
	Branch string `json:"branch,omitempty"`
}

// drillHome is the drill's own folder on this machine: its record, kubeconfigs and clones.
type drillHome struct {
	dir    string
	record drillRecord
}

func (h drillHome) workspace() string { return filepath.Join(h.dir, "workspace") }

func (h drillHome) save() error {
	content, err := yaml.Marshal(h.record)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(h.dir, drillRecordFile), content, 0o600)
}

// createDrillHome writes the record before anything else exists.
func createDrillHome(liveHome string, plan drillPlan) (drillHome, error) {
	home := drillHome{
		dir:    filepath.Join(liveHome, drillsFolder, plan.Name),
		record: drillRecord{Name: plan.Name, Live: plan.Live, Created: plan.Created},
	}
	if err := os.MkdirAll(home.dir, 0o700); err != nil {
		return drillHome{}, err
	}
	return home, home.save()
}

// findDrillHomes returns the drills an earlier run left. A folder whose record doesn't fit its name is
// an error: the cleanup deletes by that record.
func findDrillHomes(liveHome string) ([]drillHome, error) {
	records, err := filepath.Glob(filepath.Join(liveHome, drillsFolder, "*", drillRecordFile))
	if err != nil {
		return nil, err
	}
	var homes []drillHome
	for _, file := range records {
		home, err := readDrillHome(filepath.Dir(file))
		if err != nil {
			return nil, err
		}
		homes = append(homes, home)
	}
	return homes, nil
}

func readDrillHome(dir string) (drillHome, error) {
	file := filepath.Join(dir, drillRecordFile)
	content, err := os.ReadFile(file)
	if err != nil {
		return drillHome{}, err
	}
	home := drillHome{dir: dir}
	if err := yaml.UnmarshalStrict(content, &home.record); err != nil {
		return drillHome{}, fmt.Errorf("reading %s: %w", file, err)
	}
	if err := home.check(); err != nil {
		return drillHome{}, fmt.Errorf("%s: %w", file, err)
	}
	return home, nil
}

func (h drillHome) check() error {
	if filepath.Base(h.dir) != h.record.Name || filepath.Base(filepath.Dir(h.dir)) != drillsFolder {
		return fmt.Errorf("it names the drill %q, not its own folder", h.record.Name)
	}
	if strings.TrimSpace(h.record.Live) == "" {
		return errors.New("it doesn't say which cluster is the live one")
	}
	return checkDrillName(h.record.Name, h.record.Live)
}
