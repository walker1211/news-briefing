package fetcher

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/walker1211/news-briefing/internal/config"
	"github.com/walker1211/news-briefing/internal/model"
)

func fetchTestArticleTitles(articles []model.Article) []string {
	titles := make([]string, 0, len(articles))
	for _, article := range articles {
		titles = append(titles, article.Title)
	}
	return titles
}

func TestFilterArticlesByWindowUsesHalfOpenInterval(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	from := time.Date(2026, 3, 18, 8, 0, 0, 0, loc)
	to := time.Date(2026, 3, 18, 14, 0, 0, 0, loc)

	articles := []model.Article{
		{Title: "before", Link: "1", Published: from.Add(-time.Minute)},
		{Title: "from", Link: "2", Published: from},
		{Title: "middle", Link: "3", Published: from.Add(3 * time.Hour)},
		{Title: "to", Link: "4", Published: to},
		{Title: "after", Link: "5", Published: to.Add(time.Minute)},
	}

	got := filterArticlesByWindow(articles, from, to)
	if len(got) != 2 {
		t.Fatalf("len(filterArticlesByWindow(...)) = %d, want 2", len(got))
	}
	if got[0].Title != "from" || got[1].Title != "middle" {
		t.Fatalf("filterArticlesByWindow(...) = %#v", got)
	}
}

func TestFilterArticlesByWindowDoesNotDuplicateBoundaryAcrossAdjacentWindows(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	boundary := time.Date(2026, 3, 18, 14, 0, 0, 0, loc)
	articles := []model.Article{{Title: "boundary", Link: "1", Published: boundary}}

	first := filterArticlesByWindow(articles, boundary.Add(-6*time.Hour), boundary)
	second := filterArticlesByWindow(articles, boundary, boundary.Add(6*time.Hour))
	if len(first) != 0 {
		t.Fatalf("len(first) = %d, want 0", len(first))
	}
	if len(second) != 1 {
		t.Fatalf("len(second) = %d, want 1", len(second))
	}
}

func TestApplyDedupUsesBatchModeWhenIgnoreSeen(t *testing.T) {
	articles := []model.Article{
		{Title: "first", Link: "https://example.com/a"},
		{Title: "second", Link: "https://example.com/a"},
	}

	outcome, err := applyDedup(articles, false, true, NewSeenStore("output"))
	if err != nil {
		t.Fatalf("applyDedup() error = %v", err)
	}
	if len(outcome.Articles) != 1 {
		t.Fatalf("len(applyDedup(...).Articles) = %d, want 1", len(outcome.Articles))
	}
	if _, ok := outcome.DuplicateKeys["https://example.com/a"]; !ok {
		t.Fatalf("DuplicateKeys = %#v, want duplicate link recorded", outcome.DuplicateKeys)
	}
}

func TestOrdinaryWindowAppliesExistingFiltersToArcticShift(t *testing.T) {
	from := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	to := from.Add(10 * time.Hour)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("after") != strconv.FormatInt(from.Unix()-1, 10) || q.Get("before") != strconv.FormatInt(to.Unix(), 10) {
			t.Errorf("request did not use the scheduled window: after=%s before=%s", q.Get("after"), q.Get("before"))
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprint(w, "<rss version='2.0'><channel><title>test</title><link>https://www.reddit.com/r/worldnews/</link><description>test</description>")
		for i, post := range []struct{ title, body string }{
			{"Treaty exclusive", "<div class='md'><p>[removed]</p></div>"},
			{"Treaty announcement", "[deleted]"},
			{"Treaty signed", "Signatories confirmed"},
			{"Treaty talks", "Negotiations continue"},
			{"Sports event", "Final score"},
		} {
			link := fmt.Sprintf("https://www.reddit.com/r/worldnews/comments/p%d/story/", i)
			published := to.Add(-time.Duration(i+1) * time.Hour).Format(time.RFC1123Z)
			fmt.Fprintf(w, "<item><title>%s</title><link>%s</link><guid>%s</guid><pubDate>%s</pubDate><description><![CDATA[%s]]></description></item>", post.title, link, link, published, post.body)
		}
		fmt.Fprint(w, "</channel></rss>")
	}))
	defer server.Close()

	const name = "Reddit WorldNews"
	const category = "国际政治"
	cfg := &config.Config{
		Sources: []config.Source{{Name: name, Type: config.SourceTypeArcticShift, SourceRole: model.SourceRoleRadar,
			URL: server.URL + "/api/posts/search?subreddit=worldnews", Category: category}},
		Filters: config.FiltersConfig{
			Categories: map[string]config.CategoryFilterConfig{category: {IncludeKeywords: []string{"treaty"}}},
			Sources:    map[string]config.SourceFilterConfig{name: {MaxArticles: 1}},
		},
	}
	got, err := NewClient(server.Client()).FetchWindowOrdinaryDetailedContext(context.Background(), cfg, from, to, false, true)
	if err != nil || len(got.Failed) != 0 {
		t.Fatalf("fetch: %v, failures %v", err, got.Failed)
	}
	if len(got.Articles) != 1 || got.Articles[0].Source != name || got.Articles[0].SourceRole != model.SourceRoleRadar || got.Articles[0].Title != "Treaty signed" {
		t.Fatalf("accepted articles: %+v", got.Articles)
	}
	if len(got.SourceStats.Sources) != 1 {
		t.Fatalf("source stats: %+v", got.SourceStats.Sources)
	}
	stats := got.SourceStats.Sources[0]
	if stats.Type != "reddit" || stats.Fetched != 5 || stats.InWindow != 5 || stats.KeywordMatched != 2 ||
		stats.FilteredArchiveRemoved != 2 || got.SourceStats.Totals.FilteredArchiveRemoved != 2 || stats.FilteredKeywordMiss != 1 || stats.FilteredSourceLimit != 1 {
		t.Fatalf("source stats: %+v", stats)
	}
	if len(got.FilteredArticles) != 2 {
		t.Fatalf("expected only the keyword miss and capped article in the optional appendix, got %+v", got.FilteredArticles)
	}
}

