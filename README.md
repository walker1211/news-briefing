[中文](./README.zh-CN.md)

# International News Briefing Aggregator

## Installation

#### Option 1: Download from GitHub Releases

GitHub Releases currently provide macOS and Linux archives only.

1. Download the archive for your platform from GitHub Releases, for example `news-briefing_<tag>_<os>_<arch>.tar.gz`.
2. Extract it into a working directory.
3. Copy `configs/config.example.yaml` to `configs/config.yaml`.
4. Fill in `configs/config.yaml` for your sources and AI CLI.
5. Run `./news-briefing --help` from that working directory.
6. Add `.env` only if you plan to use email sending.

Note: the binary currently reads `configs/config.yaml` and `.env` from the current working directory. Adding the binary to `PATH` does not remove that requirement.

#### Option 2: Build from source

Requires Go 1.25 or newer.

```bash
cp configs/config.example.yaml configs/config.yaml
./build.sh
./news-briefing --help
```

Before running non-help commands such as `run`, fill in `configs/config.yaml` for your sources and AI CLI. Add `.env` when email sending is enabled.

## Configuration

### 1. Put secrets in `.env`

At the moment, you only need to put the email auth code there:

```dotenv
EMAIL_SMTP_AUTH_CODE=your-email-auth-code
```

Rules:

- keep only sensitive values in `.env`
- keep structured configuration in YAML

### 2. Template config and local config

Example fetch config:

```yaml
fetch:
  timeout: 30s
  retry_times: 3
  retry_wait_time: 200ms
  retry_backoff_factor: 3
  retry_max_wait_time: 2s
  retry_jitter: 200ms
```

Notes:

- `timeout`: HTTP fetch timeout
- `retry_times`: total fetch attempts for news sources and Watch pages
- `retry_wait_time`: base wait before the first retry
- `retry_backoff_factor`: multiplier applied to later retry waits
- `retry_max_wait_time`: upper bound for one retry wait
- `retry_jitter`: random delay added after the first retry to spread bursts

Optional scheduled-run source health policy:

```yaml
source_health:
  alert_after_consecutive_failures: 2
```

With a threshold of `2`, the first failed formal window is recorded silently,
the second consecutive failure is included in the briefing, and the first later
success is included once as a recovery notice. Re-running the same window does
not increment the counter.

When Watch uses Browsebox, `watch.fallback_to_direct_on_last_retry: true` makes
the final transport attempt use the normal HTTP client. That client still obeys
`proxy.http` / `proxy.socks5` when configured.

Example email delivery config:

```yaml
email:
  smtp_host: smtp.example.com
  smtp_port: 465
  from: from@example.com
  to: to@example.com
  timeout: 3s
  retry_times: 3
  retry_wait_time: 500ms
  use_proxy: false
```

Notes:

- `timeout`: SMTP connect/send timeout
- `retry_times`: total email send attempts
- `retry_wait_time`: wait duration between email send retries
- `use_proxy`: whether email sending should use the configured SOCKS5 proxy

`email.*` only affects email delivery; source fetching and Watch pages use the `fetch.*` settings above.

Generic promotional or QR-code images can be rejected with exact hostname/path rules:

```yaml
image_filter:
  blocked_urls:
    - host: media.example.com
      path: /images/app-download.jpg
```

The match is exact, hostname matching is case-insensitive, and URL query parameters are ignored. Schemes, ports, wildcards, queries, and fragments are rejected in these rules so a broad pattern cannot accidentally hide normal article images. Built-in tracking-pixel and known generic-preview rules remain active as a safety baseline.

Repository config layout:

- `configs/config.example.yaml`: template config committed to git
- `configs/config.yaml`: real local config, not committed to git

Initialization:

```bash
cp configs/config.example.yaml configs/config.yaml
```

Then edit `configs/config.yaml` and fill in:

- email addresses
- sources and keywords
- scheduled trigger times in `schedule`
- output directory in `output.dir`
- proxy settings
- AI CLI command and batch flags (default direct `codex exec` with isolated non-interactive flags)

