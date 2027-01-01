package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/walker1211/news-briefing/internal/model"
	"github.com/walker1211/news-briefing/internal/output"
	"github.com/walker1211/news-briefing/internal/scheduler"
	"github.com/walker1211/news-briefing/internal/statefile"
	"github.com/walker1211/news-briefing/internal/summarizer"
)

const (
	recoveryTrigger  = "quota_recovery"
	recoveryInterval = 15 * time.Minute
	recoveryDeadline = 4 * time.Hour
)

// Persist the exact post-ranking input. Unlike a fresh fetch, this also freezes X,
// Watch, carryovers and the original seen eligibility at the failed run.
type quotaInput struct {
	Key      string
	Config   string
	Articles []model.Article
	Result   *scheduledPrefetchResult
	Email    bool
	Publish  bool
}

type deliveryCheckpoint struct {
	Markdown   string
	Manifest   string
	Seen       []model.Article
	Carryovers []string
}

func validRecoveryKey(key string) bool {
	from, to, ok := strings.Cut(key, "_")
	if !ok {
		return false
	}
	a, e1 := time.Parse("20060102T150405Z", from)
	b, e2 := time.Parse("20060102T150405Z", to)
	return e1 == nil && e2 == nil && b.After(a)
}

func ownsScheduledLease(record scheduledWindowState, lease string) bool {
	return lease != "" && record.LeaseID == lease && (record.Status == scheduledStatusRunning ||
		record.Status == scheduledStatusFailed && record.Trigger == recoveryTrigger)
}

func (app *app) quotaRoot() string {
	return filepath.Join(filepath.Dir(app.scheduledStatePath()), "quota-recovery")
}

func (app *app) cleanupQuotaCache(now time.Time) {
	entries, _ := os.ReadDir(app.quotaRoot())
	for _, entry := range entries {
		if !entry.IsDir() || !validRecoveryKey(entry.Name()) {
			continue
		}
		_, end, _ := strings.Cut(entry.Name(), "_")
		to, _ := time.Parse("20060102T150405Z", end)
		if now.Sub(to) > scheduledPrefetchRetention {
			// Only direct, validated window children of the dedicated replay cache.
			_ = os.RemoveAll(filepath.Join(app.quotaRoot(), entry.Name()))
		}
	}
}

func (r *scheduledRunReporter) quotaDir() string {
	return filepath.Join(r.app.quotaRoot(), scheduledRunWindowKey(r.window))
}

func checksum(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func (app *app) quotaFingerprint() (string, error) {
	data, err := json.Marshal(app.cfg)
	if err != nil {
		return "", err
	}
	return checksum(data), nil
}

func (r *scheduledRunReporter) saveQuotaFile(name string, value any) (string, error) {
	dir := r.quotaDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return "", errors.New("recovery cache directory is not private")
	}
	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	if old, e := os.Lstat(path); e == nil && (!old.Mode().IsRegular() || old.Mode().Perm()&0077 != 0) {
		return "", errors.New("unsafe recovery file")
	}
	if err = statefile.WriteAtomic(path, data, 0600); err != nil {
		return "", err
	}
	return checksum(data), nil
}

func (r *scheduledRunReporter) loadQuotaFile(name, hash string, dest any) error {
	path := filepath.Join(r.quotaDir(), name)
	stat, err := os.Lstat(path)
	if err != nil || !stat.Mode().IsRegular() || stat.Mode().Perm()&0077 != 0 {
		return errors.New("recovery cache unavailable")
	}
	data, err := os.ReadFile(path)
	if err != nil || checksum(data) != hash || json.Unmarshal(data, dest) != nil {
		return errors.New("recovery cache verification failed")
	}
	return nil
}

func quotaFailure(stage string, err error) bool {
	return (stage == "ai_summary_failed" || stage == "translation_failed") && summarizer.AICLILimitErrorCode(err) == "quota_exhausted"
}

