package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vianel/wonder/internal/config"
	"github.com/vianel/wonder/internal/gh"
	"github.com/vianel/wonder/internal/gitx"
	"github.com/vianel/wonder/internal/runner"
	"github.com/vianel/wonder/internal/store"
)

type env struct {
	t     *testing.T
	root  string
	ghDir string
	state string
}

type runFunc func(context.Context, runner.Job) (runner.Result, error)

func (f runFunc) Run(ctx context.Context, j runner.Job) (runner.Result, error) {
	return f(ctx, j)
}

// setup makes a repo with a bare origin, puts the fake CLIs first on PATH and
// returns an engine wired to them.
func setup(t *testing.T) (*Engine, env) {
	t.Helper()
	bin, _ := filepath.Abs("../../testdata/bin")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	e := env{t: t, root: t.TempDir(), ghDir: t.TempDir(), state: t.TempDir()}
	t.Setenv("FAKE_GH_DIR", e.ghDir)
	t.Setenv("FAKE_STATE", e.state)
	for _, k := range []string{"FAKE_CI", "FAKE_REVIEW_CODEX", "FAKE_REVIEW_CLAUDE", "FAKE_INVALID_ONCE", "FAKE_RATE_LIMIT", "FAKE_BUILD_STATUS", "FAKE_MERGEABLE", "FAKE_BUILD_HOOK", "FAKE_SPEC_QUESTIONS", "FAKE_EXPECT_IN_BUILD", "FAKE_REVIEW_HOOK"} {
		t.Setenv(k, "")
	}
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@example.com")
	origin := filepath.Join(t.TempDir(), "origin.git")
	e.git("", "init", "-q", "--bare", "-b", "main", origin)
	e.git("", "clone", "-q", origin, e.root)
	_ = os.WriteFile(filepath.Join(e.root, "README"), []byte("hi\n"), 0o644)
	_ = os.WriteFile(filepath.Join(e.root, ".gitignore"), []byte(".wonder/\n"), 0o644)
	e.git(e.root, "add", "-A")
	e.git(e.root, "commit", "-q", "-m", "init")
	e.git(e.root, "push", "-q", "origin", "HEAD:main")

	gh.PollInterval = time.Millisecond
	cfg := config.Default([]string{"claude", "codex"})
	cfg.Router.AllowAuto = false
	st := store.Store{Dir: filepath.Join(e.root, ".wonder")}
	return &Engine{
		Root: e.root, Cfg: &cfg, Store: st, GH: gh.Client{Dir: e.root}, Log: io.Discard,
		Inv: Invoker{Runner: runner.NewLimit(runner.Exec{}, 3), TmpDir: filepath.Join(st.Dir, "tmp")},
	}, e
}

func (e env) git(dir string, args ...string) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		e.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func (e env) ghCalls() string {
	b, _ := os.ReadFile(filepath.Join(e.ghDir, "calls.log"))
	return string(b)
}

func gateAlways(ship bool, notes string) GateFunc {
	return func(*store.Run) (bool, string, string, bool) { return ship, notes, "", true }
}

func run(t *testing.T, en *Engine, gate GateFunc, issues ...int) []*store.Run {
	t.Helper()
	var runs []*store.Run
	for _, n := range issues {
		r, err := en.Open(n)
		if err != nil {
			t.Fatal(err)
		}
		runs = append(runs, r)
	}
	if err := en.RunAll(context.Background(), runs, gate); err != nil {
		t.Fatal(err)
	}
	return runs
}

