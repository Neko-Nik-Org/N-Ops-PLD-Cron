// Command hibp-fetch downloads the HIBP Pwned Passwords dataset into the
// sha1t48 format (6 bytes/hash, one file per 5-hex prefix, ~13 GB total) and
// atomically replaces the previous dataset.
//
// Two modes:
//   - one-shot (default): run once; skip if the dataset is younger than -min-age.
//   - scheduler (-every and/or -at, or HIBP_EVERY / HIBP_AT env): stay running
//     and refresh on that schedule. This is the Docker mode.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Neko-Nik-Org/N-Ops-PLD-Cron/internal/fetch"
	"github.com/Neko-Nik-Org/N-Ops-PLD-Cron/internal/sha1t48"
	"github.com/Neko-Nik-Org/N-Ops-PLD-Cron/internal/store"
)

type options struct {
	dataDir     string
	workers     int
	minAge      time.Duration
	keep        int
	force       bool
	dryRun      bool
	maxMB       int64
	from        string
	limit       int
	timeout     time.Duration
	retries     int
	minRatio    float64
	stagingTTL  time.Duration
	userAgent   string
	progressInt time.Duration

	every    time.Duration // scheduler: interval ("5d", "12h")
	at       []clock       // scheduler: times of day ("03:00,15:30")
	retryInt time.Duration // scheduler: wait after a failed run
}