func (app *app) renderScheduledInput(ctx context.Context, window scheduler.Window, date string, result briefingFetchResult, sendEmail bool, r *scheduledRunReporter) error {
	if r != nil && r.app != nil {
		ctx = summarizer.WithBriefingCategorySummaryDiskCache(ctx, filepath.Join(r.quotaDir(), "categories"))
	}
	err := app.renderBriefingContextWithReporterAndSourceStats(ctx, "serve", date, window.Period, result.articles, result.filteredArticles, result.seenArticles, result.failed, false, sendEmail, r, &result.sourceStats, result.watchSiteErrorNotices...)
	if err == nil || r == nil || r.app == nil || r.recovery ||
		!quotaFailure(r.stateFields()["stage"], err) {
		return err
	}
	fp, e := app.quotaFingerprint()
	if e != nil {
		return errors.New("quota_exhausted: fingerprint unavailable")
	}
	snapshot := quotaInput{Key: scheduledRunWindowKey(window), Config: fp, Articles: result.articles, Result: persistedScheduledPrefetchResult(result), Email: sendEmail, Publish: !app.suppressPublishHook && app.cfg.PublishHook.Enabled}
	hash, e := r.saveQuotaFile("input.json", snapshot)
	if e != nil {
		return errors.New("quota_exhausted: recovery cache unavailable")
	}
	// Publish waiting and failed together via finishScheduledRun, never as running+waiting.
	r.mu.Lock()
	r.fields[recoveryTrigger] = "waiting"
	r.fields["recovery_input"] = hash
	r.mu.Unlock()
	return errors.New("quota_exhausted")
}

// Keep the failed state visible to ordinary serve/reconcile processes during a
// recovery. Only a recovery command with the same window key can take this lease.
func (app *app) claimRecovery(ctx context.Context, c recoverCommand) (*scheduledRunReporter, quotaInput, error) {
	var input quotaInput
	lease, err := newScheduledLeaseID()
	if err != nil {
		return nil, input, err
	}
	r := &scheduledRunReporter{app: app, leaseID: lease, recovery: true, manual: c.manual}
	err = app.mutateScheduledState(ctx, func(state *scheduledStateFile, now time.Time) (bool, error) {
		rec, ok := state.Windows[c.key]
		w, e := scheduledWindowFromState(rec)
		if !ok || e != nil || !validRecoveryKey(c.key) || scheduledRunWindowKey(w) != c.key ||
			rec.RunID != scheduledRunID(w) || rec.Status != scheduledStatusFailed ||
			w.Period != w.To.In(app.displayLocation()).Format("1504") ||
			w.To.After(now) || rec.FinishedAt.Before(w.To) {
			return false, errors.New("not a failed scheduled window")
		}
		stage := rec.Fields[recoveryTrigger]
		if stage != "waiting" && !(stage == "manual" && c.manual) {
			return false, errors.New("not a recoverable quota failure")
		}
		if rec.LeaseID != "" && (!scheduledRunStateStale(rec, now) || now.Sub(rec.StartedAt) < recoveryInterval) {
			return false, errors.New("recovery already running")
		}
		if now.Sub(w.To) > scheduledPrefetchRetention || (!c.manual && (now.Sub(w.To) >= recoveryDeadline || now.Sub(rec.FinishedAt) < recoveryInterval)) {
			return false, errors.New("outside recovery interval")
		}
		r.window = w
		if e = r.loadQuotaFile("input.json", rec.Fields["recovery_input"], &input); e != nil {
			return false, e
		}
		fp, e := app.quotaFingerprint()
		if e != nil || input.Config != fp || input.Key != c.key || input.Result == nil || len(input.Articles) == 0 {
			return false, errors.New("recovery window or configuration mismatch")
		}
		if input.Publish && !strings.Contains(strings.Join(app.cfg.PublishHook.Args, " "), "{publish_dedupe_key}") {
			return false, errors.New("recovery requires a publish dedupe key")
		}
		if !rec.EmailSentAt.IsZero() {
			rec.Fields["recovery_email"] = "sent"
		}
		rec.LeaseID = lease
		rec.StartedAt, rec.UpdatedAt, rec.HeartbeatAt = now, now, now
		rec.Trigger = recoveryTrigger
		rec.Attempts++
		r.fields = cloneStringMap(rec.Fields)
		state.Windows[c.key] = rec
		return true, nil
	})
	return r, input, err
}

