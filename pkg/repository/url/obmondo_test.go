// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package url

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsObmondoKubeAid(t *testing.T) {
	for _, u := range []string{
		"", "https://github.com/Obmondo/KubeAid", "https://github.com/Obmondo/KubeAid.git",
		"git@github.com:Obmondo/KubeAid.git", "ssh://git@github.com/obmondo/kubeaid.git",
	} {
		assert.True(t, IsObmondoKubeAid(u), u)
	}
	for _, u := range []string{
		"https://github.com/acme/KubeAid.git", "https://gitea.example.com/Obmondo/KubeAid.git",
		"git@gitlab.com:Obmondo/KubeAid.git", "not a url",
	} {
		assert.False(t, IsObmondoKubeAid(u), u)
	}
}
