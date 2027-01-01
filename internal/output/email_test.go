package output

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/walker1211/news-briefing/internal/config"
	"github.com/walker1211/news-briefing/internal/fetcher"
	"github.com/walker1211/news-briefing/internal/model"
)

func TestBuildEmailBodyPreservesBodyOrderAndSingleTitle(t *testing.T) {
	briefing := &model.Briefing{
		Date:       "26.03.27",
		Period:     "1400",
		RawContent: "TRANSLATED\n\n---\n\nORIGINAL",
	}

	got := buildEmailBody(briefing, nil)
	title := "国际资讯简报 26.03.27 午间 14:00"
	if strings.Count(got, title) != 1 {
		t.Fatalf("buildEmailBody() title count = %d, want 1 in %q", strings.Count(got, title), got)
	}
	if !strings.Contains(got, "TRANSLATED\n\n---\n\nORIGINAL") {
		t.Fatalf("buildEmailBody() body = %q", got)
	}
}

func TestBuildEmailBodyKeepsDefaultHeaderAndOmitsTopHeroImage(t *testing.T) {
	briefing := &model.Briefing{
		Date:       "26.06.06",
		Period:     "0800",
		Articles:   []model.Article{{ImageURL: "https://example.com/hero.jpg"}},
		RawContent: "## AI/科技\n\n### Claude 服务异常\n**摘要：** ...",
	}

	got := buildEmailBody(briefing, nil)
	wantPrefix := "# 国际资讯简报 26.06.06 早间 08:00\n\n## AI/科技"
	if !strings.HasPrefix(got, wantPrefix) {
		t.Fatalf("buildEmailBody() = %q, want prefix %q", got, wantPrefix)
	}
	if strings.Contains(got, "![封面图]") {
		t.Fatalf("buildEmailBody() injected top hero image: %q", got)
	}
}

func TestBuildEmailBodyOmitsFailedSectionWhenNoFailures(t *testing.T) {
	briefing := &model.Briefing{
		Date:       "26.03.18",
		Period:     "1400",
		RawContent: "## AI/科技\n\n正文",
	}

	got := buildEmailBody(briefing, nil)
	if strings.Contains(got, "抓取异常") {
		t.Fatalf("buildEmailBody() = %q, want no failure section", got)
	}
}

func TestBuildEmailBodyAppendsFailedSection(t *testing.T) {
	briefing := &model.Briefing{
		Date:       "26.03.18",
		Period:     "1400",
		RawContent: "## AI/科技\n\n正文",
	}
	failed := []fetcher.FailedSource{{
		Name: "Reddit Singularity",
		Err:  errors.New("http error: 403 Forbidden"),
	}}

	got := buildEmailBody(briefing, failed)
	wantParts := []string{
		"国际资讯简报 26.03.18 午间 14:00",
		"## AI/科技",
		"---\n抓取异常",
		"- Reddit Singularity: http error: 403 Forbidden",
	}
	for _, want := range wantParts {
		if !strings.Contains(got, want) {
			t.Fatalf("buildEmailBody() = %q, want substring %q", got, want)
		}
	}
}

func TestBuildEmailBodyRedactsSecretsFromFailedSource(t *testing.T) {
	briefing := &model.Briefing{Date: "26.03.18", Period: "1400", RawContent: "正文"}
	failed := []fetcher.FailedSource{{
		Name: "RSSHub",
		Err:  errors.New(`Get "https://rsshub.example.com/feed?code=deadbeef&lang=zh": no such host`),
	}}

	got := buildEmailBody(briefing, failed)
	if strings.Contains(got, "deadbeef") {
		t.Fatalf("buildEmailBody() = %q, leaked RSSHub access code", got)
	}
	if !strings.Contains(got, "code=[REDACTED]") {
		t.Fatalf("buildEmailBody() = %q, want redacted RSSHub access code", got)
	}
}

func TestBuildDeepEmailBodyUsesDeepTitle(t *testing.T) {
	briefing := &model.Briefing{RawContent: "正文"}
	got := buildDeepEmailBody("Claude", briefing, nil)
	if !strings.Contains(got, "国际资讯话题深挖 | Claude") {
		t.Fatalf("buildDeepEmailBody() = %q", got)
	}
}

func TestBuildDeepEmailBodyAppendsFailedSection(t *testing.T) {
	briefing := &model.Briefing{RawContent: "正文"}
	failed := []fetcher.FailedSource{{
		Name: "HN",
		Err:  errors.New("timeout"),
	}}

	got := buildDeepEmailBody("Claude", briefing, failed)
	wantParts := []string{
		"国际资讯话题深挖 | Claude",
		"正文",
		"---\n抓取异常",
		"- HN: timeout",
	}
	for _, want := range wantParts {
		if !strings.Contains(got, want) {
			t.Fatalf("buildDeepEmailBody() = %q, want substring %q", got, want)
		}
	}
}

func TestBuildHTMLBodyRendersStructuredNewsletter(t *testing.T) {
	body := strings.Join([]string{
		"国际资讯简报 26.05.26 晚间 18:00",
		"",
		"== AI/科技 (1篇) ==",
		"",
		"1. Claude Code 更新 <Beta>",
		"**摘要：** 这是摘要内容。",
		"   Source: Anthropic | 2026-05-26 18:00",
		"   Link: https://example.com/articles/very-long-path?utm_source=rss&from=mail",
		"",
	}, "\n")

	got := buildHTMLBody(body)
	wantParts := []string{
		"newsletter-shell",
		"newsletter-card",
		"<h1>国际资讯简报 26.05.26 晚间 18:00</h1>",
		"<h2>AI/科技 <span>1篇</span></h2>",
		`<article class="news-item">`,
		"<h3>Claude Code 更新 &lt;Beta&gt;</h3>",
		`<p class="summary"><strong>摘要：</strong>这是摘要内容。</p>`,
		`<p class="meta">Anthropic · 2026-05-26 18:00</p>`,
		`<a class="source-link" href="https://example.com/articles/very-long-path?utm_source=rss&amp;from=mail">原文链接</a>`,
		"overflow-wrap:anywhere",
	}
	for _, want := range wantParts {
		if !strings.Contains(got, want) {
			t.Fatalf("buildHTMLBody() = %q, want substring %q", got, want)
		}
	}
	if strings.Contains(got, "email-body") || strings.Contains(got, "white-space:pre-wrap") {
		t.Fatalf("buildHTMLBody() still renders as pre-wrapped text dump: %q", got)
	}
	if strings.Contains(got, ">https://example.com/articles/very-long-path") {
		t.Fatalf("buildHTMLBody() exposes long URL as visible text: %q", got)
	}
}

