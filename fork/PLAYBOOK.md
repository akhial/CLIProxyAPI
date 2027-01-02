# akhial fork maintenance playbook

How to keep the two forks current with upstream and ship them to the
production proxy on `baghdad`.

## What the fork is

| | Backend | Management UI |
|---|---|---|
| Fork | github.com/akhial/CLIProxyAPI | github.com/akhial/Cli-Proxy-API-Management-Center |
| Upstream | router-for-me/CLIProxyAPI | router-for-me/Cli-Proxy-API-Management-Center |
| Checkout | `/srv/work/code/akhial/CLIProxyAPI` | `/srv/work/code/akhial/Cli-Proxy-API-Management-Center` |
| Remotes | `origin` = fork, `upstream` = upstream | same |
| Artifact | Docker image `cli-proxy-api-akhial:<release>` (local, not pushed) | single-file `management.html` |

`main` in each fork is **an upstream release tag plus a short stack of fork
commits**. List them with `git log --oneline upstream/main..main`.

Backend stack:
1. `feat(management): record Claude/Codex quota history`: background collector,
   daily JSONL store, `GET /v8/management/quota/history`.
2. `feat(routing): add weekly-reset-weighted-round-robin strategy` and its
   follow-ups: weighted round-robin restricted to the available account with the
   earliest effective deadline (weekly reset, moved earlier for 5-hour-limited
   accounts under heavy traffic); see "Weekly-reset routing behaviour" below.
3. `docs(fork): …` commits: this `fork/` folder.
4. `feat(openai): provider-scoped Codex model catalog`: `GET /v1/models?provider=codex`
   (Codex client format) lists only Codex-registered models under their native
   names. Codex clients set `model_catalog_url` to that URL.
5. `feat(antigravity): provider-scoped Gemini catalog and ACP gateway thinking fix`:
   `GET /antigravity/v1beta/models` lists only Antigravity's concrete suffixed
   non-tiered Gemini thinking variants so `agy` 1.6.1+ configured with
   `AGY_LLM_GATEWAY_URL` discovers live catalog models (such as `gemini-helium`)
   cleanly, and preserves each suffixed variant's true `thinkingLevel` when `agy`
   falls back to a static numeric `thinkingBudget`.

UI stack:
1. `style(shell): prox brand and neutral black dark theme`: almost all in `src/styles/fork.scss`.
2. `feat(quota): pool forecast, account grid and weekly-reset routing option`:
   also makes the Config and Routing pages know the fork strategy.
3. `docs(fork): note the fork and point to the playbook`: `FORK.md`.
4. `feat(dashboard): fork dashboard, plain loading screen, land on dashboard`:
   `src/features/dashboard/prox/`, `BootLoader`, `src/landOnDashboard.ts`, instant
   redirect after session restore.
5. Follow-up `fix(quota)`, `fix(dashboard)` and `feat(quota)` commits on the quota
   page, forecast and dashboard.

Production: `/srv/work/cliproxyapi` (Docker Compose, Tailscale Serve on :8317).
Its `README.md` records the running version and the latest backup.

## Rules

- **Sync to upstream release tags**, not arbitrary upstream commits. One sync per
  week, plus emergency syncs for security or provider breakage.
- **Rebase, never merge upstream into `main`.** A sync replays the fork commits on
  the new tag, so `main` is rewritten: publish with `--force-with-lease`. The
  script keeps a `backup/main-<date>-pre-<tag>` branch locally.
- **Keep the stack small.** One commit per feature. Prefer new files to edits of
  upstream files; keep fork styling in `fork.scss`. When changing a fork feature,
  amend its commit (`git commit --fixup <sha>` + `git rebase --autosquash`) rather
  than adding a new one.
- **Never push tags to the forks.** Upstream's tag-triggered workflows (`release.yaml`,
  `docker-image.yml`, UI `release.yml`) would try to publish releases and Docker
  images. GitHub Actions are currently not enabled on either fork, so there is no
  CI: `fork/verify.sh` is the gate.
- Follow each repo's `AGENTS.md` (backend: gofmt, no `/v0/management` changes, no
  standalone `internal/translator/` changes, `github.com/MoeForge/moego/{json,regexp,base64}`
  instead of the standard packages since v8.0.74; UI: all seven locales, `bun run verify`).
- **Fork behaviour is canonical in tests.** An upstream test that asserts behaviour a
  fork feature changes on purpose (an Antigravity request that is not ACP being
  served, an artificial UI delay such as a minimum splash time) is deleted. Confirm it
  first: the test passes on the pure upstream tag, and passes on the fork with that
  behaviour switched off (for ACP, make `ValidateAntigravityACPRequest`,
  `InspectAntigravityACPRequest` (empty info, no error), `filterAntigravityACPProviders`
  and `RejectVerifyInference` return early in a scratch worktree). Backend Antigravity ones go in the
  `test(antigravity): drop upstream tests …` commit above #15–#19 and in
  `fork/dropped-upstream-tests.tsv` (a fork commit lower down would conflict with
  #15–#19 on every rebase); on a rebase conflict in one of them, keep it deleted. When
  only one subtest sends a non-ACP request, drop just that subtest (listed as
  `Test/subtest`). Others
  go in the fork commit that owns the behaviour, said in its commit message. A test
  whose premise is only a changed default may instead set that default explicitly
  (`TestAntigravityPoolOwnership` turns pooling off). Never delete, skip or weaken a
  test for any other reason: a failure the fork doesn't intend is a bug to fix, and
  one that also fails on the pure tag is upstream's (see *Runtime notes* for the
  known flaky ones).

## Weekly routine

Allow 30–60 minutes when nothing conflicts.

