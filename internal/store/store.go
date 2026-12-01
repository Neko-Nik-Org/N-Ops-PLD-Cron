// Package store manages the on-disk dataset: a staging area that is built
// with crash-safe writes, immutable release folders, and an atomically
// swapped "current" symlink that readers use.
//
//	<root>/
//	  releases/<UTC timestamp>[-dryrun]/  00000.bin … FFFFF.bin, manifest.json, etags.tsv
//	  current -> releases/<…>             the ONLY path readers should use
//	  staging/                            build in progress (resumable)
//	  hibp.lock                           prevents concurrent runs
package store

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Neko-Nik-Org/N-Ops-PLD-Cron/internal/sha1t48"
)

const (
	ManifestFile = "manifest.json"
	ETagsFile    = "etags.tsv"
	journalFile  = ".etags.journal"
	stagingMeta  = ".staging.json"
	DryRunSuffix = "-dryrun"
)

type Layout struct{ Root string }

func (l Layout) Staging() string  { return filepath.Join(l.Root, "staging") }
func (l Layout) Releases() string { return filepath.Join(l.Root, "releases") }
func (l Layout) Current() string  { return filepath.Join(l.Root, "current") }
func (l Layout) LockPath() string { return filepath.Join(l.Root, "hibp.lock") }

// Manifest describes a finished release.
type Manifest struct {
	Version         int       `json:"version"`
	StartedAt       time.Time `json:"started_at"` // when the run that built it began
	CreatedAt       time.Time `json:"created_at"`
	Partial         bool      `json:"partial"` // dry run / subset; never treated as a good full dataset
	FromPrefix      string    `json:"from_prefix"`
	Prefixes        int       `json:"prefixes"`
	Records         int64     `json:"records"`
	DataBytes       int64     `json:"data_bytes"`
	DownloadedBytes int64     `json:"downloaded_bytes"`
	Downloaded      int       `json:"downloaded_prefixes"`
	Reused          int       `json:"reused_prefixes"` // 304 Not Modified -> hard-linked
	DurationSec     float64   `json:"duration_sec"`
}

// Lock takes an exclusive, non-blocking flock. The lock is released when the
// process exits, even on crash.
func Lock(path string) (release func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.New("another hibp-fetch run holds the lock")
		}
		return nil, err
	}
	return func() { syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}

// CurrentRelease resolves the current symlink. ok=false if none exists.
func (l Layout) CurrentRelease() (dir string, m Manifest, ok bool, err error) {
	target, err := os.Readlink(l.Current())
	if errors.Is(err, os.ErrNotExist) {
		return "", Manifest{}, false, nil
	}
	if err != nil {
		return "", Manifest{}, false, err
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(l.Root, target)
	}
	m, err = ReadManifest(target)
	if err != nil {
		return target, Manifest{}, false, fmt.Errorf("current release %s: %w", target, err)
	}
	return target, m, true, nil
}

func ReadManifest(dir string) (Manifest, error) {
	var m Manifest
	b, err := os.ReadFile(filepath.Join(dir, ManifestFile))
	if err != nil {
		return m, err
	}
	return m, json.Unmarshal(b, &m)
}

// LoadETags reads a release's etags.tsv into a slice indexed by prefix.
// Missing file -> all empty (no conditional requests).
func LoadETags(dir string) ([]string, error) {
	etags := make([]string, sha1t48.NumPrefixes)
	f, err := os.Open(filepath.Join(dir, ETagsFile))
	if errors.Is(err, os.ErrNotExist) {
		return etags, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return etags, readETagLines(f, etags)
}

func readETagLines(f *os.File, etags []string) error {
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		p, tag, ok := strings.Cut(sc.Text(), "\t")
		if !ok {
			continue // torn last line after a crash
		}
		pre, err := sha1t48.ParsePrefix(p)
		if err != nil {
			continue
		}
		etags[pre] = tag
	}
	return sc.Err()
}

// Staging is a resumable build area.
type Staging struct {
	Dir     string
	Done    []bool   // prefix already has a valid file
	ETags   []string // ETag of each written prefix
	journal *os.File
	mu      sync.Mutex
}

type stagingInfo struct {
	StartedAt time.Time `json:"started_at"`
	DryRun    bool      `json:"dry_run"`
	From      uint32    `json:"from"`
}