func TestFetchWindowUsesExplicitBounds(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	from := time.Date(2026, 3, 18, 8, 0, 0, 0, loc)
	to := time.Date(2026, 3, 18, 14, 0, 0, 0, loc)

	fetchAll := func(ctx context.Context, cfg *config.Config, since, until time.Time) ([]sourceFetchResult, []FailedSource, error) {
		return []sourceFetchResult{{
			Source: config.Source{Name: "RSS", Type: config.SourceTypeRSS, Category: "AI/科技"},
			Candidates: []fetchedCandidate{
				{Article: model.Article{Title: "before", Link: "1", Published: from.Add(-time.Minute)}},
				{Article: model.Article{Title: "from", Link: "2", Published: from}},
				{Article: model.Article{Title: "dup", Link: "2", Published: from.Add(time.Hour)}, MatchedKeywords: []string{"AI"}},
				{Article: model.Article{Title: "to", Link: "3", Published: to}, MatchedKeywords: []string{"AI"}},
				{Article: model.Article{Title: "after", Link: "4", Published: to.Add(time.Minute)}, MatchedKeywords: []string{"AI"}},
			},
		}}, []FailedSource{{Name: "Reddit", Err: errors.New("403")}}, nil
	}

	articles, failed, err := fetchWindowContext(context.Background(), &config.Config{}, from, to, false, true, fetchAll)
	if err != nil {
		t.Fatalf("FetchWindow() error = %v", err)
	}
	if len(failed) != 1 {
		t.Fatalf("len(failed) = %d, want 1", len(failed))
	}
	if len(articles) != 1 {
		t.Fatalf("len(articles) = %d, want 1", len(articles))
	}
	if articles[0].Title != "dup" {
		t.Fatalf("FetchWindow() articles = %#v", articles)
	}
}

func TestFetchWindowOrdinaryDetailedExcludesXVisibleInputs(t *testing.T) {
	dir := t.TempDir()
	from := time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC)
	to := from.Add(10 * time.Hour)
	ordinary := model.Article{
		Title:     "Codex ordinary feed update",
		Link:      "https://example.com/ordinary",
		Source:    "Ordinary RSS",
		Category:  "AI/科技",
		Published: from.Add(time.Hour),
	}
	fetchAll := func(ctx context.Context, cfg *config.Config, since, until time.Time) ([]sourceFetchResult, []FailedSource, error) {
		return []sourceFetchResult{{
			Source:     config.Source{Name: ordinary.Source, Type: config.SourceTypeRSS, Category: ordinary.Category},
			Candidates: []fetchedCandidate{{Article: ordinary}},
		}}, nil, nil
	}
	cfg := &config.Config{
		Keywords: []string{"Codex"},
		Output:   config.OutputCfg{Dir: dir},
		XAccounts: config.XAccountsConfig{
			Enabled:            true,
			AccountsPath:       filepath.Join(dir, "missing-accounts.ndjson"),
			SearchesPath:       filepath.Join(dir, "missing-searches.ndjson"),
			Category:           "AI/科技",
			RefreshWaitTimeout: time.Millisecond,
		},
	}

	result, err := fetchWindowOrdinaryDetailedContext(context.Background(), cfg, from, to, false, true, fetchAll)
	if err != nil {
		t.Fatalf("fetchWindowOrdinaryDetailedContext() error = %v", err)
	}
	ordinary.SourceRole = model.SourceRoleOriginal
	if !reflect.DeepEqual(result.Articles, []model.Article{ordinary}) {
		t.Fatalf("Articles = %#v, want only ordinary source", result.Articles)
	}
	if len(result.Failed) != 0 {
		t.Fatalf("Failed = %#v, X inputs must not be read", result.Failed)
	}
}

func TestFetchWindowReturnsFailedSourcesWhenDedupErrors(t *testing.T) {
	dir := t.TempDir()
	canonicalDir := filepath.Join(dir, "output", "state")
	if err := os.MkdirAll(canonicalDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(canonicalDir, "seen.json"), []byte("{"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd() error = %v", err)
	}
	defer func() { _ = os.Chdir(cwd) }()
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("Chdir() error = %v", err)
	}

	from := time.Date(2026, 3, 18, 8, 0, 0, 0, time.UTC)
	to := from.Add(6 * time.Hour)
	fetchAll := func(ctx context.Context, cfg *config.Config, since, until time.Time) ([]sourceFetchResult, []FailedSource, error) {
		return []sourceFetchResult{{
			Source: config.Source{Name: "RSS", Type: config.SourceTypeRSS, Category: "AI/科技"},
			Candidates: []fetchedCandidate{{
				Article:         model.Article{Title: "story", Link: "https://example.com/a", Published: from.Add(time.Hour)},
				MatchedKeywords: []string{"AI"},
			}},
		}}, []FailedSource{{Name: "Reddit", Err: errors.New("403")}}, nil
	}

	_, failed, err := fetchWindowContext(context.Background(), &config.Config{}, from, to, true, false, fetchAll)
	if err == nil {
		t.Fatalf("FetchWindow() error = nil, want error")
	}
	if !strings.Contains(err.Error(), "parse seen store") {
		t.Fatalf("FetchWindow() error = %q, want parse seen store error", err.Error())
	}
	if len(failed) != 1 || failed[0].Name != "Reddit" {
		t.Fatalf("failed = %#v, want failed source preserved", failed)
	}
}

func TestFetchWindowFiltersCandidatesAndPreservesFailures(t *testing.T) {
	from := time.Date(2026, 3, 18, 8, 0, 0, 0, time.UTC)
	to := from.Add(6 * time.Hour)
	cfg := &config.Config{Output: config.OutputCfg{Dir: "output"}, Sources: []config.Source{
		{Name: "RSS", Type: config.SourceTypeRSS, Category: "AI/科技"},
		{Name: "HN", Type: config.SourceTypeHackerNews, Category: "AI/科技"},
	}}

	fetchAll := func(ctx context.Context, cfg *config.Config, since, until time.Time) ([]sourceFetchResult, []FailedSource, error) {
		return []sourceFetchResult{{
			Source: config.Source{Name: "RSS", Type: config.SourceTypeRSS, Category: "AI/科技"},
			Candidates: []fetchedCandidate{
				{Article: model.Article{Title: "miss keyword", Link: "https://example.com/miss", Source: "RSS", Category: "AI/科技", Published: from.Add(time.Hour)}},
				{Article: model.Article{Title: "out window", Link: "https://example.com/window", Source: "RSS", Category: "AI/科技", Published: to.Add(time.Minute)}, MatchedKeywords: []string{"AI"}},
				{Article: model.Article{Title: "include", Link: "https://example.com/include", Source: "RSS", Category: "AI/科技", Published: from.Add(2 * time.Hour)}, MatchedKeywords: []string{"AI"}},
			},
		}}, []FailedSource{{Name: "HN", Err: errors.New("boom")}}, nil
	}

	articles, failed, err := fetchWindowContext(context.Background(), cfg, from, to, false, true, fetchAll)
	if err != nil {
		t.Fatalf("FetchWindow() error = %v", err)
	}
	if len(articles) != 1 || articles[0].Title != "include" {
		t.Fatalf("articles = %#v, want included article only", articles)
	}
	if len(failed) != 1 || failed[0].Name != "HN" {
		t.Fatalf("failed = %#v, want HN failure preserved", failed)
	}
}

