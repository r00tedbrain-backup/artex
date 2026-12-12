# Codex local ChatGPT · Daybreak Blue

Codex is a separate **main LLM profile** for conversations, agent bindings and
tasks. It is not a delegate-only review tool. Existing Kimi/API profiles and the
independent Connect ChatGPT feature remain unchanged; adding Codex does not
activate it.

## Requirements

- Official **Codex CLI 0.169.0**, already installed on the operator's host.
  The companion and client reject other versions because experimental protocol
  and execution-boundary behavior are version-specific.
- A private, dedicated `CODEX_HOME`, signed in through official `codex login`
  with the ChatGPT account approved for personal Daybreak access.
- A running ARTEX companion on the same host as ARTEX or its Docker Desktop VM.
  This integration does not expose a remote service or install an autostart job.

Codex owns ChatGPT login, refresh and reauthentication. ARTEX never imports
Codex's OAuth credentials or mounts its home in a container. Subscription limits
and Blue entitlements still apply; personal approval is not an API-key grant.

## Setup on macOS

For a **new** dedicated session, create a private directory and sign in:

```sh
export CODEX_HOME="$HOME/Library/Application Support/ARTEX/codex-daybreak"
mkdir -p "$CODEX_HOME"
chmod 700 "$CODEX_HOME"
codex --version
codex login
codex login status
```

If that dedicated home is already signed in, keep it; do not copy credentials
from the original `~/.codex`. Complete any security-key/2FA challenge yourself.
Do not add MCP servers, plugins or host skills to this dedicated home.

From the ARTEX checkout, start the companion and leave it running:

```sh
go run -mod=readonly ./cmd/artex-codex-bridge \
  -home "$CODEX_HOME" -codex "$(command -v codex)" -port 8805
```

The companion binds only `127.0.0.1`. It creates a private `0600` file named
`artex-local-connection.token` in the dedicated home. This is a separate
64-hex-character **local capability**, not an OpenAI API key or ChatGPT token.
Keep it secret: it authorizes the local app-server connection. Its value is
never printed by the companion.

In **System → LLM Profiles → Add**:

1. Choose **Codex local ChatGPT · Daybreak Blue**.
2. Use `ws://host.docker.internal:8805` for ARTEX in Docker Desktop, or
   `ws://127.0.0.1:8805` when ARTEX runs directly on the host.
3. Paste only the local capability from `artex-local-connection.token`.
4. Load the account's models and select one advertising Blue
   (for example `gpt-6-sol`, when available).
5. Test, then save. Select it for a conversation/task, bind an agent to it, or
   explicitly set it active. Keep Kimi as a separate profile.

The endpoint is reached by the **ARTEX server**, not by the browser. The Docker
Desktop loopback bridge was verified locally; ordinary Linux Docker networking
and remote ARTEX installations are not supported by this local-only route.
No proxy, custom headers, affinity overrides, API output cap, or provider-pool
fallback applies to Codex.

## Runtime and execution boundary

- `account/read` must report ChatGPT authentication. Each new native turn checks
  the model's `availableAccessPrograms.cyber` and explicitly requests
  `turn/start.cyberAccessProgram = "daybreakBlue"`.
- Provider, official ChatGPT inference/account origins, isolated thread settings and
  companion configuration are checked. Missing access, a reroute or a protocol
  error stops visibly: no Standard, other-model/provider or API-key fallback.
- Every thread and turn has **no selected native environments**. The companion
  disables native shell, code-mode host, agents, browser/computer tools, plugins,
  hooks, skill discovery and web search; inherited MCP configuration is rejected.
  A dedicated home is configuration separation, not an OS sandbox.
- Codex's catalog can force code-mode-only despite feature flags. ARTEX's
  dynamic namespace is therefore explicitly direct-only, with strict third-party
  deferral disabled. This exposes ARTEX callbacks without enabling the host
  JavaScript runtime.
- A callback suspends Codex and returns a normal tool request to Norma. ARTEX's
  ordinary dispatcher performs schema checks, permissions, hooks, sandboxing and
  activity/evidence capture. Only its actual result releases the callback.
- Captured runs own their native turns. Auxiliary no-tool requests are isolated.
  Context/tool changes use validated, paired authoritative history in a fresh
  isolated turn; they do not resubmit a callback or execute recorded tools.
  Invalid/missing pairs fail closed. Before replacement, ARTEX requires an
  interrupt acknowledgement, the matching terminal turn and confirmed thread
  unload through `thread/unsubscribe` plus `thread/closed` (or `notLoaded`).
  Ephemeral threads are not archived. Cleanup interrupts unfinished native work.
- Continuations and worker intents are not automatically retried after Codex
  errors. Usage increments are reported without repeatedly summing the native
  turn's cumulative counters.

## Limits and verification

Text and text-tool conversations are supported. Output is buffered per
assistant/tool boundary, not streamed token-by-token. Native reasoning remains
inside Codex while a turn is held; ARTEX persists its own text/tool transcript,
not a resumable native Codex session. Start a new conversation if imported
history contains unsupported foreign reasoning or non-text content.

The specialized System One triage endpoint and DeepSeek search cannot borrow a
Codex capability. Their configuration remains separate.

Verification includes mock protocol/lifecycle tests, encrypted profile storage,
secret-route guards, fallback/retry exclusions, UI state checks and an opt-in
benign live smoke through ARTEX's `captureRun` and Norma tool dispatcher:

```sh
go test -mod=readonly ./codexlocal ./cmd/artex-codex-bridge ./agent ./server ./db \
  -run 'Codex|LocalConnection|NativeOverrides|Capability|Launcher'

# Requires the companion and consumes a small amount of subscription quota.
ARTEX_CODEX_LIVE_HOME="$CODEX_HOME" ARTEX_CODEX_LIVE_INFERENCE=1 \
  go test -mod=readonly ./agent -run '^TestCodexLive' -count=1 -v
```

Database tests require an isolated test PostgreSQL DSN; never point tests at a
production database. Default tests do not read a Codex home or perform inference.
The full existing server suite also includes Linux-specific filesystem, process
and loopback tests; run that suite in its Linux test environment.
Live text, echo continuation, zero-tool settlement/rehydration and the captured
ARTEX echo loop succeeded with explicit Blue requests on 0.169.0. The public
completion schema does not expose an independent applied-program receipt: this
is successful explicit-request evidence, not a separate attestation from
model-generated text.

## References

- [OpenAI personal Daybreak access](https://help.openai.com/en/articles/20001258-openai-daybreak-trusted-access-for-cyber-overview)
- [Daybreak model and request rules](https://developers.openai.com/api/docs/guides/daybreak)
- [Codex app-server source, 0.169.0](https://github.com/openai/codex/tree/rust-v0.169.0/codex-rs/app-server)
- [Sign in with ChatGPT preview limitations](https://developers.openai.com/siwc/token-sharing-open-source/preview-limitations)
