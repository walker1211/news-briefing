package summarizer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/walker1211/news-briefing/internal/model"
)

func TestCategoryCachePersistsOnlyValidatedResultsAndRemaps(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "window")
	calls := filepath.Join(t.TempDir(), "calls")
	r := rateLimitTestRunner(t, fmt.Sprintf(`
echo call >> %q
if [ "$(wc -l < %q)" -eq 1 ]; then
  printf 'You’ve hit your usage limit' >&2
  exit 1
fi
if [ "$(wc -l < %q)" -eq 2 ]; then
  printf 'invalid'
  exit 0
fi
printf '%%s' '{"overview_groups":[{"category":"A","items":["要点"]}],"stories":[{"category":"A","title":"新闻","summary":"摘要","impact":"影响","source_article_ids":[1]}]}'
`, calls, calls, calls), []time.Duration{})
	articles := []model.Article{{Title: "A task", Source: "source", Category: "A", Published: time.Now()}}
	ctx := WithBriefingCategorySummaryCache(WithBriefingCategorySummaryDiskCache(context.Background(), dir))
	var reused bool
	for range 2 {
		if _, err := r.summarizeCategoryContext(ctx, articles, "A", time.UTC, &reused); err == nil || reused {
			t.Fatal("expected new category failure")
		}
		if files, _ := os.ReadDir(dir); len(files) > 0 {
			t.Fatal("failed result persisted")
		}
	}
	if _, err := r.summarizeCategoryContext(ctx, articles, "A", time.UTC, &reused); err != nil || reused {
		t.Fatalf("first validated category, reused=%v, error=%v", reused, err)
	}
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatal("expected a private cache directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatal("expected one durable category record")
	}
	file := filepath.Join(dir, entries[0].Name())
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("expected private category file")
	}
	fresh := func() context.Context {
		return WithBriefingCategorySummaryDiskCache(WithBriefingCategorySummaryCache(context.Background()), dir)
	}
	next := append([]model.Article{{Title: "B task", Category: "B"}}, articles...)
	s, err := r.summarizeCategoryContext(fresh(), next, "A", time.UTC, &reused)
	if err != nil || !reused || len(s.Stories) != 1 || !reflect.DeepEqual(s.Stories[0].SourceArticleIDs, []int{2}) {
		t.Fatalf("expected durable reuse with new mapping, reused=%v, error=%v", reused, err)
	}
	b, err := os.ReadFile(file)
	if err != nil || !strings.Contains(string(b), "摘要") {
		t.Fatal("expected saved story")
	}
	for _, corrupt := range []string{"{", strings.Replace(string(b), "摘要", "更改", 1)} {
		if err := os.WriteFile(file, []byte(corrupt), 0o600); err != nil {
			t.Fatal(err)
		}
		reused = false
		if _, err := r.summarizeCategoryContext(fresh(), next, "A", time.UTC, &reused); err != nil || reused {
			t.Fatalf("corrupt summary must be a miss, reused=%v, error=%v", reused, err)
		}
	}
	if lines, err := os.ReadFile(calls); err != nil || strings.Count(string(lines), "call\n") != 5 {
		t.Fatalf("unexpected CLI call count: %q, %v", lines, err)
	}
}

func TestCategoryCacheBindsFullInputAndRuntime(t *testing.T) {
	r := NewRunner("codex", []string{"exec"}, true, "", "")
	r.SetModelOptions("model-a", "medium", "", "")
	a := []model.Article{{Title: "news", Category: "A"}}
	original := r.categoryCacheKey("same", a)
	if original == "" || r.categoryCacheKey("changed", a) == original {
		t.Fatal("expected prompt-specific cache key")
	}
	r.SetModelOptions("model-b", "medium", "", "")
	if r.categoryCacheKey("same", a) == original {
		t.Fatal("changed model reused stale cache")
	}
	r.SetModelOptions("model-a", "high", "", "")
	if r.categoryCacheKey("same", a) == original {
		t.Fatal("changed effort reused stale cache")
	}
	r.SetModelOptions("model-a", "medium", "", "")
	a[0].CarryoverID = "changed"
	if r.categoryCacheKey("same", a) == original {
		t.Fatal("changed input reused stale cache")
	}
}

func TestCategoryCacheRejectsSymlinksAndSharedDirectories(t *testing.T) {
	base := t.TempDir()
	shared := filepath.Join(base, "shared")
	if err := os.Mkdir(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	target := t.TempDir()
	if err := os.Symlink(target, link); err != nil {
		t.Skip("symlinks unavailable")
	}
	for _, dir := range []string{link, shared} {
		c := briefingCategoryCacheFromContext(WithBriefingCategorySummaryDiskCache(context.Background(), dir))
		c.put("entry", model.BriefingSummary{})
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Fatal("unsafe cache location accepted")
		}
	}
}
