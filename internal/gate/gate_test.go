package gate

import (
	"bufio"
	"io"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/vianel/wonder/internal/store"
)

func TestMerge(t *testing.T) {
	agreed, solo := Merge(map[string]store.Review{
		"codex":  {Findings: []store.Finding{{Area: "auth.go", Issue: "a"}, {Area: "db.go", Issue: "b"}}},
		"claude": {Findings: []store.Finding{{Area: "Auth.go ", Issue: "c"}}},
	})
	if len(agreed) != 2 || len(solo) != 1 || solo[0].Area != "db.go" {
		t.Fatalf("agreed=%+v solo=%+v", agreed, solo)
	}
}

func TestReviewers(t *testing.T) {
	r := findingsRun()
	a := r.Reviews["claude"]
	a.Summary = "Fix the keys."
	r.Reviews["claude"] = a
	got := Reviewers(r.Reviews, 100)
	for _, want := range []string{"Reviewers", "claude  ✗ changes  Fix the keys.", "codex   ✓ approve", " 1 high", "index.ts — keys collide (claude)", " 2 medium", " 3 low"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
	if !strings.HasSuffix(Summary(r, 100), got) {
		t.Error("gate card and standalone review formatting differ")
	}
	if got := Reviewers(nil, 100); got != "" {
		t.Errorf("empty reviews: %q", got)
	}
}

func TestPlain(t *testing.T) {
	r := &store.Run{Issue: 1}
	if ship, _, reason, ok := Plain(r, lines("s\n2\n"), io.Discard); !ship || !ok || reason != store.Deadline {
		t.Fatalf("s should ship with a deadline reason, got %q", reason)
	}
	if ship, notes, reason, ok := Plain(r, lines("c\nrename it\n"), io.Discard); ship || !ok || notes != "rename it" || reason != "" {
		t.Fatalf("c: %v %q %q %v", ship, notes, reason, ok)
	}
	if _, _, _, ok := Plain(r, lines("c\n\n"), io.Discard); ok {
		t.Fatal("changes without notes must not count")
	}
	if _, _, _, ok := Plain(r, lines(""), io.Discard); ok {
		t.Fatal("EOF skips")
	}
}

func lines(s string) *bufio.Scanner { return bufio.NewScanner(strings.NewReader(s)) }

func TestPlainSharesInputAcrossRounds(t *testing.T) {
	sc := lines("c\nadd docs\n1\ns\n")
	r := &store.Run{Issue: 1}
	if ship, notes, reason, ok := Plain(r, sc, io.Discard); ship || notes != "add docs" || reason != store.Quality || !ok {
		t.Fatal("round 1")
	}
	r.GateRounds = 1 // later rounds don't ask for a reason
	if ship, _, _, ok := Plain(r, sc, io.Discard); !ship || !ok {
		t.Fatal("round 2 lost its input")
	}
}

func press(s string) tea.KeyMsg { return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)} }

func TestTUIKeys(t *testing.T) {
	m := model{run: &store.Run{Issue: 1}}
	got, _ := m.Update(press("s"))
	if m = got.(model); !m.ship || m.done || !m.asking {
		t.Fatal("s should ask why on the first round")
	}
	got, _ = m.Update(press("2"))
	if m = got.(model); !m.ship || !m.done || m.reason != store.Deadline {
		t.Fatalf("2 should ship as a deadline call: %+v", m)
	}
	got, _ = model{run: &store.Run{Issue: 1, GateRounds: 1}}.Update(press("s"))
	if m = got.(model); !m.ship || !m.done {
		t.Fatal("later rounds ship straight away")
	}
	m = model{run: &store.Run{Issue: 1}, notes: newInput()}
	got, _ = m.Update(press("c"))
	m = got.(model)
	got, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m = got.(model); m.done {
		t.Fatal("empty notes must not submit")
	}
	for _, r := range "fix it" {
		got, _ = m.Update(press(string(r)))
		m = got.(model)
	}
	got, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m = got.(model); m.done || !m.asking {
		t.Fatal("notes should lead to the reason")
	}
	got, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m = got.(model); !m.done || m.ship || m.reason != "" || m.notes.Value() != "fix it" {
		t.Fatalf("changes: %+v %q", m, m.notes.Value())
	}
}

func TestAskQuestions(t *testing.T) {
	mk := func(n int) *store.Run {
		return &store.Run{Issue: n, Spec: &store.Spec{Questions: []store.Question{{Question: "Tabs?", Suggested: "spaces"}}}}
	}
	a, b := mk(1), mk(2)
	if !AskQuestions([]*store.Run{a, b}, lines("tabs\n\n"), io.Discard, 80) {
		t.Fatal("want ok")
	}
	if q := a.Spec.Questions[0]; q.Answer != "tabs" || q.AnsweredBy != "you" {
		t.Fatalf("a: %+v", q)
	}
	if q := b.Spec.Questions[0]; q.Answer != "spaces" || q.AnsweredBy != "you" {
		t.Fatalf("enter must accept the suggestion: %+v", q)
	}
	c := mk(3)
	if AskQuestions([]*store.Run{c}, lines(""), io.Discard, 80) || len(c.Spec.Unanswered()) != 1 {
		t.Fatal("EOF must leave the question open")
	}
}

func findingsRun() *store.Run {
	return &store.Run{Issue: 1, Reviews: map[string]store.Review{
		"claude": {Verdict: "changes", Findings: []store.Finding{{Severity: "high", Area: "index.ts", Issue: "keys collide"}}},
		"codex":  {Verdict: "approve", Findings: []store.Finding{{Severity: "medium", Area: "a.ts", Issue: "no test"}, {Severity: "low", Area: "b.ts", Issue: "typo"}}},
	}}
}

func TestPick(t *testing.T) {
	r := findingsRun()
	for _, c := range []struct{ in, want string }{
		{"1", "Fix these reviewer findings:\n1. [high] index.ts — keys collide"},
		{"3, 1 1", "Fix these reviewer findings:\n3. [low] b.ts — typo\n1. [high] index.ts — keys collide"},
		{"ALL: and add a test", "Fix these reviewer findings:\n1. [high] index.ts — keys collide\n2. [medium] a.ts — no test\n3. [low] b.ts — typo\n\nand add a test"},
		{"2 tests are failing", "2 tests are failing"}, // not a selection: free text
		{"rename it", "rename it"},
	} {
		if got, err := Pick(r, c.in); err != nil || got != c.want {
			t.Errorf("Pick(%q) = %q, %v\nwant %q", c.in, got, err, c.want)
		}
	}
	if _, err := Pick(r, "4"); err == nil {
		t.Error("out of range must fail")
	}
	if _, err := Pick(&store.Run{}, "all"); err == nil {
		t.Error("all with no findings must fail")
	}
	if !strings.Contains(Summary(r, 100), " 3 ") {
		t.Error("card must number findings")
	}
}

func TestPickAtTheGate(t *testing.T) {
	r := findingsRun()
	if _, notes, _, ok := Plain(r, lines("c\n2\n\n"), io.Discard); !ok || !strings.Contains(notes, "a.ts — no test") {
		t.Fatalf("plain: %q %v", notes, ok)
	}
	if _, _, _, ok := Plain(r, lines("c\n9\n"), io.Discard); ok {
		t.Fatal("a bad pick must not count")
	}
	m := model{run: r, notes: newInput()}
	got, _ := m.Update(press("c"))
	m = got.(model)
	got, _ = m.Update(press("9"))
	got, _ = got.(model).Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m = got.(model); m.asking || m.msg == "" {
		t.Fatal("tui must reject a bad pick")
	}
}
