/**
 * inferguild (#188): the guild as a pi provider, with live model
 * discovery.
 *
 * The guildhall serves the served Book of Rates at GET /v1/models
 * (#45): every entry is a catalog model at least one connected
 * node is serving right now (#179). This extension registers the
 * `inferguild` provider in code — baseUrl, openai-completions,
 * API key — so no member hand-edits `models.json`, and
 * refreshes the catalog through pi's refreshModels hook: every
 * time the model picker opens, the served set is re-read, so a
 * node dropping a model removes it and a lane adding one shows it.
 *
 * The hall URL is configuration and lives in pi's global
 * settings.json — the file at getAgentDir()/settings.json,
 * normally ~/.pi/agent/settings.json — under an `inferguild`
 * key:
 *
 *   "inferguild": {
 *     "hall": "https://your-guildhall.example"
 *   }
 *
 * `hall` is the guildhall's base URL, the same value the guild CLI
 * reads; /v1 is appended when absent. GUILD_HALL still works, as
 * a fallback for setups that predate settings.json configuration;
 * the settings block wins over the variable.
 *
 * The API key is a credential, not configuration (#376): it
 * lives in pi's credential store (~/.pi/agent/auth.json), placed
 * there by `/login inferguild`. The login prompt asks for the
 * key `guild issue` printed and checks it against the hall
 * before saving, so a wrong key fails at login, not at first
 * use, and a cancelled check cancels the login. The key is the
 * app's, not the member's: it spends the tab and nothing else.
 * `guild revoke` keeps working, because the stored key is an
 * ordinary app key.
 *
 * The provider registers whenever the hall URL is known, key or
 * no key (#376 stage 1): pi lists a registered-but-keyless
 * provider in /login as "not configured", and /model shows no
 * models for it. The key the extension registers with — pi
 * calls it auth — resolves in order: the stored credential
 * first, then the legacy ambient forms, `apiKeyFile` (a path to
 * a file whose trimmed contents are a key), `apiKey` (the key
 * inline in the block, no separate file; when both settings
 * keys are present the inline one wins), and GUILD_TOKEN. Pi
 * resolves a stored credential ahead of any ambient source, so
 * after /login the stored key is the one both chat and catalog
 * use. An apiKeyFile that is unreadable or empty is an error:
 * the provider registers without a key and logs why — the
 * member runs /login or fixes the file; the extension does not
 * fall back to a different key. A block that still carries the
 * old `tokenFile` key is refused by name, not read.
 *
 * Configured nowhere — no hall, no GUILD_HALL? The extension
 * registers nothing and pi starts as if it were not installed —
 * a member without a guild sees no noise.
 *
 * What each wire entry maps to (#188):
 *
 *   - id verbatim — the routing contract, boring on purpose;
 *   - label verbatim — the live state the hall leaks ("N nodes
 *     hot · queue N", "· thinks" for a reasoning model) — with
 *     the declared context window appended ("· 256K"): the
 *     picker renders the label and no other field of the
 *     definition, so a window that never rides the label is a
 *     window the member cannot see at choice time (#209);
 *   - rank — the catalog curation order, clamped for pi's
 *     shared search scale;
 *   - cost zero: pi's footer hard-codes the `$` glyph and offers
 *     no currency field, so a groat rate would render as dollars
 *     (#223). The manifest's x-guild-price-* fields stay on the
 *     guild side, where the currency is known; pi gets no rate
 *     and shows no cost tab;
 *   - reasoning on when x-guild-reasoning is true — the hall's
 *     own "this model thinks" flag, so a thinking model offers
 *     pi's thinking levels;
 *   - contextWindow from x-guild-context, the catalog's own
 *     number, with a conservative fallback for a hall too old to
 *     publish it;
 *   - maxTokens from x-guild-max-output-tokens (#236), the
 *     catalog's output cap — the one owner of the number — with
 *     the same fallback shape as the window for a hall too old
 *     to publish it; pi sends it as max_tokens, never guesses
 *     it;
 *   - compat maxTokensField max_tokens on every mapped model —
 *     the engine's own word for the field. Pi's compat detection
 *     defaults a base URL it does not recognize to the
 *     max_completion_tokens alias; the declaration makes pi send
 *     the field the engine reads, with no alias translation and
 *     no dependence on hall-side normalization (#213).
 *
 * Input is text-only: the catalog carries no modality data, and
 * a vision claim the catalog cannot back would make pi ship an
 * image the engine rejects. A catalog that grows a modality field
 * grows this mapping with it.
 *
 * Offline: every successful non-empty fetch persists the catalog
 * through pi's models store (context.publish), and a refresh that
 * cannot reach the hall — or runs with the network off — restores
 * that snapshot, so pi starts with the last-known catalog instead
 * of an empty provider. An empty served set (no hot nodes) is a
 * transient state, not a catalog to remember: it empties the live
 * picker but leaves the snapshot standing.
 */
