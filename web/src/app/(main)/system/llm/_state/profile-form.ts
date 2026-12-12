import { openAICompatiblePresetSelected } from "@/lib/openai-compatible";
import type { LLMProfile, LLMRetryOverride } from "@/lib/types";

import type { ProfileForm } from "./profile-sheet.reducer";

export const CODEX_DEFAULT_BASE_URL = "ws://host.docker.internal:8805";
export const CODEX_KEY_HINT = "Codex local session · Daybreak Blue";
export const CODEX_FORMAT_LABEL = "Codex local ChatGPT · Daybreak Blue";

const ZERO_RETRY: LLMRetryOverride = {
  connect: { attempts: 0, interval_ms: 0 },
  empty: { attempts: 0, interval_ms: 0 },
  stream: { attempts: 0, interval_ms: 0 },
};
const fromStore = (value?: string) => (value ? value : "none");
export const profileToStore = (value: string) => (value === "none" ? "" : value);

export function profileAffinityModes(
  profile?: Partial<LLMProfile> | null,
): Pick<ProfileForm, "sessionHeaderMode" | "sessionRecoveryMode" | "promptCacheKeyMode"> {
  return {
    sessionHeaderMode: profile?.session_header_mode ?? (profile?.session_header_key?.trim() ? "custom" : "off"),
    sessionRecoveryMode: profile?.session_recovery_mode ?? "off",
    promptCacheKeyMode: profile?.prompt_cache_key_mode ?? "off",
  };
}

export function normalizeCodexForm(form: ProfileForm): ProfileForm {
  if (form.format !== "codex") return form;
  return {
    ...form,
    compatPreset: false,
    baseUrl: form.baseUrl.trim() || CODEX_DEFAULT_BASE_URL,
    proxy: "",
    rps: "0",
    rpm: "0",
    prices: { input: "0", output: "0", cacheRead: "0", cacheWrite: "0" },
    thinkingType: "none",
    priority: "0",
    poolExclude: true,
    maxTokens: "0",
    maxTokensField: "none",
    sessionHeaderMode: "off",
    sessionRecoveryMode: "off",
    promptCacheKeyMode: "off",
    sessionHeaderKey: "",
    userAgent: "",
    customHeaders: "",
    clearCustomHeaders: true,
    retry: ZERO_RETRY,
  };
}

export function profileFormOf(profile: LLMProfile | null): ProfileForm {
  return normalizeCodexForm({
    name: profile?.name ?? "",
    format:
      profile?.format === "openai" ||
      profile?.format === "openai-responses" ||
      profile?.format === "ollama" ||
      profile?.format === "bedrock-gateway" ||
      profile?.format === "codex"
        ? profile.format
        : "anthropic",
    // UI-only preset, re-derived from the saved endpoint when reopening.
    compatPreset: openAICompatiblePresetSelected(profile?.format, profile?.base_url),
    model: profile?.model ?? "",
    baseUrl: profile?.base_url ?? "",
    proxy: profile?.proxy ?? "",
    apiKey: "",
    rps: String(profile?.rate_per_second ?? 0),
    rpm: String(profile?.rate_per_minute ?? 0),
    cw: String(profile?.context_window_k ?? 0),
    prices: {
      input: String(profile?.price_input_per_m ?? 0),
      output: String(profile?.price_output_per_m ?? 0),
      cacheRead: String(profile?.price_cache_read_per_m ?? 0),
      cacheWrite: String(profile?.price_cache_write_per_m ?? 0),
    },
    thinkingType: fromStore(profile?.thinking_type),
    effort: fromStore(profile?.reasoning_effort),
    priority: String(profile?.priority ?? 0),
    poolExclude: profile?.pool_exclude ?? false,
    streaming: profile?.streaming ?? true,
    maxTokens: String(profile?.max_tokens ?? 0),
    maxTokensField: fromStore(profile?.max_tokens_field),
    ...profileAffinityModes(profile),
    sessionHeaderKey: profile?.session_header_key ?? "",
    userAgent: profile?.user_agent ?? "",
    customHeaders: "",
    clearCustomHeaders: false,
    retry: profile?.retry ?? ZERO_RETRY,
  });
}

export function profileSavePayload(draft: ProfileForm, profile: LLMProfile | null) {
  const form = normalizeCodexForm(draft);
  return {
    ...(profile ? { id: Number(profile.id) } : {}),
    name: form.name.trim(),
    format: form.format,
    model: form.model.trim(),
    base_url: form.baseUrl.trim(),
    proxy: form.proxy.trim(),
    api_key: form.format === "codex" ? form.apiKey.trim() : form.apiKey,
    rate_per_second: Number(form.rps) || 0,
    rate_per_minute: Number(form.rpm) || 0,
    context_window_k: Number(form.cw) || 0,
    price_input_per_m: Math.max(0, Number(form.prices.input) || 0),
    price_output_per_m: Math.max(0, Number(form.prices.output) || 0),
    price_cache_read_per_m: Math.max(0, Number(form.prices.cacheRead) || 0),
    price_cache_write_per_m: Math.max(0, Number(form.prices.cacheWrite) || 0),
    thinking_type: profileToStore(form.thinkingType),
    reasoning_effort: profileToStore(form.effort),
    priority: Number(form.priority) || 0,
    pool_exclude: form.poolExclude,
    streaming: form.streaming,
    max_tokens: Math.max(0, Number(form.maxTokens) || 0),
    max_tokens_field: form.format === "openai" ? profileToStore(form.maxTokensField) : "",
    session_header_key: form.sessionHeaderKey.trim(),
    user_agent: form.userAgent.trim(),
    custom_headers: form.format === "bedrock-gateway" ? form.customHeaders : "",
    clear_custom_headers: form.clearCustomHeaders,
    session_header_mode: form.sessionHeaderMode,
    session_recovery_mode: form.sessionRecoveryMode,
    prompt_cache_key_mode: form.promptCacheKeyMode,
    retry: form.retry,
  };
}

// A profile ID authorizes the backend to use its saved secret. Never grant that
// fallback across the boundary between local Codex and ordinary API providers.
export function profileRequestId(profile: LLMProfile | null, form: ProfileForm, keyHint: string) {
  if (!profile) return undefined;
  if (
    (profile.format === "codex" || form.format === "codex") &&
    (profile.format !== form.format || keyHint !== CODEX_KEY_HINT)
  ) {
    return undefined;
  }
  return Number(profile.id);
}

export function profileTokenError(form: ProfileForm, keyHint: string, profile: LLMProfile | null): string {
  const token = form.apiKey.trim();
  if (form.format === "codex") {
    if ((!token && keyHint === CODEX_KEY_HINT) || /^[a-f0-9]{64}$/i.test(token)) return "";
    return "Enter the 64-character hexadecimal local companion token, not an OpenAI API key or OAuth token.";
  }
  if (profile?.format === "codex" && !token) {
    return "Enter new credentials for this provider; the saved Codex local capability cannot be reused.";
  }
  return "";
}
