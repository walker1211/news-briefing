package summarizer

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/walker1211/news-briefing/internal/logutil"
	"github.com/walker1211/news-briefing/internal/model"
	"github.com/walker1211/news-briefing/internal/statefile"
)

type briefingCategorySummaryCacheKey struct{}

type briefingCategorySummaryCache struct {
	mu      sync.RWMutex
	entries map[string]model.BriefingSummary
	dir     string
}

// WithBriefingCategorySummaryCache scopes the in-memory cache to one fallback
// chain and preserves a window directory attached by the scheduled runner.
func WithBriefingCategorySummaryCache(ctx context.Context) context.Context {
	dir := ""
	if parent := briefingCategoryCacheFromContext(ctx); parent != nil {
		dir = parent.dir
	}
	return WithBriefingCategorySummaryDiskCache(ctx, dir)
}

// WithBriefingCategorySummaryDiskCache persists successful category results
// in a private, caller-owned per-window directory. The caller controls expiry.
// A blank directory leaves only the in-memory fallback cache enabled.
func WithBriefingCategorySummaryDiskCache(ctx context.Context, dir string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, briefingCategorySummaryCacheKey{}, &briefingCategorySummaryCache{
		entries: make(map[string]model.BriefingSummary),
		dir:     strings.TrimSpace(dir),
	})
}

func briefingCategoryCacheFromContext(ctx context.Context) *briefingCategorySummaryCache {
	if ctx == nil {
		return nil
	}
	cache, _ := ctx.Value(briefingCategorySummaryCacheKey{}).(*briefingCategorySummaryCache)
	return cache
}

// Hash both the rendered CLI request and the full category-local input. Some
// fields (e.g. carryover identity) affect validation but not the visible prompt.
func (r *Runner) categoryCacheKey(prompt string, articles []model.Article) string {
	h := sha256.New()
	if err := json.NewEncoder(h).Encode([]any{"briefing-category-v1", r.commandName, r.commandArgs,
		r.defaultModel, r.defaultEffort, r.summarizeRuntimeArgs(), prompt, articles}); err != nil {
		return ""
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

type categoryCacheRecord struct {
	Key      string                `json:"key"`
	Summary  model.BriefingSummary `json:"summary"`
	Checksum string                `json:"checksum"`
}

func categoryChecksum(key string, summary model.BriefingSummary) string {
	body, _ := json.Marshal(summary)
	return fmt.Sprintf("%x", sha256.Sum256(append(body, key...)))
}

// The output parent is owned by the application. Reject symlinks and public
// modes on the cache directory and files, including on replacement writes.
func (c *briefingCategorySummaryCache) path(key string, write bool) string {
	if c.dir == "" {
		return ""
	}
	if write && os.MkdirAll(c.dir, 0o700) != nil {
		return ""
	}
	dir, err := os.Lstat(c.dir)
	if err != nil || !dir.IsDir() || dir.Mode().Perm()&0o077 != 0 {
		return ""
	}
	path := filepath.Join(c.dir, key+".json")
	info, err := os.Lstat(path)
	if os.IsNotExist(err) && write {
		return path
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Size() > 8<<20 {
		return ""
	}
	return path
}

func (c *briefingCategorySummaryCache) get(key string) (model.BriefingSummary, bool) {
	if c == nil || key == "" {
		return model.BriefingSummary{}, false
	}
	c.mu.RLock()
	summary, ok := c.entries[key]
	c.mu.RUnlock()
	if ok {
		return cloneBriefingSummary(summary), true
	}
	if path := c.path(key, false); path != "" {
		var record categoryCacheRecord
		if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, &record) == nil &&
			record.Key == key && record.Checksum == categoryChecksum(key, record.Summary) {
			return record.Summary, true
		}
	}
	return model.BriefingSummary{}, false
}

func (c *briefingCategorySummaryCache) put(key string, summary model.BriefingSummary) {
	if c == nil || key == "" {
		return
	}
	c.mu.Lock()
	c.entries[key] = cloneBriefingSummary(summary)
	c.mu.Unlock()
	if c.dir == "" {
		return
	}
	path := c.path(key, true)
	record := categoryCacheRecord{Key: key, Summary: summary, Checksum: categoryChecksum(key, summary)}
	data, err := json.Marshal(record)
	if path == "" || err != nil || statefile.WriteAtomic(path, data, 0o600) != nil {
		logutil.Warnf("AI category cache write unavailable; keeping in-memory result")
	}
}
