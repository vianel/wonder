package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultSingleWorker(t *testing.T) {
	c := Default([]string{"claude"})
	if c.Stations.Build.Worker.Worker != "claude" || len(c.Stations.Review.Workers) != 1 {
		t.Fatalf("claude-only config uses codex: %+v", c.Stations)
	}
	c = Default([]string{"codex"})
	if c.Stations.Spec.Worker.Worker != "codex" || c.Stations.Review.Workers[0].Worker != "codex" {
		t.Fatalf("codex-only config uses claude: %+v", c.Stations)
	}
	c = Default([]string{"copilot"})
	if c.Stations.Build.Worker.Worker != "copilot" || c.Stations.Spec.Worker.Worker != "copilot" || c.Stations.Review.Workers[0].Worker != "copilot" {
		t.Fatalf("copilot-only config uses another worker: %+v", c.Stations)
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	write := func(s string) {
		if err := os.WriteFile(filepath.Join(dir, File), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("[router]\nmax_diff_lines = 50\n[[stations.review.workers]]\nworker = \"claude\"\n")
	c, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if c.Router.MaxDiffLines != 50 || c.Factory.MaxPanes != 3 || len(c.Stations.Review.Workers) != 1 {
		t.Fatalf("bad merge: %+v", c)
	}
	write("[stations.build]\nworker = \"gemini\"\n[[stations.review.workers]]\nworker = \"claude\"\n")
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "gemini") {
		t.Fatalf("want unknown worker error, got %v", err)
	}
	write("[pricing.codex]\ninput = 1.25\noutput = 10\n[[stations.review.workers]]\nworker = \"claude\"\n")
	if c, err := Load(dir); err != nil || c.Pricing["codex"].Output != 10 {
		t.Fatalf("pricing: %+v %v", c, err)
	}
	write("[pricing.gemini]\ninput = 1\n[[stations.review.workers]]\nworker = \"claude\"\n")
	if _, err := Load(dir); err == nil {
		t.Fatal("want unknown pricing worker error")
	}
	write("[factory]\nmax_pane = 2\n")
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "unknown keys") {
		t.Fatalf("want unknown key error, got %v", err)
	}
}

func TestPromptFallsBackToEmbedded(t *testing.T) {
	p, err := Prompt(t.TempDir(), ".wonder/prompts/spec.md")
	if err != nil || !strings.Contains(p, "spec") {
		t.Fatalf("got %q, %v", p, err)
	}
}

func TestMaxCostUSD(t *testing.T) {
	if got := Default([]string{"claude"}).Factory.MaxCostUSD; got != 0 {
		t.Fatalf("default cap: %v", got)
	}
	for _, value := range []string{"0", "1.5", "-1", "nan", "inf"} {
		t.Run(value, func(t *testing.T) {
			dir := t.TempDir()
			text := "[factory]\nmax_cost_usd = " + value + "\n[[stations.review.workers]]\nworker = \"claude\"\n"
			if err := os.WriteFile(filepath.Join(dir, File), []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
			c, err := Load(dir)
			if value == "-1" || value == "nan" || value == "inf" {
				if err == nil || !strings.Contains(err.Error(), "factory.max_cost_usd must be >= 0") {
					t.Fatalf("want cap validation error, got %v", err)
				}
			} else if err != nil || (value == "1.5" && c.Factory.MaxCostUSD != 1.5) {
				t.Fatalf("cap: %+v %v", c, err)
			}
		})
	}
}
