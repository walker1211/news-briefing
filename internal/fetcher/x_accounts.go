package fetcher

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/walker1211/news-briefing/internal/config"
	"github.com/walker1211/news-briefing/internal/model"
)

const xVisibleSourceName = "X Visible"

var xVisibleHistoryPeriodPattern = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z$`)
var xFeedFailurePattern = regexp.MustCompile(`^(?:(?:weir|keep)_(?:http_[345][0-9]{2}|invalid_(?:response|charge|feed|xml|cursor|handle|limit)|aborted|cancelled|timeout|missing_key|not_free|unavailable|response_too_large|feed_too_large|profile_mismatch|request_failed|read_failed|interrupted|state_error)|budget|time_budget|cursor_loop)$`)

var xStatusPathPattern = regexp.MustCompile(`^/([A-Za-z0-9_]{1,15})/status/([0-9]+)(?:/(?:photo|video)/[0-9]+)?/?$`)
var xInternalStatusPathPattern = regexp.MustCompile(`^/i/(?:web/)?status/([0-9]+)/?$`)

type xVisibleReadOptions struct {
	completedBy time.Time
	useHistory  bool
	historyDir  string
}

type xVisibleHistoryArchive struct {
	dir    string
	name   string
	status xVisibleRefreshStatus
}

type xVisibleNDJSONInput struct {
	name          string
	path          string
	archiveWindow *xVisibleRefreshWindow
}

type xVisibleStatusWarningInput struct {
	name   string
	status xVisibleRefreshStatus
}

type xVisibleArticle struct {
	Kind             string   `json:"kind"`
	SchemaVersion    int      `json:"schemaVersion"`
	TargetRaw        string   `json:"targetRaw"`
	TargetType       string   `json:"targetType"`
	Provider         string   `json:"provider"`
	FallbackFor      string   `json:"fallbackFor"`
	Late             bool     `json:"late"`
	TargetURL        string   `json:"targetUrl"`
	SourceURL        string   `json:"sourceUrl"`
	FinalURL         string   `json:"finalUrl"`
	Title            string   `json:"title"`
	ExtractedAt      string   `json:"extractedAt"`
	WindowFrom       string   `json:"windowFrom"`
	WindowTo         string   `json:"windowTo"`
	ScrollStopReason string   `json:"scrollStopReason"`
	Text             string   `json:"text"`
	Datetime         string   `json:"datetime"`
	StatusURL        string   `json:"statusUrl"`
	StatusLinks      []string `json:"statusLinks"`
	LinkCount        int      `json:"linkCount"`
	ImageCount       int      `json:"imageCount"`
	VideoCount       int      `json:"videoCount"`
}

type xVisibleRefreshStatus struct {
	Kind          string                         `json:"kind"`
	SchemaVersion int                            `json:"schemaVersion"`
	Job           string                         `json:"job"`
	Period        string                         `json:"period"`
	Window        xVisibleRefreshWindow          `json:"window"`
	Status        string                         `json:"status"`
	StartedAt     string                         `json:"startedAt"`
	HeartbeatAt   string                         `json:"heartbeatAt"`
	FinishedAt    string                         `json:"finishedAt"`
	Error         string                         `json:"error"`
	ErrorCode     string                         `json:"errorCode"`
	Outputs       map[string]string              `json:"outputs"`
	TargetSummary *xVisibleRefreshTargetSummary  `json:"targetSummary"`
	Targets       []xVisibleRefreshTargetDetails `json:"targets"`
}

type xVisibleRefreshWindow struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// XVisibleRefreshWindowState describes the persisted X refresh state for one
// exact briefing window.
type XVisibleRefreshWindowState struct {
	Status       string
	Matches      bool
	Running      bool
	Stale        bool
	LastActivity time.Time
	FinishedAt   time.Time
	ErrorCode    string
}

// CompletedBy reports whether the exact window succeeded before its cutoff.
func (s XVisibleRefreshWindowState) CompletedBy(deadline time.Time) bool {
	return s.Matches && s.Status == "succeeded" && !s.FinishedAt.IsZero() && !s.FinishedAt.After(deadline)
}

type xVisibleRefreshTargetSummary struct {
	TargetCount          int `json:"targetCount"`
	OKCount              int `json:"okCount"`
	ErrorCount           int `json:"errorCount"`
	TimeoutCount         int `json:"timeoutCount"`
	LoginSignalCount     int `json:"loginSignalCount"`
	ChallengeSignalCount int `json:"challengeSignalCount"`
	RetryCount           int `json:"retryCount"`
}

type xVisibleRefreshTargetDetails struct {
	ProviderChecks   json.RawMessage `json:"providerChecks"`
	TargetRaw        string          `json:"targetRaw"`
	TargetType       string          `json:"targetType"`
	TargetURL        string          `json:"targetUrl"`
	OK               bool            `json:"ok"`
	LoadStopReason   string          `json:"loadStopReason"`
	ScrollStopReason string          `json:"scrollStopReason"`
	LoginSignals     json.RawMessage `json:"loginSignals"`
	ChallengeSignals json.RawMessage `json:"challengeSignals"`
	Attempts         int             `json:"attempts"`
	Error            string          `json:"error"`
	ArticleCount     int             `json:"articleCount"`
}

func fetchXVisibleNDJSON(ctx context.Context, cfg config.XAccountsConfig, keywords []string, from time.Time, to time.Time) ([]sourceFetchResult, []FailedSource, error) {
	return fetchXVisibleNDJSONWithOptions(ctx, cfg, keywords, from, to, xVisibleReadOptions{})
}

func fetchXVisibleNDJSONWithOptions(ctx context.Context, cfg config.XAccountsConfig, keywords []string, from time.Time, to time.Time, options xVisibleReadOptions) ([]sourceFetchResult, []FailedSource, error) {
	if !cfg.Enabled {
		return nil, nil, nil
	}
	if options.useHistory {
		return fetchXVisibleHistoryNDJSON(ctx, cfg, keywords, from, to, options.historyDir)
	}
	var failed []FailedSource
	if !options.completedBy.IsZero() {
		state, err := ReadXVisibleRefreshWindowState(cfg, from, to, time.Now())
		if err != nil || !state.CompletedBy(options.completedBy) {
			return nil, []FailedSource{{Name: "X refresh status", Err: errors.New("refresh_unavailable")}}, nil
		}
	} else {
		refreshFailure, err := waitForXVisibleRefresh(ctx, cfg, from, to)
		if err != nil {
			return nil, nil, err
		}
		if refreshFailure != nil {
			failed = append(failed, *refreshFailure)
		}
	}
	if len(failed) == 0 {
		statusWarnings, err := xVisibleRefreshStatusWarnings(cfg.RefreshStatusPath, from, to)
		if err != nil {
			failed = append(failed, FailedSource{Name: "X refresh status", Err: err})
		} else {
			failed = append(failed, statusWarnings...)
		}
		failed = append(failed, xVisibleExpectedHistoryArchiveFailures(cfg.HistoryDir, cfg.RefreshStatusPath, from, to)...)
	}

	inputs := []xVisibleNDJSONInput{
		{name: "X accounts", path: cfg.AccountsPath},
		{name: "X searches", path: cfg.SearchesPath},
	}
	return collectXVisibleNDJSON(ctx, cfg, keywords, from, to, inputs, nil, failed)
}

func fetchXVisibleHistoryNDJSON(ctx context.Context, cfg config.XAccountsConfig, keywords []string, from time.Time, to time.Time, historyDir string) ([]sourceFetchResult, []FailedSource, error) {
	archives, failed := xVisibleHistoryArchives(historyDir, from, to)
	if strings.TrimSpace(historyDir) != "" && len(archives) == 0 {
		failed = append(failed, xVisibleMissingHistoryArchiveFailure(from, to))
	}
	var inputs []xVisibleNDJSONInput
	var statuses []xVisibleStatusWarningInput
	for _, archive := range archives {
		statuses = append(statuses, xVisibleStatusWarningInput{name: "X history status/" + archive.name, status: archive.status})
		inputs = append(inputs,
			xVisibleNDJSONInput{name: "X accounts history/" + archive.name, path: filepath.Join(archive.dir, "accounts.ndjson.gz"), archiveWindow: &archive.status.Window},
			xVisibleNDJSONInput{name: "X searches history/" + archive.name, path: filepath.Join(archive.dir, "searches.ndjson.gz"), archiveWindow: &archive.status.Window},
		)
	}
	return collectXVisibleNDJSON(ctx, cfg, keywords, from, to, inputs, statuses, failed)
}

func collectXVisibleNDJSON(ctx context.Context, cfg config.XAccountsConfig, keywords []string, from time.Time, to time.Time, inputs []xVisibleNDJSONInput, statuses []xVisibleStatusWarningInput, failed []FailedSource) ([]sourceFetchResult, []FailedSource, error) {
	allowedAccounts := xAccountHandleSet(cfg.Accounts)
	type collectedCandidate struct {
		target    string
		candidate fetchedCandidate
	}
	var collected []collectedCandidate
	seen := map[string]int{}
	coverageWarnings := map[string]FailedSource{}
	for _, input := range statuses {
		if !xVisibleRefreshWindowOverlaps(input.status.Window, from, to) {
			continue
		}
		failed = append(failed, xVisibleRefreshStatusWarningsFromStatus(input.status)...)
	}
	limit := cfg.MaxPostsPerTarget
	if limit < 1 {
		limit = config.DefaultXMaxPostsPerTarget
	}
	for _, input := range inputs {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if strings.TrimSpace(input.path) == "" {
			continue
		}
		items, err := readXVisibleNDJSONFile(input.path)
		if err != nil {
			failed = append(failed, FailedSource{Name: input.name, Err: err})
			continue
		}
		for _, item := range items {
			if warning := xVisibleCoverageWarning(item, from, to); warning != nil {
				if xVisibleWarningTargetAllowed(item, allowedAccounts) {
					key := warning.Name + "\n" + warning.Err.Error()
					if _, exists := coverageWarnings[key]; !exists {
						coverageWarnings[key] = *warning
					}
				}
			}
			candidate, ok := xVisibleArticleCandidate(item, cfg, keywords, from, to, allowedAccounts, input.archiveWindow)
			if !ok {
				continue
			}
			key := xVisibleDedupKey(item)
			target := xVisibleLimitTarget(item)
			if index, exists := seen[key]; exists {
				if collected[index].candidate.KeepBackfill && !candidate.KeepBackfill {
					collected[index] = collectedCandidate{target, candidate}
				}
				continue
			}
			seen[key] = len(collected)
			collected = append(collected, collectedCandidate{target, candidate})
		}
	}
	groupedCandidates := map[string][]fetchedCandidate{}
	var targetOrder []string
	for _, item := range collected {
		if _, exists := groupedCandidates[item.target]; !exists {
			targetOrder = append(targetOrder, item.target)
		}
		groupedCandidates[item.target] = append(groupedCandidates[item.target], item.candidate)
	}
	var candidates []fetchedCandidate
	for _, target := range targetOrder {
		candidates = append(candidates, limitXVisibleCandidates(groupedCandidates[target], limit)...)
	}
	if warning := xVisibleCoverageSummaryWarning(coverageWarnings); warning != nil {
		failed = append(failed, *warning)
	}
	if len(candidates) == 0 {
		return nil, failed, nil
	}
	return []sourceFetchResult{{Source: config.Source{Name: xVisibleSourceName, Category: cfg.Category}, Candidates: candidates}}, failed, nil
}

func xVisibleCoverageSummaryWarning(warnings map[string]FailedSource) *FailedSource {
	if len(warnings) == 0 {
		return nil
	}

	details := make([]string, 0, len(warnings))
	for _, warning := range warnings {
		target := strings.TrimPrefix(warning.Name, "X coverage/")
		reason := strings.TrimPrefix(warning.Err.Error(), "target may not fully cover requested window: ")
		details = append(details, target+"="+reason)
	}
	sort.Strings(details)

	return &FailedSource{
		Name: "X coverage",
		Err:  fmt.Errorf("%d targets may not fully cover requested window: %s", len(details), strings.Join(details, ", ")),
	}
}

func xVisibleWarningTargetAllowed(item xVisibleArticle, allowedAccounts map[string]struct{}) bool {
	if item.TargetType != "account" {
		return true
	}
	handle := strings.ToLower(xVisibleHandle(item))
	_, ok := allowedAccounts[handle]
	return ok
}

func readXVisibleNDJSONFile(path string) ([]xVisibleArticle, error) {
	file, err := os.Open(expandHomePath(path))
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var reader io.Reader = file
	if strings.HasSuffix(path, ".gz") {
		gzipReader, err := gzip.NewReader(file)
		if err != nil {
			return nil, err
		}
		defer gzipReader.Close()
		reader = gzipReader
	}

	var items []xVisibleArticle
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for line := 1; scanner.Scan(); line++ {
		text := strings.TrimSpace(scanner.Text())
		if text == "" {
			continue
		}
		var item xVisibleArticle
		if err := json.Unmarshal([]byte(text), &item); err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		items = append(items, item)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func xVisibleExpectedHistoryArchiveFailures(historyDir string, refreshStatusPath string, from, to time.Time) []FailedSource {
	if strings.TrimSpace(historyDir) == "" {
		return nil
	}
	expectedTo, hasExpectedTo := xVisibleExpectedHistoryArchiveEnd(refreshStatusPath, from, to)
	var archives []xVisibleHistoryArchive
	var failed []FailedSource
	if hasExpectedTo {
		archives, failed = xVisibleExpectedHistoryArchives(historyDir, expectedTo)
	} else {
		archives, failed = xVisibleHistoryArchives(historyDir, from, to)
	}
	if len(archives) == 0 {
		failed = append(failed, xVisibleMissingHistoryArchiveFailure(from, to))
	}
	return failed
}

func xVisibleExpectedHistoryArchiveEnd(refreshStatusPath string, from, to time.Time) (time.Time, bool) {
	path := strings.TrimSpace(refreshStatusPath)
	if path == "" {
		return time.Time{}, false
	}
	status, err := readXVisibleRefreshStatus(path)
	if err != nil {
		return time.Time{}, false
	}
	if !xVisibleRefreshWindowOverlaps(status.Window, from, to) {
		return time.Time{}, false
	}
	windowTo, err := time.Parse(time.RFC3339, strings.TrimSpace(status.Window.To))
	if err != nil {
		return time.Time{}, false
	}
	return windowTo, true
}

func xVisibleMissingHistoryArchiveFailure(from, to time.Time) FailedSource {
	return FailedSource{
		Name: "X history",
		Err: fmt.Errorf(
			"no succeeded X history archive overlaps requested window %s ~ %s",
			from.Format(time.RFC3339),
			to.Format(time.RFC3339),
		),
	}
}

func xVisibleRefreshFailureFromStatus(name string, status xVisibleRefreshStatus) FailedSource {
	switch strings.ToLower(strings.TrimSpace(status.Status)) {
	case "failed":
		message := strings.TrimSpace(status.Error)
		if message == "" {
			message = "refresh failed"
		} else {
			message = "refresh failed: " + message
		}
		return FailedSource{Name: name, Err: fmt.Errorf("%s", message)}
	case "running":
		return FailedSource{Name: name, Err: fmt.Errorf("refresh still running; expected succeeded archive for requested window")}
	default:
		return FailedSource{Name: name, Err: fmt.Errorf("refresh status %q; expected succeeded archive for requested window", strings.TrimSpace(status.Status))}
	}
}

func xVisibleHistoryArchiveReadinessFailures(dir string, name string) []FailedSource {
	var failed []FailedSource
	for _, filename := range []string{"manifest.json", "accounts.ndjson.gz", "searches.ndjson.gz"} {
		path := filepath.Join(dir, filename)
		if _, err := os.Stat(path); err != nil {
			if os.IsNotExist(err) {
				failed = append(failed, FailedSource{Name: "X history/" + name, Err: fmt.Errorf("missing %s", filename)})
			} else {
				failed = append(failed, FailedSource{Name: "X history/" + name, Err: fmt.Errorf("stat %s: %w", filename, err)})
			}
		}
	}
	return failed
}

func xVisibleHistoryArchives(historyDir string, from, to time.Time) ([]xVisibleHistoryArchive, []FailedSource) {
	return xVisibleHistoryArchivesMatching(historyDir, func(status xVisibleRefreshStatus) bool {
		return xVisibleRefreshWindowOverlaps(status.Window, from, to)
	})
}

func xVisibleExpectedHistoryArchives(historyDir string, to time.Time) ([]xVisibleHistoryArchive, []FailedSource) {
	return xVisibleHistoryArchivesMatching(historyDir, func(status xVisibleRefreshStatus) bool {
		return xVisibleRefreshWindowEndsAt(status.Window, to)
	})
}

func xVisibleHistoryArchivesMatching(historyDir string, matches func(xVisibleRefreshStatus) bool) ([]xVisibleHistoryArchive, []FailedSource) {
	trimmed := strings.TrimSpace(historyDir)
	if trimmed == "" {
		return nil, []FailedSource{{Name: "X history", Err: fmt.Errorf("x visible history dir is required")}}
	}
	base := expandHomePath(trimmed)
	entries, err := os.ReadDir(base)
	if err != nil {
		return nil, []FailedSource{{Name: "X history", Err: err}}
	}

	var archives []xVisibleHistoryArchive
	var failed []FailedSource
	for _, entry := range entries {
		if !entry.IsDir() || !xVisibleHistoryPeriodPattern.MatchString(entry.Name()) {
			continue
		}
		dir := filepath.Join(base, entry.Name())
		status, err := readXVisibleRefreshStatus(filepath.Join(dir, "status.json"))
		if err != nil {
			failed = append(failed, FailedSource{Name: "X history/" + entry.Name(), Err: err})
			continue
		}
		if !matches(status) {
			continue
		}
		if strings.ToLower(strings.TrimSpace(status.Status)) != "succeeded" {
			failed = append(failed, xVisibleRefreshFailureFromStatus("X history/"+entry.Name(), status))
			continue
		}
		failed = append(failed, xVisibleHistoryArchiveReadinessFailures(dir, entry.Name())...)
		archives = append(archives, xVisibleHistoryArchive{dir: dir, name: entry.Name(), status: status})
	}

	sort.Slice(archives, func(i, j int) bool {
		left := xVisibleArchiveWindowStart(archives[i].status)
		right := xVisibleArchiveWindowStart(archives[j].status)
		if !left.Equal(right) {
			return left.Before(right)
		}
		return archives[i].name < archives[j].name
	})
	return archives, failed
}

func xVisibleArchiveWindowStart(status xVisibleRefreshStatus) time.Time {
	start, err := time.Parse(time.RFC3339, strings.TrimSpace(status.Window.From))
	if err != nil {
		return time.Time{}
	}
	return start
}

func xVisibleRefreshDeadline(status xVisibleRefreshStatus, requestedTo time.Time, timeout time.Duration) time.Time {
	windowTo, err := time.Parse(time.RFC3339, strings.TrimSpace(status.Window.To))
	if err == nil && !windowTo.IsZero() {
		return windowTo.Add(timeout)
	}
	return requestedTo.Add(timeout)
}

func waitForXVisibleRefresh(ctx context.Context, cfg config.XAccountsConfig, from, to time.Time) (*FailedSource, error) {
	path := strings.TrimSpace(cfg.RefreshStatusPath)
	if path == "" {
		return nil, nil
	}
	timeout := cfg.RefreshWaitTimeout
	if timeout <= 0 {
		timeout = config.DefaultXRefreshWaitTimeout
	}
	interval := cfg.RefreshWaitInterval
	if interval <= 0 {
		interval = config.DefaultXRefreshWaitInterval
	}
	for {
		status, err := readXVisibleRefreshStatus(path)
		if os.IsNotExist(err) {
			return nil, nil
		}
		if err != nil {
			return &FailedSource{Name: "X refresh status", Err: err}, nil
		}

		switch strings.ToLower(strings.TrimSpace(status.Status)) {
		case "running":
			if !xVisibleRefreshWindowOverlaps(status.Window, from, to) {
				return nil, nil
			}
			deadline := xVisibleRefreshDeadline(status, to, timeout)
			if !time.Now().Before(deadline) {
				return &FailedSource{Name: "X refresh status", Err: fmt.Errorf("refresh still running after %s", timeout)}, nil
			}
			wait := interval
			if remaining := time.Until(deadline); remaining < wait {
				wait = remaining
			}
			if wait <= 0 {
				return &FailedSource{Name: "X refresh status", Err: fmt.Errorf("refresh still running after %s", timeout)}, nil
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return nil, ctx.Err()
			case <-timer.C:
			}
		case "failed":
			if !xVisibleRefreshWindowOverlaps(status.Window, from, to) {
				return nil, nil
			}
			message := strings.TrimSpace(status.Error)
			if message == "" {
				message = "refresh failed"
			} else {
				message = "refresh failed: " + message
			}
			return &FailedSource{Name: "X refresh status", Err: fmt.Errorf("%s", message)}, nil
		default:
			return nil, nil
		}
	}
}

func readXVisibleRefreshStatus(path string) (xVisibleRefreshStatus, error) {
	data, err := os.ReadFile(expandHomePath(path))
	if err != nil {
		return xVisibleRefreshStatus{}, err
	}
	var status xVisibleRefreshStatus
	if err := json.Unmarshal(data, &status); err != nil {
		return xVisibleRefreshStatus{}, err
	}
	return status, nil
}

// XVisibleRefreshRunning reports whether the configured X visible refresh is
// actively producing the exact window requested by the caller.
func XVisibleRefreshRunning(cfg config.XAccountsConfig, from, to time.Time) (bool, error) {
	if !cfg.Enabled || strings.TrimSpace(cfg.RefreshStatusPath) == "" {
		return false, nil
	}
	status, err := readXVisibleRefreshStatus(cfg.RefreshStatusPath)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !strings.EqualFold(strings.TrimSpace(status.Status), "running") {
		return false, nil
	}
	return xVisibleRefreshWindowMatches(status.Window, from, to), nil
}

// ReadXVisibleRefreshWindowState returns the current-window X refresh state and
// treats a running status without a recent heartbeat as stale.
func ReadXVisibleRefreshWindowState(cfg config.XAccountsConfig, from, to, now time.Time) (XVisibleRefreshWindowState, error) {
	if !cfg.Enabled || strings.TrimSpace(cfg.RefreshStatusPath) == "" {
		return XVisibleRefreshWindowState{}, nil
	}
	status, err := readXVisibleRefreshStatus(cfg.RefreshStatusPath)
	if os.IsNotExist(err) {
		return XVisibleRefreshWindowState{}, nil
	}
	if err != nil {
		return XVisibleRefreshWindowState{}, err
	}
	state := XVisibleRefreshWindowState{
		Status:  strings.ToLower(strings.TrimSpace(status.Status)),
		Matches: xVisibleRefreshWindowMatches(status.Window, from, to),
	}
	if !state.Matches {
		return state, nil
	}
	state.FinishedAt, _ = time.Parse(time.RFC3339Nano, strings.TrimSpace(status.FinishedAt))
	state.ErrorCode = status.ErrorCode
	if state.Status != "running" {
		return state, nil
	}
	state.Running = true
	state.LastActivity = parseXVisibleRefreshActivity(status)
	staleAfter := cfg.HeartbeatStaleAfter
	if staleAfter <= 0 {
		staleAfter = config.DefaultXRefreshHeartbeatStaleAfter
	}
	state.Stale = state.LastActivity.IsZero() || now.Sub(state.LastActivity) > staleAfter
	return state, nil
}

func parseXVisibleRefreshActivity(status xVisibleRefreshStatus) time.Time {
	for _, value := range []string{status.HeartbeatAt, status.StartedAt} {
		parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(value))
		if err == nil {
			return parsed
		}
	}
	return time.Time{}
}

func xVisibleRefreshStatusWarnings(path string, from, to time.Time) ([]FailedSource, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, nil
	}
	status, err := readXVisibleRefreshStatus(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if strings.ToLower(strings.TrimSpace(status.Status)) != "succeeded" {
		return nil, nil
	}
	if !xVisibleRefreshWindowOverlaps(status.Window, from, to) {
		return nil, nil
	}
	return xVisibleRefreshStatusWarningsFromStatus(status), nil
}

func xVisibleRefreshStatusWarningsFromStatus(status xVisibleRefreshStatus) []FailedSource {
	var failed []FailedSource
	if warning := xVisibleRefreshSummaryWarning(status.TargetSummary, status.Targets); warning != nil {
		failed = append(failed, *warning)
	}
	for _, target := range status.Targets {
		if warning := xVisibleRefreshTargetWarning(target); warning != nil {
			failed = append(failed, *warning)
		}
	}
	return failed
}

func xVisibleRefreshSummaryWarning(summary *xVisibleRefreshTargetSummary, targets []xVisibleRefreshTargetDetails) *FailedSource {
	if summary == nil {
		return nil
	}
	loginSignalCount := summary.LoginSignalCount
	challengeSignalCount := summary.ChallengeSignalCount
	if len(targets) > 0 {
		loginSignalCount = 0
		challengeSignalCount = 0
		for _, target := range targets {
			if xVisibleTargetLoginProblem(target) {
				loginSignalCount++
			}
			if xVisibleTargetChallengeProblem(target) {
				challengeSignalCount++
			}
		}
	}
	if summary.ErrorCount == 0 && summary.TimeoutCount == 0 && loginSignalCount == 0 && challengeSignalCount == 0 {
		return nil
	}
	return &FailedSource{
		Name: "X refresh targets",
		Err: fmt.Errorf(
			"target diagnostics: targets=%d ok=%d errors=%d timeouts=%d loginSignals=%d challengeSignals=%d retries=%d",
			summary.TargetCount,
			summary.OKCount,
			summary.ErrorCount,
			summary.TimeoutCount,
			loginSignalCount,
			challengeSignalCount,
			summary.RetryCount,
		),
	}
}

func xVisibleRefreshTargetWarning(target xVisibleRefreshTargetDetails) *FailedSource {
	if len(target.ProviderChecks) != 0 {
		if target.OK && strings.TrimSpace(target.Error) == "" {
			return nil
		}
		// The local status contains route names and URLs. Only forward known
		// collector codes in diagnostics that can reach an email.
		codes := strings.Split(target.Error, ", ")
		for _, code := range codes {
			if !xFeedFailurePattern.MatchString(code) {
				return &FailedSource{Name: "X feed", Err: errors.New("feed_unavailable")}
			}
		}
		return &FailedSource{Name: "X feed", Err: errors.New(target.Error)}
	}
	loadStopReason := strings.TrimSpace(target.LoadStopReason)
	messageParts := []string(nil)
	if xVisibleProblemLoadStopReason(loadStopReason) {
		messageParts = append(messageParts, "loadStopReason="+loadStopReason)
	}
	if xVisibleTargetLoginProblem(target) {
		messageParts = append(messageParts, "loginSignals=true")
	}
	if xVisibleTargetChallengeProblem(target) {
		messageParts = append(messageParts, "challengeSignals=true")
	}
	if target.Attempts > 0 {
		messageParts = append(messageParts, fmt.Sprintf("attempts=%d", target.Attempts))
	}
	if target.ArticleCount > 0 {
		messageParts = append(messageParts, fmt.Sprintf("articles=%d", target.ArticleCount))
	}
	if message := strings.TrimSpace(target.Error); message != "" {
		messageParts = append(messageParts, "error="+message)
	}
	if len(messageParts) == 0 || !xVisibleTargetHasProblem(target) {
		return nil
	}
	return &FailedSource{
		Name: "X target/" + xVisibleRefreshTargetLabel(target),
		Err:  fmt.Errorf("target diagnostics: %s", strings.Join(messageParts, ", ")),
	}
}

func xVisibleTargetHasProblem(target xVisibleRefreshTargetDetails) bool {
	return xVisibleProblemLoadStopReason(strings.TrimSpace(target.LoadStopReason)) ||
		xVisibleTargetLoginProblem(target) ||
		xVisibleTargetChallengeProblem(target) ||
		strings.TrimSpace(target.Error) != ""
}

func xVisibleTargetLoginProblem(target xVisibleRefreshTargetDetails) bool {
	loadStopReason := strings.TrimSpace(target.LoadStopReason)
	if strings.EqualFold(loadStopReason, "login-signal") {
		return true
	}
	if !xVisibleRawSignalPresent(target.LoginSignals) {
		return false
	}
	if xVisibleCoveredEmptyWindowWithWeakLoginSignal(target) {
		return false
	}
	return !strings.EqualFold(loadStopReason, "article-ready") || target.ArticleCount == 0
}

func xVisibleCoveredEmptyWindowWithWeakLoginSignal(target xVisibleRefreshTargetDetails) bool {
	return target.OK &&
		strings.TrimSpace(target.Error) == "" &&
		strings.EqualFold(strings.TrimSpace(target.LoadStopReason), "article-ready") &&
		strings.EqualFold(strings.TrimSpace(target.ScrollStopReason), "covered-window-start") &&
		target.ArticleCount == 0
}

func xVisibleTargetChallengeProblem(target xVisibleRefreshTargetDetails) bool {
	loadStopReason := strings.TrimSpace(target.LoadStopReason)
	if strings.EqualFold(loadStopReason, "challenge-signal") {
		return true
	}
	if !xVisibleRawSignalPresent(target.ChallengeSignals) {
		return false
	}
	return !strings.EqualFold(loadStopReason, "article-ready") || target.ArticleCount == 0
}

func xVisibleProblemLoadStopReason(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "timeout", "login-signal", "challenge-signal", "error":
		return true
	default:
		return false
	}
}

func xVisibleRawSignalPresent(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return true
	}
	switch typed := value.(type) {
	case nil:
		return false
	case bool:
		return typed
	case string:
		return strings.TrimSpace(typed) != ""
	case float64:
		return typed != 0
	case []any:
		return len(typed) > 0
	case map[string]any:
		return len(typed) > 0
	default:
		return true
	}
}

func xVisibleRefreshTargetLabel(target xVisibleRefreshTargetDetails) string {
	raw := strings.TrimSpace(target.TargetRaw)
	if target.TargetType == "account" {
		if handle, ok := strings.CutPrefix(raw, "/twitter/user/"); ok && strings.TrimSpace(handle) != "" {
			return strings.TrimSpace(handle)
		}
	}
	if raw != "" {
		return raw
	}
	if targetURL := strings.TrimSpace(target.TargetURL); targetURL != "" {
		return targetURL
	}
	return "unknown"
}

func xVisibleRefreshWindowEndsAt(window xVisibleRefreshWindow, to time.Time) bool {
	windowTo, err := time.Parse(time.RFC3339, strings.TrimSpace(window.To))
	if err != nil {
		return false
	}
	return windowTo.Equal(to)
}

func xVisibleRefreshWindowMatches(window xVisibleRefreshWindow, from, to time.Time) bool {
	windowFrom, err := time.Parse(time.RFC3339, strings.TrimSpace(window.From))
	if err != nil {
		return false
	}
	windowTo, err := time.Parse(time.RFC3339, strings.TrimSpace(window.To))
	if err != nil {
		return false
	}
	return windowFrom.Equal(from) && windowTo.Equal(to)
}

func xVisibleRefreshWindowOverlaps(window xVisibleRefreshWindow, from, to time.Time) bool {
	windowFrom, err := time.Parse(time.RFC3339, strings.TrimSpace(window.From))
	if err != nil {
		return true
	}
	windowTo, err := time.Parse(time.RFC3339, strings.TrimSpace(window.To))
	if err != nil {
		return true
	}
	if !windowTo.After(windowFrom) {
		return true
	}
	return windowFrom.Before(to) && windowTo.After(from)
}

func xVisibleCoverageWarning(item xVisibleArticle, from, to time.Time) *FailedSource {
	if item.Kind != "x-visible-article" || item.SchemaVersion != 1 {
		return nil
	}
	reason := strings.TrimSpace(item.ScrollStopReason)
	if reason == "" || reason == "covered-window-start" {
		return nil
	}
	if item.TargetType == "account" && reason == "stable" {
		return nil
	}
	if item.TargetType == "search" && (reason == "max-scrolls" || reason == "stable") {
		return nil
	}
	if strings.TrimSpace(item.WindowFrom) != "" || strings.TrimSpace(item.WindowTo) != "" {
		if !xVisibleRefreshWindowOverlaps(xVisibleRefreshWindow{From: item.WindowFrom, To: item.WindowTo}, from, to) {
			return nil
		}
	}
	target := strings.TrimSpace(item.TargetRaw)
	if item.TargetType == "account" {
		if handle := xVisibleHandle(item); handle != "" {
			target = handle
		}
	}
	if target == "" {
		target = strings.TrimSpace(item.TargetURL)
	}
	if target == "" {
		target = "unknown"
	}
	return &FailedSource{
		Name: "X coverage/" + target,
		Err:  fmt.Errorf("target may not fully cover requested window: %s", reason),
	}
}

func xVisibleArticleCandidate(item xVisibleArticle, cfg config.XAccountsConfig, keywords []string, from time.Time, to time.Time, allowedAccounts map[string]struct{}, archiveWindow *xVisibleRefreshWindow) (fetchedCandidate, bool) {
	article, ok := xVisibleArticleModel(item, cfg.Category, allowedAccounts, cfg.OriginalOnly)
	if !ok {
		return fetchedCandidate{}, false
	}
	if item.Late {
		backfillFrom, backfillTo := from, to
		if archiveWindow != nil {
			var fromErr, toErr error
			backfillFrom, fromErr = time.Parse(time.RFC3339, strings.TrimSpace(archiveWindow.From))
			backfillTo, toErr = time.Parse(time.RFC3339, strings.TrimSpace(archiveWindow.To))
			if fromErr != nil || toErr != nil || backfillFrom.Before(from) || backfillTo.After(to) {
				return fetchedCandidate{}, false
			}
			// A wider history query selects by original publication time. Only an
			// exact replay may include posts published before the requested start.
			if (!backfillFrom.Equal(from) || !backfillTo.Equal(to)) && !articleWithinWindow(article, from, to) {
				return fetchedCandidate{}, false
			}
		}
		if !xVisibleBackfill(item, article.Published, backfillFrom, backfillTo, cfg.KeepBackfillHours) {
			return fetchedCandidate{}, false
		}
	} else if !articleWithinWindow(article, from, to) {
		return fetchedCandidate{}, false
	}
	return fetchedCandidate{Article: article, MatchedKeywords: matchedKeywords(item.Text, keywords), KeepBackfill: item.Late}, true
}

func xVisibleBackfill(item xVisibleArticle, published, from, to time.Time, hours int) bool {
	switch item.Provider {
	case "keep":
	case "weir":
		// The collector only falls back for Keep accounts in the Shanghai
		// morning window, a 14-hour interval ending at 00:00 UTC.
		if item.FallbackFor != "keep" || !to.UTC().Truncate(24*time.Hour).Equal(to) || to.Sub(from) != 14*time.Hour {
			return false
		}
	default:
		return false
	}
	if item.TargetType != "account" ||
		!xVisibleRefreshWindowMatches(xVisibleRefreshWindow{From: item.WindowFrom, To: item.WindowTo}, from, to) ||
		!xKeepBackfillTime(published, from, to, hours) {
		return false
	}
	status, err := url.Parse(strings.TrimSpace(item.StatusURL))
	if err != nil {
		return false
	}
	author, id := xStatusIdentity(status)
	return id != "" && author != "" && strings.EqualFold(author, xVisibleHandle(item))
}

func xKeepBackfillTime(published, from, to time.Time, hours int) bool {
	return hours > 0 && hours <= 48 && to.After(from) && published.Before(from) &&
		!published.Before(to.Add(-time.Duration(hours)*time.Hour))
}

func xVisibleArticleModel(item xVisibleArticle, category string, allowedAccounts map[string]struct{}, originalOnly bool) (model.Article, bool) {
	if item.Kind != "x-visible-article" || item.SchemaVersion != 1 || strings.TrimSpace(item.Text) == "" {
		return model.Article{}, false
	}
	if originalOnly && xVisibleArticleIsRepost(item) {
		return model.Article{}, false
	}
	published, err := time.Parse(time.RFC3339, item.Datetime)
	if err != nil {
		return model.Article{}, false
	}
	if item.TargetType == "account" {
		handle := xVisibleHandle(item)
		if _, ok := allowedAccounts[strings.ToLower(handle)]; !ok {
			return model.Article{}, false
		}
	}
	link := strings.TrimSpace(item.StatusURL)
	if link == "" {
		link = strings.TrimSpace(item.FinalURL)
	}
	if link == "" {
		link = strings.TrimSpace(item.SourceURL)
	}
	if link == "" {
		return model.Article{}, false
	}
	return model.Article{
		Title:      xVisibleTitle(item),
		Link:       link,
		Summary:    item.Text,
		Source:     xVisibleSource(item),
		SourceRole: model.SourceRoleRadar,
		Category:   category,
		Published:  published,
	}, true
}

// FindXVisibleArticleByURL resolves a carryover snapshot from current or
// archived X-visible output without making a network request.
func FindXVisibleArticleByURL(cfg config.XAccountsConfig, rawURL string) (model.Article, error) {
	wanted, err := canonicalXVisibleURL(rawURL)
	if err != nil {
		return model.Article{}, err
	}
	inputs := []string{cfg.AccountsPath, cfg.SearchesPath}
	if strings.TrimSpace(cfg.HistoryDir) != "" {
		entries, readErr := os.ReadDir(expandHomePath(cfg.HistoryDir))
		if readErr != nil && !os.IsNotExist(readErr) {
			return model.Article{}, readErr
		}
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			if entry.IsDir() && xVisibleHistoryPeriodPattern.MatchString(entry.Name()) {
				names = append(names, entry.Name())
			}
		}
		sort.Sort(sort.Reverse(sort.StringSlice(names)))
		for _, name := range names {
			base := filepath.Join(cfg.HistoryDir, name)
			inputs = append(inputs, filepath.Join(base, "accounts.ndjson.gz"), filepath.Join(base, "searches.ndjson.gz"))
		}
	}

	allowedAccounts := xAccountHandleSet(cfg.Accounts)
	for _, path := range inputs {
		if strings.TrimSpace(path) == "" {
			continue
		}
		items, readErr := readXVisibleNDJSONFile(path)
		if os.IsNotExist(readErr) {
			continue
		}
		if readErr != nil {
			return model.Article{}, fmt.Errorf("read X visible carryover source: %w", readErr)
		}
		for _, item := range items {
			article, ok := xVisibleArticleModel(item, cfg.Category, allowedAccounts, cfg.OriginalOnly)
			if !ok {
				continue
			}
			candidate, candidateErr := canonicalXVisibleURL(article.Link)
			if candidateErr == nil && candidate == wanted {
				return article, nil
			}
		}
	}
	return model.Article{}, fmt.Errorf("X visible article not found for URL")
}

func canonicalXVisibleURL(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", fmt.Errorf("invalid carryover URL")
	}
	parsed.RawQuery = ""
	parsed.Fragment = ""
	parsed.Host = strings.ToLower(parsed.Host)
	parsed.Path = strings.TrimSuffix(parsed.Path, "/")
	return parsed.String(), nil
}

func xVisibleArticleIsRepost(item xVisibleArticle) bool {
	text := strings.TrimSpace(item.Text)
	if text == "" {
		return false
	}
	lower := strings.ToLower(text)
	return strings.Contains(text, "已转帖") ||
		strings.Contains(text, "转帖") ||
		strings.Contains(text, "转发") ||
		strings.Contains(lower, "rt @") ||
		containsASCIIWord(lower, "reposted") ||
		containsASCIIWord(lower, "retweeted")
}

func xVisibleLimitTarget(item xVisibleArticle) string {
	if item.TargetType == "account" {
		if handle := xVisibleHandle(item); handle != "" {
			return "account:" + strings.ToLower(handle)
		}
	}
	target := strings.TrimSpace(item.TargetRaw)
	if target == "" {
		target = strings.TrimSpace(item.TargetURL)
	}
	if target == "" {
		target = strings.TrimSpace(item.SourceURL)
	}
	if target == "" {
		target = strings.TrimSpace(item.FinalURL)
	}
	if target == "" {
		return "unknown"
	}
	if item.TargetType == "" {
		return strings.ToLower(target)
	}
	return item.TargetType + ":" + strings.ToLower(target)
}

func limitXVisibleCandidates(candidates []fetchedCandidate, limit int) []fetchedCandidate {
	if len(candidates) <= limit {
		return candidates
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].Article.Published.After(candidates[j].Article.Published)
	})
	return candidates[:limit]
}

func xAccountHandleSet(accounts []config.XAccountConfig) map[string]struct{} {
	set := make(map[string]struct{}, len(accounts))
	for _, account := range accounts {
		handle := strings.TrimPrefix(strings.TrimSpace(account.Handle), "@")
		if handle != "" {
			set[strings.ToLower(handle)] = struct{}{}
		}
	}
	return set
}

func xVisibleHandle(item xVisibleArticle) string {
	if handle, ok := strings.CutPrefix(item.TargetRaw, "/twitter/user/"); ok {
		return handle
	}
	u, err := url.Parse(item.TargetURL)
	if err != nil {
		return ""
	}
	return strings.Trim(strings.TrimPrefix(u.Path, "/"), "/")
}

func xVisibleSource(item xVisibleArticle) string {
	if item.TargetType == "search" {
		return "X Search/" + strings.TrimSpace(item.TargetRaw)
	}
	return "X/@" + xVisibleHandle(item)
}

func xVisibleTitle(item xVisibleArticle) string {
	trimmed := strings.TrimSpace(item.Text)
	if len([]rune(trimmed)) <= 120 {
		return trimmed
	}
	runes := []rune(trimmed)
	return string(runes[:120])
}

func xVisibleDedupKey(item xVisibleArticle) string {
	if strings.TrimSpace(item.StatusURL) != "" {
		return canonicalArticleURL(strings.TrimSpace(item.StatusURL))
	}
	return strings.TrimSpace(item.FinalURL) + "\n" + strings.TrimSpace(item.Text)
}

func xStatusIdentity(u *url.URL) (author, id string) {
	if (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Port() != "" {
		return "", ""
	}
	switch strings.ToLower(u.Hostname()) {
	case "x.com", "www.x.com", "twitter.com", "www.twitter.com", "mobile.twitter.com":
	default:
		return "", ""
	}
	if match := xInternalStatusPathPattern.FindStringSubmatch(u.Path); match != nil {
		return "", match[1]
	}
	if match := xStatusPathPattern.FindStringSubmatch(u.Path); match != nil {
		return match[1], match[2]
	}
	return "", ""
}

func expandHomePath(path string) string {
	if path == "~" {
		home, err := os.UserHomeDir()
		if err == nil {
			return home
		}
	}
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			return home + path[1:]
		}
	}
	return path
}
