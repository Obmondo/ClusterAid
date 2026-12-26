// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package prompt

import "github.com/charmbracelet/huh/spinner"

// withSpinner runs action under a spinner titled title, so a slow lookup doesn't sit with
// nothing on screen. action runs even when the spinner can't start.
func withSpinner(title string, action func()) {
	ran := false
	_ = spinner.New().
		Title("  " + title + " ...").
		Action(func() {
			ran = true
			action()
		}).
		Run()
	if !ran {
		action()
	}
}
