// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package progress

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

const (
	clearRow = "\033[2K\r"
	rowUp    = "\033[F"
)

// The line that says what a run without a bar is doing, and the note under it.
var waiting struct {
	sync.Mutex
	w     io.Writer
	noted bool
}

// While says what work is doing, and erases that once it's done.
func While(w io.Writer, text string, work func()) {
	waiting.Lock()
	waiting.w, waiting.noted = w, false
	_, _ = fmt.Fprint(w, inProgressGlyph+text)
	waiting.Unlock()

	defer func() {
		waiting.Lock()
		defer waiting.Unlock()
		if waiting.noted {
			_, _ = fmt.Fprint(w, clearRow+rowUp)
		}
		_, _ = fmt.Fprint(w, clearRow)
		waiting.w = nil
	}()
	work()
}

// Note says why the work under way takes longer: on the bar's spinner, under While's line, or on a
// line of its own. Each note replaces the one before it. Clear the last with done.
func Note(ctx context.Context, text string) (done func()) {
	if bar := FromCtx(ctx); bar != nil && bar.bar != nil {
		bar.Caption(text)
		return func() { bar.Caption("") }
	}

	waiting.Lock()
	defer waiting.Unlock()
	if waiting.w == nil {
		_, _ = fmt.Fprintln(os.Stderr, substepIndent+text)
		return func() {}
	}
	start := "\n"
	if waiting.noted {
		start = clearRow
	}
	// Erasing it takes one row, so it can't wrap.
	_, _ = fmt.Fprint(waiting.w, start+substepIndent+fitCaption(text, ui.TerminalWidth()))
	waiting.noted = true
	return func() {}
}
