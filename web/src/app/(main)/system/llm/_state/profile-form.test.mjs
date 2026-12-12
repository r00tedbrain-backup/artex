import {
  CODEX_DEFAULT_BASE_URL,
  CODEX_FORMAT_LABEL,
  CODEX_KEY_HINT,
  profileFormOf,
  profileRequestId,
  profileSavePayload,
  profileTokenError,
} from "./profile-form.ts";
import { createProfileSheetState, profileSheetReducer } from "./profile-sheet.reducer.ts";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

const capability = "aB01".repeat(16);
const codexProfile = {
  id: "42",
  name: "Local Blue",
  format: "codex",
  model: "gpt-6-sol",
  base_url: CODEX_DEFAULT_BASE_URL,
  api_key_hint: CODEX_KEY_HINT,
  rate_per_second: 0,
  rate_per_minute: 0,
  context_window_k: 256,
  reasoning_effort: "high",
  streaming: false,
  pool_exclude: true,
  is_default: false,
};
const reduce = (state, ...actions) => actions.reduce(profileSheetReducer, state);

test("Codex opens, edits, saves, and reopens as a distinct local profile without exposing its capability", () => {
  const form = profileFormOf(codexProfile);
  assert.equal(CODEX_KEY_HINT, "Codex local session · Daybreak Blue");
  assert.match(CODEX_FORMAT_LABEL, /Codex local ChatGPT.*Daybreak Blue/);
  assert.equal(form.format, "codex");
  assert.equal(form.compatPreset, false);
  assert.equal(form.model, "gpt-6-sol");
  assert.equal(form.baseUrl, CODEX_DEFAULT_BASE_URL);
  assert.equal(form.apiKey, "");
  assert.equal(form.poolExclude, true);
  assert.equal(profileTokenError(form, CODEX_KEY_HINT, codexProfile), "");
  assert.equal(profileRequestId(codexProfile, form, CODEX_KEY_HINT), 42);

  const edited = reduce(createProfileSheetState(form, CODEX_KEY_HINT), {
    type: "formFieldChanged",
    patch: { name: " Edited Blue ", cw: "512", effort: "xhigh", streaming: true },
  });
  const payload = profileSavePayload(edited.form, codexProfile);
  assert.equal(payload.id, 42);
  assert.equal(payload.name, "Edited Blue");
  assert.equal(payload.format, "codex");
  assert.equal(payload.model, "gpt-6-sol");
  assert.equal(payload.api_key, "");
  assert.equal(payload.context_window_k, 512);
  assert.equal(payload.reasoning_effort, "xhigh");
  assert.equal(payload.streaming, true);

  const reopened = profileFormOf({ ...codexProfile, ...payload });
  assert.equal(reopened.format, "codex");
  assert.equal(reopened.cw, "512");
  assert.equal(reopened.effort, "xhigh");
  assert.equal(reopened.streaming, true);
  assert.equal(reopened.apiKey, "");
});

test("Codex save sanitizes every unsupported field even if the draft contains stale API settings", () => {
  const dirty = {
    ...profileFormOf(null),
    format: "codex",
    compatPreset: true,
    name: " Blue ",
    model: " gpt-6-sol ",
    baseUrl: " ",
    apiKey: ` ${capability} `,
    proxy: "http://proxy.example",
    rps: "4",
    rpm: "100",
    cw: "128",
    prices: { input: "9", output: "8", cacheRead: "7", cacheWrite: "6" },
    thinkingType: "enabled",
    effort: "high",
    priority: "99",
    poolExclude: false,
    streaming: false,
    maxTokens: "32768",
    maxTokensField: "max_completion_tokens",
    sessionHeaderMode: "custom",
    sessionRecoveryMode: "auto",
    promptCacheKeyMode: "session",
    sessionHeaderKey: "x-session",
    userAgent: "api-client",
    customHeaders: "Authorization: old-secret",
    clearCustomHeaders: false,
    retry: {
      connect: { attempts: 5, interval_ms: 10 },
      empty: { attempts: 4, interval_ms: 20 },
      stream: { attempts: 3, interval_ms: 30 },
    },
  };
  assert.deepEqual(profileSavePayload(dirty, null), {
    name: "Blue",
    format: "codex",
    model: "gpt-6-sol",
    base_url: CODEX_DEFAULT_BASE_URL,
    api_key: capability,
    proxy: "",
    rate_per_second: 0,
    rate_per_minute: 0,
    context_window_k: 128,
    price_input_per_m: 0,
    price_output_per_m: 0,
    price_cache_read_per_m: 0,
    price_cache_write_per_m: 0,
    thinking_type: "",
    reasoning_effort: "high",
    priority: 0,
    pool_exclude: true,
    streaming: false,
    max_tokens: 0,
    max_tokens_field: "",
    session_header_key: "",
    user_agent: "",
    custom_headers: "",
    clear_custom_headers: true,
    session_header_mode: "off",
    session_recovery_mode: "off",
    prompt_cache_key_mode: "off",
    retry: {
      connect: { attempts: 0, interval_ms: 0 },
      empty: { attempts: 0, interval_ms: 0 },
      stream: { attempts: 0, interval_ms: 0 },
    },
  });
  assert.equal(dirty.proxy, "http://proxy.example");
  assert.equal(dirty.poolExclude, false);
});