// Before any external effect, require durable ownership and fail closed on
// uncertain outcomes. This is deliberately stricter than progress reporting.
func (r *scheduledRunReporter) checkpoint(ctx context.Context, fields map[string]string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.app.mutateScheduledState(ctx, func(state *scheduledStateFile, now time.Time) (bool, error) {
		k := scheduledRunWindowKey(r.window)
		record := state.Windows[k]
		if !ownsScheduledLease(record, r.leaseID) {
			return false, errors.New("lost recovery lease")
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if !r.manual && !now.Before(r.window.To.Add(recoveryDeadline)) {
			return false, errors.New("automatic recovery expired")
		}
		for key, val := range fields {
			r.fields[key] = val
		}
		record.Fields = cloneStringMap(r.fields)
		if fields["recovery_email"] == "sent" {
			record.EmailSentAt = now
		}
		record.HeartbeatAt, record.UpdatedAt = now, now
		state.Windows[k] = record
		return true, nil
	})
}

func (r *scheduledRunReporter) markdownPath() string {
	return filepath.Join(r.app.cfg.Output.Dir, output.BriefingFileName(r.window.To.In(r.app.displayLocation()).Format("06.01.02"), r.window.Period))
}

func (r *scheduledRunReporter) beforeRecoveryWrite(ctx context.Context) error {
	for _, path := range []string{r.markdownPath(), cardManifestPathForMarkdown(r.markdownPath())} {
		if _, e := os.Lstat(path); !os.IsNotExist(e) {
			return errors.New("existing briefing requires manual verification")
		}
	}
	return r.checkpoint(ctx, nil)
}

func (app *app) recoverWindow(ctx context.Context, c recoverCommand) error {
	r, input, err := app.claimRecovery(ctx, c)
	if err != nil {
		return err
	}
	r.sendEmail = input.Email
	r.publish = input.Publish
	if !c.manual {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.window.To.Add(recoveryDeadline).Sub(app.currentTime()))
		defer cancel()
	}
	stop := app.startScheduledRunHeartbeat(ctx, r.window, r.leaseID)
	defer stop()
	if r.stateFields()["delivery_checkpoint"] != "" {
		err = app.resumeDelivery(ctx, r)
	} else if err = r.beforeRecoveryWrite(ctx); err == nil {
		result := restoredScheduledPrefetchResult(input.Result)
		result.articles = input.Articles
		date := r.window.To.In(app.displayLocation()).Format("06.01.02")
		err = app.renderScheduledInput(ctx, r.window, date, result, input.Email, r)
	}
	fields := r.stateFields()
	status := scheduledStatusDone
	fields[recoveryTrigger] = "recovered"
	if err != nil {
		status = scheduledStatusFailed
		if quotaFailure(fields["stage"], err) {
			fields[recoveryTrigger] = "waiting"
			err = errors.New("quota_exhausted")
		} else {
			fields[recoveryTrigger] = "manual"
			err = errors.New("recovery requires manual verification")
		}
	}
	if e := app.finishScheduledRun(r.window, r.leaseID, status, err, fields); e != nil {
		return e
	}
	if input.Email && err == nil {
		app.sendRecoveryAlert("[news-briefing] AI summary recovered", "Scheduled briefing recovered. Window "+c.key+". Delivery completed for the originally enabled channels.")
	} else if input.Email && fields[recoveryTrigger] == "manual" {
		app.sendRecoveryAlert("[news-briefing] Recovery needs review", "Window "+c.key+" stopped. Verify output and delivery receipts before any manual action.")
	}
	return err
}

func checkedDigest(path string) (string, error) {
	f, e := os.Lstat(path)
	if e != nil || !f.Mode().IsRegular() || f.Size() == 0 {
		return "", errors.New("missing recovery artifact")
	}
	data, e := os.ReadFile(path)
	if e != nil {
		return "", errors.New("cannot verify recovery artifact")
	}
	return checksum(data), nil
}

func (app *app) checkpointDelivery(ctx context.Context, r *scheduledRunReporter, path string, seen []model.Article, ids []string) error {
	if filepath.Clean(path) != filepath.Clean(r.markdownPath()) {
		return errors.New("unexpected briefing path")
	}
	d := deliveryCheckpoint{Seen: seen, Carryovers: ids}
	var e error
	if d.Markdown, e = checkedDigest(path); e != nil {
		return e
	}
	if r.publish {
		if d.Manifest, e = checkedDigest(cardManifestPathForMarkdown(path)); e != nil {
			return e
		}
	}
	hash, e := r.saveQuotaFile("delivery.json", d)
	if e != nil {
		return e
	}
	if e = r.checkpoint(ctx, map[string]string{"delivery_checkpoint": hash, "stage": "post_actions", recoveryTrigger: "manual"}); e != nil {
		return e
	}
	return app.resumeDelivery(ctx, r)
}

