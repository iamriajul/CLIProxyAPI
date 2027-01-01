# Fork decisions

Every behaviour this fork changes inside official CLIProxyAPI files, and the
command that proves each one still works.

The fork is a rebase queue: `main` is the upstream release tag we track, plus
one commit per change, with no merge commits. The commits hold the code; this
file holds the why and the proof.

After rebasing onto a new upstream release, run:

```bash
bash scripts/fork-verify.sh
```

That script parses this file directly, so there is no second copy to keep in
sync — edit a decision here and the runner picks it up. CI job
`fork-decisions` runs the same script on PRs and on `main`.

Changing an official file? Add a section here with a command that fails
without your change. A decision with no command is a decision nothing
protects. Changes confined to fork-owned files (no upstream counterpart, e.g.
`.github/workflows/docker-ghcr.yml`) cannot conflict on sync and need no
section.

## release-notes-cap
**Fork release notes cap the changelog at 300 entries**

Upstream's release job builds notes from the full tag range. A fork's first
tag has no ancestor tag, so the range becomes the entire repo history and
GitHub rejects the body (HTTP 422, 125000-character limit), which fails the
release and skips every build job. Capping keeps fork releases publishable;
later tags diff small and are unaffected.

```bash
grep -q 'head -n 300 "$changelog_entries_file"' .github/workflows/release.yaml
grep -q 'head -c 100000 "$changelog_notes_file"' .github/workflows/release.yaml
```

## retarget-skip-in-fork

**Upstream's main-to-dev retarget bot stays off in the fork**

The queue targets `main` by design and the fork has no `dev` branch, so the
bot's retarget call fails (`base 'dev' was not found`) and leaves a red check
on every PR. It runs only where `dev` exists.

```bash
grep -q "github.repository == 'router-for-me/CLIProxyAPI'" .github/workflows/auto-retarget-main-pr-to-dev.yml
```

## opencode-provider

**OpenCode Zen Go gateway provider (API-key auth, tri-route executor)**

Zen Go keys are subscription API keys pasted from the Zen console (no
OAuth): `POST /v8/management/opencode/import` validates against the live
gateway models endpoint and saves a type-opencode auth file. Models ride live
models.dev `opencode-go` sections refreshed every 3 hours (was: a static
oh-my-pi snapshot merged at build time — correct at integration, but already
drifting within days); the embedded catalog plus builtins stay as the offline
fallback.

The executor picks the gateway endpoint per request from the model's lane and
the caller's wire: a caller whose own wire the lane serves rides it
untranslated (Claude callers on /messages lanes through the embedded Claude
executor, Responses callers on /responses lanes); everyone else rides
/chat/completions, unless the gateway refuses chat for that lane, in which case
the request is translated to the lane's own wire and the reply translated back.
The lane data (`opencodeAnthropicRouteModels`, `opencodeResponsesRouteModels`,
`opencodeChatUnsupportedModels`, `opencodeResponsesOnlyPrefixes`) is generated
from models.dev npm hints plus gateway-verified pins in
`cmd/fetch_modelsdev_models`. Forced tool_choice is relaxed to "auto" on every
lane (the muse-spark lanes accept only "auto", so "none" there drops the tools),
and replayed reasoning is filtered per lane. Routing used to send every
non-native caller to chat and strip tool_choice on a fixed list of lanes; that
was right while the gateway served chat on every lane, but it now refuses chat
for the GPT, Grok, Muse and MiniMax M2.7 lanes, and forced tool_choice fails on
a set of lanes that follows each model's thinking default rather than a stable
list. The live probe behind every pin (2026-10-04, all lanes x all three wires)
is encoded in `TestOpencodeRoutesMatchLiveGateway`.

```bash
grep -q 'v8.POST("/opencode/import"' internal/api/server_management_v8.go
go test ./internal/auth/opencode/...
go test ./internal/runtime/executor/ -run 'TestOpencode|TestSmoke'
go test ./internal/registry/ -run 'TestGetOpencodeModelsCoverGatewayLanes|TestOpencodeRoutes|TestOpencodeRouteHelpers'
go test ./cmd/fetch_modelsdev_models/ -run 'TestOpencode|TestRenderOpencodeRoutes'
```

## zai-oauth

**Z.AI GLM Coding Plan OAuth (browser code + provisioned durable key)**

Z.AI allowlists only the zcode:// native-scheme callback, so login is
authorize-in-browser plus paste-back through the generic oauth-callback
endpoint (same UX as the xAI manual flow). The token exchange yields a
durable id.secret key stored as the credential. GLM lanes ride Anthropic by
default with glm-5.3-flash on the OpenAI coding lane; lane windows and
capabilities are discovered from Z.AI's own plan-scoped catalog (see
zai-direct-discovery); the key is sent
verbatim on every path (Z.AI rejects Bearer, which the shared Claude
delegation would otherwise stamp — so the Anthropic lanes run natively, not
delegated). Dashboard keys paste via POST /v8/management/zai/import
(validated with a minimal coding-lane completion, same key shape, identical
routing and quota). No refresh: minted keys are durable.

