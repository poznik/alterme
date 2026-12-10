export type Account = { login: string; role: string };

export type Session =
  | { state: "setup" }
  | { state: "login" }
  | { state: "ok"; account: Account };

export type CoreInfo = { version: string; startedAt: string };

/** An answer of the core other than success. */
export class ApiError extends Error {
  readonly status: number;
  readonly code: string;

  constructor(status: number, code: string, message: string) {
    super(message);
    this.status = status;
    this.code = code;
  }
}

let onUnauthorized: (() => void) | null = null;

/** Sets what happens when a signed-in request finds the session gone. */
export function setUnauthorizedHandler(fn: (() => void) | null): void {
  onUnauthorized = fn;
}

function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === "object" && v !== null;
}

export function parseAccount(v: unknown): Account | null {
  if (!isRecord(v)) return null;
  const { login, role } = v;
  if (typeof login !== "string" || typeof role !== "string") return null;
  return { login, role };
}

/** Parses GET /api/session; null for anything malformed. */
export function parseSession(v: unknown): Session | null {
  if (!isRecord(v)) return null;
  switch (v.state) {
    case "setup":
      return { state: "setup" };
    case "login":
      return { state: "login" };
    case "ok": {
      const account = parseAccount(v.account);
      return account ? { state: "ok", account } : null;
    }
    default:
      return null;
  }
}

/** Parses GET /api/core; null for anything malformed. */
export function parseCoreInfo(v: unknown): CoreInfo | null {
  if (!isRecord(v)) return null;
  const { version, started_at } = v;
  if (typeof version !== "string" || typeof started_at !== "string") return null;
  return { version, startedAt: started_at };
}

/** A system component or the Docker connection, from GET /api/components. */
export type ComponentStatus = {
  name: string;
  state: string;
  health: string;
  image?: string;
  since?: string;
  checkedAt?: string;
  message?: string;
};

/** An entry of the incident log, from GET /api/components/events. */
export type ComponentEvent = {
  id: number;
  at: string;
  component: string;
  kind: string;
  exitCode?: number;
  message: string;
};

function optString(v: unknown): string | undefined | null {
  if (v === undefined || v === null) return undefined;
  return typeof v === "string" ? v : null;
}

export function parseComponentStatus(v: unknown): ComponentStatus | null {
  if (!isRecord(v)) return null;
  const { name, state, health } = v;
  if (typeof name !== "string" || typeof state !== "string" || typeof health !== "string") return null;
  const image = optString(v.image);
  const since = optString(v.since);
  const checkedAt = optString(v.checked_at);
  const message = optString(v.message);
  if (image === null || since === null || checkedAt === null || message === null) return null;
  const out: ComponentStatus = { name, state, health };
  if (image) out.image = image;
  if (since) out.since = since;
  if (checkedAt) out.checkedAt = checkedAt;
  if (message) out.message = message;
  return out;
}

export function parseComponentEvent(v: unknown): ComponentEvent | null {
  if (!isRecord(v)) return null;
  const { id, at, component, kind, message } = v;
  if (
    typeof id !== "number" ||
    typeof at !== "string" ||
    typeof component !== "string" ||
    typeof kind !== "string" ||
    typeof message !== "string"
  )
    return null;
  const out: ComponentEvent = { id, at, component, kind, message };
  if (typeof v.exit_code === "number") out.exitCode = v.exit_code;
  return out;
}

function parseList<T>(v: unknown, key: string, item: (x: unknown) => T | null): T[] | null {
  if (!isRecord(v) || !Array.isArray(v[key])) return null;
  const out: T[] = [];
  for (const x of v[key] as unknown[]) {
    const p = item(x);
    if (!p) return null;
    out.push(p);
  }
  return out;
}

/** Paths whose 401 is an answer, not a lost session. */
const authPaths = new Set(["/api/login", "/api/setup", "/api/session"]);

/** Calls the core API and returns the parsed JSON body, or null for 204. */
export async function request(
  method: "GET" | "POST",
  path: string,
  body?: unknown,
  signal?: AbortSignal,
): Promise<unknown> {
  const res = await fetch(path, {
    method,
    signal,
    credentials: "same-origin",
    headers: body === undefined ? undefined : { "Content-Type": "application/json" },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (res.status === 204) return null;

  let data: unknown = null;
  try {
    data = await res.json();
  } catch {
    // a non-JSON body is reported below by status
  }
  if (res.ok) return data;

  if (res.status === 401 && !authPaths.has(path)) onUnauthorized?.();
  const code = isRecord(data) && typeof data.error === "string" ? data.error : "http_" + res.status;
  const message =
    isRecord(data) && typeof data.message === "string" ? data.message : "Ядро ответило ошибкой " + res.status + ".";
  throw new ApiError(res.status, code, message);
}

export async function fetchSession(signal?: AbortSignal): Promise<Session> {
  const s = parseSession(await request("GET", "/api/session", undefined, signal));
  if (!s) throw new ApiError(0, "bad_answer", "Ядро ответило непонятно.");
  return s;
}

export async function fetchCoreInfo(signal?: AbortSignal): Promise<CoreInfo> {
  const info = parseCoreInfo(await request("GET", "/api/core", undefined, signal));
  if (!info) throw new ApiError(0, "bad_answer", "Ядро ответило непонятно.");
  return info;
}

export async function fetchComponents(signal?: AbortSignal): Promise<ComponentStatus[]> {
  const list = parseList(await request("GET", "/api/components", undefined, signal), "components", parseComponentStatus);
  if (!list) throw new ApiError(0, "bad_answer", "Ядро ответило непонятно.");
  return list;
}

export async function fetchComponentEvents(limit: number, signal?: AbortSignal): Promise<ComponentEvent[]> {
  const body = await request("GET", "/api/components/events?limit=" + limit, undefined, signal);
  const list = parseList(body, "events", parseComponentEvent);
  if (!list) throw new ApiError(0, "bad_answer", "Ядро ответило непонятно.");
  return list;
}

export type SetupForm = { code: string; login: string; password: string; snapshotPassword: string };

export async function setup(f: SetupForm): Promise<void> {
  await request("POST", "/api/setup", {
    code: f.code,
    login: f.login,
    password: f.password,
    snapshot_password: f.snapshotPassword,
  });
}

export async function login(loginName: string, password: string): Promise<void> {
  await request("POST", "/api/login", { login: loginName, password });
}

export async function logout(): Promise<void> {
  await request("POST", "/api/logout");
}

export async function logoutAll(): Promise<void> {
  await request("POST", "/api/logout-all");
}

export async function changePassword(current: string, next: string): Promise<void> {
  await request("POST", "/api/password", { current, new: next });
}

/** A message for people from anything a call may throw. */
export function errorMessage(e: unknown): string {
  if (e instanceof ApiError) return e.message;
  return "Ядро не отвечает. Проверьте, что оно запущено.";
}
