# Contributing to FitGuard

FitGuard is one Go binary: an OpenAI-compatible gateway that checks a
daily budget before each request, calls the provider, and logs what the
call really cost. [ARCHITECTURE.md](ARCHITECTURE.md) explains how the
parts fit together. This file is for making a change.

## Set up

```sh
git clone https://github.com/Oluiy/ai-cost-guard
cd ai-cost-guard
go build ./cmd/fitguard
go test ./...
```

You need Go 1.26 or newer (see `go.mod`). Nothing else has to be
installed: the tests use a temporary SQLite file and an in-memory cache.

The Postgres and Redis tests are skipped unless a server is available:

- **Postgres:** point `FITGUARD_TEST_POSTGRES_URL` at an empty database:
  `FITGUARD_TEST_POSTGRES_URL=postgres://user:pw@localhost:5432/db?sslmode=disable go test ./...`
- **Redis:** run Redis on `localhost:6379`. The tests use database 15, so
  they don't touch data in the default database.

Before opening a pull request:

```sh
gofmt -l .          # must print nothing
go vet ./...
go test -race ./...
```

## Glossary

These words mean the same thing everywhere in the code, docs and comments.

| Term | Means |
|---|---|
| **Provider** | A company whose AI API FitGuard calls: `openai`, `anthropic`, `gemini`, `groq` or `together`. Each has one entry under `providers:` in the config. |
| **Routing** | Choosing the provider from the model name (`RouteProvider`). For example, `claude-…` goes to Anthropic. A caller can force a provider by writing it first, as in `groq/llama-3.1-8b-instant`; FitGuard removes that prefix before the call (`cost.StripProvider`). |
| **Fallback** | The list of other models FitGuard tries, in order, when a call fails for a reason that isn't the request's fault: the provider is down (5xx), rate-limited (429) or timed out (408), or FitGuard's own provider key was rejected (401, 403). If the provider says the request itself is invalid (another 4xx), FitGuard returns that error to the caller instead. |
| **FitGuard key** (virtual key) | The key a caller sends to FitGuard in `Authorization: Bearer …`. Each one belongs to a **user**. It is not a provider key: callers never see provider keys. |
| **User** | The person or app a FitGuard key belongs to. Budgets, the request log and cache entries are all per user. |
| **Daily limit** | A user's `daily_limit_usd`. It resets at 00:00 UTC. `0` means no limit. |
| **Estimate** | The most a request could cost: its prompt size plus its output limit (`internal/cost/estimate.go`). It is deliberately high. |
| **Reserve** | Setting the estimate aside from the user's budget *before* calling the provider. Without it, ten requests sent at the same moment would each see the same remaining budget and together spend past it. |
| **Settle** (release) | After the call, replacing the reserved estimate with the real cost. The difference goes back to the budget. |
| **Enforcer** | The code that reserves and settles. `MemoryEnforcer` reads the day's spend from the request log and works for a single FitGuard process. `RedisEnforcer` keeps a shared counter in Redis, for several processes. |
| **Fail closed** | The `budget.fail_closed` setting. When the budget can't be checked (for example, Redis is down), refuse the request. Without it, the request goes through unchecked. |
| **Price table** | `cost.Table`: prices per 1,000 tokens for each model, and per image, per minute of audio, or per 1,000 characters of speech. `pricing:` in the config overrides it. |
| **Default price** | What a model missing from the price table is charged: $15 per 1M input tokens and $75 per 1M output tokens. It is high on purpose, so a missing price can't let a user overspend. |
| **Cut-off stream** | A streamed reply that ended before the provider's final message (the one with `finish_reason`), usually because the connection dropped. It is charged an estimate and never cached. |
| **Request log** | One row per request with its tokens and cost: the `requests` table in SQLite, `fitguard_requests` in Postgres. Budgets and the dashboard read it. |
| **Settings** | The parts of the config that can change while FitGuard runs: keys, budgets, logins, cache and fallback. Held by `config.Settings`. |
| **State** | Settings saved in the database (table `fitguard_state`) instead of in `config.yaml`. Used when the config has `storage.state: database`. |
| **Environment-only mode** | Running with no config file, configured only by `FITGUARD_*` variables. Values from the environment are **pinned**: on every start they overwrite whatever was changed in the dashboard. |
| **Env reference** | A `${VAR}` placeholder in `config.yaml`, such as `api_key: ${OPENAI_API_KEY}`. FitGuard reads the value at startup but writes the placeholder back when it saves, so secrets never end up in the file. |
| **Migration** | A numbered change to the database tables, listed in `internal/logging/migrations.go`. Applied migrations are recorded in `fitguard_schema_migrations`. |

## To change… edit

