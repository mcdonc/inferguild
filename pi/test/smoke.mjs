// smoke.mjs — the pi extension's contract test (#188, #376, #385).
//
// The extension is TypeScript loaded by an external product, so
// this harness does not stub that product's seams: it loads the
// extension through pi's own jiti loader and alias map (the same
// resolution pi/core uses for user extensions), then drives the
// registered provider through the real compat Models runtime with
// an in-memory credential store and models store, against a stub
// hall on the loopback.
//
// PI_TEST_ROOT must point at an installed
// @earendil-works/pi-coding-agent. scripts/pi-lane.sh installs a
// pinned one and sets it; a local checkout of pi can be pointed at
// the same way.
//
// What is covered: keyless registration with the /login door,
// registration with no hall at all, login minting the app key from
// the member token and storing it (the label `pi` on the mint, the
// member token never stored), login asking for the hall when none is
// configured and persisting it to settings.json so the next session
// does not ask again, the guild member config as an optional token
// source (inline token, tokenfile, broken tokenfile falling to the
// prompt) and an optional hall source, a refused member token
// failing at the prompt, the GUILD_TOKEN ambient fallback, offline
// snapshot restore, a dead hall keeping the snapshot, a refused
// catalog read and a garbage or non-JSON catalog answer surfacing
// in the refresh result (the picker's "Could not refresh
// inferguild" line) while the snapshot stands, an empty served set
// staying transient and error-free, a cancelled refresh staying
// error-free (and resolving, never rejecting, when cancelled
// mid-fetch), a store an older extension poisoned restoring
// clean across id, name, and label, the
// settings.json hall, a broken apiKeyFile, tokenFile refusal, an
// aborted login never resolving with a credential, an unreachable
// hall reported as not answering, a re-login minting a fresh key,
// the member token never becoming the ambient key, a hall-less
// session restoring the snapshot's own baseUrl and chatting against
// it, terminal escapes in a wire id never reaching the model, and
// one end-to-end chat request proving the stored key reaches the
// wire as the Authorization header and max_tokens rides the request
// the engine reads.
//
// What is not covered here: pi's own dialog rendering, the
// logout/revoke lifecycle on the hall side, and anything the guild
// binary does — the Go lanes own those.
import assert from "node:assert/strict";
import { createServer } from "node:http";
import {
  existsSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";

const PI_ROOT = process.env.PI_TEST_ROOT;
if (!PI_ROOT) {
  console.error(
    "smoke.mjs: PI_TEST_ROOT must point at an installed " +
      "@earendil-works/pi-coding-agent (scripts/pi-lane.sh sets it)",
  );
  process.exit(2);
}
const EXT = fileURLToPath(new URL("../extensions/inferguild.ts", import.meta.url));

/** jiti's ESM entry, wherever npm put it: a global install nests it
 * under the pi package, an npm install hoists it to the install
 * root. */
function jitiEntry() {
  const candidates = [
    join(PI_ROOT, "node_modules/jiti/lib/jiti.mjs"),
    join(PI_ROOT, "../../jiti/lib/jiti.mjs"),
  ];
  const found = candidates.find((p) => existsSync(p));
  if (!found) {
    console.error(`smoke.mjs: no jiti under or beside ${PI_ROOT}`);
    process.exit(2);
  }
  return found;
}

const { createJiti } = await import(jitiEntry());

// ---- the stub hall ----
let servedSet = [
  {
    id: "mock-8b-q4",
    label: "mock · 1 nodes hot · queue 0",
    rank: 12,
    "x-guild-reasoning": true,
    "x-guild-context": 262144,
    "x-guild-max-output-tokens": 8192,
  },
  { id: "tiny-3b", "x-guild-context": 16384 },
];
let hallUp = true;
/** When nonzero, /v1/models waits this long before answering, so a
 * refresh can be cancelled mid-fetch. */
let modelsDelayMs = 0;
/** When set, /v1/models answers this raw body verbatim — a 200
 * that is not JSON, like a captive portal's HTML. */
let rawModelsBody = null;
const seenAuth = [];
const chatRequests = [];
// The member API's credential space (#385): the member tokens
// POST /tokens accepts, the app keys the OpenAI-facing endpoints
// accept (the legacy `good-key` plus every key this hall mints),
// and the mints seen so far.
const memberTokens = new Set(["mt_member1", "mt_member2"]);
const appKeys = new Set(["good-key"]);
/** Keys the hall has revoked: the mint still happened, the stub
 * just refuses them now. */
const revokedKeys = new Set();
const mints = [];
const bearerOf = (req) => (req.headers.authorization ?? "").replace(/^Bearer /, "");
const hall = createServer(async (req, res) => {
  if (!hallUp) {
    res.destroy();
    return;
  }
  seenAuth.push(req.headers.authorization);
  if (req.url === "/v1/models") {
    if (modelsDelayMs > 0) {
      await new Promise((r) => setTimeout(r, modelsDelayMs));
    }
    if (appKeys.has(bearerOf(req)) && !revokedKeys.has(bearerOf(req))) {
      if (rawModelsBody !== null) {
        res.writeHead(200, { "content-type": "text/html" });
        res.end(rawModelsBody);
        return;
      }
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ data: servedSet }));
    } else {
      res.writeHead(401, { "content-type": "application/json" });
      res.end(JSON.stringify({ detail: "unknown api key" }));
    }
    return;
  }
  if (req.method === "POST" && req.url === "/tokens") {
    const chunks = [];
    req.on("data", (c) => chunks.push(c));
    req.on("end", () => {
      if (!memberTokens.has(bearerOf(req))) {
        res.writeHead(401, { "content-type": "application/json" });
        res.end(JSON.stringify({ detail: "unknown member token" }));
        return;
      }
      let body;
      try {
        body = JSON.parse(Buffer.concat(chunks).toString());
      } catch {
        res.writeHead(400, { "content-type": "application/json" });
        res.end(JSON.stringify({ detail: "malformed body" }));
        return;
      }
      mints.push({ auth: req.headers.authorization, label: body.label });
      const key = `sk_minted_${mints.length}`;
      appKeys.add(key);
      res.writeHead(201, { "content-type": "application/json" });
      res.end(JSON.stringify({ member: "cy", label: body.label, token: key }));
    });
    return;
  }
  if (req.method === "POST" && req.url === "/v1/chat/completions") {
    const chunks = [];
    req.on("data", (c) => chunks.push(c));
    req.on("end", () => {
      if (!appKeys.has(bearerOf(req))) {
        res.writeHead(401, { "content-type": "application/json" });
        res.end(JSON.stringify({ detail: "unknown api key" }));
        return;
      }
      chatRequests.push(JSON.parse(Buffer.concat(chunks).toString()));
      res.writeHead(200, { "content-type": "text/event-stream" });
      const chunk = (delta, finishReason) =>
        `data: ${JSON.stringify({
          id: "chatcmpl-1",
          object: "chat.completion.chunk",
          created: 1,
          model: "mock-8b-q4",
          choices: [{ index: 0, delta, ...(finishReason ? { finish_reason: finishReason } : {}) }],
        })}\n\n`;
      res.write(chunk({ role: "assistant", content: "hello guild" }));
      res.write(chunk({}, "stop"));
      res.write("data: [DONE]\n\n");
      res.end();
    });
    return;
  }
  res.writeHead(404);
  res.end("{}");
});
await new Promise((r) => hall.listen(0, "127.0.0.1", r));
const HALL_URL = `http://127.0.0.1:${hall.address().port}`;

