# ChatGPT subscription sign-in

This fork adds **Connect ChatGPT** to **System → LLM**. It uses OpenAI's
documented open-source/local-app authorization flow with ARTEX's own identity,
not an OpenCode/Codex client ID or credentials imported from another app.

## Connect

1. Open your local ARTEX installation over HTTP at `localhost` or `127.0.0.1`.
   The browser and ARTEX must be on the same computer. The default Docker
   deployment publishes port 8787 on loopback.
2. Select **Connect ChatGPT**. Choose a stable connection name. Leave **Model**
   empty to choose the first supported model listed for your account.
3. Select **Continue with ChatGPT**, authorize ARTEX on OpenAI's website, and
   return to the original ARTEX tab.
4. The new profile is **not activated automatically** and is initially excluded
   from the failover pool. Select it deliberately for a task or make it active.
   Existing API-key profiles, including Kimi, are left unchanged.

Use the **same connection name** to reauthorize its existing registration and
renew the saved profile's credentials. Use a different name for another account
or workspace. Reauthorization preserves the existing profile's model/settings;
edit that profile separately to change its model.

Your account, workspace policy, serving region, and model availability determine
eligibility. ChatGPT plan limits still apply. Connecting and listing models do
not prove that inference is available: use the profile's existing **Test**
action after authorization.

Automatic global/bound-profile failover is disabled when ChatGPT is the selected
head provider, so subscription exhaustion cannot silently switch to a separately
billed API profile. A task chain explicitly configured by the operator is still
an explicit choice of providers. OpenAI's own plan/credit permissions are managed
in [ChatGPT Settings → Usage](https://chatgpt.com/settings/usage).

## Storage and lifecycle

- Tokens are encrypted in ARTEX's existing PostgreSQL secret column; no database
  migration or new authentication dependency is required.
- Access/refresh tokens never enter frontend storage, profile JSON, authorization
  URLs, or model-list requests as credential envelopes.
- Refresh holds a PostgreSQL row lock and writes only the encrypted token set,
  coordinating all provider instances and processes using that database.
- Each attempt has fresh state, nonce and PKCE values, expires after ten minutes,
  and is owned by the initiating ARTEX session. Callbacks are one-use.
- Keep the database and ARTEX's encryption key together in protected backups.
  Do not copy tokens from OpenCode, Codex, browser cookies, or another tool.
- Removing a profile removes its local credentials; it is **not a remote
  revocation confirmation**. Disconnect ARTEX in ChatGPT Settings to revoke
  remote access. The public registration/host mapping is retained for later
  authorization.

This local flow is not a general hosted/multi-tenant integration. Do not expose
it as a paid or remotely hosted service without following OpenAI's applicable
access/deployment requirements.

## Protocol references

- [Registration and sign-in](https://developers.openai.com/siwc/token-sharing-open-source/sign-in)
- [Accounts and sessions](https://developers.openai.com/siwc/token-sharing-open-source/profiles-and-sessions)
- [Models and inference](https://developers.openai.com/siwc/token-sharing-open-source/models-and-inference)
- [Preview limitations](https://developers.openai.com/siwc/token-sharing-open-source/preview-limitations)

Inference is confined to `https://api.openai.com/v1/responses`, with streaming,
stateless history replay and local ARTEX tools. No ChatGPT `backend-api` endpoint,
API-key billing fallback, or separate Codex agent loop is used.
