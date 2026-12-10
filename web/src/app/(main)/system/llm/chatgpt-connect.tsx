"use client";

import * as React from "react";

import { ExternalLinkIcon, Loader2Icon, PlugZapIcon } from "lucide-react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  DialogTrigger,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { t } from "@/i18n";
import { ApiError, api } from "@/lib/api";

import {
  CHATGPT_LOGIN_MAX_MS,
  chatGPTAuthorizationURL,
  chatGPTConnectReducer,
  chatGPTLoginDeadline,
  chatGPTPollInterval,
  initialChatGPTConnectState,
} from "./_state/chatgpt-connect.reducer";

type LoginAttempt = {
  controller: AbortController;
  generation: number;
  loginID?: string;
  pollTimer?: ReturnType<typeof setTimeout>;
  expiryTimer?: ReturnType<typeof setTimeout>;
};

function stopAttempt(attempt: LoginAttempt) {
  attempt.controller.abort();
  clearTimeout(attempt.pollTimer);
  clearTimeout(attempt.expiryTimer);
}

function loginError(error: unknown): string {
  const message = error instanceof Error ? error.message : t("Unknown error");
  return error instanceof ApiError && error.status === 403
    ? t("ARTEX denied ChatGPT sign-in (403): {error}", { error: message })
    : t("ChatGPT sign-in failed: {error}", { error: message });
}