// ---- the extension, loaded the way pi loads it ----
const jiti = createJiti(import.meta.url, {
  moduleCache: false,
  alias: {
    "@earendil-works/pi-coding-agent": PI_ROOT + "/dist/index.js",
    "@earendil-works/pi-ai": PI_ROOT + "/dist/core/extensions/pi-ai-extension-view.js",
  },
});
const view = await import(PI_ROOT + "/dist/core/extensions/pi-ai-extension-view.js");
const { createModels, InMemoryCredentialStore, InMemoryModelsStore } = view;

function freshAgentDir(settings) {
  const dir = mkdtempSync(join(tmpdir(), "pi-ext-"));
  if (settings) {
    writeFileSync(join(dir, "settings.json"), JSON.stringify(settings));
  }
  return dir;
}

/** Reset the extension's input environment: a fresh agent dir
 * (optionally carrying settings.json), an empty XDG config home so
 * no guild config leaks in from the machine running the tests, and
 * the GUILD_* variables set or unset as the test asks. */
function resetEnv({
  settings = null,
  guildHall = HALL_URL,
  guildToken = null,
} = {}) {
  process.env.PI_CODING_AGENT_DIR = freshAgentDir(settings);
  process.env.XDG_CONFIG_HOME = mkdtempSync(join(tmpdir(), "pi-ext-xdg-"));
  if (guildHall) process.env.GUILD_HALL = guildHall;
  else delete process.env.GUILD_HALL;
  if (guildToken) process.env.GUILD_TOKEN = guildToken;
  else delete process.env.GUILD_TOKEN;
}

/** Write the guild member config under the current XDG_CONFIG_HOME. */
function writeGuildConfig(body) {
  const dir = join(process.env.XDG_CONFIG_HOME, "guild");
  mkdirSync(dir, { recursive: true });
  writeFileSync(join(dir, "config.yaml"), body);
}

/** Load the extension with a stub pi runtime and return what it
 * registered. The factory reads settings.json, the guild config,
 * and the environment at call time, so each call sees the current
 * PI_CODING_AGENT_DIR / XDG_CONFIG_HOME / GUILD_* values. */
async function loadExtension() {
  const registrations = [];
  const pi = { registerProvider: (arg) => registrations.push(arg) };
  const factory = await jiti.import(EXT, { default: true });
  factory(pi);
  return registrations;
}

/** A login interaction that answers the hall prompt with `hall` and
 * the member-token prompt with `token`, recording every prompt. */
const scriptedHallLogin = (hall, token) => {
  const prompts = [];
  const events = [];
  const controller = new AbortController();
  return {
    prompts,
    events,
    controller,
    interaction: {
      signal: controller.signal,
      prompt: async (p) => {
        prompts.push(p);
        return p.type === "text" ? hall : token;
      },
      notify: (e) => events.push(e),
    },
  };
};

/** A login interaction whose prompt always answers `answer`. */
const scriptedLogin = (answer) => {
  const prompts = [];
  const events = [];
  const controller = new AbortController();
  return {
    prompts,
    events,
    controller,
    interaction: {
      signal: controller.signal,
      prompt: async (p) => {
        prompts.push(p);
        return answer;
      },
      notify: (e) => events.push(e),
    },
  };
};

// Shared stores: state survives across Models instances the way
// pi's auth.json and models store do across sessions.
const credentials = new InMemoryCredentialStore();
const modelsStore = new InMemoryModelsStore();

// ---------- 1: hall via env, no key — registers keyless ----------
resetEnv();
{
  const [provider] = await loadExtension();
  assert.ok(provider, "provider registered");
  assert.equal(provider.id, "inferguild");
  assert.equal(typeof provider.auth.apiKey.login, "function", "the /login door exists");
  const models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  assert.equal(await models.getAuth("inferguild"), undefined, "keyless is not configured");
  await models.refresh({ force: true, allowNetwork: true });
  assert.equal(models.getModels("inferguild").length, 0, "no models without a key");
  console.log("ok 1 — keyless registration, /login door present");
}