```bash
grep -q 'h.RequestZaiToken(c)' internal/api/handlers/management/auth_files_v8.go
grep -q 'v8.POST("/zai/import"' internal/api/server_management_v8.go
go test ./internal/auth/zai/...
go test ./internal/runtime/executor/ -run 'TestZai'
go test ./internal/registry/ -run 'TestGetZaiModelsCoverCodingPlan|TestZaiLiveModelsCoverCodingPlan'
```

## zai-direct-discovery

**Z.AI plan lanes are discovered from Z.AI itself, not from models.dev**

Z.AI publishes a plan-scoped catalog at `GET /api/v1/models` on the origin of
whatever `base_url` the credential records. The response is the Codex client
model catalog format, so the field names are the Codex field names and the
semantics follow `internal/client/codex/models/models.go`. Z.AI's own client
sends `?client_version`, but the response does not vary with it, so the bare
path is requested rather than guessing a value for a parameter that changes
nothing.

Discovery authenticates with `Authorization: Bearer <key>`, which this endpoint
accepts. That is the opposite of the inference and quota lanes, which send the
plan key verbatim because those endpoints reject the Bearer prefix. The two
are kept independent on purpose: a proxy or gateway that silently re-authenticates
one path will not silently re-authenticate the other, and a valid-credential
fault therefore surfaces as a discovery failure rather than as a lane that
quietly stops working.

The converter is pinned against a response captured verbatim from a live
Coding Plan key (`zaiLiveModelsCapturedPayload`), so every field decision below
is anchored to bytes the provider actually returned rather than to an
abbreviated reading of them.

Discovery is **per credential**, not per provider: the catalog is scoped to
the plan the key is on, so two credentials on one deployment may legitimately
serve different lanes and a single global overlay would be wrong for at least
one of them. Entries are keyed by auth ID plus a digest of the key, so a
re-minted key never inherits the previous key's lanes and the store never holds
a credential. Precedence at registration is: lanes discovered for **this**
credential, then the embedded models.dev `zai-coding-plan` snapshot plus
builtins, then the builtins alone. A credential with no live result — never
discovered, currently failing, or refreshing with a rejected key — reads the
offline catalog, so a discovery fault degrades the lane instead of emptying
it.