func TestHappyPathWritesVerdict(t *testing.T) {
	en, e := setup(t)
	t.Setenv("FAKE_REVIEW_CLAUDE", "changes")
	r := run(t, en, gateAlways(true, ""), 7)[0]
	if r.Status != store.Done || r.PR != 101 {
		t.Fatalf("run: %+v", r)
	}
	if !strings.Contains(e.ghCalls(), "pr merge 101 --squash") {
		t.Fatalf("not merged:\n%s", e.ghCalls())
	}
	if _, err := os.Stat(r.Worktree); !os.IsNotExist(err) {
		t.Fatal("worktree not removed")
	}
	vs, err := en.Store.Verdicts()
	if err != nil || len(vs) != 1 {
		t.Fatalf("verdicts: %+v %v", vs, err)
	}
	v := vs[0]
	if v.V != 1 || v.Labels["codex"] != store.Agree || v.Labels["claude"] != store.FalseAlarm || v.GateFirst != "ship" {
		t.Fatalf("labels: %+v", v)
	}
	for _, k := range []string{"spec", "build", "review"} {
		if len(v.Prompts[k]) != 8 {
			t.Fatalf("prompt hash %s missing: %+v", k, v.Prompts)
		}
	}
	if v.Models["review.claude"] != "opus" || v.Models["spec"] != "sonnet" || v.Router.Route != "gate" || v.HeadSHA == "" || v.BaseSHA == "" {
		t.Fatalf("verdict: %+v", v)
	}
}

func TestCIBabysitAndGateChangesLoop(t *testing.T) {
	en, e := setup(t)
	t.Setenv("FAKE_CI", "fail pass")
	calls := 0
	gate := func(r *store.Run) (bool, string, string, bool) {
		calls++
		if calls == 1 {
			return false, "rename greet", store.Quality, true
		}
		return true, "", store.Deadline, true
	}
	r := run(t, en, gate, 3)[0]
	if r.Status != store.Done || r.BabysitCount != 1 || r.GateRounds != 2 || r.GateFirst != "changes" {
		t.Fatalf("run: %+v", r)
	}
	// One spec, one build, one CI fix, one gate fix, and review only once.
	agents, _ := os.ReadFile(filepath.Join(e.state, "agent_calls.log"))
	if got := strings.Count(string(agents), "\n"); got != 6 {
		t.Fatalf("want 6 agent calls (spec, build, fix, 2 reviews, fix), got %d:\n%s", got, agents)
	}
	if vs, _ := en.Store.Verdicts(); len(vs) != 1 || vs[0].Labels["codex"] != store.Miss || vs[0].BabysitFixes != 1 || vs[0].GateReason != store.Quality {
		t.Fatalf("verdicts: %+v", vs)
	}
	if !strings.Contains(e.ghCalls(), "run view 123 --log-failed") {
		t.Fatal("CI logs not fetched")
	}
}

func TestInvalidJSONRetriesOnce(t *testing.T) {
	en, _ := setup(t)
	t.Setenv("FAKE_INVALID_ONCE", "1")
	if r := run(t, en, gateAlways(true, ""), 1)[0]; r.Status != store.Done {
		t.Fatalf("run: %+v", r)
	}
}

func TestRateLimitPausesThenResumes(t *testing.T) {
	en, _ := setup(t)
	t.Setenv("FAKE_RATE_LIMIT", "codex")
	r := run(t, en, nil, 1)[0]
	if r.Status != store.Paused || r.Station != StBuild || r.ResetAt == nil {
		t.Fatalf("want paused at build with reset time: %+v", r)
	}
	t.Setenv("FAKE_RATE_LIMIT", "")
	en2 := &Engine{Root: en.Root, Cfg: en.Cfg, Store: en.Store, GH: en.GH, Log: io.Discard, Inv: en.Inv}
	r, _ = en2.Open(1)
	Wake(r, en2.Cfg.Factory.MaxCostUSD)
	if err := en2.RunAll(context.Background(), []*store.Run{r}, gateAlways(true, "")); err != nil || r.Status != store.Done {
		t.Fatalf("resume: %+v %v", r, err)
	}
}

func TestBlockedIsSurfaced(t *testing.T) {
	en, _ := setup(t)
	t.Setenv("FAKE_BUILD_STATUS", "blocked")
	r := run(t, en, nil, 1)[0]
	if r.Status != store.Blocked || !strings.Contains(r.Error, "needs a decision") {
		t.Fatalf("run: %+v", r)
	}
}

func TestResumeAtGateFromDisk(t *testing.T) {
	en, _ := setup(t)
	r := run(t, en, nil, 5)[0] // no gate: stops waiting
	if r.Status != store.WaitingGate {
		t.Fatalf("run: %+v", r)
	}
	// A new process: load from disk, answer the gate, finish.
	en2 := &Engine{Root: en.Root, Cfg: en.Cfg, Store: en.Store, GH: en.GH, Log: io.Discard, Inv: en.Inv}
	r2, _ := en2.Open(5)
	if err := en2.RunAll(context.Background(), []*store.Run{r2}, gateAlways(true, "")); err != nil || r2.Status != store.Done {
		t.Fatalf("resume: %+v %v", r2, err)
	}
}

