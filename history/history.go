package history

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
)

// History manages command history with file persistence.
type History struct {
	mu      sync.RWMutex
	entries []string
	file    string
	max     int
	pos     int // current position for navigation (0 = most recent)
}

// New creates a new History instance.
// file is the path for persistence; max is the maximum number of entries.
func New(file string, max int) *History {
	return &History{
		entries: make([]string, 0),
		file:    file,
		max:     max,
		pos:     -1,
	}
}

// Load reads history entries from the persisted file.
func (h *History) Load() error {
	h.mu.Lock()
	defer h.mu.Unlock()

	f, err := os.Open(h.file)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // no history file is fine
		}
		return fmt.Errorf("open history file: %w", err)
	}
	defer f.Close()

	// Lines are read with a Reader rather than a Scanner so that an entry
	// longer than the Scanner's 64 KB limit (a large pasted statement) does
	// not fail the whole load.
	r := bufio.NewReader(f)
	var lines []string
	var readErr error
	for {
		line, err := r.ReadString('\n')
		line = strings.TrimSuffix(line, "\n")
		line = strings.TrimSuffix(line, "\r")
		if line != "" || err == nil {
			lines = append(lines, line)
		}
		if err != nil {
			if err != io.EOF {
				readErr = fmt.Errorf("read history file: %w", err)
			}
			break
		}
	}

	var entries []string
	if hasMultiLineMarker(lines) {
		entries = parseMarkedLines(lines)
	} else {
		entries = mergeLegacyLines(lines)
	}

	// Trim to max entries if needed
	if len(entries) > h.max {
		entries = entries[len(entries)-h.max:]
	}

	h.entries = entries
	h.pos = -1
	return readErr
}

// multiLinePrefix starts the marker line that precedes a multi-line entry in
// the history file. It is followed by the number of lines of the entry, e.g.
//
//	:multi:2
//	SELECT *
//	FROM t;
//
// Without the marker a multi-line entry would be stored as several lines and
// read back as several entries, one per line.
const multiLinePrefix = ":multi:"

// parseMultiLineMarker reports whether line is a marker line and returns the
// number of lines of the entry that follows it.
func parseMultiLineMarker(line string) (int, bool) {
	if !strings.HasPrefix(line, multiLinePrefix) {
		return 0, false
	}
	n, err := strconv.Atoi(line[len(multiLinePrefix):])
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func hasMultiLineMarker(lines []string) bool {
	for _, line := range lines {
		if _, ok := parseMultiLineMarker(strings.TrimSpace(line)); ok {
			return true
		}
	}
	return false
}

// parseMarkedLines reads a history file written with multi-line markers: every
// line is one entry, except for the lines owned by a marker.
func parseMarkedLines(lines []string) []string {
	var entries []string
	for i := 0; i < len(lines); i++ {
		n, ok := parseMultiLineMarker(strings.TrimSpace(lines[i]))
		if !ok {
			if entry := strings.TrimSpace(lines[i]); entry != "" {
				entries = append(entries, entry)
			}
			continue
		}
		// A block cut short (e.g. a truncated file) keeps the lines it still has.
		end := i + 1 + n
		if end > len(lines) {
			end = len(lines)
		}
		if entry := strings.TrimSpace(strings.Join(lines[i+1:end], "\n")); entry != "" {
			entries = append(entries, entry)
		}
		i = end - 1 // the loop's i++ moves on to the first line after the block
	}
	return entries
}

// mergeLegacyLines reads a history file written without multi-line markers,
// where the lines of a multi-line entry were stored as plain lines. Such lines
// are joined back into one entry: a line that does not complete a command
// (no trailing ';' or format suffix, not a backslash command) starts one, and
// it ends at the first line that does.
func mergeLegacyLines(lines []string) []string {
	var entries []string
	var pending []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if len(pending) == 0 && completesCommand(line) && !isLoopHeader(line) {
			entries = append(entries, line)
			continue
		}
		pending = append(pending, line)
		if legacyEntryComplete(pending) {
			entries = append(entries, strings.Join(pending, "\n"))
			pending = nil
		}
	}
	// Lines that never completed a command are kept as they were stored.
	entries = append(entries, pending...)
	return entries
}

// legacyEntryComplete reports whether pending, the lines of a multi-line
// command collected so far, form a whole command.
func legacyEntryComplete(pending []string) bool {
	last := pending[len(pending)-1]
	if isLoopHeader(pending[0]) {
		// A \for block typed line by line ends with its "done" line.
		last = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(last), ";"))
		return strings.EqualFold(last, "done")
	}
	return completesCommand(last)
}