func TestFetchWindowDetailedReturnsFilteredCandidates(t *testing.T) {
	from := time.Date(2026, 3, 18, 8, 0, 0, 0, time.UTC)
	to := from.Add(6 * time.Hour)
	cfg := &config.Config{Output: config.OutputCfg{Dir: "output"}, Sources: []config.Source{
		{Name: "RSS", Type: config.SourceTypeRSS, Category: "AI/科技"},
	}}

	fetchAll := func(ctx context.Context, cfg *config.Config, since, until time.Time) ([]sourceFetchResult, []FailedSource, error) {
		return []sourceFetchResult{{
			Source: config.Source{Name: "RSS", Type: config.SourceTypeRSS, Category: "AI/科技"},
			Candidates: []fetchedCandidate{
				{Article: model.Article{Title: "miss keyword", Link: "https://example.com/miss", Source: "RSS", Category: "AI/科技", Published: from.Add(time.Hour)}},
				{Article: model.Article{Title: "out window miss", Link: "https://example.com/out-miss", Source: "RSS", Category: "AI/科技", Published: to.Add(time.Minute)}},
				{Article: model.Article{Title: "include", Link: "https://example.com/include", Source: "RSS", Category: "AI/科技", Published: from.Add(2 * time.Hour)}, MatchedKeywords: []string{"AI"}},
			},
		}}, []FailedSource{{Name: "HN", Err: errors.New("boom")}}, nil
	}

	result, err := fetchWindowDetailedContext(context.Background(), cfg, from, to, false, true, fetchAll)
	if err != nil {
		t.Fatalf("fetchWindowDetailedContext() error = %v", err)
	}
	if len(result.Articles) != 1 || result.Articles[0].Title != "include" {
		t.Fatalf("result.Articles = %#v, want included article only", result.Articles)
	}
	if len(result.FilteredArticles) != 1 || result.FilteredArticles[0].Title != "miss keyword" {
		t.Fatalf("result.FilteredArticles = %#v, want in-window keyword miss only", result.FilteredArticles)
	}
	if len(result.Failed) != 1 || result.Failed[0].Name != "HN" {
		t.Fatalf("result.Failed = %#v, want HN failure preserved", result.Failed)
	}
}

func TestFetchWindowDetailedAppliesCategoryFiltersExcludesSourceLimitsAndStats(t *testing.T) {
	from := time.Date(2026, 3, 18, 8, 0, 0, 0, time.UTC)
	to := from.Add(6 * time.Hour)
	cfg := &config.Config{
		Output:   config.OutputCfg{Dir: "output"},
		Keywords: []string{"AI"},
		Sources: []config.Source{
			{Name: "Hacker News", Type: config.SourceTypeHackerNews, Category: "AI/科技"},
			{Name: "中新网财经", Type: config.SourceTypeRSS, Category: "新闻财经"},
		},
		Filters: config.FiltersConfig{
			Categories: map[string]config.CategoryFilterConfig{
				"新闻财经": {
					IncludeKeywords: []string{"央行"},
					ExcludeKeywords: []string{"台风"},
				},
			},
			Sources: map[string]config.SourceFilterConfig{
				"Hacker News": {MaxArticles: 1},
			},
		},
	}
	fetchAll := func(ctx context.Context, cfg *config.Config, since, until time.Time) ([]sourceFetchResult, []FailedSource, error) {
		return []sourceFetchResult{
			{
				Source: config.Source{Name: "Hacker News", Type: config.SourceTypeHackerNews, Category: "AI/科技"},
				Candidates: []fetchedCandidate{
					{Article: model.Article{Title: "AI older", Link: "https://example.com/old", Source: "Hacker News", Category: "AI/科技", Published: from.Add(time.Hour)}},
					{Article: model.Article{Title: "AI newer", Link: "https://example.com/new", Source: "Hacker News", Category: "AI/科技", Published: from.Add(2 * time.Hour)}},
				},
			},
			{
				Source: config.Source{Name: "中新网财经", Type: config.SourceTypeRSS, Category: "新闻财经"},
				Candidates: []fetchedCandidate{
					{Article: model.Article{Title: "央行释放流动性", Link: "https://example.com/pbc", Source: "中新网财经", Category: "新闻财经", Published: from.Add(3 * time.Hour)}},
					{Article: model.Article{Title: "OpenAI 公司动态", Link: "https://example.com/ai", Source: "中新网财经", Category: "新闻财经", Published: from.Add(4 * time.Hour)}},
					{Article: model.Article{Title: "央行回应台风影响", Link: "https://example.com/storm", Source: "中新网财经", Category: "新闻财经", Published: from.Add(5 * time.Hour)}},
				},
			},
		}, nil, nil
	}

	result, err := fetchWindowDetailedContext(context.Background(), cfg, from, to, false, true, fetchAll)
	if err != nil {
		t.Fatalf("fetchWindowDetailedContext() error = %v", err)
	}
	if got := fetchTestArticleTitles(result.Articles); !reflect.DeepEqual(got, []string{"央行释放流动性", "AI newer"}) {
		t.Fatalf("Articles titles = %#v", got)
	}
	if got := fetchTestArticleTitles(result.FilteredArticles); !reflect.DeepEqual(got, []string{"央行回应台风影响", "OpenAI 公司动态", "AI older"}) {
		t.Fatalf("Filtered titles = %#v", got)
	}

	statsBySource := map[string]model.SourceStatsEntry{}
	for _, entry := range result.SourceStats.Sources {
		statsBySource[entry.Source] = entry
	}
	hn := statsBySource["Hacker News"]
	if hn.Fetched != 2 || hn.KeywordMatched != 2 || hn.FilteredSourceLimit != 1 || hn.AcceptedBeforeDedup != 1 || hn.AcceptedAfterDedup != 1 {
		t.Fatalf("Hacker News stats = %#v", hn)
	}
	finance := statsBySource["中新网财经"]
	if finance.Fetched != 3 || finance.KeywordMatched != 2 || finance.FilteredKeywordMiss != 1 || finance.FilteredExcluded != 1 || finance.AcceptedBeforeDedup != 1 {
		t.Fatalf("finance stats = %#v", finance)
	}
	if result.SourceStats.Totals.Fetched != 5 || result.SourceStats.Totals.Filtered != 3 || result.SourceStats.Totals.AcceptedAfterDedup != 2 {
		t.Fatalf("totals = %#v", result.SourceStats.Totals)
	}
}