func TestParallelIssuesGetOwnWorktrees(t *testing.T) {
	en, _ := setup(t)
	runs := run(t, en, gateAlways(true, ""), 1, 2, 3)
	seen := map[string]bool{}
	for _, r := range runs {
		if r.Status != store.Done || seen[r.Worktree] {
			t.Fatalf("run: %+v", r)
		}
		seen[r.Worktree] = true
	}
}

func TestReviewersGetOwnWorktreesAtHead(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail=%v", fail), func(t *testing.T) {
			en, e := setup(t)
			en.Cfg.Stations.Review.Workers = append(en.Cfg.Stations.Review.Workers, config.Worker{Worker: "claude"})
			r, err := en.Open(1)
			if err != nil {
				t.Fatal(err)
			}
			if err := en.advance(context.Background(), r, func(r *store.Run) bool { return r.Station == StReview }); err != nil || r.Station != StReview {
				t.Fatalf("before review: %+v %v", r, err)
			}
			// Neither a moved branch nor local build artifacts belong in review.
			_ = os.WriteFile(filepath.Join(r.Worktree, "greet.txt"), []byte("later\n"), 0o644)
			e.git(r.Worktree, "commit", "-qam", "later")
			_ = os.WriteFile(filepath.Join(r.Worktree, "build-only"), []byte("local"), 0o644)
			hook := `set -e
printf '%s\t%s\n' "$PWD" "$(git rev-parse HEAD)" >> "$FAKE_STATE/review_worktrees.log"
test "$(cat greet.txt)" = 'edit 1'
test ! -e build-only
test ! -e review-artifact
echo generated > review-artifact
echo dirty > greet.txt
`
			if fail {
				hook += "echo 'review failed on purpose' >&2; exit 7\n"
			}
			t.Setenv("FAKE_REVIEW_HOOK", hook)
			err = en.Review(context.Background(), r)
			if fail {
				if err == nil || !strings.Contains(err.Error(), "review failed on purpose") {
					t.Fatalf("want reviewer failure: %v", err)
				}
			} else if err != nil || len(r.Reviews) != 3 {
				t.Fatalf("reviews: %+v %v", r.Reviews, err)
			}
			log, err := os.ReadFile(filepath.Join(e.state, "review_worktrees.log"))
			if err != nil {
				t.Fatal(err)
			}
			seen := map[string]bool{}
			for _, line := range strings.Split(strings.TrimSpace(string(log)), "\n") {
				fields := strings.Split(line, "\t")
				if len(fields) != 2 || fields[1] != r.HeadSHA || seen[fields[0]] || filepath.Dir(fields[0]) != en.Inv.TmpDir {
					t.Fatalf("review worktrees:\n%s", log)
				}
				seen[fields[0]] = true
				if _, err := os.Stat(fields[0]); !os.IsNotExist(err) {
					t.Fatalf("worktree was not removed: %s: %v", fields[0], err)
				}
			}
			if len(seen) != 3 {
				t.Fatalf("want 3 distinct review worktrees:\n%s", log)
			}
			if trees, err := gitx.Run(en.Root, "worktree", "list", "--porcelain"); err != nil || strings.Count(trees, "worktree ") != 2 {
				t.Fatalf("review worktrees still registered: %s %v", trees, err)
			}
			if content, _ := os.ReadFile(filepath.Join(r.Worktree, "greet.txt")); string(content) != "later\n" {
				t.Fatalf("review changed the build worktree: %s", content)
			}
		})
	}
}