func TestBuildHTMLBodyRendersBriefingMarkdownHeadings(t *testing.T) {
	body := strings.Join([]string{
		"# 国际资讯简报 26.05.26 晚间 18:00",
		"",
		"## AI/科技",
		"",
		"### 优步称AI支出越来越难证明合理",
		"**摘要：** 优步总裁表示，公司越来越难证明高额AI投入的合理性。  ",
		"**影响：** 大型企业可能转向更严格的ROI审查。  ",
		"> 来源: The Verge；Reddit Singularity | 2026-05-26 17:55；17:44",
		"",
	}, "\n")

	got := buildHTMLBody(body)
	wantParts := []string{
		"<h1>国际资讯简报 26.05.26 晚间 18:00</h1>",
		"<h2>AI/科技</h2>",
		`<article class="news-item">`,
		"<h3>优步称AI支出越来越难证明合理</h3>",
		`<p class="summary"><strong>摘要：</strong>优步总裁表示，公司越来越难证明高额AI投入的合理性。</p>`,
		`<p class="impact"><strong>影响：</strong>大型企业可能转向更严格的ROI审查。</p>`,
		`<p class="meta">The Verge；Reddit Singularity · 2026-05-26 17:55；17:44</p>`,
	}
	for _, want := range wantParts {
		if !strings.Contains(got, want) {
			t.Fatalf("buildHTMLBody() = %q, want substring %q", got, want)
		}
	}
	if strings.Contains(got, "# 国际资讯") || strings.Contains(got, "**摘要：**") || strings.Contains(got, "&gt; 来源") {
		t.Fatalf("buildHTMLBody() leaked markdown syntax: %q", got)
	}
}

func TestBuildHTMLBodyRendersNamedSourceCitationsAsLinks(t *testing.T) {
	body := strings.Join([]string{
		"## AI/科技",
		"### 一条新闻",
		"> 来源: [Official](<https://example.com/official>)、[Media](<https://example.com/report>) | 2026-08-16 08:00",
	}, "\n")

	got := buildHTMLBody(body)
	for _, want := range []string{
		`<a href="https://example.com/official">Official</a>`,
		`<a href="https://example.com/report">Media</a>`,
		`2026-08-16 08:00`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("buildHTMLBody() = %q, want substring %q", got, want)
		}
	}
	if strings.Contains(got, "[Official]") {
		t.Fatalf("buildHTMLBody() leaked citation markdown: %q", got)
	}
}

func TestBuildHTMLBodyRendersGroupedOverviewCategoryHeadings(t *testing.T) {
	body := strings.Join([]string{
		"# 国际资讯简报 26.05.26 晚间 18:00",
		"",
		"## 今日速览",
		"",
		"### AI/科技",
		"- Claude 服务异常。",
		"",
		"### 国际政治",
		"- 中东局势升温。",
		"",
		"## AI/科技",
		"",
		"### Claude 服务异常",
		"**摘要：** 服务出现异常。",
	}, "\n")

	got := buildHTMLBody(body)
	wantParts := []string{
		`<section class="briefing-section section-overview"><h2>今日速览</h2>`,
		`<h3 class="overview-category">AI/科技</h3>`,
		`<p class="overview-item">Claude 服务异常。</p>`,
		`<h3 class="overview-category">国际政治</h3>`,
		`<p class="overview-item">中东局势升温。</p>`,
		`<article class="news-item"><h3>Claude 服务异常</h3>`,
	}
	for _, want := range wantParts {
		if !strings.Contains(got, want) {
			t.Fatalf("buildHTMLBody() = %q, want substring %q", got, want)
		}
	}
	if strings.Contains(got, `<article class="news-item"><h3>AI/科技</h3>`) || strings.Contains(got, `<article class="news-item"><h3>国际政治</h3>`) {
		t.Fatalf("buildHTMLBody() rendered overview category as article: %q", got)
	}
}

func TestBuildHTMLBodyRendersMarkdownImages(t *testing.T) {
	body := strings.Join([]string{
		"# Claude 服务异常",
		"",
		"![封面图](https://example.com/hero.jpg)",
		"",
		"## AI/科技",
		"",
		"### Claude <服务> 异常",
		"![Claude <cover>](https://example.com/story.jpg?x=1&y=2)",
		"**摘要：** 服务出现异常。",
		"",
	}, "\n")

	got := buildHTMLBody(body)
	wantParts := []string{
		`<figure class="briefing-image hero-image"><img src="https://example.com/hero.jpg" alt="封面图"></figure>`,
		`<figure class="briefing-image"><img src="https://example.com/story.jpg?x=1&amp;y=2" alt="Claude &lt;cover&gt;"></figure>`,
		`.briefing-image`,
	}
	for _, want := range wantParts {
		if !strings.Contains(got, want) {
			t.Fatalf("buildHTMLBody() = %q, want substring %q", got, want)
		}
	}
	if strings.Contains(got, "![封面图]") || strings.Contains(got, "![Claude") {
		t.Fatalf("buildHTMLBody() leaked markdown image syntax: %q", got)
	}
	if strings.Contains(got, `loading="lazy"`) {
		t.Fatalf("buildHTMLBody() kept lazy loading on email images: %q", got)
	}

	articleStart := strings.Index(got, `<article class="news-item"><h3>Claude &lt;服务&gt; 异常</h3>`)
	storyImage := strings.Index(got, `alt="Claude &lt;cover&gt;"`)
	articleEnd := strings.Index(got[articleStart:], "</article>")
	if articleStart < 0 || storyImage < articleStart || articleEnd < 0 || storyImage > articleStart+articleEnd {
		t.Fatalf("story image is not inside article flow: %q", got)
	}
}

