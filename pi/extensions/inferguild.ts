/**
 * inferguild (#188): the guild as a pi provider, with live model
 * discovery.
 *
 * The guildhall serves the served Book of Rates at GET /v1/models
 * (#45): every entry is a catalog model at least one connected
 * node is serving right now (#179). This extension registers the
 * `inferguild` provider in code — baseUrl, openai-completions,
 * serving token — so no member hand-edits `models.json`, and
 * refreshes the catalog through pi's refreshModels hook: every
 * time the model picker opens, the served set is re-read, so a
 * node dropping a model removes it and a lane adding one shows it.
 *
 * Configuration is two environment variables:
 *
 *   GUILD_HALL   the guildhall's base URL (the same value the
 *                guild CLI reads; /v1 is appended when absent)
 *   GUILD_TOKEN  a serving token (guild token issue --label ...).
 *                The token is the app's key, not the member's: it
 *                spends the tab and nothing else.
 *
 * Neither set? The extension registers nothing and pi starts as
 * if it were not installed — a member without a guild sees no
 * noise.
 *
 * What each wire entry maps to (#188):
 *
 *   - id verbatim — the routing contract, boring on purpose;
 *   - label verbatim — the live state the hall leaks ("N nodes
 *     hot · queue N", "· thinks" for a reasoning model);
 *   - rank verbatim — the catalog curation order, so -spot twins
 *     sort below their interactive siblings;
 *   - cost at groat face value: the manifest's integer groats per
 *     1k tokens, rescaled to pi's per-million-token unit, so the
 *     footer's running tab is the ledger's own number;
 *   - reasoning on when x-guild-reasoning-min-tokens is set — the
 *     hint's number itself is the gateway's business (it raises a
 *     short max_tokens before dispatch), but a thinking model
 *     should offer pi's thinking levels;
 *   - contextWindow from x-guild-context, the catalog's own
 *     number, with a conservative fallback for a hall too old to
 *     publish it.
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
import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";

const PROVIDER_ID = "inferguild";
const PROVIDER_NAME = "InferGuild";

/** Fallback context window for a hall that publishes no
 * x-guild-context: the deploy catalog's most common entry, and
 * short — pi compacts early rather than overflow a model that
 * turns out to hold less. */
const FALLBACK_CONTEXT_WINDOW = 16384;

/** The catalog publishes no max-output number, so the extension
 * declares one. The gateway raises a request below a reasoning
 * model's budget hint before dispatch, so the declared ceiling
 * only bounds what pi offers, never what the model spends. */
const DECLARED_MAX_TOKENS = 8192;

/** How long an error body may run before it is capped — above
 * the hall's longest error detail, short enough that a flood
 * cannot drown the terminal. */
const REASON_CAP = 320;

/** One entry of the hall's GET /v1/models answer: the OpenAI
 * fields plus the guild's additive x-guild-* extras. */
interface GuildModelWire {
  id: string;
  label?: string;
  rank?: number;
  "x-guild-price-in-per-1k"?: number;
  "x-guild-price-out-per-1k"?: number;
  "x-guild-reasoning-min-tokens"?: number;
  "x-guild-context"?: number;
}