// OpenStaging prepares the staging dir. An existing staging dir is resumed if
// it was started by the same mode/range and is younger than maxAge;
// otherwise it is wiped. Leftover *.tmp files are always removed.
func (l Layout) OpenStaging(dryRun bool, from uint32, maxAge time.Duration) (*Staging, bool, error) {
	dir := l.Staging()
	want := stagingInfo{StartedAt: time.Now().UTC(), DryRun: dryRun, From: from}
	resumed := false

	if b, err := os.ReadFile(filepath.Join(dir, stagingMeta)); err == nil {
		var have stagingInfo
		if json.Unmarshal(b, &have) == nil && have.DryRun == dryRun && have.From == from &&
			time.Since(have.StartedAt) < maxAge {
			resumed = true
			want = have
		}
	}
	if !resumed {
		if err := os.RemoveAll(dir); err != nil {
			return nil, false, err
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, false, err
		}
		b, _ := json.Marshal(want)
		if err := os.WriteFile(filepath.Join(dir, stagingMeta), b, 0o644); err != nil {
			return nil, false, err
		}
	}

	s := &Staging{Dir: dir, Done: make([]bool, sha1t48.NumPrefixes), ETags: make([]string, sha1t48.NumPrefixes)}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false, err
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasSuffix(name, ".tmp") {
			os.Remove(filepath.Join(dir, name))
			continue
		}
		p, ok := strings.CutSuffix(name, ".bin")
		if !ok {
			continue
		}
		pre, err := sha1t48.ParsePrefix(p)
		if err != nil {
			continue
		}
		info, err := e.Info()
		if err != nil {
			return nil, false, err
		}
		// Files are written tmp+rename, so they are complete unless the
		// machine lost power before the final sync; size check catches that.
		if info.Size() > 0 && info.Size()%sha1t48.RecordSize == 0 {
			s.Done[pre] = true
		} else {
			os.Remove(filepath.Join(dir, name))
		}
	}
	if j, err := os.Open(filepath.Join(dir, journalFile)); err == nil {
		err = readETagLines(j, s.ETags)
		j.Close()
		if err != nil {
			return nil, false, err
		}
	}
	s.journal, err = os.OpenFile(filepath.Join(dir, journalFile), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, false, err
	}
	return s, resumed, nil
}

// Write stores one prefix file atomically (tmp + rename) and journals its ETag.
func (s *Staging) Write(prefix uint32, data []byte, etag string) error {
	if err := sha1t48.Validate(data); err != nil {
		return fmt.Errorf("prefix %05X: refusing to write invalid data: %w", prefix, err)
	}
	final := filepath.Join(s.Dir, sha1t48.FileName(prefix))
	f, err := os.CreateTemp(s.Dir, sha1t48.PrefixHex(prefix)+".*.tmp")
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(f.Name())
		return err
	}
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		os.Remove(f.Name())
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return err
	}
	if err := os.Rename(f.Name(), final); err != nil {
		os.Remove(f.Name())
		return err
	}
	return s.record(prefix, etag)
}

// Reuse hard-links an unchanged file from the previous release (after a 304).
func (s *Staging) Reuse(prefix uint32, prevDir, etag string) error {
	name := sha1t48.FileName(prefix)
	dst := filepath.Join(s.Dir, name)
	os.Remove(dst)
	if err := os.Link(filepath.Join(prevDir, name), dst); err != nil {
		return err
	}
	return s.record(prefix, etag)
}

func (s *Staging) record(prefix uint32, etag string) error {
	s.ETags[prefix] = etag
	s.Done[prefix] = true
	if etag == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := fmt.Fprintf(s.journal, "%s\t%s\n", sha1t48.PrefixHex(prefix), etag)
	return err
}

func (s *Staging) Close() error { return s.journal.Close() }