export function ChatGPTConnect({ onConnected }: { onConnected: () => Promise<void> }) {
  const [open, setOpen] = React.useState(false);
  const [state, dispatch] = React.useReducer(chatGPTConnectReducer, initialChatGPTConnectState);
  const active = React.useRef<LoginAttempt | null>(null);
  const isOpen = React.useRef(false);
  const generation = React.useRef(0);
  const signInLink = React.useRef<HTMLAnchorElement>(null);
  const retryButton = React.useRef<HTMLButtonElement>(null);

  const cancelRemote = React.useCallback(async (loginID: string, version: number) => {
    try {
      await api.cancelChatGPTLogin(loginID);
    } catch (error) {
      // Closed/replaced dialogs must not receive results from cleanup requests.
      // The server expires abandoned attempts even when cancellation cannot reach it.
      if (isOpen.current && generation.current === version) {
        toast.error(t("Could not cancel ChatGPT sign-in: {error}", { error: loginError(error) }));
      }
    }
  }, []);

  const stop = React.useCallback(() => {
    const attempt = active.current;
    active.current = null;
    if (!attempt) return;
    stopAttempt(attempt);
    if (attempt.loginID) void cancelRemote(attempt.loginID, attempt.generation);
  }, [cancelRemote]);

  React.useEffect(() => {
    return () => {
      isOpen.current = false;
      generation.current++;
      stop();
    };
  }, [stop]);

  React.useEffect(() => {
    if (state.phase === "pending") signInLink.current?.focus();
    else if (state.phase === "expired" || state.phase === "failed") retryButton.current?.focus();
  }, [state.phase]);

  function changeOpen(nextOpen: boolean) {
    generation.current++;
    isOpen.current = nextOpen;
    if (nextOpen) dispatch({ type: "reset" });
    else stop();
    setOpen(nextOpen);
  }

  async function start() {
    if (!isOpen.current || active.current || !state.name.trim()) return;
    generation.current++;
    const attempt: LoginAttempt = { controller: new AbortController(), generation: generation.current };
    active.current = attempt;
    dispatch({ type: "started" });
    const startedAt = Date.now();
    let deadline = startedAt + CHATGPT_LOGIN_MAX_MS;
    let interval = 3000;
    const current = () => active.current === attempt && !attempt.controller.signal.aborted;

    function finish(phase: "expired" | "failed", error: string) {
      if (!current()) return;
      stop();
      dispatch({ type: "stopped", phase, error });
    }

    function expire() {
      finish("expired", t("ChatGPT sign-in expired. Retry to get a new sign-in link."));
    }

    function schedulePoll() {
      // A server interval longer than the remaining lifetime means no more polls.
      if (current() && interval < deadline - Date.now()) {
        attempt.pollTimer = setTimeout(() => void poll(), interval);
      }
    }

    async function poll() {
      if (!current() || !attempt.loginID) return;
      if (Date.now() >= deadline) {
        expire();
        return;
      }
      try {
        const result = await api.pollChatGPTLogin(attempt.loginID, attempt.controller.signal);
        if (!current()) return;
        if (Date.now() >= deadline) {
          expire();
          return;
        }
        switch (result.status) {
          case "pending":
            interval = chatGPTPollInterval(result.interval, interval);
            schedulePoll();
            break;
          case "connected":
            active.current = null;
            stopAttempt(attempt);
            void onConnected();
            toast.success(t('ChatGPT connected. Use "Set as active" on its card to enable it.'));
            changeOpen(false);
            break;
          case "expired":
            expire();
            break;
          case "failed":
            finish("failed", result.error || t("ChatGPT sign-in was not completed. Retry to start again."));
            break;
          default:
            finish("failed", t("ARTEX returned an invalid ChatGPT sign-in response."));
        }
      } catch (error) {
        if (current()) finish("failed", loginError(error));
      }
    }

    attempt.expiryTimer = setTimeout(expire, CHATGPT_LOGIN_MAX_MS);
    try {
      const result = await api.startChatGPTLogin(
        { name: state.name.trim(), ...(state.model.trim() ? { model: state.model.trim() } : {}) },
        attempt.controller.signal,
      );
      attempt.loginID = result.login_id;
      if (!current()) {
        if (attempt.loginID) void cancelRemote(attempt.loginID, attempt.generation);
        return;
      }
      const authorizationURL = chatGPTAuthorizationURL(result.authorization_url);
      if (!attempt.loginID || !authorizationURL) {
        throw new Error(t("ARTEX returned an invalid ChatGPT sign-in response."));
      }
      deadline = chatGPTLoginDeadline(result.expires_in, startedAt, Date.now());
      if (Date.now() >= deadline) {
        expire();
        return;
      }
      interval = chatGPTPollInterval(result.interval);
      clearTimeout(attempt.expiryTimer);
      attempt.expiryTimer = setTimeout(expire, deadline - Date.now());
      dispatch({ type: "waiting", authorizationURL });
      schedulePoll();
    } catch (error) {
      if (current()) finish("failed", loginError(error));
    }
  }

  const busy = state.phase === "starting" || state.phase === "pending";
  let submitLabel = t("Retry");
  if (state.phase === "starting") submitLabel = t("Preparing sign-in…");
  else if (state.phase === "idle") submitLabel = t("Continue");

  return (
    <Dialog open={open} onOpenChange={changeOpen}>
      <DialogTrigger asChild>
        <Button size="sm" variant="outline">
          <PlugZapIcon aria-hidden="true" /> {t("Connect ChatGPT")}
        </Button>
      </DialogTrigger>
      <DialogContent className="sm:max-w-md">
        <DialogHeader className="pr-8">
          <DialogTitle>{t("Connect ChatGPT")}</DialogTitle>
          <DialogDescription>
            {t("Uses your ChatGPT plan; plan limits still apply. Not OpenAI API billing.")}
          </DialogDescription>
        </DialogHeader>
        <form
          className="grid gap-4"
          onSubmit={(event) => {
            event.preventDefault();
            void start();
          }}
        >
          <div className="grid gap-2">
            <Label htmlFor="chatgpt-name">{t("Name")}</Label>
            <p id="chatgpt-name-hint" className="text-muted-foreground text-xs">
              {t("Use the same name to reconnect; use a different name for another account.")}
            </p>
            <Input
              id="chatgpt-name"
              aria-describedby="chatgpt-name-hint"
              required
              maxLength={120}
              value={state.name}
              disabled={busy}
              onChange={(event) => dispatch({ type: "formChanged", patch: { name: event.target.value } })}
            />
          </div>
          <div className="grid gap-2">
            <Label htmlFor="chatgpt-model">{t("Model (optional)")}</Label>
            <p id="chatgpt-model-hint" className="text-muted-foreground text-xs">
              {t("Leave empty to use a model available to your account.")}
            </p>
            <Input
              id="chatgpt-model"
              className="font-mono"
              aria-describedby="chatgpt-model-hint"
              value={state.model}
              maxLength={200}
              disabled={busy}
              spellCheck={false}
              onChange={(event) => dispatch({ type: "formChanged", patch: { model: event.target.value } })}
            />
          </div>
          <p className="text-muted-foreground text-xs">
            {t("Open local ARTEX at 127.0.0.1 or localhost on this computer to connect.")}
          </p>
          {state.phase === "pending" && (
            <div className="grid gap-2 rounded-lg border p-3">
              <Button asChild>
                <a ref={signInLink} href={state.authorizationURL} target="_blank" rel="noopener noreferrer">
                  {t("Continue with ChatGPT")} <ExternalLinkIcon aria-hidden="true" />
                </a>
              </Button>
              <p className="text-muted-foreground text-xs">
                {t("Sign in and authorize ARTEX in the new tab, then return here. Waiting for authorization…")}
              </p>
            </div>
          )}
          <p role="alert" className="text-destructive text-sm empty:hidden">
            {state.error}
          </p>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => changeOpen(false)}>
              {t("Cancel")}
            </Button>
            {state.phase !== "pending" && (
              <Button ref={retryButton} type="submit" disabled={busy || !state.name.trim()}>
                {state.phase === "starting" && <Loader2Icon className="animate-spin" aria-hidden="true" />}
                {submitLabel}
              </Button>
            )}
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