import { getAgentDir, type ExtensionAPI } from "@earendil-works/pi-coding-agent";
import {
  openAICompletionsApi,
  type ApiKeyCredential,
  type Model,
  type Provider,
  type RefreshModelsContext,
} from "@earendil-works/pi-ai";
import { readFileSync } from "node:fs";
import { join } from "node:path";

const PROVIDER_ID = "inferguild";
const PROVIDER_NAME = "InferGuild";

/** Fallback context window for a hall that publishes no
 * x-guild-context — one that predates the field, or an entry
 * that names none. The catalog's windows vary entry to entry and
 * the fallback is a single guess for all of them. The two failure
 * modes are not symmetrical (#233): a too-small guess makes pi
 * compact far too early against a real hall, while a too-large
 * guess only risks engine-side truncation, which the user sees
 * and can clear. So the guess errs large. */
const FALLBACK_CONTEXT_WINDOW = 32768;

/** Fallback output cap for a hall that publishes no
 * x-guild-max-output-tokens (#236), the same shape as the
 * window's: an entry that names no cap leaves the ceiling to the
 * client, and 32768 holds a thinking model's reasoning plus a
 * large tool-call response without crowding the window. */
const FALLBACK_MAX_TOKENS = 32768;

/** pi's fuzzy search penalizes rank * 5 on one scale shared
 * across all providers, and built-in providers leave rank
 * unset. The catalog's curation index can run deeper than that
 * scale wants, so the search-visible rank is clamped; the
 * picker list is not rank-sorted — wire order survives there —
 * so the clamp costs nothing in the list itself. */
const RANK_SEARCH_CAP = 9;

/** How long an error body may run before it is capped — above
 * the hall's longest error detail, short enough that a flood
 * cannot drown the terminal. */
const REASON_CAP = 320;

/** How many bytes of an error body are read and kept. Reads
 * land in whole chunks, so what is kept stays near this cap;
 * the rest of the body is cancelled, never drained. Only the
 * error path is capped — the success body is the catalog
 * itself, and a real catalog can run past any fixed ceiling. */
const BODY_CAP = 1024;

/** One entry of the hall's GET /v1/models answer: the OpenAI
 * fields plus the guild's additive x-guild-* extras. */
interface GuildModelWire {
  id: string;
  label?: string;
  rank?: number;
  "x-guild-max-output-tokens"?: number;
  "x-guild-reasoning"?: boolean;
  "x-guild-context"?: number;
}

/** One model as pi's provider config holds it. */
interface GuildModelConfig {
  id: string;
  name: string;
  input: ("text" | "image")[];
  cost: { input: number; output: number; cacheRead: number; cacheWrite: number };
  reasoning: boolean;
  contextWindow: number;
  maxTokens: number;
  /** The engine's own word for the max-tokens field (#213). */
  compat: { maxTokensField: "max_tokens" };
  rank?: number;
  label?: string;
}

/** One model as pi's models store holds it: the full definition,
 * persisted and restored as-is. */
