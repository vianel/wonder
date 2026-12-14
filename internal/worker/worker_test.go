package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestClaudeWriteSandbox(t *testing.T) {
	for _, req := range []Request{{Dir: "/w", Write: true}, {Dir: "/w", Run: true}} {
		testClaudeSandbox(t, Claude{}.Command(req, t.TempDir()))
	}
	if argv := (Claude{}).Command(Request{Dir: "/w"}, t.TempDir()); slices.Contains(argv, "--settings") {
		t.Fatalf("read-only reviewer needs no sandbox: %q", argv)
	}
}

func testClaudeSandbox(t *testing.T, argv []string) {
	t.Helper()
	i := slices.Index(argv, "--settings")
	if i < 0 || i+1 == len(argv) {
		t.Fatalf("missing sandbox settings: %q", argv)
	}
	var settings struct {
		Sandbox struct {
			Enabled                  bool
			FailIfUnavailable        bool
			AllowUnsandboxedCommands *bool
			Credentials              struct {
				Files []struct{ Path, Mode string }
			}
			Network struct{ StrictAllowlist bool }
		}
	}
	if err := json.Unmarshal([]byte(argv[i+1]), &settings); err != nil {
		t.Fatal(err)
	}
	s := settings.Sandbox
	if !s.Enabled || !s.FailIfUnavailable || s.AllowUnsandboxedCommands == nil || *s.AllowUnsandboxedCommands || !s.Network.StrictAllowlist {
		t.Fatalf("unsafe sandbox settings: %s", argv[i+1])
	}
	if len(s.Credentials.Files) != 1 || s.Credentials.Files[0].Path != "~/.config/gh" || s.Credentials.Files[0].Mode != "deny" {
		t.Fatalf("gh credentials readable: %s", argv[i+1])
	}
	i = slices.Index(argv, "--disallowedTools")
	if i < 0 || i+1 == len(argv) || !strings.HasSuffix(argv[i+1], claudeDenied) {
		t.Fatalf("missing deny-list: %q", argv)
	}
}

func TestCodexSandbox(t *testing.T) {
	for _, write := range []bool{false, true} {
		argv := Codex{}.Command(Request{Dir: "/w", Write: write}, t.TempDir())
		want := "read-only"
		if write {
			want = "workspace-write"
		}
		if i := slices.Index(argv, "-s"); i < 0 || i+1 == len(argv) || argv[i+1] != want {
			t.Fatalf("sandbox %q missing: %q", want, argv)
		}
		if strings.Contains(strings.Join(argv, " "), "network") {
			t.Fatalf("unexpected network override: %q", argv)
		}
	}
}

func TestDetectRateLimit(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	if e := DetectRateLimit("claude", []byte(`{"is_error":true,"result":"Claude AI usage limit reached|1700000000"}`), now); e == nil || e.Reset.Unix() != 1700000000 {
		t.Fatalf("claude epoch: %+v", e)
	}
	if e := DetectRateLimit("codex", []byte("ERROR: You've hit your usage limit. Try again in 2 hours."), now); e == nil || !e.Reset.Equal(now.Add(2*time.Hour)) {
		t.Fatalf("codex: %+v", e)
	}
	if e := DetectRateLimit("codex", []byte("panic: nil map"), now); e != nil {
		t.Fatalf("false positive: %+v", e)
	}
}

func TestClaudeParse(t *testing.T) {
	got, u, err := Claude{}.Parse([]byte(`{"type":"result","is_error":false,"result":"{\"a\":1}","total_cost_usd":0.09,
		"usage":{"input_tokens":2,"cache_creation_input_tokens":100,"cache_read_input_tokens":50,"output_tokens":9}}`), "")
	if err != nil || got != `{"a":1}` {
		t.Fatalf("%q %v", got, err)
	}
	if (u != Usage{Input: 102, CachedInput: 50, Output: 9, CostUSD: 0.09, HasCost: true}) {
		t.Fatalf("usage %+v", u)
	}
	if _, _, err := (Claude{}).Parse([]byte(`{"is_error":true,"subtype":"error_max_turns","result":""}`), ""); err == nil {
		t.Fatal("want error")
	}
}