**HTTP 200 is not success.** Z.AI answers a bad key with HTTP 200 and an
error body. Two shapes were observed on this endpoint:
`{"code":401,"msg":"token expired or incorrect","success":false}` and
`{"code":1000,"msg":"Authentication Failed","success":false}` — the second is
Z.AI's own code, not an HTTP status, and it is what the endpoint really
returns for a bad key. Error detection therefore inspects the payload, never
the status, and a payload that decodes to no usable models is refused outright:
accepting it would unregister the lane. A missing credential never reaches the
network: there is nothing to ask, and "no lanes" must not be mistaken for an
empty plan. A rejected credential (401, 403, or Z.AI's 1000) backs off for 15
minutes so a re-registration is not a request to be told the same key is bad; a
transport or payload fault backs off for one minute, because backing a
transient fault off as if the key were bad would hide a plan change for a
quarter of an hour. Discovered lanes are reused for an hour.

Discovery runs **after** registration, not before: a credential registering
for the first time has nothing cached, so asking first would always answer
from the offline snapshot. Registering publishes the snapshot immediately and
a changed live set then triggers a re-registration that supersedes it. The
call is synchronous, unlike the Antigravity capability probe — that probe is
best-effort enrichment of a list that is already correct, whereas a stale lane
list is the defect being fixed.

Two decisions in the converter are load-bearing:

`effective_context_window_percent` **is** honored. `context_window` is the
ceiling Z.AI enforces; the percentage is the share of it a client may actually
use. Every captured lane declares 95, so the flagship 1 MiB window is
advertised as ~996k and `glm-5-turbo`'s 204800 as ~194k. Advertising the raw
maximum would let a client fill the context right up to the point the upstream
starts truncating. The raw `max_context_window` is kept in `MaxContextLength`
so a client catalog can still report the full window. An absent or out-of-range
percentage leaves the window untouched rather than guessing a ratio the
provider did not state.

An empty `supported_reasoning_levels` list is **preserved as empty**, never
back-filled with a guessed low/medium/high ladder: publishing a level the
model rejects is a request-time failure, and the captured `glm-5-turbo` entry
is exactly this case — it carries `supports_reasoning_summaries: true` with an
empty ladder, so the provider says the model reasons and publishes no levels
for it. Reasoning capability itself comes from the catalog's two explicit
booleans (`supports_reasoning_summaries`, and `supports_parallel_tool_calls`
as the fallback Z.AI's stated invariant provides), never from the length of
the level list — a model can reason with no ladder, and a non-reasoning model
publishes none either. The `Thinking` struct stays non-nil for a reasoning
lane because that is what keeps `internal/thinking` forwarding reasoning
configuration: `ValidateConfig` guards its level-membership check on
`len(support.Levels) > 0`, and `clampBudget` returns the value unchanged when
no budget range is declared, so an empty ladder is inert in both directions.

The Codex catalog format publishes no per-model output limit, and its
`truncation_policy` is byte-identical across every captured lane
(`{"limit": 10000, "mode": "bytes"}`) — a fixed compaction threshold, not a
completion bound. A discovered lane therefore carries **no** output limit
rather than one invented from the plan's known ceiling. Clients read "unknown"
instead of a number Z.AI never declared. `output_modalities` is likewise absent
from the response, so output modalities fall back to the codec's text-only
default.

models.dev remains the source for the embedded offline snapshot and for
custom-provider capability inheritance; only its runtime live overlay stops
carrying the Z.AI section.

The exact-7 test became two tests. `TestGetZaiModelsCoverCodingPlan` keeps the
offline contract: the snapshot's plan lanes, no pay-per-token lane, and the
builtins still routable with the catalog section wiped. It no longer counts,
because the offline snapshot's count is a property of the checked-in file that
the regen CLI owns.
`TestZaiLiveModelsCoverCodingPlan` pins the live contract against the captured
payload: the exact lane set that plan served, plus the effective context
window, the declared ladder, the preserved empty ladder, and the modalities. A
live lane count is a property of the plan that served the request, not of this
repo, so demanding a fixed number there would be wrong for every plan but one —
what must not drift silently is the *published* data, and that stays pinned to a
real response.

```bash
grep -q 'zaiLiveModelsPath = "/api/v1/models"' sdk/cliproxy/zai_live_models.go
grep -q 'GetZaiModelsForCredential(a.ID' sdk/cliproxy/service_models.go
go test ./internal/registry/ -run 'TestZaiLiveModels|TestGetZaiModelsCoverCodingPlan'
go test ./sdk/cliproxy/ -run 'TestZai'
```

## zai-key-import

**Z.AI dashboard keys import without the browser flow**

Same plan, second credential type: `POST /v8/management/zai/import`
validates the pasted key with a minimal coding-lane completion and saves a
type-zai file carrying the identical key shape, so routing, executors, and
quota behave exactly like OAuth-provisioned files. The OAuth page card links
the dashboard key page directly.

```bash
grep -q 'v8.POST("/zai/import"' internal/api/server_management_v8.go
go test ./internal/auth/zai/ -run TestValidateKey
```

## modelsdev-catalog

**OpenCode Go model data rides live models.dev sections; Z.AI reads Z.AI's own
catalog instead**

`internal/registry/modelsdev*.go` fetches `https://models.dev/api.json`
every 3 hours, indexes the whole catalog by base URL for custom providers, and
overlays the live `opencode-go` section over the embedded catalog plus builtins.
New upstream gateway lanes appear with no repo work;
`go run ./cmd/fetch_modelsdev_models` refreshes the offline snapshots. Runs
under Home mode, skipped by `--local-model`.

The Z.AI section is no longer a runtime live overlay. That lane discovers its
plan-scoped roster from Z.AI itself (see zai-direct-discovery), so a
third-party section must not be able to overwrite it. The section is still
parsed for two things: `go run ./cmd/fetch_modelsdev_models` refreshes the
embedded Z.AI offline snapshot from it, and the custom-provider index covers
every provider models.dev publishes — Z.AI's coding-plan base URL included — for
an operator who points a custom provider at that endpoint instead of importing
a Z.AI credential. Exactly two providers are ever parsed: a payload carrying
neither is an error, so a shape change cannot silently yield empty sections.

Freshness is operator-visible: `GET /v8/management/modelsdev/status` reports
live/fallback source, counts, fetch time, and the latest error for
**opencode-go only**; `POST /v8/management/modelsdev/refresh` triggers one
models.dev fetch outside the ticker. The TUI dashboard renders the single row in
a Model Catalog card (best-effort: old servers without the endpoint render
nothing).

The payload deliberately lists one provider. opencode-go is the only lane whose
models come from the models.dev catalogue; Z.AI is discovered from Z.AI's own
plan-scoped endpoint, and claude, antigravity, gemini, kimi, meta and xai each
serve from their own source with no catalogue dependency to report. Listing a
provider that does not use models.dev would put a row in a models.dev freshness
surface for a dependency that does not exist — and Z.AI's row could not even be
compared like-for-like, since it is per-credential rather than one catalogue
section. A Z.AI discovery fault surfaces as a degraded lane, not as a
freshness row.

Upstream's catalog-sources switchboard removed the `cmd/server` helper that
used to start the ticker, so the ticker now starts from `Service.Run` next to
`StartModelCatalogUpdaters`, gated by `ModelsDevRefreshEnabled` (same policy:
skipped under `--local-model`, runs under Home mode). It lives in `Run`
rather than in `startModelCatalogUpdaters` so unit tests exercising that
helper never perform a live catalog fetch.

```bash
go test ./internal/registry/ -run 'TestConvertModelsDevCatalog|TestModelsDevLive|TestTryRefreshModelsDev|TestGetOpencodeModelsCoverGatewayLanes|TestGetModelsDevStatus'
go test ./internal/registry/ -run 'TestGetZaiModelsCoverCodingPlan'
go test ./cmd/fetch_modelsdev_models/
go test ./internal/registry/ -run 'TestModelsDevRefreshEnabledHonorsLocalMode'
grep -q "s.startModelCatalogUpdaters(ctx)" sdk/cliproxy/service_lifecycle.go
grep -q "StartModelsDevUpdater(ctx)" sdk/cliproxy/service_lifecycle.go
go test ./internal/api/handlers/management/ -run TestGetModelsDevStatus_Shape
go test ./internal/tui/ -run 'TestCatalogAge|TestRenderCatalogSectionStates'
! grep -rq 'ZaiLiveModelsStatus' internal/api/handlers/management/
```

## litellm-discovery

**LiteLLM rich-client discovery endpoints (Oh My Pi gateway use)**

`GET /model_group/info`, `/v2/model/info`, `/model/info` and `/v1/model/info`
serve the live registry as LiteLLM-shaped rich entries (`model_group`,
`litellm_params`, `model_info` with `max_input_tokens`,
`max_output_tokens`, `supports_vision/reasoning/function_calling`,
`supported_openai_params`, task `mode`) so OMP `discovery.type: litellm`
gateways learn CPA context windows and capabilities instead of falling back
to bare `/v1/models` ids. Only native `openai` lanes report provider
`openai` (Responses route); every translated lane reports its own provider
and stays on chat completions. Same Bearer auth as `/v1/*`.

```bash
grep -q "model_group/info" internal/api/server_routes.go
grep -q "handleLiteLLMModelInfo" internal/api/server_litellm.go
go test ./internal/api/ -run 'TestLiteLLMDiscovery'
```

## claude-auto-mode-classifier

**Anthropic auto-mode server-side classifier review survives the proxy**

Claude Code's auto mode asks Anthropic's server to review an action as part
of the session's own model requests. That travels as the `safeguards` request
field plus the `dangerous-tool-use` beta, and the verdict returns as
`safeguard_results` on `message_delta`. A gateway that breaks either half
makes the client fall back to its own billable classifier requests — the
notice in <https://code.claude.com/docs/en/auto-mode-classifier-billing> and
the failure behind router-for-me/CLIProxyAPI#6015.

Anthropic upstreams pass both halves through untouched. The fork closes one
gap: `safeguards` is stripped for non-Anthropic Claude-compatible upstreams
(Kimi, custom gateways), which reject unknown top-level fields and would turn
every auxiliary request into a hard 400; it is kept for Anthropic, where
dropping it would silently disable the review the request asks for. The
gateway hint headers are upstream's: since v8.1.15 upstream forwards a
confirmed caller's `X-Claude-Code-Request-Class` and keeps
`X-Claude-Code-Prompt-Id` in step with the billing `cc_prompt_id` it writes.
The fork added `X-Claude-Code-Prompt-Id` to the hint list until upstream took
it over in v8.1.15; the fork tests now pin upstream's contract (a confirmed
class survives, a spoofed one never reaches Anthropic).

Unaffected by design: a Codex or Gemini harness sends Responses/Gemini wire
format, whose translator rebuilds the body from modeled fields, so there is
no `safeguards` to carry and no server-side review to request.

```bash
grep -q 'stripAnthropicOnlyClassifierFields' internal/runtime/executor/claude_executor_request.go
go test ./internal/runtime/executor/ -run 'TestClaudeExecutor_AutoModeClassifier'
```

## last-request-stats-endpoint
**Last-request stats endpoint (`GET /v1/last-request-stats`) for GUI polling**
`internal/tps` subscribes to the usage record bus (the same registration shape
as the usage queue plugin) and keeps the most recent generation per model.
`GET /v1/last-request-stats[?model=<id>]` serves that on the v1 group. TPS is
output tokens per second of the whole request. It used to exclude TTFT, which
was the right decode rate when TTFT was the first generated token. The value
recorded is the first response byte. On a buffered body that byte arrives as
the response finishes, and dividing by the remainder reported 2.1e6 tok/s for
a 28 tok/s request and 886 for one whose end-to-end rate was 10. CPA Manager
Plus divides by total latency for the same reason. `generation_ms` stays on
the body so a client can still show the tail. Only successful generating
requests are recorded, so
every number shown describes tokens that were actually produced. A record that
arrives out of order (older than what is stored) never regresses the reported
request, which a single slot per model would otherwise do. The read path makes
no upstream calls, so a client UI can poll it on an interval (e.g. 30s) while
visible. Deliberately minimal: the body is one flat object with no nesting, and
there is no in-body empty state — a model that has not run, or an idle session,
is a 404 with the standard error envelope, so a client has exactly two states
(200 with the object, or 404) and never has to interpret a null or a zero-filled
record. An unmatched model never falls back to another model's reading. No
aggregation parameters: the endpoint answers one request, and a rolling average
is a later, additive change driven by an actual UI need. Machine contract:
api/v1-last-request-stats.schema.json, enforced by
TestLastRequestStatsSchemaParity.

The route shipped as `/v1/last-request-tps` in v8.0.901 and was renamed to
`/v1/last-request-stats` in v8.0.902: the body already reported token counts and
timings, not only throughput, so the old name undersold it. The body and every
field are byte-identical across the rename. The old path is deliberately NOT
served — the rename landed within hours of the tag and no client had adopted the
name, so there is no compatibility shim to carry.

```bash
grep -q '"/last-request-stats"' internal/api/server_routes.go
! grep -rq '"/last-request-tps"' internal/api/server_routes.go
go test ./internal/tps/
go test ./internal/api/ -run 'TestHandleLastRequestStats|TestLastRequestStatsSchemaParity'
```

## session-route-endpoint
**Session route endpoint (`GET /v1/session-route`) names the account serving a session**

A client running agents through the proxy (Paseo) shows which account serves
an agent's session and notices when the router moves it. The usage record
already carries the canonical session id and the serving credential, but the
only read of it, the management usage queue, pops records and would take them
from dashboards; `/v1/quota` lists accounts without saying which serves whom.
`internal/sessionroute` subscribes to the usage record bus (the same shape as
`internal/tps`) and keeps, per session, the current credential and its last 8
switches, each with a cause: a 429 in the session or a quota-exceeded account
is `quota`, a cooling account is `cooldown`, another failure is `error`, and a
move with no observed cause is `rebind`. The server wires the auth manager in
as the state lookup, because a session often leaves an account that a
different session cooled down. Memory is bounded at 4096 sessions and expires
a session idle for an hour. Labels reuse the `/v1/quota` masking, never auth
ids or emails. The lookup takes the canonical id (`claude:<id>`,
`codex:<id>`, `affinity:<id>`) exactly, since the prefix is how the router
keeps client families apart. Machine contract:
api/v1-session-route.schema.json, enforced by TestSessionRouteSchemaParity.

Both this endpoint and `/v1/quota` report `cooldown_until` on a cooling account
whose recovery time is known (the same recovery time `in_cooldown` is computed
from), so a client can say until when an account is blocked; Paseo uses it to
pause cache warm-up with an end time. It is omitted while the account is healthy
or the end is unknown. `in_cooldown` follows the scheduler's availability
rule, including upstream's v8.1.8 rule that an orphaned `Unavailable` flag (an
active account with no error and no timer behind it) does not block: the
router serves that account, so reporting it as cooling would be false.