interface StoredModel extends GuildModelConfig {
  api: "openai-completions";
  provider: string;
  baseUrl: string;
}

/** The ambient key — the legacy forms under the stored
 * credential — or none. `source` is the status-UI label pi
 * shows for where the key came from. */
interface AmbientKey {
  key: string;
  source: string;
}

/** Strip C0/C1 control characters — ANSI terminal escapes among
 * them — so hall-supplied text cannot paint pi's console. */
function stripControl(value: string): string {
  return value.replace(/[\u0000-\u001f\u007f-\u009f]/g, "");
}

/** Read up to `cap` bytes (in whole chunks) of a response
 * body, cancelling the rest. A body that races the abort reads
 * as empty. */
async function readCapped(response: Response, cap: number): Promise<string> {
  if (!response.body) return "";
  const reader = response.body.getReader();
  const chunks: Uint8Array[] = [];
  let total = 0;
  try {
    while (total < cap) {
      const { done, value } = await reader.read();
      if (done) break;
      chunks.push(value);
      total += value.length;
    }
  } catch {
    // A body that races the abort is a body we do not need.
  } finally {
    reader.cancel().catch(() => {});
  }
  const buf = new Uint8Array(Math.min(total, cap));
  let off = 0;
  for (const chunk of chunks) {
    const take = Math.min(chunk.length, cap - off);
    buf.set(chunk.subarray(0, take), off);
    off += take;
    if (off >= cap) break;
  }
  return new TextDecoder().decode(buf);
}

/** The reason a non-2xx answer carries, from the shapes the hall
 * and a FastAPI-shaped peer send. The body is read under a byte
 * ceiling, and the reason is control-free, single-lined, and
 * capped before it reaches a terminal. */
async function failureReason(response: Response): Promise<string> {
  let body: string;
  try {
    body = await readCapped(response, BODY_CAP);
  } catch {
    return ""; // the read raced the abort; the status is the answer
  }
  let reason = "";
  try {
    const parsed = JSON.parse(body) as {
      detail?: unknown;
      error?: { message?: unknown };
    };
    const detail = parsed.detail ?? parsed.error?.message;
    reason = typeof detail === "string" ? detail : "";
  } catch {
    reason = body; // truncated or malformed JSON: the raw prefix
  }
  return stripControl(reason).replace(/\s+/g, " ").trim().slice(0, REASON_CAP);
}

/** The hall's served set, or null when the fetch failed: one
 * attempt, the caller's signal honored, no retry — the picker
 * re-reads on the next open, and a dead hall is a dead hall for
 * this refresh. */
async function fetchServedSet(
  baseUrl: string,
  apiKey: string,
  signal: AbortSignal,
): Promise<GuildModelWire[] | null> {
  try {
    const response = await fetch(`${baseUrl}/models`, {
      headers: { Authorization: `Bearer ${apiKey}` },
      signal,
    });
    if (!response.ok) {
      const why = await failureReason(response);
      console.error(
        `inferguild: GET ${baseUrl}/models failed: ` +
          `${response.status} ${stripControl(response.statusText)}` +
          (why ? ` — ${why}` : ""),
      );
      return null;
    }
    const payload = (await response.json()) as { data?: GuildModelWire[] };
    // A non-array data field is a malformed answer, not a
    // served set: read it as empty rather than let the map
    // step throw on it.
    return Array.isArray(payload.data) ? payload.data : [];
  } catch (err) {
    if (signal.aborted) return null; // a cancel is not a failure
    console.error("inferguild: GET /v1/models failed:", err);
    return null;
  }
}

/** How long login's key check waits for the hall before it gives
 * up: the login dialog has no timeout of its own, and a hall
 * that accepts the connection but never answers would pin the
 * login open until the member cancels. */
const LOGIN_VERIFY_TIMEOUT_MS = 15_000;

