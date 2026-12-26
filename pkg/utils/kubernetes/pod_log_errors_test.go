// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLastErrorLine(t *testing.T) {
	logs := `not JSON
{"level":"error","ts":"2026-12-26T10:00:00Z","msg":"older"}
{"level":"error","ts":"2026-12-26T10:05:00Z","msg":"Error while restoring a backup","error":"403 Forbidden"}
{"level":"info","ts":"2026-12-26T10:06:00Z","msg":"Shutting down"}
`
	assert.Equal(t, loggedError{"2026-12-26T10:05:00Z", "Error while restoring a backup: 403 Forbidden"}, lastErrorLine([]byte(logs)))
	assert.Empty(t, lastErrorLine([]byte(`{"level":"info","msg":"fine"}`)))

	long := lastErrorLine([]byte(`{"level":"error","ts":"1","msg":"` + strings.Repeat("é", 2*maxLoggedError) + `"}`))
	assert.Len(t, []rune(long.text), maxLoggedError+1)
}
