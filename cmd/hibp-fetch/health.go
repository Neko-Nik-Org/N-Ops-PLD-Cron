package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Neko-Nik-Org/N-Ops-PLD-Cron/internal/store"
)

const (
	heartbeatFile     = ".heartbeat"
	heartbeatInterval = time.Minute
	heartbeatMaxAge   = 5 * time.Minute
)

// heartbeat touches <root>/.heartbeat every minute while the scheduler is
// alive (also during downloads), so the healthcheck can detect a hung loop.
func heartbeat(ctx context.Context, root string) {
	path := filepath.Join(root, heartbeatFile)
	failing := false
	beat := func() {
		err := os.WriteFile(path, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644)
		if err != nil && !failing {
			slog.Error("cannot write heartbeat; healthcheck will report unhealthy", "err", err)
		} else if err == nil && failing {
			slog.Info("heartbeat writable again")
		}
		failing = err != nil
	}
	beat()
	t := time.NewTicker(heartbeatInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			beat()
		}
	}
}

// healthcheck is run by Docker's HEALTHCHECK as a separate process inside the
// container. It needs no shell/pgrep (the image is distroless). Healthy when:
//
//  1. a scheduler process is running: found by scanning /proc/*/cmdline and
//     matching the FULL executable path (like `pgrep -f`), not the kernel's
//     15-char truncated process name (/proc/*/comm) that plain `pgrep` uses;
//  2. its heartbeat file is fresher than 5 minutes (loop not hung);
//  3. the dataset is not stale: younger than staleAfter (default 2 × every).
//     No dataset yet = first download in progress = still healthy.
func healthcheck(o options, staleAfter time.Duration) error {
	pid, err := findProcess(filepath.Base(os.Args[0]))
	if err != nil {
		return err
	}

	root, err := filepath.Abs(o.dataDir)
	if err != nil {
		return err
	}
	info, err := os.Stat(filepath.Join(root, heartbeatFile))
	if err != nil {
		return fmt.Errorf("no heartbeat file (%w); is %s writable by uid %d? check the container logs", err, root, os.Getuid())
	}
	if age := time.Since(info.ModTime()); age > heartbeatMaxAge {
		return fmt.Errorf("heartbeat is %s old (max %s): scheduler loop looks hung", age.Round(time.Second), heartbeatMaxAge)
	}
	hbAge := time.Since(info.ModTime()).Round(time.Second)

	if staleAfter <= 0 && o.every > 0 {
		staleAfter = max(2*o.every, o.every+24*time.Hour)
	}
	if staleAfter <= 0 {
		staleAfter = 3 * 24 * time.Hour // -at only (daily)
	}
	last, have := lastRun(store.Layout{Root: root}, o.dryRun)
	if !have {
		fmt.Printf("healthy: pid=%d heartbeat=%s ago, no dataset yet (first download in progress)\n", pid, hbAge)
		return nil
	}
	age := time.Since(last)
	if age > staleAfter {
		return fmt.Errorf("dataset is %s old (stale after %s): refreshes are failing, check logs",
			age.Round(time.Minute), staleAfter)
	}
	fmt.Printf("healthy: pid=%d heartbeat=%s ago, dataset age=%s\n", pid, hbAge, age.Round(time.Minute))
	return nil
}

// checkWritable fails fast with an actionable message when the data dir
// (typically a bind mount owned by another uid) is not writable.
func checkWritable(root string) error {
	f, err := os.CreateTemp(root, ".write-test-*")
	if err != nil {
		uid, gid := os.Getuid(), os.Getgid()
		owner := ""
		if info, serr := os.Stat(root); serr == nil {
			if st, ok := info.Sys().(*syscall.Stat_t); ok {
				owner = fmt.Sprintf(" (owned by %d:%d)", st.Uid, st.Gid)
			}
		}
		return fmt.Errorf("data dir %s%s is not writable by this process (uid %d:%d): %w; "+
			"fix: run the container as the owner (compose `user: \"<uid>:<gid>\"`) "+
			"or on the host `sudo chown -R %d:%d <folder>`", root, owner, uid, gid, err, uid, gid)
	}
	name := f.Name()
	f.Close()
	return os.Remove(name)
}

// findProcess returns the PID of another process whose argv[0] basename is
// name and which is not itself a healthcheck. Equivalent to
// `pgrep -f '^(.*/)?hibp-fetch( |$)'` minus healthcheck invocations.
func findProcess(name string) (int, error) {
	self := os.Getpid()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, fmt.Errorf("read /proc: %w", err)
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil || len(raw) == 0 {
			continue // process exited, or kernel thread
		}
		args := strings.Split(string(bytes.TrimRight(raw, "\x00")), "\x00")
		if filepath.Base(args[0]) != name {
			continue
		}
		if isHealthcheck(args[1:]) {
			continue // another concurrent healthcheck, not the scheduler
		}
		return pid, nil
	}
	return 0, fmt.Errorf("no running %q process found", name)
}

func isHealthcheck(args []string) bool {
	for _, a := range args {
		a = strings.TrimLeft(a, "-")
		if a == "healthcheck" || strings.HasPrefix(a, "healthcheck=") {
			return true
		}
	}
	return false
}