test("entering Codex clears API credentials, endpoint, headers, model catalog and incompatible controls", () => {
  const state = createProfileSheetState(
    {
      ...profileFormOf(null),
      format: "bedrock-gateway",
      apiKey: "ordinary-api-secret",
      baseUrl: "https://api.example/bedrock",
      model: "not-a-blue-model",
      proxy: "http://proxy.example",
      customHeaders: "X-Secret: saved",
      thinkingType: "enabled",
      maxTokens: "1024",
      effort: "high",
      cw: "128",
    },
    "saved-api-key",
  );
  const next = reduce(
    state,
    { type: "modelsLoaded", models: ["not-a-blue-model"] },
    { type: "formFieldChanged", patch: { format: "codex" } },
  );
  assert.equal(next.form.apiKey, "");
  assert.equal(next.keyHint, "");
  assert.equal(next.form.baseUrl, CODEX_DEFAULT_BASE_URL);
  assert.equal(next.form.model, "");
  assert.equal(next.form.customHeaders, "");
  assert.equal(next.form.clearCustomHeaders, true);
  assert.equal(next.form.proxy, "");
  assert.equal(next.form.thinkingType, "none");
  assert.equal(next.form.maxTokens, "0");
  assert.equal(next.form.poolExclude, true);
  assert.equal(next.form.effort, "high");
  assert.equal(next.form.cw, "128");
  assert.deepEqual(next.models, { items: [], open: false, query: "" });
  assert.match(profileTokenError(next.form, next.keyHint, null), /64-character/);
});

test("leaving Codex never reuses a saved or draft capability for model discovery, testing or saving", () => {
  for (const format of ["anthropic", "openai", "openai-responses", "ollama", "bedrock-gateway"]) {
    const state = createProfileSheetState({ ...profileFormOf(codexProfile), apiKey: capability }, CODEX_KEY_HINT);
    const next = reduce(state, { type: "formFieldChanged", patch: { format } });
    assert.equal(next.form.format, format);
    assert.equal(next.form.apiKey, "");
    assert.equal(next.keyHint, "");
    assert.equal(next.form.baseUrl, "");
    assert.equal(next.form.model, "");
    assert.equal(next.form.poolExclude, false);
    assert.equal(next.form.clearCustomHeaders, false);
    assert.equal(profileRequestId(codexProfile, next.form, next.keyHint), undefined);
    assert.equal(profileSavePayload(next.form, codexProfile).api_key, "");
    assert.match(profileTokenError(next.form, next.keyHint, codexProfile), /cannot be reused/);
    const withNewKey = { ...next.form, apiKey: "new-provider-credential" };
    assert.equal(profileTokenError(withNewKey, "", codexProfile), "");
    assert.equal(profileSavePayload(withNewKey, codexProfile).api_key, "new-provider-credential");

    const back = reduce(next, { type: "formFieldChanged", patch: { format: "codex" } });
    assert.equal(back.keyHint, "");
    assert.equal(profileRequestId(codexProfile, back.form, back.keyHint), undefined);
    assert.match(profileTokenError(back.form, back.keyHint, codexProfile), /64-character/);
  }
});

test("Codex capability validation allows only a 64-hex companion token or retaining the saved capability", () => {
  const form = { ...profileFormOf(null), format: "codex" };
  for (const apiKey of ["", "a".repeat(63), "a".repeat(65), "g".repeat(64), "sk-api-key", "eyJ.oauth.token"]) {
    assert.match(profileTokenError({ ...form, apiKey }, "", null), /not an OpenAI API key or OAuth token/);
  }
  assert.equal(profileTokenError({ ...form, apiKey: capability }, "", null), "");
  assert.equal(profileTokenError({ ...form, apiKey: ` ${capability} ` }, "", null), "");
  assert.equal(profileTokenError(form, CODEX_KEY_HINT, codexProfile), "");
  assert.match(profileTokenError({ ...form, apiKey: "sk-wrong" }, CODEX_KEY_HINT, codexProfile), /64-character/);
});

test("Codex dynamic errors and format labels have real translations in every shipped non-English locale", () => {
  const defaults = profileFormOf(null);
  const errors = [
    profileTokenError({ ...defaults, format: "codex" }, "", null),
    profileTokenError({ ...defaults, format: "openai" }, "", codexProfile),
  ];
  for (const locale of ["fr", "pt-BR", "tr", "vi", "zh-CN"]) {
    const url = new URL(`../../../../../i18n/locales/${locale}.json`, import.meta.url);
    const dictionary = JSON.parse(readFileSync(url, "utf8"));
    for (const key of [...errors, CODEX_FORMAT_LABEL, "Codex local"]) {
      assert.equal(typeof dictionary[key], "string", `${locale}: missing ${key}`);
      assert.notEqual(dictionary[key].trim(), "", `${locale}: empty ${key}`);
      assert.notEqual(dictionary[key], key, `${locale}: untranslated ${key}`);
    }
    assert.match(dictionary[errors[0]], /64/);
    assert.match(dictionary[errors[0]], /OpenAI/);
    assert.match(dictionary[errors[0]], /OAuth/);
    assert.match(dictionary[CODEX_FORMAT_LABEL], /Daybreak Blue/);
  }
});

