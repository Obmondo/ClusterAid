// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package failure

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSendQuestionShowsEveryOption(t *testing.T) {
	for _, shown := range []bool{false, true} {
		answer := dontSend
		question := sendQuestion(shown, &answer)
		question.Focus()
		view := question.View()

		assert.Contains(t, view, "Send it")
		assert.Contains(t, view, "> Don't send", "the safe answer is the default")
		if shown {
			assert.NotContains(t, view, "Show me the full report first")
		} else {
			assert.Contains(t, view, "Show me the full report first")
		}
	}
}
