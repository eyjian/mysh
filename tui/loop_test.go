package tui

import (
	"errors"
	"strings"
	"testing"

	"github.com/eyjian/mysh/executor"
	"github.com/eyjian/mysh/output"
)

func TestIsLoopHeader(t *testing.T) {
	cases := map[string]bool{
		`\for i in 0..9`:            true,
		`\for`:                      true,
		`  \for i in 0..9 select 1`: true,
		`\format json`:              false,
		`\foreign`:                  false,
		`select 1`:                  false,
		`\forx i in 0..9`:           false,
	}
	for input, want := range cases {
		if got := isLoopHeader(input); got != want {
			t.Errorf("isLoopHeader(%q) = %v, want %v", input, got, want)
		}
	}
}

func TestParseLoopHeader(t *testing.T) {
	cases := []struct {
		input   string
		varName string
		start   int
		end     int
		body    string
		wantErr bool
	}{
		{input: `\for i in 0..9`, varName: "i", start: 0, end: 9},
		// A recalled block: the body starts on the line after the header.
		{input: "\\for :i in 0..9\nselect count(1) from t_:i\ndone", varName: "i", start: 0, end: 9, body: "select count(1) from t_:i"},
		{input: "\\for :i in 0..9\nselect 1;\nselect 2;\ndone", varName: "i", start: 0, end: 9, body: "select 1;\nselect 2;"},
		// The closing line may carry a semicolon.
		{input: "\\for :i in 0..9\nselect count(1) from t_:i\ndone;", varName: "i", start: 0, end: 9, body: "select count(1) from t_:i"},
		{input: "\\for :i in 0..9\nselect count(1) from t_:i\nDONE ;", varName: "i", start: 0, end: 9, body: "select count(1) from t_:i"},
		// The variable may carry its reference prefix.
		{input: `\for :i in 0..9 select :i`, varName: "i", start: 0, end: 9, body: `select :i`},
		{input: `\for :shard in 1..2`, varName: "shard", start: 1, end: 2},
		{input: `\for i in 0..9 select count(1) from t_table_:i;`, varName: "i", start: 0, end: 9, body: `select count(1) from t_table_:i;`},
		{input: `\for shard IN 3..5 select 1`, varName: "shard", start: 3, end: 5, body: `select 1`},
		{input: `\for n_1 in 0..0`, varName: "n_1", start: 0, end: 0},
		// A whole block (e.g. recalled from history) ends with "done".
		{input: "\\for i in 0..2 select :i;\ndone", varName: "i", start: 0, end: 2, body: `select :i;`},
		{input: `\for i in 0..9 delete from t where note = 'done'`, varName: "i", start: 0, end: 9, body: `delete from t where note = 'done'`},

		{input: `\for`, wantErr: true},
		{input: `\for i 0..9`, wantErr: true},
		{input: `\for i in 0..9x select 1`, wantErr: true},
		{input: `\for i in 9..0`, wantErr: true},
		{input: `\for i in 0..`, wantErr: true},
		{input: `\for 1i in 0..9`, wantErr: true},
		{input: `\for i-x in 0..9`, wantErr: true},
		{input: `\for i in 0..10000`, wantErr: true},
	}

	for _, tc := range cases {
		spec, body, err := parseLoopHeader(tc.input)
		if tc.wantErr {
			if err == nil {
				t.Errorf("parseLoopHeader(%q) succeeded, want error", tc.input)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseLoopHeader(%q) returned error: %v", tc.input, err)
			continue
		}
		if spec.varName != tc.varName || spec.start != tc.start || spec.end != tc.end {
			t.Errorf("parseLoopHeader(%q) = %+v, want var=%s start=%d end=%d", tc.input, spec, tc.varName, tc.start, tc.end)
		}
		if body != tc.body {
			t.Errorf("parseLoopHeader(%q) body = %q, want %q", tc.input, body, tc.body)
		}
	}
}

func TestExpandLoop(t *testing.T) {
	spec := loopSpec{varName: "i", start: 0, end: 2}
	got := expandLoop(spec, " select :i ", func(value int) string {
		return strings.ReplaceAll(" select :i ", ":i", string(rune('0'+value)))
	})
	want := "select 0;\nselect 1;\nselect 2"
	if got != want {
		t.Errorf("expandLoop() = %q, want %q", got, want)
	}
}

// enterLine inserts text into the editor and presses Enter.
func enterLine(m Model, text string) Model {
	m.ed.Insert(text)
	model, _ := m.handleEnter()
	return model.(Model)
}

func TestLoopBlock_RunsOnDone(t *testing.T) {
	m := newTestModel()

	m = enterLine(m, `\for i in 0..2`)
	if !m.inLoopBlock() || !m.multiline {
		t.Fatalf("header without SQL should start block mode (inLoopBlock=%v multiline=%v)", m.inLoopBlock(), m.multiline)
	}

	m = enterLine(m, `select count(1) from t_table_:i;`)
	if m.executing || len(m.multilineParts) != 2 {
		t.Fatalf("body line ending with ';' must be buffered, not executed (executing=%v parts=%v)", m.executing, m.multilineParts)
	}

	m = enterLine(m, `done`)
	if !m.executing {
		t.Fatal("done should run the loop")
	}
	want := "select count(1) from t_table_0;\nselect count(1) from t_table_1;\nselect count(1) from t_table_2"
	if m.lastQuery != want {
		t.Errorf("lastQuery = %q, want %q", m.lastQuery, want)
	}
	if m.inLoopBlock() || m.multiline {
		t.Error("loop should leave block mode after done")
	}

	entries := m.deps.History.Entries()
	if len(entries) != 1 || !strings.HasPrefix(entries[0], `\for i in 0..2`) || !strings.HasSuffix(entries[0], "done") {
		t.Errorf("history = %q, want the loop as typed", entries)
	}
}

func TestLoopInline_RunsImmediately(t *testing.T) {
	m := enterLine(newTestModel(), `\for i in 1..2 select :i, :'i'`)
	want := "select 1, '1';\nselect 2, '2'"
	if m.lastQuery != want {
		t.Errorf("lastQuery = %q, want %q", m.lastQuery, want)
	}
	if m.inLoopBlock() {
		t.Error("inline loop should not enter block mode")
	}
}

// A finished loop is stored in history as a whole block; recalling it puts the
// block in the editor and Enter must re-run it without treating "done" as SQL.
func TestLoop_RecalledBlockRunsAgain(t *testing.T) {
	m := newTestModel()
	m.ed.Insert("\\for i in 0..1 select :i;\ndone")
	model, _ := m.handleEnter()
	m = model.(Model)

	if !m.executing {
		t.Fatalf("recalled loop should run (executing=%v output=%q)", m.executing, m.output)
	}
	want := "select 0;\nselect 1"
	if m.lastQuery != want {
		t.Errorf("lastQuery = %q, want %q", m.lastQuery, want)
	}
}

func TestLoopBlock_Cancel(t *testing.T) {
	m := newTestModel()
	m = enterLine(m, `\for i in 0..2`)
	m = enterLine(m, `update t set a = 1 where id = :i;`)
	m = enterLine(m, `\for`)

	if m.inLoopBlock() || m.executing || len(m.multilineParts) != 0 {
		t.Errorf("bare \\for should cancel the loop (inLoopBlock=%v executing=%v parts=%v)", m.inLoopBlock(), m.executing, m.multilineParts)
	}
	if !containsLine(m.output, "Loop cancelled.") {
		t.Error("expected a cancellation message")
	}
}

// The closing line may be typed with a semicolon; it must not become SQL.
func TestLoopBlock_DoneWithSemicolon(t *testing.T) {
	m := newTestModel()
	m = enterLine(m, `\for i in 6..6`)
	m = enterLine(m, `select count(1) from t_donate_helper_info_:i`)
	m = enterLine(m, `done;`)

	if !m.executing {
		t.Fatalf("done; should close the loop (executing=%v parts=%v)", m.executing, m.multilineParts)
	}
	if want := "select count(1) from t_donate_helper_info_6"; m.lastQuery != want {
		t.Errorf("lastQuery = %q, want %q", m.lastQuery, want)
	}
}

func TestLoopBlock_BadHeaderKeepsBlock(t *testing.T) {
	m := newTestModel()
	m = enterLine(m, `\for i in 0..2`)
	m = enterLine(m, `\for j in 0..2 select 1`)

	if !m.inLoopBlock() || !m.multiline {
		t.Error("a nested \\for must not discard the block being entered")
	}
}

func TestLoop_ErrorReported(t *testing.T) {
	m := enterLine(newTestModel(), `\for i in 5..1 select 1`)
	if m.executing || !containsLine(m.output, "ERROR:") {
		t.Errorf("invalid range should report an error (executing=%v output=%q)", m.executing, m.output)
	}
}

func TestLoop_PreservesSessionVariable(t *testing.T) {
	m := newTestModel()
	m.sessionVars = map[string]string{"i": "kept", "tenant": "acme"}

	m = enterLine(m, `\for i in 0..1 select 'tenant' as t where x = :i or y = :tenant`)

	want := "select 'tenant' as t where x = 0 or y = acme;\nselect 'tenant' as t where x = 1 or y = acme"
	if m.lastQuery != want {
		t.Errorf("lastQuery = %q, want %q", m.lastQuery, want)
	}
	if m.sessionVars["i"] != "kept" || m.sessionVars["tenant"] != "acme" {
		t.Errorf("session variables = %v, want i and tenant untouched", m.sessionVars)
	}
}

func countResult(n string) *executor.QueryResult {
	return &executor.QueryResult{
		Columns: []string{"count(1)"},
		Rows:    [][]any{{n}},
		IsQuery: true,
	}
}

// Loop results read like statements typed in one by one: each statement is
// echoed directly above its own result.
func TestLoopResults_EchoStatementBeforeEachResult(t *testing.T) {
	m := newTestModel()
	m.executing = true
	model, _ := m.Update(execMultiResultMsg{
		results:   []*executor.QueryResult{countResult("5"), countResult("7")},
		stmts:     []string{"select count(1) from t_table_0", "select count(1) from t_table_1"},
		perFormat: []output.Format{output.FormatTable, output.FormatTable},
		echoStmts: true,
	})
	out := strings.Join(model.(Model).output, "\n")

	inOrder := []string{"select count(1) from t_table_0;", "| 5 ", "select count(1) from t_table_1;", "| 7 "}
	pos := -1
	for _, want := range inOrder {
		idx := strings.Index(out[pos+1:], want)
		if idx < 0 {
			t.Fatalf("output lacks %q after position %d:\n%s", want, pos, out)
		}
		pos += 1 + idx
	}
}

func TestLoopResults_EchoFailedStatement(t *testing.T) {
	m := newTestModel()
	m.executing = true
	model, _ := m.Update(execMultiResultMsg{
		results:   []*executor.QueryResult{countResult("5")},
		err:       errors.New("Table 'db.t_table_1' doesn't exist"),
		stmts:     []string{"select count(1) from t_table_0", "select count(1) from t_table_1"},
		perFormat: []output.Format{output.FormatTable, output.FormatTable},
		echoStmts: true,
	})
	out := strings.Join(model.(Model).output, "\n")

	inOrder := []string{"select count(1) from t_table_0;", "| 5 ", "select count(1) from t_table_1;", "t_table_1' doesn't exist"}
	pos := -1
	for _, want := range inOrder {
		idx := strings.Index(out[pos+1:], want)
		if idx < 0 {
			t.Fatalf("output lacks %q after position %d:\n%s", want, pos, out)
		}
		pos += 1 + idx
	}
}

// Typed-in multi-statement input is echoed once as a whole; its results must
// not repeat the statements.
func TestMultiResults_TypedInputDoesNotEchoStatements(t *testing.T) {
	m := newTestModel()
	m.executing = true
	model, _ := m.Update(execMultiResultMsg{
		results:   []*executor.QueryResult{countResult("5")},
		stmts:     []string{"select count(1) from t_table_0"},
		perFormat: []output.Format{output.FormatTable},
	})
	out := strings.Join(model.(Model).output, "\n")
	if strings.Contains(out, "select count(1) from t_table_0;") {
		t.Errorf("statement should not be echoed for typed input:\n%s", out)
	}
}

func containsLine(lines []string, substr string) bool {
	for _, line := range lines {
		if strings.Contains(line, substr) {
			return true
		}
	}
	return false
}