/** Null when the hall accepts `apiKey`, else the reason it did
 * not: the status line plus the body's reason, the same shape
 * the refresh path logs. Login runs this so a wrong key fails
 * at the prompt, not at first use — the error lands in pi's
 * login dialog instead of a console the member may not watch.
 * A cancelled login throws pi's own cancel wording, which the
 * dialog maps back to the provider list instead of an error
 * screen. A hall that refuses the key and a hall that never
 * answers carry different messages: "refused" claims an answer,
 * and a fetch error is not one. */
async function verifyKey(
  baseUrl: string,
  apiKey: string,
  signal: AbortSignal,
): Promise<string | null> {
  const deadline = AbortSignal.any([
    signal,
    AbortSignal.timeout(LOGIN_VERIFY_TIMEOUT_MS),
  ]);
  let response: Response;
  try {
    response = await fetch(`${baseUrl}/models`, {
      headers: { Authorization: `Bearer ${apiKey}` },
      signal: deadline,
    });
  } catch (err) {
    // A cancel is not a verdict on the key: the login itself is
    // over. Throw pi's cancel wording so the dialog backs out
    // quietly instead of reporting an unverified key as saved.
    if (signal.aborted) throw new Error("Login cancelled");
    if (deadline.aborted) {
      return `the hall did not answer within ${LOGIN_VERIFY_TIMEOUT_MS / 1000}s`;
    }
    const reason = err instanceof Error ? err.message : String(err);
    return `the hall did not answer: ${reason}`;
  }
  if (response.ok) return null;
  const why = await failureReason(response);
  return (
    `the hall refused the key: ${response.status} ${stripControl(response.statusText)}` +
    (why ? ` — ${why}` : "")
  );
}

/** The declared context window as the label's suffix: a window
 * that divides by 1024 reads as K (262144 → 256K, 16384 → 16K);
 * anything else stays raw. Display only — the definition's
 * contextWindow carries the number pi computes on. */
function formatContextWindow(window: number): string {
  return window % 1024 === 0 ? `${window / 1024}K` : String(window);
}

/** The hall's label with the declared context window appended
 * ("· 256K", #209). The picker renders the label and no other
 * field of the definition, so the window has to ride the label
 * to be visible at all. The suffix follows the label's live
 * state, never the other way round: the hall's label contract is
 * live state, and the window rides at its end. Only a declared
 * window gets a suffix — a hall that publishes no x-guild-context
 * leaves the fallback in contextWindow, and the fallback is one
 * guess for every entry at once; a guess does not go on the
 * label. The guard reads the same predicate as the definition's
 * window (`declared > 0`), so the suffix and the number pi
 * computes on can never disagree. A hall that sends no label at
 * all gets the suffix alone; a blank label gets the same — the
 * suffix alone, never a doubled separator in the picker. */
function labelWithWindow(
  label: string | undefined,
  declared: number,
): string | undefined {
  // A non-string label is wire garbage, not a label: it takes
  // the no-label path (suffix alone, or nothing) instead of
  // crashing stripControl's .replace and rejecting the whole
  // refresh — one bad row must not sink the served set, and
  // the served set is the callable truth: a display field's
  // garbage must not remove a routable model.
  const base = typeof label === "string" ? stripControl(label) : undefined;
  if (!(declared > 0)) return base;
  const trimmed = base?.trim() ?? "";
  if (trimmed === "") return formatContextWindow(declared);
  return `${trimmed} · ${formatContextWindow(declared)}`;
}

/** One wire number, sanitized: zero names none (the wire
 * contract), the same as absent. A string or a non-finite number
 * is wire garbage, not a value — JSON.parse admits 1e999 as
 * Infinity, and a non-number would be a type lie downstream. */
function wireNumber(value: unknown): number {
  return typeof value === "number" && Number.isFinite(value) ? value : 0;
}

/** One wire entry to one pi model definition. Cost is zero: pi's
 * footer hard-codes the `$` glyph and has no currency field, so a
 * groat rate would render as dollars (#223). The ledger's number
 * stays on the guild side. */