func TestReviewCancellationRemovesWorktrees(t *testing.T) {
	en, _ := setup(t)
	r, err := en.Open(1)
	if err != nil {
		t.Fatal(err)
	}
	if err := en.advance(context.Background(), r, func(r *store.Run) bool { return r.Station == StReview }); err != nil || r.Station != StReview {
		t.Fatalf("before review: %+v %v", r, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := en.Review(ctx, r); !errors.Is(err, context.Canceled) {
		t.Fatalf("want cancellation: %v", err)
	}
	entries, err := os.ReadDir(en.Inv.TmpDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), "-worktree-") {
			t.Fatalf("cancelled review left worktree %s", entry.Name())
		}
	}
	if trees, err := gitx.Run(en.Root, "worktree", "list", "--porcelain"); err != nil || strings.Count(trees, "worktree ") != 2 {
		t.Fatalf("cancelled review left a registration: %s %v", trees, err)
	}
}

func TestConflictWithBaseGoesToFixer(t *testing.T) {
	en, e := setup(t)
	// Another PR lands on main, touching the same file, while we build.
	origin, _ := exec.Command("git", "-C", e.root, "remote", "get-url", "origin").Output()
	other := t.TempDir()
	t.Setenv("FAKE_BUILD_HOOK", fmt.Sprintf("git clone -q %s %s && cd %s && echo 'from main' > greet.txt && git add -A && git commit -qm other && git push -q origin HEAD:main",
		strings.TrimSpace(string(origin)), other, other))
	t.Setenv("FAKE_MERGEABLE", "CONFLICTING MERGEABLE")

	r := run(t, en, gateAlways(true, ""), 4)[0]
	if r.Status != store.Done || r.BabysitCount != 1 {
		t.Fatalf("run: %+v", r)
	}
	if parents, _ := exec.Command("git", "-C", e.root, "log", "-1", "--format=%P", r.HeadSHA).Output(); len(strings.Fields(string(parents))) != 2 {
		t.Fatalf("head %s is not a merge commit", r.HeadSHA)
	}
	agents, _ := os.ReadFile(filepath.Join(e.state, "agent_calls.log"))
	if strings.Count(string(agents), "codex") != 3 { // build, conflict fix, review
		t.Fatalf("agent calls:\n%s", agents)
	}
}

func TestQuestionsAskedOnceUpFrontForAllIssues(t *testing.T) {
	en, e := setup(t)
	t.Setenv("FAKE_SPEC_QUESTIONS", "1")
	t.Setenv("FAKE_EXPECT_IN_BUILD", "tabs, always")
	calls := 0
	en.Answer = func(runs []*store.Run) bool {
		calls++
		agents, _ := os.ReadFile(filepath.Join(e.state, "agent_calls.log"))
		if len(runs) != 2 || strings.Count(string(agents), "\n") != 2 {
			t.Errorf("want both specs and nothing else before asking; runs=%d calls:\n%s", len(runs), agents)
		}
		for _, r := range runs {
			for _, i := range r.Spec.Unanswered() {
				r.Spec.Questions[i].Answer, r.Spec.Questions[i].AnsweredBy = "tabs, always", "you"
			}
		}
		return true
	}
	for _, r := range run(t, en, gateAlways(true, ""), 1, 2) {
		if r.Status != store.Done || r.Spec.Questions[0].AnsweredBy != "you" {
			t.Fatalf("run: %+v", r)
		}
	}
	if calls != 1 {
		t.Fatalf("want one batch of questions, got %d", calls)
	}
	if vs, _ := en.Store.Verdicts(); vs[0].Spec.Questions[0].Answer != "tabs, always" {
		t.Fatalf("answer not in verdict spec: %+v", vs[0].Spec)
	}
}

func TestAutoAnswerTakesSuggestions(t *testing.T) {
	en, _ := setup(t)
	t.Setenv("FAKE_SPEC_QUESTIONS", "1")
	t.Setenv("FAKE_EXPECT_IN_BUILD", "spaces")
	en.AutoAnswer = true
	en.Answer = func([]*store.Run) bool { t.Fatal("must not ask with --yes"); return false }
	r := run(t, en, gateAlways(true, ""), 1)[0]
	if r.Status != store.Done || r.Spec.Questions[0].AnsweredBy != "suggested" {
		t.Fatalf("run: %+v", r)
	}
}