func main() {
	var o options
	flag.StringVar(&o.dataDir, "data-dir", envOr("HIBP_DATA_DIR", "/var/lib/hibp"), "dataset root (API reads <data-dir>/current) [env HIBP_DATA_DIR]")
	flag.IntVar(&o.workers, "workers", envInt("HIBP_WORKERS", 64), "concurrent downloads [env HIBP_WORKERS]")
	flag.DurationVar(&o.minAge, "min-age", 120*time.Hour, "skip run if current full dataset is younger than this")
	flag.IntVar(&o.keep, "keep", envInt("HIBP_KEEP", 2), "full releases to keep (current + rollback) [env HIBP_KEEP]")
	flag.BoolVar(&o.force, "force", false, "run even if the current dataset is younger than -min-age")
	flag.BoolVar(&o.dryRun, "dry-run", envOr("HIBP_DRY_RUN", "") == "true", "download a subset only (default 100 MB); marks release partial")
	flag.Int64Var(&o.maxMB, "max-download-mb", int64(envInt("HIBP_MAX_DOWNLOAD_MB", 0)), "dry-run: stop after this many MB on the wire (default 100)")
	flag.StringVar(&o.from, "from", "00000", "dry-run: first prefix to download")
	flag.IntVar(&o.limit, "limit", 0, "dry-run: max number of prefixes (0 = until byte budget)")
	flag.DurationVar(&o.timeout, "timeout", 60*time.Second, "per-request timeout")
	flag.IntVar(&o.retries, "retries", 10, "retries per prefix after the first attempt")
	flag.Float64Var(&o.minRatio, "min-ratio", 0.95, "refuse to publish if records < ratio * previous release")
	flag.DurationVar(&o.stagingTTL, "staging-ttl", 24*time.Hour, "resume an interrupted build only if younger than this")
	flag.StringVar(&o.userAgent, "user-agent", "hibp-fetch-go/1.0", "HTTP User-Agent")
	flag.DurationVar(&o.progressInt, "progress", 10*time.Second, "progress log interval")
	everyStr := flag.String("every", envOr("HIBP_EVERY", ""), "scheduler: refresh interval, e.g. 5d, 1w, 12h, 1d12h [env HIBP_EVERY]")
	atStr := flag.String("at", envOr("HIBP_AT", ""), "scheduler: time(s) of day, e.g. 03:00 or 03:00,15:30 (TZ env) [env HIBP_AT]")
	flag.DurationVar(&o.retryInt, "retry-interval", 1*time.Hour, "scheduler: wait this long after a failed run")
	health := flag.Bool("healthcheck", false, "check the running scheduler (for Docker HEALTHCHECK); exit 0 healthy, 1 unhealthy")
	staleStr := flag.String("health-stale-after", envOr("HIBP_HEALTH_STALE_AFTER", ""), "healthcheck: unhealthy if dataset older than this (default 2 x every) [env HIBP_HEALTH_STALE_AFTER]")
	flag.Parse()

	var err error
	if o.every, err = parseEvery(*everyStr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if o.at, err = parseAt(*atStr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	if *health {
		stale, err := parseEvery(*staleStr)
		if err == nil {
			err = healthcheck(o, stale)
		}
		if err != nil {
			fmt.Println("unhealthy:", err)
			os.Exit(1)
		}
		return
	}

	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if o.every > 0 || len(o.at) > 0 {
		if err := scheduler(ctx, o); err != nil {
			slog.Error("scheduler stopped", "err", err)
			os.Exit(1)
		}
		return
	}
	if err := run(ctx, o); err != nil {
		slog.Error("run failed", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, o options) error {
	start := time.Now()

	from, err := sha1t48.ParsePrefix(o.from)
	if err != nil {
		return err
	}
	if !o.dryRun && (from != 0 || o.limit != 0 || o.maxMB != 0) {
		return errors.New("-from, -limit and -max-download-mb require -dry-run (a full run must cover all prefixes)")
	}
	if o.dryRun && o.maxMB == 0 && o.limit == 0 {
		o.maxMB = 100
	}
	if o.workers < 1 {
		return errors.New("-workers must be >= 1")
	}

	root, err := filepath.Abs(o.dataDir)
	if err != nil {
		return err
	}
	l := store.Layout{Root: root}
	if err := os.MkdirAll(l.Releases(), 0o755); err != nil {
		return err
	}
	unlock, err := store.Lock(l.LockPath())
	if err != nil {
		return err
	}
	defer unlock()

	// 1. Is a run due?
	prevDir, prevM, havePrev, err := l.CurrentRelease()
	if err != nil {
		slog.Warn("ignoring unreadable current release", "err", err)
		havePrev = false
	}
	if havePrev && !prevM.Partial && !o.dryRun && !o.force {
		if age := time.Since(prevM.CreatedAt); age < o.minAge {
			slog.Info("dataset is fresh; nothing to do", "age", age.Round(time.Minute), "min_age", o.minAge)
			return nil
		}
	}

	// 2. Previous release's ETags enable 304 + hard-link reuse.
	prevETags := make([]string, sha1t48.NumPrefixes)
	if havePrev {
		if prevETags, err = store.LoadETags(prevDir); err != nil {
			return err
		}
	}

	// 3. Staging (resumes an interrupted build of the same kind).
	st, resumed, err := l.OpenStaging(o.dryRun, from, o.stagingTTL)
	if err != nil {
		return err
	}
	end := uint32(sha1t48.NumPrefixes)
	if o.limit > 0 {
		end = min(end, from+uint32(o.limit))
	}
	var todo []uint32
	for p := from; p < end; p++ {
		if !st.Done[p] {
			todo = append(todo, p)
		}
	}
	slog.Info("starting",
		"data_dir", root, "dry_run", o.dryRun, "resumed", resumed,
		"prefix_range", fmt.Sprintf("%05X-%05X", from, end-1),
		"todo", len(todo), "workers", o.workers, "budget_mb", o.maxMB)

	// 4. Download.
	client := fetch.New(fetch.Config{
		UserAgent: o.userAgent, Workers: o.workers, Timeout: o.timeout, MaxRetries: o.retries,
	})
	var downloaded, reused atomic.Int64
	budget := o.maxMB << 20

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	jobs := make(chan uint32)
	go func() {
		defer close(jobs)
		for _, p := range todo {
			if budget > 0 && client.WireBytes() >= budget {
				return
			}
			select {
			case jobs <- p:
			case <-ctx.Done():
				return
			}
		}
	}()

	worker := func() {
		for p := range jobs {
			wasReused, err := processPrefix(ctx, client, st, p, prevDir, prevETags[p])
			if err != nil {
				cancel(err)
				return
			}
			if wasReused {
				reused.Add(1)
			} else {
				downloaded.Add(1)
			}
		}
	}
	var wg sync.WaitGroup
	for range o.workers {
		wg.Go(worker)
	}

	done := make(chan struct{})
	go progress(done, o.progressInt, start, int64(len(todo)), &downloaded, &reused, client)
	wg.Wait()
	close(done)

	if err := context.Cause(ctx); err != nil {
		st.Close()
		return fmt.Errorf("download aborted (staging kept for resume): %w", err)
	}

	// 5. Validate, finalize, swap.
	m := &store.Manifest{
		Version:         1,
		StartedAt:       start.UTC(),
		CreatedAt:       time.Now().UTC(),
		Partial:         o.dryRun,
		FromPrefix:      sha1t48.PrefixHex(from),
		DownloadedBytes: client.WireBytes(),
		Downloaded:      int(downloaded.Load()),
		Reused:          int(reused.Load()),
		DurationSec:     time.Since(start).Seconds(),
	}
	var prev *store.Manifest
	if havePrev {
		prev = &prevM
	}
	releaseDir, err := l.Finalize(st, m, prev, o.minRatio)
	if err != nil {
		return err
	}

	// A dry run must never replace a real dataset.
	if o.dryRun && havePrev && !prevM.Partial {
		slog.Warn("dry run: current points at a full dataset; NOT swapping", "release", releaseDir)
	} else {
		if err := l.Activate(releaseDir); err != nil {
			return fmt.Errorf("activate: %w", err)
		}
		slog.Info("activated new release", "current", l.Current(), "release", releaseDir)
	}

	removed, err := l.Cleanup(o.keep)
	if err != nil {
		slog.Warn("cleanup failed", "err", err)
	}
	slog.Info("done",
		"prefixes", m.Prefixes, "records", m.Records,
		"data_mb", fmt.Sprintf("%.1f", float64(m.DataBytes)/(1<<20)),
		"downloaded_mb", fmt.Sprintf("%.1f", float64(m.DownloadedBytes)/(1<<20)),
		"downloaded", m.Downloaded, "reused_304", m.Reused,
		"took", time.Since(start).Round(time.Second), "removed_releases", removed)
	return nil
}

// processPrefix fetches one prefix. With a previous ETag it sends
// If-None-Match; on 304 the old file is hard-linked (reused=true).
func processPrefix(ctx context.Context, c *fetch.Client, st *store.Staging, p uint32, prevDir, etag string) (reused bool, err error) {
	if etag != "" {
		res, err := c.Range(ctx, p, etag)
		if err != nil {
			return false, err
		}
		if !res.NotModified {
			return false, writeRange(st, p, res)
		}
		if err := st.Reuse(p, prevDir, etag); err == nil {
			return true, nil
		} else {
			slog.Warn("reuse failed; downloading", "prefix", sha1t48.PrefixHex(p), "err", err)
		}
	}
	res, err := c.Range(ctx, p, "")
	if err != nil {
		return false, err
	}
	return false, writeRange(st, p, res)
}

func writeRange(st *store.Staging, p uint32, res fetch.Result) error {
	data, err := sha1t48.ParseRange(p, res.Body)
	if err != nil {
		return err
	}
	return st.Write(p, data, res.ETag)
}

func progress(done <-chan struct{}, every time.Duration, start time.Time, total int64,
	downloaded, reused *atomic.Int64, c *fetch.Client) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			n := downloaded.Load() + reused.Load()
			el := time.Since(start)
			rate := float64(n) / el.Seconds()
			eta := "?"
			if rate > 0 {
				eta = (time.Duration(float64(total-n)/rate) * time.Second).Round(time.Second).String()
			}
			slog.Info("progress",
				"done", n, "total", total,
				"pct", fmt.Sprintf("%.1f", 100*float64(n)/float64(max(total, 1))),
				"reused_304", reused.Load(),
				"wire_mb", fmt.Sprintf("%.1f", float64(c.WireBytes())/(1<<20)),
				"prefix_per_s", fmt.Sprintf("%.0f", rate), "eta_if_all", eta)
		}
	}
}