1. **Read what changed.** Open the upstream releases since the last sync
   ([backend](https://github.com/router-for-me/CLIProxyAPI/releases),
   [UI](https://github.com/router-for-me/Cli-Proxy-API-Management-Center/releases)).
   Look for the areas listed under *Watch list* below.

2. **Sync the backend.**
   ```sh
   cd /srv/work/code/akhial/CLIProxyAPI
   fork/sync-upstream.sh .            # or: fork/sync-upstream.sh . v8.0.50
   ```
   It fetches, prints the upstream files the fork also edits, rebases onto the
   newest stable upstream release on branch `sync/<tag>`, then runs `fork/verify.sh`
   (gofmt, vet, tests, build). On success it prints the publish command:
   ```sh
   git push --force-with-lease=main:<old-sha> origin sync/<tag>:main
   git switch main && git reset --hard origin/main
   ```
   On a conflict it stops with exit code 2: see *Conflict hotspots*, then
   `git add … && git rebase --continue`, then `fork/verify.sh . <tag>`, then publish.

3. **Sync the UI** the same way:
   `fork/sync-upstream.sh /srv/work/code/akhial/Cli-Proxy-API-Management-Center`
   (the checks are `bun install --frozen-lockfile` and `bun run verify`).

4. **Build and smoke-test a release** from both `main` branches:
   ```sh
   fork/build-release.sh
   ```
   It builds `cli-proxy-api-akhial:<upstream-tag>-akhial.<backend sha>.<UI sha>` and the UI
   (a UI-only change is its own release; the server reports `<upstream-tag>-akhial.<backend sha>`). It then
   starts them in a throwaway container to check that the API answers, the UI is
   served, quota history works and the routing strategy is accepted. The result is
   `/srv/work/cliproxyapi-release/<release>/` with `management.html` and
   `RELEASE.md`, which contains the exact deploy commands.

5. **Deploy** (about 10 s of downtime). Run the check first:
   ```sh
   fork/upgrade.sh --image cli-proxy-api-akhial:<release> --ui /srv/work/cliproxyapi-release/<release>/management.html --check
   fork/upgrade.sh --image cli-proxy-api-akhial:<release> --ui /srv/work/cliproxyapi-release/<release>/management.html
   ```
   `upgrade.sh` preflights everything and backs up to
   `backups/pre-upgrade-<ts>/`. It then swaps the image and UI while the container
   is stopped and health-checks the result: API, image ID, served UI bytes, quota
   history, unchanged routing strategy, collector started. **If any check fails it
   restores the previous files and container automatically.** A config change goes
   the same way, with `--set <dotted.path>=<value>` (repeatable): never edit
   `config/config.yaml` by hand. A UI-only change
   takes the same path: commit and push it to the UI's `main`, run
   `build-release.sh`, deploy with `upgrade.sh`. Never build `management.html` by
   hand or copy one into `static/`: its version would not follow the
   `<tag>-akhial.<sha>` convention or match the image. `upgrade.sh` refuses a UI
   file whose version does not end in the release name's UI commit.
   Its health checks need a client key: `API_KEY` if set, else the `API key:` line
   in `credentials.txt`, else the first `access.api-keys` entry read through the
   management API. Since the shared key was revoked (2026-11-19), `credentials.txt`
   has no such line, so the last one applies.

6. **Check it** in the UI (hard refresh): forecast charts render, account rows
   show "Recorded … ago", and both Config → Routing Strategy and the Routing page
   read "Reset weighted round-robin". Then run `docker compose logs --since 15m | grep -iE
   'panic|quota poll failed'` in `/srv/work/cliproxyapi`.

7. **Record it**: update the `Version:` paragraph in
   `/srv/work/cliproxyapi/README.md`, and prune old images (keep the running one
   and the previous one): `docker image ls cli-proxy-api-akhial`.

## Automation

A T3 scheduled agent task, "Weekly CLIProxyAPI fork sync & redeploy", runs this
routine every **Monday at 03:00 UTC** (host time). For each repo it:

1. Picks the newest stable upstream release.
2. Rebases and fixes conflicts or fork-caused failures, keeping the fixes inside
   the fork commits they belong to.
3. Verifies, then publishes `main`.
4. Builds and smoke-tests a release, then deploys it with `upgrade.sh`.

It writes a report to a new thread on every run.

**It deploys nothing when** the preflight fails, a conflict or failure can't be
fixed without changing fork behaviour, or checks still fail. In those cases it
pushes the work in progress to `origin` as branch `sync/<tag>` for review, and
leaves `main` and production untouched. An upstream test that asserts behaviour a
fork feature changes on purpose is never a reason to stop: it is deleted, see the
test rule under *Rules*.

Pause or change it from T3's scheduled tasks. If you fix things by hand, do it on
`main` before the next run: the task refuses to start when local `main` differs
from `origin/main` or the tree is dirty.

## Conflict hotspots

These are the upstream files the fork edits. New fork files never conflict.
When resolving, **take upstream's version and re-apply the fork's intent**
described here.

Backend:

| File | Fork change |
|---|---|
| `sdk/cliproxy/auth/selector.go` | `WeightedRoundRobinSelector.resetBoost` field. `SessionAffinitySelector.Pick` calls `withoutResetExcluded` right after setting its metadata, unless `s.rebindNeverForModel(model)` (`rebind-on: never`, globally or, since v8.1.10, for that model through `rebind-on-models`). |
| `sdk/cliproxy/auth/selector_weighted.go` | `reserveForRequest` (bare selector and session affinity, since v8.0.62) calls `s.reserveWeeklyResetScoped(ctx, model, …)` instead of `reserveScoped`: unbound picks are ranked with the route model, bound and pinned picks keep configured weights. `ReserveCandidates` (SDK entry for hosts that admit the pick themselves, since v8.1.24) goes through it too, with the route as the model. |
| `sdk/cliproxy/auth/scheduler_weighted.go`, `scheduler.go` | `pickWeightedPoolLocked` takes the request `model` (both call sites in `scheduler.go` pass it) and runs `s.weeklyResetPoolLocked(model, …)` on unpinned pools; quota data comes from the newest auth snapshot. **Rule: wherever upstream reserves weighted-round-robin credit, the ranking must be applied.** The helpers live in `weekly_reset_boost.go`. |
| `sdk/cliproxy/service_config.go`, `internal/config/config_types.go` | `weekly-reset-weighted-round-robin` / `weekly-reset-wrr` in `config.NormalizeRoutingStrategy` (upstream's shared normalizer since v8.1.34, also used by `-check-config`), built with `NewWeeklyResetWeightedRoundRobinSelector()`, or `NewFableResetWeightedRoundRobinSelector()` with `routing.fable-reset-target: true` (`routingRuntimeState.fableResetTarget`). Both weighted strategies go through `ReuseWeightedRoundRobinSelector`, which keeps upstream's reuse of the existing selector on reloads only when it ranks the same way (so switching back to `weighted-round-robin` drops the ranking). |
| `internal/api/handlers/management/config_basic.go` | Same names in `normalizeRoutingStrategy`. |
| `internal/api/server.go` | `s.mgmt.StartQuotaHistory()` + `defer s.mgmt.StopQuotaHistory()` in `Start()`, before the serve goroutines, so the stored routing hints are loaded before the first request. |
| `internal/api/server_management_v8.go` | `v8.GET("/quota/history", s.mgmt.GetQuotaHistory)`. |
| `internal/config/config_types.go`, `config.example.yaml` | Docs for the new strategy only. |
| `sdk/api/handlers/openai/openai_handlers.go` | In `OpenAIModels`, the Codex-client branch passes the response through `filterCodexClientModelsByProvider` when `?provider=` is set. |
| `sdk/api/handlers/openai/codex_client_models.go`, `…_test.go` | `filterCodexClientModelsByProvider` and `TestOpenAIModelsProviderCatalog`. |
| `internal/api/server_routes.go` | Calls `s.registerAntigravityRoutes(geminiHandlers)` right after `/v1beta` (implemented in `server_antigravity_models.go` and `sdk/api/handlers/gemini/antigravity_models.go`). |
| `internal/runtime/executor/helps/antigravity_thinking.go` | `AntigravityRequestModel.ForceApplyLevel` so `ApplyAntigravityRequestThinkingDoc` applies an ACP suffixed-variant thinking level even when `MaxOutputTokens` is unset. |
| `sdk/api/handlers/handlers_execution.go`, `handlers_stream.go` | `filterAntigravityACPProviders` runs right before each `AuthManager.Execute`/`ExecuteCount`/`ExecuteStream` call, after upstream's early diversions (route plugin executor and, since v8.1.6, the Home local-executor `grant` block), so only the AuthManager path drops Antigravity for non-ACP requests. |
| `sdk/cliproxy/auth/conductor_execution.go` | `VerifyInference` asks the executor's `RejectVerifyInference` before resolving the route model. |
| `sdk/cliproxy/auth/selector.go`, `scheduler.go`, `conductor_lifecycle.go`, `internal/api/handlers/management/auth_files.go` (#17) | Expiry checks in `isAuthBlockedForModelWithOptions`, `SessionBindingForRequest` (the session-rebind check since v8.1.24), `isCredentialBlocked`, `demoteExpiredTokensLocked` (since v8.1.30 upstream scans only once `nextTokenExpiry` passes; the fork's skip re-tracks only a future expiry, so expired lazy tokens don't force a scan on every pick), `isOrphanedAuthUnavailable`, and `isPersistentAuthFailure` skip a credential for which `antigravityAllowsExpiredOnDemandRefresh` / `AntigravityAllowsExpiredOnDemandRefresh` (in the fork's `antigravity_ondemand_refresh.go`) holds: lazy refresh mode only. |
| `sdk/cliproxy/auth/conductor_cooldown.go`, `conductor.go` (#17) | `storeAntigravityLazyRefresh(cfg)` right after `m.runtimeConfig.Store` in `setConfigSnapshotLocked`, and `(nil)` in `NewManager`. It reads lazy mode from upstream's `RefreshPolicyForConfig` (since v8.1.24). |
| `sdk/cliproxy/auth/conductor_execution.go`, `conductor_refresh.go`, `conductor_cooldown.go`, `conductor_selection.go`, `conductor_inflight.go`, `conductor.go` (single account) | `pickNextMixedWithLazyDiscovery` calls `pickNextMixedGuarded` in place of both `pickNextMixed` calls and returns early on `isRequestStopError(errPick)`. `EnsureLazyAntigravityCatalog` invokes the resolver through `runAntigravityDiscovery`. `recordRefreshFailure` calls `haltAntigravitySingleAccountOnRefreshError` first. `markResult` calls `observeAntigravitySingleAccountResult(result)` right after the `antigravityTargetRejected` check. `HasAlternativeTargetForModel` checks `antigravityQueryExclusions` (read-only) and skips the excluded accounts. `inFlightScope.end` calls `observeAntigravityInFlightEnd` before decrementing in-flight counts (wired in `beginInFlight`). `Manager.antigravityGuard` field. The logic lives in the fork's `antigravity_single_account.go`. `internal/config/config_types.go`: `AntigravityConfig.SingleAccount`. The quota collector (fork file) gates Antigravity polls via `AntigravityQuotaPollAllowed` / `NoteAntigravityQuotaPollDone`, rechecks a rate-limited active account via `AntigravityQuotaRecheckDue` + `RefreshAntigravityForQuotaRecheck`, and propagates early Antigravity quota resets pool-wide via `ResetAntigravityQuotaPool`. |
| `sdk/cliproxy/service_models.go` (#17) | In lazy refresh mode, an expired Antigravity credential without usable saved hints registers the static Gemini catalog. `setAntigravityACPStaticLevels` records its allowed levels for gateway discovery. |
| `internal/registry/model_registry.go`, `sdk/cliproxy/antigravity_models.go` | `AntigravityDiscoveryLevels` carries the eligible variants from restored Gemini families and static fallbacks. `setAntigravityACPAliasLevels` gives them to a `model-alias` entry that stands in for its own family (`gemini-4-neon-xhigh` → `gemini-4-neon`), which would otherwise vanish from the gateway until live discovery. Provider listings combine levels across accounts and prefer live descriptors, then saved catalogs, then static fallbacks (`AntigravityDiscoveryStatic`). |
| `sdk/cliproxy/antigravity_models.go`, `sdk/cliproxy/modelcatalog/publication/antigravity.go` (since v8.1.39) | Upstream builds the Antigravity catalog in `publication.BuildAntigravityCatalog`. The fork passes it only static Gemini models (`antigravityGeminiStaticModels`, #15; `service_models.go` uses it for the lazy cold-start catalog too). In publication's `synthesizeAntigravityBareGeminiFamilyModels`, a cold-start family (no catalog descriptors) gets `AntigravityDiscoveryLevels`. With OAuth aliases configured, a second build without aliases supplies the families `setAntigravityACPAliasLevels` reads. |
| `sdk/auth/antigravity_models.go`, `sdk/cliproxy/auth/antigravity_model_enums.go`, `sdk/cliproxy/antigravity_models.go`, `internal/runtime/executor/antigravity_executor_request.go`, `antigravity_executor_execute.go` (ACP image generation & gateway catalog) | `AntigravityTieredModelConfig.ImageGeneration` carries the catalog's `imageGenerationModelIds` through parsing, persistence, snapshots and both converters. `antigravityModelsAndCandidatesForHintsWithConfig` calls `appendAntigravityACPFallbackModels` right after `publication.BuildAntigravityCatalog` (which applies the OAuth aliases since v8.1.39); it publishes each fallback through `publication.ApplyOAuthAliases`. `prepareAntigravityRequest` passes each credential's model (with `req.Model`, `baseModel`, and `source`) through `helps.SelectAntigravityACPCatalogModel`, which also keeps gateway-mode suffixed Gemini variants (such as `gemini-helium-xhigh`) at their true catalog `thinkingLevel` instead of downgrading via `thinkingBudget` fallback. `Execute` keeps ACP image requests (`helps.IsAntigravityACPImageRequest`) off `executeClaudeNonStream` and skips their thinking. In `buildRequestForModelDocRouted`, `acpMeta.IsImage` strips the output limit like a title and keeps the agent key order (`isAntigravityOrderedRequestType` includes `image_gen`); `geminiToAntigravityDocForAuthWithACP` treats it as an image model and does not promote ACP requests to `custom_agent`. |
| `internal/runtime/executor/antigravity_executor_auth.go` (#17) | `antigravityNeedsAccessTokenRefresh` also refreshes a token a 401 rejected (`auth.RejectedAccessToken`), ahead of upstream's `AntigravityRequestTokenReady`. |
| `internal/misc/antigravity_version.go`, `antigravity_version_test.go`, `sdk/auth/antigravity_models.go` (#21) | Service User-Agents use the agy CLI form (`antigravityServiceUserAgent`, darwin/arm64 by default) instead of upstream's Hub one, so upstream's Hub User-Agent tests are dropped for `TestAntigravityServiceUserAgentsUseCLIForm`; keep upstream's `antigravityFallbackVersion` bumps. Antigravity transports offer ALPN `http/1.1` (`misc.AntigravityNextProtos`) through `configureAntigravityHTTP11Transport`; since v8.1.24 the OAuth refresh client is upstream's `sdkauth.AntigravityOAuthClient`, which uses it. |
| `internal/runtime/executor/antigravity_executor_credits.go` | `newAntigravityStatusErrWithHeaders` marks `http.StatusNotFound` as `requestScoped = true` so transient Cloud Code 404s do not trigger a 12-hour model cooldown (explicit `model_not_found` errors still cool down via `isExplicitModelNotFoundError`). Since v8.1.44 upstream has its own 404 branch there: set `requestScoped` inside it (a second `else if` further down never runs). The fork keeps upstream's retry on the same account and skips its escalating backoff (30 s to 12 h) with `!errStatus.requestScoped` in `applyAntigravityUpstreamError`; `TestAntigravityTransientNotFoundRetriesWithoutBackoff` pins both. |
| `claude_executor_stream.go`, `antigravity_executor_stream.go`, `gemini_executor.go`, `gemini_vertex_executor.go`, `aistudio_executor.go` in `internal/runtime/executor/` (#41) | `ExecuteStream` sets `req`, `opts`, the bodies and `httpResp` to nil before the stream goroutine starts. New upstream code inside that goroutine must use the values saved just above it (`reqModel`, `respRequestID`, `respStatusCode`, `aliasPayload`, `translateOriginalReq`, `translateBody`, …): it still compiles with the cleared ones, then panics or reads nothing. |
| `internal/api/handlers/management/auth_files_fields.go`, `sdk/auth/manager.go`, `sdk/auth/codex_device.go`, `internal/auth/codex/filename.go` (#29) | `saveTokenRecord` and `Manager.Login` look up superseded Codex credentials with `FindMatchingLegacyCodexCredentials` (fork's `sdk/auth/codex_legacy.go`) next to upstream's legacy Claude/xAI lookups, merge their metadata into the new record, and delete them once it is saved. `buildAuthRecord` keeps `account_id` in the metadata. `filename.go` adds `AccountIDHash`, `IsRecognizedCredentialFileName` and `ParseHashedCredentialIdentity`. In `api_tools.go`, `APICall` also requests a quota-history poll after a Codex usage read or reset claim. |

UI:

| File | Fork change |
|---|---|
| `src/features/quota/QuotaPage.tsx` | Forecast section under the tabs, `useForecastPrefs`, history shared with `AccountsTable` (which replaced the card grid), plugin tab hidden when empty, masked names. Upstream's card layout switch (`CardLayoutSwitch`, `StackedColumns`) is dropped since there are no cards; its Codex credit-overage counts go to `AccountsTable` as `creditOverageCountFor`. |
| `src/features/quota/providers/claude/ClaudeResetGrants.tsx` | Upstream's dialog hook (explicit grant choice since v1.27.4, used by the card) plus the fork's `saved` grants fallback, `known`, and per-kind `lines`. Each line's `confirm` picks its kind's grant with the fork's `selectResetGrant.ts` (deleted upstream) and asks once (`confirm_text` / `confirm_text_fable`), then shares the dialog's `claim`. The fork has a button per kind, so the account row has no grant-choice dialog. The fork dropped two assertions from upstream's `card retains one dialog trigger…` test (`not.toContain('showConfirmation')` / `'selectResetGrant'`): they forbid this flow. Re-drop them if upstream changes that test. |
| `src/features/quota/components/QuotaHeader.*` | "Show emails" button and the inline header style. |
| `src/features/authFiles/components/ProviderTabs.*` | `variant="pills"`. |
| `src/components/layout/MainLayout.tsx`, `tests/pageSecondaryText.test.ts` | Brand block uses `ForkBrandLogo` (upstream's `abbrBrandName` is dropped). Keep upstream's `arrivingFromLogin` reveal wiring. Upstream's sidebar brand test (since v1.29.0) expects `{FORK_BRAND_NAME}` in place of `{abbrBrandName}`; part of the `style(shell)` commit. |
| `src/router/MainRoutes.tsx` | `/` and `/dashboard` render the fork's `ProxDashboardPage` (`src/features/dashboard/prox/`); upstream's `DashboardPage` is left in place, unrouted. |
| `src/pages/LoginPage.tsx`, `tests/autoLoginEntry.test.ts` | Session restore renders `BootLoader` (a word and a bar) instead of upstream's splash, and navigates as soon as `restoreSession()` succeeds: no `splashMin` hold, exit fade or reveal. Upstream's "splash pacing" test case that pins the minimum splash is removed. Manual sign-in keeps upstream's success → exit → reveal hand-off and its tests (`tests/loginTransition.test.ts`). |
| `src/pages/login/DotMatrixHero.tsx`, `tests/loginDotMatrixHero.test.ts` | The login hero drops upstream's `HERO_TITLE` tagline ("Welcome to CLI Proxy API."); the test checks that it is absent. Part of the `style(shell)` commit. |
| `src/main.tsx` | Imports `./landOnDashboard` first, so a fresh visit opens the dashboard before the hash router reads the URL. |
| `src/i18n/locales/*.json` (all seven, including `tr`) | `quota_forecast`, `quota_accounts` and `prox` blocks plus the strategy labels (`basic_settings`, `config_management.visual.sections.network` and `routing.strategy_weekly_reset_weighted_round_robin` with `_desc`). Git often misaligns the conflict hunks in these files, so keeping both text sides can corrupt them. Merge per key instead: take upstream's file and re-apply the keys the fork commit adds or removes. `tests/turkishLocale.test.ts` requires `tr.json` to have every `en.json` key at every commit. |
| `src/styles/global.scss`, `variables.scss` | `@use './fork.scss'` and `Inter` in the font stack. |
| `src/hooks/useVisualConfig.ts`, `src/types/visualConfig.ts`, `config/…/SectionNetwork.tsx`, `dashboard/DashboardPage.tsx`, `config/searchIndex.ts` | The new strategy value. Without it, saving the config resets it to round-robin. |
| `src/types/routing.ts`, `src/services/api/routing.ts`, `src/features/routing/logic.ts`, `routing/components/{PolicyPanel,MemberCard,WeightDialog}.tsx` | Routing page: `weekly-reset-weighted-round-robin` (and `weekly-reset-wrr`) is in `ROUTING_STRATEGIES` and `normalizeRoutingStrategy`, and counts as weighted through `isWeightedRoutingStrategy` (weight badges, weight dialog, traffic shares). Without it the page shows production's strategy as round-robin. `tests/routingWeeklyReset.test.ts` covers it. |
| `src/features/quota/QuotaPage.module.scss`, `src/services/api/index.ts` | Row skeleton style and the `quotaHistory` export. |
| `tests/authFileCooldowns.test.ts` | A `label()` helper compares translations as React renders them (escaped quotes and apostrophes). New upstream assertions that compare raw `i18n.t(…)` with markup get it too. |
| `src/features/quota/providers/codex/confirmResetCredit.tsx`, `tests/confirmResetCredit.test.ts`, `codex_quota.reset_confirm_message` in the locales | No credit picker (upstream's since v1.29.5): the confirmation is the plain message (upstream's v1.29.2 text, restored in all seven locales) and redeems the soonest-expiring credit, picked again on confirm. `ResetCreditPicker.*` is deleted; its two strings stay unused in the locales so upstream edits to them rebase cleanly. The test file's picker cases are replaced by the fork's. |
| `src/utils/quota/relativeTime.ts`, `tests/quotaRelativeTime.test.ts` | Days start at 48 h, so a reset 24–47 h away reads in hours and shows whether it is inside the 36 h priority window; the upstream test matches. |

## Watch list in upstream release notes

Even a clean rebase can break behaviour in these areas. Read the diffs, and if they
change, re-check the fork feature that depends on them:

- **Routing internals**: `selector.go`, `selector_weighted.go`, `scheduler.go`,
  `scheduler_weighted.go`, session affinity (`conductor_selection.go`), weight parsing
  (`internal/credentialweight`), and selector reuse on reloads (`service_config.go`).
  Boost wiring could silently stop applying; `weekly_reset_boost_test.go` must still pass.
  In v8.0.62 upstream moved every weighted pick into `reserveForRequest` and
  `pickWeightedPoolLocked`: code that still compiled lost the ranking on the old paths.
- **Quota headers**: `quota_signals.go`, `claude_ratelimit.go`, `codex_quota.go`
  (header names and formats feed the collector, the boost and the dashboard's account rows).
- **Credentials list shape**: `recent_requests` (20 epoch-aligned 10-minute buckets),
  `quota.signals`, `cooldowns` and `observed_at` in `GET /v8/management/credentials`
  feed the UI dashboard (`src/features/dashboard/prox/model.ts`).
- **Management plumbing** the collector reuses: `resolveTokenForAuth`,
  `apiCallTransport`, `Handler`, `Server.Start/Stop`. Since v8.1.36 the v8 `api-call`
  refreshes Unified OAuth Antigravity credentials (the default for new v8 logins) with
  their own client and sends `X-Aicode-Account-Track`; the collector does the same
  (`resolveTokenForAuthWithOptions(…, true)`, `applyQuotaHistoryAccountTrack`). Mirror
  later changes to the v8 path there.
- **Management routes**: v8.2.0 removed the built-in `/v0/management` routes (404 without
  authentication). T3 Code's usage panel reads accounts, models and usage from baghdad every 5
  minutes: it tries v0 first and uses the v8 routes on a 404. Its usage reads now go through the v8
  `api-call`, so each one also requests a quota-history poll (`RequestQuotaHistoryPoll`).
- **Provider usage APIs**: if upstream changes `CLAUDE_USAGE_URL`, `CODEX_USAGE_URL`
  or their headers in the UI's `src/utils/quota/constants.ts`, mirror that in
  `quota_history_collector.go`.
- **UI quota providers**: state shapes in `src/types/quota.ts` and
  `providers/*/data.ts` feed `accounts/rowModel.ts`. `QuotaCard.tsx` changes (new
  actions) may need the same change in `accounts/AccountRow.tsx`, which replaced it.
  `AccountRow` already renders the card's `ClaudeResetGrantDialog` and the Codex
  credit-overage row and dialog (`useCodexCreditOverage`).
- **UI routing strategy checks**: new upstream code that compares a strategy with
  `'weighted-round-robin'` must use `isWeightedRoutingStrategy`, and new strategy
  lists or normalizers must include `weekly-reset-weighted-round-robin`. Otherwise
  the UI shows production's strategy as round-robin, or saves it back as one.
- **UI CSS custom properties**: since v1.29.0 upstream's `tests/cssCustomProperties.test.ts`
  fails on a `var(--x)` without fallback unless it sees a definition. Fork code that sets
  one inline writes a string-literal key (`{ '--x': value } as CSSProperties`), not a
  computed `['--x' as string]` key.
- **Codex model catalog**: `codex_client_models.go`, `registry.GetCodexClientModelsJSON`
  and `GetModelProviders`. If upstream adds its own provider filter, prefer it and
  keep the `provider=codex` URL working for existing Codex clients. Since v8.1.24 upstream builds
  `input_modalities` from models.json (a declared audio input passes through,
  template-inherited audio does not), so the fork's own audio code (#26/#27) is gone;
  `models_audio_persistent_test.go` pins gpt-6.3-astra's audio and `persistent`
  effort on a Codex route. Upstream has no client-version gate for audio (the fork's
  was Codex >= 0.150); if older Codex clients show up, catalogs listing audio break for them.
- **Upstream ships the same thing** (quota history, a reset-aware strategy): prefer
  upstream's version and drop or slim down the fork commit.

## Emergencies

- **Upstream security or provider fix**: run the weekly routine immediately for the
  new tag.
- **Fork can't be rebased in time**: production can run the official image
  temporarily. First set `routing.strategy` to `weighted-round-robin`, because the
  official build doesn't know the fork strategy and would fall back to round-robin.
  The fork UI shows a "history unavailable" notice on the official backend; restore
  the official UI from a backup if needed. Keep `disable-auto-update-panel: true`
  either way.

## Rollback

`upgrade.sh` rolls back on its own. To go back manually to any earlier state:

```sh
cd /srv/work/cliproxyapi
docker compose stop
cp -p backups/<backup-dir>/compose.yaml compose.yaml
cp -p backups/<backup-dir>/config.yaml config/config.yaml
cp -p backups/<backup-dir>/management.html static/management.html
docker compose up -d --pull never
```

Older images stay local until pruned, so rolling back the image is instant.

## Runtime notes

- `management.disable-auto-update-panel: true` must stay set. Otherwise the
  backend downloads the official UI over the fork UI every few hours.
- `oauth.providers.antigravity.refresh-mode: lazy` must stay set (added with
  `upgrade.sh --set` in the v8.1.17 deploy). It stops upstream's background
  Antigravity token refresh and model probes, and turns on the fork's on-demand
  selection (#17): an Antigravity credential with an expired token stays selectable
  and is refreshed by the request that picks it. Upstream's lazy mode alone only wakes
  credentials one at a time until one works, so routing would stick to the warm one.
  Without the setting, Antigravity behaves as upstream (refresh 30 min before expiry).
- `oauth.providers.antigravity.single-account: true` keeps Antigravity on one account
  at a time (`antigravity_single_account.go`, in memory, so a restart forgets the
  active account):
  - Every request goes to the active account. No other account serves a request
    while an Antigravity request (stream included) is running or within 10 minutes of
    the active one's last pick, result, scope end (including cancelled streams), or
    quota poll, so a quota 429 is not retried on another account and concurrent
    requests share the account.
  - The router moves on when the active account is in a quota cooldown that ends
    more than 30 minutes out and has been idle for 10 minutes (until then requests
    fail locally with its cooldown), or when the active account is usable and has
    already been idle for 10 minutes while another eligible account has a strictly
    higher weekly-reset priority (better tier, or effective deadline earlier by more
    than `WeeklyResetTieBand`). A cooldown whose last error is
    `MODEL_CAPACITY_EXHAUSTED` never counts as quota. A long quota cooldown on a
    model of the shared Gemini pool (`gemini-*`) blocks the whole account. Claude/GPT,
    flash-lite and image models (by name or catalog `tieredModelIds.imageGeneration`)
    have their own quotas: their cooldowns block only that model and never cause a
    switch. A switch is decided and made
    under the guard lock; every pick is checked against the active account under the
    same lock and renews its last use, and a pick made stale by a concurrent switch or
    halt is rejected (429 `antigravity_account_switch_wait`, or the halt's 503). A
    lazy catalog probe is counted under the same lock, keeps the account busy while it
    runs, and counts as a use when it ends if the account could serve the model. `HasAlternativeTargetForModel` only queries.
  - The next account is the available one with the earliest effective deadline
    (`WeeklyResetRouting`, from the quota history hints, factoring in `subscription_ends_at`,
    5-hour `capDelay`, and `WeeklyResetTieBand`). Accounts whose last reading
    shows an exhausted 5-hour or weekly window go after those with an unknown reset.
    Accounts with zero weight or a published catalog without the route model are
    skipped; cold accounts with an unknown catalog (nothing published yet) compete
    on the same tier and deadline order and tie-break behind warm accounts at equal
    priority, so lazy discovery probes only the newly active account. An active
    account that is removed, disabled or set to weight 0 is replaced after the idle gap.
  - An active account whose published catalog lacks a model requested in the last 15
    minutes is drained like an exhausted one (every model gets the 429 switch wait) and
    replaced after the idle gap, as long as another usable account has published that
    model and keeps the other models in demand. Otherwise only the missing model fails,
    so mistyped names and disjoint catalogs do not move the active account. Models
    requested in the last 24 hours also steer the other switches: an idle re-rank never
    moves to an account that lacks one the active account offers (one in its
    subscription's grace period still has the earliest deadline), and an exhausted account's
    replacement prefers one that has them all.
  - Disabling an account when its subscription lapses and enabling it again after
    renewal needs no other step: enabling drops the catalog saved while it was lapsed
    (in the auth manager; disabling evicts the cached one), so live discovery finds the
    regained models, and `SetCredentialDisabled` clears a `subscription_ends_at` that
    has passed. A future end date is kept.
  - Lazy catalog discovery and the stream handler's alternative-target check skip the
    excluded accounts. The quota collector polls only the active account for new
    activity (the one-time baseline poll stays and does not renew the active
    account's last use), and none at all after a halt. Polling the active account
    renews its last use at start and completion. While the active account is in a
    quota cooldown with no other switchable account and an Antigravity request
    arrived within 15 minutes, the collector rechecks it on its normal jittered
    schedule (refreshing an expired token through the manager's refresh path) so
    early resets are not missed. When the collector detects an early quota reset on
    an Antigravity account in single-account mode, it treats the reset as pool-wide
    (`ResetAntigravityQuotaPool`): lifting quota cooldowns and dropping stale
    weekly/5-hour hints (and cached collector windows) on all Antigravity accounts
    without polling inactive ones. An inactive account still marked as out of quota
    has its quota read once its last sample is 6 hours old
    (`quota_history_antigravity_recovery.go`), and is available again as soon as it
    has some left, not only at its weekly reset. This read does not wait for the
    active account to go idle, a deliberate exception to the isolation above.
  - A 403 TOS_VIOLATION or a revoked grant on any account, from a request or a token
    refresh, stops all Antigravity requests (503 `antigravity_halted`) until the proxy
    restarts.
- Quota history lives in `config/quota-history/` (root-owned, 35-day retention).
  `reset-grants.json` there holds each Claude account's banked resets (the
  `cedar_ember` block of `/api/oauth/usage`). The collector reads an account
  hourly (new grants appear at any time and can expire within days), and on the next
  tick after a reset claim (`POST …/reset_rate_limits`) passes through the management
  `api-call` endpoint; a failed read retries after 30 min.
  `GET /v8/management/quota/history` returns it per account as `reset_grants`
  (`stale` between a claim and the re-read). Delete the file to force a re-read.
  Env knobs: `QUOTA_HISTORY_DISABLE`, `QUOTA_HISTORY_DIR`,
  `QUOTA_HISTORY_POLL_INTERVAL` (default `10m`; `0` = header-only).
- **Weekly-reset routing behaviour** (earliest effective deadline first; chosen by
  simulation against the best possible schedule, see `rankAuthWeights`):
  - Every pick goes to the available account with the earliest effective deadline:
    its weekly reset, moved earlier for a 5-hour-limited account by the extra time
    its windows add to spending the rest of its week at the pool's 1-day average
    traffic. Under light traffic that is nothing (plain earliest reset first); under
    heavy traffic a limited account starts early enough to use its windows in time.
  - Within `WeeklyResetTieBand` (1 h) of the earliest deadline, limited accounts go
    first. Exact ties share by configured weight; unknown resets rank last. A passed
    reset counts as the next week's, with nothing used.
  - When the chosen account cools down (5-hour limit, 429), the next deadline serves
    until it is back.
  - The collector (`quota_history_routing.go`) measures every 10 min, from the last
    7 days of history: each account's weekly share of one full 5-hour window (median
    of windows that ended in the last 48 h; Anthropic changed the ratio on
    2026-11-03) and the pool's traffic over the last 24 h, converted to each
    account's %/h by plan size (Pro 1, Max 5, Ultra 10). `SetRoutingStats`.
  - Weekly and 5-hour usage come from the unified `7d`/`5h` headers and the
    collector's samples (`SetWeeklyQuotaHint`, `SetSessionQuotaHint`), newest wins.
    An account counts as limited until one of them has seen it without the 5-hour
    window. On startup, `StartQuotaHistory` republishes the hints of the last 7 d of
    samples and measures the stats before the server accepts connections.
  - `GET /v8/management/quota/history` returns each account's `routing` (deadline,
    session_limited, session_share, drain); the UI's Priority badge and forecast use it.
  - A cancelled subscription (`subscription_ends_at`) has a state
    (`subscription.go`, `SubscriptionStateAt`), returned as `subscription_state` with the
    credentials and in `routing`: `ending` until the end date, which caps the deadline;
    `grace` while the provider still serves it after that date, first in line; `ended`
    from the first 402/403 after the date, and at most 24 h after it. An ended account
    counts as disabled for every strategy (no requests, no deadline, not counted in
    cooldown errors) and the collector stops reading it, but its token is still
    refreshed. Clearing or moving the end date brings it back; enabling a disabled
    account does so only for Antigravity.
  - An exhausted account keeps its deadline on paper, but the proxy benches it after
    its first 429 until the weekly reset (cooldown taken from Anthropic's
    `7d-Reset`), so traffic goes elsewhere.
  - Cooldowns are kept in memory unless `routing.cooldown.save-cooldown-status:
    true`. After a restart, each exhausted account ranked first therefore costs one
    failed attempt before it's benched again (the request is retried on another
    account).
  - A manual reset (Claude banked reset, Codex manual reset) moves the reset time;
    the ranking corrects on the next response or poll, within ≤10 min.
  - A plan upgrade or claimed reset shows up as 5-hour or weekly usage that fell
    before its reset. On such a sample the collector re-reads the Claude plan and
    lifts the credential's cooldowns (`ResetQuota`). A Claude usage read or reset claim
    through the v8 `api-call` endpoint (the UI's refresh) polls that account on the
    next tick. `GET /v8/management/quota/history` lists each account's plan changes as
    `plans` (`[t, plan]`), and the UI forecast weighs earlier samples by the earlier
    plan, so an upgrade shows as a jump.
  - An unused general reset (a grant that clears `seven_day`) expiring before the
    account's week ends sets its deadline to that expiry (`general_reset.go`,
    `SetGeneralResetHint`), minus up to 1 h by weekly use, so of resets expiring
    together the account closest to its limit goes first. No 5-hour adjustment
    applies. Always on with this strategy; it outranks the Fable target and session
    affinity (same `never` exception). A used-up account falls back to its weekly
    reset until its reset is claimed; claiming stays manual (UI ⚡).
  - `routing.opus-session-reserve: true` enables the Claude Opus reserve with
    weekly-reset routing and session affinity. With the flag off the previous
    behavior is unchanged. A general reset can change the order of new Opus
    bindings while existing sessions stay on eligible accounts. Failover and
    the Fable target's protected capacity still apply. Within the eligible
    priority tier the router skips accounts with at most five weekly percentage
    points available to Opus when another has known headroom. Such an account
    still takes `left / (0.1 × hours left)` live sessions, rounded up, so its last
    points are used by the reset: always at least one, and no limit in the last two
    hours. A session is live for 15 minutes after its last Opus request. The hours
    are counted to the real weekly
    reset, earlier grant expiry, or subscription end. A ranking adjustment
    for traffic or a five-hour usage window does not change that deadline.
  - `routing.fable-reset-target: true` (off by default; `fable_reset_target.go`)
    adds a Fable target: among the candidates with a usable Fable reset
    (`reset-grants.json`, `SetFableResetHint`) and Fable left (`seven_day_fable`
    from the poller, `SetFableUsageHint`), the one whose weekly reset is last. A
    request whose model contains `fable` goes to it alone. Other models skip it
    once weekly used + (100 − Fable used)/2 ≥ 100, unless it is the only candidate.
    This outranks session affinity: a session bound to an account it keeps the
    request off is rebound (except with `session-affinity-rebind-on: never`, globally or for that
    model through `session-affinity-rebind-on-models`).
    Claude headers have no Fable window, so the collector polls Claude usage every
    interval even while header samples arrive.
    When its Fable is used up, the next account becomes the target and the UI's ⚡
    lights up; a claim through `api-call` clears the hint until the re-read.
    Chosen by simulation: it claims about two more resets per
    heavy week than plain weekly-reset routing.
- The Antigravity ACP User-Agent (`internal/misc/antigravity_acp.go`) pins the
  version and build changelist of the `agy` that T3 Code installs on baghdad
  (`/srv/work/.t3/tools/antigravity-acp/linux-x64/`, active release in
  `active.json`). Version: `<binary> --version`. Changelist: the binary's build
  stamp, `strings -n 6 <binary> | grep -o -m1 'google_src/files/[0-9]*' | cut -d/ -f3`.
  When T3 Code updates `agy`, bump both with a fixup to the ACP commit and its test.
  The default `host_path` there is the T3 Code build seen in captured agy traffic;
  bump it with the next capture.
- agy (since 1.5.26) generates images in a built-in `image-generator` subagent
  that calls `generate_image`. API-key agy runs that subagent on `gemini-3.8-flash`
  and asks for `gemini-3.1-flash-image`; native agy uses the account catalog's
  `tieredModelIds.flash[0]` and `imageGenerationModelIds[0]` (Nano Banana 3,
  `gemini-nano-banana-3`). The fork registers those API-key IDs (and the flash-lite
  fallbacks `gemini-3.1-flash-lite` and `gemini-3.1-flash-lite-preview`) on each
  account whose catalog has the entry, and the executor sends the catalog model
  (`helps/antigravity_acp_models.go`). The `generate_image` call carries no
  conversation, so it is accepted only within 15 minutes of the same client key's
  image-generator turn, and is sent as native `image_gen` named after that
  subagent's trajectory and tool step (`helps/antigravity_acp_image.go`).
  With `AGY_LLM_GATEWAY_URL` set, ACP agy (seen on 1.6.2) finds no image model in the
  gateway catalog and names a text model instead (`gemini-4-hydrogen-low`), so an
  accepted `generate_image` call goes to the account's image model whatever it asked for.
- Since v8.1.26 upstream publishes bare Gemini family IDs (`gemini-helium`,
  `gemini-4-neon`) next to each account's suffixed variants and resolves a request
  to the variant its `thinkingLevel` names (no level: high, then medium, xhigh, low,
  …). ACP turns use it as is; `TestAntigravityACPBareGeminiFamilyResolves` pins it
  (xhigh still goes out as numeric `100`). Upstream's own tests for it send non-ACP
  requests and are dropped.
- `GET /antigravity/v1beta/models` (mounted alongside `POST`/`GET
  /antigravity/v1beta/models/*action`) serves suffixed non-tiered Gemini variants.
  After a lazy restart, the gateway rebuilds missing variant names and labels from
  saved family levels. If no account catalog is available, it uses the allowed
  levels on the static fallback models. This keeps the same family ID and effort
  choices in `agy` without probing idle accounts or adding inference routes. Clients
  running `agy` 1.6.1+ in `gemini-api-key` mode set `AGY_LLM_GATEWAY_URL=<proxy>/antigravity`
  and `AGY_LLM_GATEWAY_API_KEY=<key>` so `agy` discovers live models (such as
  `gemini-helium`) and groups variants into `thought_level` options while keeping
  inference on `GOOGLE_GEMINI_BASE_URL`. Because `agy` 1.6.1 sends a numeric
  `thinkingBudget` fallback (`1024`/`4096`) without `thinkingLevel` for suffixed
  catalog models unknown to its built-in table, `SelectAntigravityACPCatalogModel`
  preserves the requested variant and applies its catalog `thinkingLevel` (numeric
  `100` for `xhigh`); `resolveACPUserAgent` also refuses to forward an incoming
  `auth_method=gateway` User-Agent upstream.
- `oauth.providers.antigravity.gzip-request-min-bytes` (upstream, since v8.1.13; unset
  or `-1` = off) gzips `generateContent`/`streamGenerateContent` bodies of at least that
  many bytes when that saves more than 1/16, and replays uncompressed on a 415. `0`
  works on ACP turns with the fork's agy User-Agent.
- To compare the fork's Antigravity traffic with native `agy`, run
  `fork/capture/capture.sh` on baghdad (passive: tcpdump plus an eBPF probe that
  logs TLS keys from the agy and proxy processes, so nothing sits in the path),
  then `fork/capture/export.py <dir>` to decrypt it into `requests.jsonl` and
  `hellos.jsonl`. Run a reference agy over OAuth (not through the proxy) at the
  same time. Captures hold prompts and redacted tokens; keep them out of git.
- Upstream's `sdk/cliproxy` tests `TestHandleAuthUpdates_SameRevisionWait…`,
  `TestEndToEndAuthFileReplacement…` and `TestServiceHeartbeatFailover…` are
  timing-sensitive and flake on unmodified upstream too; `verify.sh` runs every
  package and retries a failing one once.
- Since v8.0.56, upstream's `internal/api` test
  `TestServerResponsesWebsocketReauthorizesEachTurn` also flakes on unmodified
  upstream (about half of runs): its temp-dir cleanup races a request log that is
  still being written (`directory not empty`); the package retry covers it.
- Since v8.1.39, upstream's `sdk/api/handlers/openai` subtest
  `TestResponsesWebsocketLocalPrewarmAfterWSSwitchToPluginRoute/re-subscribes_upstream_disconnect_watcher…`
  flakes on unmodified upstream too (close code 1006 instead of 1009), mostly under load or
  low `GOMAXPROCS` (`-cpu=1,2,4` reproduces it); the package retry covers it.
- Since v8.1.42, upstream's `internal/runtime/executor` test
  `TestClaudeIssue9432_HeaderlessStreamingCommitsBeforeTerminalEvent` also flakes on unmodified
  upstream under load (`expected cc_prev_req=req_term_2, got ""`); the package retry covers it.
- v8.2.0 pins Codex client 0.180.0 in `TestModelOverrideHeadersFromEmbeddedModels` and
  `TestApplyModelHeaderOverridesFromModelConfig` while `models.json` still says 0.154.0, so both
  fail on unmodified upstream. The `test(codex): drop upstream tests …` commit deletes them; drop
  that commit once upstream's `models.json` has the version the tests expect.
- Many upstream tests sync small files to disk and give up after 5 s, and `TMPDIR` on baghdad is on
  the busy `/srv/work` disk. Put test temp files in memory and keep build files on disk:
  `mkdir -p /dev/shm/cpa-verify && GOTMPDIR=<dir on disk> TMPDIR=/dev/shm/cpa-verify fork/verify.sh . <tag>`.
  OAuth login tests in `internal/api/handlers/management` (`timed out waiting for oauth session`) then
  stop flaking, and `TestClaudeThreadCallerProfileSurvivesMissingCache` takes 1 s instead of minutes.
- Under heavy host load (another build running), upstream's timing tests can time out:
  `internal/watcher` (config-reload debounce; the fork doesn't touch the package) and
  `internal/api/handlers/management` (OAuth session and plugin config-reload waits).
  If one fails twice, rerun `verify.sh` when the host is idle.

## Scripts

| Script | Purpose |
|---|---|
| `fork/sync-upstream.sh <repo> [tag]` | Rebase the fork stack onto an upstream tag on `sync/<tag>`, then verify. |
| `fork/config-set.py <in> <out> <path>=<value>…` | Used by `upgrade.sh --set`: adds or changes scalar keys by dotted path and keeps the rest of the file byte for byte; refuses lists and anything that doesn't parse back to exactly the requested change. |
| `fork/verify.sh <repo> [base]` | The checks: backend gofmt, vet, tests, build; UI `bun run verify`. |
| `fork/build-release.sh [ui-repo]` | Build the image and UI from both `main` branches and smoke-test them. |
| `fork/upgrade.sh --image … [--ui …] [--set path=value]… [--check]` | Atomic production upgrade with automatic rollback. `--set` stages a `config.yaml` change that ships with the image, is checked through the management API and rolls back with it (not for secrets: values are logged). For rehearsals against a copy, set `PROD`, `CONTAINER`, `BASE` and `PUBLIC`. |