// ---------- 2: login mints the key; the member token is not kept ----------
{
  resetEnv();
  const [provider] = await loadExtension();
  const models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  const { interaction, prompts, events } = scriptedLogin("mt_member1");
  const credential = await models.login("inferguild", "api_key", interaction);
  // The prompt type is secret; pi's CLI masks it. The TUI does not
  // mask login prompts for any provider — the docs say so.
  assert.deepEqual(prompts.map((p) => p.type), ["secret"]);
  assert.deepEqual(credential, { type: "api_key", key: "sk_minted_1" });
  assert.equal(mints.length, 1, "the login minted once");
  assert.equal(mints[0].label, "pi", "the mint carries the pi label");
  assert.equal(mints[0].auth, "Bearer mt_member1", "the mint carries the member token");
  assert.ok(events.some((e) => e.type === "progress"), "the mint shows progress");
  const auth = await models.getAuth("inferguild");
  assert.equal(auth.auth.apiKey, "sk_minted_1");
  assert.equal(auth.auth.baseUrl, HALL_URL + "/v1");
  assert.equal(auth.source, "stored credential");
  const stored = await credentials.read("inferguild");
  assert.deepEqual(stored, { type: "api_key", key: "sk_minted_1" });
  assert.ok(
    !JSON.stringify(stored).includes("mt_member1"),
    "the member token is transient — pi stores the app key only",
  );
  await models.refresh({ force: true, allowNetwork: true });
  const listed = models.getModels("inferguild");
  assert.equal(listed.length, 2);
  const first = listed.find((m) => m.id === "mock-8b-q4");
  assert.equal(first.api, "openai-completions");
  assert.equal(first.provider, "inferguild");
  assert.equal(first.baseUrl, HALL_URL + "/v1");
  assert.equal(first.reasoning, true);
  assert.equal(first.contextWindow, 262144);
  assert.equal(first.maxTokens, 8192);
  assert.equal(first.label, "mock · 1 nodes hot · queue 0 · 256K");
  assert.equal(first.rank, 9, "rank clamped to the search cap");
  assert.deepEqual(first.cost, { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 });
  assert.equal(first.compat.maxTokensField, "max_tokens");
  const second = listed.find((m) => m.id === "tiny-3b");
  assert.equal(second.contextWindow, 16384);
  assert.equal(second.label, "16K", "no wire label: the window suffix alone");
  assert.equal(seenAuth.at(-1), "Bearer sk_minted_1", "the catalog fetch carries the minted key");
  console.log("ok 2 — login mints the key; refresh maps the served set; the member token is not stored");
}

// ---------- 3: a refused member token fails at login ----------
{
  resetEnv();
  const [provider] = await loadExtension();
  const models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  const { interaction } = scriptedLogin("mt_wrong");
  await assert.rejects(
    () => models.login("inferguild", "api_key", interaction),
    /the hall refused the member token: 401 .*unknown member token/,
  );
  console.log("ok 3 — a refused member token fails at the prompt, not at first use");
}

// ---------- 4: an aborted login never resolves with a credential ----------
{
  resetEnv();
  const [provider] = await loadExtension();
  // Called directly, not through Models.login: the extension must
  // own the invariant itself, not lean on pi's abort race.
  const controller = new AbortController();
  const login = provider.auth.apiKey.login({
    signal: controller.signal,
    prompt: async () => {
      controller.abort(); // Esc pressed right after submitting the token
      return "mt_member1";
    },
    notify: () => {},
  });
  await assert.rejects(() => login, /Login cancelled/);
  console.log("ok 4 — an aborted mint cancels the login, saves nothing");
}

// ---------- 5: an unreachable hall is not a refused token ----------
{
  resetEnv({ guildHall: "http://127.0.0.1:1" }); // nothing listens
  const [provider] = await loadExtension();
  const { interaction } = scriptedLogin("mt_member1");
  await assert.rejects(
    () => provider.auth.apiKey.login(interaction),
    /the hall did not answer/,
  );
  console.log("ok 5 — an unreachable hall reads as not answering, not refused");
}

// ---------- 6: ambient GUILD_TOKEN under no stored credential ----------
{
  const freshCreds = new InMemoryCredentialStore();
  resetEnv({ guildToken: "good-key" });
  const [provider] = await loadExtension();
  const models = createModels({ credentials: freshCreds, modelsStore: new InMemoryModelsStore() });
  models.setProvider(provider);
  const auth = await models.getAuth("inferguild");
  assert.equal(auth.auth.apiKey, "good-key");
  assert.equal(auth.source, "GUILD_TOKEN");
  await models.refresh({ force: true, allowNetwork: true });
  assert.equal(models.getModels("inferguild").length, 2);
  console.log("ok 6 — the GUILD_TOKEN fallback still works");
}

// ---------- 7: offline start restores the snapshot ----------
{
  resetEnv();
  const [provider] = await loadExtension();
  const models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  await models.refresh({ allowNetwork: false });
  const restored = models.getModels("inferguild");
  assert.equal(restored.length, 2, "the snapshot restores without network");
  assert.equal(
    restored.find((m) => m.id === "mock-8b-q4").label,
    "mock · 1 nodes hot · queue 0 · 256K",
  );
  console.log("ok 7 — an offline start restores the last-known catalog");
}

// ---------- 8: a dead hall keeps the snapshot standing, and says so ----------
{
  hallUp = false;
  resetEnv();
  const [provider] = await loadExtension();
  const models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  const result = await models.refresh({ force: true, allowNetwork: true });
  assert.equal(models.getModels("inferguild").length, 2, "the last-known catalog stands");
  const refreshError = result.errors.get("inferguild");
  assert.ok(refreshError, "a dead hall is a failure the refresh result carries");
  assert.match(
    refreshError.message,
    /the hall did not answer/,
    "pi shows 'Could not refresh inferguild' instead of a success line",
  );
  hallUp = true;
  console.log("ok 8 — a fetch failure keeps the persisted snapshot and surfaces the error");
}