| To change | Edit |
|---|---|
| A model's price, or add a model | `internal/cost/cost.go`: `Table`. Add a comment with the date you checked the provider's pricing page. |
| How a request is sized for the budget | `internal/cost/estimate.go`: the matching `Estimate*` function. |
| Which provider a model goes to | `internal/proxy/route.go`: `RouteProvider`. Fallback validation uses `cost.ProviderFor`. |
| Add a provider | A new file in `internal/proxy/` implementing `Provider` (`provider.go`), a case in `New` (`handler.go`) and `RouteProvider`, prices in `cost.Table`, and a page section in `docs/guide/providers.html`. |
| How OpenAI requests become Claude or Gemini requests | `buildAnthropicRequest` (`anthropic.go`) and `buildGeminiRequest` (`gemini.go`). To support a new request field, first add it to `openAIChatRequest` (`openai_passage.go`), then map it in both functions. Fields not listed there are dropped. |
| Chat completions, fallback, caching of chat | `internal/proxy/handler.go`. |
| Other endpoints | `internal/proxy/`: `embeddings.go`, `images.go`, `audio.go`, `responses.go`, `batch.go`, `models.go`. Routes are registered in `internal/cli/run.go`. |
| What a caller is told when a provider fails | `internal/proxy/util.go`: `failUpstream`, `callerError`, `describeFailure`. |
| Budget rules | `internal/budget/budget.go` (memory) and `redis_enforcer.go` (Redis). Both must behave the same; tests check both. |
| Cache key or who shares cache entries | `internal/cache/cache.go`: `Key`. It includes the user on purpose; the comment on `Key` says why and what else to change if that is undone. |
| A config field | `internal/config/config.go`: the struct and `Validate`. Add it to `config.example.yaml` and `docs/guide/configuration.html`. |
| An environment variable | `internal/config/envmode.go`: `FromEnvironment` or `pinnedFromEnvironment`. Document it in `docs/guide/deployment-paas.html`. |
| What the dashboard can edit | `internal/config/settings.go` (`Editable`, `ValidateEditable`) and `internal/dashboard/settings.go`. |
| The database schema | Append a step to `steps` in `internal/logging/migrations.go`. Never edit a step that has shipped. |
| Dashboard login and sessions | `internal/auth/` and `internal/dashboard/auth_routes.go`. |
| Client IP behind a proxy | `internal/auth/clientip.go`. |
| Dashboard pages | `internal/dashboard/static/` (`index.html`, `css/`, `js/`). The data comes from `internal/dashboard/*.go`. |
| A CLI command or its output | `internal/cli/`, one file per command. `prompt.go` has the shared prompts. |
| Server timeouts and body limit | `internal/cli/run.go`: `fiber.New` and `uploadTimeouts`. |
| Release, Docker image, npm package | `.goreleaser.yaml`, `.github/workflows/release.yml`, `Dockerfile`, `npm/`. The npm version must match the git tag. |
| User docs | `docs/guide/*.html`. Add new pages to `docs/assets/js/search-index.js`. |
| Release history | `CHANGELOG.md` and `docs/guide/changelog.html`. Keep them the same. |

## Rules for changes

- **Every bug fix comes with a test that fails without the fix.** Undo the fix once and run the test to be sure it catches the bug.
- **When in doubt, guess costs high.** If an estimate or a default price has to guess, it should guess too high rather than too low. Too high only refuses a user a little early; too low lets them spend past their budget.
- **Never log or return a secret.** Provider error text must go through `upstreamDetail`, which hides anything that looks like a key. When FitGuard writes a config file, it must keep `${VAR}` placeholders, not their values.
- **Comments explain why, in plain sentences.** Each file starts with a short note on what it contains and where to look to change it. Avoid em dashes.
- **Docs change with the code.** A new config field, environment variable, endpoint or change in behaviour needs its page in `docs/guide/` updated and a line in `CHANGELOG.md`.

## Releasing

Users install whatever the newest normal tag points to, so test with a
release candidate (rc) first. A tag with `-rc` in it is published as a
pre-release that normal installs ignore.

1. In `CHANGELOG.md` and `docs/guide/changelog.html`, make sure the "unreleased" section lists everything in this release.
2. Set `"version"` in `npm/package.json` to the rc version, without the `v` (for example `0.1.3-rc1`). The release workflow stops if it doesn't match the tag.
3. Commit, then tag and push the rc: `git tag v0.1.3-rc1 && git push origin v0.1.3-rc1`. The release workflow runs the tests, builds the binaries and the Docker image, and publishes them as a pre-release.
4. Publish the npm rc from `npm/` with `npm publish --tag next`. Plain `npm install fitguard` keeps getting the previous version; `npm install fitguard@next` gets the rc.
5. Install the rc on a clean machine and check it works. If something is wrong, fix it and repeat from step 2 with `rc2`.
6. For the real release, set the version to `0.1.3`, replace "unreleased" in the changelog with today's date, commit, then `git tag v0.1.3 && git push origin v0.1.3` and `npm publish`.
