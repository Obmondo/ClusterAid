// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package logger

import (
	"io"
	"os"

	"golang.org/x/term"
)

// clearRow erases the terminal row the cursor is on, and moves the cursor to its start.
const clearRow = "\033[2K\r"

// rowClearingWriter clears the terminal's current row before each write. The progress spinner
// leaves the cursor at the end of its row, so a log line would otherwise be glued to it. It's one
// write to the terminal, so a spinner render can't land in between.
type rowClearingWriter struct {
	terminal io.Writer
}

func (w *rowClearingWriter) Write(p []byte) (int, error) {
	if _, err := w.terminal.Write(append([]byte(clearRow), p...)); err != nil {
		return 0, err
	}
	return len(p), nil
}

// clearingRowOnTerminal wraps writer when it's a terminal. Files and pipes come back as they are,
// so the escape codes never end up in them.
func clearingRowOnTerminal(writer io.Writer) io.Writer {
	file, ok := writer.(*os.File)
	if !ok || !term.IsTerminal(int(file.Fd())) { //nolint:gosec // fd fits an int
		return writer
	}
	return &rowClearingWriter{terminal: file}
}
