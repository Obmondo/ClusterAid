// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	coreV1 "k8s.io/api/core/v1"
)

func TestLastErrorLine(t *testing.T) {
	logs := `not JSON
{"level":"error","ts":"2026-12-26T10:00:00Z","msg":"older"}
{"level":"error","ts":"2026-12-26T10:05:00Z","msg":"Error while restoring a backup","error":"403 Forbidden"}
{"level":"info","ts":"2026-12-26T10:06:00Z","msg":"Shutting down"}
`
	assert.Equal(t, loggedError{at: "2026-12-26T10:05:00Z", text: "Error while restoring a backup: 403 Forbidden"}, lastErrorLine([]byte(logs)))
	assert.Empty(t, lastErrorLine([]byte(`{"level":"info","msg":"fine"}`)))

	long := lastErrorLine([]byte(`{"level":"error","ts":"1","msg":"` + strings.Repeat("é", 2*maxLoggedError) + `"}`))
	assert.Len(t, []rune(long.text), maxLoggedError+1)
}

// Postgres says why a restore stopped. The errors CNPG logs after that only say it can't connect.
func TestLastErrorLinePrefersPostgresFatal(t *testing.T) {
	logs := `{"level":"info","ts":"2026-12-29T09:51:42.17Z","logger":"postgres","msg":"record","record":{"error_severity":"LOG","message":"redo done at 0/0405AB58"}}
{"level":"info","ts":"2026-12-29T09:51:42.18Z","logger":"postgres","msg":"record","record":{"error_severity":"FATAL","message":"recovery ended before configured recovery target was reached"}}
{"level":"error","ts":"2026-12-29T09:51:45.44Z","msg":"Error while restoring a backup","error":"while waiting for PostgreSQL to stop recovery mode: dial unix /controller/run/.s.PGSQL.5432: connect: no such file or directory"}
`
	got := lastErrorLine([]byte(logs))
	assert.Equal(t, "Postgres: recovery ended before configured recovery target was reached", got.text)
	assert.True(t, got.fatal)
	assert.True(t, got.after(loggedError{at: "2026-12-29T10:00:00Z", text: "a newer error from another container"}))
}

// A failed restore is often started again before recover reads its logs, so the run before is
// read too: the new one hasn't logged why yet.
func TestContainerLogOptionsReadTheRunBefore(t *testing.T) {
	fresh := containerLogOptions(coreV1.ContainerStatus{Name: "bootstrap-instance"})
	assert.Len(t, fresh, 1)
	assert.False(t, fresh[0].Previous)

	restarted := containerLogOptions(coreV1.ContainerStatus{Name: "bootstrap-instance", RestartCount: 1})
	assert.Len(t, restarted, 2)
	assert.True(t, restarted[1].Previous)
	assert.Equal(t, "bootstrap-instance", restarted[1].Container)

	ended := containerLogOptions(coreV1.ContainerStatus{
		Name:                 "postgres",
		LastTerminationState: coreV1.ContainerState{Terminated: &coreV1.ContainerStateTerminated{ExitCode: 1}},
	})
	assert.Len(t, ended, 2)
}