function toModelConfig(entry: GuildModelWire): GuildModelConfig {
  // One sanitized read per wire field feeds both the definition
  // and (for the window) the label suffix, so they can never
  // disagree (#209 review).
  const declaredContext = wireNumber(entry["x-guild-context"]);
  const contextWindow =
    declaredContext > 0 ? declaredContext : FALLBACK_CONTEXT_WINDOW;
  const declaredMax = wireNumber(entry["x-guild-max-output-tokens"]);
  const maxTokens = Math.min(
    declaredMax > 0 ? declaredMax : FALLBACK_MAX_TOKENS,
    contextWindow,
  );
  const declaredRank = entry.rank;
  return {
    id: entry.id,
    name: entry.id,
    input: ["text"],
    // No rate: pi renders the footer's cost tab only for a
    // nonzero total (#223). A supplied rate would be a groat
    // figure behind pi's hard-coded `$`.
    cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
    reasoning: entry["x-guild-reasoning"] === true,
    contextWindow,
    // The catalog's cap (#236), never a guess — and never above
    // the window: the reply fits beside the prompt, inside it.
    maxTokens,
    // The engine's own word for the max-tokens field (#213):
    // pi's compat detection defaults a base URL it does not
    // recognize to the max_completion_tokens alias, and the hall
    // reads max_tokens. Declared per model, pi sends the field
    // the engine wants — no alias translation, no dependence on
    // hall-side normalization or on the hall's version.
    compat: { maxTokensField: "max_tokens" },
    // A rank that is not a finite number is wire garbage: leave
    // it unset, like an absent one, instead of handing pi a NaN.
    // Negative ranks clamp to 0 — the search penalty's floor.
    rank:
      typeof declaredRank === "number" && Number.isFinite(declaredRank)
        ? Math.min(Math.max(declaredRank, 0), RANK_SEARCH_CAP)
        : undefined,
    label: labelWithWindow(entry.label, declaredContext),
  };
}

/** The fetched definitions as full model objects for the store —
 * the shape pi persists and restores. */
function toStoredModels(
  configs: GuildModelConfig[],
  baseUrl: string,
): StoredModel[] {
  return configs.map((c) => ({
    ...c,
    api: "openai-completions",
    provider: PROVIDER_ID,
    baseUrl,
  }));
}

/** The hall's base URL as an OpenAI-shaped endpoint: a ws://
 * value (the daemon's node-dial form) rewritten to http(s), a
 * trailing /node (the daemon's WS mount) stripped, trailing
 * slashes gone, /v1 present exactly once. */
function openaiBaseUrl(hall: string): string {
  const schemeFixed = hall.replace(/^ws:/i, "http:").replace(/^wss:/i, "https:");
  const trimmed = schemeFixed.replace(/\/+$/, "").replace(/\/node$/, "");
  return trimmed.endsWith("/v1") ? trimmed : `${trimmed}/v1`;
}

/** The consumer's `inferguild` block from pi's global settings.json,
 * or null when there is no readable one. pi writes this file and
 * keeps unknown top-level keys across its own rewrites, so a block
 * placed here survives. Read through getAgentDir() so a relocated
 * agent directory (PI_CODING_AGENT_DIR) is honored, not just the
 * default ~/.pi/agent. */
function readSettingsBlock(): Record<string, unknown> | null {
  try {
    const parsed = JSON.parse(readFileSync(join(getAgentDir(), "settings.json"), "utf8"));
    const block = (parsed as Record<string, unknown> | null)?.[PROVIDER_ID];
    return block !== null && typeof block === "object" && !Array.isArray(block)
      ? (block as Record<string, unknown>)
      : null;
  } catch {
    return null; // no settings file, or one that will not parse
  }
}

/** The API key at `path`, trimmed. Null when the file does
 * not read. The path is configuration and may be logged; the
 * contents are the secret and are never logged. */
function readApiKeyFile(path: string): string | null {
  try {
    return readFileSync(path, "utf8").trim();
  } catch {
    return null;
  }
}

