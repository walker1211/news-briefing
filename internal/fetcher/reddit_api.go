package fetcher

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/mmcdole/gofeed"
	"github.com/walker1211/news-briefing/internal/config"
)

const (
	redditAPIOrigin = "https://api.redditapis.com"
	redditNewPages  = 4
	redditMaxReads  = redditNewPages + 1 // reserve a daily top page
)

var redditAPIID = regexp.MustCompile("^[a-z0-9]{1,32}$")

type redditAccount struct {
	Remaining *int `json:"reads_remaining"`
	Plan      struct {
		State    string `json:"state"`
		Free     *int   `json:"free_reads_remaining"`
		Paid     *int   `json:"plan_reads_remaining"`
		Rollover *int   `json:"rollover_reads_remaining"`
	} `json:"read_plan"`
}

func (a redditAccount) freeOnly() bool {
	p := a.Plan
	return p.State == "none" && p.Free != nil && *p.Free >= redditMaxReads &&
		p.Paid != nil && *p.Paid == 0 && p.Rollover != nil && *p.Rollover == 0 &&
		a.Remaining != nil && *a.Remaining == *p.Free
}

type redditAPIPage struct {
	Posts []struct {
		ID        string  `json:"id"`
		Community string  `json:"subreddit"`
		Title     string  `json:"title"`
		Text      string  `json:"text"`
		External  string  `json:"link_url"`
		Published float64 `json:"created_utc"`
		ISO       string  `json:"created"`
		Pinned    bool    `json:"stickied"`
	} `json:"posts"`
	After  string `json:"after"`
	Status string `json:"listing_status"`
}

type redditReader struct {
	*arcticWindowReader
	key        string
	retryAfter time.Duration
}

func (r *redditReader) get(ctx context.Context, path string, dest any) error {
	// Never attach credentials to a configured source URL or follow a redirect.
	client := *r.client.httpClient
	client.Timeout = 45 * time.Second
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, redditAPIOrigin+path, nil)
	if err != nil {
		return errors.New("reddit_api_request")
	}
	req.Header.Set("Authorization", "Bearer "+r.key)
	req.Header.Set("Accept", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return errors.New("reddit_api_transport")
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusTooManyRequests {
		r.retryAfter = redditRateLimitWaitFromHeader(res.Header)
		if deadline, err := http.ParseTime(res.Header.Get("Retry-After")); err == nil {
			r.retryAfter = max(r.retryAfter, time.Until(deadline))
		}
	}
	if res.StatusCode != http.StatusOK {
		return errors.New("reddit_api_http")
	}
	body, err := readRSSFeedBody(res.Body)
	r.bytes += int64(len(body))
	if err != nil || json.Unmarshal(body, dest) != nil {
		return errors.New("reddit_api_response")
	}
	return nil
}

func (r *redditReader) page(ctx context.Context, order, cursor string, low, high time.Time) (string, bool, error) {
	q := url.Values{"subreddit": {r.subreddit}, "limit": {"100"}, "sort": {order}}
	if cursor != "" {
		q.Set("after", cursor)
	}
	if order == "top" {
		q.Set("t", "day")
	}
	var page redditAPIPage
	if err := r.get(ctx, "/api/reddit/posts?"+q.Encode(), &page); err != nil {
		return "", false, err
	}
	if len(page.Posts) == 0 || len(page.Posts) > 100 {
		return "", false, errors.New("reddit_api_empty")
	}
	reached := false
	var previous time.Time
	pending := make(map[string]arcticPost)
	for _, p := range page.Posts {
		if !redditAPIID.MatchString(p.ID) || !strings.EqualFold(p.Community, r.subreddit) || strings.TrimSpace(p.Title) == "" || p.Published <= 0 || p.Published >= 253402300800 {
			return "", false, errors.New("reddit_api_post")
		}
		// RedditAPI returns fractional Unix seconds and an ISO timestamp in milliseconds.
		published := time.UnixMilli(int64(math.Round(p.Published * 1000))).UTC()
		if p.ISO != "" {
			stamp, err := time.Parse(time.RFC3339Nano, p.ISO)
			if err != nil || !stamp.Equal(published) {
				return "", false, errors.New("reddit_api_time")
			}
		}
		if order == "new" && !p.Pinned {
			if !previous.IsZero() && published.After(previous) {
				return "", false, errors.New("reddit_api_order")
			}
			previous = published
			if published.Before(low) {
				reached = true
			}
		}
		if published.Before(low) || !published.Before(high) {
			continue
		}
		body := strings.TrimSpace(p.Text)
		removed := strings.EqualFold(body, "[removed]") || strings.EqualFold(body, "[deleted]")
		old, ok := pending[p.ID]
		if !ok {
			old, ok = r.posts[p.ID]
		}
		if ok {
			if !old.published.Equal(published) {
				return "", false, errors.New("reddit_api_conflict")
			}
			if !removed {
				continue
			}
		}
		if !removed && p.External != "" {
			if u, err := url.Parse(p.External); err == nil && u.User == nil && u.Host != "" && (u.Scheme == "https" || u.Scheme == "http") && !isRedditURL(p.External) {
				body = strings.TrimSpace(body + " " + p.External)
			}
		}
		item := &gofeed.Item{Title: p.Title, Link: "https://www.reddit.com/r/" + r.subreddit + "/comments/" + p.ID + "/", Description: html.EscapeString(body)}
		pending[p.ID] = arcticPost{id: p.ID, item: item, published: published}
	}
	for id, p := range pending {
		r.posts[id] = p
	}
	if !reached && page.After == "" && page.Status == "complete" {
		reached = true
	}
	return page.After, reached, nil
}

