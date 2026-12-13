package fetcher

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/walker1211/news-briefing/internal/config"
)

type arcticTestPost struct {
	id    string
	epoch int64
}

func arcticTestRSS(w http.ResponseWriter, posts []arcticTestPost) {
	var body strings.Builder
	body.WriteString(`<rss version="2.0"><channel><title>Reddit</title>`)
	for _, p := range posts {
		fmt.Fprintf(&body, `<item><title>AI %s</title><link>https://www.reddit.com/r/singularity/comments/%s/original_slug/</link><pubDate>%s</pubDate><description>%s</description></item>`, p.id, p.id, time.Unix(p.epoch, 0).UTC().Format(time.RFC1123Z), html.EscapeString("AI post"))
	}
	body.WriteString(`</channel></rss>`)
	_, _ = w.Write([]byte(body.String()))
}

func arcticTestSource(endpoint string) config.Source {
	return config.Source{Name: "Reddit Singularity", URL: endpoint + "?subreddit=singularity", Category: "AI/科技", SourceRole: "radar"}
}

func TestArcticShiftPagesWindowAndDeduplicatesBoundary(t *testing.T) {
	var requests atomic.Int32
	var data []arcticTestPost
	for n := 0; n < 61; n++ {
		data = append(data, arcticTestPost{strconv.FormatInt(int64(1000+n), 36), int64(200 - n/2)})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		q := r.URL.Query()
		if q.Get("sort") != "desc" || q.Get("format") != "rss" {
			t.Errorf("unexpected query %v", q)
		}
		low, _ := strconv.ParseInt(q.Get("after"), 10, 64)
		high, _ := strconv.ParseInt(q.Get("before"), 10, 64)
		limit, _ := strconv.Atoi(q.Get("limit"))
		var page []arcticTestPost
		for _, p := range data {
			if p.epoch > low && p.epoch < high {
				page = append(page, p)
			}
			if len(page) == limit {
				break
			}
		}
		arcticTestRSS(w, page)
	}))
	defer server.Close()
	result, err := NewClient(server.Client()).fetchArcticShift(context.Background(), arcticTestSource(server.URL), []string{"AI"}, time.Unix(170, 0), time.Unix(200, 0))
	if err != nil {
		t.Fatal(err)
	}
	if result.FetchedCount != 59 || len(result.Candidates) != 59 || requests.Load() < 3 {
		t.Fatalf("count=%d candidates=%d requests=%d", result.FetchedCount, len(result.Candidates), requests.Load())
	}
	seen := map[string]bool{}
	for _, candidate := range result.Candidates {
		a := candidate.Article
		if seen[a.Link] || !strings.HasSuffix(a.Link, "/original_slug/") || a.Published.Unix() < 170 || a.Published.Unix() >= 200 || a.Source != "Reddit Singularity" || a.SourceRole != "radar" || len(candidate.MatchedKeywords) != 1 {
			t.Fatalf("invalid candidate %+v", candidate)
		}
		seen[a.Link] = true
	}
}

func TestArcticShiftSplitsOnlyUnreadRangeAfterTimeout(t *testing.T) {
	var queries [][2]int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("sort") == "asc" {
			http.Error(w, "query timeout", 422)
			return
		}
		low, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
		low++
		high, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
		queries = append(queries, [2]int64{low, high})
		if high-low > 4 {
			w.WriteHeader(422)
			_, _ = w.Write([]byte(`{"error":"Query timed out"}`))
			return
		}
		var page []arcticTestPost
		for epoch := high - 1; epoch >= low; epoch-- {
			page = append(page, arcticTestPost{strconv.FormatInt(epoch, 36), epoch})
		}
		arcticTestRSS(w, page)
	}))
	defer server.Close()
	result, err := NewClient(server.Client()).fetchArcticShift(context.Background(), arcticTestSource(server.URL), nil, time.Unix(100, 0), time.Unix(116, 0))
	if err != nil || result.FetchedCount != 16 {
		t.Fatalf("count %d err %v", result.FetchedCount, err)
	}
	if len(queries) != 7 {
		t.Fatalf("queries=%v", queries)
	}
}

