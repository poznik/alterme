export type Health = { status: string; version: string };

/** Parses the body of GET /api/health; returns null for anything malformed. */
export function parseHealth(body: unknown): Health | null {
  if (typeof body !== "object" || body === null) return null;
  const { status, version } = body as Record<string, unknown>;
  if (typeof status !== "string" || typeof version !== "string") return null;
  return { status, version };
}

export async function fetchHealth(signal?: AbortSignal): Promise<Health | null> {
  const res = await fetch("/api/health", { signal });
  if (!res.ok) return null;
  return parseHealth(await res.json());
}
