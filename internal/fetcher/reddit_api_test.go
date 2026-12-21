//go:build linux || darwin

package fetcher

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/walker1211/news-briefing/internal/config"
)

const freeAccount = `{"reads_remaining":5,"read_plan":{"state":"none","free_reads_remaining":5,"plan_reads_remaining":0,"rollover_reads_remaining":0}}`

func fixtureAPI(t *testing.T, handler func(http.ResponseWriter, *http.Request)) *Client {
	t.Helper()
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte("fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REDDIT_API_KEY_FILE", key)
	return NewClient(&http.Client{Transport: httpClientRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		if r.URL.Host == "api.redditapis.com" {
			if r.URL.Scheme != "https" || r.Header.Get("Authorization") != "Bearer fixture" {
				t.Error("missing scoped key")
			}
		} else if r.URL.Host != "archive.example" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected destination or leaked credential")
		}
		handler(w, r)
		return w.Result(), nil
	})})
}

func apiSource() config.Source {
	src := arcticTestSource("https://archive.example/posts")
	src.Type = config.SourceTypeRedditAPI
	return src
}

func TestRedditAPISerialWindows(t *testing.T) {
	calls := 0
	c := fixtureAPI(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		q := r.URL.Query()
		switch calls {
		case 1:
			if r.URL.Path != "/account/me" {
				t.Fatal("expected quota check")
			}
			io.WriteString(w, freeAccount)
		case 2:
			if q.Get("sort") != "new" || q.Get("subreddit") != "singularity" || q.Get("limit") != "100" {
				t.Fatal("wrong listing")
			}
			io.WriteString(w, `{"posts":[{"id":"pin","stickied":true,"created_utc":10,"title":"pinned","subreddit":"singularity"},{"id":"x","created_utc":200,"title":"outside","subreddit":"singularity"},{"id":"b","created_utc":190,"title":"AI","subreddit":"Singularity"}],"after":"opaque /+"}`)
		case 3:
			if q.Get("after") != "opaque /+" {
				t.Fatal("lost pagination cursor")
			}
			io.WriteString(w, `{"posts":[{"id":"a","created_utc":170,"title":"AI","subreddit":"singularity"},{"id":"old","created_utc":169,"title":"AI","subreddit":"singularity"}],"after":"unused"}`)
		case 4:
			if q.Get("sort") != "top" || q.Get("t") != "day" || q.Has("after") {
				t.Fatal("expected daily top")
			}
			io.WriteString(w, `{"posts":[{"id":"b","created_utc":190,"title":"AI","text":"[deleted]","subreddit":"singularity"},{"id":"c","created_utc":180.387,"created":"1970-01-01T00:03:00.387Z","title":"AI","link_url":"https://example.org/paper","subreddit":"singularity"}]}`)
		default:
			t.Fatal("extra request")
		}
	})
	cfg := &config.Config{Sources: []config.Source{apiSource()}}
	rows, failed, err := c.fetchAllSourcesDetailed(context.Background(), cfg, time.Unix(170, 0), time.Unix(200, 0))
	if err != nil || len(failed) != 0 || len(rows) != 1 || calls != 4 || !shouldRateLimitAsReddit(apiSource()) {
		t.Fatalf("dispatch: %v %v %d", err, failed, calls)
	}
	row := rows[0]
	if row.FetchedCount != 3 || row.CacheStatus != "reddit_api" || !row.Candidates[0].RemovedByArchive || row.Candidates[1].Article.Published.UnixMilli() != 180387 || row.Candidates[2].Article.Published.Unix() != 170 || !strings.Contains(row.Candidates[1].Article.Summary, "example.org/paper") {
		t.Fatalf("unexpected window: %+v", row)
	}
}

func TestRedditAPIFailsClosed(t *testing.T) {
	for _, tc := range []struct{ name, account string }{
		{"unknown", "{}"}, {"insufficient", strings.ReplaceAll(freeAccount, "5", "4")}, {"paid", strings.Replace(freeAccount, "none", "active", 1)}, {"mismatch", strings.Replace(freeAccount, "5", "7", 1)}, {"redirect", "redirect"}, {"missing", "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			c := fixtureAPI(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				switch r.URL.Path {
				case "/account/me":
					if tc.name == "redirect" {
						http.Redirect(w, r, "https://api.redditapis.com/unsafe", 302)
						return
					}
					fmt.Fprint(w, tc.account)
				case "/posts":
					arcticTestRSS(w, []arcticTestPost{{"abc", 180}})
				default:
					t.Fatal("unexpected paid request or redirect")
				}
			})
			if tc.name == "missing" {
				t.Setenv("REDDIT_API_KEY_FILE", "")
			}
			row, err := c.fetchRedditAPI(context.Background(), apiSource(), nil, time.Unix(170, 0), time.Unix(200, 0))
			if err != nil || row.FetchedCount != 1 || row.CacheStatus != "arctic_fallback" || calls > 2 {
				t.Fatalf("fallback %s: %v", row.CacheStatus, err)
			}
		})
	}
}

