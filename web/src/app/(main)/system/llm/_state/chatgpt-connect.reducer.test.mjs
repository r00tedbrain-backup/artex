import {
  CHATGPT_LOGIN_MAX_MS,
  chatGPTAuthorizationURL,
  chatGPTConnectReducer,
  chatGPTLoginDeadline,
  chatGPTPollInterval,
  initialChatGPTConnectState,
} from "./chatgpt-connect.reducer.ts";
import assert from "node:assert/strict";
import test from "node:test";

test("new connections have a subscription name and no guessed model", () => {
  assert.equal(initialChatGPTConnectState.name, "ChatGPT subscription");
  assert.equal(initialChatGPTConnectState.model, "");
  const edited = chatGPTConnectReducer(initialChatGPTConnectState, {
    type: "formChanged",
    patch: { name: "My account", model: "chosen-model" },
  });
  assert.equal(edited.model, "chosen-model");
  assert.equal(chatGPTConnectReducer(edited, { type: "reset" }), initialChatGPTConnectState);
});

test("waiting locks the form; terminal states remove the link and retry preserves the form", () => {
  const edited = chatGPTConnectReducer(initialChatGPTConnectState, {
    type: "formChanged",
    patch: { name: "My account" },
  });
  const started = chatGPTConnectReducer(edited, { type: "started" });
  assert.equal(chatGPTConnectReducer(started, { type: "formChanged", patch: { model: "ignored" } }), started);
  const pending = chatGPTConnectReducer(started, {
    type: "waiting",
    authorizationURL: "https://auth.openai.com/api/accounts/authorize?state=example",
  });
  assert.equal(chatGPTConnectReducer(pending, { type: "formChanged", patch: { name: "ignored" } }), pending);
  for (const phase of ["failed", "expired"]) {
    const stopped = chatGPTConnectReducer(pending, { type: "stopped", phase, error: phase });
    assert.equal(stopped.authorizationURL, "");
    assert.equal(stopped.error, phase);
    const retried = chatGPTConnectReducer(stopped, { type: "started" });
    assert.equal(retried.name, "My account");
    assert.equal(retried.model, "");
    assert.equal(retried.error, "");
    assert.equal(retried.authorizationURL, "");
  }
});

test("poll intervals respect server slowdowns, round up, and never go below three seconds", () => {
  for (const interval of [0, 1, 2.9, 3]) assert.equal(chatGPTPollInterval(interval), 3000);
  assert.equal(chatGPTPollInterval(5), 5000);
  assert.equal(chatGPTPollInterval(5.0001), 5001);
  for (const interval of [undefined, -1, NaN, Infinity]) assert.equal(chatGPTPollInterval(interval, 5000), 5000);
  assert.equal(chatGPTPollInterval(undefined), 3000);
});

test("expiry respects the server lifetime and caps the entire attempt at ten minutes", () => {
  const started = 1000;
  const now = 4000;
  assert.equal(chatGPTLoginDeadline(60, started, now), now + 60_000);
  assert.equal(chatGPTLoginDeadline(1200, started, now), started + CHATGPT_LOGIN_MAX_MS);
  for (const expiresIn of [0, -1, NaN, Infinity]) {
    assert.equal(chatGPTLoginDeadline(expiresIn, started, now), now);
  }
  assert.ok(chatGPTLoginDeadline(60, started, started + CHATGPT_LOGIN_MAX_MS + 1) < started + CHATGPT_LOGIN_MAX_MS + 1);
});

test("authorization links allow only the official HTTPS origin and exact authorization path", () => {
  const url =
    "https://auth.openai.com/api/accounts/authorize?client_id=example&state=state&redirect_uri=http%3A%2F%2F127.0.0.1%3A1455%2Fauth%2Fcallback";
  assert.equal(chatGPTAuthorizationURL(url), url);
  assert.equal(
    chatGPTAuthorizationURL("https://AUTH.OPENAI.COM:443/api/accounts/authorize"),
    "https://auth.openai.com/api/accounts/authorize",
  );
  for (const invalid of [
    "https://example.test/api/accounts/authorize",
    "https://auth.openai.com.example.test/api/accounts/authorize",
    "https://login.auth.openai.com/api/accounts/authorize",
    "https://auth.openai.com./api/accounts/authorize",
    "http://auth.openai.com/api/accounts/authorize",
    "https://auth.openai.com:444/api/accounts/authorize",
    "https://auth.openai.com/oauth/authorize",
    "https://auth.openai.com/api/accounts/authorize/",
    "https://auth.openai.com/api/accounts/authorize/extra",
    "https://auth.openai.com/api/accounts/Authorize",
    "/api/accounts/authorize",
    "javascript:alert(1)",
    "not a URL",
    "",
  ]) {
    assert.equal(chatGPTAuthorizationURL(invalid), undefined, invalid);
  }
});

test("authorization links refuse credentials and even empty fragments", () => {
  for (const invalid of [
    "https://user@auth.openai.com/api/accounts/authorize",
    "https://:password@auth.openai.com/api/accounts/authorize",
    "https://user:password@auth.openai.com/api/accounts/authorize",
    "https://auth.openai.com/api/accounts/authorize#fragment",
    "https://auth.openai.com/api/accounts/authorize#",
    "https://auth.openai.com/api/accounts/authorize?state=example#",
  ]) {
    assert.equal(chatGPTAuthorizationURL(invalid), undefined, invalid);
  }
  const encodedHash = "https://auth.openai.com/api/accounts/authorize?state=encoded%23value";
  assert.equal(chatGPTAuthorizationURL(encodedHash), encodedHash);
});