```bash
grep -q '"/session-route"' internal/api/server_routes.go
grep -q 'sessionroute.Default().SetAuthState' internal/api/server.go
go test ./internal/sessionroute/
go test ./internal/api/ -run 'TestSessionRoute'
grep -q 'CooldownUntil: cooldownUntil(inCooldown, recoverAt)' internal/api/server_session_route.go
grep -q 'IsOrphanedAuthUnavailable(auth, now)' internal/api/server_quota.go
go test ./internal/api/ -run 'TestHandleInferenceQuota_CooldownFlag'
```

## quota-retry-after

**Proxy-built errors end with `RETRY_AFTER:<UTC>` when recovery is known**

Clients (Paseo) parse one machine-readable instant out of a quota or cooldown
error instead of guessing from provider-specific prose. The contract —
format, pool scope, and which bodies carry it — lives in
[harness-quota-retry-after.md](harness-quota-retry-after.md). Upstream's own
` (reset after <delay>)` text on Claude cooldowns is kept; the suffix goes
after it. Direct responses (also when
upstream's `cooldown-status-code` rebuilds one, since v8.1.30), raw executor
errors, and the Claude body of a
pool-cooldown terminal 429 stay verbatim, as upstream pins (the last since
v8.0.72; its `Retry-After` header still carries the pool's recovery).
A 502/503 given up while a credential the request has not tried is usable
carries no instant at all: upstream (v8.1.15) suppresses that single-credential
backoff, and the fork does not stamp the last attempt's own hint over it.
Since v8.1.40 upstream pins the message inside a pool-cooldown terminal 429, so
`Error()` keeps it and the suffix is added where the response is written
(`ClientErrorText` for the stream writers that build a body from text alone);
until then the error text itself carried it. The same release moves a terminal
429's `resets_at`, `resets_in_seconds` and `Retry-After` to the pool's earliest recovery, also on a pinned WebSocket
turn. When that instant differs from one the fork stamped earlier, the pool's
wins in the text too, so one error never names two instants.

```bash
go test ./sdk/cliproxy/auth/ -run 'TestManager_SingleCredentialKeepsUpstreamRecovery|TestReconcilePoolCooldownTerminalErrorMovesRetryAfterText|RetryAfter|PoolEarliest|TestExecuteStreamOverload502SuppressesRetryAfterWhenHealthyAlternativeUntried'
go test ./sdk/api/handlers/ -run 'RetryAfter|TestWriteErrorResponse_ConfigurableCooldownStatusCode'
go test ./sdk/api/handlers/openai/ -run 'TestPoolCooldownResponseEndsWithRetryAfter'
go test ./sdk/api/handlers/claude/ -run 'TestClaudeCooldown|TestWriteClaudeErrorResponse_IncludesRetryAfter|TestClaudeLastCredential429AppendsPoolResetTime'
go test ./internal/runtime/executor/ -run 'TestXAIExecutorExecuteReturnsTerminalStreamFailures'
```

## audio-transcriptions-endpoint

**OpenAI-compatible speech to text (`POST /v1/audio/transcriptions`)**

Clients send a recording as `multipart/form-data` (`file`, `model`) and get
`{"text": ...}` back from the accounts the proxy already holds. `model` picks
the route, as on every other endpoint:

- `chatgpt-transcribe` is a built-in Codex model, so it is listed in
  `/v1/models` only while a ChatGPT sign-in is connected. The Codex executor
  sends the file alone (the dictation route takes no other field) to
  `<base>/transcribe`, beside `<base>/codex`, with the sign-in's own access
  token and account id and the headers it sends on its other direct calls. The
  answer is read up to 64 KB and mapped to `{"text"}`; `asset_*` fields are
  dropped. The model is refused on every other route, and hidden from the
  Codex client's model picker, because it cannot chat.
- A model an `openai-compatibility` provider lists goes to
  `<base-url>/audio/transcriptions` with the multipart body unchanged (only a
  model alias is rewritten), and the upstream JSON is returned as it is.

Both executors answer through the auth manager, so account selection,
rotation, a 401 refresh, a 429 cooldown with `Retry-After`, and the
per-account proxy work as for any request of that provider; upstream 5xx
becomes 502. The handler refuses a missing `file` or `model`, a type outside
wav, mp3, m4a/mp4, webm and ogg (400), and a file over 25 MB (413) before
anything leaves. The recording is handled as bytes and never decoded as text,
which is also why payload rules do not run on this route: its body is the
client's recording, not a JSON business payload. Request logs, the error-only
log and the upstream request log record the file's type and size in place of
the audio, and the transcript's size in place of the text. Usage counts one
request per account; seconds of audio are not recorded, because the usage
record has no field for them.

```bash
grep -q '"/audio/transcriptions", openaiHandlers.AudioTranscriptions' internal/api/server_routes.go
grep -q 'helps.IsTranscriptionRequest(opts)' internal/runtime/executor/codex_executor_execute.go
grep -q 'helps.IsTranscriptionRequest(opts)' internal/runtime/executor/openai_compat_executor.go
grep -q 'codexTranscribeModelInfo()' internal/registry/model_definitions.go
grep -q 'registry.CodexTranscribeModelID:' internal/client/codex/models/models.go
grep -q 'helps.TranscriptionSourceFormat' sdk/api/handlers/model_execution.go
go test ./internal/api/ -run 'TestAudioTranscriptions'
go test ./internal/runtime/executor/helps/ -run 'TestParseTranscriptionUpload|TestBuildChatGPTTranscribeBody'
```

## codex-video-media

**Astra video reads: client execution, original audio, longer clips, stated coverage**

Covers upstream issues #9161, #9142 and #9170, all open when this was written
(v8.1.36). Drop the matching part when upstream ships its own.

- Client-executed `video_read` is translated for the ChatGPT Codex backend as
  two functions with reserved names. The names alone identify a call on the way
  back, so no transport keeps state and there is one hook each way: the audio
  normalizer for requests, `RestoreCodexMultiAgentV2Response` for responses.
  Upstream's hosted matcher rejected these requests, and its test pins that, so
  the handler checks for client execution before calling it.
- Hosted reads return the original audio, follow `next_cursor`, take their
  limits from `multimedia.codex-video-limits`, and report `coverage`. `Remote`
  gained `Read` beside upstream's `View`, whose signature its tests pin; `Run`
  uses `Read` when the viewer has it.
- The WebSocket transcript helpers in `sdk/api/handlers/openai` list the native
  video call and output types beside `function_call`. A new switch on tool call
  types there needs them too.
- `upstream.codex.audio-rejection-fallback` is opt-in because it changes what
  the model sees.

The media shapes were checked against the live backend on 2026-12-23: images and
WAV audio are accepted both inside a `function_call_output` and in a user
message after it.

```bash
go test ./internal/codexvideo -count=1
go test ./internal/runtime/executor -run 'TestCodexClientVideoRead|TestCodexVideoAudioFollowsTheCatalog' -count=1
go test ./internal/api -run TestVideoStreamingAndClientExecution -count=1
go test ./internal/config -run 'TestCodexVideoLimits|TestCodexAudioRejectionFallbackPath' -count=1
go test ./sdk/cliproxy/auth -run 'TestCodexAudioRejectionFallback|TestOmitEarlierAudio|ExecuteStream|Bootstrap' -count=1
go test ./sdk/api/handlers/openai -count=1
```

## sign-in-without-localhost

**Codex, Claude and Antigravity sign in without a localhost page, on request**

A person who runs the server on another machine meets a dead localhost page at the
end of these logins. `flow=device` (Codex) and `flow=oauth-code-manual` (Claude,
Antigravity) avoid it; without `flow` the default login is unchanged. Requests,
answers and error codes are in
[management-api-v8.md](management-api-v8.md#sign-in-without-a-localhost-page).

- **Codex** follows the official CLI's device login. The command line already had it,
  so it is split into a start and a completion that both hosts call. Upstream #8532
  proposes the same split and request; take theirs when it lands and keep the outcome
  codes.
- **Claude and Antigravity** return to the provider's hosted code page, the address
  that the official CLIs use without a local browser. Google refuses the device grant
  for both Antigravity clients.
- **Antigravity's code page uses the unified Google client.** Official
  CLI 1.6.3 does so when no local browser can call back (`agy login --no-browser` prints
  the address). The credential stores `oauth_client`, so refreshes use the same client.
- The callback file holds the code. It is written only while the session is pending and
  removed when the session ends, and access logs leave out the query of the retired v0
  session addresses as they do on v8, because an old client can still send a code there.
- Error codes exist only on sessions started with `flow`, so older clients read the
  answers they know.
- Sign in with ChatGPT is not offered as a first login: OpenAI accepts only a loopback
  return address for a dynamically registered client and has no device login for it.

```bash
grep -q 'requestedOAuthFlow(c, oauthFlowDevice)' internal/api/handlers/management/auth_files_provider_oauth.go
test "$(grep -c 'requestedOAuthFlow(c, oauthFlowManualCode)' internal/api/handlers/management/auth_files_provider_oauth.go)" = 2
go test ./internal/api/handlers/management/ -run 'TestCodexDeviceLogin|TestManualCodeLogin|TestOAuthFlow|TestDefaultBrowserFlow|TestFlowsRenew'
go test ./sdk/auth/ -run 'TestBuildAuthRecord'
go test ./internal/logging/ -run 'TestGinLogrusLoggerRedactsManagementOAuthQueries'
```

## claude-long-lived-token

**Long-lived Claude tokens (`claude setup-token`) import as credentials**

Upstream's executor accepts such a token but offers no way to add one. The import
checks it against the profile endpoint: a valid token is authenticated and then
refused for its missing `user:profile` scope, which costs no quota. The credential is
marked `setup_token`, the marker the executor already reads. It has no refresh grant,
so the refresh loop and forced refresh leave it alone (upstream ran an empty refresh
and reported the renewal as verified), and the live quota request, which its scope
cannot make, is skipped.

```bash
grep -q 'h.ImportClaudeToken(c)' internal/api/handlers/management/auth_files_v8.go
grep -q 'IsClaudeSetupToken(auth)' sdk/cliproxy/auth/conductor_refresh.go
go test ./internal/api/handlers/management/ -run 'TestImportClaudeToken'
go test ./sdk/cliproxy/auth/ -run 'ClaudeSetupToken'
go test ./internal/quota/ -run 'TestClaudeFetchSkipsLongLivedToken'
```

## claude-login-end-date

**A Claude account tells when its login ends (`refresh_token_expires_at`)**

A Claude login ends about four weeks after the sign-in, and a refresh does not extend
it, so an account stopped without a warning. Fields and rules are in
[management-api-v8.md](management-api-v8.md#when-a-claude-login-ends). Upstream #7077
proposed the same field and was closed without a merge; take upstream's when it lands.

- `refresh_token_expires_in` has not been seen in a real answer here. The official CLI
  contains the name. Without it nothing changes, and a malformed value never fails a
  refresh, because the answer already replaced the single-use refresh token.
- The date belongs to one login. It is a token field in `IsAuthTokenPayloadKey`, so a new
  sign-in never inherits the old date.
- A long-lived token's end is its stored `expired`. Anthropic does not tell it, and one
  year from the import would be a guess, so it is absent unless the importer gave it.

```bash
go test ./internal/auth/claude/ -run 'TestLoginEnd' -count=1
go test ./sdk/auth/ -run 'TestClaudeLoginEnd' -count=1
go test ./sdk/cliproxy/auth/ -run 'TestMergeExistingAuthMetadataDropsTheOldLoginEnd' -count=1
go test ./internal/api/handlers/management/ -run 'TestClaudeLoginEnd|TestImportClaudeToken' -count=1
```

## global-proxy-gaps

**The global proxy (`requests.proxy-url`) skips private search hosts, is in use when its change is answered, and can be passed by at a sign-in**

- Web search: a self-hosted search endpoint on a private network cannot be reached
  through an outside proxy, so the global proxy does not carry loopback, private and
  link-local addresses, names without a dot, and `.local`, `.localhost` and `.internal`.
  DNS is not asked. `web-search.proxy-url` still carries every host, and accepts
  `direct`. A value that cannot be used fails the search; it used to go out directly.
  A redirect from a public host to a private one is refused under every proxy setting:
  without the global proxy, a public service could reach the inside through it.
- `PUT`, `PATCH` and `DELETE /v8/management/config/requests/proxy-url` answer once the
  running service uses the value, because clients send their next request right after the
  answer. Until upstream v8.2.0 this was on `/v0/management/proxy-url`, where clients set
  the proxy; upstream then removed the built-in v0 routes.
  Saved but not in use is `500` with `saved_not_applied`, also when applying takes
  longer than 20 seconds; it then goes on and may still finish. A failed save leaves the
  running value alone. A value that is no proxy
  setting is `400` and is not saved, because the service ignores it and connects
  directly. Every other write, including one of the whole `/config` or `/config.yaml`,
  still answers after the save.
- `applySavedConfig` compares the hash of the file with the hash of the config in full
  use, because a reload has many early exits and returns no result. A new exit upstream
  needs nothing here, but `applyConfigRuntime` must record the hash as its last step.
- A sign-in accepts `proxy_url: direct` or `none`. Upstream's check reuses the rule for
  one request's proxy, which must be a concrete address; no reason is recorded.

```bash
go test ./internal/websearch/ -run 'TestSearXNGProxy|TestSearchRedirects|TestOtherSearchProviders|TestUnusableProxy|TestIsPrivateHost' -count=1
go test ./sdk/api/handlers/ -run 'TestWebSearchConfigKeepsTheGlobalProxyApart' -count=1
go test ./internal/api/handlers/management/ -run 'TestProxyURL|TestASignInCanBeDirect|TestStartOAuthV8Direct|TestImportClaudeTokenDirect' -count=1
go test ./sdk/cliproxy/ -run 'TestProxyURLAnswerFollowsTheRunningService' -count=1
```

## session-affinity-persistence

**Session bindings survive a restart (`routing.session-affinity-persistence`, off by default)**

Upstream keeps bindings in memory, so every restart binds running sessions
again, often to another account, which then rebuilds their prompt cache. On
2026-12-23 three restarts rewrote about 4.8 million cached tokens. Upstream
closed two pull requests for this (#6775 over repository rules, #6875) and
offers a plugin hook instead, which covers only sessions with an explicit ID.
Drop this when upstream stores bindings itself.

- Both kinds of binding are stored: sessions with an ID (`SessionCache`) and
  conversations matched by their history (`MerklePrefixMatcher`). A new field on
  `sessionBinding`, `sessionEntry` or `lcpGroup` upstream must be added to the
  snapshot types.
- With the setting on, all accounts register their models before the server
  accepts requests (at most 10 seconds). Upstream registers logged-in accounts
  behind the open port, so a session that returned first moved for good.
- `Shutdown` saves before it stops the core manager, because that clears the
  bindings. Nothing is saved before a restore, so a failed start keeps the file.
- If that limit passes, sessions of accounts that are still unregistered stay
  bound for a minute. Registration comes from the model registry, not from the
  candidate list: that list also omits exhausted accounts, whose sessions must move.
- Bindings of accounts that are missing or disabled at the start are dropped.
- Postgres storage clears the auth directory at the start, so it never restores.
- The file must not end in `.json`: the auth directory reads those as accounts.

```bash
go test ./sdk/cliproxy/session -run 'Restore' -count=1
go test ./sdk/cliproxy/auth -run 'SessionBindings|Restore|BindingIsKept|BindingLeaves|SnapshotCovers' -count=1
go test ./sdk/cliproxy -run 'SessionAffinityP|AccountsAreRegistered|FailedStart|BindingsOfRemoved|SlowAccounts|RunRestores' -count=1
```

## fork-management-on-v8

**The management operations this fork adds are served on `/v8/management` only**

Upstream v8.2.0 removed its built-in `/v0/management` routes, and the fork follows. Key
imports, the Z.AI sign-in and the models.dev status were on v0 alone until then, while
the fork's panel already asked for them on v8. The old paths answer `404` and stay
reserved, so a plugin cannot receive a key that an old client still sends there.

The Z.AI sign-in honors what the v8 endpoint accepts: `proxy_url` for this login, and
`name` or `auth_index` to sign in to an existing credential again.

```bash
go test ./internal/api/ -run 'TestForkManagementRoutesAreOnV8' -count=1
go test ./internal/api/handlers/management/ -run 'TestZaiOAuthV8' -count=1
```
