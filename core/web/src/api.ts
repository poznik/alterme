export type Account = { login: string; role: string };

export type Session =
  | { state: "setup" }
  | { state: "login" }
  | { state: "ok"; account: Account };

export type CoreInfo = { version: string; startedAt: string; uiPort?: number };

export type FieldError = { path: string; message: string };

/** An answer of the core other than success. */
export class ApiError extends Error {
  readonly status: number;
  readonly code: string;
  readonly fields?: FieldError[];

  constructor(status: number, code: string, message: string, fields?: FieldError[]) {
    super(message);
    this.status = status;
    this.code = code;
    if (fields && fields.length > 0) this.fields = fields;
  }
}

let onUnauthorized: (() => void) | null = null;

/** Sets what happens when a signed-in request finds the session gone. */
export function setUnauthorizedHandler(fn: (() => void) | null): void {
  onUnauthorized = fn;
}

function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === "object" && v !== null && !Array.isArray(v);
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
  const { version, started_at, ui_port } = v;
  if (typeof version !== "string" || typeof started_at !== "string") return null;
  const out: CoreInfo = { version, startedAt: started_at };
  if (typeof ui_port === "number" && ui_port > 0) out.uiPort = ui_port;
  return out;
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
  details?: Record<string, unknown>;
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
  if (isRecord(v.details)) out.details = v.details;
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
  return parseArray(v[key], item);
}

function parseArray<T>(arr: unknown, item: (x: unknown) => T | null): T[] | null {
  if (!Array.isArray(arr)) return null;
  const out: T[] = [];
  for (const x of arr) {
    const p = item(x);
    if (!p) return null;
    out.push(p);
  }
  return out;
}

function parseStringArray(v: unknown): string[] | null {
  if (!Array.isArray(v)) return null;
  const out: string[] = [];
  for (const x of v) {
    if (typeof x !== "string") return null;
    out.push(x);
  }
  return out;
}

export type CatalogModule = {
  id: string;
  name: string;
  summary: string;
  kind: string;
  versions: string[];
};

export type CatalogSnapshot = {
  source: string;
  fetchedAt?: string;
  error?: string;
  modules: CatalogModule[];
};

export type ConsentLine = { kind: string; text: string };
export type SecretSpec = { key: string; title: string; setup?: string };
export type Sphere = { id: string; title: string };
export type PlaceUsage = { id: string; title: string; role: string };

export type CatalogVersion = {
  manifest: Record<string, unknown>;
  rights: ConsentLine[];
  rightsSha256: string;
  configSchema?: Record<string, unknown>;
  secrets: SecretSpec[];
  defaultName: string;
  spheres?: Sphere[];
  spheresError?: string;
};

export type InstanceCheck = { name: string; status: string; message?: string };

export type InstanceSummary = {
  name: string;
  module: string;
  version: string;
  phase: string;
  desired: string;
  state: string;
  status: string;
  message?: string;
  since?: string;
};

export type SecretState = SecretSpec & { set: boolean };

export type InstanceDetail = InstanceSummary & {
  uiPages?: { path: string; title: string }[];
  dataAccess?: string;
  serviceSpheres?: string[];
  places?: PlaceUsage[];
  checks: InstanceCheck[];
  config: Record<string, unknown>;
  configSchema?: Record<string, unknown>;
  secrets: SecretState[];
  rights: ConsentLine[];
};

export function parseCatalogModule(v: unknown): CatalogModule | null {
  if (!isRecord(v)) return null;
  const { id, name, summary, kind } = v;
  const versions = parseStringArray(v.versions);
  if (
    typeof id !== "string" ||
    typeof name !== "string" ||
    typeof summary !== "string" ||
    typeof kind !== "string" ||
    !versions
  )
    return null;
  return { id, name, summary, kind, versions };
}

export function parseCatalogSnapshot(v: unknown): CatalogSnapshot | null {
  if (!isRecord(v)) return null;
  const source = typeof v.source === "string" ? v.source : "";
  const fetchedAt = optString(v.fetched_at);
  const error = optString(v.error);
  const modules = parseList(v, "modules", parseCatalogModule);
  if (fetchedAt === null || error === null || !modules) return null;
  const out: CatalogSnapshot = { source, modules };
  if (fetchedAt) out.fetchedAt = fetchedAt;
  if (error) out.error = error;
  return out;
}

function parseConsentLine(v: unknown): ConsentLine | null {
  if (!isRecord(v) || typeof v.kind !== "string" || typeof v.text !== "string") return null;
  return { kind: v.kind, text: v.text };
}

function parseSecretSpec(v: unknown): SecretSpec | null {
  if (!isRecord(v) || typeof v.key !== "string" || typeof v.title !== "string") return null;
  const setup = optString(v.setup);
  if (setup === null) return null;
  const out: SecretSpec = { key: v.key, title: v.title };
  if (setup) out.setup = setup;
  return out;
}