// ---------- 9: an empty served set is transient, not remembered, not a failure ----------
{
  servedSet = [];
  resetEnv();
  const [provider] = await loadExtension();
  const models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  const result = await models.refresh({ force: true, allowNetwork: true });
  assert.equal(models.getModels("inferguild").length, 0, "the live picker empties");
  assert.equal(
    result.errors.size,
    0,
    "no hot nodes is a transient state, not a failure the member must clear",
  );
  const stored = await modelsStore.read("inferguild");
  assert.equal(stored.models.length, 2, "the snapshot is not overwritten by the empty set");
  servedSet = [
    {
      id: "mock-8b-q4",
      label: "mock · 1 nodes hot · queue 0",
      rank: 12,
      "x-guild-reasoning": true,
      "x-guild-context": 262144,
      "x-guild-max-output-tokens": 8192,
    },
    { id: "tiny-3b", "x-guild-context": 16384 },
  ];
  console.log("ok 9 — an empty served set empties the picker, keeps the snapshot, stays quiet");
}

// ---------- 10: settings.json hall, no key ----------
{
  resetEnv({ settings: { inferguild: { hall: HALL_URL } }, guildHall: null });
  const [provider] = await loadExtension();
  assert.equal(provider.baseUrl, HALL_URL + "/v1");
  console.log("ok 10 — a settings.json hall registers the provider");
}

// ---------- 11: a broken apiKeyFile registers keyless ----------
{
  resetEnv({
    settings: { inferguild: { hall: HALL_URL, apiKeyFile: "/nonexistent/key" } },
    guildHall: null,
  });
  const errors = [];
  const orig = console.error;
  console.error = (...a) => errors.push(a.join(" "));
  try {
    const [provider] = await loadExtension();
    assert.ok(provider, "registers despite the broken file");
    assert.ok(
      errors.some((e) => e.includes("did not read") && e.includes("/login inferguild")),
      errors.join(" | "),
    );
  } finally {
    console.error = orig;
  }
  console.log("ok 11 — a broken apiKeyFile: keyless registration, /login in the error");
}

// ---------- 12: tokenFile refused by name ----------
{
  resetEnv({
    settings: { inferguild: { hall: HALL_URL, tokenFile: "/tmp/x" } },
    guildHall: null,
  });
  const registered = await loadExtension();
  assert.equal(registered.length, 0, "tokenFile refuses registration");
  console.log("ok 12 — tokenFile still refused");
}

// ---------- 13: no hall anywhere — still registers, keyless ----------
{
  resetEnv({ guildHall: null });
  const [provider] = await loadExtension();
  assert.ok(provider, "the extension registers even with no hall (#385)");
  assert.equal(provider.id, "inferguild");
  assert.equal(provider.baseUrl, undefined, "no hall: no baseUrl yet");
  const models = createModels({ credentials: new InMemoryCredentialStore(), modelsStore: new InMemoryModelsStore() });
  models.setProvider(provider);
  assert.equal(await models.getAuth("inferguild"), undefined, "keyless is not configured");
  console.log("ok 13 — no hall: registers keyless, /login door present");
}

// ---------- 14: chat end to end — the stored key reaches the wire ----------
{
  resetEnv();
  const [provider] = await loadExtension();
  const models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  await models.refresh({ allowNetwork: false }); // restore the snapshot into the fresh provider
  const model = models.getModel("inferguild", "mock-8b-q4");
  assert.ok(model, "the model is selectable");
  const answer = await models.completeSimple(model, {
    messages: [{ role: "user", content: "hello" }],
  });
  assert.ok(
    answer.content.some((b) => b.type === "text" && b.text === "hello guild"),
    "the streamed reply parses",
  );
  assert.equal(chatRequests.length, 1);
  assert.equal(seenAuth.at(-1), "Bearer sk_minted_1", "chat carries the minted key");
  assert.equal(chatRequests[0].max_tokens, 8192, "max_tokens rides the field the engine reads");
  assert.equal(chatRequests[0].stream, true);
  console.log("ok 14 — chat: the stored key authorizes, max_tokens rides the wire");
}

// ---------- 15: the guild config registers the hall; login needs no input ----------
{
  resetEnv({ guildHall: null });
  writeGuildConfig(`hall: ${HALL_URL}\ntoken: mt_member2\n`);
  const [provider] = await loadExtension();
  assert.ok(provider, "the config's hall registers the provider");
  assert.equal(provider.baseUrl, HALL_URL + "/v1");
  const models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  const { interaction, prompts } = scriptedLogin("SHOULD_NOT_ASK");
  const credential = await models.login("inferguild", "api_key", interaction);
  assert.deepEqual(prompts, [], "the config's token is zero-input");
  assert.deepEqual(credential, { type: "api_key", key: "sk_minted_2" });
  assert.equal(mints.at(-1).auth, "Bearer mt_member2");
  console.log("ok 15 — the guild config: hall registers, token mints, zero input");
}

// ---------- 16: the config's tokenfile supplies the member token ----------
{
  resetEnv({ guildHall: null });
  const tokenPath = join(process.env.XDG_CONFIG_HOME, "guild", "token");
  writeGuildConfig(`hall: ${HALL_URL}\ntokenfile: ${tokenPath}\n`); // makes the guild dir
  writeFileSync(tokenPath, "mt_member1\n"); // trailing newline: trimmed
  const [provider] = await loadExtension();
  const models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  const { interaction, prompts } = scriptedLogin("SHOULD_NOT_ASK");
  const credential = await models.login("inferguild", "api_key", interaction);
  assert.deepEqual(prompts, [], "the tokenfile is zero-input too");
  assert.deepEqual(credential, { type: "api_key", key: "sk_minted_3" });
  assert.equal(mints.at(-1).auth, "Bearer mt_member1");
  console.log("ok 16 — the config's tokenfile mints without a prompt");
}

