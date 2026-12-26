// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package prompt

import "github.com/charmbracelet/huh"

// listingChoice is what to do when a managed provider's versions can't be listed. It starts at 1:
// huh scrolls a list down to the option that is its type's zero value, which hides the ones above.
type listingChoice int

const (
	listingRetry listingChoice = iota + 1
	listingContinue
)

func listingFailureQuestion(title string, err error, choice *listingChoice) *huh.Select[listingChoice] {
	return huh.NewSelect[listingChoice]().
		Title(title).
		Description(shortError(err)).
		Options(
			huh.NewOption("Re-enter the credentials and region", listingRetry),
			huh.NewOption("Continue with upstream's versions (bootstrap checks the one picked)", listingContinue),
		).
		Value(choice)
}
