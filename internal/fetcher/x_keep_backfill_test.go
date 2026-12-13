package fetcher

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/walker1211/news-briefing/internal/config"
	"github.com/walker1211/news-briefing/internal/model"
)

func TestXFeedWarningsOnlyForwardCollectorCodes(t *testing.T) {
	target := xVisibleRefreshTargetDetails{
		OK: true, TargetType: "account", TargetRaw: "/twitter/user/example",
		ProviderChecks: json.RawMessage(`[{"provider":"weir","reason":"weir_http_429"}]`),
		Error:          "weir_http_429, keep_timeout",
	}
	for _, check := range []struct{ message, want string }{
		{target.Error, target.Error},
		{"weir_missing_key", "weir_missing_key"},
		{"weir_http_429, other details", "feed_unavailable"},
	} {
		target.Error = check.message
		warning := xVisibleRefreshTargetWarning(target)
		if warning == nil || warning.Name != "X feed" || warning.Err.Error() != check.want {
			t.Fatal("unexpected feed diagnostics")
		}
	}
	target.Error = ""
	if xVisibleRefreshTargetWarning(target) != nil {
		t.Fatal("healthy feed must not generate a warning")
	}
}

func TestXKeepBackfillRequiresMatchingWindowAndOwner(t *testing.T) {
	to := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	from := to.Add(-14 * time.Hour)
	accounts := map[string]struct{}{"example": {}}
	base := keepBackfillFixture(from, to)
	for _, test := range []struct {
		name   string
		hours  int
		change func(*xVisibleArticle)
		want   bool
	}{
		{name: "valid", hours: 48, want: true},
		{name: "disabled", hours: 0},
		{name: "invalid config", hours: 49},
		{name: "unmarked", hours: 48, change: func(it *xVisibleArticle) { it.Late = false }},
		{name: "other provider", hours: 48, change: func(it *xVisibleArticle) { it.Provider = "other" }},
		{name: "no provider", hours: 48, change: func(it *xVisibleArticle) { it.Provider = "" }},
		{name: "search row", hours: 48, change: func(it *xVisibleArticle) { it.TargetType = "search" }},
		{name: "invalid owner", hours: 48, change: func(it *xVisibleArticle) {
			it.StatusURL = "https://x.com/other/status/12345"
		}},
		{name: "invalid status id", hours: 48, change: func(it *xVisibleArticle) {
			it.StatusURL = "https://x.com/example/status/invalid"
		}},
		{name: "invalid status host", hours: 48, change: func(it *xVisibleArticle) {
			it.StatusURL = "https://x.com.example.org/example/status/12345"
		}},
		{name: "ownerless status shortcut", hours: 48, change: func(it *xVisibleArticle) {
			it.StatusURL = "https://x.com/i/web/status/12345"
		}},
		{name: "unlisted", hours: 48, change: func(it *xVisibleArticle) {
			it.TargetRaw = "/twitter/user/other"
			it.StatusURL = "https://x.com/other/status/12345"
		}},
		{name: "other window start", hours: 48, change: func(it *xVisibleArticle) {
			it.WindowFrom = from.Add(-14 * time.Hour).Format(time.RFC3339)
		}},
		{name: "other window end", hours: 48, change: func(it *xVisibleArticle) {
			it.WindowTo = to.Add(10 * time.Hour).Format(time.RFC3339)
		}},
		{name: "blank window", hours: 48, change: func(it *xVisibleArticle) { it.WindowFrom = "" }},
		{name: "current time with late flag", hours: 48, change: func(it *xVisibleArticle) {
			it.Datetime = from.Format(time.RFC3339)
		}},
		{name: "inclusive floor", hours: 48, change: func(it *xVisibleArticle) {
			it.Datetime = to.Add(-48 * time.Hour).Format(time.RFC3339)
		}, want: true},
		{name: "before floor", hours: 48, change: func(it *xVisibleArticle) {
			it.Datetime = to.Add(-48*time.Hour - time.Second).Format(time.RFC3339)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			item := base
			if test.change != nil {
				test.change(&item)
			}
			cfg := config.XAccountsConfig{Category: "AI", KeepBackfillHours: test.hours, OriginalOnly: true}
			candidate, ok := xVisibleArticleCandidate(item, cfg, nil, from, to, accounts, nil)
			if ok != test.want || candidate.KeepBackfill != test.want {
				t.Fatalf("got accepted=%t backfill=%t, want %t", ok, candidate.KeepBackfill, test.want)
			}
		})
	}
}