// Finalize validates the staged files, writes etags.tsv + manifest.json,
// flushes everything to disk and moves staging into releases/<name>.
// For a full (non-partial) build, every prefix must be present and the total
// record count may not shrink below minRatio of the previous full release.
func (l Layout) Finalize(s *Staging, m *Manifest, prev *Manifest, minRatio float64) (releaseDir string, err error) {
	if err := s.Close(); err != nil {
		return "", err
	}

	m.Prefixes, m.Records, m.DataBytes = 0, 0, 0
	for p := uint32(0); p < sha1t48.NumPrefixes; p++ {
		if !s.Done[p] {
			if !m.Partial {
				return "", fmt.Errorf("validation: prefix %05X missing", p)
			}
			continue
		}
		info, err := os.Stat(filepath.Join(s.Dir, sha1t48.FileName(p)))
		if err != nil {
			return "", fmt.Errorf("validation: %w", err)
		}
		if info.Size() == 0 || info.Size()%sha1t48.RecordSize != 0 {
			return "", fmt.Errorf("validation: %s has bad size %d", info.Name(), info.Size())
		}
		m.Prefixes++
		m.DataBytes += info.Size()
		m.Records += info.Size() / sha1t48.RecordSize
	}
	if m.Prefixes == 0 {
		return "", errors.New("validation: no prefix files were produced")
	}
	if !m.Partial && prev != nil && !prev.Partial && prev.Records > 0 &&
		float64(m.Records) < float64(prev.Records)*minRatio {
		return "", fmt.Errorf("validation: record count %d is below %.0f%% of previous %d; refusing to publish",
			m.Records, minRatio*100, prev.Records)
	}

	// etags.tsv (sorted by prefix) for next run's conditional requests.
	ef, err := os.Create(filepath.Join(s.Dir, ETagsFile))
	if err != nil {
		return "", err
	}
	w := bufio.NewWriterSize(ef, 1<<20)
	for p := uint32(0); p < sha1t48.NumPrefixes; p++ {
		if s.Done[p] && s.ETags[p] != "" {
			fmt.Fprintf(w, "%s\t%s\n", sha1t48.PrefixHex(p), s.ETags[p])
		}
	}
	if err := w.Flush(); err != nil {
		ef.Close()
		return "", err
	}
	if err := ef.Close(); err != nil {
		return "", err
	}

	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(s.Dir, ManifestFile), b, 0o644); err != nil {
		return "", err
	}
	os.Remove(filepath.Join(s.Dir, journalFile))
	os.Remove(filepath.Join(s.Dir, stagingMeta))

	// One global flush instead of fsync per file (1M fsyncs would be slow).
	syscall.Sync()

	if err := os.MkdirAll(l.Releases(), 0o755); err != nil {
		return "", err
	}
	name := m.CreatedAt.UTC().Format("2006-01-02T15-04-05Z")
	if m.Partial {
		name += DryRunSuffix
	}
	releaseDir = filepath.Join(l.Releases(), name)
	if err := os.Rename(s.Dir, releaseDir); err != nil {
		return "", err
	}
	return releaseDir, syncDir(l.Releases())
}

// Activate atomically points current at releaseDir: create a temp symlink,
// then rename(2) it over "current". Readers see old or new, never a mix.
func (l Layout) Activate(releaseDir string) error {
	rel, err := filepath.Rel(l.Root, releaseDir)
	if err != nil {
		return err
	}
	tmp := l.Current() + ".tmp"
	os.Remove(tmp)
	if err := os.Symlink(rel, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, l.Current()); err != nil {
		os.Remove(tmp)
		return err
	}
	return syncDir(l.Root)
}

// Cleanup deletes old releases, keeping the newest `keep` full releases and
// the newest dry-run release. The release "current" points at is never deleted.
// Readers that still have a file open from a deleted release keep working
// (Linux frees the inode on last close); hard-linked files survive in newer releases.
func (l Layout) Cleanup(keep int) ([]string, error) {
	entries, err := os.ReadDir(l.Releases())
	if err != nil {
		return nil, err
	}
	cur, _ := filepath.EvalSymlinks(l.Current())
	var full, dry []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if strings.HasSuffix(e.Name(), DryRunSuffix) {
			dry = append(dry, e.Name())
		} else {
			full = append(full, e.Name())
		}
	}
	var removed []string
	prune := func(names []string, keep int) error {
		slices.Sort(names) // timestamp names sort chronologically
		for i := 0; i < len(names)-keep; i++ {
			dir := filepath.Join(l.Releases(), names[i])
			if real, _ := filepath.EvalSymlinks(dir); real == cur {
				continue
			}
			if err := os.RemoveAll(dir); err != nil {
				return err
			}
			removed = append(removed, names[i])
		}
		return nil
	}
	if err := prune(full, max(keep, 1)); err != nil {
		return removed, err
	}
	return removed, prune(dry, 1)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
