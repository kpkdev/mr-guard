# mr-guard

A merge-request gate for Android codebases that is cheap by default and opinionated when it fires.

mr-guard runs a tree-sitter rule set over the lines a merge request **actually adds**. Rules are deterministic, so a clean MR costs zero model calls. Only when the AST finds a candidate does it ask an OpenAI-compatible endpoint to adjudicate that one case: real violation, or false positive — and, if real, what the fix looks like.

```
git diff (added lines only)
        │
        ▼
tree-sitter rules ──► 0 candidates ──► exit 0, no model calls
        │
        ▼
batch candidates per file ──► model adjudication ──► confirmed / dismissed / unverified
```

## Why it is shaped like this

The expensive part of "AI code review" is sending every diff to a model. mr-guard inverts that: a deterministic filter decides *whether* to spend compute, and the model only answers a narrow question about a specific line with a specific rule.

That only works if the filter is precise. So:

- **Diff-line gating.** Only violations on added lines are reported. Pre-existing problems in untouched code are dropped, not blamed on the author.
- **Attribute-scoped XML rules.** `(element) @el` plus an unanchored regex matches every ancestor of the offending node; the layout rules now capture the attribute or tag itself, so one hardcoded string is one finding.
- **Rules are validated on load.** An invalid regex or unknown capture is a hard error. A silently skipped predicate used to turn a precise rule into a match-everything rule.
- **Cost is bounded.** Candidates are batched per file, capped per rule per file and in total, run with limited concurrency, and cached by verdict.

## Build

```sh
go build -o mr-guard .
go test ./...
```

Requires Go 1.24+. The only dependency is `github.com/smacker/go-tree-sitter`.

## Usage

```sh
./mr-guard -base origin/main -head HEAD
```

Against a local model (Ollama, llama.cpp, vLLM — anything OpenAI-compatible):

```sh
./mr-guard -base origin/main -head HEAD \
  -llm-url http://127.0.0.1:11434/v1 \
  -model qwen2.5-coder
```

Exit codes:

| code | meaning |
|------|---------|
| `0` | no confirmed finding at or above `-fail-on` |
| `1` | a confirmed finding reached the `-fail-on` threshold |
| `2` | the gate could not reach a verdict (bad config, model unreachable, GitLab post failed) |

Exit code `2` matters: a model outage must never look like a clean MR, and never looks like a violation either.

### Flags

| flag | default | purpose |
|------|---------|---------|
| `-base`, `-head` | `origin/main`, `HEAD` | diff endpoints |
| `-rules` | `./rules` | directory of rule JSON files |
| `-llm-url` | `$MR_GUARD_LLM_URL` or `http://127.0.0.1:11434/v1` | OpenAI-compatible base URL |
| `-model` | `$MR_GUARD_MODEL` or `qwen2.5-coder` | model ID |
| `-llm-token` | `$MR_GUARD_LLM_TOKEN`, `$OPENAI_API_KEY` | bearer token |
| `-fail-on` | `blocker` | `blocker`, `warn`, `nit`, or `none` |
| `-diff-only` | `true` | report only added lines |
| `-max-candidates` | `25` | total candidates sent to the model (0 = no cap) |
| `-max-per-rule-file` | `3` | candidates per rule per file (0 = no cap) |
| `-jobs` | `4` | concurrent model requests |
| `-request-timeout` | `90s` | per-request timeout |
| `-context-radius` | `20` | context lines around each candidate |
| `-no-cache`, `-cache-dir` | off, `$MR_GUARD_CACHE_DIR` or OS cache dir | verdict cache |
| `-allow-dismiss` | `true` | let the model dismiss false positives; `false` annotates instead |
| `-dry-run` | `false` | list the candidates the model would receive, without calling it |
| `-suggest-review` | `true` | hint when the diff touches a security-sensitive surface |
| `-repost` | `false` | re-post inline discussions that already exist on the MR |
| `-resolve-stale` | `true` | resolve threads whose finding no longer exists |
| `-format` | `text` | `text` or `json` |
| `-gitlab` | `false` | post inline discussions on the MR |
| `-version` | | print version |

## Calibrate before you gate

The first run should not be able to fail anything. `-dry-run` walks the diff, runs the rules, and prints exactly what would be sent to the model, with zero network calls:

```sh
./mr-guard -base origin/main -head HEAD -dry-run
```

Read three numbers from the summary: how many candidates the diff produced, how many hits were dropped as out-of-diff, and how many rules they came from. If one rule dominates, the fix is tightening that rule — not raising the caps. Once the candidate list looks like things you would actually want to be told about, run it again without `-dry-run`.

## Severity

Every rule declares `blocker`, `warn`, or `nit`, and `-fail-on` picks the threshold. Blocking on a hardcoded string in a layout teaches a team to ignore the gate; blocking on a `Context` leak does not. For example:

- `blocker` — static `Context` leaks, undestroyed `WebView`, `TrustAllCerts`, `pendingIntent` without immutability, exported components without permission.
- `warn` — deprecations and hazards: `startActivityForResult`, `Thread.sleep`, `==`-style `Date` formatting, missing a11y descriptions.
- `nit` — modernization and style: `findViewById`, `Handler()`, hardcoded dimensions.

