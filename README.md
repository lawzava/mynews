[![MyNews](https://snapcraft.io/mynews/badge.svg)](https://snapcraft.io/mynews) ![CI](https://github.com/lawzava/mynews/workflows/CI/badge.svg)

# MyNews

Personalized news feed parser & broadcast.

Easily specify your RSS/Atom sources and broadcast preferences to get personalized news feed.

The binary is a single self-contained, pure-Go executable (no CGO). The optional embedding
scorer downloads a small static-embedding model from HuggingFace on first use; the keyword
scorer and local inference do not need an external AI service. Fetching feeds, HN points,
article text and sending notifications still require network access.

## Features

- **Sources**: RSS and Atom feeds, with per-source keyword include/exclude filters,
  optional whole-word and keyword-or-score matching, score thresholds, and a date cutoff.
  Up to eight feeds are fetched concurrently. Apps share one fetch per URL per poll.
  A slow feed does not hold up results already available. Delivery remains serial.
- **Broadcast targets**: `stdout`, `telegram`, `discord`, `slack`, and a generic `webhook`
  (which receives the raw story JSON). Configure one or more independent "apps".
- **Relevance scoring** (optional): score story titles against your interests with local
  static embeddings (`embedding`, via [model2vec](https://github.com/MinishLab/model2vec))
  or simple `keyword` matching. Set `minScore` to drop low-relevance stories, and override
  interests per source. With embedding scoring, stories whose feed entry has no description
  get a best-effort extractive summary by default (disable with `disableArticleSummaries`).
  Set `matchKeywordsOrScore` on a source to accept either an include-keyword match or its
  score threshold; date cutoffs and exclude keywords remain mandatory.
  For official HN RSS, `minHackerNewsScore` adds native story points as another acceptance
  signal. Rejected stories remain retryable because their HN points can increase.
- **Digest mode**: batch the top-N highest-scoring stories per interval instead of sending
  each one as it arrives.
- **Cross-source dedup**: the same article shared under different URLs (tracking params,
  fragments) collapses to a single story.
- **OPML import**: `mynews -import-opml feeds.opml` generates a config from a feed-reader export.
- **Health & metrics**: set `metricsAddr` (e.g. `"127.0.0.1:8080"`) to expose `/healthz`,
  `/readyz` and `/metrics`.
- **Graceful shutdown** with atomic snapshots of seen stories and pending deliveries.

## Installation

For `snap` users a snap package is available through `snap install mynews`.

Otherwise, pre-built binaries that are available in `releases` are recommended.

From the repository root with Go 1.26.12 or a newer patched Go release:

```sh
go install ./cmd/mynews
```

## Usage

MyNews needs a config file. To create a starter config, check it and start polling:

```sh
mynews -create
mynews -validate
mynews
```

By default the config and persistent state live in `$HOME/.config/mynews/`.
`-config` takes precedence over `MYNEWS_CONFIG_FILE`. For storage, the first nonempty
setting wins: `storageFilePath`, `-storage`, `MYNEWS_STORAGE_FILE`, then the default
`data.json` in that directory. Use one process per state path.

For full list of available options, see: `mynews -help`

Configuration is minimal — most fields are optional with sensible defaults (feeds parsed
every 5m, a 24h story window, stdout output). A complete config can be as small as:

```json
{ "apps": [ { "sources": [ { "url": "https://hnrss.org/newest.atom" } ] } ] }
```

Instead of `-create`, import an OPML export with `mynews -import-opml feeds.opml`.
Both commands create missing directories and refuse to overwrite an existing file.
See [`config.sample.json`](config.sample.json) for a worked example. Replace the Telegram
placeholders or remove the Telegram app before running it.

### Upgrading and Docker Compose

**Validate before upgrading.** Unknown fields, invalid destinations, nonpositive
intervals, malformed dates and incomplete digests can now stop startup instead of
silently using defaults. Omit settings to use defaults. Check the actual configuration
with the new binary before replacing a running service:

```sh
mynews -config ./config.json -validate
```

This checks configuration only. It does not open the store, download a model,
contact feeds or verify remote credentials. Startup separately checks that the
store can be read and replaced before broadcasting.

For Compose, put `config.json` beside `docker-compose.yml`, leave `storageFilePath`
empty and use a writable `./data/` directory. The container uses
`/var/lib/mynews/data.json`. Mount the directory, not the file: saving a snapshot
requires renaming a temporary file in the same directory.

Before switching an existing installation, stop the old process and back up the
**actual** state path. The earlier `./data.json` bind was not necessarily in use.
Copy the existing store into `./data/data.json` and any matching `.delivery.json`
sidecar alongside it. Keep the pair together when restoring. An old binary does
not process the delivery queue; rolling back can replay items with changed identities.

### Matching and ranking

- `ignoreStoriesBefore` accepts a rolling duration such as `"24h"` or a fixed
  RFC3339 timestamp. Invalid or missing entry dates skip the entry, not its siblings.
  Atom prefers `published`, then `updated`, and selects an alternate article link.
- Includes and exclusions ignore case and blank terms. `matchKeywordsAsWords` changes
  the source filters, not the separate keyword scorer. The scorer matches distinct
  terms, short technical names and simple plurals. Scores are not probabilities.
- `matchKeywordsOrScore` makes a passing include or score sufficient after mandatory
  filters. A threshold of zero accepts even a zero score. Use a positive threshold
  if you want to filter. `minHackerNewsScore` is an alternative signal for official
  HN RSS, not an additional minimum on every story.
- Top-level `scoringErrorPolicy` and `hackerNewsErrorPolicy` apply to lookup errors:
  `accept` (default), `retry` (leave eligible for a later poll), or `reject` (mark
  seen if no alternative passes). Scores below threshold alone remain retryable.
- URL matching removes fragments and common tracking parameters, but retains `ref`
  and `source`. Set `extraTrackingParams` per feed only if those keys do not
  distinguish articles. The first matching variant inherits a legacy seen key.
  Linkless stories use a source-specific ID or a title and date fallback.
- A digest chooses higher scores first, then newer publication times, then stable IDs.
  Only selected stories need article fetching. Successful HN scores are cached for
  one minute and article summaries for six hours. Both caches are process-local.

See the [offline headline benchmark](internal/pkg/scorer/testdata/README.md)
for the measured results. Hybrid ranking, semantic deduplication and simulated
feedback are experiments, not production settings.

### Delivery and monitoring

Configure final webhook URLs. Redirects are rejected. A permanent payload failure
does not stop later stories. A transient failure pauses that destination. Retries
start after one minute and double up to one hour, checked on polls. Each target has
256 retry slots and processes up to eight queued attempts per recovery poll.
Retry work expires after 24 hours; a still-eligible feed item may be collected again.
New items that do not fit wait for a later feed poll and can disappear from the feed.

`<storage>.delivery.json` stores pending digests, deadlines and retries separately
from the seen keys. Removed destinations stay dormant. Turning off a digest releases
its pending winners. A crash between remote acceptance and recording success can
cause duplicate delivery. Protect both files as private data.

`/healthz` checks for stalled polling, including the first cycle, after three
poll intervals. `/readyz` requires a recent successful feed and checkpoint.
It is not proof of delivery. Use `/metrics` for delivery failures, retries,
terminal drops, queue depth, skipped items, scoring and storage failures, cycle
duration and last success per source. Source IDs use the first 16 hexadecimal
characters of the SHA-256 hash of the configured URL.

Working examples: 

- Tech News [https://t.me/lawzava_news_tech](https://t.me/lawzava_news_tech)
- Design News [https://t.me/lawzava_news_design](https://t.me/lawzava_news_design)

## Contributions and issues

I will be actively maintaining and improving this repository until it is stated otherwise in this section. 

Feel free to create issues (questions) / PRs as you see fit for now. There are no hard rules.
