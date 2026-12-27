package tui

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/eyjian/mysh/output"

	tea "github.com/charmbracelet/bubbletea"
)

// maxLoopIterations caps the size of a \for range, so that a mistyped range
// cannot freeze the TUI while the loop is being expanded.
const maxLoopIterations = 10000

// loopSpec is the parsed header of a \for loop.
type loopSpec struct {
	varName string
	start   int // first value (inclusive)
	end     int // last value (inclusive)
}

// isLoopEnd reports whether line closes a \for block. The closing "done" is
// accepted case-insensitively and with a trailing semicolon ("done;"), which
// is easy to type out of habit after SQL statements.
func isLoopEnd(line string) bool {
	line = strings.TrimSpace(line)
	line = strings.TrimSpace(strings.TrimSuffix(line, ";"))
	return strings.EqualFold(line, "done")
}

// loopArgs returns the text of a "\for" command after the keyword.
func loopArgs(cmd string) string {
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(cmd), "\\for"))
}

// isLoopHeader reports whether line starts a \for loop ("\for" followed by
// whitespace). It must not match other commands such as \format.
func isLoopHeader(line string) bool {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "\\for") {
		return false
	}
	return len(line) == len("\\for") || isSpace(line[len("\\for")])
}

// parseLoopHeader parses "\for <var> in <start>..<end>" plus an optional
// inline body. body is the text following the range, or "" when the command
// carries only the header. A body whose last line is "done" has that line
// removed, so a whole block recalled from history parses as well.
func parseLoopHeader(cmd string) (spec loopSpec, body string, err error) {
	args := loopArgs(cmd)
	fields := strings.Fields(args)
	if len(fields) < 3 || !strings.EqualFold(fields[1], "in") {
		return spec, "", fmt.Errorf("usage: \\for <var> in <start>..<end> [SQL]")
	}

	// The variable may be written with its reference prefix ("\for :i in 0..9"),
	// matching the :i used in the body.
	name := strings.TrimPrefix(fields[0], ":")
	if !isLoopVarName(name) {
		return spec, "", fmt.Errorf("invalid loop variable %q: use letters, digits and underscores", name)
	}

	bounds := strings.SplitN(fields[2], "..", 2)
	if len(bounds) != 2 {
		return spec, "", fmt.Errorf("range must be written as <start>..<end>, e.g. 0..9")
	}
	start, errStart := strconv.Atoi(bounds[0])
	end, errEnd := strconv.Atoi(bounds[1])
	if errStart != nil || errEnd != nil {
		return spec, "", fmt.Errorf("range bounds must be integers: %s", fields[2])
	}
	if start > end {
		return spec, "", fmt.Errorf("range start %d is greater than end %d", start, end)
	}
	if end-start+1 > maxLoopIterations {
		return spec, "", fmt.Errorf("range is too large: at most %d iterations are allowed", maxLoopIterations)
	}

	body = strings.TrimSpace(skipFields(args, 3))
	if lines := strings.Split(body, "\n"); len(lines) > 1 && isLoopEnd(lines[len(lines)-1]) {
		body = strings.TrimRight(strings.Join(lines[:len(lines)-1], "\n"), " \t\n")
	}

	return loopSpec{varName: name, start: start, end: end}, body, nil
}

// inLoopBlock reports whether a \for header is waiting for its body, i.e. the
// first buffered multi-line input is a \for header without inline SQL.
func (m Model) inLoopBlock() bool {
	return len(m.multilineParts) > 0 && isLoopHeader(m.multilineParts[0])
}

// handleForCommand processes a "\for <var> in <start>..<end>" command. With
// inline SQL the loop runs at once; without it the following input lines are
// collected as the body until "done". "\for" alone cancels a block being
// entered. The command line has already been echoed by the caller.
func (m Model) handleForCommand(cmd string) (tea.Model, tea.Cmd) {
	if loopArgs(cmd) == "" {
		if m.inLoopBlock() {
			m.multilineParts = nil
			m.addOutput("Loop cancelled.")
			return m, nil
		}
		m.addOutput("Usage: \\for <var> in <start>..<end> [SQL]")
		m.addOutput("  Runs SQL once per value, replacing :var with the value.")
		m.addOutput("  The variable may be written with its prefix: \\for :i in 0..9")
		m.addOutput(`  Example: \for i in 0..9 SELECT COUNT(*) FROM orders_:i;`)
		m.addOutput("  Without SQL, enter the body on the following lines and finish with \"done\".")
		return m, nil
	}

	_, body, err := parseLoopHeader(cmd)
	if m.inLoopBlock() {
		// The caller leaves block mode; stay in it so nothing is lost.
		m.multiline = true
		if err == nil {
			err = fmt.Errorf("nested \\for is not supported; finish the current loop with \"done\" first")
		}
	}
	if err != nil {
		m.addOutput(fmt.Sprintf("ERROR: %s", err))
		return m, nil
	}

	if body == "" {
		m.multilineParts = []string{cmd}
		m.multiline = true
		return m, nil
	}
	return m.runLoop(cmd, body, cmd)
}

