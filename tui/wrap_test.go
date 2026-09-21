package tui

import (
	"strings"
	"testing"

	"github.com/mattn/go-runewidth"
)

func TestWrapDisplayText_NoWrapNeeded(t *testing.T) {
	got := wrapDisplayText("hello", 10, "")
	if got != "hello" {
		t.Errorf("expected no wrap, got %q", got)
	}
}

func TestWrapDisplayText_HardWrap(t *testing.T) {
	got := wrapDisplayText("abcdefgh", 4, "")
	if got != "abcd\nefgh" {
		t.Errorf("unexpected wrap result: %q", got)
	}
}

func TestWrapDisplayText_Indent(t *testing.T) {
	got := wrapDisplayText("abcdefgh", 4, "  ")
	want := "abcd\n  ef\n  gh"
	if got != want {
		t.Errorf("expected %q, got %q", want, got)
	}
}

func TestWrapDisplayText_AnsiNotCounted(t *testing.T) {
	// "\x1b[32mab\x1b[0mcd" has display width 4 despite 14 bytes
	in := "\x1b[32mab\x1b[0mcd"
	got := wrapDisplayText(in, 4, "")
	if got != in {
		t.Errorf("ANSI sequences should not count toward width: %q", got)
	}
	// Wrapping must preserve escape sequences
	got = wrapDisplayText(in, 3, "")
	want := "\x1b[32mab\x1b[0mc\nd"
	if got != want {
		t.Errorf("expected %q, got %q", want, got)
	}
}

func TestWrapDisplayText_WideRunes(t *testing.T) {
	// CJK characters are 2 cells wide
	got := wrapDisplayText("你好世界", 4, "")
	want := "你好\n世界"
	if got != want {
		t.Errorf("expected %q, got %q", want, got)
	}
	// A wide rune that doesn't fit remaining space moves to next line
	got = wrapDisplayText("ab你好", 4, "")
	want = "ab你\n好"
	if got != want {
		t.Errorf("expected %q, got %q", want, got)
	}
}

func TestWrapDisplayText_ZeroWidth(t *testing.T) {
	in := "abcdef"
	if got := wrapDisplayText(in, 0, ""); got != in {
		t.Errorf("width<1 should return input unchanged, got %q", got)
	}
}

func TestWrapDisplayText_IndentWiderThanWidth(t *testing.T) {
	// Degenerate case: indent >= width must still make progress
	got := wrapDisplayText("abcdef", 2, "    ")
	if got != "ab\ncd\nef" {
		t.Errorf("expected indent dropped, got %q", got)
	}
}

// Regression test for the stale-tail artifact: the echoed SQL line must be
// pre-wrapped so every printed line is strictly narrower than the terminal
// (bubbletea only erases line tails for lines narrower than the width).
func TestEchoCommand_WrapsToTerminalWidth(t *testing.T) {
	sql := "select pid,gy_uid,out_payment_id,cp_code,enterprise_name,amount,pay_time,created_at from t_corp_donation_record where payment_status=2 and gy_uid='' and invoice_application_number='' limit 10;"

	m := newTestModel()
	m.prompt = "mysh> "
	m.connected = true
	m.width = 193

	m.echoCommand(sql)

	if len(m.output) < 2 {
		t.Fatalf("expected echo to wrap into multiple lines, got %d", len(m.output))
	}
	for i, line := range m.output {
		if w := runewidth.StringWidth(stripANSICodes(line)); w >= m.width {
			t.Errorf("echo line %d width %d >= terminal width %d: %q", i, w, m.width, line)
		}
	}
	// Rejoined content (strip prompt prefix and continuation indent) must
	// equal the original SQL exactly — no duplicated or lost characters.
	var b strings.Builder
	for i, line := range m.output {
		plain := stripANSICodes(line)
		if i == 0 {
			plain = strings.TrimPrefix(plain, "● mysh> ")
		} else {
			plain = strings.TrimPrefix(plain, "        ")
		}
		b.WriteString(plain)
	}
	if b.String() != sql {
		t.Errorf("rejoined echo != original SQL:\n got: %q\nwant: %q", b.String(), sql)
	}
}

// stripANSICodes removes ANSI escape sequences for width calculations.
func stripANSICodes(s string) string {
	var b strings.Builder
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		if runes[i] == '\x1b' {
			i++
			if i < len(runes) && runes[i] == '[' {
				i++ // skip '['; consume until CSI final byte
				for i < len(runes) {
					c := runes[i]
					if c >= 0x40 && c <= 0x7e {
						break
					}
					i++
				}
			}
			continue
		}
		b.WriteRune(runes[i])
	}
	return b.String()
}
