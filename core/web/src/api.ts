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