func TestUnansweredQuestionsParkTheRun(t *testing.T) {
	en, _ := setup(t)
	t.Setenv("FAKE_SPEC_QUESTIONS", "1")
	en.Answer = func([]*store.Run) bool { return false } // human walked off
	r := run(t, en, nil, 1)[0]
	if r.Status != store.WaitingAnswers || r.Station != StAsk {
		t.Fatalf("run: %+v", r)
	}
	Wake(r, en.Cfg.Factory.MaxCostUSD)
	en.Answer = func(runs []*store.Run) bool {
		runs[0].Spec.Questions[0].Answer, runs[0].Spec.Questions[0].AnsweredBy = "spaces", "you"
		return true
	}
	if err := en.RunAll(context.Background(), []*store.Run{r}, gateAlways(true, "")); err != nil || r.Status != store.Done {
		t.Fatalf("resume: %+v %v", r, err)
	}
}

func TestUsageIsRecordedPerStation(t *testing.T) {
	en, _ := setup(t)
	r := run(t, en, gateAlways(true, ""), 1)[0]
	// claude: $0.01 and 1300 tokens per call; codex: 2300 tokens, no price.
	if u := r.Usage["spec"]; u.Calls != 1 || u.CostUSD != 0.01 || u.Tokens() != 1300 || u.UnpricedTokens != 0 {
		t.Fatalf("spec: %+v", u)
	}
	if u := r.Usage["build"]; u.Calls != 1 || u.CostUSD != 0 || u.UnpricedTokens != 2300 || u.CachedInput != 500 {
		t.Fatalf("build: %+v", u)
	}
	if _, ok := r.Usage["review.codex"]; !ok {
		t.Fatalf("usage keys: %v", r.Usage)
	}
	if got := store.TotalUsage(r.Usage).Short(); got != "$0.02 + 5k unpriced tok" {
		t.Fatalf("total: %q", got)
	}
	vs, _ := en.Store.Verdicts()
	if len(vs[0].Usage) != 4 {
		t.Fatalf("verdict usage: %v", vs[0].Usage)
	}
}

func TestPricingGivesCodexADollarFigure(t *testing.T) {
	en, _ := setup(t)
	en.Cfg.Pricing = map[string]config.Price{"codex": {Input: 1, CachedInput: 0.1, Output: 10}}
	r := run(t, en, gateAlways(true, ""), 1)[0]
	// 1500 uncached * $1/M + 500 cached * $0.1/M + 300 out * $10/M = $0.00455
	if u := r.Usage["build"]; u.UnpricedTokens != 0 || u.CostUSD < 0.004549 || u.CostUSD > 0.004551 {
		t.Fatalf("build: %+v", u)
	}
}

func TestCopilotStaffsEveryStation(t *testing.T) {
	en, _ := setup(t)
	cp := config.Worker{Worker: "copilot"}
	en.Cfg.Stations.Spec.Worker, en.Cfg.Stations.Build.Worker, en.Cfg.Stations.Fix.Worker = cp, cp, cp
	en.Cfg.Stations.Review.Workers = []config.Worker{cp}
	r := run(t, en, gateAlways(true, ""), 1)[0]
	if r.Status != store.Done {
		t.Fatalf("status %s", r.Status)
	}
	if u := r.Usage["build"]; u.Calls != 1 || u.UnpricedTokens != 1600 {
		t.Fatalf("build usage: %+v", u)
	}
}

func TestBudgetAllowsUncappedUnpricedAndExactCost(t *testing.T) {
	for _, name := range []string{"uncapped", "unpriced", "exact"} {
		t.Run(name, func(t *testing.T) {
			en, _ := setup(t)
			switch name {
			case "uncapped":
				en.Cfg.Pricing = map[string]config.Price{"codex": {Input: 1000}}
			case "unpriced":
				cfg := config.Default([]string{"codex"})
				cfg.Factory.MaxCostUSD = 0.001
				en.Cfg = &cfg
			case "exact":
				en.Cfg.Factory.MaxCostUSD = 0.01
				en.Cfg.Stations.Review.Workers = []config.Worker{{Worker: "codex"}}
			}
			r := run(t, en, gateAlways(true, ""), 1)[0]
			if r.Status != store.Done {
				t.Fatalf("run: %+v", r)
			}
			if u := store.TotalUsage(r.Usage); name == "unpriced" && (u.CostUSD != 0 || u.UnpricedTokens == 0) {
				t.Fatalf("unpriced usage: %+v", u)
			}
		})
	}
}