/** The resolved guild configuration, or null when the extension
 * should stay dormant. The hall is the registration gate (#376
 * stage 1): known hall, provider registers; no hall anywhere,
 * silence. The ambient key — the legacy forms — is not a gate:
 * a member with a hall and no key gets a registered, keyless
 * provider that /login configures. The settings block wins per
 * field; the GUILD_HALL / GUILD_TOKEN environment variables are
 * the fallback that keeps pre-settings setups working. */
function resolveConfig(): { hall: string; ambientKey?: AmbientKey } | null {
  const block = readSettingsBlock();

  // The old key name (#230): refuse by name instead of reading it.
  // A block carrying `tokenFile` is a clean break, not a fallback.
  if (block && "tokenFile" in block) {
    console.error(
      "inferguild: tokenFile is gone; use /login inferguild, or " +
        "apiKeyFile, the path to a file whose contents are an API key; " +
        "provider not registered",
    );
    return null;
  }

  const settingsHall = typeof block?.hall === "string" ? block.hall.trim() : "";
  const hall = settingsHall || (process.env.GUILD_HALL?.trim() ?? "");
  if (!hall) return null; // no hall configured — stay dormant

  // The ambient key has three sources, in order: an inline
  // `apiKey`, an `apiKeyFile` path, then the GUILD_TOKEN
  // fallback. When both settings keys are present the inline
  // one wins. A broken apiKeyFile is an error, not a
  // fallback: the provider registers keyless (#376) and the
  // member runs /login or fixes the file — the extension does
  // not fall back to a different key.
  const apiKeyInline = typeof block?.apiKey === "string" ? block.apiKey.trim() : "";
  const apiKeyFile = typeof block?.apiKeyFile === "string" ? block.apiKeyFile.trim() : "";
  if (apiKeyInline) {
    return { hall, ambientKey: { key: apiKeyInline, source: "settings.json apiKey" } };
  }
  if (apiKeyFile) {
    const fromFile = readApiKeyFile(apiKeyFile);
    if (fromFile === null) {
      console.error(
        `inferguild: apiKeyFile ${stripControl(apiKeyFile)} did not read; ` +
          "the provider registers without a key — run /login inferguild " +
          "or fix the file",
      );
      return { hall };
    }
    if (fromFile === "") {
      console.error(
        `inferguild: apiKeyFile ${stripControl(apiKeyFile)} is empty; ` +
          "the provider registers without a key — run /login inferguild " +
          "or fix the file",
      );
      return { hall };
    }
    return { hall, ambientKey: { key: fromFile, source: "settings.json apiKeyFile" } };
  }
  const envKey = process.env.GUILD_TOKEN?.trim() ?? "";
  return envKey ? { hall, ambientKey: { key: envKey, source: "GUILD_TOKEN" } } : { hall };
}

