# Changelog

What changed in each FitGuard release. The same list is on the docs site
at `docs/guide/changelog.html`; keep the two the same.

## 0.1.3 (unreleased)

### Upgrade notes (read before upgrading)

These change how an existing setup behaves.

- **Check `config.yaml` for real keys written by 0.1.2.** In 0.1.2, if `config.yaml` used `${VAR}` references (for example `api_key: ${OPENAI_API_KEY}`), two actions replaced them with the actual values from your environment: saving settings in the dashboard, and running `fitguard reset-password`. If you did either, open `config.yaml`, put the `${VAR}` references back, and rotate any key that was written there. 0.1.3 keeps the references when it saves. You are not affected if you never did either action, or if your keys were always written directly in the file.
- **FitGuard listens only on 127.0.0.1 when it is unprotected.** If no FitGuard key is configured, or no dashboard login is set, FitGuard accepts connections only from the same machine, and prints a warning saying so. A Docker container started this way cannot be reached from outside the container. To fix it, add a key and a login, or set `FITGUARD_ALLOW_OPEN=true` if you really want it open.
- **Running from environment variables alone now needs a key and a login.** When there is no config file and FitGuard is set up only through `FITGUARD_*` variables, it refuses to start unless these are set:
  - a key and its budget: `FITGUARD_KEY` with `FITGUARD_DAILY_LIMIT_USD`, or `FITGUARD_KEYS`
  - a dashboard password: `FITGUARD_ADMIN_PASSWORD`

  `FITGUARD_ALLOW_OPEN=true` skips this check.
- **Models FitGuard doesn't know are priced higher:** $15 per 1M input tokens and $75 per 1M output tokens (was $2 and $6). A low guess let users spend far more than their budget on an expensive model. If you use a model that isn't in the price table, add its real price under `pricing:` in the config.
- **Requests without `max_tokens` hold back more of the budget.** Before each request, FitGuard sets aside its worst-case cost and refunds the difference when the real cost is known. With no `max_tokens` (or `max_completion_tokens`), it now assumes 16,384 output tokens (was 4,096). For Claude it assumes 1,024, because that is the limit FitGuard sends to Anthropic. Users with small budgets on expensive models may be refused sooner. Setting `max_tokens` on the request fixes it.
- **Each user has their own cache.** A cached answer is only returned to the user who caused it. Two users sending the same prompt each pay once. Entries cached by 0.1.2 are no longer used and expire on their own.
- **Invalid requests return the provider's error, not 502.** When the provider rejects a request as invalid (for example HTTP 400 for a bad parameter, or 404 for an unknown model), you now get that status code and the provider's message. The fallback models are not tried, because they would reject the same request. Provider responses 401, 403, 408 and 429 still move on to the fallback models, and return 502 if all of them fail.

### Added

- **Postgres** as an alternative to the local SQLite file (`storage:` in the config), for hosts without a permanent disk. FitGuard's tables there are prefixed `fitguard_` (the request log is `fitguard_requests`) so they don't clash with your application's tables.
- **Settings stored in the database** (`storage.state: database`). Keys, budgets, logins and other dashboard settings survive a redeploy, and several FitGuard instances share them.
- **Configuration from environment variables only**, with no config file, for hosts like Render and Railway.
- **`fitguard migrate`** creates or updates the database tables. `--print-sql --grant-to <user>` prints the SQL and the grants for a database user with limited rights.
- **`fitguard import-history`** copies request history from SQLite into Postgres.
- **New endpoints:**
  - `GET /v1/models`, the list of models you can use. Chat apps need it for their model menu.
  - The Responses API, `/v1/responses` (OpenAI and Groq only).
  - The Batch API, `/v1/files` and `/v1/batches` (OpenAI and Groq only).
