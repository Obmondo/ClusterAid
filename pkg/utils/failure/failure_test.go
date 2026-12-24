// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package failure

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// Mutates package state — sequential only.
func TestExit_RunsBeforeExitOnceLastFirst(t *testing.T) {
	origExit := exitFn
	t.Cleanup(func() { exitFn, beforeExit = origExit, nil })

	codes := []int{}
	exitFn = func(code int) { codes = append(codes, code) }

	order := []string{}
	BeforeExit(func() { order = append(order, "first") })
	BeforeExit(func() {
		order = append(order, "second")
		// A cleanup that fails exits again; the hooks mustn't run a second time.
		Exit()
	})

	Exit()

	assert.Equal(t, []string{"second", "first"}, order)
	assert.Equal(t, []int{1, 1}, codes)
}
