// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import "github.com/Obmondo/clusteraid/pkg/constants"

// prometheusScrapeNamespaces lists the namespaces Prometheus must read for the CNPG databases
// on this cluster. KubeAid's Prometheus drops PodMonitors and PrometheusRules outside its
// namespace list without a word, so the database metrics and backup alerts depend on these.
//
// Only VPN clusters run CloudNativePG: its operator, which holds the backup alerts, and
// NetBird's database, plus Keycloak's when Keycloak is managed here.
func prometheusScrapeNamespaces(vpnCluster, managedKeycloak bool) []string {
	if !vpnCluster {
		return nil
	}

	namespaces := []string{constants.NamespaceCloudNativePG, constants.NamespaceNetBird}
	if managedKeycloak {
		namespaces = append(namespaces, constants.NamespaceKeycloak)
	}
	return namespaces
}