// ---------- 17: the hall's sources — settings beats config, config beats env ----------
{
  resetEnv({
    settings: { inferguild: { hall: "http://127.0.0.1:9" } },
    guildHall: "http://127.0.0.1:10",
  });
  writeGuildConfig(`hall: ${HALL_URL}\n`);
  const [provider] = await loadExtension();
  assert.equal(
    provider.baseUrl,
    "http://127.0.0.1:9/v1",
    "the settings block wins over the guild config",
  );
  // And the config beats the variable: drop the settings block.
  process.env.PI_CODING_AGENT_DIR = freshAgentDir(null);
  process.env.GUILD_HALL = "http://127.0.0.1:10";
  const [provider2] = await loadExtension();
  assert.equal(
    provider2.baseUrl,
    HALL_URL + "/v1",
    "the guild config wins over GUILD_HALL, as the CLI gives it",
  );
  console.log("ok 17 — settings.json > guild config > GUILD_HALL");
}

// ---------- 18: a config hall with no token falls to the prompt ----------
{
  resetEnv({ guildHall: null });
  writeGuildConfig(`hall: ${HALL_URL}\n`);
  const [provider] = await loadExtension();
  const models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  const { interaction, prompts } = scriptedLogin("mt_member1");
  const credential = await models.login("inferguild", "api_key", interaction);
  assert.equal(prompts.length, 1, "no config token: the secret prompt");
  assert.equal(prompts[0].type, "secret");
  assert.match(prompts[0].message, /member token/i);
  assert.deepEqual(credential, { type: "api_key", key: "sk_minted_4" });
  console.log("ok 18 — no config token: the prompt path mints");
}

// ---------- 19: a re-login mints a fresh key ----------
{
  resetEnv();
  const [provider] = await loadExtension();
  const models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  const first = scriptedLogin("mt_member1");
  assert.deepEqual(await models.login("inferguild", "api_key", first.interaction), {
    type: "api_key",
    key: "sk_minted_5",
  });
  const second = scriptedLogin("mt_member1");
  assert.deepEqual(await models.login("inferguild", "api_key", second.interaction), {
    type: "api_key",
    key: "sk_minted_6",
  });
  const stored = await credentials.read("inferguild");
  assert.deepEqual(stored, { type: "api_key", key: "sk_minted_6" }, "the fresh key replaces the stored one");
  console.log("ok 19 — a re-login after a revoke mints a fresh key");
}

// ---------- 20: the member token never becomes the ambient key ----------
{
  resetEnv({ guildHall: null });
  writeGuildConfig(`hall: ${HALL_URL}\ntoken: mt_member2\n`);
  const [provider] = await loadExtension();
  const models = createModels({
    credentials: new InMemoryCredentialStore(),
    modelsStore: new InMemoryModelsStore(),
  });
  models.setProvider(provider);
  assert.equal(
    await models.getAuth("inferguild"),
    undefined,
    "the member token is not an app key: keyless until login mints",
  );
  console.log("ok 20 — the config's member token stays out of the ambient key slot");
}

// ---------- 21: a broken tokenfile falls to the prompt ----------
{
  resetEnv({ guildHall: null });
  writeGuildConfig(`hall: ${HALL_URL}\ntokenfile: /nonexistent/token\n`);
  const errors = [];
  const orig = console.error;
  console.error = (...a) => errors.push(a.join(" "));
  let credential;
  try {
    const [provider] = await loadExtension();
    const models = createModels({ credentials, modelsStore });
    models.setProvider(provider);
    const { interaction, prompts } = scriptedLogin("mt_member1");
    credential = await models.login("inferguild", "api_key", interaction);
    assert.equal(prompts.length, 1, "the broken tokenfile falls to the prompt");
  } finally {
    console.error = orig;
  }
  assert.ok(
    errors.some((e) => e.includes("tokenfile") && e.includes("did not read")),
    errors.join(" | "),
  );
  assert.deepEqual(credential, { type: "api_key", key: "sk_minted_7" });
  console.log("ok 21 — a broken tokenfile warns and falls to the prompt");
}

// ---------- 22: the config read: comments, quotes, comment-only values ----------
{
  resetEnv({ guildHall: null });
  const tokenPath = join(process.env.XDG_CONFIG_HOME, "guild", "token");
  // Config A: the hall and the tokenfile carry trailing comments;
  // the token is a comment-only value, so it stays unset and the
  // tokenfile carries the member token.
  writeGuildConfig(
    `hall: ${HALL_URL}  # the guildhall\n` +
      `token: # none inline\n` +
      `tokenfile: ${tokenPath}  # mt_member1 waits here\n`,
  );
  writeFileSync(tokenPath, "mt_member1\n");
  let [provider] = await loadExtension();
  assert.equal(provider.baseUrl, HALL_URL + "/v1", "the hall read past its comment");
  let models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  let { interaction, prompts } = scriptedLogin("SHOULD_NOT_ASK");
  let credential = await models.login("inferguild", "api_key", interaction);
  assert.deepEqual(prompts, [], "the tokenfile path is zero-input");
  assert.deepEqual(credential, { type: "api_key", key: "sk_minted_8" });
  assert.equal(mints.at(-1).auth, "Bearer mt_member1");
  // Config B: a quoted token with a trailing comment.
  writeGuildConfig(`hall: ${HALL_URL}\ntoken: "mt_member2"  # from guild join\n`);
  [provider] = await loadExtension();
  models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  ({ interaction, prompts } = scriptedLogin("SHOULD_NOT_ASK"));
  credential = await models.login("inferguild", "api_key", interaction);
  assert.deepEqual(prompts, [], "the quoted token is zero-input too");
  assert.deepEqual(credential, { type: "api_key", key: "sk_minted_9" });
  assert.equal(mints.at(-1).auth, "Bearer mt_member2");
  console.log("ok 22 — the config read: trailing comments, quoted values, comment-only tokens");
}