func TestArcticShiftSaturatedSecondExpandsOrFails(t *testing.T) {
	for _, count := range []int{40, 100} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			var expanded bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				low, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
				high, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
				limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
				if limit == 100 {
					expanded = true
				}
				var page []arcticTestPost
				if low < 105 && high > 105 {
					for n := 0; n < count && n < limit; n++ {
						page = append(page, arcticTestPost{strconv.FormatInt(int64(1000+n), 36), 105})
					}
				}
				arcticTestRSS(w, page)
			}))
			defer server.Close()
			result, err := NewClient(server.Client()).fetchArcticShift(context.Background(), arcticTestSource(server.URL), nil, time.Unix(100, 0), time.Unix(110, 0))
			if !expanded {
				t.Fatal("same-second query was not expanded")
			}
			if count == 100 {
				if err == nil || len(result.Candidates) != 0 || !strings.Contains(err.Error(), "incomplete") {
					t.Fatalf("partial success result=%+v err=%v", result, err)
				}
			} else if err != nil || result.FetchedCount != count {
				t.Fatalf("count=%d err=%v", result.FetchedCount, err)
			}
		})
	}
}

func TestArcticShiftErrorsDoNotReturnPartialWindow(t *testing.T) {
	for _, status := range []int{422, 429, 403} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(status)
				_, _ = w.Write([]byte("Query timeout"))
			}))
			defer server.Close()
			result, err := NewClient(server.Client()).fetchArcticShift(context.Background(), arcticTestSource(server.URL), nil, time.Unix(100, 0), time.Unix(101, 0))
			if err == nil || !strings.Contains(err.Error(), "incomplete") || len(result.Candidates) != 0 || (status != 422 && calls.Load() != 1) || strings.Contains(err.Error(), server.URL) {
				t.Fatalf("result=%+v err=%v calls=%d", result, err, calls.Load())
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := NewClient(nil).fetchArcticShift(ctx, arcticTestSource("https://example.com"), nil, time.Unix(100, 0), time.Unix(200, 0))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel error=%v", err)
	}
}

func TestArcticShiftRejectsInvalidPosts(t *testing.T) {
	for _, item := range []string{
		`<title>AI</title><link>https://www.reddit.com/r/worldnews/comments/abc/</link><pubDate>Thu, 01 Jan 1970 00:01:45 +0000</pubDate>`,
		`<title>AI</title><link>https://www.reddit.com/r/singularity/comments/abc/</link>`,
		`<title>AI</title><link>https://example.com/r/singularity/comments/abc/</link><pubDate>Thu, 01 Jan 1970 00:01:45 +0000</pubDate>`,
	} {
		t.Run(item, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`<rss version="2.0"><channel><title>Reddit</title><item>` + item + `</item></channel></rss>`))
			}))
			defer server.Close()
			result, err := NewClient(server.Client()).fetchArcticShift(context.Background(), arcticTestSource(server.URL), nil, time.Unix(100, 0), time.Unix(110, 0))
			if err == nil || len(result.Candidates) != 0 {
				t.Fatalf("result=%+v err=%v", result, err)
			}
		})
	}
}

func TestArcticShiftTransportTimeoutSplitsAndRequestBudgetStops(t *testing.T) {
	var requests atomic.Int32
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Query().Get("sort") == "asc" {
			return nil, context.DeadlineExceeded
		}
		requests.Add(1)
		low, _ := strconv.ParseInt(req.URL.Query().Get("after"), 10, 64)
		high, _ := strconv.ParseInt(req.URL.Query().Get("before"), 10, 64)
		if high-(low+1) > 1 {
			return nil, context.DeadlineExceeded
		}
		response := httptest.NewRecorder()
		arcticTestRSS(response, []arcticTestPost{{strconv.FormatInt(low+1, 36), low + 1}})
		return response.Result(), nil
	})
	client := NewClient(&http.Client{Transport: transport})
	result, err := client.fetchArcticShift(context.Background(), arcticTestSource("https://example.com"), nil, time.Unix(100, 0), time.Unix(104, 0))
	if err != nil || result.FetchedCount != 4 || requests.Load() != 7 {
		t.Fatalf("count=%d requests=%d err=%v", result.FetchedCount, requests.Load(), err)
	}
	reader := arcticWindowReader{requests: arcticMaxRequests}
	_, err = reader.page(context.Background(), 100, 110, 25, false)
	if err == nil || !strings.Contains(err.Error(), "request limit") {
		t.Fatalf("budget error=%v", err)
	}
}