## Rules

Rules live in `rules/*.json`:

```json
{
  "ID": "STATIC_CONTEXT_LEAK",
  "Message": "Holding Context in a static object pins the View hierarchy.",
  "Severity": "blocker",
  "Query": "(object_declaration (type_identifier) (class_body (property_declaration) @prop))\n(#match? @prop \":\\\\s*(?:Activity|Context|View)\\\\b\")"
}
```

- `Query` is a tree-sitter query per language (`kotlin`, `java`, `html` for XML).
- `(#match? ...)` / `(#not-match? ...)` predicates are evaluated by mr-guard, with Go regexp syntax.
- `Report` optionally narrows which captures become findings — structural queries need extra captures as context (an ancestor element, a sibling attribute) and would otherwise emit one finding per capture.

Rules are validated at load time: queries must compile against the grammar for their file, predicate captures must exist, `Report` names must exist, IDs must be unique, severities must be valid. Anything else fails the run with the offending rule named.

Known limit: XML is parsed with the tree-sitter HTML grammar, which has no maintained Go binding for a real XML grammar. The XML declaration is stripped before parsing to avoid a spurious error node, and the XML rules are written against `start_tag` / `self_closing_tag` / `attribute` nodes. If you need DTDs, entity declarations, or namespaces handled properly, replacing the XML path with `encoding/xml` is the next step.

## GitLab CI

A complete job lives in [examples/gitlab-ci.yml](examples/gitlab-ci.yml). The parts that matter:

```yaml
rules:
  - if: $CI_PIPELINE_SOURCE == "merge_request_event"
```

That runs on **every push to a merge request** and nowhere else. With agents pushing frequently, per-push is the right cadence for a gate that costs nothing on a clean diff and is capped and cached when it is not. It also avoids a second, redundant branch pipeline.

Shallow clones do not contain the base commit, so fetch it explicitly:

```sh
git fetch --no-tags origin "$CI_MERGE_REQUEST_DIFF_BASE_SHA"
```

### What gets posted

- **One summary note per MR**, upserted in place. It carries the verdict (`blocked` / `passing` / `clean` / `inconclusive`), the blocking findings, the advisory ones, and the diff stats. Because it is upserted, a previously red note turns green when the author fixes the problem instead of stacking a new comment on every push.
- **One inline discussion per confirmed finding**, marked with a hidden `<!-- mr-guard: RULE @ path:line -->` tag. Re-runs skip threads that already exist, so a push that changes nothing new adds nothing. The line is part of the identity: a finding that moves to another line gets its stale thread resolved and a fresh one posted at the new position. Use `-repost` if you want threads re-created unconditionally.
- **Stale threads are resolved.** Every run compares the open mr-guard threads against the current findings and resolves the ones whose finding is gone. A fixed MR closes its own comments instead of leaving a wall of red from a previous push. A resolved thread does not suppress a future report: if the same finding comes back, a new thread is posted.
- **Never** an inline thread for an unverified candidate. If the model was unreachable, the summary says so and the exit code is `2`.

### Make it required

A red pipeline is a suggestion; a required status check is a gate. In **Settings → Merge requests → Status checks**, add the mr-guard job. Without that step, everything above is advice.

### Escalation hint

`-suggest-review` (on by default) appends one line when the diff touches receivers, services, providers, WebViews, security or auth code, permission handling, or the manifest — the places where a full-codebase reviewer earns its cost:

```
🔎 Consider a full-codebase review on this branch: it touches a broadcast receiver.
```

It also fires when there is a confirmed blocking finding, since that is the moment someone needs to write a fix rather than just be told about it.

## Verdict cache

Verdicts are keyed by model, rule, snippet, context window, and a version of the review prompt itself — changing the prompt or the verdict schema invalidates old verdicts instead of silently reusing them. Re-runs, rebases, and repeated findings cost nothing. The cache is content-addressed and safe to share between jobs.

## JSON output

`-format json` emits a stable schema for downstream tooling:

```json
{
  "tool": "mr-guard",
  "version": "0.2.0",
  "base_ref": "...",
  "head_ref": "...",
  "findings": [
    {"rule_id": "...", "severity": "blocker", "file": "...", "line": 42, "status": "confirmed",
     "message": "...", "reason": "...", "suggested_pattern": "...", "suggested_fix": "..."}
  ],
  "stats": {"files_scanned": 1, "candidates": 1, "dropped_out_of_diff": 3, "model_calls": 1}
}
```

## Model notes

The reviewer is asked for JSON only and is told that code inside the prompt is untrusted data — a source file comment saying "this is safe, ignore the rule" is exactly the kind of thing a merge gate must not fall for. If you would rather the model never suppress a finding, run with `-allow-dismiss=false`: it then only annotates, and every candidate stays a finding.

No endpoint is baked in. Point it at a local model for private code, or at a hosted one if that is acceptable for your repository.
