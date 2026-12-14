package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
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

func watchFixture(t *testing.T, nums ...int) {
	t.Helper()
	var issues []gh.Issue
	for _, n := range nums {
		issues = append(issues, gh.Issue{Number: n})
	}
	b, err := json.Marshal(issues)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(os.Getenv("FAKE_GH_DIR"), "issues.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWatchIssuesSkipsEverySavedStatus(t *testing.T) {
	pathWith(t, "gh")
	a := &app{store: store.Store{Dir: t.TempDir()}, gh: gh.Client{Dir: t.TempDir()}}
	statuses := []string{store.Running, store.WaitingAnswers, store.WaitingGate, store.Paused, store.Blocked, store.Failed, store.Done}
	var nums []int
	for i, status := range statuses {
		n := i + 1
		nums = append(nums, n)
		if err := a.store.Save(&store.Run{Issue: n, Status: status}); err != nil {
			t.Fatal(err)
		}
	}
	// The fake returns the labelled open issues; gh does the filtering.
	watchFixture(t, append(nums, 8)...)
	got, err := watchIssues(a, "chocolate")
	if err != nil || !reflect.DeepEqual(got, []int{8}) {
		t.Fatalf("issues: %v, %v", got, err)
	}
	calls, _ := os.ReadFile(filepath.Join(os.Getenv("FAKE_GH_DIR"), "calls.log"))
	if !strings.Contains(string(calls), "issue list --state open") || !strings.Contains(string(calls), "--label chocolate") {
		t.Fatalf("must request only labelled open issues: %s", calls)
	}
	if err := a.store.Save(&store.Run{Issue: 8, Status: store.Done}); err != nil {
		t.Fatal(err)
	}
	if got, err := watchIssues(a, "chocolate"); err != nil || len(got) != 0 {
		t.Fatalf("known issues returned: %v, %v", got, err)
	}
	if err := os.WriteFile(filepath.Join(a.store.Dir, "runs", "8.json"), []byte("broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := watchIssues(a, "chocolate"); err == nil {
		t.Fatal("must not overwrite unreadable saved runs")
	}
	if err := os.WriteFile(filepath.Join(os.Getenv("FAKE_GH_DIR"), "issues.json"), []byte("broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := watchIssues(a, "chocolate"); err == nil {
		t.Fatal("must report gh errors")
	}
}

func watchApp(t *testing.T) *app {
	t.Helper()
	root := repo(t)
	pathWith(t, "git", "gh", "codex")
	t.Setenv("FAKE_STATE", t.TempDir())
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@example.com")
	origin := filepath.Join(t.TempDir(), "origin.git")
	if _, err := gitx.Run(root, "init", "-q", "--bare", "-b", "main", origin); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".wonder/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"remote", "set-url", "origin", origin}, {"checkout", "-b", "main"},
		{"add", ".gitignore"}, {"commit", "-qm", "init"}, {"push", "-q", "origin", "main"},
	} {
		if _, err := gitx.Run(root, args...); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Default([]string{"codex"})
	cfg.Factory.MaxPanes = 1
	cfg.Router.AllowAuto = true
	st := store.Store{Dir: filepath.Join(root, ".wonder")}
	return &app{root: root, cfg: &cfg, store: st, gh: gh.Client{Dir: root},
		inv: pipeline.Invoker{Runner: runner.NewLimit(runner.Exec{}, 1), TmpDir: filepath.Join(st.Dir, "tmp")}}
}

func waitWatch(t *testing.T, ready func() bool) {
	t.Helper()
	timeout := time.NewTimer(10 * time.Second)
	defer timeout.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for !ready() {
		select {
		case <-timeout.C:
			t.Fatal("timed out waiting for watch")
		case <-tick.C:
		}
	}
}

func TestWatchParksForHuman(t *testing.T) {
	for _, tc := range []struct {
		name, questions, status, station string
	}{
		{"questions", "1", store.WaitingAnswers, pipeline.StAsk},
		{"gate", "", store.WaitingGate, pipeline.StGate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := watchApp(t)
			t.Setenv("FAKE_SPEC_QUESTIONS", tc.questions)
			watchFixture(t, 1)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- watch(ctx, a, "wonder", time.Hour) }()
			defer func() {
				cancel()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}()
			// With a one-hour interval, reaching this state also proves the first poll is immediate.
			waitWatch(t, func() bool {
				r, err := a.store.Load(1)
				return err == nil && r.Status == tc.status
			})
			r, err := a.store.Load(1)
			if err != nil || r.Station != tc.station {
				t.Fatalf("run: %+v, %v", r, err)
			}
			if tc.questions != "" && (len(r.Spec.Unanswered()) != 1 || r.Spec.Questions[0].Answer != "" || r.Build != nil) {
				t.Fatalf("watch answered questions or started building: %+v", r)
			}
			calls, _ := os.ReadFile(filepath.Join(os.Getenv("FAKE_GH_DIR"), "calls.log"))
			if strings.Contains(string(calls), "pr merge") {
				t.Fatalf("watch must wait at the gate even with allow_auto: %s", calls)
			}
		})
	}
}

type blockingWatchRunner struct{ started chan string }

func (r blockingWatchRunner) Run(ctx context.Context, j runner.Job) (runner.Result, error) {
	r.started <- j.Name
	<-ctx.Done()
	return runner.Result{}, ctx.Err()
}

func TestWatchPollsWhileRunningAndSavesOnInterrupt(t *testing.T) {
	a := watchApp(t)
	started := make(chan string, 2)
	a.inv.Runner = runner.NewLimit(blockingWatchRunner{started}, 1)
	watchFixture(t, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- watch(ctx, a, "wonder", 10*time.Millisecond) }()
	defer cancel()
	waitWatch(t, func() bool { return len(started) == 1 })
	if name := <-started; name != "f1-spec" {
		t.Fatalf("first worker: %s", name)
	}
	watchFixture(t, 1, 2)
	waitWatch(t, func() bool {
		_, err := a.store.Load(2)
		calls, _ := os.ReadFile(filepath.Join(os.Getenv("FAKE_GH_DIR"), "calls.log"))
		return err == nil && strings.Count(string(calls), "issue list") >= 3
	})
	if len(started) != 0 {
		t.Error("new poll exceeded max_panes while the first worker was running")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("watch did not stop after cancellation")
	}
	for _, n := range []int{1, 2} {
		r, err := a.store.Load(n)
		if err != nil || r.Status != store.Running || r.Station != pipeline.StSpec {
			t.Fatalf("interrupted #%d must remain resumable: %+v, %v", n, r, err)
		}
	}
}

func TestWatchHelpAndFlags(t *testing.T) {
	c := root()
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetArgs([]string{"watch", "--help"})
	if err := c.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--label", `default "wonder"`, "--interval", "default 5m0s", "wonder resume", "wonder gate"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("help missing %q:\n%s", want, out.String())
		}
	}
	for _, args := range [][]string{{"--interval", "0s"}, {"--interval", "-1s"}, {"--label", ""}} {
		c := watchCmd()
		c.SilenceUsage, c.SilenceErrors = true, true
		c.SetArgs(args)
		if err := c.Execute(); err == nil {
			t.Errorf("accepted invalid flags: %v", args)
		}
	}
}