func TestArcticShiftFailureAfterPageDiscardsPartialResults(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) > 1 {
			w.WriteHeader(429)
			return
		}
		var posts []arcticTestPost
		for epoch := int64(199); epoch >= 175; epoch-- {
			posts = append(posts, arcticTestPost{strconv.FormatInt(epoch, 36), epoch})
		}
		arcticTestRSS(w, posts)
	}))
	defer server.Close()
	result, err := NewClient(server.Client()).fetchArcticShift(context.Background(), arcticTestSource(server.URL), nil, time.Unix(100, 0), time.Unix(200, 0))
	if err == nil || !strings.Contains(err.Error(), "429") || len(result.Candidates) != 0 || result.FetchedCount != 0 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestArcticShiftFullPageOnExclusiveEndFailsWithoutAdvancing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var posts []arcticTestPost
		for n := 0; n < 25; n++ {
			posts = append(posts, arcticTestPost{strconv.FormatInt(int64(1000+n), 36), 110})
		}
		arcticTestRSS(w, posts)
	}))
	defer server.Close()
	result, err := NewClient(server.Client()).fetchArcticShift(context.Background(), arcticTestSource(server.URL), nil, time.Unix(100, 0), time.Unix(110, 0))
	if err == nil || !strings.Contains(err.Error(), "does not advance") || len(result.Candidates) != 0 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestArcticShiftPageDuplicatesKeepRawPaginationLength(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var posts []arcticTestPost
		if calls.Add(1) == 1 {
			for n := 0; n < 25; n++ {
				posts = append(posts, arcticTestPost{"duplicate", 109})
			}
		} else {
			posts = []arcticTestPost{{"older", 105}}
		}
		arcticTestRSS(w, posts)
	}))
	defer server.Close()
	result, err := NewClient(server.Client()).fetchArcticShift(context.Background(), arcticTestSource(server.URL), nil, time.Unix(100, 0), time.Unix(120, 0))
	if err != nil || result.FetchedCount != 2 || calls.Load() != 2 {
		t.Fatalf("count=%d requests=%d err=%v", result.FetchedCount, calls.Load(), err)
	}
}

func TestArcticShiftHTTPTimeoutsSplit(t *testing.T) {
	for _, status := range []int{408, 504} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					w.WriteHeader(status)
					return
				}
				if r.URL.Query().Get("sort") == "asc" {
					http.Error(w, "query timeout", 422)
					return
				}
				arcticTestRSS(w, nil)
			}))
			defer server.Close()
			_, err := NewClient(server.Client()).fetchArcticShift(context.Background(), arcticTestSource(server.URL), nil, time.Unix(100, 0), time.Unix(110, 0))
			if err != nil || calls.Load() != 4 {
				t.Fatalf("err=%v calls=%d", err, calls.Load())
			}
		})
	}
}

func TestArcticShiftForwardRecoveryProvesEndOfWindow(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("sort") == "desc" {
			http.Error(w, "query timed out", 422)
			return
		}
		if q.Has("before") || q.Get("after") != "99" {
			t.Errorf("unexpected forward bounds %s", r.URL.RawQuery)
		}
		var posts []arcticTestPost
		for epoch := int64(100); epoch < 125; epoch++ {
			posts = append(posts, arcticTestPost{strconv.FormatInt(epoch, 36), epoch})
		}
		arcticTestRSS(w, posts)
	}))
	defer server.Close()
	result, err := NewClient(server.Client()).fetchArcticShift(context.Background(), arcticTestSource(server.URL), nil, time.Unix(100, 0), time.Unix(110, 0))
	if err != nil || result.FetchedCount != 10 {
		t.Fatalf("got %d, err %v", result.FetchedCount, err)
	}
}

