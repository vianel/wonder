package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vianel/wonder/internal/config"
	"github.com/vianel/wonder/internal/gh"
	"github.com/vianel/wonder/internal/gitx"
	"github.com/vianel/wonder/internal/pipeline"
	"github.com/vianel/wonder/internal/runner"
	"github.com/vianel/wonder/internal/store"
)

type reviewRunner func(context.Context, runner.Job) (runner.Result, error)

func (f reviewRunner) Run(ctx context.Context, j runner.Job) (runner.Result, error) {
	return f(ctx, j)
}

func TestReviewPR(t *testing.T) {
	for _, name := range []string{"terminal", "comment", "empty body", "worker error", "cancel"} {
		t.Run(name, func(t *testing.T) {
			bin, _ := filepath.Abs("../../testdata/bin")
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("FAKE_GH_DIR", t.TempDir())
			t.Setenv("HERDR_ENV", "")
			t.Setenv("FAKE_STATE", t.TempDir())
			t.Setenv("FAKE_RATE_LIMIT", "")
			for _, k := range []string{"AUTHOR", "COMMITTER"} {
				t.Setenv("GIT_"+k+"_NAME", "t")
				t.Setenv("GIT_"+k+"_EMAIL", "t@example.com")
			}
			root := repo(t)
			git := func(args ...string) string {
				t.Helper()
				s, err := gitx.Run(root, args...)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			origin := filepath.Join(t.TempDir(), "origin.git")
			git("init", "-q", "--bare", origin)
			git("remote", "set-url", "origin", origin)
			write := func(file, text string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(root, file), []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			write("greet.txt", "old\n")
			git("add", "-A")
			git("commit", "-qm", "base")
			base := git("rev-parse", "HEAD")
			write("greet.txt", "new\n")
			git("commit", "-qam", "human PR")
			head := git("rev-parse", "HEAD")
			git("push", "-q", "origin", "HEAD:refs/pull/42/head")
			git("checkout", "-q", "-B", "main", base)
			write("base-only.txt", "unrelated change on main\n")
			git("add", "-A")
			git("commit", "-qm", "advance main")
			base = git("rev-parse", "HEAD")
			git("push", "-q", "origin", "HEAD:main")
			git("config", "url."+origin+".insteadOf", "https://github.com/o/r")
			pr := gh.PR{Number: 42, URL: "https://github.com/o/r/pull/42", Title: "Human greeting",
				Body: "Please greet.", State: "OPEN", BaseRefOid: base, HeadRefOid: head}
			if name == "empty body" {
				pr.Body = ""
			}
			data, _ := json.Marshal(pr)
			if err := os.WriteFile(filepath.Join(os.Getenv("FAKE_GH_DIR"), "prview.json"), data, 0o644); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			jobs := make(chan runner.Job, 2)
			release := make(chan struct{})
			rn := reviewRunner(func(ctx context.Context, j runner.Job) (runner.Result, error) {
				jobs <- j
				select {
				case <-release:
					return (runner.Exec{}).Run(ctx, j)
				case <-ctx.Done():
					return runner.Result{}, ctx.Err()
				}
			})
			cfg := config.Default([]string{"claude", "codex"})
			a := &app{root: root, cfg: &cfg, gh: gh.Client{Dir: root},
				store: store.Store{Dir: filepath.Join(root, ".wonder")},
				inv:   pipeline.Invoker{Runner: runner.NewLimit(rn, 3)}}
			if name == "worker error" {
				t.Setenv("FAKE_RATE_LIMIT", "claude")
			}
			var out bytes.Buffer
			done := make(chan error, 1)
			comment := name == "comment" || name == "worker error" || name == "cancel"
			ref := "42"
			if comment {
				ref = pr.URL
			}
			go func() { done <- a.review(ctx, ref, comment, &out) }()
			var wt string
			// Neither worker finishes until both have started.
			for range cfg.Stations.Review.Workers {
				select {
				case j := <-jobs:
					wt = j.Dir
					if sha, err := gitx.HeadSHA(wt); err != nil || sha != head {
						t.Errorf("review checkout: %q, %v", sha, err)
					}
					for _, want := range []string{"Issue #42: Human greeting", "Spec:\nPR #42: Human greeting\n\n" + pr.Body, "+new"} {
						if !strings.Contains(j.Stdin, want) {
							t.Errorf("review request missing %q:\n%s", want, j.Stdin)
						}
					}
					if strings.Contains(j.Stdin, "base-only.txt") {
						t.Error("review diff includes unrelated base changes")
					}
				case err := <-done:
					t.Fatalf("review stopped before starting every worker: %v", err)
				case <-ctx.Done():
					t.Fatal("reviewers did not start in parallel")
				}
			}
			if name == "cancel" {
				cancel()
			} else {
				close(release)
			}
			err := <-done
			failed := name == "worker error" || name == "cancel"
			if (err != nil) != failed {
				t.Fatalf("review error = %v", err)
			}
			if _, err := os.Stat(filepath.Dir(wt)); !os.IsNotExist(err) {
				t.Errorf("temporary worktree/scratch remains: %v", err)
			}
			if strings.Contains(git("worktree", "list", "--porcelain"), wt) {
				t.Error("temporary worktree is still registered")
			}
			if _, err := os.Stat(a.store.Dir); !os.IsNotExist(err) {
				t.Error("standalone review touched .wonder")
			}
			if git("rev-parse", "HEAD") != base {
				t.Error("review changed the caller's checkout")
			}
			calls, _ := os.ReadFile(filepath.Join(os.Getenv("FAKE_GH_DIR"), "calls.log"))
			wantComments := 0
			if name == "comment" {
				wantComments = 1
			}
			if got := strings.Count(string(calls), "pr comment "+pr.URL+" --body"); got != wantComments {
				t.Errorf("want %d comments, got %d:\n%s", wantComments, got, calls)
			}
			if !strings.Contains(out.String(), "Spent ") {
				t.Errorf("usage missing:\n%s", &out)
			}
			if !failed {
				for _, want := range []string{"claude", "codex", "✓ approve", " 1 low", " 2 low", "Spent $0.01 + 2k unpriced tok"} {
					if !strings.Contains(out.String(), want) {
						t.Errorf("terminal missing %q:\n%s", want, &out)
					}
				}
			}
		})
	}
}

func TestReviewComment(t *testing.T) {
	r := &store.Run{Reviews: map[string]store.Review{
		"codex": {Verdict: "approve", Summary: "Looks good."},
		"claude": {Verdict: "changes", Summary: "Fix the keys.", Findings: []store.Finding{
			{Severity: "high", Area: "index.ts", Issue: "keys collide"},
			{Severity: "low", Area: "test.ts", Issue: "missing case"},
		}},
	}}
	want := "🔍 **Quality Control**\n\n- **claude**: changes — Fix the keys.\n- **codex**: approve — Looks good.\n\n**Findings**\n\n1. [high] index.ts — keys collide (claude)\n2. [low] test.ts — missing case (claude)\n"
	if got := reviewComment(r); got != want {
		t.Fatalf("comment:\n%s\nwant:\n%s", got, want)
	}
	r.Reviews["claude"] = store.Review{Verdict: "approve", Summary: "OK."}
	if got := reviewComment(r); strings.Contains(got, "**Findings**") || !strings.Contains(got, "- **claude**: approve — OK.") {
		t.Fatalf("empty findings comment:\n%s", got)
	}
}

func TestReviewRejectsClosedPR(t *testing.T) {
	pathWith(t, "gh")
	if err := os.WriteFile(filepath.Join(os.Getenv("FAKE_GH_DIR"), "prview.json"), []byte(`{"number":42,"state":"CLOSED"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &app{gh: gh.Client{Dir: t.TempDir()}}
	var out bytes.Buffer
	if err := a.review(context.Background(), "42", true, &out); err == nil || err.Error() != "PR #42 is not open" {
		t.Fatalf("closed PR: %v", err)
	}
	calls, _ := os.ReadFile(filepath.Join(os.Getenv("FAKE_GH_DIR"), "calls.log"))
	if strings.Contains(string(calls), "pr comment") || out.Len() != 0 {
		t.Fatalf("closed PR was reviewed/commented: %s\n%s", calls, &out)
	}
}