func (r *redditReader) primary(ctx context.Context, low, high time.Time) error {
	// Use the same private key file for all scheduled and manual runs.
	key, err := os.Open(os.Getenv("REDDIT_API_KEY_FILE"))
	if err != nil {
		return errors.New("reddit_api_key")
	}
	defer key.Close()
	if !lockRedditKey(key) {
		return errors.New("reddit_api_busy")
	}
	raw, err := io.ReadAll(io.LimitReader(key, 4097))
	if err != nil || len(raw) > 4096 {
		return errors.New("reddit_api_key")
	}
	r.key = strings.TrimSpace(string(raw))
	if r.key == "" {
		return errors.New("reddit_api_key")
	}
	var a redditAccount
	check, cancel := context.WithTimeout(ctx, 10*time.Second)
	err = r.get(check, "/account/me", &a)
	cancel()
	if err != nil || !a.freeOnly() {
		return errors.New("reddit_api_quota")
	}
	cursor := ""
	seen := map[string]bool{}
	complete := false
	for i := 0; i < redditNewPages; i++ {
		next, reached, err := r.page(ctx, "new", cursor, low, high)
		if err != nil {
			return err
		}
		if reached {
			complete = true
			break
		}
		if next == "" || seen[next] {
			break
		}
		seen[next] = true
		cursor = next
	}
	_, _, err = r.page(ctx, "top", "", low, high)
	if err != nil {
		return err
	}
	if !complete || len(r.posts) == 0 {
		return errors.New("reddit_api_incomplete")
	}
	return nil
}

func (c *Client) fetchRedditAPI(ctx context.Context, source config.Source, keywords []string, from, to time.Time) (result sourceFetchResult, fetchErr error) {
	started := time.Now()
	endpoint, err := url.Parse(source.URL)
	if err != nil || endpoint.Host == "" || (endpoint.Scheme != "https" && endpoint.Scheme != "http") || len(endpoint.Query()["subreddit"]) != 1 || !arcticSubredditPattern.MatchString(endpoint.Query().Get("subreddit")) || from.IsZero() || !from.Before(to) {
		return sourceFetchResult{}, errors.New("reddit_api_invalid_window")
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, arcticSourceTimeout)
	defer cancel()
	r := redditReader{arcticWindowReader: &arcticWindowReader{client: c, subreddit: endpoint.Query().Get("subreddit"), posts: make(map[string]arcticPost)}}
	// Preserve upstream backoff even when the archive returns no usable posts.
	defer func() { result.RedditRateLimitWait = r.retryAfter }()
	primary, stop := context.WithTimeout(ctx, 120*time.Second)
	err = r.primary(primary, from, to)
	stop()
	if parent.Err() != nil {
		return sourceFetchResult{}, parent.Err()
	}
	if err == nil {
		return r.result(parent, source, keywords, started, "reddit_api")
	}
	// Preserve already fetched posts if a later page or the daily ranking failed.
	archive := arcticWindowReader{client: c, endpoint: *endpoint, subreddit: r.subreddit, posts: make(map[string]arcticPost)}
	backupErr := archive.collect(ctx, arcticCeilSecond(from), arcticCeilSecond(to))
	r.bytes += archive.bytes
	if parent.Err() != nil {
		return sourceFetchResult{}, parent.Err()
	}
	for id, p := range archive.posts {
		if _, ok := r.posts[id]; !ok || arcticRemovedDescription(p.item.Description) {
			r.posts[id] = p
		}
	}
	if backupErr != nil || len(archive.posts) == 0 {
		if len(r.posts) == 0 {
			return sourceFetchResult{}, errors.New("reddit_api_and_archive_unavailable")
		}
		return r.result(parent, source, keywords, started, "reddit_api_partial")
	}
	return r.result(parent, source, keywords, started, "arctic_fallback")
}