func TestSourceLimitRanksImportantOlderArticleAndKeepsSourcesIndependent(t *testing.T) {
	from := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(24 * time.Hour)
	cfg := &config.Config{
		Output:   config.OutputCfg{Dir: t.TempDir()},
		Keywords: []string{"AI", "OpenAI"},
		Filters: config.FiltersConfig{Sources: map[string]config.SourceFilterConfig{
			"limited": {MaxArticles: 1, ExcludeKeywords: []string{"blocked"}},
			"other":   {MaxArticles: 1},
		}},
	}
	fetchAll := func(context.Context, *config.Config, time.Time, time.Time) ([]sourceFetchResult, []FailedSource, error) {
		return []sourceFetchResult{
			{Source: config.Source{Name: "limited"}, Candidates: []fetchedCandidate{
				{Article: model.Article{Title: "AI blocked data breach", Link: "excluded", Source: "limited", Published: from.Add(21 * time.Hour)}},
				{Article: model.Article{Title: "OpenAI 数据泄露后官方回应", Link: "old-important", Source: "limited", Published: from.Add(time.Hour)}},
				{Article: model.Article{Title: "AI routine update", Link: "new-routine", Source: "limited", Published: from.Add(20 * time.Hour)}},
				{Article: model.Article{Title: "AI out of window", Link: "out-window", Source: "limited", Published: to.Add(time.Hour)}},
			}},
			{Source: config.Source{Name: "other"}, Candidates: []fetchedCandidate{
				{Article: model.Article{Title: "AI other source update", Link: "other-new", Source: "other", Published: from.Add(19 * time.Hour)}},
				{Article: model.Article{Title: "AI other source older", Link: "other-old", Source: "other", Published: from.Add(2 * time.Hour)}},
			}},
			{Source: config.Source{Name: "unlimited"}, Candidates: []fetchedCandidate{
				{Article: model.Article{Title: "AI unlimited one", Link: "unlimited-one", Source: "unlimited", Published: from.Add(18 * time.Hour)}},
				{Article: model.Article{Title: "AI unlimited two", Link: "unlimited-two", Source: "unlimited", Published: from.Add(17 * time.Hour)}},
			}},
		}, nil, nil
	}

	result, err := fetchWindowDetailedContext(context.Background(), cfg, from, to, false, true, fetchAll)
	if err != nil {
		t.Fatalf("fetchWindowDetailedContext() error = %v", err)
	}
	if got, want := fetchTestArticleTitles(result.Articles), []string{"AI other source update", "AI unlimited one", "AI unlimited two", "OpenAI 数据泄露后官方回应"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Articles titles = %#v, want %#v", got, want)
	}
	if got, want := fetchTestArticleTitles(result.FilteredArticles), []string{"AI blocked data breach", "AI routine update", "AI other source older"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Filtered titles = %#v, want %#v", got, want)
	}
	if result.SourceStats.Totals.AcceptedBeforeDedup != 4 || result.SourceStats.Totals.FilteredSourceLimit != 2 || result.SourceStats.Totals.Filtered != 3 {
		t.Fatalf("stats totals = %#v", result.SourceStats.Totals)
	}
}

func TestSourceLimitBreaksScoreTiesByNewerPublication(t *testing.T) {
	newest := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	articles := []model.Article{
		{Title: "older", Summary: "OpenAI", Source: "limited", Published: newest.Add(-10 * time.Hour)},
		{Title: "newer", Source: "limited", Published: newest},
	}
	filters := newFilterContext(&config.Config{Keywords: []string{"OpenAI"}, Filters: config.FiltersConfig{Sources: map[string]config.SourceFilterConfig{"limited": {MaxArticles: 1}}}})
	stats := newSourceStatsAccumulator(filters.cfg, time.Time{}, newest)
	accepted, filtered := applySourceLimits(articles, nil, filters, stats)
	if len(accepted) != 1 || accepted[0].Title != "newer" || len(filtered) != 1 || filtered[0].Title != "older" {
		t.Fatalf("applySourceLimits() accepted=%#v filtered=%#v", accepted, filtered)
	}
}

func TestFilterCandidateRequiresStrongOrEnoughWeakKeywords(t *testing.T) {
	cfg := &config.Config{Filters: config.FiltersConfig{Categories: map[string]config.CategoryFilterConfig{
		"AI/科技": {
			IncludeKeywords:       []string{"OpenAI"},
			WeakKeywords:          []string{"Google", "模型", "开源"},
			MinWeakKeywordMatches: 2,
		},
	}}}
	filters := newFilterContext(cfg)
	tests := []struct {
		name    string
		title   string
		matched bool
	}{
		{name: "strong", title: "OpenAI 发布新能力", matched: true},
		{name: "single weak", title: "Google 发布搜索更新", matched: false},
		{name: "two weak", title: "Google 发布开源模型", matched: true},
		{name: "none", title: "普通消费电子新闻", matched: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			matched, _ := filterCandidate(model.Article{Category: "AI/科技", Title: tc.title}, config.Source{}, filters)
			if got := len(matched) > 0; got != tc.matched {
				t.Fatalf("matched = %v (%v), want %v", got, matched, tc.matched)
			}
		})
	}
}

