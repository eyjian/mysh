package tui

import (
	"strings"

	"github.com/mattn/go-runewidth"
)

// wrapDisplayText hard-wraps a string (which may contain ANSI escape
// sequences) to the given display width. Escape sequences are preserved
// verbatim and do not count toward the width. Continuation lines are
// prefixed with indent.
//
// bubbletea's standard renderer only erases leftover content (EraseLineRight)
// on printed lines whose width is strictly less than the terminal width
// (see standard_renderer.go). Lines that reach or exceed the terminal width
// wrap in the terminal itself and leave stale characters from the previous
// frame (e.g. "imit 10;" trailing an echoed SQL line). Callers should
// therefore wrap at terminalWidth-1 so every printed line gets erased.
func wrapDisplayText(s string, width int, indent string) string {
	if width < 1 || s == "" {
		return s
	}
	indentW := runewidth.StringWidth(indent)
	if indentW >= width {
		indent = ""
		indentW = 0
	}

	var sb strings.Builder
	col := 0 // display column of the current output line
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]

		// Pass ANSI escape sequences through without counting width.
		if r == '\x1b' {
			sb.WriteRune(r)
			i++
			if i < len(runes) && runes[i] == '[' {
				// CSI sequence: ESC [ params... final-byte(0x40-0x7E)
				sb.WriteRune('[')
				for i+1 < len(runes) {
					i++
					sb.WriteRune(runes[i])
					if runes[i] >= 0x40 && runes[i] <= 0x7e {
						break
					}
				}
			} else if i < len(runes) {
				// Non-CSI escape: ESC + single character
				sb.WriteRune(runes[i])
			}
			continue
		}

		w := runewidth.RuneWidth(r)
		if w < 0 {
			w = 0
		}
		// Wrap before exceeding the width, but never on an empty
		// (indent-only) line to guarantee forward progress.
		if col > indentW && col+w > width {
			sb.WriteString("\n")
			sb.WriteString(indent)
			col = indentW
		}
		sb.WriteRune(r)
		col += w
	}
	return sb.String()
}