// ---------- 23: no hall configured — login asks, mints, and persists the hall ----------
{
  resetEnv({ guildHall: null });
  const [provider] = await loadExtension();
  assert.equal(provider.baseUrl, undefined, "hall-less at registration");
  const models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  const { interaction, prompts } = scriptedHallLogin(HALL_URL, "mt_member1");
  const credential = await models.login("inferguild", "api_key", interaction);
  assert.deepEqual(
    prompts.map((p) => p.type),
    ["text", "secret"],
    "login asks the hall first, then the member token",
  );
  assert.match(prompts[0].message, /hall/i);
  assert.deepEqual(credential, { type: "api_key", key: "sk_minted_10" });
  assert.equal(mints.at(-1).auth, "Bearer mt_member1");
  assert.equal(mints.at(-1).label, "pi");
  // The hall was persisted to settings.json, and the provider
  // adopted it for this session.
  const settingsPath = join(process.env.PI_CODING_AGENT_DIR, "settings.json");
  const settings = JSON.parse(readFileSync(settingsPath, "utf8"));
  assert.equal(settings.inferguild.hall, HALL_URL, "the hall is remembered");
  assert.ok(
    !JSON.stringify(settings).includes("mt_member1"),
    "settings.json carries the hall but never the member token",
  );
  assert.equal(provider.baseUrl, HALL_URL + "/v1", "the session adopts the hall");
  // The catalog refresh now works against the learned hall.
  await models.refresh({ force: true, allowNetwork: true });
  assert.equal(models.getModels("inferguild").length, 2);
  console.log("ok 23 — no hall: login asks, mints, and persists the hall to settings.json");
}

// ---------- 24: the next session finds the persisted hall — no hall prompt ----------
{
  // Same agent dir as test 23 (settings.json now carries the hall);
  // a fresh load simulates the next pi session.
  const [provider] = await loadExtension();
  assert.equal(provider.baseUrl, HALL_URL + "/v1", "the persisted hall registers");
  const models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  const { interaction, prompts } = scriptedHallLogin("SHOULD_NOT_ASK", "mt_member2");
  await models.login("inferguild", "api_key", interaction);
  assert.deepEqual(
    prompts.map((p) => p.type),
    ["secret"],
    "the hall is known: only the member token is asked",
  );
  console.log("ok 24 — the next session finds the hall without asking");
}

// ---------- 25: an aborted login that asked for the hall persists nothing ----------
{
  resetEnv({ guildHall: null });
  const [provider] = await loadExtension();
  const controller = new AbortController();
  const prompts = [];
  const login = provider.auth.apiKey.login({
    signal: controller.signal,
    prompt: async (p) => {
      prompts.push(p);
      if (p.type === "secret") controller.abort(); // Esc after submitting the token
      return p.type === "text" ? HALL_URL : "mt_member1";
    },
    notify: () => {},
  });
  await assert.rejects(() => login, /Login cancelled/);
  assert.deepEqual(
    prompts.map((p) => p.type),
    ["text", "secret"],
    "the hall was asked before the cancel",
  );
  const settingsPath = join(process.env.PI_CODING_AGENT_DIR, "settings.json");
  const persisted = existsSync(settingsPath)
    ? JSON.parse(readFileSync(settingsPath, "utf8"))
    : null;
  assert.ok(
    persisted === null || !persisted.inferguild?.hall,
    "an aborted login leaves no hall in settings.json",
  );
  console.log("ok 25 — an aborted login that asked for the hall persists nothing");
}

// ---------- 26: an indented hall: is not this file's hall — login asks instead ----------
{
  resetEnv({ guildHall: null });
  // A nested `hall:` the guild CLI would reject. The extension must
  // ignore it rather than send the member token to that address.
  writeGuildConfig("profiles:\n  work:\n    hall: http://127.0.0.1:9\n");
  const [provider] = await loadExtension();
  assert.equal(
    provider.baseUrl,
    undefined,
    "a nested hall: is ignored, so no hall at registration",
  );
  const models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  const { interaction, prompts } = scriptedHallLogin(HALL_URL, "mt_member1");
  const credential = await models.login("inferguild", "api_key", interaction);
  assert.equal(prompts[0].type, "text", "login asks for the hall instead");
  assert.equal(mints.at(-1).auth, "Bearer mt_member1", "the real member token minted");
  assert.deepEqual(credential, { type: "api_key", key: "sk_minted_12" });
  console.log("ok 26 — an indented hall: is ignored; login asks instead");
}

// ---------- 27: a settings write that fails does not orphan the minted key ----------
{
  resetEnv({ guildHall: null });
  // Make settings.json a directory so the remember-write fails with
  // EISDIR even for root. The key is already minted, so the login
  // must still hand back the credential.
  mkdirSync(join(process.env.PI_CODING_AGENT_DIR, "settings.json"), {
    recursive: true,
  });
  const [provider] = await loadExtension();
  const models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  const { interaction } = scriptedHallLogin(HALL_URL, "mt_member1");
  const credential = await models.login("inferguild", "api_key", interaction);
  assert.deepEqual(
    credential,
    { type: "api_key", key: "sk_minted_13" },
    "the key is returned despite the failed write",
  );
  console.log("ok 27 — a failed settings write does not orphan the minted key");
}