// isLoopHeader reports whether line is a "\for" header entered without its
// SQL body, which is followed by the body lines and "done".
func isLoopHeader(line string) bool {
	if !strings.HasPrefix(line, "\\for") || (len(line) > len("\\for") && line[len("\\for")] != ' ') {
		return false
	}
	return len(strings.Fields(line)) == 4 // "\for", variable, "in", range
}

// completesCommand reports whether line is a whole command by itself.
func completesCommand(line string) bool {
	if strings.HasSuffix(line, ";") {
		return true
	}
	// Statement with a format suffix (\G, \j, \m) and no semicolon.
	for _, suffix := range []string{"\\G", "\\j", "\\m"} {
		if strings.HasSuffix(line, suffix) {
			return true
		}
	}
	if strings.HasPrefix(line, "\\") {
		return true // backslash command
	}
	lower := strings.ToLower(line)
	// SQL-style commands that run without a semicolon.
	return lower == "use" || strings.HasPrefix(lower, "use ") ||
		lower == "quit" || lower == "exit" || lower == "clear" ||
		strings.HasPrefix(lower, "source ")
}

// Save writes history entries to the persisted file.
func (h *History) Save() error {
	h.mu.RLock()
	defer h.mu.RUnlock()

	f, err := os.Create(h.file)
	if err != nil {
		return fmt.Errorf("create history file: %w", err)
	}
	defer f.Close()

	w := bufio.NewWriter(f)
	for _, entry := range h.entries {
		if !strings.Contains(entry, "\n") {
			if _, err := w.WriteString(entry + "\n"); err != nil {
				return fmt.Errorf("write history entry: %w", err)
			}
			continue
		}
		lines := strings.Split(entry, "\n")
		if _, err := w.WriteString(multiLinePrefix + strconv.Itoa(len(lines)) + "\n"); err != nil {
			return fmt.Errorf("write history entry: %w", err)
		}
		for _, line := range lines {
			if _, err := w.WriteString(line + "\n"); err != nil {
				return fmt.Errorf("write history entry: %w", err)
			}
		}
	}
	return w.Flush()
}

// Append adds a new entry to history.
// Empty or duplicate of the last entry is ignored.
func (h *History) Append(entry string) {
	entry = strings.ReplaceAll(entry, "\r\n", "\n")
	entry = strings.TrimSpace(entry)
	if entry == "" {
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	// Skip if duplicate of last entry (but still reset navigation position)
	if len(h.entries) > 0 && h.entries[len(h.entries)-1] == entry {
		h.pos = -1
		return
	}

	h.entries = append(h.entries, entry)

	// Trim to max entries
	if len(h.entries) > h.max {
		h.entries = h.entries[len(h.entries)-h.max:]
	}

	h.pos = -1 // reset navigation position
}

// Entries returns a copy of all history entries.
func (h *History) Entries() []string {
	h.mu.RLock()
	defer h.mu.RUnlock()

	result := make([]string, len(h.entries))
	copy(result, h.entries)
	return result
}

// Search returns entries matching the given pattern (case-insensitive substring match).
func (h *History) Search(pattern string) []string {
	h.mu.RLock()
	defer h.mu.RUnlock()

	pattern = strings.ToLower(pattern)
	var results []string
	for _, entry := range h.entries {
		if strings.Contains(strings.ToLower(entry), pattern) {
			results = append(results, entry)
		}
	}
	return results
}

// SearchIncremental returns entries matching the pattern (case-insensitive substring),
// ordered from most recent to oldest. Used by Ctrl+R incremental search for cycling.
func (h *History) SearchIncremental(pattern string) []string {
	h.mu.RLock()
	defer h.mu.RUnlock()

	pattern = strings.ToLower(pattern)
	var results []string
	// Iterate from most recent (end) to oldest (beginning)
	for i := len(h.entries) - 1; i >= 0; i-- {
		if strings.Contains(strings.ToLower(h.entries[i]), pattern) {
			results = append(results, h.entries[i])
		}
	}
	return results
}

// Prev returns the previous entry in navigation (older entry).
// Returns empty string if at the beginning.
func (h *History) Prev() string {
	h.mu.Lock()
	defer h.mu.Unlock()

	if len(h.entries) == 0 {
		return ""
	}

	if h.pos < len(h.entries)-1 {
		h.pos++
	}
	return h.entries[len(h.entries)-1-h.pos]
}

// Next returns the next entry in navigation (newer entry).
// Returns empty string if at the end.
func (h *History) Next() string {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.pos > 0 {
		h.pos--
		return h.entries[len(h.entries)-1-h.pos]
	}
	h.pos = -1
	return ""
}

// ResetNav resets the navigation position.
func (h *History) ResetNav() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pos = -1
}

// Len returns the number of history entries.
func (h *History) Len() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.entries)
}

// Clear removes all history entries.
func (h *History) Clear() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.entries = h.entries[:0]
	h.pos = -1
}
