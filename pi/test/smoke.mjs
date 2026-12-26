// smoke.mjs — the pi extension's contract test (#188, #376).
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
// login storing the credential and the refresh that follows, a
// wrong key rejected at the prompt, the GUILD_TOKEN ambient
// fallback, offline snapshot restore, a dead hall keeping the
// snapshot, an empty served set staying transient, the
// settings.json hall, a broken apiKeyFile, tokenFile refusal, no
// hall at all, an aborted login never resolving with a credential,
// an unreachable hall reported as not answering, and one
// end-to-end chat request proving the stored key reaches the wire
// as the Authorization header and max_tokens rides the request the
// engine reads.
//
// What is not covered here: pi's own dialog rendering, the
// logout/revoke lifecycle on the hall side, and anything the guild
// binary does — the Go lanes own those.
import assert from "node:assert/strict";
import { createServer } from "node:http";
import { existsSync, mkdtempSync, writeFileSync } from "node:fs";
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
const seenAuth = [];
const chatRequests = [];
const hall = createServer((req, res) => {
  if (!hallUp) {
    res.destroy();
    return;
  }
  seenAuth.push(req.headers.authorization);
  if (req.url === "/v1/models") {
    if (req.headers.authorization === "Bearer good-key") {
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ data: servedSet }));
    } else {
      res.writeHead(401, { "content-type": "application/json" });
      res.end(JSON.stringify({ detail: "unknown api key" }));
    }
    return;
  }
  if (req.method === "POST" && req.url === "/v1/chat/completions") {
    const chunks = [];
    req.on("data", (c) => chunks.push(c));
    req.on("end", () => {
      if (req.headers.authorization !== "Bearer good-key") {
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

/** Load the extension with a stub pi runtime and return what it
 * registered. The factory reads settings.json and the environment
 * at call time, so each call sees the current PI_CODING_AGENT_DIR
 * / GUILD_* values. */
async function loadExtension() {
  const registrations = [];
  const pi = { registerProvider: (arg) => registrations.push(arg) };
  const factory = await jiti.import(EXT, { default: true });
  factory(pi);
  return registrations;
}

/** A login interaction whose prompt always answers `key`. */
const scriptedLogin = (key) => {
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
        return key;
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
process.env.PI_CODING_AGENT_DIR = freshAgentDir(null);
process.env.GUILD_HALL = HALL_URL;
delete process.env.GUILD_TOKEN;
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

// ---------- 2: login stores the key; refresh uses it ----------
{
  const [provider] = await loadExtension();
  const models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  const { interaction, prompts, events } = scriptedLogin("good-key");
  const credential = await models.login("inferguild", "api_key", interaction);
  // The prompt type is secret; pi's CLI masks it. The TUI does not
  // mask login prompts for any provider — the docs say so.
  assert.deepEqual(prompts.map((p) => p.type), ["secret"]);
  assert.deepEqual(credential, { type: "api_key", key: "good-key" });
  assert.ok(events.some((e) => e.type === "progress"), "the check shows progress");
  const auth = await models.getAuth("inferguild");
  assert.equal(auth.auth.apiKey, "good-key");
  assert.equal(auth.auth.baseUrl, HALL_URL + "/v1");
  assert.equal(auth.source, "stored credential");
  assert.deepEqual(await credentials.read("inferguild"), { type: "api_key", key: "good-key" });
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
  assert.equal(seenAuth.at(-1), "Bearer good-key", "the catalog fetch carries the stored key");
  console.log("ok 2 — login stores the credential; refresh maps the served set");
}

// ---------- 3: a wrong key fails at login ----------
{
  const [provider] = await loadExtension();
  const models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  const { interaction } = scriptedLogin("wrong-key");
  await assert.rejects(
    () => models.login("inferguild", "api_key", interaction),
    /the hall refused the key: 401 .*unknown api key/,
  );
  console.log("ok 3 — a wrong key fails at the prompt, not at first use");
}

// ---------- 4: an aborted login never resolves with a credential ----------
{
  const [provider] = await loadExtension();
  // Called directly, not through Models.login: the extension must
  // own the invariant itself, not lean on pi's abort race.
  const controller = new AbortController();
  const login = provider.auth.apiKey.login({
    signal: controller.signal,
    prompt: async () => {
      controller.abort(); // Esc pressed right after submitting the key
      return "good-key";
    },
    notify: () => {},
  });
  await assert.rejects(() => login, /Login cancelled/);
  console.log("ok 4 — an aborted key check cancels the login, saves nothing");
}

// ---------- 5: an unreachable hall is not a refused key ----------
{
  process.env.PI_CODING_AGENT_DIR = freshAgentDir(null);
  process.env.GUILD_HALL = "http://127.0.0.1:1"; // nothing listens
  const [provider] = await loadExtension();
  const { interaction } = scriptedLogin("good-key");
  await assert.rejects(
    () => provider.auth.apiKey.login(interaction),
    /the hall did not answer/,
  );
  process.env.GUILD_HALL = HALL_URL;
  console.log("ok 5 — an unreachable hall reads as not answering, not refused");
}

// ---------- 6: ambient GUILD_TOKEN under no stored credential ----------
{
  const freshCreds = new InMemoryCredentialStore();
  process.env.GUILD_TOKEN = "good-key";
  const [provider] = await loadExtension();
  delete process.env.GUILD_TOKEN;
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

// ---------- 8: a dead hall keeps the snapshot standing ----------
{
  hallUp = false;
  const [provider] = await loadExtension();
  const models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  await models.refresh({ force: true, allowNetwork: true });
  assert.equal(models.getModels("inferguild").length, 2, "the last-known catalog stands");
  hallUp = true;
  console.log("ok 8 — a fetch failure keeps the persisted snapshot");
}

// ---------- 9: an empty served set is transient, not remembered ----------
{
  servedSet = [];
  const [provider] = await loadExtension();
  const models = createModels({ credentials, modelsStore });
  models.setProvider(provider);
  await models.refresh({ force: true, allowNetwork: true });
  assert.equal(models.getModels("inferguild").length, 0, "the live picker empties");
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
  console.log("ok 9 — an empty served set empties the picker, keeps the snapshot");
}

// ---------- 10: settings.json hall, no key ----------
{
  process.env.PI_CODING_AGENT_DIR = freshAgentDir({ inferguild: { hall: HALL_URL } });
  delete process.env.GUILD_HALL;
  const [provider] = await loadExtension();
  assert.equal(provider.baseUrl, HALL_URL + "/v1");
  console.log("ok 10 — a settings.json hall registers the provider");
}

// ---------- 11: a broken apiKeyFile registers keyless ----------
{
  process.env.PI_CODING_AGENT_DIR = freshAgentDir({
    inferguild: { hall: HALL_URL, apiKeyFile: "/nonexistent/key" },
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
  process.env.PI_CODING_AGENT_DIR = freshAgentDir({
    inferguild: { hall: HALL_URL, tokenFile: "/tmp/x" },
  });
  const registered = await loadExtension();
  assert.equal(registered.length, 0, "tokenFile refuses registration");
  console.log("ok 12 — tokenFile still refused");
}

// ---------- 13: no hall anywhere — dormant ----------
{
  process.env.PI_CODING_AGENT_DIR = freshAgentDir(null);
  delete process.env.GUILD_HALL;
  delete process.env.GUILD_TOKEN;
  const registered = await loadExtension();
  assert.equal(registered.length, 0);
  console.log("ok 13 — no hall: silent");
}

// ---------- 14: chat end to end — the stored key reaches the wire ----------
{
  process.env.GUILD_HALL = HALL_URL; // test 13 left no hall configured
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
  assert.equal(seenAuth.at(-1), "Bearer good-key", "chat carries the stored key");
  assert.equal(chatRequests[0].max_tokens, 8192, "max_tokens rides the field the engine reads");
  assert.equal(chatRequests[0].stream, true);
  console.log("ok 14 — chat: the stored key authorizes, max_tokens rides the wire");
}

hall.close();
console.log("ALL OK");
