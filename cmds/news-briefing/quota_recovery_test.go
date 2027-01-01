package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/walker1211/news-briefing/internal/config"
	"github.com/walker1211/news-briefing/internal/fetcher"
	"github.com/walker1211/news-briefing/internal/model"
	"github.com/walker1211/news-briefing/internal/output"
	"github.com/walker1211/news-briefing/internal/scheduler"
)

type recoveryTest struct {
	a                           *app
	now                         time.Time
	w                           scheduler.Window
	cmd                         recoverCommand
	fetch, ai, mail, hook, seen int
	alerts                      []string
	limited, failMail, failHook bool
}

func quotaFixture(t *testing.T) *recoveryTest {
	t.Helper()
	f := &recoveryTest{a: newScheduledOnceTestApp(t, nil), w: scheduledStateTestWindow(), limited: true}
	f.now = f.w.To.Add(5 * time.Minute)
	f.cmd.key = scheduledRunWindowKey(f.w)
	a := f.a
	a.cfg = executeTestConfigWithEmail(t, model.OutputModeTranslatedOnly)
	a.cfg.ScheduleLocation = time.FixedZone("UTC+8", 8*3600)
	a.cfg.Email.RetryTimes = 3
	a.cfg.PublishHook.Enabled = true
	a.cfg.PublishHook.Args = []string{"--dedupe-key", "{publish_dedupe_key}"}
	a.now = func() time.Time { return f.now }
	a.output.writeMarkdown = output.WriteMarkdown
	a.fetch.fetchWindowDetailedContext = func(context.Context, *config.Config, time.Time, time.Time, bool, bool) (fetcher.FetchResult, error) {
		f.fetch++
		if f.fetch != 1 {
			t.Fatal("recovery must not fetch")
		}
		return fetcher.FetchResult{Articles: sampleExecuteArticles()}, nil
	}
	a.ai.summarizeBriefingContext = func(_ context.Context, articles []model.Article, _ []string, _ *time.Location) (model.BriefingSummary, string, error) {
		f.ai++
		if len(articles) != 1 || articles[0].Title != sampleExecuteArticles()[0].Title {
			t.Fatal("input not preserved")
		}
		if f.limited {
			return model.BriefingSummary{}, "", errors.New("You’ve hit your usage limit. private-diagnostic")
		}
		return model.BriefingSummary{Stories: []model.BriefingStory{{Title: "news", Category: articles[0].Category, SourceArticleIDs: []int{1}}}}, "summary", nil
	}
	a.email.sendAlertEmail = func(subject, body string, cfg *config.Config) error {
		if cfg.Email.RetryTimes != 1 {
			t.Fatal("quota alerts must have a single attempt")
		}
		if len(f.alerts) == 0 {
			rec := mustScheduledWindowState(t, a, f.w)
			if rec.Status != "failed" || rec.LeaseID != "" || rec.Fields[recoveryTrigger] != "waiting" || rec.Fields["quota_notice"] != "pending" {
				t.Fatal("quota alert before durable failure")
			}
		}
		f.alerts = append(f.alerts, subject+body)
		return nil
	}
	a.email.resendMarkdownEmail = func(path string, cfg *config.Config) error {
		if cfg.Email.RetryTimes != 1 || a.cfg.Email.RetryTimes != 3 {
			t.Fatal("replay must perform exactly one SMTP attempt without changing normal retry policy")
		}
		f.mail++
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
		if f.failMail {
			return errors.New("unknown delivery")
		}
		return nil
	}
	a.publishHook = func(_ context.Context, _ config.PublishHookConfig, p publishHookRequest) error {
		f.hook++
		if p.PublishDedupeKey != "news-briefing:"+scheduledRunID(f.w) || p.Date != "26.07.27" || p.Period != "1800" {
			t.Fatal("dedupe identity changed")
		}
		if f.failHook {
			return errors.New("hook error")
		}
		return nil
	}
	a.fetch.markSeen = func(arts []model.Article) error {
		if len(arts) != 1 {
			t.Fatal("unexpected seen set")
		}
		f.seen++
		return nil
	}
	err := a.runScheduledBriefingOnceContext(context.Background(), f.w, "cron", true)
	r := mustScheduledWindowState(t, a, f.w)
	if err == nil || r.Status != "failed" || r.Fields[recoveryTrigger] != "waiting" || f.ai != 1 || len(f.alerts) != 1 || r.Error != "quota_exhausted" || r.Fields["quota_notice"] != "accepted" || strings.Contains(f.alerts[0], "private-diagnostic") {
		t.Fatalf("expected single quota failure, code=%s stage=%s calls=%d alerts=%d", r.Fields[recoveryTrigger], r.Fields["stage"], f.ai, len(f.alerts))
	}
	f.limited = false
	return f
}
func (f *recoveryTest) retry() error { return f.a.recoverWindow(context.Background(), f.cmd) }
func TestQuotaRecoveryOnce(t *testing.T) {
	f := quotaFixture(t)
	if f.retry() == nil {
		t.Fatal("early recovery")
	}
	f.now = f.now.Add(recoveryInterval)
	f.limited = true
	if f.retry() == nil || len(f.alerts) != 1 || f.ai != 2 || f.mail != 0 {
		t.Fatal("unexpected repeat notification or sends")
	}
	f.now = f.now.Add(recoveryInterval)
	f.limited = false
	if err := f.retry(); err != nil {
		t.Fatal(err)
	}
	r := mustScheduledWindowState(t, f.a, f.w)
	if r.Status != "done" || r.Fields[recoveryTrigger] != "recovered" || r.EmailSentAt.IsZero() || f.retry() == nil || f.mail != 1 || f.hook != 1 || f.seen != 1 || f.fetch != 1 || len(f.alerts) != 2 {
		t.Fatalf("completion %s mail %d hook %d seen %d fetch %d alerts %d", r.Status, f.mail, f.hook, f.seen, f.fetch, len(f.alerts))
	}
}
func TestQuotaRecoveryChannelSafety(t *testing.T) {
	for _, tc := range []string{"smtp", "publish", "modified", "suppressed", "sent"} {
		t.Run(tc, func(t *testing.T) {
			f := quotaFixture(t)
			f.now = f.now.Add(recoveryInterval)
			f.failMail = tc == "smtp"
			f.failHook = tc == "publish" || tc == "modified"
			if tc == "sent" {
				err := f.a.mutateScheduledState(context.Background(), func(s *scheduledStateFile, now time.Time) (bool, error) {
					rec := s.Windows[f.cmd.key]
					rec.EmailSentAt = now
					s.Windows[f.cmd.key] = rec
					return true, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				if e := f.retry(); e != nil || f.mail != 0 || f.hook != 1 {
					t.Fatal("sent mail repeated")
				}
				return
			}
			if tc == "suppressed" {
				f.a.cfg.PublishHook.Enabled = false
				if f.retry() == nil || f.mail != 0 || f.hook != 0 {
					t.Fatal("configuration mismatch accepted")
				}
				return
			}
			if f.retry() == nil || f.mail != 1 || f.seen != 0 {
				t.Fatal("failed channel not stopped")
			}
			f.failHook = false
			f.failMail = false
			f.now = f.now.Add(recoveryInterval)
			if f.retry() == nil {
				t.Fatal("automatic retry of ambiguous channel")
			}
			f.cmd.manual = true
			if tc == "modified" {
				if e := os.WriteFile(filepath.Join(f.a.cfg.Output.Dir, output.BriefingFileName("26.07.27", "1800")), []byte("changed"), 0600); e != nil {
					t.Fatal(e)
				}
			}
			e := f.retry()
			if tc == "publish" {
				if e != nil || f.hook != 2 || f.seen != 1 {
					t.Fatalf("manual publish recovery %v", e)
				}
			} else if e == nil || tc == "smtp" && f.hook != 0 || tc == "modified" && f.hook != 1 {
				t.Fatal("ambiguous or changed content sent")
			}
			if f.mail != 1 || f.ai != 2 {
				t.Fatal("repeated mail or AI")
			}
		})
	}
}

func TestQuotaRecoveryGuards(t *testing.T) {
	for _, tc := range []string{"expired", "corrupt", "existing", "key", "config", "missing", "manual-after-cutoff", "manual-too-old", "period"} {
		t.Run(tc, func(t *testing.T) {
			f := quotaFixture(t)
			f.now = f.now.Add(recoveryInterval)
			dir := filepath.Join(f.a.quotaRoot(), f.cmd.key)
			input := filepath.Join(dir, "input.json")
			switch tc {
			case "expired":
				f.now = f.w.To.Add(recoveryDeadline)
			case "manual-after-cutoff":
				f.now = f.w.To.Add(5 * time.Hour)
				f.cmd.manual = true
			case "manual-too-old":
				f.now = f.w.To.Add(73 * time.Hour)
				f.cmd.manual = true
			case "key":
				f.cmd.key = "../" + f.cmd.key
			case "corrupt":
				if err := os.WriteFile(input, []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
			case "missing":
				if err := os.Remove(input); err != nil {
					t.Fatal(err)
				}
			case "config":
				f.a.cfg.AI.Models.Default = "other"
			case "existing":
				if err := os.WriteFile(filepath.Join(f.a.cfg.Output.Dir, output.BriefingFileName("26.07.27", "1800")), []byte("keep"), 0600); err != nil {
					t.Fatal(err)
				}
			case "period":
				f.a.cfg.ScheduleLocation = time.UTC
			}
			if e := f.retry(); tc == "manual-after-cutoff" {
				if e != nil || f.mail != 1 || f.hook != 1 {
					t.Fatal("manual restore failed")
				}
			} else if e == nil || f.fetch != 1 || f.ai != 1 || f.mail != 0 || f.hook != 0 {
				t.Fatal("guard failed")
			}
		})
	}
}
func TestQuotaRecoveryLease(t *testing.T) {
	f := quotaFixture(t)
	f.now = f.now.Add(recoveryInterval)
	var wg sync.WaitGroup
	won := make(chan bool, 8)
	for range 8 {
		wg.Go(func() { _, _, e := f.a.claimRecovery(context.Background(), f.cmd); won <- e == nil })
	}
	wg.Wait()
	close(won)
	count := 0
	for ok := range won {
		if ok {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("leases %d", count)
	}
	if err := f.a.runScheduledBriefingOnceContext(context.Background(), f.w, "cron", true); err != nil || f.fetch != 1 {
		t.Fatal("ordinary reconciliation reclaimed failed window")
	}
	f.now = f.now.Add(recoveryInterval)
	if err := f.retry(); err != nil {
		t.Fatal(err)
	}
}
func TestRecoverCommand(t *testing.T) {
	k := scheduledRunWindowKey(scheduledStateTestWindow())
	for _, args := range [][]string{{"recover", "--window", k}, {"recover", "--manual", "--window", k}} {
		if c, e := parseArgs(args); e != nil || c.(recoverCommand).key != k {
			t.Fatal("valid syntax rejected")
		}
	}
	for _, args := range [][]string{{"recover"}, {"recover", "--window", "../bad"}, {"recover", "--window", k, "--window", k}, {"recover", "--window", k, "--publish"}} {
		if _, e := parseArgs(args); e == nil {
			t.Fatal("bad flags accepted")
		}
	}
}

func TestQuotaRecoveryTranslationAndDisabledPublish(t *testing.T) {
	a := newScheduledOnceTestApp(t, nil)
	a.cfg = executeTestConfigWithEmail(t, model.OutputModeTranslatedOnly)
	a.cfg.ScheduleLocation = time.FixedZone("UTC+8", 8*3600)
	a.cfg.Output.IncludeFilteredArticles = true
	a.cfg.PublishHook.Enabled = true
	a.suppressPublishHook = true
	w := scheduledStateTestWindow()
	now := w.To.Add(time.Minute)
	a.now = func() time.Time { return now }
	a.output.writeMarkdown = output.WriteMarkdown
	a.fetch.fetchWindowDetailedContext = func(context.Context, *config.Config, time.Time, time.Time, bool, bool) (fetcher.FetchResult, error) {
		return fetcher.FetchResult{Articles: sampleExecuteArticles(), FilteredArticles: sampleExecuteArticles()}, nil
	}
	a.ai.summarizeBriefingContext = func(context.Context, []model.Article, []string, *time.Location) (model.BriefingSummary, string, error) {
		return model.BriefingSummary{}, "summary", nil
	}
	calls, alerts, mail := 0, 0, 0
	a.ai.translateContext = func(context.Context, []model.Article, []string, *time.Location) (string, error) {
		calls++
		if calls == 1 {
			return "", errors.New("usage_limit_reached")
		}
		return "translated", nil
	}
	a.email.sendAlertEmail = func(string, string, *config.Config) error { alerts++; return nil }
	a.email.resendMarkdownEmail = func(string, *config.Config) error { mail++; return nil }
	a.publishHook = func(context.Context, config.PublishHookConfig, publishHookRequest) error {
		t.Fatal("recovery enabled previously suppressed publishing")
		return nil
	}
	if e := a.runScheduledBriefingOnceContext(context.Background(), w, "cron", true); e == nil || alerts != 1 {
		t.Fatal("expected one quota alert")
	}
	a.suppressPublishHook = false
	now = now.Add(recoveryInterval)
	if e := a.recoverWindow(context.Background(), recoverCommand{key: scheduledRunWindowKey(w)}); e != nil || mail != 1 || calls != 2 || alerts != 2 {
		t.Fatalf("translation recovery: %v, deliveries %d, calls %d, alerts %d", e, mail, calls, alerts)
	}
}
