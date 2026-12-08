import { type Transport, defaultRuntime, run } from "./runtime.js";

export interface Offer {
  url: string;
  title?: string;
  api?: string;
}

export async function offers(target: string, options: { transport?: Transport } = {}): Promise<Offer[]> {
  const [res] = await run(await defaultRuntime(), { op: "discover_offers", target }, undefined, options.transport);
  return (res as { offers: Offer[] }).offers;
}

export async function get(target: string, options: { transport?: Transport } = {}): Promise<{ data: Uint8Array; url: string }> {
  const [res, data] = await run(await defaultRuntime(), { op: "discover_get", target }, undefined, options.transport);
  return { data, url: (res as { url: string }).url };
}