func TestXWeirBackfillRequiresFallbackMarkerAndMorningWindow(t *testing.T) {
	morning := time.Date(2026, 12, 13, 8, 0, 0, 0, time.FixedZone("CST", 8*60*60))
	accounts := map[string]struct{}{"example": {}}
	cfg := config.XAccountsConfig{Category: "AI", KeepBackfillHours: 48, OriginalOnly: true}
	for _, test := range []struct {
		name     string
		to       time.Time
		duration time.Duration
		fallback string
		want     bool
	}{
		{"morning", morning, 14 * time.Hour, "keep", true},
		{"ordinary Weir", morning, 14 * time.Hour, "", false},
		{"unknown fallback", morning, 14 * time.Hour, "other", false},
		{"evening", morning.Add(10 * time.Hour), 10 * time.Hour, "keep", false},
		{"wrong duration", morning, 13 * time.Hour, "keep", false},
		{"wrong ending hour", morning.Add(time.Hour), 14 * time.Hour, "keep", false},
		{"fractional second", morning.Add(time.Nanosecond), 14 * time.Hour, "keep", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			from := test.to.Add(-test.duration)
			item := keepBackfillFixture(from, test.to)
			item.WindowFrom = from.Format(time.RFC3339Nano)
			item.WindowTo = test.to.Format(time.RFC3339Nano)
			item.Provider = "weir"
			item.FallbackFor = test.fallback
			candidate, ok := xVisibleArticleCandidate(item, cfg, nil, from, test.to, accounts, nil)
			if ok != test.want || candidate.KeepBackfill != test.want {
				t.Fatalf("got accepted=%t backfill=%t, want %t", ok, candidate.KeepBackfill, test.want)
			}
		})
	}
}

func TestFetchXBackfillKeepsPublishedAndRespectsFiltersAndSeen(t *testing.T) {
	for _, provider := range []string{"keep", "weir"} {
		t.Run(provider, func(t *testing.T) {
			testFetchXBackfill(t, provider)
		})
	}
}