// ---------- 28: a revoked key refuses the catalog read — and the refresh says so ----------
{
  // Fresh stores: the revoked key must not touch the shared ones.
  const freshCreds = new InMemoryCredentialStore();
  const freshStore = new InMemoryModelsStore();
  resetEnv();
  const [provider] = await loadExtension();
  const models = createModels({ credentials: freshCreds, modelsStore: freshStore });
  models.setProvider(provider);
  const { interaction } = scriptedLogin("mt_member1");
  const credential = await models.login("inferguild", "api_key", interaction);
  // Persist the snapshot while the key still works.
  await models.refresh({ force: true, allowNetwork: true });
  assert.equal(models.getModels("inferguild").length, 2, "the catalog fetched while the key lived");
  // `guild revoke`: the key is dead at the hall, the store still holds it.
  revokedKeys.add(credential.key);
  const result = await models.refresh({ force: true, allowNetwork: true });
  const refreshError = result.errors.get("inferguild");
  assert.ok(refreshError, "a refused catalog read is a failure, not a silent stale list");
  assert.match(
    refreshError.message,
    /the hall refused the catalog read: 401 .* — unknown api key/,
    "the hall's own word rides the error",
  );
  assert.equal(
    models.getModels("inferguild").length,
    2,
    "the last-known catalog stands behind the refusal",
  );
  const stored = await freshStore.read("inferguild");
  assert.equal(stored.models.length, 2, "the persisted snapshot is not overwritten by a refusal");
  revokedKeys.clear();
  console.log("ok 28 — a revoked key: the refresh result carries the refusal, the snapshot stands");
}