func TestFilterCandidateDefaultsToTwoWeakKeywords(t *testing.T) {
	cfg := &config.Config{Filters: config.FiltersConfig{Categories: map[string]config.CategoryFilterConfig{
		"新闻财经": {WeakKeywords: []string{"企业", "投资"}},
	}}}
	filters := newFilterContext(cfg)
	matched, _ := filterCandidate(model.Article{Category: "新闻财经", Title: "企业增加投资"}, config.Source{}, filters)
	if !reflect.DeepEqual(matched, []string{"企业", "投资"}) {
		t.Fatalf("matched = %v", matched)
	}
}

func TestFetchWindowDetailedDoesNotMarkFilteredCandidatesSeen(t *testing.T) {
	from := time.Date(2026, 3, 18, 8, 0, 0, 0, time.UTC)
	to := from.Add(6 * time.Hour)
	cfg := &config.Config{Output: config.OutputCfg{Dir: t.TempDir()}, Sources: []config.Source{
		{Name: "RSS", Type: config.SourceTypeRSS, Category: "AI/科技"},
	}}

	fetchAll := func(ctx context.Context, cfg *config.Config, since, until time.Time) ([]sourceFetchResult, []FailedSource, error) {
		return []sourceFetchResult{{
			Source: config.Source{Name: "RSS", Type: config.SourceTypeRSS, Category: "AI/科技"},
			Candidates: []fetchedCandidate{
				{Article: model.Article{Title: "miss keyword", Link: "https://example.com/miss", Source: "RSS", Category: "AI/科技", Published: from.Add(time.Hour)}},
				{Article: model.Article{Title: "include", Link: "https://example.com/include", Source: "RSS", Category: "AI/科技", Published: from.Add(2 * time.Hour)}, MatchedKeywords: []string{"AI"}},
			},
		}}, nil, nil
	}

	result, err := fetchWindowDetailedContext(context.Background(), cfg, from, to, true, false, fetchAll)
	if err != nil {
		t.Fatalf("fetchWindowDetailedContext() error = %v", err)
	}
	if len(result.Articles) != 1 || result.Articles[0].Link != "https://example.com/include" {
		t.Fatalf("result.Articles = %#v, want accepted article", result.Articles)
	}
	if len(result.FilteredArticles) != 1 || result.FilteredArticles[0].Link != "https://example.com/miss" {
		t.Fatalf("result.FilteredArticles = %#v, want filtered article", result.FilteredArticles)
	}

	data, err := os.ReadFile(filepath.Join(cfg.Output.Dir, "state", "seen.json"))
	if err != nil {
		t.Fatalf("ReadFile(seen.json) error = %v", err)
	}
	seen := string(data)
	if !strings.Contains(seen, "https://example.com/include") {
		t.Fatalf("seen.json = %s, want accepted article", seen)
	}
	if strings.Contains(seen, "https://example.com/miss") {
		t.Fatalf("seen.json = %s, filtered article should not be marked seen", seen)
	}
}

func TestFetchWindowDedupsAcceptedCandidates(t *testing.T) {
	from := time.Date(2026, 3, 18, 8, 0, 0, 0, time.UTC)
	to := from.Add(6 * time.Hour)
	cfg := &config.Config{Output: config.OutputCfg{Dir: "output"}, Sources: []config.Source{{Name: "RSS", Type: config.SourceTypeRSS, Category: "AI/科技"}}}

	fetchAll := func(ctx context.Context, cfg *config.Config, since, until time.Time) ([]sourceFetchResult, []FailedSource, error) {
		return []sourceFetchResult{{
			Source: config.Source{Name: "RSS", Type: config.SourceTypeRSS, Category: "AI/科技"},
			Candidates: []fetchedCandidate{
				{Article: model.Article{Title: "first", Link: "https://example.com/dup", Source: "RSS", Category: "AI/科技", Published: from.Add(2 * time.Hour)}, MatchedKeywords: []string{"AI"}},
				{Article: model.Article{Title: "second", Link: "https://example.com/dup", Source: "RSS", Category: "AI/科技", Published: from.Add(time.Hour)}, MatchedKeywords: []string{"AI"}},
			},
		}}, nil, nil
	}

	articles, failed, err := fetchWindowContext(context.Background(), cfg, from, to, false, true, fetchAll)
	if err != nil {
		t.Fatalf("FetchWindow() error = %v", err)
	}
	if len(failed) != 0 {
		t.Fatalf("failed = %#v, want no failed sources", failed)
	}
	if len(articles) != 1 || articles[0].Title != "first" {
		t.Fatalf("articles = %#v, want first article only", articles)
	}
}

func TestFetchWindowIncludesDocsPageCandidate(t *testing.T) {
	from := time.Date(2026, 4, 7, 0, 0, 0, 0, time.UTC)
	to := from.Add(24 * time.Hour)
	cfg := &config.Config{Output: config.OutputCfg{Dir: "output"}, Sources: []config.Source{{Name: "GLM Docs", Type: config.SourceTypeDocsPage, Category: "AI/科技", URL: "https://example.com/glm"}}}
	fetchers := stubSourceFetchers()
	fetchers.docsPage = func(ctx context.Context, src config.Source, keywords []string, since time.Time) (sourceFetchResult, error) {
		return sourceFetchResult{
			Source: src,
			Candidates: []fetchedCandidate{{
				Article:         model.Article{Title: "GLM-4.5 发布", Link: "https://example.com/glm", Source: "GLM Docs", Category: "AI/科技", Published: from.Add(3 * time.Hour)},
				MatchedKeywords: []string{"GLM"},
			}},
		}, nil
	}

	fetchAll := func(ctx context.Context, cfg *config.Config, since, until time.Time) ([]sourceFetchResult, []FailedSource, error) {
		return fetchAllSourcesDetailedWith(ctx, cfg, since, until, fetchers, sleepContext)
	}
	articles, failed, err := fetchWindowContext(context.Background(), cfg, from, to, false, true, fetchAll)
	if err != nil {
		t.Fatalf("FetchWindow() error = %v", err)
	}
	if len(failed) != 0 {
		t.Fatalf("failed = %#v, want no failed sources", failed)
	}
	if len(articles) != 1 || articles[0].Title != "GLM-4.5 发布" {
		t.Fatalf("articles = %#v, want included docs page article", articles)
	}
}