func TestRedditAPIIncomplete(t *testing.T) {
	for _, kind := range []string{"archive", "stalled", "partial", "both_empty", "bad_time", "loop", "quota_cap", "wrong_sub"} {
		t.Run(kind, func(t *testing.T) {
			reads := 0
			c := fixtureAPI(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/account/me":
					io.WriteString(w, freeAccount)
				case "/posts":
					if kind == "archive" || kind == "stalled" {
						arcticTestRSS(w, []arcticTestPost{{"a", 180}, {"b", 175}})
					} else {
						arcticTestRSS(w, nil)
					}
				case "/api/reddit/posts":
					reads++
					switch kind {
					case "both_empty":
						io.WriteString(w, `{"posts":[]}`)
						return
					case "wrong_sub":
						io.WriteString(w, `{"posts":[{"id":"a","title":"AI","created_utc":180,"subreddit":"other"}]}`)
						return
					case "bad_time":
						io.WriteString(w, `{"posts":[{"id":"a","title":"AI","created_utc":180,"created":"1970-01-01T00:01:00Z","subreddit":"singularity"}]}`)
						return
					}
					if r.URL.Query().Get("sort") == "top" {
						http.Error(w, "private upstream details", 503)
						return
					}
					cursor := "next"
					if kind == "quota_cap" {
						cursor = fmt.Sprint(reads)
					}
					if kind == "stalled" {
						cursor = ""
					}
					if reads > 1 && kind != "loop" && kind != "quota_cap" {
						http.Error(w, "private upstream details", 429)
						return
					}
					fmt.Fprintf(w, `{"posts":[{"id":"a","title":"AI","created_utc":180,"subreddit":"singularity"}],"after":%q}`, cursor)
				default:
					t.Fatal("unplanned request")
				}
			})
			row, err := c.fetchRedditAPI(context.Background(), apiSource(), nil, time.Unix(170, 0), time.Unix(200, 0))
			if reads > redditMaxReads || kind == "quota_cap" && reads != redditMaxReads || kind == "loop" && reads != 3 {
				t.Fatalf("reads=%d", reads)
			}
			switch kind {
			case "both_empty", "bad_time", "wrong_sub":
				if err == nil || err.Error() != "reddit_api_and_archive_unavailable" {
					t.Fatalf("bad error %v", err)
				}
			case "archive", "stalled":
				if err != nil || row.FetchedCount != 2 || row.CacheStatus != "arctic_fallback" {
					t.Fatal("merge failed")
				}
			default:
				if err != nil || row.FetchedCount != 1 || row.CacheStatus != "reddit_api_partial" {
					t.Fatal("lost partial results")
				}
			}
		})
	}
}

func TestRedditAPIConcurrentReaderUsesArchive(t *testing.T) {
	c := fixtureAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/posts" {
			t.Fatal("concurrent reader sent a request")
		}
		arcticTestRSS(w, []arcticTestPost{{"abc", 180}})
	})
	key, err := os.Open(os.Getenv("REDDIT_API_KEY_FILE"))
	if err != nil {
		t.Fatal(err)
	}
	defer key.Close()
	if !lockRedditKey(key) {
		t.Fatal("could not lock test key")
	}
	r, err := c.fetchRedditAPI(context.Background(), apiSource(), nil, time.Unix(170, 0), time.Unix(200, 0))
	if err != nil || r.CacheStatus != "arctic_fallback" {
		t.Fatal("missing fallback")
	}
}

func TestRedditAPIPartialArchiveRetainsRemoval(t *testing.T) {
	pages := 0
	c := fixtureAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/account/me":
			io.WriteString(w, freeAccount)
		case "/api/reddit/posts":
			if r.URL.Query().Get("sort") == "top" {
				w.WriteHeader(503)
				return
			}
			io.WriteString(w, `{"posts":[{"id":"a","title":"AI","created_utc":190,"subreddit":"singularity"}],"listing_status":"complete"}`)
		case "/posts":
			pages++
			if pages > 1 {
				w.WriteHeader(503)
				return
			}
			io.WriteString(w, "<rss version=\"2.0\"><channel><title>Test</title>")
			for i := 0; i < 25; i++ {
				id := fmt.Sprintf("post%d", i)
				if i == 0 {
					id = "a"
				}
				fmt.Fprintf(w, `<item><title>AI</title><link>https://www.reddit.com/r/singularity/comments/%s/</link><pubDate>%s</pubDate><description>[removed]</description></item>`, id, time.Unix(int64(190-i), 0).UTC().Format(time.RFC1123Z))
			}
			io.WriteString(w, "</channel></rss>")
		}
	})
	result, err := c.fetchRedditAPI(context.Background(), apiSource(), nil, time.Unix(150, 0), time.Unix(200, 0))
	if err != nil || pages != 2 || result.FetchedCount != 25 || !result.Candidates[0].RemovedByArchive || result.CacheStatus != "reddit_api_partial" {
		t.Fatalf("pages %d, status %s err %v", pages, result.CacheStatus, err)
	}
}