Example source categories:

```yaml
sources:
  - name: Example AI Feed
    url: https://example.com/ai.rss
    type: rss
    category: AI/科技
    source_role: original
  - name: Example Open Source Feed
    url: https://example.com/open-source.rss
    type: rss
    category: 开源工具
  - name: Example Startup Feed
    url: https://example.com/startups.rss
    type: rss
    category: 商业/公司
  - name: Example World Feed
    url: https://example.com/world.rss
    type: rss
    category: 国际政治
  - name: Protected RSSHub Feed
    url: https://rsshub.example.com/example/route
    type: rss
    category: 新闻财经
    rsshub_access_key_env: RSSHUB_ACCESS_KEY
```

Notes:

- `category` can be any string
- `source_role` accepts `primary`, `original`, `radar`, or `repost`; omitted values are inferred compatibly from the source type
- grouped output follows the first-appearance order of `sources`
- if a runtime category is not present in config, it is appended after configured categories
- remote RSSHub sources must use HTTPS; with `rsshub_access_key_env`, the master key stays in `.env` and requests carry only a route-derived access code

Stories prefer first-party plus original-media corroboration. Email/Markdown citations are deterministic clickable links derived from the input articles, while XHS card manifests keep compact source names and omit long citation lists.

The example `新闻财经` category covers domestic finance, global equities, interest rates, currencies, Treasuries, and gold. Bloomberg Markets supplies market reporting, the Federal Reserve monetary-policy feed supplies primary announcements, and Investing Commodities adds commodity and gold leads (classified as reposts). Their per-run article limits are 6, 3, and 4 respectively, within the existing category budget. Candidates still undergo deduplication and editorial selection; coverage does not imply a fixed quota per topic.

Extend category `include_keywords` / `weak_keywords` rather than only the global keyword list. Include rules use the first available configuration in this order: `filters.sources.<name>.include_keywords`, `sources[].keywords`, category rules, then global `keywords`. They are not merged. One strong keyword or at least two weak keywords qualifies; finance exclusions target stock-picking promotions instead of broadly rejecting intraday or limit-up/down reports. Validate feed parsing, publication dates, and filtering before enabling a new source. Existing time windows and deduplication still apply.

Per-source `max_articles` now ranks eligible articles after time/keyword filtering rather than taking only the newest entries. Category limits reuse the same deterministic score:

- Relevance: each strong keyword adds 120 in the title or 50 in the summary; weak keywords add 35 or 15 respectively, capped at 400 total. Each keyword counts once per field; HTML markup and attributes do not count.
- Security/privacy events: fixed title signals such as data/code leaks, unauthorized uploads, or vulnerabilities add 600; jailbreaks and intrusions also require a digital-technology context. An accompanying response, apology, or fix signal adds another 100. Repeated matches do not stack; a response alone earns no event bonus.
- Freshness: 100 for the newest eligible article in the source (or category at the category cap), minus 5 per complete hour of age, with a floor of zero.
- Roundups: fixed daily/weekly roundup title prefixes subtract 450 and receive no incident bonus, so digests do not crowd out standalone reporting.

Source selection uses score, then publication time, with stable ties, while output retains chronological order. Category ranking also preserves source `priority × 5`, near-duplicate penalties, and carryover precedence. These fixed code weights rank candidates; they do not establish truth, severity, or guaranteed publication. Time windows, exclusions, deduplication, editorial review, and XHS rules still apply independently. Scoring makes no additional AI calls.

New feeds can be observed without entering summaries, email, XHS, seen state, or source-health alerts:

```yaml
source_shadow:
  enabled: true
  retention: 72h
  timeout: 2m
  sources:
    - name: Example Shadow Feed
      url: https://example.com/shadow.rss
      type: rss
      category: AI/科技
      source_role: original
      max_items: 30
```