func TestFetchWindowRejectsUnacceptedDocsPageCandidate(t *testing.T) {
	from := time.Date(2026, 4, 7, 0, 0, 0, 0, time.UTC)
	to := from.Add(24 * time.Hour)
	cfg := &config.Config{Output: config.OutputCfg{Dir: "output"}, Sources: []config.Source{{Name: "No Time", Type: config.SourceTypeDocsPage, Category: "AI/科技", URL: "https://example.com/no-time"}}}
	fetchers := stubSourceFetchers()
	fetchers.docsPage = func(ctx context.Context, src config.Source, keywords []string, since time.Time) (sourceFetchResult, error) {
		return sourceFetchResult{Source: src}, nil
	}

	fetchAll := func(ctx context.Context, cfg *config.Config, since, until time.Time) ([]sourceFetchResult, []FailedSource, error) {
		return fetchAllSourcesDetailedWith(ctx, cfg, since, until, fetchers, sleepContext)
	}
	articles, failed, err := fetchWindowContext(context.Background(), cfg, from, to, false, true, fetchAll)
	if err != nil {
		t.Fatalf("FetchWindow() error = %v", err)
	}
	if len(failed) != 0 {
		t.Fatalf("failed = %#v, want no failed sources", failed)
	}
	if len(articles) != 0 {
		t.Fatalf("articles = %#v, want no included articles", articles)
	}
}

func stubSourceFetchers() sourceFetchers {
	stub := func(ctx context.Context, src config.Source, keywords []string, since time.Time) (sourceFetchResult, error) {
		return sourceFetchResult{Source: src}, nil
	}
	return sourceFetchers{
		rss:        stub,
		hackernews: stub,
		reddit:     stub,
		docsPage:   stub,
		repoPage:   stub,
	}
}

func TestFetchWithRetryRejectsUnknownSourceType(t *testing.T) {
	src := config.Source{Name: "mystery", Type: "unknown"}
	_, err := fetchWithRetry(context.Background(), src, nil, time.Time{})
	if err == nil {
		t.Fatalf("fetchWithRetry() error = nil, want error")
	}
	if !strings.Contains(err.Error(), "mystery") || !strings.Contains(err.Error(), "unknown") {
		t.Fatalf("error = %q, want source name/type", err.Error())
	}
}

func TestRandomRedditDelayReturnsTwoToFourSeconds(t *testing.T) {
	for range 1000 {
		got := randomRedditDelay()
		if got < 2*time.Second || got > 4*time.Second {
			t.Fatalf("randomRedditDelay() = %v, want between 2s and 4s", got)
		}
	}
}

func TestClientFetchAllSourcesRetriesRedditSerially(t *testing.T) {
	attempts := 0
	client := NewClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		attempts++
		if attempts < maxRetries {
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Status:     "500 Internal Server Error",
				Body:       io.NopCloser(strings.NewReader("boom")),
				Header:     make(http.Header),
				Request:    req,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader(`{"data":{"children":[]}}`)),
			Header:     make(http.Header),
			Request:    req,
		}, nil
	})})

	sleep := func(context.Context, time.Duration) error { return nil }
	_, failed, err := fetchAllSourcesDetailedWith(context.Background(), &config.Config{Sources: []config.Source{{Name: "reddit", Type: config.SourceTypeReddit, URL: "https://example.com/reddit.json"}}}, time.Time{}, time.Now(), client.serialSourceFetchers(sleep), sleep)
	if err != nil {
		t.Fatalf("fetchAllSourcesDetailed() error = %v", err)
	}
	if attempts != maxRetries {
		t.Fatalf("attempts = %d, want %d", attempts, maxRetries)
	}
	if len(failed) != 0 {
		t.Fatalf("failed = %#v, want no failed sources", failed)
	}
}

func TestFetchRedditSourcesUsesInjectedGapAndKeepsOrder(t *testing.T) {
	var sleeps []time.Duration
	sleep := func(ctx context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}
	delay := func() time.Duration {
		return 3500 * time.Millisecond
	}

	var order []string
	fetchReddit := func(ctx context.Context, src config.Source, keywords []string, since time.Time) (sourceFetchResult, error) {
		order = append(order, src.Name)
		return sourceFetchResult{Source: src}, nil
	}

	sources := []config.Source{{Name: "r1"}, {Name: "r2"}, {Name: "r3"}}
	var failed []FailedSource
	fetchRedditSourcesSeriallyWith(context.Background(), sources, nil, time.Time{}, fetchReddit, sleep, redditSourceDelayOptions{fallback: delay, jitter: delay, maxWait: 10 * time.Second}, func(item FailedSource) {
		failed = append(failed, item)
	}, func(items sourceFetchResult) {})

	if strings.Join(order, ",") != "r1,r2,r3" {
		t.Fatalf("order = %v", order)
	}
	if len(sleeps) != 2 || sleeps[0] != 3500*time.Millisecond || sleeps[1] != 3500*time.Millisecond {
		t.Fatalf("sleeps = %v, want two 3.5s gaps", sleeps)
	}
}

func TestFetchRedditSourcesUsesRateLimitHeaderDelayWithJitter(t *testing.T) {
	var sleeps []time.Duration
	sleep := func(ctx context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}
	delays := redditSourceDelayOptions{
		fallback: func() time.Duration { return time.Minute },
		jitter:   func() time.Duration { return 3 * time.Second },
		maxWait:  2 * time.Minute,
	}

	var order []string
	fetchReddit := func(ctx context.Context, src config.Source, keywords []string, since time.Time) (sourceFetchResult, error) {
		order = append(order, src.Name)
		result := sourceFetchResult{Source: src}
		if src.Name == "r1" {
			result.RedditRateLimitWait = 53 * time.Second
		}
		return result, nil
	}

	var failed []FailedSource
	fetchRedditSourcesSeriallyWith(context.Background(), []config.Source{{Name: "r1"}, {Name: "r2"}}, nil, time.Time{}, fetchReddit, sleep, delays, func(item FailedSource) {
		failed = append(failed, item)
	}, func(sourceFetchResult) {})

	if strings.Join(order, ",") != "r1,r2" {
		t.Fatalf("order = %v", order)
	}
	if len(sleeps) != 1 || sleeps[0] != 56*time.Second {
		t.Fatalf("sleeps = %v, want one 56s rate-limit wait", sleeps)
	}
	if len(failed) != 0 {
		t.Fatalf("failed = %#v, want no failed sources", failed)
	}
}