func TestBuildHTMLBodyStylesBriefingSectionsAndWarningBlocks(t *testing.T) {
	body := strings.Join([]string{
		"# 国际资讯简报 26.05.26 晚间 18:00",
		"",
		"## AI/科技",
		"AI 正文",
		"",
		"---",
		"## 今日态势",
		"中东仍是今日最大风险源。",
		"",
		"---",
		"## 未命中关键词的候选新闻",
		"候选新闻列表。",
		"",
		"## Watch 站点异常",
		"- Watch 站点异常：Claude Platform Release Notes — 抓取失败：release notes fragment \"plugins\" not found",
		"",
		"---",
		"抓取异常",
		"- X coverage/OpenAI: target may not fully cover requested window: limit-reached",
	}, "\n")

	got := renderNewsletterHTML(body)
	wantParts := []string{
		`<section class="briefing-section section-news"><h2>AI/科技</h2>`,
		`<section class="briefing-section section-status"><h2>今日态势</h2>`,
		`<section class="briefing-section section-candidates"><h2>未命中关键词的候选新闻</h2>`,
		`<section class="briefing-section warning-block watch-warning"><h2>Watch 站点异常</h2>`,
		`<p class="warning-item">Watch 站点异常：Claude Platform Release Notes — 抓取失败：release notes fragment &#34;plugins&#34; not found</p>`,
		`<section class="briefing-section warning-block fetch-warning"><h2>抓取异常</h2>`,
		`<p class="warning-item">X coverage/OpenAI: target may not fully cover requested window: limit-reached</p>`,
	}
	for _, want := range wantParts {
		if !strings.Contains(got, want) {
			t.Fatalf("renderNewsletterHTML() = %q, want substring %q", got, want)
		}
	}
	if strings.Contains(got, `<p class="paragraph">---</p>`) {
		t.Fatalf("renderNewsletterHTML() rendered markdown separator: %q", got)
	}

	withoutWarnings := renderNewsletterHTML(strings.Join([]string{
		"# 国际资讯简报 26.05.26 晚间 18:00",
		"",
		"## AI/科技",
		"AI 正文",
	}, "\n"))
	if strings.Contains(withoutWarnings, "warning-block") || strings.Contains(withoutWarnings, "warning-item") {
		t.Fatalf("renderNewsletterHTML() rendered warning styling without warning sections: %q", withoutWarnings)
	}
}

func TestBuildHTMLBodyStylesCategoryTitlesWithoutCandidateBackground(t *testing.T) {
	body := strings.Join([]string{
		"# 国际资讯简报 26.05.26 晚间 18:00",
		"",
		"## AI/科技",
		"AI 正文",
		"",
		"## 国际政治",
		"政治正文",
		"",
		"## 未命中关键词的候选新闻",
		"候选新闻列表。",
	}, "\n")

	got := buildHTMLBody(body)
	wantParts := []string{
		`.section-news h2{padding-top:0;border-top:0;color:#2563eb;`,
		`.section-candidates{padding:0;border:0;background:transparent;`,
		`.section-candidates h2{padding-top:0;border-top:0;color:#7c3aed;`,
		`<section class="briefing-section section-news"><h2>AI/科技</h2>`,
		`<section class="briefing-section section-news"><h2>国际政治</h2>`,
		`<section class="briefing-section section-candidates"><h2>未命中关键词的候选新闻</h2>`,
	}
	for _, want := range wantParts {
		if !strings.Contains(got, want) {
			t.Fatalf("buildHTMLBody() = %q, want substring %q", got, want)
		}
	}
	if strings.Contains(got, `.section-candidates{padding:16px 18px`) || strings.Contains(got, `.section-candidates{background:#`) {
		t.Fatalf("buildHTMLBody() gives candidate section a card background: %q", got)
	}
}

func TestBuildHTMLBodyRendersSearchLimitReachedWarningItems(t *testing.T) {
	body := strings.Join([]string{
		"# 国际资讯简报 26.05.26 晚间 18:00",
		"",
		"抓取异常",
		"- X coverage/search:Codex limits: target may not fully cover requested window: limit-reached",
		"- X coverage/OpenAI: target may not fully cover requested window: limit-reached",
	}, "\n")

	got := renderNewsletterHTML(body)
	wantParts := []string{
		`<section class="briefing-section warning-block fetch-warning"><h2>抓取异常</h2>`,
		`<p class="warning-item">X coverage/search:Codex limits: target may not fully cover requested window: limit-reached</p>`,
		`<p class="warning-item">X coverage/OpenAI: target may not fully cover requested window: limit-reached</p>`,
	}
	for _, want := range wantParts {
		if !strings.Contains(got, want) {
			t.Fatalf("renderNewsletterHTML() = %q, want substring %q", got, want)
		}
	}
}

