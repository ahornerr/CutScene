package main

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultSubtitleDiskCacheMaxEntries = 512
	maxSubtitleDiskCacheBytes          = 16 << 20
	subtitleDiskCacheSubdir            = "subtitle-cache"
)

func cloneSubtitleEntries(entries []SubtitleEntry) []SubtitleEntry {
	if entries == nil {
		return nil
	}
	result := make([]SubtitleEntry, len(entries))
	copy(result, entries)
	return result
}

// subtitleDiskCache persists extracted subtitle entries across restarts as
// compressed JSON files for deployments without PostgreSQL cue storage. Files
// are partitioned by caller identity and subtitle cue revision.
type subtitleDiskCache struct {
	dir        string
	maxEntries int
	pruneMu    sync.Mutex
}

func newSubtitleDiskCache(storageRoot string, maxEntries int) *subtitleDiskCache {
	root := strings.TrimSpace(storageRoot)
	if root == "" {
		return nil
	}
	if maxEntries <= 0 {
		maxEntries = defaultSubtitleDiskCacheMaxEntries
	}
	return &subtitleDiskCache{
		dir:        filepath.Join(root, subtitleDiskCacheSubdir),
		maxEntries: maxEntries,
	}
}

func (d *subtitleDiskCache) pathFor(key subtitleCacheKey, callerID string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf(
		"subtitle-disk-cache-v1|%s|%s|%d|%d|%s",
		callerID, key.ratingKey, key.mediaId, key.subtitleIndex, key.sourceRevision,
	)))
	return filepath.Join(d.dir, hex.EncodeToString(sum[:])+".json.gz")
}

func (d *subtitleDiskCache) getForCaller(key subtitleCacheKey, callerID string) ([]SubtitleEntry, bool) {
	if d == nil || key.sourceRevision == "" {
		return nil, false
	}
	path := d.pathFor(key, callerID)
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, false
	}
	defer gz.Close()

	raw, err := io.ReadAll(io.LimitReader(gz, maxSubtitleDiskCacheBytes+1))
	if err != nil || len(raw) > maxSubtitleDiskCacheBytes {
		return nil, false
	}
	var entries []SubtitleEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, false
	}
	if entries == nil {
		entries = []SubtitleEntry{}
	}
	now := time.Now()
	_ = os.Chtimes(path, now, now)
	return entries, true
}

func (d *subtitleDiskCache) setForCaller(key subtitleCacheKey, entries []SubtitleEntry, callerID string) {
	if d == nil || key.sourceRevision == "" {
		return
	}
	if err := os.MkdirAll(d.dir, 0o700); err != nil {
		return
	}
	if entries == nil {
		entries = []SubtitleEntry{}
	}
	encoded, err := json.Marshal(entries)
	if err != nil || len(encoded) > maxSubtitleDiskCacheBytes {
		return
	}
	tmp, err := os.CreateTemp(d.dir, ".subcache-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	gz := gzip.NewWriter(tmp)
	if _, err := gz.Write(encoded); err != nil {
		_ = gz.Close()
		return
	}
	if err := gz.Close(); err != nil {
		return
	}
	if err := tmp.Close(); err != nil {
		return
	}
	targetPath := d.pathFor(key, callerID)
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return
	}
	cleanup = false
	d.pruneIfNeeded()
}

func (d *subtitleDiskCache) pruneIfNeeded() {
	if d == nil || d.maxEntries <= 0 {
		return
	}
	if !d.pruneMu.TryLock() {
		return
	}
	defer d.pruneMu.Unlock()

	dirEntries, err := os.ReadDir(d.dir)
	if err != nil || len(dirEntries) <= d.maxEntries {
		return
	}
	type cacheFile struct {
		path    string
		modTime time.Time
	}
	files := make([]cacheFile, 0, len(dirEntries))
	for _, entry := range dirEntries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json.gz") {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			continue
		}
		files = append(files, cacheFile{
			path:    filepath.Join(d.dir, entry.Name()),
			modTime: info.ModTime(),
		})
	}
	if len(files) <= d.maxEntries {
		return
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].modTime.Before(files[j].modTime)
	})
	removeCount := len(files) - d.maxEntries
	for i := 0; i < removeCount; i++ {
		_ = os.Remove(files[i].path)
	}
}

type subtitleFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	entries []SubtitleEntry
	err     error
}

// subtitleFlightGroup coalesces concurrent subtitle extractions for the same
// caller and track. A flight is cancelled only when every waiter cancels (or
// the application lifetime ends), preventing one cancelled request from
// aborting another live waiter.
type subtitleFlightGroup struct {
	mu      sync.Mutex
	flights map[subtitleCacheEntryKey]*subtitleFlight
}

func (g *subtitleFlightGroup) do(
	ctx context.Context,
	lifetime context.Context,
	key subtitleCacheEntryKey,
	fn func(context.Context) ([]SubtitleEntry, error),
) ([]SubtitleEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	g.mu.Lock()
	if g.flights == nil {
		g.flights = make(map[subtitleCacheEntryKey]*subtitleFlight)
	}
	flight, exists := g.flights[key]
	if exists {
		flight.waiters++
		g.mu.Unlock()
	} else {
		parent := lifetime
		if parent == nil {
			parent = context.Background()
		}
		flightCtx, cancel := context.WithCancel(parent)
		flight = &subtitleFlight{
			done:    make(chan struct{}),
			cancel:  cancel,
			waiters: 1,
		}
		g.flights[key] = flight
		g.mu.Unlock()

		go func() {
			defer cancel()
			entries, err := fn(flightCtx)
			g.mu.Lock()
			flight.entries = entries
			flight.err = err
			if current, ok := g.flights[key]; ok && current == flight {
				delete(g.flights, key)
			}
			close(flight.done)
			g.mu.Unlock()
		}()
	}

	select {
	case <-flight.done:
		if flight.err != nil {
			return nil, flight.err
		}
		return cloneSubtitleEntries(flight.entries), nil
	case <-ctx.Done():
		g.mu.Lock()
		flight.waiters--
		shouldCancel := flight.waiters <= 0
		if shouldCancel {
			if current, ok := g.flights[key]; ok && current == flight {
				delete(g.flights, key)
			}
		}
		g.mu.Unlock()
		if shouldCancel {
			flight.cancel()
		}
		return nil, ctx.Err()
	}
}
