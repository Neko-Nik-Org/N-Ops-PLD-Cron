package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // lets TZ=Asia/Kolkata work in a scratch/distroless image

	"github.com/Neko-Nik-Org/N-Ops-PLD-Cron/internal/store"
)

// atGrace lets "-every 5d -at 03:00" fire on day 5 at 03:00 even though the
// previous run started a little after 03:00.
const atGrace = time.Hour

// maxSleep: wake at least this often to re-check (clock jumps, host suspend).
const maxSleep = 30 * time.Minute

type clock struct{ h, m int }

func (c clock) String() string { return fmt.Sprintf("%02d:%02d", c.h, c.m) }

// parseEvery extends time.ParseDuration with d (day) and w (week) units:
// "5d", "1w", "1d12h", "36h", "90m".
func parseEvery(s string) (time.Duration, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" || s == "0" {
		return 0, nil
	}
	var total time.Duration
	rest := s
	for rest != "" {
		i := 0
		for i < len(rest) && (rest[i] >= '0' && rest[i] <= '9' || rest[i] == '.') {
			i++
		}
		j := i
		for j < len(rest) && (rest[j] < '0' || rest[j] > '9') && rest[j] != '.' {
			j++
		}
		if i == 0 || j == i {
			return 0, fmt.Errorf("invalid interval %q (examples: 5d, 1w, 12h, 1d12h)", s)
		}
		num, unit := rest[:i], rest[i:j]
		rest = rest[j:]
		var mult time.Duration
		switch unit {
		case "d":
			mult = 24 * time.Hour
		case "w":
			mult = 7 * 24 * time.Hour
		default:
			d, err := time.ParseDuration(num + unit)
			if err != nil {
				return 0, fmt.Errorf("invalid interval %q: %v", s, err)
			}
			total += d
			continue
		}
		f, err := strconv.ParseFloat(num, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid interval %q: %v", s, err)
		}
		total += time.Duration(f * float64(mult))
	}
	if total < time.Minute {
		return 0, fmt.Errorf("interval %q is too short (minimum 1m)", s)
	}
	return total, nil
}

// parseAt parses "03:00" or "03:00,15:30" (24h clock, local TZ).
func parseAt(s string) ([]clock, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	var out []clock
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		t, err := time.Parse("15:04", part)
		if err != nil {
			return nil, fmt.Errorf("invalid time %q (use HH:MM, e.g. 03:00)", part)
		}
		out = append(out, clock{t.Hour(), t.Minute()})
	}
	slices.SortFunc(out, func(a, b clock) int { return (a.h*60 + a.m) - (b.h*60 + b.m) })
	return slices.Compact(out), nil
}

// nextRun decides when the next refresh should start.
//
//	-every only      : last start + every            (now, if no dataset yet)
//	-at only         : next listed time of day
//	-every and -at   : first listed time of day at/after (last start + every - 1h grace)
//
// With no dataset yet, it runs immediately in every mode, so a fresh
// container doesn't leave the API with no data until the next slot.
func nextRun(now, lastStart time.Time, haveLast bool, every time.Duration, at []clock) time.Time {
	if !haveLast {
		return now
	}
	earliest := now
	if every > 0 {
		due := lastStart.Add(every)
		if len(at) > 0 {
			due = due.Add(-atGrace)
		}
		if due.After(earliest) {
			earliest = due
		}
	}
	if len(at) == 0 {
		return earliest
	}
	// Times of day are in now's zone (TZ), even though lastStart is stored in UTC.
	return nextAt(earliest.In(now.Location()), at)
}

// nextAt returns the first listed time of day >= t (in t's location).
func nextAt(t time.Time, at []clock) time.Time {
	y, mo, d := t.Date()
	for day := 0; day <= 2; day++ {
		for _, c := range at {
			cand := time.Date(y, mo, d+day, c.h, c.m, 0, 0, t.Location())
			if !cand.Before(t) {
				return cand
			}
		}
	}
	return t // unreachable with a non-empty list
}

// lastRun returns the start time of the dataset "current" points to. For a
// normal scheduler only full datasets count; in dry-run mode, dry-run ones do.
func lastRun(l store.Layout, dryRun bool) (time.Time, bool) {
	_, m, ok, err := l.CurrentRelease()
	if err != nil || !ok || m.Partial != dryRun {
		return time.Time{}, false
	}
	if !m.StartedAt.IsZero() {
		return m.StartedAt, true
	}
	return m.CreatedAt, true
}

// scheduler keeps the process alive and refreshes on schedule. The schedule
// comes from the dataset on disk, not memory, so container restarts keep it.
func scheduler(ctx context.Context, o options) error {
	root, err := filepath.Abs(o.dataDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	if err := checkWritable(root); err != nil {
		return err
	}
	l := store.Layout{Root: root}
	o.force = true // the scheduler decides when to run
	go heartbeat(ctx, root)

	slog.Info("scheduler started", "every", o.every, "at", o.at, "tz", time.Local.String(),
		"data_dir", root, "dry_run", o.dryRun)

	var retryAt time.Time
	for {
		last, have := lastRun(l, o.dryRun)
		next := nextRun(time.Now(), last, have, o.every, o.at)
		if !retryAt.IsZero() && retryAt.After(next) {
			next = retryAt
		}
		if wait := time.Until(next); wait > 0 {
			slog.Info("next run scheduled", "at", next.In(time.Local).Format(time.RFC3339), "in", wait.Round(time.Second))
			for time.Until(next) > 0 {
				t := time.NewTimer(min(time.Until(next), maxSleep))
				select {
				case <-ctx.Done():
					t.Stop()
					slog.Info("scheduler stopping")
					return nil
				case <-t.C:
				}
			}
			continue // re-evaluate (another process may have refreshed)
		}

		slog.Info("starting scheduled run")
		err := run(ctx, o)
		if ctx.Err() != nil {
			slog.Info("scheduler stopping (run interrupted; staging kept for resume)")
			return nil
		}
		if err != nil {
			retryAt = time.Now().Add(o.retryInt)
			slog.Error("scheduled run failed; will retry", "err", err, "retry_at", retryAt.In(time.Local).Format(time.RFC3339))
			continue
		}
		retryAt = time.Time{}
	}
}

func envOr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}