Each scheduled window writes a report under `<output.dir>/state/source-shadow`; reports older than `retention` are pruned. Review three days of reports before promoting a feed into `sources`.

The program reads only `configs/config.yaml` by default.

### 3. AI CLI

Make sure the AI CLI configured in `configs/config.yaml` is available and already logged in. This project runs large models through a locally logged-in AI CLI and does not require storing API keys inside this repository. Default template example:

```yaml
ai:
  command: codex
  args:
    - exec
    - --ignore-user-config
    - --ephemeral
    - --skip-git-repo-check
    - --sandbox
    - read-only
    - --color
    - never
    - --disable
    - apps
    - --disable
    - plugins
    - --disable
    - remote_plugin
  models:
    default: gpt-6.1-sol
    default_effort: medium
    summary_editor: gpt-6.1-sol
    summary_editor_effort: high
    translation: gpt-6-luna
    translation_effort: medium
  summary:
    parallel_by_category: true
    max_concurrency: 3
    editor:
      enabled: true
      min_stories: 12
      target_stories: 17
      max_stories: 20
  append_system_prompt: true
```

The runner sends each prompt to `codex exec` over stdin and appends the `-` input marker automatically. Do not put `-p`, `--model`, or the trailing `-` into `args`: Codex uses `-p` for config profiles. Category summaries use `models.default`, deep dives and cross-category final editing use `models.summary_editor`, and translation uses `models.translation`, each with its configured effort. With `summary.parallel_by_category` enabled, category workers generate candidates concurrently up to `max_concurrency`. When `summary.editor` is enabled, the final editor selects, deduplicates, and ranks candidates by stable ID without rewriting their factual text. `min_stories`, `target_stories`, and `max_stories` define a global dynamic range rather than fixed category quotas. Each overview category contains a dynamic 1-6 items; missing or empty groups are rebuilt from selected story titles, while longer groups keep their first six items instead of triggering a full fallback for a recoverable cardinality mismatch. When `append_system_prompt` is enabled, the runner maps the batch-only instructions to a per-run `developer_instructions` override.

