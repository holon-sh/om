import type { Runtime, Transport } from "./runtime.js";

export interface Offer {
  readonly url: string;
  readonly title?: string;
  readonly api?: string;
}

export interface DiscoveredDocument {
  readonly data: Uint8Array;
  readonly url: string;
}

export interface DiscoverOptions {
  readonly transport?: Transport;
  readonly signal?: AbortSignal;
  readonly runtime?: Runtime;
}

/** Discovers OpenAPI descriptions published by an HTTPS API URL. */
export function offers(target: string, options?: DiscoverOptions): Promise<Offer[]>;

/** Fetches an OpenAPI description at `target` and returns its bytes and final URL. */
export function get(target: string, options?: DiscoverOptions): Promise<DiscoveredDocument>;