func TestClaudePermissions(t *testing.T) {
	for _, c := range []struct {
		name    string
		req     Request
		allowed string
		denied  string
	}{
		{"read-only", Request{}, "Read,Grep,Glob,LS,Bash(git diff:*),Bash(git log:*),Bash(git show:*)", "Edit,MultiEdit,Write,NotebookEdit," + claudeDenied},
		{"review", Request{Run: true}, "Read,Grep,Glob,LS,Bash", "Edit,MultiEdit,Write,NotebookEdit," + claudeDenied},
		{"write", Request{Write: true}, "Read,Grep,Glob,LS,Edit,MultiEdit,Write,Bash", claudeDenied},
	} {
		t.Run(c.name, func(t *testing.T) {
			argv := strings.Join(Claude{}.Command(c.req, ""), " ")
			if !strings.Contains(argv, "--allowedTools "+c.allowed+" --disallowedTools "+c.denied) {
				t.Fatalf("permissions: %s", argv)
			}
		})
	}
}

func TestCodexPermissions(t *testing.T) {
	for _, c := range []struct {
		req     Request
		sandbox string
	}{
		{Request{}, "read-only"},
		{Request{Run: true}, "workspace-write"},
		{Request{Write: true}, "workspace-write"},
	} {
		c.req.Dir = "/review-worktree"
		argv := strings.Join(Codex{}.Command(c.req, "/scratch"), " ")
		if !strings.Contains(argv, "-s "+c.sandbox+" -C /review-worktree ") {
			t.Fatalf("sandbox: %s", argv)
		}
	}
}

func TestCodexParseSumsTurns(t *testing.T) {
	tmp := t.TempDir()
	_ = os.WriteFile(filepath.Join(tmp, "last.txt"), []byte("done"), 0o644)
	out := `{"type":"thread.started"}
{"type":"turn.completed","usage":{"input_tokens":1000,"cached_input_tokens":600,"output_tokens":50,"reasoning_output_tokens":20}}
not json
{"type":"turn.completed","usage":{"input_tokens":500,"cached_input_tokens":0,"output_tokens":10}}`
	text, u, err := Codex{}.Parse([]byte(out), tmp)
	if err != nil || text != "done" || (u != Usage{Input: 900, CachedInput: 600, Output: 60}) {
		t.Fatalf("%q %+v %v", text, u, err)
	}
}

func TestCopilot(t *testing.T) {
	tmp := t.TempDir()
	argv := strings.Join(Copilot{}.Command(Request{Dir: "/w"}, tmp), " ")
	for _, want := range []string{"--deny-tool shell(git:*)", "--deny-tool shell(gh:*)", "--disable-builtin-mcps", "--deny-tool write", "--deny-tool shell "} {
		if !strings.Contains(argv+" ", want) {
			t.Errorf("read-only argv lacks %q: %s", want, argv)
		}
	}
	if argv := strings.Join(Copilot{}.Command(Request{Dir: "/w", Write: true}, tmp), " "); strings.Contains(argv, "--deny-tool write") {
		t.Errorf("write mode can't write: %s", argv)
	}
	argv = strings.Join(Copilot{}.Command(Request{Dir: "/w", Run: true}, tmp), " ")
	for _, want := range []string{"--deny-tool write", "--deny-tool shell(git:*)", "--deny-tool shell(gh:*)", "--disable-builtin-mcps"} {
		if !strings.Contains(argv, want) {
			t.Errorf("review argv lacks %q: %s", want, argv)
		}
	}
	if strings.Contains(argv+" ", "--deny-tool shell ") {
		t.Errorf("review can't run tests: %s", argv)
	}
	// Shape of a real --usage-output-file.
	_ = os.WriteFile(filepath.Join(tmp, "usage.json"), []byte(`{"totalPremiumRequestCost":1,"tokenDetails":{"input":{"tokenCount":13344},"cache_read":{"tokenCount":1536},"cache_write":{"tokenCount":100},"output":{"tokenCount":9}}}`), 0o644)
	text, u, err := Copilot{}.Parse([]byte("{\"ok\":true}\n"), tmp)
	if err != nil || text != `{"ok":true}` || (u != Usage{Input: 13444, CachedInput: 1536, Output: 9}) {
		t.Fatalf("%q %+v %v", text, u, err)
	}
}
