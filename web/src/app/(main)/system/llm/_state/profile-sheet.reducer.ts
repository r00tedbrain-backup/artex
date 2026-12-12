import {
  createRequests,
  isRequestAction,
  type RequestAction,
  type Requests,
  requestReducer,
} from "@/lib/reducers/request";
import { setSlice } from "@/lib/reducers/slice";
import type { LLMProfile, LLMRetryOverride } from "@/lib/types";

import { CODEX_DEFAULT_BASE_URL, normalizeCodexForm } from "./profile-form";

export { profileAffinityModes } from "./profile-form";

// LLM profile formats. The default in the create form is "anthropic"; "ollama" is the
// keyless local-server format (base URL defaults to http://127.0.0.1:11434/v1).
// Codex is a separate local ChatGPT session, never an OpenAI API format.
export type ProfileFormat = LLMProfile["format"];

export type ProfileForm = {
  name: string;
  format: ProfileFormat;
  /** The "Custom OpenAI-compatible" preset: UI-only, selects the openai format, never stored. */
  compatPreset: boolean;
  model: string;
  baseUrl: string;
  proxy: string;
  apiKey: string;
  rps: string;
  rpm: string;
  /** Context window (K tokens); 0 = default 200K. */
  cw: string;
  /** EUR per 1M tokens; "0" = unset. */
  prices: { input: string; output: string; cacheRead: string; cacheWrite: string };
  thinkingType: string;
  effort: string;
  /** Pool order; higher = tried earlier. */
  priority: string;
  poolExclude: boolean;
  /** true = streaming (default); false = non-streaming. */
  streaming: boolean;
  /** Per-reply output cap; 0 = not sent. */
  maxTokens: string;
  /** Which field name carries the cap; the "none" sentinel = max_tokens. */
  maxTokensField: string;
  sessionHeaderMode: NonNullable<LLMProfile["session_header_mode"]>;
  sessionRecoveryMode: NonNullable<LLMProfile["session_recovery_mode"]>;
  promptCacheKeyMode: NonNullable<LLMProfile["prompt_cache_key_mode"]>;
  /** Custom session header name; only sent in custom mode. */
  sessionHeaderKey: string;
  /** Custom User-Agent; empty = keep the default UA. */
  userAgent: string;
  customHeaders: string;
  clearCustomHeaders: boolean;
  /** Retry override for this profile; all 0 = follow the global. */
  retry: LLMRetryOverride;
};

export type ModelPicker = {
  items: string[];
  open: boolean;
  /** Filter text for the loaded list; reset on open/close. */
  query: string;
};

type ProfileSheetRequest = "test" | "save" | "models";

export type ProfileSheetState = {
  form: ProfileForm;
  keyHint: string;
  tokenError: string;
  models: ModelPicker;
  requests: Requests<ProfileSheetRequest>;
};

export type ProfileSheetAction =
  | RequestAction<ProfileSheetRequest>
  | { type: "opened"; form: ProfileForm; keyHint: string }
  | {
      type: "formFieldChanged";
      patch: Partial<Omit<ProfileForm, "customHeaders" | "clearCustomHeaders">>;
    }
  /** Typing new headers cancels "clear saved headers". */
  | { type: "customHeadersChanged"; customHeaders: string }
  /** Ticking "clear saved headers" empties the typed headers. */
  | { type: "clearCustomHeadersChanged"; clear: boolean }
  | { type: "tokenRejected"; error: string }
  | { type: "modelsLoadStarted" }
  | { type: "modelsLoaded"; models: string[]; format?: ProfileFormat }
  | { type: "modelsOpenChanged"; open: boolean }
  | { type: "modelQueryChanged"; query: string }
  | { type: "modelPicked"; model: string };

const CLOSED_PICKER: ModelPicker = { items: [], open: false, query: "" };

export function createProfileSheetState(form: ProfileForm, keyHint: string): ProfileSheetState {
  return {
    form: normalizeCodexForm(form),
    keyHint,
    tokenError: "",
    models: CLOSED_PICKER,
    requests: createRequests(["test", "save", "models"]),
  };
}

export function profileSheetReducer(state: ProfileSheetState, action: ProfileSheetAction): ProfileSheetState {
  if (isRequestAction<ProfileSheetRequest>(action)) {
    return setSlice(state, "requests", requestReducer(state.requests, action));
  }
  switch (action.type) {
    case "opened":
      // Busy flags are left alone: they belong to requests that may still be in flight.
      return {
        ...state,
        form: normalizeCodexForm(action.form),
        keyHint: action.keyHint,
        tokenError: "",
        models: CLOSED_PICKER,
      };
    case "formFieldChanged": {
      const form = { ...state.form, ...action.patch };
      const crossesCodex =
        form.format !== state.form.format && (form.format === "codex" || state.form.format === "codex");
      if (crossesCodex) {
        return {
          ...state,
          form: normalizeCodexForm({
            ...form,
            compatPreset: action.patch.compatPreset ?? false,
            baseUrl: form.format === "codex" ? CODEX_DEFAULT_BASE_URL : "",
            model: "",
            apiKey: "",
            poolExclude: form.format === "codex",
            clearCustomHeaders: false,
          }),
          keyHint: "",
          tokenError: "",
          models: CLOSED_PICKER,
        };
      }
      return { ...state, form, tokenError: action.patch.apiKey !== undefined ? "" : state.tokenError };
    }
    case "customHeadersChanged":
      return { ...state, form: { ...state.form, customHeaders: action.customHeaders, clearCustomHeaders: false } };
    case "clearCustomHeadersChanged": {
      const customHeaders = action.clear ? "" : state.form.customHeaders;
      return { ...state, form: { ...state.form, clearCustomHeaders: action.clear, customHeaders } };
    }
    case "tokenRejected":
      return { ...state, tokenError: action.error };
    case "modelsLoadStarted":
      return {
        ...state,
        models: { ...state.models, items: [], query: "" },
        requests: requestReducer<ProfileSheetRequest>(state.requests, { type: "request/started", key: "models" }),
      };
    case "modelsLoaded":
      if (action.format && action.format !== state.form.format) return state;
      return { ...state, models: { ...state.models, items: action.models, open: true } };
    case "modelsOpenChanged":
      return {
        ...state,
        models: { ...state.models, open: action.open, query: action.open ? state.models.query : "" },
      };
    case "modelQueryChanged":
      return { ...state, models: { ...state.models, query: action.query } };
    case "modelPicked":
      return { ...state, form: { ...state.form, model: action.model }, models: { ...state.models, open: false } };
  }
}