This GPT-6.1 Sol and Luna configuration is validated with Codex CLI 0.160.1. Codex CLI 0.156.1 rejects the `gpt-6.1-sol` model ID. See the [Codex CLI release notes](https://learn.chatgpt.com/docs/changelog).

`--ignore-user-config` and the three feature disables keep this unattended batch job isolated from personal MCP servers, apps, and plugins. They do not modify the user's `~/.codex/config.toml` or affect Codex App features such as Computer Use.

### 4. output configuration

```yaml
output:
  dir: output
  mode: translated_only
  include_filtered_articles: false
```

Allowed `mode` values:

- `original_only` — show only the original/raw article block
- `translated_only` — show only the Chinese AI-generated block
- `bilingual_translated_first` — show Chinese first, then the original block
- `bilingual_original_first` — show the original block first, then the Chinese block

`include_filtered_articles` defaults to `false`. When set to `true`, `run`, `regen`, and `serve` append in-window candidates that did not match any keyword to the end of the briefing as a Chinese-translated appendix. These candidates are not included in the AI summary and are not written to the seen state.

This setting affects:

- `run`
- `regen`
- `serve` (it only reuses the briefing output pipeline; it does not add a server endpoint)
- `fetch --zh`
- `deep`

Exception:

- plain `./news-briefing fetch` still prints the raw article list directly and does not use `output.mode`

## Commands

Build first:

```bash
./build.sh
```

Common commands:

```bash
./news-briefing --help
./news-briefing run
./news-briefing run --raw
./news-briefing run --no-email
./news-briefing regen --from "2026-03-18 08:00" --to "2026-03-18 14:00"
./news-briefing regen --from "2026-03-18 08:00" --to "2026-03-18 14:00" --period 1400 --ignore-seen --send-email
./news-briefing fetch
./news-briefing fetch --zh
./news-briefing deep "OpenAI"
./news-briefing deep "Claude" --ignore-seen
./news-briefing resend-md --file output/26.04.13-晚间-1800.md
./news-briefing serve
```

## Command reference

### `run`

Generate a regular briefing:

- fetch news
- generate a Chinese summary and 3 follow-up directions worth tracking
- print to terminal
- write Markdown
- send email by default

Optional flags:

- `--raw`: also print the raw article list
- `--no-email`: skip email delivery

### Recover a scheduled quota failure

Scheduled summaries save the ranked input, eligible seen set and validated category results in a private, per-window cache. The normal prefetch cleanup expires the cache after 72 hours. When the AI quota is exhausted, the scheduler records a failed window with `fields.quota_recovery=waiting` before sending one alert. Ordinary scheduling leaves that window alone.

A supervisor that has confirmed available quota can run `news-briefing recover --window <UTC-window-key>`. Use the key from the scheduler state. The command can send email and publish through the original hook. It requires a matching configuration, a matching cache, a lease and an unused output path. It does not fetch feeds or X. Automatic attempts must start at least 15 minutes after failure and finish within four hours of the window end. The hook must accept the original deduplication key.

After checking delivery receipts, an operator can explicitly use `--manual` within the cache lifetime. Manual recovery can resume incomplete publishing from verified output, skips acknowledged mail and blocks uncertain SMTP attempts. Independently sent mail or edited output requires manual reconciliation.

### `regen`

Regenerate a briefing for an explicit time window. Useful for backfilling, reruns, and resending:

```bash
./news-briefing regen --from "2026-03-18 08:00" --to "2026-03-18 14:00"
./news-briefing regen --from "2026-03-18 08:00" --to "2026-03-18 14:00" --ignore-seen
./news-briefing regen --from "2026-03-18 08:00" --to "2026-03-18 14:00" --period 1400 --ignore-seen --send-email
./news-briefing regen --from "2026-03-18 08:00" --to "2026-03-18 14:00" --publish --replace-output
```

Rules:

- `--from` / `--to` are required and parsed in `schedule_timezone`; if `schedule_timezone` is not configured, the system local timezone is used. Format: `YYYY-MM-DD HH:MM`
- `--to` must be later than or equal to `--from`
- `--period` is optional; when omitted, it defaults to the `HHMM` of `--to`
- `--ignore-seen` skips the persisted seen-state filter and only keeps in-batch deduplication
- `--send-email` is off by default and only sends mail when explicitly passed
- `regen` skips `publish_hook` by default; pass `--publish` explicitly to publish
- `regen` writes Markdown and cards under `output.dir/manual/<run-time>-<period>` by default so a manual rerun cannot replace scheduled output; pass `--replace-output` explicitly to write to the regular output directory

### `fetch`

Fetch news without generating a summary:

- `./news-briefing fetch`: print the raw article list
- `./news-briefing fetch --zh`: additionally call the configured AI CLI to output Chinese translation

### `deep`

Generate a topic deep-dive pack around a keyword or company. The `deep` commands emitted by the daily briefing also include `--ignore-seen` by default so historical seen-state does not hide useful follow-up items too early:

```bash
./news-briefing deep "OpenAI"
./news-briefing deep "Claude" --ignore-seen
./news-briefing deep "Claude" --from "2026-03-28 00:00" --to "2026-03-29 23:59"
./news-briefing deep "Claude" --from "2026-03-28 00:00" --to "2026-03-29 23:59" --ignore-seen
```

Rules:

- `--from` / `--to` are optional and parsed in `schedule_timezone`; when omitted, the system local timezone is used. Format: `YYYY-MM-DD HH:MM`
- `--from` / `--to` must be omitted together or provided together
- `--to` must be later than or equal to `--from`
- when `--from` / `--to` are omitted, `deep` reads from the unread pool; if only `--ignore-seen` is passed, it uses the most recent 12-hour window
- `--ignore-seen` skips the persisted seen-state filter and only keeps in-batch deduplication

### `resend-md`

Resend email from an existing Markdown file without fetching news again and without regenerating AI output:

```bash
./news-briefing resend-md --file output/26.04.13-晚间-1800.md
./news-briefing resend-md --file output/26.04.13-晚间-1800.md --email-recipient-match personal
```

Rules:

- `--file` is required
- the file must be a `.md` file
- the file path must stay under `output.dir`
- recipients use the current email configuration by default; `--email-recipient-match` can select exactly one configured address
- the email subject is derived from the Markdown filename; for example, `26.04.13-晚间-1800.md` becomes `国际资讯简报 26.04.13 晚间 18:00`

### `carryover`

Queue an important post already present in the current X-visible snapshot or its history for exactly one future scheduled window:

```bash
./news-briefing carryover add \
  --url "https://x.com/example/status/123" \
  --target "2026-08-18 08:00"
./news-briefing carryover list
./news-briefing carryover remove --id <id>
```

- `add` only writes state; it does not generate, email, or publish immediately, and `target` must be in the future.
- The URL must resolve from an allowed X account in current or archived X-visible data. The stored snapshot retains its real publication time.
- A URL/window pair is idempotent and each window accepts at most five entries.
- The scheduled run bypasses the original time window and historical seen state for the queued snapshot, while category and final editors must still reference it.
- The entry becomes `consumed` only after Markdown, email, enabled publish hooks, and seen-state updates succeed. Failures leave it `pending` for same-window recovery.
- Unconsumed entries show as `expired` 24 hours after the target; terminal records are retained for 14 days.
- State lives at `<output.dir>/state/carryover.json` and uses atomic writes plus a cross-process lock.

### `serve`

Daemon mode. Runs automatically based on `schedule` in `configs/config.yaml` and uses the same output pipeline as `run`.

Current example template:

```yaml
schedule:
  - "0 8 * * *"
  - "0 18 * * *"
schedule_delay: 10m
schedule_prefetch_wait_timeout: 2m
```

The scheduled fetch window is derived by taking the current trigger time and walking back to the previous planned time point in the current `schedule`. `schedule_delay: 10m` anchors the cron fallback at around 08:10 / 18:10; if cron fires late, the scheduler waits only for the remaining time and runs immediately once that target has passed. Window boundaries remain anchored at 08:00 / 18:00.

At the exact 08:00 / 18:00 trigger, `serve` starts ordinary RSS and Watch fetching immediately, in parallel with the external X refresh. The completed non-X result is written atomically under `output/state/briefing-prefetch/`. When X reports ready, the final run validates the snapshot schema, exact window, and configuration fingerprint, waits up to `schedule_prefetch_wait_timeout` (2 minutes by default) for an already-running prefetch, reads only the X output, and merges both result sets. A missing, stale, failed, mismatched, or still-incomplete snapshot falls back to the original complete fetch path. Prefetch never sends email or calls the publish hook by itself, and snapshots older than 72 hours are removed automatically.

Each `.source-stats.json` sidecar records per-source fetch duration, response bytes, cache status, AI input count, and final selection count. For structured briefings, only main-feed articles referenced by final stories through `source_article_ids` are written to `seen.json`. Keyword-matched candidates omitted by either the category editor or final editor remain eligible for a later window that still covers their publication time. Watch keeps its separate state store and is unaffected.

When the service actually observes an 08:00 / 18:00 trigger, it records that window in the single long-lived state file `output/state/briefing-scheduler.json`. A watcher exists only for a recorded `pending`, `waiting_x`, or `running` window; it checks once per minute by default and stops immediately at `done` / `failed`. If X is still `running` for the same window with a fresh heartbeat, the window moves to `waiting_x`. The watcher takes over when X reaches a terminal state or its heartbeat is more than three minutes stale. The briefing run also refreshes its heartbeat every minute and can be recovered after three stale minutes following a restart. Cron, the X callback, and the watcher atomically contend for the same per-window lease through a short-lived file lock, and an old lease cannot overwrite a takeover. The same record stores confirmed email delivery time so recovery does not resend an already confirmed message. The transient `.lock` and atomic-write temp file exist only while updating state; they are not persistent markers.

The scheduler records the stages of each AI attempt as a JSON array in a string field such as `ai_primary_stages` or `ai_reduced_stages`. Each entry includes `stage`, optional `category`, `status` and `elapsed_ms`. Category timings exclude queue time and include retries and validation. Cached results are marked `cached`. Categories run in parallel, so use the attempt elapsed time for wall time. The final editor runs after the category workers finish.

Reddit sources run serially. After a complete RedditAPI read, the next consecutive `reddit_api` source waits for `fetch.reddit_api_delay_min` to `fetch.reddit_api_delay_max` (defaults 2–5 seconds). Archive fallback, partial reads, failures and mixed source types keep the existing source delay. A longer HTTP 429 wait takes precedence, subject to `fetch.reddit_rate_limit_wait_max`.

Failed AI attempts persist only allowlisted diagnostics such as `ai_primary_error_stage=final_editor`, `ai_primary_error_code=overview_invalid`, affected categories, and elapsed time. A successful fallback also records `ai_recovered=true` and the recovery level. Neither state nor alerts store prompts, article bodies, complete stderr, stack traces, tokens, or connection metadata.

On HTTP 429, the AI runner retains successful category results and retries only failed calls within the existing `ai.retry.delays` retry budget. Rate-limit retries for one runner wait and execute serially, with minimum delays of 30, 60, then 120 seconds for subsequent retries. Longer configured delays and visible `Retry-After` hints take precedence; cancellation and timeout budgets still apply. Exhausted rate-limit retries report `rate_limited`; explicit quota exhaustion reports `quota_exhausted` without retrying. Neither condition starts an article-count fallback.

`output.xhs_preselection` optionally prepares an XHS-only card-manifest selection. Email and Markdown keep the final editor's original `stories`; the manifest first keeps eligible email-selected stories in their original order. With `email_only: true`, selection stops there and `target_items` is only a maximum, so the manifest may contain fewer stories rather than supplementing the email selection. Otherwise, the selector ranks only low-risk technology stories from the configured category-worker candidate pools to backfill up to `target_items`. A backfill must describe a technology product, model, developer tool, robot, chip, or compute topic, avoid public-safety and geopolitical terms, and have either a direct primary/official source or corroborated reporting. If too few candidates satisfy that gate, the manifest deliberately contains fewer than `target_items` stories. Eligible backfills are ranked as stories—not individual articles—using technology relevance, source evidence, direct-source provenance, and recency relative to the eligible backfill pool; equal scores preserve the candidate input order. Each manifest item records whether it came from the email selection or backfill; backfills also record their score components for downstream audit. `excluded_keywords` is an optional, case-insensitive hard exclusion against a story title, summary, and impact: it applies even when the source is official, and unsafe stories never backfill the target. `contextual_exclusions` adds rules with `anchor_keywords` and `context_keywords`; a rule excludes a story only when both groups match, so a broad anchor such as `China` does not exclude ordinary technology or industry coverage by itself. Material entity claims covering serious negative events, private financials, funding or valuation, M&A, IPO terms, and guarantees require an official source, while ordinary product and technical updates may keep one source. When enabled, manifest topics are deterministically rebuilt from the final XHS subset using a safe taxonomy; they do not inherit topics from omitted briefing categories. This adds no AI call, and `content-publisher` remains the final hard gate.

Note: `serve` restores only unfinished windows already present in that state file. It does not infer or backfill a trigger that the service missed entirely. For example, if it is stopped at 07:50 and starts at 08:01, it will not invent the 08:00 window; use `regen` manually when needed.

Recommendation: after changing cron / `schedule`, if you suspect a gap, use the built-in `regen --from --to` command to backfill that window manually, for example:

```bash
./news-briefing regen --from "2026-03-18 08:00" --to "2026-03-18 14:00"
```

If you only move a future time point later or otherwise adjust a not-yet-triggered slot, you usually will not create a gap, but it is still worth checking the generated output on the day of the change.

## Output and state files

With the default `output.dir=output`:

- briefing Markdown: `output/26.03.18-午间-1400.md`
- deep-dive material: `output/deep/26.03.18-topic.md`
- seen state: `output/state/seen.json`
- scheduled non-X prefetch handoff: `output/state/briefing-prefetch/*.json`

Example email subjects:

- regular briefing email: `[资讯简报] 26.03.18 午间 14:00`
- `resend-md` email: `国际资讯简报 26.03.18 午间 14:00`

## Scheduled running

### Option 1: helper scripts

```bash
./start.sh
./stop.sh
./restart.sh
```

When using macOS `launchd` to supervise the service, use these helpers instead. They assume `~/Library/LaunchAgents/com.news-briefing.briefing.plist` and the Label `com.news-briefing.briefing`:

```bash
./launch-start.sh
./launch-stop.sh
./launch-restart.sh
./launch-status.sh
```

### Option 2: macOS launchd

`launchd` can supervise a long-running `./news-briefing serve` process. The actual trigger times still come from `schedule` in `configs/config.yaml`.

Create `~/Library/LaunchAgents/com.news-briefing.briefing.plist` and have it execute `./news-briefing serve` from this repository. Because the program reads `configs/config.yaml` and `.env` from the current working directory, set `WorkingDirectory` explicitly in the plist.

Minimal example:

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>com.news-briefing.briefing</string>

  <key>WorkingDirectory</key>
  <string>/absolute/path/to/news-briefing</string>

  <key>ProgramArguments</key>
  <array>
    <string>/absolute/path/to/news-briefing/news-briefing</string>
    <string>serve</string>
  </array>

  <key>RunAtLoad</key>
  <true/>

  <key>KeepAlive</key>
  <true/>

  <key>StandardOutPath</key>
  <string>/absolute/path/to/news-briefing/logs/out.log</string>

  <key>StandardErrorPath</key>
  <string>/absolute/path/to/news-briefing/logs/err.log</string>
</dict>
</plist>
```

Common commands:

```bash
mkdir -p logs
launchctl bootout gui/$(id -u) ~/Library/LaunchAgents/com.news-briefing.briefing.plist 2>/dev/null || true
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.news-briefing.briefing.plist
launchctl kickstart -k gui/$(id -u)/com.news-briefing.briefing
launchctl print gui/$(id -u)/com.news-briefing.briefing
```

### Optional: local macOS signing for scheduled automation

If macOS repeatedly asks for Automation, Accessibility, or browser-control permissions after rebuilding `./news-briefing`, sign the local binary with a stable local Code Signing certificate.

This is optional and local-only. The repository does not include certificates, private keys, personal Keychain paths, or signing secrets, and public release artifacts are unchanged.

1. Open Keychain Access.
2. Choose Certificate Assistant > Create a Certificate.
3. Name it, for example, `News Briefing Local Code Signing`.
4. Set Certificate Type to `Code Signing` and store it in the login keychain.
5. Trust the certificate for code signing if macOS asks.
6. Build with the local identity:

```bash
NEWS_BRIEFING_CODESIGN_IDENTITY="News Briefing Local Code Signing" ./build.sh
```

To make local signing mandatory for your scheduled setup:

```bash
NEWS_BRIEFING_CODESIGN_IDENTITY="News Briefing Local Code Signing" \
NEWS_BRIEFING_CODESIGN_REQUIRED=1 \
./build.sh
```

After the first signed build, restart launchd and approve the macOS permission prompts once:

```bash
./launch-restart.sh
```

Stop and unload:

```bash
launchctl bootout gui/$(id -u) ~/Library/LaunchAgents/com.news-briefing.briefing.plist
```

## Development / testing

```bash
go test ./...
./build.sh
```

## License

Licensed under the MIT License. See [LICENSE](./LICENSE).
