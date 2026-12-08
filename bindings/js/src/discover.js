import { decodeBase64, defaultRuntime } from "./runtime.js";

/**
 * @param {any} res
 */
function parseOffers(res) {
  const raw = Array.isArray(res?.offers) ? res.offers : [];
  return raw.map((o) => {
    /** @type {{ url: string; title?: string; api?: string }} */
    const offer = { url: String(o.url) };
    if (o.title) {
      offer.title = String(o.title);
    }
    if (o.api) {
      offer.api = String(o.api);
    }
    return Object.freeze(offer);
  });
}

/**
 * Discovers OpenAPI descriptions published by an HTTPS API URL.
 *
 * @param {string} target
 * @param {{ transport?: any; signal?: AbortSignal; runtime?: any }} [options]
 */
export async function offers(target, options = {}) {
  const rt = options.runtime ?? (await defaultRuntime());
  const res = await rt.call(
    { op: "discover_offers", target },
    { transport: options.transport, signal: options.signal },
  );
  return parseOffers(res);
}

/**
 * Fetches an OpenAPI description at target and returns its raw bytes and final URL.
 *
 * @param {string} target
 * @param {{ transport?: any; signal?: AbortSignal; runtime?: any }} [options]
 */
export async function get(target, options = {}) {
  const rt = options.runtime ?? (await defaultRuntime());
  const res = await rt.call(
    { op: "discover_get", target },
    { transport: options.transport, signal: options.signal },
  );
  return {
    data: decodeBase64(res.data),
    url: String(res.url),
  };
}