func TestBudgetBlocksThenResumeAddsAllowance(t *testing.T) {
	en, e := setup(t)
	en.Cfg.Factory.MaxCostUSD = 1
	en.Cfg.Pricing = map[string]config.Price{"codex": {Input: 1000}}
	en.Cfg.Stations.Review.Workers = []config.Worker{{Worker: "claude"}}
	r := run(t, en, nil, 1)[0]
	if r.Status != store.Blocked || r.Station != StPR || r.Error != "blocked: budget: spent $1.51 of $1.00 cap" {
		t.Fatalf("budget stop: %+v", r)
	}
	if u := store.TotalUsage(r.Usage); u.Calls != 2 || r.Build == nil || strings.Contains(e.ghCalls(), "pr create") {
		t.Fatalf("must save the build and stop before pushing: %+v\n%s", r, e.ghCalls())
	}

	// Restarting or running again does not grant another allowance.
	en2 := &Engine{Root: en.Root, Cfg: en.Cfg, Store: en.Store, GH: en.GH, Log: io.Discard, Inv: en.Inv}
	r, err := en2.Open(1)
	if err != nil {
		t.Fatal(err)
	}
	Wake(r, 0)
	if err := en2.Advance(context.Background(), r); err != nil || r.Status != store.Blocked || store.TotalUsage(r.Usage).Calls != 2 {
		t.Fatalf("restart: %+v %v", r, err)
	}
	Wake(r, en2.Cfg.Factory.MaxCostUSD)
	if err := en2.Store.Save(r); err != nil {
		t.Fatal(err)
	}
	r, err = en2.Open(1)
	if err != nil || r.CostAllowanceUSD != 2 || r.Status != store.Running || r.Error != "" {
		t.Fatalf("saved allowance: %+v %v", r, err)
	}
	if err := en2.RunAll(context.Background(), []*store.Run{r}, gateAlways(true, "")); err != nil || r.Status != store.Done {
		t.Fatalf("resume: %+v %v", r, err)
	}
	agents, err := os.ReadFile(filepath.Join(e.state, "agent_calls.log"))
	if err != nil || strings.Count(string(agents), "\n") != 3 || r.Usage[StBuild].Calls != 1 {
		t.Fatalf("must continue without rebuilding: %s %v", agents, err)
	}
}

func TestBudgetStopsCIFixLoop(t *testing.T) {
	en, e := setup(t)
	en.Cfg.Factory.MaxCostUSD = 2
	en.Cfg.Pricing = map[string]config.Price{"codex": {Input: 1000}}
	t.Setenv("FAKE_CI", "fail fail pass")
	r := run(t, en, nil, 1)[0]
	if r.Status != store.Blocked || r.Station != StPR || r.Error != "blocked: budget: spent $3.01 of $2.00 cap" || r.BabysitCount != 1 {
		t.Fatalf("CI budget stop: %+v", r)
	}
	agents, err := os.ReadFile(filepath.Join(e.state, "agent_calls.log"))
	if err != nil || strings.Count(string(agents), "\n") != 3 || r.Usage[StFix].Calls != 1 {
		t.Fatalf("unexpected calls after fix: %s %v", agents, err)
	}
}

func TestBudgetStopsBeforeJSONRetry(t *testing.T) {
	en, e := setup(t)
	en.Cfg.Factory.MaxCostUSD = 0.005
	t.Setenv("FAKE_INVALID_ONCE", "1")
	r := run(t, en, nil, 1)[0]
	if r.Status != store.Blocked || r.Station != StSpec || !strings.Contains(r.Error, "budget: spent") || r.Usage[StSpec].Calls != 1 || r.Usage[StSpec].CostUSD != 0.01 {
		t.Fatalf("retry budget stop: %+v", r)
	}
	agents, err := os.ReadFile(filepath.Join(e.state, "agent_calls.log"))
	if err != nil || strings.Count(string(agents), "\n") != 1 {
		t.Fatalf("must not retry after exceeding cap: %s %v", agents, err)
	}
}