- **Cost breakdown per request** in the dashboard: input, cached input, output, the rate used, and what the cache saved.
- **More accurate prices:** cached input tokens (prompt text the provider has seen recently, billed at a discount) and Anthropic cache writes are priced at their own rates. Server-side tools such as web search are counted and flagged, though their fees are not yet included in the cost.
- **Prices for images and audio in `pricing:`:** `per_image`, `per_minute_audio`, `per_1k_chars_audio`.
- **A container image** on GitHub's registry (GHCR), and deploy files for Render and Fly.io.
- **Newer OpenAI request fields work with Claude and Gemini:** `max_completion_tokens` (the newer name for `max_tokens`) and the `developer` role (the newer name for `system`).

### Fixed

- **Choosing a provider with a prefix works.** A model written as `groq/llama-3.1-8b-instant` was sent to Groq with the prefix still on, so Groq returned 404, and it was charged the unknown-model price. The prefix is now removed before the call and ignored for pricing.
- **Streams that stop early are charged.** A stream that ended before the provider's final message used to be logged as $0. It is now charged an estimate and is never cached. The same applies when the provider sends no token counts.
- **The worst-case estimate is no longer too low:**
  - `n` (asking for several replies) multiplies the estimate.
  - `max_completion_tokens` is read, not just `max_tokens`.
  - A huge `max_tokens` such as `1e300` used to produce a negative estimate, which freed budget instead of holding it. Values are now capped at 1,000,000.
- **Requests that use web search or code tools are not cached**, so nobody gets an old search result as a new answer.
- **`o1-pro` and similar models get their own price.** They used to be priced as their much cheaper base model (`o1`).
- **Images, speech and transcription for a model with no known price are refused** (HTTP 400) instead of being logged as free.
- **Transcriptions in `json`, `text`, `srt` or `vtt` format are charged.** These formats don't report the audio length, so the cost is estimated from the file size.
- **Redis budgets respect `fail_closed`.** If Redis is down and `budget.fail_closed` is on, requests are refused instead of let through.
- **Batches still running count against the budget** when the same user starts another batch.
- **Invalid budgets are refused:** negative numbers, `NaN` and infinity.
- **Long requests finish.** Calls to providers no longer time out after 120 seconds. Uploads to `/v1/audio/transcriptions` and `/v1/files` get 10 minutes, so large files on slow connections arrive.
- **Dashboard saves stick.** A background settings refresh, every 30 seconds, could undo a save made at the same moment.
- **Groq text-to-speech:** the voice, format and text length are checked before the call, with a message saying which one is wrong.
- **VPS guide:** its file permissions stopped FitGuard from reading its own config.

### Security

- **The dashboard login limit can't be dodged.** A caller could send a fake `X-Forwarded-For` header to look like a new address on every try. FitGuard now uses the address seen by your proxy (set in `trusted_proxies`).
- **Removing a key from the environment disables it.** Before, a key removed from `FITGUARD_KEY` or `FITGUARD_KEYS` kept working because a copy was saved. Changing `FITGUARD_ADMIN_USERNAME` now removes the old login and signs everyone out of the dashboard.
- **Database passwords stay secret.** Redis and Postgres passwords are no longer written to `config.yaml` or printed in startup logs.
- **`fitguard migrate --grant-to` grants access to FitGuard's own tables only**, not every table in the database schema.
- **Users can't see each other's cached answers** (see "Each user has their own cache" above).
- **`fitguard init` writes `fitguard.env` readable by its owner only** (file mode 0600), since it holds keys.

## 0.1.2 (2026-08-28)

- Updated model prices.
- `FITGUARD_CONFIG`: put the whole config in one environment variable, for hosts with no file to mount.
- `docker-compose.yml` for running FitGuard locally.
- Shorter, clearer docs.

## 0.1.1 (2026-08-26)

- Gemini as a provider.
- Dashboard login, and security hardening.
- More models in the price table, each linked to its provider.
- Full install, setup and deploy docs.
- The npm package (`npm install -g fitguard`).

## Before 0.1.1 (first commit, 2026-08-20, not released)

- An OpenAI-compatible gateway with a daily budget per key, a response cache, fallback models, a request log and a dashboard. It supported OpenAI-compatible providers and Anthropic.