func TestFetchRedditSourcesStopsWhenRateLimitWaitExceedsMax(t *testing.T) {
	var sleeps []time.Duration
	sleep := func(ctx context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}
	delays := redditSourceDelayOptions{
		fallback: func() time.Duration { return time.Minute },
		jitter:   func() time.Duration { return 3 * time.Second },
		maxWait:  2 * time.Minute,
	}

	var order []string
	fetchReddit := func(ctx context.Context, src config.Source, keywords []string, since time.Time) (sourceFetchResult, error) {
		order = append(order, src.Name)
		return sourceFetchResult{Source: src, RedditRateLimitWait: 119 * time.Second}, nil
	}

	var failed []FailedSource
	var results []sourceFetchResult
	fetchRedditSourcesSeriallyWith(context.Background(), []config.Source{{Name: "r1"}, {Name: "r2"}, {Name: "r3"}}, nil, time.Time{}, fetchReddit, sleep, delays, func(item FailedSource) {
		failed = append(failed, item)
	}, func(item sourceFetchResult) {
		results = append(results, item)
	})

	if strings.Join(order, ",") != "r1" {
		t.Fatalf("order = %v, want only first source fetched", order)
	}
	if len(results) != 1 || results[0].Source.Name != "r1" {
		t.Fatalf("results = %#v, want first source result", results)
	}
	if len(sleeps) != 0 {
		t.Fatalf("sleeps = %v, want no sleep when wait exceeds max", sleeps)
	}
	if len(failed) != 1 || failed[0].Name != "r2" || !strings.Contains(failed[0].Err.Error(), "exceeds max") {
		t.Fatalf("failed = %#v, want r2 exceeds max failure", failed)
	}
}

func TestFetchAllSourcesDetailedUsesConfiguredRetry(t *testing.T) {
	cfg := &config.Config{
		Fetch:   config.FetchConfig{RetryTimes: 2, RetryWaitTime: 750 * time.Millisecond},
		Sources: []config.Source{{Name: "RSS", Type: config.SourceTypeRSS}},
	}
	fetchers := stubSourceFetchers()
	attempts := 0
	fetchers.rss = func(ctx context.Context, src config.Source, keywords []string, since time.Time) (sourceFetchResult, error) {
		attempts++
		return sourceFetchResult{}, errors.New("temporary")
	}
	var sleeps []time.Duration
	sleep := func(ctx context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}

	_, failed, err := fetchAllSourcesDetailedWith(context.Background(), cfg, time.Now().Add(-time.Hour), time.Now(), fetchers, sleep)
	if err != nil {
		t.Fatalf("fetchAllSourcesDetailedWith() error = %v", err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
	if len(sleeps) != 1 || sleeps[0] != 750*time.Millisecond {
		t.Fatalf("sleeps = %v, want [750ms]", sleeps)
	}
	if len(failed) != 1 || failed[0].Name != "RSS" || failed[0].Err == nil {
		t.Fatalf("failed = %#v, want RSS failure", failed)
	}
}

func TestFetchRetryDelayUsesTieredBackoff(t *testing.T) {
	settings := fetchRetrySettings{wait: 3 * time.Second, backoffFactor: 3, maxWait: 12 * time.Second}
	if got := fetchRetryDelay(settings, 1); got != 3*time.Second {
		t.Fatalf("first retry delay = %v, want 3s", got)
	}
	if got := fetchRetryDelay(settings, 2); got != 9*time.Second {
		t.Fatalf("second retry delay = %v, want 9s", got)
	}
	if got := fetchRetryDelay(settings, 3); got != 12*time.Second {
		t.Fatalf("capped retry delay = %v, want 12s", got)
	}
}

func TestFetchWithRetryReturnsContextErrorWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := fetchWithRetry(ctx, config.Source{Name: "RSS", Type: config.SourceTypeRSS}, nil, time.Time{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("fetchWithRetry() error = %v, want context.Canceled", err)
	}
}

func TestFetchWithRetryStopsDuringRetrySleepWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	fetchers := stubSourceFetchers()
	fetchers.rss = func(ctx context.Context, src config.Source, keywords []string, since time.Time) (sourceFetchResult, error) {
		return sourceFetchResult{}, errors.New("temporary")
	}
	sleep := func(ctx context.Context, d time.Duration) error {
		cancel()
		return ctx.Err()
	}

	_, err := fetchWithRetryUsing(ctx, config.Source{Name: "RSS", Type: config.SourceTypeRSS}, nil, time.Time{}, fetchers, sleep)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("fetchWithRetry() error = %v, want context.Canceled", err)
	}
}

func TestFetchWindowContextReturnsContextError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, _, err := FetchWindowContext(ctx, &config.Config{}, time.Now().Add(-time.Hour), time.Now(), false, true)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("FetchWindowContext() error = %v, want context.Canceled", err)
	}
}

func TestFetchWindowContextReturnsContextErrorAfterFetchCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	from := time.Now().Add(-time.Hour)
	to := time.Now()
	cfg := &config.Config{Output: config.OutputCfg{Dir: t.TempDir()}}
	fetchAll := func(ctx context.Context, cfg *config.Config, since, until time.Time) ([]sourceFetchResult, []FailedSource, error) {
		cancel()
		return []sourceFetchResult{{
			Source: config.Source{Name: "RSS", Type: config.SourceTypeRSS},
			Candidates: []fetchedCandidate{{
				Article:         model.Article{Title: "story", Link: "https://example.com/a", Published: to},
				MatchedKeywords: []string{"AI"},
			}},
		}}, nil, nil
	}

	_, _, err := fetchWindowContext(ctx, cfg, from, to, true, false, fetchAll)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("FetchWindowContext() error = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.Output.Dir, "state", "seen.json")); !os.IsNotExist(err) {
		t.Fatalf("seen.json exists after cancelled fetch, err=%v", err)
	}
}

func TestFetchAllSourcesDetailedReturnsContextErrorAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	fetchers := stubSourceFetchers()
	fetchers.rss = func(ctx context.Context, src config.Source, keywords []string, since time.Time) (sourceFetchResult, error) {
		cancel()
		return sourceFetchResult{
			Source: src,
			Candidates: []fetchedCandidate{{
				Article:         model.Article{Title: "story", Link: "https://example.com/a", Published: time.Now()},
				MatchedKeywords: []string{"AI"},
			}},
		}, nil
	}

	_, _, err := fetchAllSourcesDetailedWith(ctx, &config.Config{Sources: []config.Source{{Name: "RSS", Type: config.SourceTypeRSS}}}, time.Now().Add(-time.Hour), time.Now(), fetchers, sleepContext)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("fetchAllSourcesDetailed() error = %v, want context.Canceled", err)
	}
}