// handleLoopLine buffers one body line of the \for block being entered.
// The line has not been echoed yet.
func (m Model) handleLoopLine(input string) (tea.Model, tea.Cmd) {
	if isLoopEnd(input) {
		return m.finishLoop()
	}
	m.echoCommand(m.highlightDisplayEntry(input))
	m.multilineParts = append(m.multilineParts, input)
	m.ed.Clear()
	m.showComp = false
	return m, nil
}

// finishLoop echoes the closing "done" line and runs the \for block collected
// in multilineParts, whose first line is the header.
func (m Model) finishLoop() (tea.Model, tea.Cmd) {
	m.echoCommand("done")
	header := strings.TrimSpace(m.multilineParts[0])
	body := strings.Join(m.multilineParts[1:], "\n")
	m.multilineParts = nil
	m.multiline = false
	m.showComp = false
	m.ed.Clear()
	return m.runLoop(header, body, header+"\n"+body+"\n"+"done")
}

// runLoop expands a \for loop and executes the resulting statements one by
// one, each with its own result. original is the loop as typed, kept for
// command history so it can be recalled and re-run.
func (m Model) runLoop(header, body, original string) (tea.Model, tea.Cmd) {
	spec, _, err := parseLoopHeader(header)
	if err != nil {
		m.addOutput(fmt.Sprintf("ERROR: %s", err))
		return m, nil
	}

	// Bind the loop variable through the session variable map, so the body
	// gets the usual :var, :'var' and :"var" substitution.
	if m.sessionVars == nil {
		m.sessionVars = make(map[string]string)
	}
	saved, had := m.sessionVars[spec.varName]
	expanded := expandLoop(spec, body, func(value int) string {
		m.sessionVars[spec.varName] = strconv.Itoa(value)
		return m.substituteVars(body)
	})
	if had {
		m.sessionVars[spec.varName] = saved
	} else {
		delete(m.sessionVars, spec.varName)
	}

	// The loop is kept in history only if it runs without error.
	if (m.echoMode == echoQueries || m.echoMode == echoAll) && expanded != body {
		m.addOutput(fmt.Sprintf("  Substituted: %s", expanded))
	}

	return m.runSQL(m.normalizeTableNames(expanded+";"), expanded, output.FormatTable, true, []string{strings.TrimSpace(original)})
}

// echoStatement prints a statement above its result, in the same form as a
// statement typed in by hand.
func (m *Model) echoStatement(stmt string, formatOverride output.Format) {
	stmt = strings.TrimSpace(stmt)
	if stmt == "" {
		return
	}
	terminator := ";"
	if formatOverride != output.FormatTable {
		terminator = formatSuffixString(formatOverride)
	}
	m.echoCommand(m.highlightDisplayEntry(stmt + terminator))
}

// expandLoop renders body once per value of the loop variable and joins the
// results into a single multi-statement SQL text.
func expandLoop(spec loopSpec, body string, render func(value int) string) string {
	var b strings.Builder
	for v := spec.start; v <= spec.end; v++ {
		if b.Len() > 0 {
			b.WriteString(";\n")
		}
		// Body lines are usually typed with a trailing ';'; drop it, since
		// the statements are joined with their own separators.
		b.WriteString(strings.TrimRight(strings.TrimSpace(render(v)), ";"))
	}
	return b.String()
}

// isLoopVarName reports whether name is a usable loop variable name.
func isLoopVarName(name string) bool {
	if name == "" || isDigit(name[0]) {
		return false
	}
	for i := 0; i < len(name); i++ {
		if !isIdentChar(rune(name[i])) {
			return false
		}
	}
	return true
}

// isDigit reports whether b is an ASCII digit.
func isDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

// isSpace reports whether b is an ASCII whitespace character.
func isSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

// skipFields returns s with its first n whitespace-separated fields removed,
// using the same separators as strings.Fields (spaces, tabs and newlines).
func skipFields(s string, n int) string {
	inField := false
	for i, r := range s {
		if unicode.IsSpace(r) {
			inField = false
			continue
		}
		if !inField {
			if n == 0 {
				return s[i:]
			}
			n--
			inField = true
		}
	}
	return ""
}