func testFetchXBackfill(t *testing.T, provider string) {
	t.Helper()
	to := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	from := to.Add(-14 * time.Hour)
	late := keepBackfillFixture(from, to)
	late.Provider = provider
	if provider == "weir" {
		late.FallbackFor = "keep"
	}
	current := late
	current.Text = "Current AI post"
	current.Late = false
	current.StatusURL = "https://x.com/Example/status/23456"
	current.Datetime = from.Format(time.RFC3339)
	later := late
	later.StatusURL = "https://x.com/Example/status/34567"
	later.Text = "A local event"
	dir := t.TempDir()
	path := filepath.Join(dir, "accounts.ndjson")
	writeKeepBackfillRows(t, path, late, current, later)
	cfg := &config.Config{
		Keywords: []string{"AI"},
		Output:   config.OutputCfg{Dir: dir},
		XAccounts: config.XAccountsConfig{
			Enabled: true, AccountsPath: path, Category: "AI", OriginalOnly: true,
			KeepBackfillHours: 48, MaxPostsPerTarget: 10,
			Accounts: []config.XAccountConfig{{Handle: "Example"}},
		},
	}
	fetch := func() FetchResult {
		t.Helper()
		result, err := fetchWindowXDetailedContext(context.Background(), cfg, from, to, false, false)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	result := fetch()
	if len(result.Articles) != 2 || result.Articles[0].Link != current.StatusURL ||
		result.Articles[1].Link != late.StatusURL || !strings.HasPrefix(result.Articles[1].Title, "[补采] ") ||
		!result.Articles[1].Published.Equal(from.Add(-time.Hour)) {
		t.Fatalf("unexpected backfill result: %#v", result.Articles)
	}
	if len(result.FilteredArticles) != 1 || result.FilteredArticles[0].Link != later.StatusURL {
		t.Fatalf("expected keyword filter to reject %s, got %#v", later.StatusURL, result.FilteredArticles)
	}

	cfg.XAccounts.MaxPostsPerTarget = 1
	if articles := fetch().Articles; len(articles) != 1 || articles[0].Link != current.StatusURL {
		t.Fatalf("current post should win per-target cap, got %#v", articles)
	}
	cfg.XAccounts.MaxPostsPerTarget = 10
	legacySeen := seenEntry{URL: "https://twitter.com/PREVIOUS_HANDLE/status/12345?s=20#original", Time: from}
	if err := NewSeenStore(dir).Save([]seenEntry{legacySeen}); err != nil {
		t.Fatal(err)
	}
	if articles := fetch().Articles; len(articles) != 1 || articles[0].Link != current.StatusURL {
		t.Fatalf("expected seen by post ID, got %#v", articles)
	}
}

func TestFetchXKeepBackfillPrefersCurrentPostWithSameID(t *testing.T) {
	to := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	from := to.Add(-14 * time.Hour)
	late := keepBackfillFixture(from, to)
	current := late
	current.StatusURL = "https://Twitter.com/EXAMPLE/status/12345/photo/1?ref_src=example"
	current.Datetime = from.Format(time.RFC3339)
	current.Provider = "weir"
	current.Late = false
	path := filepath.Join(t.TempDir(), "accounts.ndjson")
	writeKeepBackfillRows(t, path, late, current)
	cfg := config.XAccountsConfig{
		Enabled: true, AccountsPath: path, Category: "AI", KeepBackfillHours: 48,
		Accounts: []config.XAccountConfig{{Handle: "Example"}},
	}
	results, _, err := fetchXVisibleNDJSON(context.Background(), cfg, nil, from, to)
	if err != nil || len(results) != 1 || len(results[0].Candidates) != 1 {
		t.Fatalf("results = %#v, err = %v", results, err)
	}
	got := results[0].Candidates[0]
	if got.Article.Link != current.StatusURL || got.KeepBackfill {
		t.Fatalf("current record did not take priority: %#v", got)
	}
}

func TestFetchXKeepBackfillFromMultipleArchives(t *testing.T) {
	to := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	between := to.Add(-10 * time.Hour)
	from := between.Add(-14 * time.Hour)
	historyDir := t.TempDir()
	later := keepBackfillFixture(between, to)
	outside := keepBackfillFixture(from, between)
	outside.Provider = "weir"
	outside.FallbackFor = "keep"
	outside.StatusURL = "https://x.com/example/status/2000"
	wrongArchive := later
	wrongArchive.StatusURL = "https://x.com/example/status/3000"
	wrongArchive.WindowFrom = from.Format(time.RFC3339)
	wrongArchive.WindowTo = between.Format(time.RFC3339)
	unlisted := later
	unlisted.StatusURL = "https://x.com/other/status/4000"
	unlisted.TargetRaw = "/twitter/user/other"
	writeXVisibleHistoryArchive(t, historyDir, between.Format("20060102T150405Z"), from.Format(time.RFC3339), between.Format(time.RFC3339),
		keepBackfillRows(t, outside), "")
	writeXVisibleHistoryArchive(t, historyDir, to.Format("20060102T150405Z"), between.Format(time.RFC3339), to.Format(time.RFC3339),
		keepBackfillRows(t, later, wrongArchive, unlisted), "")

	cfg := &config.Config{
		Keywords: []string{"AI"},
		Output:   config.OutputCfg{Dir: t.TempDir()},
		XAccounts: config.XAccountsConfig{
			Enabled: true, Category: "AI", OriginalOnly: true, KeepBackfillHours: 48,
			Accounts: []config.XAccountConfig{{Handle: "Example"}},
		},
	}
	fetchAll := func(context.Context, *config.Config, time.Time, time.Time) ([]sourceFetchResult, []FailedSource, error) {
		return nil, nil, nil
	}
	fetch := func(from, to time.Time, want xVisibleArticle) {
		t.Helper()
		result, err := fetchWindowDetailedContextWithOptions(context.Background(), cfg, from, to, false, true, fetchAll, false,
			xVisibleReadOptions{useHistory: true, historyDir: historyDir})
		if err != nil || len(result.Articles) != 1 || len(result.Failed) != 0 {
			t.Fatalf("expected one verified archived backfill, got %#v, error %v", result, err)
		}
		got := result.Articles[0]
		if got.Link != want.StatusURL || got.Published.Format(time.RFC3339) != want.Datetime || !strings.HasPrefix(got.Title, "[补采] ") {
			t.Fatalf("unexpected archived backfill: %#v", got)
		}
	}
	fetch(from, to, later)
	fetch(between, to, later)
	fetch(from, between, outside)
}

func TestFilterWindowDoesNotMarkDifferentArticleWithSameLinkAsBackfill(t *testing.T) {
	to := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	from := to.Add(-24 * time.Hour)
	keep := model.Article{
		Title: "AI backfill", Link: "https://x.com/example/status/12345", Source: "X/@Example",
		Category: "AI", Published: from.Add(12 * time.Hour),
	}
	ordinary := keep
	ordinary.Title = "AI ordinary article"
	ordinary.Source = "News"
	ordinary.Published = ordinary.Published.Add(time.Hour)
	cfg := &config.Config{Keywords: []string{"AI"}, Output: config.OutputCfg{Dir: t.TempDir()}}
	results := []sourceFetchResult{
		{Source: config.Source{Name: xVisibleSourceName}, Candidates: []fetchedCandidate{{Article: keep, KeepBackfill: true}}},
		{Source: config.Source{Name: "News"}, Candidates: []fetchedCandidate{{Article: ordinary}}},
	}
	result, err := filterWindowFetchResults(context.Background(), cfg, from, to, from, false, true, results, nil)
	if err != nil || len(result.Articles) != 1 || result.Articles[0].Title != ordinary.Title {
		t.Fatalf("expected ordinary duplicate unmarked, got %#v, error %v", result.Articles, err)
	}
}

func keepBackfillFixture(from, to time.Time) xVisibleArticle {
	return xVisibleArticle{
		Kind: "x-visible-article", SchemaVersion: 1, TargetType: "account",
		TargetRaw: "/twitter/user/Example", Provider: "keep", Late: true,
		StatusURL: "https://x.com/example/status/12345", Text: "An AI backfill post",
		Datetime:   from.Add(-time.Hour).Format(time.RFC3339),
		WindowFrom: from.Format(time.RFC3339), WindowTo: to.Format(time.RFC3339),
	}
}

func writeKeepBackfillRows(t *testing.T, path string, items ...xVisibleArticle) {
	t.Helper()
	if err := os.WriteFile(path, []byte(keepBackfillRows(t, items...)), 0o644); err != nil {
		t.Fatal(err)
	}
}

func keepBackfillRows(t *testing.T, items ...xVisibleArticle) string {
	t.Helper()
	var rows strings.Builder
	enc := json.NewEncoder(&rows)
	for _, item := range items {
		if err := enc.Encode(item); err != nil {
			t.Fatal(err)
		}
	}
	return rows.String()
}
