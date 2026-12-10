export const CHATGPT_LOGIN_MAX_MS = 10 * 60 * 1000;

export type ChatGPTConnectState = {
  name: string;
  model: string;
  phase: "idle" | "starting" | "pending" | "expired" | "failed";
  authorizationURL: string;
  error: string;
};

export const initialChatGPTConnectState: ChatGPTConnectState = {
  name: "ChatGPT subscription",
  model: "",
  phase: "idle",
  authorizationURL: "",
  error: "",
};

export type ChatGPTConnectAction =
  | { type: "reset" }
  | { type: "formChanged"; patch: Partial<Pick<ChatGPTConnectState, "name" | "model">> }
  | { type: "started" }
  | { type: "waiting"; authorizationURL: string }
  | { type: "stopped"; phase: "expired" | "failed"; error: string };

export function chatGPTConnectReducer(state: ChatGPTConnectState, action: ChatGPTConnectAction): ChatGPTConnectState {
  switch (action.type) {
    case "reset":
      return initialChatGPTConnectState;
    case "formChanged":
      return state.phase === "starting" || state.phase === "pending" ? state : { ...state, ...action.patch };
    case "started":
      return { ...state, phase: "starting", authorizationURL: "", error: "" };
    case "waiting":
      return { ...state, phase: "pending", authorizationURL: action.authorizationURL, error: "" };
    case "stopped":
      return { ...state, phase: action.phase, authorizationURL: "", error: action.error };
  }
}

export function chatGPTPollInterval(interval: number | undefined, previous = 3000): number {
  return interval !== undefined && Number.isFinite(interval) && interval >= 0
    ? Math.max(3000, Math.ceil(interval * 1000))
    : previous;
}

export function chatGPTLoginDeadline(expiresIn: number, startedAt: number, now: number): number {
  const lifetime = Number.isFinite(expiresIn) ? Math.max(0, expiresIn * 1000) : 0;
  return Math.min(startedAt + CHATGPT_LOGIN_MAX_MS, now + lifetime);
}

export function chatGPTAuthorizationURL(value: string): string | undefined {
  try {
    const url = new URL(value);
    if (
      url.origin !== "https://auth.openai.com" ||
      url.pathname !== "/api/accounts/authorize" ||
      url.username ||
      url.password ||
      url.href.includes("#")
    ) {
      return undefined;
    }
    return url.href;
  } catch {
    return undefined;
  }
}
