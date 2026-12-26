// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package prompt

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestListingFailureQuestionShowsBothOptions(t *testing.T) {
	choice := listingRetry
	question := listingFailureQuestion("Couldn't list EKS's versions in eu-west-1:", errors.New("access denied"), &choice)
	question.Focus()
	view := question.View()

	assert.Contains(t, view, "> Re-enter the credentials and region")
	assert.Contains(t, view, "Continue with upstream's versions")
}