func TestBuildHTMLBodyRendersFetchWarningBlockWhenOnlySearchLimitReachedIsPresent(t *testing.T) {
	body := strings.Join([]string{
		"# 国际资讯简报 26.05.26 晚间 18:00",
		"",
		"抓取异常",
		"- X coverage/search:Codex limits: target may not fully cover requested window: limit-reached",
	}, "\n")

	got := renderNewsletterHTML(body)
	wantParts := []string{
		`<section class="briefing-section warning-block fetch-warning"><h2>抓取异常</h2>`,
		`<p class="warning-item">X coverage/search:Codex limits: target may not fully cover requested window: limit-reached</p>`,
	}
	for _, want := range wantParts {
		if !strings.Contains(got, want) {
			t.Fatalf("renderNewsletterHTML() = %q, want substring %q", got, want)
		}
	}
}

func TestBuildHTMLBodyRendersFollowDirectionBoldLabels(t *testing.T) {
	body := strings.Join([]string{
		"# 国际资讯简报 26.05.26 晚间 18:00",
		"",
		"## 今日最值得追的方向",
		"",
		"### 方向1：美国对伊朗打击与霍尔木兹风险",
		"**为什么值得追：** 这是原因。  ",
		"**接下来关注什么：** 看会议纪要。",
		"**深挖命令：** `./news-briefing deep \"US Iran\" --ignore-seen`",
	}, "\n")

	got := renderNewsletterHTML(body)
	wantParts := []string{
		`<p class="markdown-label"><strong>为什么值得追：</strong>这是原因。</p>`,
		`<p class="markdown-label"><strong>接下来关注什么：</strong>看会议纪要。</p>`,
		`<p class="markdown-label"><strong>深挖命令：</strong><code>./news-briefing deep &#34;US Iran&#34; --ignore-seen</code></p>`,
	}
	for _, want := range wantParts {
		if !strings.Contains(got, want) {
			t.Fatalf("renderNewsletterHTML() = %q, want substring %q", got, want)
		}
	}
	if strings.Contains(got, "**为什么值得追：**") || strings.Contains(got, "`./news-briefing") {
		t.Fatalf("renderNewsletterHTML() leaked markdown emphasis syntax: %q", got)
	}
}

func TestSendMarkdownFileUsesHTMLMailPathWithPlainFallback(t *testing.T) {
	dir := t.TempDir()
	outputDir := filepath.Join(dir, "output")
	if err := os.Mkdir(outputDir, 0o755); err != nil {
		t.Fatalf("Mkdir() error = %v", err)
	}
	path := filepath.Join(outputDir, "26.04.13-晚间-1800.md")
	body := "简报\n   Link: https://example.com/articles/very-long-path?utm_source=rss&from=mail"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	cfg := &config.Config{Output: config.OutputCfg{Dir: outputDir}, Email: config.Email{RetryTimes: 1}}
	sender := NewEmailSender()
	sender.smtpSend = func(cfg *config.Config, subject, body, password string) error {
		return errors.New("plain text SMTP sender should not be used for email delivery")
	}
	var gotSubject string
	var gotText string
	var gotHTML string
	sender.smtpHTMLSend = func(cfg *config.Config, subject, textBody, htmlBody string, inlineImages []emailInlineImage, password string) error {
		gotSubject = subject
		gotText = textBody
		gotHTML = htmlBody
		return nil
	}
	t.Setenv("EMAIL_SMTP_AUTH_CODE", "secret")

	if err := sender.SendMarkdownFile(path, cfg); err != nil {
		t.Fatalf("SendMarkdownFile() error = %v", err)
	}
	if gotSubject != "国际资讯简报 26.04.13 晚间 18:00" {
		t.Fatalf("subject = %q", gotSubject)
	}
	if gotText != body {
		t.Fatalf("plain fallback = %q, want %q", gotText, body)
	}
	if !strings.Contains(gotHTML, `<a class="source-link" href="https://example.com/articles/very-long-path?utm_source=rss&amp;from=mail">原文链接</a>`) {
		t.Fatalf("html body = %q", gotHTML)
	}
	if strings.Contains(gotHTML, ">https://example.com/articles/very-long-path") {
		t.Fatalf("html body exposes long URL as visible text: %q", gotHTML)
	}
}

func TestSendMarkdownFileEmbedsLocalImagesInline(t *testing.T) {
	dir := t.TempDir()
	outputDir := filepath.Join(dir, "output")
	assetDir := filepath.Join(outputDir, "assets", "26.04.13-1800")
	if err := os.MkdirAll(assetDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	imagePath := filepath.Join(assetDir, "story.jpg")
	if err := os.WriteFile(imagePath, testJPEGBytes(t, 640, 373), 0o644); err != nil {
		t.Fatalf("WriteFile() image error = %v", err)
	}
	remoteImageData := testPNGBytes(t, 640, 373)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "width=640&crop=smart" {
			http.Error(w, "bad query", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(remoteImageData)
	}))
	defer server.Close()

	path := filepath.Join(outputDir, "26.04.13-晚间-1800.md")
	body := strings.Join([]string{
		"# 国际资讯简报 26.04.13 晚间 18:00",
		"",
		"## AI/科技",
		"",
		"### Claude 服务异常",
		"![Claude 服务异常](assets/26.04.13-1800/story.jpg)",
		"![远程图](" + server.URL + "/remote.jpg?width=640&amp;crop=smart)",
		"**摘要：** 服务异常。",
	}, "\n")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("WriteFile() markdown error = %v", err)
	}

	cfg := &config.Config{Output: config.OutputCfg{Dir: outputDir}, Email: config.Email{RetryTimes: 1}}
	sender := NewEmailSender()
	var gotHTML string
	var gotInline []emailInlineImage
	var gotRemoteData []byte
	sender.smtpHTMLSend = func(cfg *config.Config, subject, textBody, htmlBody string, inlineImages []emailInlineImage, password string) error {
		gotHTML = htmlBody
		gotInline = inlineImages
		if len(inlineImages) > 1 {
			data, err := os.ReadFile(inlineImages[1].Path)
			if err != nil {
				return err
			}
			gotRemoteData = data
		}
		return nil
	}
	t.Setenv("EMAIL_SMTP_AUTH_CODE", "secret")

	if err := sender.SendMarkdownFile(path, cfg); err != nil {
		t.Fatalf("SendMarkdownFile() error = %v", err)
	}
	if !strings.Contains(gotHTML, `src="cid:news-briefing-image-1@news-briefing"`) {
		t.Fatalf("html body = %q, want local image CID", gotHTML)
	}
	if strings.Contains(gotHTML, `src="assets/26.04.13-1800/story.jpg"`) {
		t.Fatalf("html body leaked local relative image path: %q", gotHTML)
	}
	if !strings.Contains(gotHTML, `src="cid:news-briefing-image-2@news-briefing"`) {
		t.Fatalf("html body = %q, want remote image CID", gotHTML)
	}
	if strings.Contains(gotHTML, server.URL) {
		t.Fatalf("html body leaked remote image URL after inline download: %q", gotHTML)
	}
	if len(gotInline) != 2 {
		t.Fatalf("inline images = %v, want 2", gotInline)
	}
	if gotInline[0].Path != imagePath {
		t.Fatalf("local inline image path = %q, want %q", gotInline[0].Path, imagePath)
	}
	if gotInline[0].CID != "news-briefing-image-1@news-briefing" {
		t.Fatalf("local inline image CID = %q", gotInline[0].CID)
	}
	if gotInline[1].CID != "news-briefing-image-2@news-briefing" {
		t.Fatalf("remote inline image CID = %q", gotInline[1].CID)
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(gotRemoteData))
	if err != nil {
		t.Fatalf("remote inline image decode error = %v", err)
	}
	if config.Width != 640 || config.Height != 373 {
		t.Fatalf("remote inline image size = %dx%d, want 640x373", config.Width, config.Height)
	}
}

