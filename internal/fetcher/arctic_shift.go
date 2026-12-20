package fetcher

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/mmcdole/gofeed"
	"github.com/walker1211/news-briefing/internal/config"
	"github.com/walker1211/news-briefing/internal/model"
)

const (
	arcticPageSize           = 25
	arcticMaxRequests        = 256
	arcticRequestTimeout     = 20 * time.Second
	arcticSourceTimeout      = 4 * time.Minute
	arcticNarrowRangeSeconds = 30 * 60
)

var arcticSubredditPattern = regexp.MustCompile(`^[A-Za-z0-9_]{1,21}$`)
var errArcticQueryTimeout = errors.New("arctic shift query timeout")

type arcticPost struct {
	id        string
	item      *gofeed.Item
	published time.Time
}

type arcticWindowReader struct {
	client    *Client
	endpoint  url.URL
	subreddit string
	requests  int
	bytes     int64
	posts     map[string]arcticPost
}

func (c *Client) fetchArcticShift(ctx context.Context, source config.Source, keywords []string, from, to time.Time) (sourceFetchResult, error) {
	started := time.Now()
	if err := ctx.Err(); err != nil {
		return sourceFetchResult{}, err
	}
	endpoint, err := url.Parse(source.URL)
	if err != nil || endpoint == nil || endpoint.Host == "" || (endpoint.Scheme != "https" && endpoint.Scheme != "http") {
		return sourceFetchResult{}, errors.New("arctic shift invalid source URL")
	}
	subreddit := endpoint.Query().Get("subreddit")
	if !arcticSubredditPattern.MatchString(subreddit) {
		return sourceFetchResult{}, errors.New("arctic shift invalid subreddit")
	}
	if from.IsZero() || to.IsZero() || !from.Before(to) {
		return sourceFetchResult{}, errors.New("arctic shift invalid window")
	}
	parentCtx := ctx
	ctx, cancel := context.WithTimeout(ctx, arcticSourceTimeout)
	defer cancel()
	reader := arcticWindowReader{client: c, endpoint: *endpoint, subreddit: subreddit, posts: make(map[string]arcticPost)}
	low, high := arcticCeilSecond(from), arcticCeilSecond(to)
	if low < high {
		if err := reader.collect(ctx, low, high); err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) && parentCtx.Err() == nil {
				return sourceFetchResult{}, fmt.Errorf("arctic shift incomplete window: source deadline exceeded: %w", context.DeadlineExceeded)
			}
			return sourceFetchResult{}, fmt.Errorf("arctic shift incomplete window: %w", err)
		}
	}
	return reader.result(ctx, source, keywords, started, "network")
}

func (reader *arcticWindowReader) result(ctx context.Context, source config.Source, keywords []string, started time.Time, status string) (sourceFetchResult, error) {
	posts := make([]arcticPost, 0, len(reader.posts))
	for _, post := range reader.posts {
		posts = append(posts, post)
	}
	sort.Slice(posts, func(i, j int) bool {
		if posts[i].published.Equal(posts[j].published) {
			return posts[i].id < posts[j].id
		}
		return posts[i].published.After(posts[j].published)
	})
	result := sourceFetchResult{Source: source, FetchedCount: len(posts), FetchDuration: time.Since(started), ResponseBytes: reader.bytes, CacheStatus: status}
	for _, post := range posts {
		summary := post.item.Description
		if len(summary) > 500 {
			summary = truncateUTF8Bytes(summary, 500)
		}
		result.Candidates = append(result.Candidates, fetchedCandidate{
			Article: model.Article{Title: post.item.Title, Link: post.item.Link, Summary: summary,
				ImageURL: extractRSSItemImage(post.item), Source: source.Name, SourceRole: source.SourceRole,
				Category: source.Category, Published: post.published},
			MatchedKeywords:  matchedKeywords(post.item.Title+" "+post.item.Description, keywords),
			RemovedByArchive: arcticRemovedDescription(post.item.Description),
		})
	}
	if err := ctx.Err(); err != nil {
		return sourceFetchResult{}, err
	}
	return result, nil
}

func arcticRemovedDescription(description string) bool {
	document, err := goquery.NewDocumentFromReader(strings.NewReader(description))
	if err != nil {
		return false
	}
	body := document.Find("body").First()
	selftext := body.ChildrenFiltered("div.md")
	if selftext.Length() == 0 {
		return arcticPlaceholderSelftext(body)
	}
	// Arctic Shift appends the submission's external URL after the rendered
	// selftext. Inspect only the unique top-level markdown body.
	return selftext.Length() == 1 && arcticPlaceholderSelftext(selftext)
}

func arcticPlaceholderSelftext(content *goquery.Selection) bool {
	marker := strings.ToLower(strings.TrimSpace(content.Text()))
	return (marker == "[removed]" || marker == "[deleted]") && content.Find("*").Not("p").Length() == 0 && content.Find("p").Length() <= 1
}

func arcticCeilSecond(t time.Time) int64 {
	second := t.Unix()
	if t.Nanosecond() != 0 {
		second++
	}
	return second
}