/** One model as pi's provider config names it. */
interface GuildModelConfig {
  id: string;
  name: string;
  input: ("text" | "image")[];
  cost: { input: number; output: number; cacheRead: number; cacheWrite: number };
  reasoning: boolean;
  contextWindow: number;
  maxTokens: number;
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

/** The reason a non-2xx answer carries, from the shapes the hall
 * and a FastAPI-shaped peer send; capped, so a hostile body
 * cannot flood the terminal. */
async function failureReason(response: Response): Promise<string> {
  let body: string;
  try {
    body = await response.text();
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
    reason = body;
  }
  return reason.replace(/\s+/g, " ").trim().slice(0, REASON_CAP);
}

/** The hall's served set, or null when the fetch failed: one
 * attempt, the caller's signal honored, no retry — the picker
 * re-reads on the next open, and a dead hall is a dead hall for
 * this refresh. */
async function fetchServedSet(
  baseUrl: string,
  token: string,
  signal: AbortSignal,
): Promise<GuildModelWire[] | null> {
  try {
    const response = await fetch(`${baseUrl}/models`, {
      headers: { Authorization: `Bearer ${token}` },
      signal,
    });
    if (!response.ok) {
      const why = await failureReason(response);
      console.error(
        `inferguild: GET ${baseUrl}/models failed: ` +
          `${response.status} ${response.statusText}` +
          (why ? ` — ${why}` : ""),
      );
      return null;
    }
    const payload = (await response.json()) as { data?: GuildModelWire[] };
    return payload.data ?? [];
  } catch (err) {
    if (signal.aborted) return null; // a cancel is not a failure
    console.error("inferguild: GET /v1/models failed:", err);
    return null;
  }
}

/** One wire entry to one pi model definition. The groat halves
 * are per 1k tokens; pi prices per million, so each half scales
 * by a thousand. The currency stays groats — face value, no
 * conversion. */
function toModelConfig(entry: GuildModelWire): GuildModelConfig {
  const inPer1k = entry["x-guild-price-in-per-1k"] ?? 0;
  const outPer1k = entry["x-guild-price-out-per-1k"] ?? 0;
  return {
    id: entry.id,
    name: entry.id,
    input: ["text"],
    cost: {
      input: inPer1k * 1000,
      output: outPer1k * 1000,
      cacheRead: 0,
      cacheWrite: 0,
    },
    reasoning: (entry["x-guild-reasoning-min-tokens"] ?? 0) > 0,
    contextWindow: entry["x-guild-context"] ?? FALLBACK_CONTEXT_WINDOW,
    maxTokens: DECLARED_MAX_TOKENS,
    rank: entry.rank,
    label: entry.label,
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

/** The hall's base URL as an OpenAI-shaped endpoint: trailing
 * slashes gone, /v1 present exactly once. */
function openaiBaseUrl(hall: string): string {
  const trimmed = hall.replace(/\/+$/, "");
  return trimmed.endsWith("/v1") ? trimmed : `${trimmed}/v1`;
}

export default function (pi: ExtensionAPI) {
  const hall = process.env.GUILD_HALL?.trim();
  const token = process.env.GUILD_TOKEN?.trim();
  if (!hall || !token) {
    return; // no guild named in the environment — stay silent
  }
  const baseUrl = openaiBaseUrl(hall);

  pi.registerProvider(PROVIDER_ID, {
    name: PROVIDER_NAME,
    baseUrl,
    api: "openai-completions",
    apiKey: token,
    refreshModels: async (context) => {
      // The last-known catalog, restored: pi's store hands back
      // full model objects; keep this provider's chat ones.
      const restore = (): GuildModelConfig[] => {
        const stored = context.stored;
        if (!stored) return [];
        const configs: GuildModelConfig[] = [];
        for (const model of stored.models) {
          if (model.provider !== PROVIDER_ID) continue;
          if (!("reasoning" in model)) continue; // not a chat model
          configs.push({
            id: model.id,
            name: model.name,
            input: model.input,
            cost: model.cost,
            reasoning: model.reasoning,
            contextWindow: model.contextWindow,
            maxTokens: model.maxTokens,
            rank: model.rank,
            label: model.label,
          });
        }
        return configs;
      };

      // Offline init or a canceled refresh: restore, fetch
      // nothing.
      if (!context.allowNetwork || context.signal.aborted) {
        return restore();
      }
      const served = await fetchServedSet(baseUrl, token, context.signal);
      if (served === null) {
        // The hall did not answer: the last-known catalog stands,
        // and the persisted snapshot is left untouched for the
        // next offline start.
        return restore();
      }
      const configs = served.map(toModelConfig);
      if (configs.length > 0) {
        // Persist for the next offline start. An empty served set
        // is a transient state — no hot nodes — and does not
        // overwrite the snapshot.
        await context.publish({
          persist: {
            models: toStoredModels(configs, baseUrl),
            checkedAt: Date.now(),
          },
        });
      }
      return configs;
    },
  });
}