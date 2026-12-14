package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"github.com/vianel/wonder/internal/store"
)

func watchCmd() *cobra.Command {
	var label string
	var interval time.Duration
	c := &cobra.Command{
		Use:   "watch",
		Short: "Keep the factory running for new labelled open issues",
		Long: "Poll immediately, then at each interval. Only issues with no saved run enter the factory.\n" +
			"Spec questions wait for `wonder resume`; the golden ticket waits for `wonder gate`.\n" +
			"Press Ctrl+C to stop polling and save in-flight runs.",
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if interval <= 0 {
				return errors.New("--interval must be positive")
			}
			if strings.TrimSpace(label) == "" {
				return errors.New("--label must not be empty")
			}
			a, err := load()
			if err != nil {
				return err
			}
			ctx, stop := signalCtx()
			defer stop()
			err = watch(ctx, a, label, interval)
			if ctx.Err() != nil {
				fmt.Println("\ninterrupted; state saved. Continue with `wonder resume <issue>`.")
			}
			return err
		},
	}
	c.Flags().StringVar(&label, "label", "wonder", "issue label to watch in the current repository")
	c.Flags().DurationVar(&interval, "interval", 5*time.Minute, "time between polls (e.g. 30s or 5m)")
	return c
}

func watchIssues(a *app, label string) ([]int, error) {
	is, err := a.gh.OpenIssues(label)
	if err != nil {
		return nil, err
	}
	var nums []int
	for _, i := range is {
		if _, err := a.store.Load(i.Number); errors.Is(err, fs.ErrNotExist) {
			nums = append(nums, i.Number)
		} else if err != nil {
			return nil, fmt.Errorf("#%d: %w", i.Number, err)
		}
	}
	return nums, nil
}

func watch(ctx context.Context, a *app, label string, interval time.Duration) error {
	e := a.engine()
	cfg := *a.cfg
	cfg.Router.AllowAuto = false // Watch always leaves the golden ticket to a human.
	e.Cfg = &cfg
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		nums, err := watchIssues(a, label)
		if err != nil {
			fmt.Fprintf(os.Stderr, "watch: %v\n", err)
		} else if len(nums) > 0 && ctx.Err() == nil {
			runs, err := openRuns(e, nums)
			if err != nil {
				return err
			}
			fmt.Printf("🎩 picked up issues %v\n", nums)
			for _, r := range runs {
				wg.Add(1)
				go func(r *store.Run) {
					defer wg.Done()
					if err := e.RunAll(ctx, []*store.Run{r}, nil); err != nil && ctx.Err() == nil {
						fmt.Fprintf(os.Stderr, "watch #%d: %v\n", r.Issue, err)
					}
					summary([]*store.Run{r})
				}(r)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
	return nil
}
