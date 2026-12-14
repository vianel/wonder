package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"github.com/vianel/wonder/internal/gate"
	"github.com/vianel/wonder/internal/gitx"
	"github.com/vianel/wonder/internal/pipeline"
	"github.com/vianel/wonder/internal/store"
)

func reviewCmd() *cobra.Command {
	var comment bool
	c := &cobra.Command{
		Use:   "review <pr>",
		Short: "Send an open PR through Quality Control (number or URL)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := load()
			if err != nil {
				return err
			}
			ctx, stop := signalCtx()
			defer stop()
			return a.review(ctx, args[0], comment, cmd.OutOrStdout())
		},
	}
	c.Flags().BoolVar(&comment, "comment", false, "post one PR comment with the verdicts and findings")
	return c
}

func (a *app) review(ctx context.Context, ref string, comment bool, out io.Writer) (err error) {
	pr, err := a.gh.PullRequest(ref)
	if err != nil {
		return err
	}
	if pr.State != "OPEN" {
		return fmt.Errorf("PR #%d is not open", pr.Number)
	}
	repo, _, ok := strings.Cut(pr.URL, "/pull/")
	if !ok {
		return fmt.Errorf("unexpected PR URL %q", pr.URL)
	}
	if _, err := gitx.Run(a.root, "fetch", "--no-tags", repo, pr.BaseRefOid, pr.HeadRefOid); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "wonder-review-*")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(tmp)) }()
	wt := filepath.Join(tmp, "worktree")
	if err := gitx.WorktreeAddDetached(a.root, wt, pr.HeadRefOid); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, gitx.WorktreeRemove(a.root, wt)) }()
	base, err := gitx.Run(wt, "merge-base", pr.BaseRefOid, pr.HeadRefOid)
	if err != nil {
		return err
	}
	r := &store.Run{Issue: pr.Number, PR: pr.Number, Title: pr.Title, Body: pr.Body,
		Station: pipeline.StReview, Worktree: wt, BaseSHA: base, HeadSHA: pr.HeadRefOid}
	defer func() {
		u := store.TotalUsage(r.Usage)
		fmt.Fprintf(out, "Spent %s in %s of agent time.\n", u.Short(), pipeline.Minutes(u.Seconds))
	}()
	e := a.engine()
	e.Log, e.Inv.TmpDir = io.Discard, filepath.Join(tmp, "jobs")
	fmt.Fprintf(out, "🔍 Quality Control · PR #%d: %s\n", pr.Number, pr.Title)
	if err := e.Review(ctx, r); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	fmt.Fprint(out, gate.Reviewers(r.Reviews, 100))
	if comment {
		return a.gh.Comment(pr.URL, reviewComment(r))
	}
	return nil
}

func reviewComment(r *store.Run) string {
	var b strings.Builder
	b.WriteString("🔍 **Quality Control**\n\n")
	names := make([]string, 0, len(r.Reviews))
	for n := range r.Reviews {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		rv := r.Reviews[n]
		fmt.Fprintf(&b, "- **%s**: %s — %s\n", n, rv.Verdict, rv.Summary)
	}
	for i, it := range gate.Findings(r) {
		if i == 0 {
			b.WriteString("\n**Findings**\n\n")
		}
		fmt.Fprintf(&b, "%d. [%s] %s — %s (%s)\n", i+1, it.Severity, it.Area, it.Issue, strings.Join(it.By, ", "))
	}
	return b.String()
}