func TestWakeOnlyGrantsBudgetStops(t *testing.T) {
	for _, note := range []string{"blocked: needs a decision", "blocked: budget: spent $3.01 of $2.00 cap"} {
		r := &store.Run{Status: store.Blocked, Error: note, CostAllowanceUSD: 2}
		Wake(r, 2)
		want := 2.0
		if strings.Contains(note, "budget:") {
			want = 4
		}
		if r.Status != store.Running || r.Error != "" || r.CostAllowanceUSD != want {
			t.Fatalf("wake: %+v", r)
		}
		Wake(r, 2)
		if r.CostAllowanceUSD != want {
			t.Fatalf("wake granted twice: %+v", r)
		}
	}
}

func TestBudgetLetsParallelReviewersFinish(t *testing.T) {
	en, _ := setup(t)
	en.Cfg.Factory.MaxCostUSD = 0.02
	en.Cfg.Stations.Review.Workers = []config.Worker{{Worker: "claude"}, {Worker: "claude"}}
	r, err := en.Open(1)
	if err != nil {
		t.Fatal(err)
	}
	if err := en.advance(context.Background(), r, func(r *store.Run) bool { return r.Station == StReview }); err != nil {
		t.Fatal(err)
	}

	// Hold both reviewers until both calls are in flight.
	started, release := make(chan struct{}, 2), make(chan struct{})
	base := en.Inv.Runner
	en.Inv.Runner = runFunc(func(ctx context.Context, j runner.Job) (runner.Result, error) {
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return runner.Result{}, ctx.Err()
		}
		return base.Run(ctx, j)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- en.Advance(ctx, r) }()
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("reviewers did not start in parallel")
		}
	}
	close(release)
	if err := <-done; err != nil || r.Status != store.Blocked || r.Station != StRoute || len(r.Reviews) != 2 || store.TotalUsage(r.Usage).Calls != 4 {
		t.Fatalf("parallel budget stop: %+v %v", r, err)
	}
	r, err = en.Open(1)
	if err != nil || len(r.Reviews) != 2 || r.CostAllowanceUSD != 0.02 {
		t.Fatalf("saved reviews: %+v %v", r, err)
	}
	Wake(r, en.Cfg.Factory.MaxCostUSD)
	en.Inv.Runner = base
	if err := en.RunAll(context.Background(), []*store.Run{r}, gateAlways(true, "")); err != nil || r.Status != store.Done || store.TotalUsage(r.Usage).Calls != 4 {
		t.Fatalf("resume must keep completed reviews: %+v %v", r, err)
	}
}

func TestBudgetResumeKeepsPartialReviews(t *testing.T) {
	en, _ := setup(t)
	en.Cfg.Factory.MaxCostUSD = 1
	en.Cfg.Stations.Review.Workers = []config.Worker{{Worker: "claude"}, {Worker: "claude"}}
	r, err := en.Open(1)
	if err != nil {
		t.Fatal(err)
	}
	if err := en.advance(context.Background(), r, func(r *store.Run) bool { return r.Station == StReview }); err != nil {
		t.Fatal(err)
	}
	// A previous reviewer finished; the other stopped before its JSON retry.
	r.Reviews = map[string]store.Review{"claude": {Verdict: "approve", Summary: "saved review"}}
	r.Usage["review.claude"] = store.Usage{Calls: 1, CostUSD: 1.5}
	r.Status, r.Error = store.Blocked, "blocked: budget: spent $1.51 of $1.00 cap"
	if err := en.Store.Save(r); err != nil {
		t.Fatal(err)
	}
	r, err = en.Open(1)
	if err != nil {
		t.Fatal(err)
	}
	Wake(r, en.Cfg.Factory.MaxCostUSD)
	if err := en.RunAll(context.Background(), []*store.Run{r}, gateAlways(true, "")); err != nil || r.Status != store.Done {
		t.Fatalf("resume: %+v %v", r, err)
	}
	if r.Reviews["claude"].Summary != "saved review" || r.Usage["review.claude"].Calls != 1 || r.Usage["review.claude-2"].Calls != 1 {
		t.Fatalf("completed reviewer must not run again: %+v", r)
	}
}