function parseSphere(v: unknown): Sphere | null {
  if (!isRecord(v) || typeof v.id !== "string" || typeof v.title !== "string") return null;
  return { id: v.id, title: v.title };
}

function parsePlaceUsage(v: unknown): PlaceUsage | null {
  if (!isRecord(v) || typeof v.id !== "string" || typeof v.title !== "string" || typeof v.role !== "string") return null;
  return { id: v.id, title: v.title, role: v.role };
}

export function parseCatalogVersion(v: unknown): CatalogVersion | null {
  if (!isRecord(v)) return null;
  if (!isRecord(v.manifest)) return null;
  const rights = parseArray(v.rights, parseConsentLine);
  const secrets = parseArray(v.secrets, parseSecretSpec);
  if (
    !rights ||
    !secrets ||
    typeof v.rights_sha256 !== "string" ||
    typeof v.default_name !== "string"
  )
    return null;
  if (v.config_schema !== undefined && v.config_schema !== null && !isRecord(v.config_schema)) return null;
  const out: CatalogVersion = {
    manifest: v.manifest,
    rights,
    rightsSha256: v.rights_sha256,
    configSchema: isRecord(v.config_schema) ? v.config_schema : undefined,
    secrets,
    defaultName: v.default_name,
  };
  if (v.spheres !== undefined) {
    const spheres = parseArray(v.spheres, parseSphere);
    if (!spheres) return null;
    out.spheres = spheres;
  }
  if (typeof v.spheres_error === "string" && v.spheres_error) {
    out.spheresError = v.spheres_error;
  }
  return out;
}

export function parseInstanceSummary(v: unknown): InstanceSummary | null {
  if (!isRecord(v)) return null;
  const { name, module: mod, version, phase, desired, state, status } = v;
  if (
    typeof name !== "string" ||
    typeof mod !== "string" ||
    typeof version !== "string" ||
    typeof phase !== "string" ||
    typeof desired !== "string" ||
    typeof state !== "string" ||
    typeof status !== "string"
  )
    return null;
  const message = optString(v.message);
  const since = optString(v.since);
  if (message === null || since === null) return null;
  const out: InstanceSummary = { name, module: mod, version, phase, desired, state, status };
  if (message) out.message = message;
  if (since) out.since = since;
  return out;
}

function parseInstanceCheck(v: unknown): InstanceCheck | null {
  if (!isRecord(v) || typeof v.name !== "string" || typeof v.status !== "string") return null;
  const message = optString(v.message);
  if (message === null) return null;
  const out: InstanceCheck = { name: v.name, status: v.status };
  if (message) out.message = message;
  return out;
}

function parseSecretState(v: unknown): SecretState | null {
  const base = parseSecretSpec(v);
  if (!base || !isRecord(v) || typeof v.set !== "boolean") return null;
  return { ...base, set: v.set };
}

export function parseInstanceDetail(v: unknown): InstanceDetail | null {
  const sum = parseInstanceSummary(v);
  if (!sum || !isRecord(v)) return null;
  const checks = parseArray(v.checks, parseInstanceCheck);
  const secrets = parseArray(v.secrets, parseSecretState);
  const rights = parseArray(v.rights, parseConsentLine);
  if (!checks || !secrets || !rights || !isRecord(v.config)) return null;
  if (v.config_schema !== undefined && v.config_schema !== null && !isRecord(v.config_schema)) return null;
  const out: InstanceDetail = {
    ...sum,
    checks,
    config: v.config,
    configSchema: isRecord(v.config_schema) ? v.config_schema : undefined,
    secrets,
    rights,
  };
  if (typeof v.data_access === "string") out.dataAccess = v.data_access;
  if (v.ui_pages !== undefined) {
    const pages = parseArray(v.ui_pages, (page) => {
      if (!isRecord(page) || typeof page.path !== "string" || typeof page.title !== "string") return null;
      if (!page.path.startsWith(`/ui/${sum.name}/`) || !/^\/ui\/[a-z0-9-]+\/[A-Za-z0-9/_-]*$/.test(page.path)) return null;
      return { path: page.path, title: page.title };
    });
    if (!pages) return null;
    out.uiPages = pages;
  }
  if (v.service_spheres !== undefined) {
    const sp = parseStringArray(v.service_spheres);
    if (!sp) return null;
    out.serviceSpheres = sp;
  }
  if (v.places !== undefined) {
    const pl = parseArray(v.places, parsePlaceUsage);
    if (!pl) return null;
    out.places = pl;
  }
  return out;
}

