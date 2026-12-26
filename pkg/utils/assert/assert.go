// Copyright 2025 Obmondo
// SPDX-License-Identifier: Apache-2.0

package assert

import (
	"context"
	"errors"
	"log/slog"
	"reflect"

	"github.com/charmbracelet/huh"

	"github.com/Obmondo/clusteraid/pkg/utils/failure"
	"github.com/Obmondo/clusteraid/pkg/utils/logger"
)

// AssertErrNil ends the run when err isn't nil. That's a failure, except for Ctrl+C at a question,
// which ends it with 130 and without a failure report.
func AssertErrNil(ctx context.Context, err error, customErrorMessage string, attributes ...any) {
	if err == nil {
		return
	}
	if errors.Is(err, huh.ErrUserAborted) {
		failure.ExitWith(err)
		return
	}

	attributes = append(attributes, logger.Error(err))
	slog.ErrorContext(ctx, customErrorMessage, attributes...)
	failure.Exit()
}

// AssertConfigErrNil is AssertErrNil for a mistake in the user's config files, like a YAML
// syntax error or a value that fails validation. The failure report is saved but not offered for
// sending: the error already says what to fix.
func AssertConfigErrNil(ctx context.Context, err error, customErrorMessage string, attributes ...any) {
	if err == nil {
		return
	}
	failure.MarkConfigMistake()
	AssertErrNil(ctx, err, customErrorMessage, attributes...)
}

// AssertConfig is Assert for a mistake in the user's config files. See AssertConfigErrNil.
func AssertConfig(ctx context.Context, value bool, errorMessage string, attributes ...any) {
	if value {
		return
	}
	failure.MarkConfigMistake()
	Assert(ctx, value, errorMessage, attributes...)
}

// AssertConsent is Assert for the user's answer to a question. No ends the run, but it isn't a
// failure, so there's no failure report.
func AssertConsent(ctx context.Context, value bool, errorMessage string, attributes ...any) {
	if value {
		return
	}
	failure.MarkNotAFailure()
	Assert(ctx, value, errorMessage, attributes...)
}

// AssertAsked is AssertErrNil for the error from asking the user a question. One that couldn't be
// asked, like without a terminal, isn't a failure either, so there's no failure report.
func AssertAsked(ctx context.Context, err error, customErrorMessage string, attributes ...any) {
	if err == nil {
		return
	}
	failure.MarkNotAFailure()
	AssertErrNil(ctx, err, customErrorMessage, attributes...)
}

// Panics if the given value isn't nil.
func AssertNil(ctx context.Context, value any, errorMessage string, attributes ...any) {
	if value == nil {
		return
	}

	slog.ErrorContext(ctx, errorMessage, attributes...)
	failure.Exit()
}

// Panics if the given value is nil.
func AssertNotNil(ctx context.Context, value any, errorMessage string, attributes ...any) {
	if (value != nil) && !reflect.ValueOf(value).IsNil() {
		return
	}

	slog.ErrorContext(ctx, errorMessage, attributes...)
	failure.Exit()
}

// Panics if the given value is false.
func Assert(ctx context.Context, value bool, errorMessage string, attributes ...any) {
	if value {
		return
	}

	slog.ErrorContext(ctx, errorMessage, attributes...)
	failure.Exit()
}