func TestSendMarkdownFileCompressesLargeLocalImagesWithoutModifyingSource(t *testing.T) {
	dir := t.TempDir()
	outputDir := filepath.Join(dir, "output")
	assetDir := filepath.Join(outputDir, "assets", "26.04.13-1800")
	if err := os.MkdirAll(assetDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	imagePath := filepath.Join(assetDir, "large.jpg")
	original := testJPEGBytes(t, 2400, 1800)
	if err := os.WriteFile(imagePath, original, 0o644); err != nil {
		t.Fatalf("WriteFile() image error = %v", err)
	}

	path := filepath.Join(outputDir, "26.04.13-晚间-1800.md")
	body := strings.Join([]string{
		"# 国际资讯简报 26.04.13 晚间 18:00",
		"",
		"## AI/科技",
		"",
		"### Claude 服务异常",
		"![Claude 服务异常](assets/26.04.13-1800/large.jpg)",
	}, "\n")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("WriteFile() markdown error = %v", err)
	}

	cfg := &config.Config{Output: config.OutputCfg{Dir: outputDir}, Email: config.Email{RetryTimes: 1}}
	sender := NewEmailSender()
	var gotInlinePath string
	var gotInlineData []byte
	sender.smtpHTMLSend = func(cfg *config.Config, subject, textBody, htmlBody string, inlineImages []emailInlineImage, password string) error {
		if len(inlineImages) != 1 {
			return errors.New("expected one inline image")
		}
		gotInlinePath = inlineImages[0].Path
		var err error
		gotInlineData, err = os.ReadFile(gotInlinePath)
		return err
	}
	t.Setenv("EMAIL_SMTP_AUTH_CODE", "secret")

	if err := sender.SendMarkdownFile(path, cfg); err != nil {
		t.Fatalf("SendMarkdownFile() error = %v", err)
	}
	if gotInlinePath == "" || gotInlinePath == imagePath {
		t.Fatalf("inline image path = %q, want a temporary compressed copy", gotInlinePath)
	}
	if len(gotInlineData) > maxEmailInlineImageBytes {
		t.Fatalf("inline image size = %d, want <= %d", len(gotInlineData), maxEmailInlineImageBytes)
	}
	config, format, err := image.DecodeConfig(bytes.NewReader(gotInlineData))
	if err != nil {
		t.Fatalf("DecodeConfig(inline image) error = %v", err)
	}
	if format != "jpeg" {
		t.Fatalf("inline image format = %q, want jpeg", format)
	}
	if config.Width > maxEmailInlineImageDimension || config.Height > maxEmailInlineImageDimension {
		t.Fatalf("inline image dimensions = %dx%d, want each <= %d", config.Width, config.Height, maxEmailInlineImageDimension)
	}
	after, err := os.ReadFile(imagePath)
	if err != nil {
		t.Fatalf("ReadFile(original image) error = %v", err)
	}
	if !bytes.Equal(after, original) {
		t.Fatal("SendMarkdownFile() modified the original output asset")
	}
	if _, err := os.Stat(gotInlinePath); !os.IsNotExist(err) {
		t.Fatalf("temporary inline image still exists after send: %v", err)
	}
}

