package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vianel/wonder/internal/worker"
)

func TestWorkersWithoutGitHubTokens(t *testing.T) {
	bin := t.TempDir()
	fakes, _ := filepath.Abs("../../testdata/bin")
	for _, name := range []string{"claude", "codex", "copilot"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(`#!/bin/sh
printf '%s\n' "${GH_TOKEN+GH_TOKEN}" "${GITHUB_TOKEN+GITHUB_TOKEN}" "${GH_ENTERPRISE_TOKEN+GH_ENTERPRISE_TOKEN}" "${GITHUB_ENTERPRISE_TOKEN+GITHUB_ENTERPRISE_TOKEN}" "${COPILOT_GITHUB_TOKEN+COPILOT_GITHUB_TOKEN}" "$WONDER_TEST_KEEP"
`), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+fakes+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_HERDR_DIR", t.TempDir())
	// This credential comes from the pane shell, independently of wonder's env.
	t.Setenv("FAKE_HERDR_GH_TOKEN", "pane-token")
	t.Setenv("WONDER_TEST_KEEP", "kept")
	tokens := []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "COPILOT_GITHUB_TOKEN"}
	for _, key := range tokens {
		t.Setenv(key, "parent-token")
	}
	for _, r := range []struct {
		name string
		r    Runner
	}{{"exec", Exec{}}, {"herdr", &Herdr{}}} {
		for _, wk := range []worker.Worker{worker.Claude{}, worker.Codex{}, worker.Copilot{}} {
			for _, write := range []bool{false, true} {
				mode := "read"
				if write {
					mode = "write"
				}
				t.Run(r.name+"/"+wk.Name()+"/"+mode, func(t *testing.T) {
					tmp := t.TempDir()
					argv := wk.Command(worker.Request{Dir: tmp, Write: write}, tmp)
					res, err := r.r.Run(context.Background(), Job{Name: "probe", Argv: argv, Dir: tmp, Tmp: tmp})
					want := "kept"
					if wk.Name() == "copilot" {
						want = "COPILOT_GITHUB_TOKEN kept"
					}
					if got := strings.Join(strings.Fields(string(res.Stdout)), " "); err != nil || res.ExitCode != 0 || got != want {
						t.Fatalf("env names = %q, want %q; exit %d: %v", got, want, res.ExitCode, err)
					}
				})
			}
		}
	}
	for _, key := range tokens {
		if os.Getenv(key) != "parent-token" {
			t.Errorf("wonder's %s changed", key)
		}
	}
}

func TestExec(t *testing.T) {
	r, err := Exec{}.Run(context.Background(), Job{Argv: []string{"sh", "-c", "cat; echo err >&2; exit 3"}, Stdin: "hi"})
	if err != nil || string(r.Stdout) != "hi" || string(r.Stderr) != "err\n" || r.ExitCode != 3 {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestHerdrRunsInPaneAndClosesIt(t *testing.T) {
	bin, _ := filepath.Abs("../../testdata/bin")
	state := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_HERDR_DIR", state)

	h := &Herdr{}
	for i := 0; i < 2; i++ {
		tmp := t.TempDir()
		r, err := h.Run(context.Background(), Job{Name: "f1-build", Argv: []string{"sh", "-c", "cat; echo \"it's progress\" >&2; exit 4"}, Dir: tmp, Stdin: "in'put", Tmp: tmp})
		if err != nil || string(r.Stdout) != "in'put" || !strings.Contains(string(r.Stderr), "it's progress") || r.ExitCode != 4 {
			t.Fatalf("%+v %v", r, err)
		}
	}
	// Both streams also reach the pane.
	pane, _ := os.ReadFile(filepath.Join(state, "w1:p2.log"))
	if !strings.Contains(string(pane), "in'put") || !strings.Contains(string(pane), "it's progress") {
		t.Fatalf("pane output: %q", pane)
	}
	open, _ := os.ReadFile(filepath.Join(state, "open"))
	if strings.TrimSpace(string(open)) != "" {
		t.Fatalf("panes left open: %q", open)
	}
	calls, _ := os.ReadFile(filepath.Join(state, "calls.log"))
	if !strings.Contains(string(calls), "--no-focus") || !strings.Contains(string(calls), "pane rename w1:p1 f1-build") {
		t.Fatalf("calls: %s", calls)
	}
}

// The pane runs the binary wonder found, not whatever its own shell would.
func TestHerdrUsesWondersPath(t *testing.T) {
	bin, _ := filepath.Abs("../../testdata/bin")
	only := t.TempDir()
	_ = os.WriteFile(filepath.Join(only, "probe"), []byte("#!/bin/sh\necho found\n"), 0o755)
	t.Setenv("PATH", only+string(os.PathListSeparator)+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_HERDR_DIR", t.TempDir())
	t.Setenv("FAKE_HERDR_PATH", "/usr/bin:/bin")
	tmp := t.TempDir()
	r, err := (&Herdr{}).Run(context.Background(), Job{Name: "f1-build", Argv: []string{"probe"}, Dir: tmp, Tmp: tmp})
	if err != nil || strings.TrimSpace(string(r.Stdout)) != "found" {
		t.Fatalf("%+v %v", r, err)
	}
}