func TestFetchRedditSourcesStopsDuringGapWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var order []string
	fetchReddit := func(ctx context.Context, src config.Source, keywords []string, since time.Time) (sourceFetchResult, error) {
		order = append(order, src.Name)
		return sourceFetchResult{Source: src}, nil
	}
	sleep := func(ctx context.Context, d time.Duration) error {
		cancel()
		return ctx.Err()
	}
	delay := func() time.Duration {
		return 3 * time.Second
	}

	var failed []FailedSource
	fetchRedditSourcesSeriallyWith(ctx, []config.Source{{Name: "r1"}, {Name: "r2"}}, nil, time.Time{}, fetchReddit, sleep, redditSourceDelayOptions{fallback: delay, jitter: delay, maxWait: 10 * time.Second}, func(item FailedSource) {
		failed = append(failed, item)
	}, func(sourceFetchResult) {})

	if strings.Join(order, ",") != "r1" {
		t.Fatalf("order = %v, want only first source fetched", order)
	}
	if len(failed) != 1 || !errors.Is(failed[0].Err, context.Canceled) {
		t.Fatalf("failed = %#v, want context.Canceled failure", failed)
	}
}

func TestFetchAllSourcesSerializesRedditByType(t *testing.T) {
	var order []string
	fetchers := stubSourceFetchers()
	fetchers.reddit = func(ctx context.Context, src config.Source, keywords []string, since time.Time) (sourceFetchResult, error) {
		order = append(order, src.Name)
		return sourceFetchResult{Source: src}, nil
	}
	fetchers.rss = func(ctx context.Context, src config.Source, keywords []string, since time.Time) (sourceFetchResult, error) {
		return sourceFetchResult{Source: src}, nil
	}
	sleep := func(context.Context, time.Duration) error { return nil }

	cfg := &config.Config{Sources: []config.Source{
		{Name: "reddit-1", Type: config.SourceTypeReddit, URL: "https://api.example.com/reddit1"},
		{Name: "reddit-2", Type: config.SourceTypeReddit, URL: "https://api.example.com/reddit2"},
	}}

	_, _, err := fetchAllSourcesDetailedWith(context.Background(), cfg, time.Time{}, time.Now(), fetchers, sleep)
	if err != nil {
		t.Fatalf("fetchAllSourcesDetailed() error = %v", err)
	}
	if strings.Join(order, ",") != "reddit-1,reddit-2" {
		t.Fatalf("order = %v", order)
	}
}

func TestFetchAllSourcesUsesConfiguredRedditSourceGap(t *testing.T) {
	fetchers := stubSourceFetchers()
	var rssSources []string
	fetchers.rss = func(ctx context.Context, src config.Source, keywords []string, since time.Time) (sourceFetchResult, error) {
		rssSources = append(rssSources, src.Name)
		return sourceFetchResult{Source: src}, nil
	}
	var sleeps []time.Duration
	sleep := func(ctx context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}

	cfg := &config.Config{
		Fetch: config.FetchConfig{
			RedditSourceDelayMin: time.Minute,
			RedditSourceDelayMax: 70 * time.Second,
		},
		Sources: []config.Source{
			{Name: "Reddit Singularity", Type: config.SourceTypeRSS, URL: "https://www.reddit.com/r/singularity/.rss"},
			{Name: "Reddit WorldNews", Type: config.SourceTypeRSS, URL: "https://www.reddit.com/r/worldnews/.rss"},
		},
	}

	_, failed, err := fetchAllSourcesDetailedWith(context.Background(), cfg, time.Time{}, time.Now(), fetchers, sleep)
	if err != nil {
		t.Fatalf("fetchAllSourcesDetailed() error = %v", err)
	}
	if len(failed) != 0 {
		t.Fatalf("failed = %#v, want no failed sources", failed)
	}
	if strings.Join(rssSources, ",") != "Reddit Singularity,Reddit WorldNews" {
		t.Fatalf("rssSources = %v", rssSources)
	}
	if len(sleeps) != 1 || sleeps[0] < time.Minute || sleeps[0] > 70*time.Second {
		t.Fatalf("sleeps = %v, want one gap between 1m and 1m10s", sleeps)
	}
}

func TestFetchAllSourcesSerializesRedditRSSByHost(t *testing.T) {
	fetchers := stubSourceFetchers()
	var rssSources []string
	fetchers.rss = func(ctx context.Context, src config.Source, keywords []string, since time.Time) (sourceFetchResult, error) {
		rssSources = append(rssSources, src.Name)
		return sourceFetchResult{Source: src}, nil
	}
	fetchers.reddit = func(ctx context.Context, src config.Source, keywords []string, since time.Time) (sourceFetchResult, error) {
		t.Fatalf("reddit fetcher called for RSS source %q", src.Name)
		return sourceFetchResult{}, nil
	}
	var sleeps []time.Duration
	sleep := func(ctx context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}

	cfg := &config.Config{Sources: []config.Source{
		{Name: "Reddit Singularity", Type: config.SourceTypeRSS, URL: "https://www.reddit.com/r/singularity/.rss"},
		{Name: "Reddit WorldNews", Type: config.SourceTypeRSS, URL: "https://www.reddit.com/r/worldnews/.rss"},
	}}

	_, failed, err := fetchAllSourcesDetailedWith(context.Background(), cfg, time.Time{}, time.Now(), fetchers, sleep)
	if err != nil {
		t.Fatalf("fetchAllSourcesDetailed() error = %v", err)
	}
	if len(failed) != 0 {
		t.Fatalf("failed = %#v, want no failed sources", failed)
	}
	if strings.Join(rssSources, ",") != "Reddit Singularity,Reddit WorldNews" {
		t.Fatalf("rssSources = %v", rssSources)
	}
	if len(sleeps) != 1 || sleeps[0] < 2*time.Second || sleeps[0] > 4*time.Second {
		t.Fatalf("sleeps = %v, want one gap between 2s and 4s", sleeps)
	}
}
