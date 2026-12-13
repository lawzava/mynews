# Offline headline experiment

From the repository root, run the metric checks, corpus checks and both
keyword baselines without a model:

```sh
GOTOOLCHAIN=go1.26.12 go test -count=1 -v -run Eval ./internal/pkg/scorer
```

To prepare a separate evaluation cache on a connected machine, download
the three files from the pinned Hugging Face revision once:

```sh
dir="$HOME/.cache/mynews-eval/minishlab_potion-retrieval-32M-f52048887cd6"
revision=6fc8051fab2a1e0ee76689cf08c853792ac285e7
mkdir -p "$dir"
for file in config.json tokenizer.json model.safetensors; do
  curl -fL "https://huggingface.co/minishlab/potion-retrieval-32M/resolve/$revision/$file" -o "$dir/$file" || exit 1
done
```

Copy that cache to the offline machine if needed. Set the cache **parent**
for the six methods plus the original baseline:

```sh
GOTOOLCHAIN=go1.26.12 MYNEWS_EVAL_MODEL_DIR="$HOME/.cache/mynews-eval" go test -count=1 -v -run Eval ./internal/pkg/scorer
```

The test checks SHA-256 digests before calling the local production loader.
Missing or changed files fail the model run. Neither test downloads files.
Only evaluation pins this revision. Production fetches missing files from
`main` and can therefore use different weights. No weights are committed.

## What the sample represents

`headlines.csv` freezes 350 HN stories from December 22–31, 2025 UTC,
observed on December 12, 2026 via
[HN Algolia search by date](https://hn.algolia.com/api/v1/search_by_date?tags=story&numericFilters=points%3E100,created_at_i%3C1767225600&hitsPerPage=350).
Rows include story ID, publication time, domain, points and title. Only 40
have submitter text, truncated/redacted or paraphrased. These are not article
bodies. `summary_quality` rates the snippet subjectively: 18 useful, 19 noise,
3 uncertain, 310 missing. This does not evaluate generated summaries.

Model-assisted headline judgments assign zero or more topics: A (AI/machine
learning), D (developer tools/programming languages), P (digital privacy/personal
data). Repeated nonempty `event` IDs mark suspected coverage of the same event.
These labels are neither personal feedback nor independent ground truth.
HN, the holiday window and the >100-point filter bias the sample. Points are
snapshot popularity, **not** known as of publication. Even sample inclusion
depends on later votes. This is a retrospective comparison, not a live replay.

## Protocol

December 22 supplies simulated likes (25 rows; A/D/P positives 5/9/5).
December 23–25 calibrates thresholds (90; 10/26/5). December 26–31 is the
common evaluation set (235; 40/66/4). Dates are UTC. This is exploratory:
after observing zero dedup suppressions with a December 27 start, we added
December 26 to the test window for all methods. Suppression counts are
therefore not an independent validation of dedup. No test labels enter scoring, feedback or threshold
selection. Stories, not events, are partitioned; related stories can recur.
Only one feed is represented. Linked domains measure diversity, not separate
feeds. There is insufficient evidence for source-specific calibration.

`TestEvalHeadlines` fixes four interest strings per topic. Original reproduces
`8a8db21` for these profiles: drop `AI` (under three characters), then take
the largest per-interest fraction of terms found as substrings in the lowercased title.
No other terms are filtered in these profiles. Keyword and title
use the production keyword and embedding `Score` methods. Weighted uses 75%
title and 25% snippet embedding score, or title alone when missing. Hybrid is
60% weighted, 20% keyword, 10% `min(1, log10(points/100))` and 10%
`2^(-age_hours/48)`. Age runs to midnight after each partition. Dedup scans
hybrid in descending order and suppresses a title if cosine with any retained
title is at least 0.8. It never uses event IDs. Feedback separately mixes 75%
hybrid with 25% title embedding score against the liked history titles as
interests. Equal scores retain CSV order (newest first).

For each topic and variant, maximize calibration F1 over observed scores,
including ties together and preferring the higher threshold on equal F1.
Recall and false-positive rate (FPR) use score ≥ cut over all held-out
positives and negatives respectively. Suppressed rows stay in denominators
but are not selected. A zero keyword cut selects **everything**.

Independently of cut, the first ten ranked items give precision (P@10),
duplicate fraction (extra occurrences of labeled events / 10), mean age
in hours, distinct domains and counts of useful and missing snippets.
Remaining snippets are noise or uncertain. Removed counts cover the full
test partition.

## Observed results

The reference run used Go 1.26.12 on Linux/amd64. Other architectures can
round floating-point scores differently. The tests compare each computed row below at the precision shown, including
removed counts. The model-free run checks the original and keyword rows only.

```text
  method       cut P@10 recall   FPR  dup hours domains useful missing removed
A original 0.00000 0.30  1.000 1.000 0.00  28.6      10      0      10       0
A keyword  1.00000 0.90  0.425 0.005 0.00  43.0      10      2       8       0
A title    0.22143 1.00  0.475 0.015 0.00  61.8      10      0      10       0
A weighted 0.22143 1.00  0.475 0.015 0.00  61.8      10      0      10       0
A hybrid   0.44061 1.00  0.375 0.005 0.00  54.0      10      0      10       0
A dedup    0.44061 1.00  0.375 0.005 0.00  54.0      10      0      10       2
A feedback 0.36469 1.00  0.375 0.005 0.00  54.0      10      0      10       0
D original 0.00000 0.80  1.000 1.000 0.00  57.8      10      1       9       0
D keyword  0.00000 0.80  1.000 1.000 0.00  52.7      10      1       9       0
D title    0.14974 0.90  0.742 0.148 0.00  66.1      10      1       9       0
D weighted 0.14974 0.90  0.742 0.154 0.00  66.1      10      1       9       0
D hybrid   0.12961 0.90  0.909 0.521 0.00  59.3      10      1       9       0
D dedup    0.12961 0.90  0.909 0.521 0.00  59.3      10      1       9       2
D feedback 0.18246 0.90  0.561 0.124 0.00  49.1      10      2       8       0
P original 0.00000 0.10  1.000 1.000 0.00  27.7      10      0      10       0
P keyword  0.00000 0.10  1.000 1.000 0.00   3.3      10      0       9       0
P title    0.23888 0.20  0.250 0.009 0.00  68.1      10      1       9       0
P weighted 0.23888 0.20  0.250 0.009 0.00  68.1      10      1       9       0
P hybrid   0.23359 0.10  0.250 0.017 0.00  30.1      10      2       8       0
P dedup    0.23359 0.10  0.250 0.017 0.00  30.1      10      2       8       2
P feedback 0.22388 0.10  0.250 0.017 0.00  38.8      10      2       8       0
```

Keeping `AI` as a whole token raised A keyword P@10 from 0.30 in the
original baseline to 0.90. D and P stayed at 0.80 and 0.10. Compared with
exact tokens, matching simple plurals like `LLMs` recovered two additional
A positives (15/40 to 17/40) at unchanged FPR and P@10. Plural matches
also changed ordering and mean age for keyword-dependent methods.

Title embeddings found one more relevant item per top ten than current keywords.
Snippet weighting did not improve P@10. On D, hybrid raised recall but also
raised FPR from 14.8% to 52.1%; feedback reduced both. Dedup removed two
items per profile but no top ten had labeled repeats to begin with. Four
privacy positives and at most two available snippets per top ten give little
evidence about privacy ranking or summary usefulness.