func TestSendMarkdownFileOmitsUnsafeInlineImageWithoutDecoding(t *testing.T) {
	dir := t.TempDir()
	outputDir := filepath.Join(dir, "output")
	assetDir := filepath.Join(outputDir, "assets", "26.04.13-1800")
	if err := os.MkdirAll(assetDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	imagePath := filepath.Join(assetDir, "unsafe.png")
	unsafeImage := testPNGConfigBytes(t, 10_000, 5_001)
	if err := os.WriteFile(imagePath, unsafeImage, 0o644); err != nil {
		t.Fatalf("WriteFile() image error = %v", err)
	}

	path := filepath.Join(outputDir, "26.04.13-晚间-1800.md")
	body := strings.Join([]string{
		"# 国际资讯简报 26.04.13 晚间 18:00",
		"",
		"## AI/科技",
		"",
		"### Claude 服务异常",
		"![Claude 服务异常](assets/26.04.13-1800/unsafe.png)",
	}, "\n")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("WriteFile() markdown error = %v", err)
	}

	cfg := &config.Config{Output: config.OutputCfg{Dir: outputDir}, Email: config.Email{RetryTimes: 1}}
	sender := NewEmailSender()
	var gotHTML string
	var gotInline []emailInlineImage
	sender.smtpHTMLSend = func(cfg *config.Config, subject, textBody, htmlBody string, inlineImages []emailInlineImage, password string) error {
		gotHTML = htmlBody
		gotInline = inlineImages
		return nil
	}
	t.Setenv("EMAIL_SMTP_AUTH_CODE", "secret")

	if err := sender.SendMarkdownFile(path, cfg); err != nil {
		t.Fatalf("SendMarkdownFile() error = %v", err)
	}
	if len(gotInline) != 0 {
		t.Fatalf("inline images = %v, want unsafe image omitted", gotInline)
	}
	if strings.Contains(gotHTML, "<img") || strings.Contains(gotHTML, "unsafe.png") || strings.Contains(gotHTML, "cid:") {
		t.Fatalf("html body retained unsafe inline image: %q", gotHTML)
	}
}

func testPNGConfigBytes(t *testing.T, width int, height int) []byte {
	t.Helper()
	data := testPNGBytes(t, 1, 1)
	if len(data) < 33 {
		t.Fatalf("test PNG length = %d, want at least 33", len(data))
	}
	binary.BigEndian.PutUint32(data[16:20], uint32(width))
	binary.BigEndian.PutUint32(data[20:24], uint32(height))
	binary.BigEndian.PutUint32(data[29:33], crc32.ChecksumIEEE(data[12:29]))
	return data
}