export default function (pi: ExtensionAPI) {
  const config = resolveConfig();
  if (!config) {
    return; // no guild configured — stay silent
  }
  const { hall, ambientKey } = config;
  const baseUrl = openaiBaseUrl(hall);
  const completions = openAICompletionsApi();

  /** The live model list: the snapshot restored at registration,
   * the served set after a successful fetch. */
  let models: StoredModel[] = [];

  /** The last-known catalog, restored. The stored models are
   * full model objects; this provider's chat ones come back with
   * the current baseUrl — a hall that moved between snapshots
   * restores against where it is now, not where it was. */
  const restoreModels = (context: RefreshModelsContext): StoredModel[] => {
    const stored = context.stored;
    if (!stored) return [];
    const restored: StoredModel[] = [];
    for (const model of stored.models) {
      if (model.provider !== PROVIDER_ID) continue;
      if (!("reasoning" in model)) continue; // not a chat model
      restored.push({
        id: model.id,
        name: model.name,
        input: model.input,
        // A snapshot persisted before #223 carries the old
        // face-value groat cost. Zero it on restore, so an
        // offline start cannot re-label groats as dollars.
        cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
        reasoning: model.reasoning,
        contextWindow: model.contextWindow,
        maxTokens: model.maxTokens,
        // Compat describes the engine, not the snapshot: a
        // snapshot persisted before #213 carries no compat,
        // and the restored model must still declare the
        // field the engine reads.
        compat: { maxTokensField: "max_tokens" },
        rank: model.rank,
        label: model.label,
        api: "openai-completions",
        provider: PROVIDER_ID,
        baseUrl,
      });
    }
    return restored;
  };

  const provider: Provider<"openai-completions"> = {
    id: PROVIDER_ID,
    name: PROVIDER_NAME,
    baseUrl,
    auth: {
      apiKey: {
        name: "InferGuild API key",
        login: async (interaction) => {
          const entered = await interaction.prompt({
            type: "secret",
            message: "InferGuild API key",
            placeholder: "the key `guild issue --label pi` printed",
          });
          const key = entered.trim();
          if (!key) throw new Error("no key entered");
          interaction.notify({
            type: "progress",
            message: "checking the key against the hall",
          });
          const why = await verifyKey(baseUrl, key, interaction.signal);
          if (why) throw new Error(why);
          // The extension owns this invariant, not pi's login
          // wrapper: a cancelled login never resolves with a
          // credential, verified or not.
          if (interaction.signal.aborted) throw new Error("Login cancelled");
          return { type: "api_key", key } satisfies ApiKeyCredential;
        },
        resolve: async ({ credential }) => {
          // Pi resolves the stored credential ahead of any
          // ambient source; this merge is the whole
          // precedence. No key anywhere: undefined, and pi
          // reports the provider as not configured.
          const key = credential?.key ?? ambientKey?.key;
          if (!key) return undefined;
          return {
            auth: { apiKey: key, baseUrl },
            source: credential ? "stored credential" : ambientKey?.source,
          };
        },
      },
    },
    getModels: () => models,
    refreshModels: async (context) => {
      // The last-known catalog, restored in-memory. A refused
      // publish means a newer refresh owns the state; stop.
      if (context.stored) {
        const restored = restoreModels(context);
        if (!(await context.publish({ update: () => { models = restored; } }))) {
          return;
        }
      }
      // Offline init or a canceled refresh: restore, fetch
      // nothing.
      if (!context.allowNetwork || context.signal.aborted) return;
      // The effective credential — the same merge resolve()
      // makes, so the picker and chat use one key (#376): a
      // stored login key, else the ambient key. The network
      // phase only runs when a key resolved, but the guard
      // costs nothing and keeps the fetch honest.
      const credential = context.credential;
      const key = credential?.type === "api_key" ? credential.key : undefined;
      if (!key) return;
      const served = await fetchServedSet(baseUrl, key, context.signal);
      if (served === null) {
        // The hall did not answer: the last-known catalog stands,
        // and the persisted snapshot is left untouched for the
        // next offline start.
        return;
      }
      // A malformed entry is dropped, not fatal: one bad row
      // must not sink the whole served set.
      const usable = served.filter(
        (e) =>
          e !== null && typeof e === "object" && typeof e.id === "string" && e.id !== "",
      );
      const fresh = toStoredModels(usable.map(toModelConfig), baseUrl);
      if (fresh.length > 0) {
        // Persist for the next offline start. An empty served
        // set is a transient state — no hot nodes — and does
        // not overwrite the snapshot.
        await context.publish({
          persist: { models: fresh, checkedAt: Date.now() },
          update: () => { models = fresh; },
        });
      } else {
        // Transient emptiness still empties the live picker.
        await context.publish({ update: () => { models = []; } });
      }
    },
    stream: (model, context, options) =>
      completions.stream(model as Model<"openai-completions">, context, options),
    streamSimple: (model, context, options) =>
      completions.streamSimple(model as Model<"openai-completions">, context, options),
  };

  pi.registerProvider(provider);
}