func (r *arcticWindowReader) collect(ctx context.Context, low, high int64) error {
	for high > low {
		posts, err := r.page(ctx, low, high, arcticPageSize, false)
		if errors.Is(err, errArcticQueryTimeout) {
			// Some narrow two-bound searches time out even on empty ranges. Read
			// forward from the start and require exhaustion or proof we crossed the end.
			if high-low <= arcticNarrowRangeSeconds {
				forward, forwardErr := r.page(ctx, low, high, arcticPageSize, true)
				if forwardErr == nil {
					if len(forward) < arcticPageSize || forward[len(forward)-1].published.Unix() >= high {
						return r.add(forward, low, high)
					}
				} else if !errors.Is(forwardErr, errArcticQueryTimeout) {
					return forwardErr
				}
			}
			if high-low > 1 {
				middle := low + (high-low)/2
				if err := r.collect(ctx, middle, high); err != nil {
					return err
				}
				return r.collect(ctx, low, middle)
			}
		}
		if err != nil {
			return err
		}
		if err := r.add(posts, low, high); err != nil {
			return err
		}
		if len(posts) < arcticPageSize {
			return nil
		}
		oldest := posts[len(posts)-1].published.Unix()
		if oldest < low {
			return nil
		}
		if oldest >= high {
			return errors.New("arctic shift page does not advance window")
		}
		// Include the oldest second again, because other IDs may share it.
		if oldest+1 < high {
			high = oldest + 1
			continue
		}
		// A full page in one second cannot advance the timestamp cursor.
		second, err := r.page(ctx, oldest, oldest+1, 100, false)
		if err != nil {
			return err
		}
		if len(second) == 100 {
			return errors.New("arctic shift saturated timestamp second")
		}
		if err := r.add(second, oldest, oldest+1); err != nil {
			return err
		}
		high = oldest
	}
	return nil
}

func (r *arcticWindowReader) add(posts []arcticPost, low, high int64) error {
	for _, post := range posts {
		epoch := post.published.Unix()
		if epoch < low || epoch >= high {
			continue
		}
		if previous, ok := r.posts[post.id]; ok && !previous.published.Equal(post.published) {
			return errors.New("arctic shift inconsistent post timestamp")
		}
		r.posts[post.id] = post
	}
	return nil
}

func (r *arcticWindowReader) page(ctx context.Context, low, high int64, limit int, forward bool) ([]arcticPost, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.requests >= arcticMaxRequests {
		return nil, errors.New("arctic shift request limit reached")
	}
	r.requests++
	endpoint := r.endpoint
	query := endpoint.Query()
	query.Set("after", strconv.FormatInt(low-1, 10))
	query.Set("before", strconv.FormatInt(high, 10))
	query.Set("format", "rss")
	query.Set("sort", "desc")
	if forward {
		query.Del("before")
		query.Set("sort", "asc")
	}
	query.Set("limit", strconv.Itoa(limit))
	endpoint.RawQuery = query.Encode()
	requestCtx, cancel := context.WithTimeout(ctx, arcticRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, errors.New("arctic shift invalid request")
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := r.client.httpClient.Do(req)
	if err != nil {
		return nil, arcticTransportError(ctx, err)
	}
	defer resp.Body.Close()
	body, err := readRSSFeedBody(resp.Body)
	if err != nil {
		return nil, arcticTransportError(ctx, err)
	}
	r.bytes += int64(len(body))
	if resp.StatusCode != http.StatusOK {
		message := strings.ToLower(string(body))
		if resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusGatewayTimeout ||
			(resp.StatusCode == http.StatusUnprocessableEntity && (strings.Contains(message, "timeout") || strings.Contains(message, "timed out"))) {
			return nil, errArcticQueryTimeout
		}
		return nil, fmt.Errorf("arctic shift HTTP %d", resp.StatusCode)
	}
	feed, _, err := parseRSSFeed(gofeed.NewParser(), body)
	if err != nil || feed == nil || len(feed.Items) > limit {
		return nil, errors.New("arctic shift invalid feed")
	}
	posts := make([]arcticPost, 0, len(feed.Items))
	var previous int64
	for index, item := range feed.Items {
		post, err := r.parsePost(item)
		if err != nil {
			return nil, err
		}
		epoch := post.published.Unix()
		outOfOrder := index > 0 && ((forward && epoch < previous) || (!forward && epoch > previous))
		if outOfOrder || epoch < low-1 || (!forward && epoch > high) {
			return nil, errors.New("arctic shift invalid page order or bounds")
		}
		previous = epoch
		posts = append(posts, post)
	}
	return posts, nil
}

func arcticTransportError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var networkError net.Error
	if errors.As(err, &networkError) && networkError.Timeout() {
		return errArcticQueryTimeout
	}
	return errors.New("arctic shift request failed")
}

func (r *arcticWindowReader) parsePost(item *gofeed.Item) (arcticPost, error) {
	if item == nil || strings.TrimSpace(item.Title) == "" || item.PublishedParsed == nil || item.PublishedParsed.IsZero() || item.PublishedParsed.Nanosecond() != 0 {
		return arcticPost{}, errors.New("arctic shift missing post title or publication time")
	}
	link, err := url.Parse(item.Link)
	if err != nil {
		return arcticPost{}, errors.New("arctic shift invalid post permalink")
	}
	subreddit, id := redditPostIdentity(link)
	if id == "" || !strings.EqualFold(subreddit, r.subreddit) {
		return arcticPost{}, errors.New("arctic shift invalid post identity")
	}
	return arcticPost{id: id, item: item, published: item.PublishedParsed.UTC()}, nil
}