func TestNewHTMLMessageEmbedsInlineImages(t *testing.T) {
	dir := t.TempDir()
	firstImagePath := filepath.Join(dir, "story.jpg")
	if err := os.WriteFile(firstImagePath, []byte("image data"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	secondImagePath := filepath.Join(dir, "chart.png")
	if err := os.WriteFile(secondImagePath, []byte("chart data"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	cfg := &config.Config{Email: config.Email{From: "from@example.com", To: "to@example.com"}}

	htmlBody := `<img src="cid:news-briefing-image-1@news-briefing"><img src="cid:news-briefing-image-2@news-briefing">`
	message := newHTMLMessage(cfg, "Subject", "plain", htmlBody, []emailInlineImage{
		{Path: firstImagePath, CID: "news-briefing-image-1@news-briefing"},
		{Path: secondImagePath, CID: "news-briefing-image-2@news-briefing"},
	})
	var rendered strings.Builder
	if _, err := message.WriteTo(&rendered); err != nil {
		t.Fatalf("WriteTo() error = %v", err)
	}
	got := rendered.String()
	wantParts := []string{
		"Content-Type: multipart/related;",
		"Content-Type: multipart/alternative;",
		"Content-ID: <news-briefing-image-1@news-briefing>",
		"Content-ID: <news-briefing-image-2@news-briefing>",
		"Content-Disposition: inline; filename=\"story.jpg\"",
		"Content-Type: image/jpeg; name=\"story.jpg\"",
		"Content-Disposition: inline; filename=\"chart.png\"",
		"Content-Type: image/png; name=\"chart.png\"",
	}
	for _, want := range wantParts {
		if !strings.Contains(got, want) {
			t.Fatalf("message = %q, want substring %q", got, want)
		}
	}

	parsed, err := mail.ReadMessage(strings.NewReader(got))
	if err != nil {
		t.Fatalf("ReadMessage() error = %v", err)
	}
	referenced := map[string]int{}
	embedded := map[string]int{}
	collectMIMECIDs(t, parsed.Header.Get("Content-Type"), "", parsed.Body, referenced, embedded)
	if len(referenced) != 2 || len(embedded) != 2 {
		t.Fatalf("full MIME CID counts = references:%d Content-IDs:%d, want 2 and 2", len(referenced), len(embedded))
	}
	for cid, count := range referenced {
		if count != 1 || embedded[cid] != 1 {
			t.Fatalf("full MIME cid:%s counts = references:%d Content-IDs:%d, want 1 and 1", cid, count, embedded[cid])
		}
	}
	for cid, count := range embedded {
		if count != 1 || referenced[cid] != 1 {
			t.Fatalf("full MIME Content-ID %s counts = embedded:%d references:%d, want 1 and 1", cid, count, referenced[cid])
		}
	}
}

func collectMIMECIDs(t *testing.T, contentType string, contentID string, body io.Reader, referenced map[string]int, embedded map[string]int) {
	t.Helper()
	if cid := strings.Trim(strings.TrimSpace(contentID), "<>"); cid != "" {
		embedded[cid]++
	}
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		t.Fatalf("ParseMediaType(%q) error = %v", contentType, err)
	}
	if strings.HasPrefix(mediaType, "multipart/") {
		reader := multipart.NewReader(body, params["boundary"])
		for {
			part, err := reader.NextPart()
			if errors.Is(err, io.EOF) {
				return
			}
			if err != nil {
				t.Fatalf("NextPart() error = %v", err)
			}
			collectMIMECIDs(t, part.Header.Get("Content-Type"), part.Header.Get("Content-ID"), part, referenced, embedded)
		}
	}
	if mediaType != "text/html" {
		return
	}
	htmlBody, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("ReadAll(text/html) error = %v", err)
	}
	pattern := regexp.MustCompile(`cid:([A-Za-z0-9._@-]+)`)
	for _, match := range pattern.FindAllSubmatch(htmlBody, -1) {
		referenced[string(match[1])]++
	}
}

func TestEmailSenderRejectsNilInputs(t *testing.T) {
	sender := NewEmailSender()
	cfg := &config.Config{}
	briefing := &model.Briefing{}
	tests := []struct {
		name    string
		send    func() error
		wantErr string
	}{
		{
			name:    "send email nil config",
			send:    func() error { return sender.SendEmail(briefing, nil, nil) },
			wantErr: "config is nil",
		},
		{
			name:    "send email nil briefing",
			send:    func() error { return sender.SendEmail(nil, cfg, nil) },
			wantErr: "briefing is nil",
		},
		{
			name:    "send deep email nil config",
			send:    func() error { return sender.SendDeepEmail("Claude", briefing, nil, nil) },
			wantErr: "config is nil",
		},
		{
			name:    "send deep email nil briefing",
			send:    func() error { return sender.SendDeepEmail("Claude", nil, cfg, nil) },
			wantErr: "briefing is nil",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.send()
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("send() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestBriefingSubjectFromMarkdownFilename(t *testing.T) {
	subject, err := briefingSubjectFromMarkdownFilename("output/26.04.13-晚间-1800.md")
	if err != nil {
		t.Fatalf("briefingSubjectFromMarkdownFilename() error = %v", err)
	}
	if subject != "国际资讯简报 26.04.13 晚间 18:00" {
		t.Fatalf("subject = %q", subject)
	}
}

func TestBriefingSubjectFromMarkdownFilenameRejectsInvalidName(t *testing.T) {
	_, err := briefingSubjectFromMarkdownFilename("output/bad-name.md")
	if err == nil || !strings.Contains(err.Error(), "markdown filename") {
		t.Fatalf("briefingSubjectFromMarkdownFilename() error = %v", err)
	}
}

func TestSendMarkdownFileRejectsFileOutsideOutputDir(t *testing.T) {
	cfg := &config.Config{Output: config.OutputCfg{Dir: "output"}}
	err := SendMarkdownFile("/tmp/26.04.13-晚间-1800.md", cfg)
	if err == nil || !strings.Contains(err.Error(), "outside output dir") {
		t.Fatalf("SendMarkdownFile() error = %v", err)
	}
}

func TestSendMarkdownFileRejectsSymlinkEscapingOutputDir(t *testing.T) {
	dir := t.TempDir()
	outsidePath := filepath.Join(dir, "secret.md")
	if err := os.WriteFile(outsidePath, []byte("secret"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	outputDir := filepath.Join(dir, "output")
	if err := os.Mkdir(outputDir, 0o755); err != nil {
		t.Fatalf("Mkdir() error = %v", err)
	}
	linkPath := filepath.Join(outputDir, "26.04.13-晚间-1800.md")
	if err := os.Symlink(outsidePath, linkPath); err != nil {
		t.Fatalf("Symlink() error = %v", err)
	}

	cfg := &config.Config{Output: config.OutputCfg{Dir: outputDir}}
	err := SendMarkdownFile(linkPath, cfg)
	if err == nil || !strings.Contains(err.Error(), "outside output dir") {
		t.Fatalf("SendMarkdownFile() error = %v", err)
	}
}

func TestSendMarkdownFileRejectsSymlinkPathOutsideOutputDirEvenWhenTargetInside(t *testing.T) {
	dir := t.TempDir()
	outputDir := filepath.Join(dir, "output")
	if err := os.Mkdir(outputDir, 0o755); err != nil {
		t.Fatalf("Mkdir() error = %v", err)
	}
	realPath := filepath.Join(outputDir, "26.04.13-晚间-1800.md")
	if err := os.WriteFile(realPath, []byte("real body"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	linkDir := filepath.Join(dir, "links")
	if err := os.Mkdir(linkDir, 0o755); err != nil {
		t.Fatalf("Mkdir() error = %v", err)
	}
	linkPath := filepath.Join(linkDir, "26.04.13-晚间-1800.md")
	if err := os.Symlink(realPath, linkPath); err != nil {
		t.Fatalf("Symlink() error = %v", err)
	}

	cfg := &config.Config{Output: config.OutputCfg{Dir: outputDir}, Email: config.Email{RetryTimes: 1}}
	sender := NewEmailSender()
	sender.smtpSend = func(cfg *config.Config, subject, body, password string) error { return nil }
	if err := os.Setenv("EMAIL_SMTP_AUTH_CODE", "secret"); err != nil {
		t.Fatalf("Setenv() error = %v", err)
	}
	defer os.Unsetenv("EMAIL_SMTP_AUTH_CODE")

	err := sender.SendMarkdownFile(linkPath, cfg)
	if err == nil || !strings.Contains(err.Error(), "outside output dir") {
		t.Fatalf("SendMarkdownFile() error = %v", err)
	}
}

func TestValidateEmailReadyForSending(t *testing.T) {
	t.Setenv("EMAIL_SMTP_AUTH_CODE", "secret")
	cfg := &config.Config{Email: config.Email{SMTPHost: "smtp.example.com", SMTPPort: 465, From: "from@example.com", To: "to@example.com"}}

	if err := ValidateEmailReadyForSending(cfg); err != nil {
		t.Fatalf("ValidateEmailReadyForSending() error = %v", err)
	}
}

func TestValidateEmailReadyForSendingRejectsMissingAuthCode(t *testing.T) {
	t.Setenv("EMAIL_SMTP_AUTH_CODE", "")
	cfg := &config.Config{Email: config.Email{SMTPHost: "smtp.example.com", SMTPPort: 465, From: "from@example.com", To: "to@example.com"}}

	err := ValidateEmailReadyForSending(cfg)
	if err == nil || !strings.Contains(err.Error(), "EMAIL_SMTP_AUTH_CODE") {
		t.Fatalf("ValidateEmailReadyForSending() error = %v, want SMTP auth code error", err)
	}
}

func TestValidateEmailReadyForSendingRejectsMissingSocks5ProxyWhenEnabled(t *testing.T) {
	t.Setenv("EMAIL_SMTP_AUTH_CODE", "secret")
	cfg := &config.Config{Email: config.Email{SMTPHost: "smtp.example.com", SMTPPort: 465, From: "from@example.com", To: "to@example.com", UseProxy: true}}

	err := ValidateEmailReadyForSending(cfg)
	if err == nil || !strings.Contains(err.Error(), "proxy.socks5") {
		t.Fatalf("ValidateEmailReadyForSending() error = %v, want proxy.socks5 error", err)
	}
}

func TestEmailDialContextUsesConfiguredSocks5Proxy(t *testing.T) {
	capturedAddr := ""
	capturedTimeout := time.Duration(0)
	sender := NewEmailSender()
	sender.newSocks5EmailDialContext = func(proxyAddr string, timeout time.Duration) (func(context.Context, string, string) (net.Conn, error), error) {
		capturedAddr = proxyAddr
		capturedTimeout = timeout
		return func(ctx context.Context, network, address string) (net.Conn, error) {
			return nil, errors.New("stop")
		}, nil
	}

	cfg := &config.Config{
		Email: config.Email{Timeout: 2 * time.Second, UseProxy: true},
		Proxy: config.Proxy{Socks5: "socks5://127.0.0.1:1080"},
	}
	_, err := sender.newEmailDialContext(cfg)
	if err != nil {
		t.Fatalf("newEmailDialContext() error = %v", err)
	}
	if capturedAddr != "socks5://127.0.0.1:1080" {
		t.Fatalf("proxy addr = %q, want socks5://127.0.0.1:1080", capturedAddr)
	}
	if capturedTimeout != 2*time.Second {
		t.Fatalf("timeout = %v, want %v", capturedTimeout, 2*time.Second)
	}
}

func TestEmailDialContextRejectsMissingSocks5ProxyWhenEnabled(t *testing.T) {
	cfg := &config.Config{Email: config.Email{Timeout: time.Second, UseProxy: true}}
	_, err := newEmailDialContext(cfg)
	if err == nil || !strings.Contains(err.Error(), "proxy.socks5") {
		t.Fatalf("newEmailDialContext() error = %v", err)
	}
}

func TestEmailDialerDirectIgnoresProxyEnvWhenDisabled(t *testing.T) {
	capturedTimeout := time.Duration(0)
	sender := NewEmailSender()
	sender.newDirectEmailDialContext = func(timeout time.Duration) func(ctx context.Context, network, address string) (net.Conn, error) {
		capturedTimeout = timeout
		return func(ctx context.Context, network, address string) (net.Conn, error) {
			return nil, errors.New("stop")
		}
	}

	cfg := &config.Config{Email: config.Email{SMTPHost: "smtp.example.com", SMTPPort: 465, Timeout: time.Second, UseProxy: false}}
	err := sender.deliverSMTPMessage(cfg, "subject", "body", "secret")
	if err == nil || !strings.Contains(err.Error(), "stop") {
		t.Fatalf("deliverSMTPMessage() error = %v", err)
	}
	if capturedTimeout != time.Second {
		t.Fatalf("capturedTimeout = %v, want %v", capturedTimeout, time.Second)
	}
}

func TestSendEmailWithRetryStopsAfterSuccess(t *testing.T) {
	cfg := &config.Config{Email: config.Email{RetryTimes: 3, RetryWaitTime: 0, UseProxy: false}}
	attempts := 0
	sender := NewEmailSender()
	sender.smtpSend = func(cfg *config.Config, subject, body, password string) error {
		attempts++
		if attempts < 3 {
			return errors.New("temporary timeout")
		}
		return nil
	}
	sender.sleep = func(time.Duration) {}
	if err := os.Setenv("EMAIL_SMTP_AUTH_CODE", "secret"); err != nil {
		t.Fatalf("Setenv() error = %v", err)
	}
	defer os.Unsetenv("EMAIL_SMTP_AUTH_CODE")

	if err := sender.sendEmailWithContent(cfg, "subject", "body"); err != nil {
		t.Fatalf("sendEmailWithContent() error = %v", err)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
}

func TestSendEmailWithRetryReturnsLastError(t *testing.T) {
	cfg := &config.Config{Email: config.Email{RetryTimes: 3, RetryWaitTime: 0, UseProxy: false}}
	sender := NewEmailSender()
	sender.smtpSend = func(cfg *config.Config, subject, body, password string) error {
		return errors.New("temporary timeout")
	}
	sender.sleep = func(time.Duration) {}
	if err := os.Setenv("EMAIL_SMTP_AUTH_CODE", "secret"); err != nil {
		t.Fatalf("Setenv() error = %v", err)
	}
	defer os.Unsetenv("EMAIL_SMTP_AUTH_CODE")

	err := sender.sendEmailWithContent(cfg, "subject", "body")
	if err == nil || !strings.Contains(err.Error(), "after 3 attempts") {
		t.Fatalf("sendEmailWithContent() error = %v", err)
	}
}

func TestRecoverySingleSMTPAttemptOnLostResponse(t *testing.T) {
	t.Setenv("EMAIL_SMTP_AUTH_CODE", "placeholder")
	cfg := &config.Config{Output: config.OutputCfg{Dir: t.TempDir()}, Email: config.Email{RetryTimes: 1}}
	path := filepath.Join(cfg.Output.Dir, briefingFileName("27.01.01", "0800"))
	if err := os.WriteFile(path, []byte("Test"), 0600); err != nil {
		t.Fatal(err)
	}
	sent := 0
	sender := NewEmailSender()
	sender.smtpHTMLSend = func(*config.Config, string, string, string, []emailInlineImage, string) error {
		sent++
		return io.ErrUnexpectedEOF
	}
	if err := sender.SendMarkdownFile(path, cfg); err == nil || sent != 1 {
		t.Fatalf("ambiguous response, deliveries=%d err=%v", sent, err)
	}
}