func (app *app) resumeDelivery(ctx context.Context, r *scheduledRunReporter) error {
	var d deliveryCheckpoint
	fields := r.stateFields()
	if err := r.loadQuotaFile("delivery.json", fields["delivery_checkpoint"], &d); err != nil {
		return err
	}
	path := r.markdownPath()
	if md, e := checkedDigest(path); e != nil || md != d.Markdown {
		return errors.New("recovery output changed")
	}
	if r.publish {
		if h, e := checkedDigest(cardManifestPathForMarkdown(path)); e != nil || h != d.Manifest {
			return errors.New("recovery cards changed")
		}
	}
	// A lost SMTP acknowledgement cannot be retried safely. The operator can
	// reconcile the mailbox separately. The publisher also has a window key.
	if r.sendEmail && fields["recovery_email"] != "sent" {
		if fields["recovery_email"] != "" || app.email.resendMarkdownEmail == nil {
			return errors.New("email status uncertain")
		}
		if e := r.checkpoint(ctx, map[string]string{"recovery_email": "attempted"}); e != nil {
			return e
		}
		singleAttempt := *app.cfg
		singleAttempt.Email.RetryTimes = 1
		if e := app.email.resendMarkdownEmail(path, &singleAttempt); e != nil {
			return errors.New("email status uncertain")
		}
		if e := r.checkpoint(ctx, map[string]string{"recovery_email": "sent"}); e != nil {
			return e
		}
	}
	if r.publish && fields["recovery_hook"] != "completed" {
		key := "news-briefing:" + scheduledRunID(r.window)
		abs, e := filepath.Abs(path)
		if e != nil {
			return e
		}
		hook := app.publishHook
		if hook == nil {
			hook = runPublishHook
		}
		if e = r.checkpoint(ctx, map[string]string{"recovery_hook": "attempted", "publish_dedupe_key": key}); e != nil {
			return e
		}
		if e = hook(ctx, app.cfg.PublishHook, publishHookRequest{
			MarkdownFile: abs, CardManifestFile: cardManifestPathForMarkdown(abs),
			SourceApp: "news-briefing", Date: r.window.To.In(app.displayLocation()).Format("06.01.02"),
			Period: r.window.Period, PublishDedupeKey: key,
		}); e != nil {
			return errors.New("publish hook failed")
		}
		if e = r.checkpoint(ctx, map[string]string{"recovery_hook": "completed"}); e != nil {
			return e
		}
	}
	if e := r.checkpoint(ctx, map[string]string{"stage": "delivery_recorded"}); e != nil {
		return e
	}
	if app.fetch.markSeen != nil && len(d.Seen) > 0 {
		if e := app.fetch.markSeen(d.Seen); e != nil {
			return e
		}
	}
	if len(d.Carryovers) > 0 {
		return app.carryoverStore().Consume(ctx, d.Carryovers, path)
	}
	return nil
}

// The host waits for this bounded notification barrier before it stops either
// the scheduler process or the independent X-ready callback container.
func (app *app) recordQuotaNotice(w scheduler.Window, attempt string, accepted bool) {
	_ = app.mutateScheduledState(context.Background(), func(state *scheduledStateFile, now time.Time) (bool, error) {
		key := scheduledRunWindowKey(w)
		rec := state.Windows[key]
		if rec.Status != scheduledStatusFailed || rec.LeaseID != "" || rec.Fields["quota_notice_attempt"] != attempt || rec.Fields["quota_notice"] != "pending" {
			return false, nil
		}
		delete(rec.Fields, "quota_notice_attempt")
		rec.Fields["quota_notice"] = "unconfirmed"
		if accepted {
			rec.Fields["quota_notice"] = "accepted"
		}
		rec.UpdatedAt = now
		state.Windows[key] = rec
		return true, nil
	})
}