func TestRedditAPIMillisecondWindow(t *testing.T) {
	c := fixtureAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/account/me" {
			io.WriteString(w, freeAccount)
			return
		}
		if r.URL.Path != "/api/reddit/posts" {
			t.Fatal("unexpected fallback")
		}
		io.WriteString(w, `{"posts":[
			{"id":"end","created_utc":1797767171.388,"title":"end","subreddit":"singularity"},
			{"id":"start","created_utc":1797767171.387,"created":"2026-12-20T11:46:11.387Z","title":"start","subreddit":"singularity"},
			{"id":"before","created_utc":1797767171.386,"title":"before","subreddit":"singularity"}
		]}`)
	})
	from := time.UnixMilli(1797767171387)
	row, err := c.fetchRedditAPI(context.Background(), apiSource(), nil, from, from.Add(time.Millisecond))
	if err != nil || row.CacheStatus != "reddit_api" || len(row.Candidates) != 1 || !row.Candidates[0].Article.Published.Equal(from) {
		t.Fatalf("millisecond window: %v, %d candidates", err, len(row.Candidates))
	}
}

func TestRedditAPICommunityDelay(t *testing.T) {
	const api = config.SourceTypeRedditAPI
	for _, tc := range []struct {
		name, first, next, status string
		retry, want               time.Duration
	}{
		{"success", api, api, "reddit_api", 0, 3 * time.Second},
		{"archive", api, api, "arctic_fallback", 0, time.Minute},
		{"partial", api, api, "reddit_api_partial", 0, time.Minute},
		{"mixed", api, config.SourceTypeArcticShift, "reddit_api", 0, time.Minute},
		{"after_archive", config.SourceTypeArcticShift, api, "network", 0, time.Minute},
		{"short_retry", api, api, "arctic_fallback", 5 * time.Second, time.Minute},
		{"long_retry", api, api, "arctic_fallback", 80 * time.Second, 82 * time.Second},
		{"failure", api, api, "", 80 * time.Second, 82 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var waited []time.Duration
			var order []string
			var failures []FailedSource
			sources := []config.Source{{Name: "a", Type: tc.first}, {Name: "b", Type: tc.next}}
			delays := redditSourceDelayOptionsFromConfig(&config.Config{Fetch: config.FetchConfig{RedditSourceDelayMin: time.Minute, RedditSourceDelayMax: time.Minute, RedditAPIDelayMin: 3 * time.Second, RedditAPIDelayMax: 3 * time.Second}})
			delays.jitter = func() time.Duration { return 2 * time.Second }
			fetchRedditSourcesSeriallyWith(context.Background(), sources, nil, time.Time{}, func(_ context.Context, src config.Source, _ []string, _ time.Time) (sourceFetchResult, error) {
				order = append(order, src.Name)
				res := sourceFetchResult{Source: src, CacheStatus: tc.status, RedditRateLimitWait: tc.retry}
				if tc.status == "" && src.Name == "a" {
					return res, context.DeadlineExceeded
				}
				return res, nil
			}, func(_ context.Context, d time.Duration) error { waited = append(waited, d); return nil }, delays, func(f FailedSource) { failures = append(failures, f) }, func(sourceFetchResult) {})
			if len(waited) != 1 || waited[0] != tc.want || strings.Join(order, "") != "ab" || (len(failures) > 0) != (tc.status == "") {
				t.Fatalf("delays=%v order=%v failures=%d", waited, order, len(failures))
			}
		})
	}
}

func TestRedditAPIRetryAfterSurvivesFallback(t *testing.T) {
	for _, phase := range []string{"quota", "new", "top"} {
		t.Run(phase, func(t *testing.T) {
			var limited int
			c := fixtureAPI(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/posts" {
					arcticTestRSS(w, []arcticTestPost{{"a", 180}})
					return
				}
				if r.URL.Path == "/account/me" && phase != "quota" {
					io.WriteString(w, freeAccount)
					return
				}
				if r.URL.Query().Get("sort") == "new" && phase == "top" {
					io.WriteString(w, `{"posts":[{"id":"a","title":"news","created_utc":180,"subreddit":"singularity"}],"listing_status":"complete"}`)
					return
				}
				limited++
				w.Header().Set("Retry-After", "88")
				w.WriteHeader(http.StatusTooManyRequests)
			})
			row, err := c.fetchRedditAPI(context.Background(), apiSource(), nil, time.Unix(170, 0), time.Unix(200, 0))
			if err != nil || row.CacheStatus != "arctic_fallback" || row.RedditRateLimitWait != 88*time.Second || limited != 1 {
				t.Fatalf("fallback %s retry %v calls %d err %v", row.CacheStatus, row.RedditRateLimitWait, limited, err)
			}
		})
	}
}