function parseFieldErrors(v: unknown): FieldError[] | undefined {
  if (!Array.isArray(v)) return undefined;
  const out: FieldError[] = [];
  for (const x of v) {
    if (isRecord(x) && typeof x.path === "string" && typeof x.message === "string") {
      out.push({ path: x.path, message: x.message });
    }
  }
  return out.length > 0 ? out : undefined;
}

/** Paths whose 401 is an answer, not a lost session. */
const authPaths = new Set(["/api/login", "/api/setup", "/api/session"]);

/** Calls the core API and returns the parsed JSON body, or null for 204. */
export async function request(
  method: "GET" | "POST" | "PUT" | "DELETE",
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
  const fields = isRecord(data) ? parseFieldErrors(data.fields) : undefined;
  throw new ApiError(res.status, code, message, fields);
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

export async function fetchCatalog(signal?: AbortSignal): Promise<CatalogSnapshot> {
  const snap = parseCatalogSnapshot(await request("GET", "/api/catalog", undefined, signal));
  if (!snap) throw new ApiError(0, "bad_answer", "Ядро ответило непонятно.");
  return snap;
}

export async function refreshCatalog(): Promise<CatalogSnapshot> {
  const snap = parseCatalogSnapshot(await request("POST", "/api/catalog/refresh"));
  if (!snap) throw new ApiError(0, "bad_answer", "Ядро ответило непонятно.");
  return snap;
}

export async function fetchCatalogVersion(id: string, version: string, signal?: AbortSignal): Promise<CatalogVersion> {
  const path = `/api/catalog/${encodeURIComponent(id)}/${encodeURIComponent(version)}`;
  const ver = parseCatalogVersion(await request("GET", path, undefined, signal));
  if (!ver) throw new ApiError(0, "bad_answer", "Ядро ответило непонятно.");
  return ver;
}

export async function fetchInstances(signal?: AbortSignal): Promise<InstanceSummary[]> {
  const list = parseList(await request("GET", "/api/instances", undefined, signal), "instances", parseInstanceSummary);
  if (!list) throw new ApiError(0, "bad_answer", "Ядро ответило непонятно.");
  return list;
}

export type InstallInput = {
  module: string;
  version: string;
  name: string;
  config: Record<string, unknown>;
  secrets: Record<string, string>;
  rightsSha256: string;
  serviceSpheres?: string[];
};

export async function installInstance(f: InstallInput): Promise<InstanceSummary> {
  const payload: Record<string, unknown> = {
    module: f.module,
    version: f.version,
    name: f.name,
    config: f.config,
    secrets: f.secrets,
    rights_sha256: f.rightsSha256,
  };
  if (f.serviceSpheres !== undefined) payload.service_spheres = f.serviceSpheres;
  const res = parseInstanceSummary(await request("POST", "/api/instances", payload));
  if (!res) throw new ApiError(0, "bad_answer", "Ядро ответило непонятно.");
  return res;
}

export async function fetchInstance(name: string, signal?: AbortSignal): Promise<InstanceDetail> {
  const det = parseInstanceDetail(await request("GET", `/api/instances/${encodeURIComponent(name)}`, undefined, signal));
  if (!det) throw new ApiError(0, "bad_answer", "Ядро ответило непонятно.");
  return det;
}

export async function updateInstanceConfig(name: string, config: Record<string, unknown>): Promise<{ restarted: boolean }> {
  const res = await request("PUT", `/api/instances/${encodeURIComponent(name)}/config`, { config });
  if (!isRecord(res) || typeof res.restarted !== "boolean") {
    throw new ApiError(0, "bad_answer", "Ядро ответило непонятно.");
  }
  return { restarted: res.restarted };
}

export async function updateInstanceSecrets(name: string, secrets: Record<string, string>): Promise<void> {
  await request("PUT", `/api/instances/${encodeURIComponent(name)}/secrets`, secrets);
}

export async function updateServiceSpheres(name: string, spheres: string[]): Promise<void> {
  await request("PUT", `/api/instances/${encodeURIComponent(name)}/service-spheres`, { spheres });
}

export async function startInstance(name: string): Promise<void> {
  await request("POST", `/api/instances/${encodeURIComponent(name)}/start`);
}

export async function stopInstance(name: string): Promise<void> {
  await request("POST", `/api/instances/${encodeURIComponent(name)}/stop`);
}

export async function removeInstance(name: string, confirm: string): Promise<void> {
  await request("DELETE", `/api/instances/${encodeURIComponent(name)}`, { confirm });
}

export async function fetchInstanceLogs(name: string, tail = 200, signal?: AbortSignal): Promise<string> {
  const res = await request("GET", `/api/instances/${encodeURIComponent(name)}/logs?tail=${tail}`, undefined, signal);
  if (!isRecord(res) || typeof res.logs !== "string") {
    throw new ApiError(0, "bad_answer", "Ядро ответило непонятно.");
  }
  return res.logs;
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
