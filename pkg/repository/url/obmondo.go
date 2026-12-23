// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package url

import "strings"

// IsObmondoKubeAid reports whether unparsed is Obmondo's KubeAid repository on GitHub, over any
// transport, with or without .git. Empty is too : it's the default. A fork has its own tags and
// branches, so clusteraid doesn't compare its versions with KubeAid's releases.
func IsObmondoKubeAid(unparsed string) bool {
	if strings.TrimSpace(unparsed) == "" {
		return true
	}
	parsed, err := Parse(unparsed)
	if err != nil || parsed == nil {
		return false
	}
	return strings.EqualFold(strings.TrimPrefix(parsed.Host, "www."), "github.com") &&
		strings.EqualFold(parsed.Owner, "Obmondo") && strings.EqualFold(parsed.Repository, "KubeAid")
}