func TestArcticRemovedDescriptionRecognizesOnlySelftextPlaceholder(t *testing.T) {
	tests := []struct {
		name        string
		description string
		removed     bool
	}{
		{"plain removed", " \n [removed] \t", true},
		{"plain deleted", "[DeLeTeD]", true},
		{"paragraph", "<p>[removed]</p>", true},
		{"markdown real shape", "\n        <div class=\"md\"><p>[removed]</p></div>\n      ", true},
		{"markdown deleted", "<div class='md'> [deleted] </div>", true},
		{"markdown with external link", "\n<div class=\"md\"><p>[removed]</p></div>\n<p><a href=\"https://example.com/news\">https://example.com/news</a></p>\n", true},
		{"long whitespace before marker", strings.Repeat(" ", 600) + "<div class='md'><p>[removed]</p></div>", true},
		{"normal empty link submission", "\n<p><a href=\"https://example.com/news\">https://example.com/news</a></p>\n", false},
		{"empty", "", false},
		{"ordinary mention", "<div class='md'><p>Why does Reddit say [removed]?</p></div>", false},
		{"quoted marker", "<div class='md'><blockquote><p>[removed]</p></blockquote></div>", false},
		{"plain quote", "<blockquote>[removed]</blockquote>", false},
		{"inline code", "<div class='md'><p><code>[removed]</code></p></div>", false},
		{"code block", "<div class='md'><pre><code>[deleted]</code></pre></div>", false},
		{"link text", "<div class='md'><p><a href='https://example.com'>[removed]</a></p></div>", false},
		{"raw link text", "<a href='https://example.com'>[removed]</a>", false},
		{"empty markdown with marker in link", "<div class='md'></div><p><a href='https://example.com'>[removed]</a></p>", false},
		{"body plus other paragraph", "<div class='md'><p>[removed]</p><p>But this is a discussion.</p></div>", false},
		{"multiple bodies", "<div class='md'><p>[removed]</p></div><div class='md'><p>normal body</p></div>", false},
		{"nested body in quotation", "<blockquote><div class='md'><p>[removed]</p></div></blockquote>", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := arcticRemovedDescription(tt.description); got != tt.removed {
				t.Fatalf("removed=%v want=%v description=%q", got, tt.removed, tt.description)
			}
		})
	}
}

func TestArcticShiftMarksRemovedCandidatesBeforeSummaryTruncation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `<rss version="2.0"><channel><title>Reddit</title>`)
		for n, description := range []string{
			`<!--` + strings.Repeat("x", 600) + `--><div class="md"><p>[removed]</p></div><p><a href="https://example.com/news">news</a></p>`,
			`<div class="md"><p>Normal post.</p></div>`,
			`<div class="md"><p><a href="https://example.com/news">[deleted]</a></p></div>`,
		} {
			_, _ = fmt.Fprintf(w, `<item><title>[removed] discussion</title><author>[deleted]</author><link>https://www.reddit.com/r/singularity/comments/%s/title/</link><pubDate>%s</pubDate><description>%s</description></item>`, strconv.Itoa(n+1), time.Unix(int64(109-n), 0).UTC().Format(time.RFC1123Z), html.EscapeString(description))
		}
		_, _ = fmt.Fprint(w, `</channel></rss>`)
	}))
	defer server.Close()
	result, err := NewClient(server.Client()).fetchArcticShift(context.Background(), arcticTestSource(server.URL), nil, time.Unix(100, 0), time.Unix(110, 0))
	if err != nil {
		t.Fatal(err)
	}
	if result.FetchedCount != 3 || len(result.Candidates) != 3 {
		t.Fatalf("result count %d candidates %d", result.FetchedCount, len(result.Candidates))
	}
	for n, candidate := range result.Candidates {
		if candidate.RemovedByArchive != (n == 0) {
			t.Fatalf("candidate %d removed=%v", n, candidate.RemovedByArchive)
		}
	}
	if strings.Contains(result.Candidates[0].Article.Summary, "[removed]") {
		t.Fatal("fixture no longer verifies detection before truncation")
	}
}
