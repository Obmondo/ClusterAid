// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package hetzner

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hetznercloud/hcloud-go/hcloud"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunningClusterServers(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "caph-cluster-demo", r.URL.Query().Get("label_selector"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"servers":[
			{"id":1,"name":"demo-cp-1","status":"running"},
			{"id":2,"name":"demo-cp-2","status":"off"},
			{"id":3,"name":"demo-cp-3","status":"starting"},
			{"id":4,"name":"demo-nat-gateway","status":"running"}]}`)
	}))
	t.Cleanup(server.Close)
	provider := &Hetzner{hcloudClient: hcloud.NewClient(hcloud.WithEndpoint(server.URL), hcloud.WithToken("test"))}

	running, err := provider.RunningClusterServers(context.Background(), "demo")
	require.NoError(t, err)
	assert.Equal(t, []string{"demo-cp-1", "demo-cp-3"}, running)
}