test("Codex model discovery loads and picks local models and ignores results from a previous format", () => {
  const state = createProfileSheetState(profileFormOf(codexProfile), CODEX_KEY_HINT);
  const loaded = reduce(
    state,
    { type: "modelsLoadStarted" },
    { type: "modelsLoaded", format: "codex", models: ["gpt-6-sol", "gpt-6-luna"] },
    { type: "request/finished", key: "models" },
    { type: "modelPicked", model: "gpt-6-luna" },
  );
  assert.equal(loaded.form.model, "gpt-6-luna");
  assert.equal(loaded.models.open, false);
  assert.equal(loaded.requests.models.pending, false);
  const changed = reduce(loaded, { type: "formFieldChanged", patch: { format: "openai" } });
  const late = reduce(changed, { type: "modelsLoaded", format: "codex", models: ["old-account-model"] });
  assert.equal(late, changed);
  assert.deepEqual(late.models.items, []);
});

test("credential errors appear only after rejection and clear while editing or reopening", () => {
  const state = createProfileSheetState(profileFormOf(codexProfile), CODEX_KEY_HINT);
  assert.equal(state.tokenError, "");
  const rejected = reduce(state, { type: "tokenRejected", error: "Enter the local token" });
  assert.equal(rejected.tokenError, "Enter the local token");
  assert.equal(reduce(rejected, { type: "formFieldChanged", patch: { apiKey: "a" } }).tokenError, "");
  assert.equal(reduce(rejected, { type: "opened", form: profileFormOf(null), keyHint: "" }).tokenError, "");
});

test("existing provider forms retain their original defaults and save fields", () => {
  const defaults = profileFormOf(null);
  assert.equal(defaults.format, "anthropic");
  assert.equal(defaults.baseUrl, "");
  assert.equal(defaults.poolExclude, false);
  assert.equal(defaults.streaming, true);
  assert.equal(defaults.maxTokens, "0");
  assert.equal(defaults.thinkingType, "none");
  assert.equal(defaults.effort, "none");
  assert.equal(profileFormOf({ format: "unknown-legacy-format" }).format, "anthropic");
  const draft = {
    ...defaults,
    name: " API ",
    model: " existing-model ",
    baseUrl: " https://custom.example/v1 ",
    proxy: " http://proxy.example ",
    apiKey: " api-key-keeps-existing-spacing ",
    rps: "2",
    rpm: "30",
    cw: "128",
    prices: { input: "1.5", output: "3", cacheRead: "0.5", cacheWrite: "-2" },
    thinkingType: "enabled",
    effort: "high",
    priority: "7",
    poolExclude: false,
    streaming: false,
    maxTokens: "8192",
    maxTokensField: "max_completion_tokens",
    sessionHeaderMode: "custom",
    sessionRecoveryMode: "auto",
    promptCacheKeyMode: "session",
    sessionHeaderKey: " X-Session ",
    userAgent: " custom-agent ",
    customHeaders: "X-Route: example",
    clearCustomHeaders: true,
  };
  for (const format of ["anthropic", "openai", "openai-responses", "ollama", "bedrock-gateway"]) {
    const form = { ...draft, format };
    const payload = profileSavePayload(form, null);
    assert.deepEqual(payload, {
      name: "API",
      format,
      model: "existing-model",
      base_url: "https://custom.example/v1",
      proxy: "http://proxy.example",
      api_key: " api-key-keeps-existing-spacing ",
      rate_per_second: 2,
      rate_per_minute: 30,
      context_window_k: 128,
      price_input_per_m: 1.5,
      price_output_per_m: 3,
      price_cache_read_per_m: 0.5,
      price_cache_write_per_m: 0,
      thinking_type: "enabled",
      reasoning_effort: "high",
      priority: 7,
      pool_exclude: false,
      streaming: false,
      max_tokens: 8192,
      max_tokens_field: format === "openai" ? "max_completion_tokens" : "",
      session_header_key: "X-Session",
      user_agent: "custom-agent",
      custom_headers: format === "bedrock-gateway" ? "X-Route: example" : "",
      clear_custom_headers: true,
      session_header_mode: "custom",
      session_recovery_mode: "auto",
      prompt_cache_key_mode: "session",
      retry: defaults.retry,
    });
    assert.equal(profileTokenError(form, "saved-api-hint", null), "");
    assert.equal(profileRequestId({ id: "9", format }, form, "saved-api-hint"), 9);
  }
  const ollama = profileFormOf({ format: "ollama" });
  assert.equal(profileSavePayload(ollama, null).base_url, "");
  assert.equal(profileTokenError(ollama, "", null), "");
});