// ---------- 29: a garbage catalog answer is a failure, not an empty picker ----------
{
  // 200 with data: null — an answer that is not a served set. The
  // old rule read it as an empty set: the picker emptied and the
  // refresh still reported success.
  servedSet = null;
  resetEnv();
  const [provider] = await loadExtension();
  const models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  const result = await models.refresh({ force: true, allowNetwork: true });
  const refreshError = result.errors.get("inferguild");
  assert.ok(refreshError, "a garbage answer is a failure");
  assert.match(refreshError.message, /the hall's answer is not a served set/);
  assert.equal(
    models.getModels("inferguild").length,
    2,
    "the live list keeps standing — garbage is not \"no hot nodes\"",
  );
  const stored = await modelsStore.read("inferguild");
  assert.equal(stored.models.length, 2, "the persisted snapshot is untouched by garbage");
  // The same read for a 200 whose body is not JSON at all — a
  // captive portal's HTML, say.
  rawModelsBody = "<html>sign in to the airport wifi</html>";
  const htmlResult = await models.refresh({ force: true, allowNetwork: true });
  const htmlError = htmlResult.errors.get("inferguild");
  assert.ok(htmlError, "a non-JSON body is a failure");
  assert.match(htmlError.message, /the hall's answer is not a served set/);
  assert.equal(
    models.getModels("inferguild").length,
    2,
    "the live list still stands behind the non-JSON body",
  );
  rawModelsBody = null;
  servedSet = [
    {
      id: "mock-8b-q4",
      label: "mock · 1 nodes hot · queue 0",
      rank: 12,
      "x-guild-reasoning": true,
      "x-guild-context": 262144,
      "x-guild-max-output-tokens": 8192,
    },
    { id: "tiny-3b", "x-guild-context": 16384 },
  ];
  console.log("ok 29 — a garbage answer: a failure that keeps the live list, not an empty picker");
}

// ---------- 30: the hall gone from every config — the snapshot's own baseUrl carries chat ----------
{
  // The shared stores still hold the snapshot and the stored key;
  // no hall anywhere: settings, guild config, GUILD_HALL all gone.
  // The restore must not hand pi models with no baseUrl: the picker
  // lists them as available (auth resolves), and chat would die
  // inside the stream setup instead of reaching any hall.
  resetEnv({ guildHall: null });
  const [provider] = await loadExtension();
  assert.equal(provider.baseUrl, undefined, "no hall at registration");
  const models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  await models.refresh({ allowNetwork: false });
  const restored = models.getModels("inferguild");
  assert.equal(restored.length, 2, "the snapshot restores without a hall");
  assert.ok(
    restored.every((m) => m.baseUrl === HALL_URL + "/v1"),
    "each model keeps the baseUrl it was persisted with",
  );
  const available = await models.getAvailable("inferguild");
  assert.equal(available.length, 2, "the picker lists them: the stored key still resolves");
  const chatBefore = chatRequests.length;
  const model = models.getModel("inferguild", "mock-8b-q4");
  const answer = await models.completeSimple(model, {
    messages: [{ role: "user", content: "hello" }],
  });
  assert.ok(
    answer.content.some((b) => b.type === "text" && b.text === "hello guild"),
    "chat reaches the hall the catalog came from",
  );
  assert.equal(chatRequests.length, chatBefore + 1, "the request went to the wire");
  console.log("ok 30 — no hall: the snapshot's baseUrl carries chat, no dead-baseUrl crash");
}

// ---------- 31: a wire id carrying terminal escapes drops, clean ids ride verbatim ----------
{
  // pi's picker renders the id and the name as raw text, so an id
  // with a control character is an ANSI paint waiting to happen.
  // The row drops — the id is the routing contract, sent back
  // verbatim, so a cleaned id would ask the hall for a model it
  // never listed — and the clean sibling stays untouched.
  servedSet = [
    { id: "ev\u001b[31mil", "x-guild-context": 16384 },
    { id: "clean-3b", "x-guild-context": 16384 },
  ];
  resetEnv();
  const [provider] = await loadExtension();
  const models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  const result = await models.refresh({ force: true, allowNetwork: true });
  assert.equal(result.errors.size, 0, "dropped rows are not failures");
  const listed = models.getModels("inferguild");
  assert.equal(listed.length, 1, "the id with an escape drops, the clean one stays");
  assert.equal(listed[0].id, "clean-3b", "the clean id rides verbatim");
  assert.equal(listed[0].name, "clean-3b", "the name — the id again — is clean");
  assert.ok(
    !JSON.stringify(listed).includes("\u001b"),
    "no control character survives into the model the picker renders",
  );
  servedSet = [
    {
      id: "mock-8b-q4",
      label: "mock · 1 nodes hot · queue 0",
      rank: 12,
      "x-guild-reasoning": true,
      "x-guild-context": 262144,
      "x-guild-max-output-tokens": 8192,
    },
    { id: "tiny-3b", "x-guild-context": 16384 },
  ];
  // This test's refresh persisted the one-model list; put the
  // standard snapshot back so a test appended after this one
  // starts from the shape every earlier test left behind.
  await models.refresh({ force: true, allowNetwork: true });
  assert.equal(models.getModels("inferguild").length, 2, "the standard snapshot is restored");
  console.log("ok 31 — a wire id carrying terminal escapes drops, clean ids ride verbatim");
}

// ---------- 32: a cancelled refresh is not a failure ----------
{
  modelsDelayMs = 300;
  resetEnv();
  const [provider] = await loadExtension();
  const models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  const authBefore = seenAuth.length;
  const controller = new AbortController();
  const refreshing = models.refresh({
    force: true,
    allowNetwork: true,
    signal: controller.signal,
  });
  setTimeout(() => controller.abort(), 50); // Esc while the picker refreshes
  const result = await refreshing;
  assert.ok(
    seenAuth.length > authBefore,
    "the fetch was really in flight when the cancel landed",
  );
  assert.equal(result.aborted, true, "the refresh was cancelled");
  assert.equal(result.errors.size, 0, "a cancel is not a verdict on the hall");
  const stored = await modelsStore.read("inferguild");
  assert.equal(
    models.getModels("inferguild").length,
    stored.models.length,
    "the restore stands behind the cancel",
  );
  modelsDelayMs = 0;
  // And the no-throw contract pinned directly, the way test 4
  // pins the login's abort invariant: an aborted refresh must
  // resolve, never reject. pi drops provider errors on abort,
  // so the Models-level run above cannot observe a throw here —
  // this call can.
  modelsDelayMs = 300;
  const directController = new AbortController();
  const direct = provider.refreshModels({
    credential: { type: "api_key", key: "good-key" },
    publish: async () => true,
    allowNetwork: true,
    signal: directController.signal,
  });
  setTimeout(() => directController.abort(), 50);
  await assert.doesNotReject(() => direct, "an aborted refresh resolves");
  modelsDelayMs = 0;
  console.log("ok 32 — a cancelled refresh returns quietly");
}

// ---------- 33: a store an older extension poisoned restores clean ----------
{
  // The gate re-applies on restore: a snapshot persisted before
  // the id gate can carry what the wire sent raw — an id with an
  // escape, a label with one — and the picker renders both as
  // raw text. The poisoned row drops; the clean sibling and a
  // stripped label restore.
  const poisoned = new InMemoryModelsStore();
  const dirty = {
    id: "ev\u001b[31mil",
    name: "ev\u001b[31mil",
    input: ["text"],
    cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
    reasoning: false,
    contextWindow: 16384,
    maxTokens: 8192,
    compat: { maxTokensField: "max_tokens" },
    label: "hot \u001b[31mright now",
    api: "openai-completions",
    provider: "inferguild",
    baseUrl: HALL_URL + "/v1",
  };
  const clean = { ...dirty, id: "clean-3b", name: "clean-3b", label: "plain label" };
  // A clean id with a poisoned name: the fetch path never
  // writes this shape (name is the gated id there), but the
  // restore must hold on its own — pi's picker calls
  // name.trim() on the selected row, so a non-string name is a
  // crash and a dirty one is a paint.
  const dirtyName = {
    ...dirty,
    id: "named-7b",
    name: "poison\u001b[31med",
    label: undefined,
  };
  const nonStringName = { ...dirty, id: "numbered-7b", name: 12345, label: 42 };
  await poisoned.write("inferguild", {
    models: [dirty, clean, dirtyName, nonStringName],
    checkedAt: Date.now(),
  });
  resetEnv();
  const [provider] = await loadExtension();
  const models = createModels({
    credentials: new InMemoryCredentialStore(),
    modelsStore: poisoned,
  });
  models.setProvider(provider);
  await models.refresh({ allowNetwork: false }); // keyless: restore only, no fetch
  const listed = models.getModels("inferguild");
  assert.equal(listed.length, 3, "the poisoned row drops, the rest restore");
  assert.equal(listed[0].id, "clean-3b");
  assert.equal(listed[0].label, "plain label", "a clean label restores as-is");
  const named = listed.find((m) => m.id === "named-7b");
  assert.equal(
    named.name,
    "poison[31med",
    "a dirty name strips to inert text — the escape's control character is gone",
  );
  const numbered = listed.find((m) => m.id === "numbered-7b");
  assert.equal(
    numbered.name,
    "numbered-7b",
    "a non-string name falls back to the clean id — pi's picker calls name.trim()",
  );
  assert.equal(
    numbered.label,
    undefined,
    "a non-string label reads as absent, the fetch path's rule",
  );
  assert.ok(
    !JSON.stringify(listed).includes("\u001b"),
    "no control character survives the restore",
  );
  console.log(
    "ok 33 — a store an older extension poisoned restores clean: id, name, and label",
  );
}

hall.close();
console.log("ALL OK");