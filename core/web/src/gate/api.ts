export type Sphere = { id: string; title: string; created_at: string };
export type MemberAccount = { channel: string; account: string };
export type Member = {
  id: string;
  name: string;
  is_owner: boolean;
  read: string[];
  write: string[];
  acts: string[];
  accounts: MemberAccount[];
  created_at: string;
};
export type Place = {
  id: string;
  title: string;
  channel: string;
  address: string;
  assistant?: string;
  write: string[];
  members: string[];
  read: string[];
  created_at: string;
};
export type GateInstance = {
  name: string;
  data_access: string;
  data_owner: boolean;
  is_channel: boolean;
  acts: string[];
  running: boolean;
};
export type KeyView = { kid: string; active: boolean; created_at: string; retire_at?: string };
export type PassLogEntry = {
  id: number;
  at: string;
  kind: string;
  source: string;
  member?: string;
  place?: string;
  result: string;
  reason?: string;
  jti?: string;
  read: string[];
  write: string[];
  acts: string[];
};
export type CanarySummary = {
  status: string;
  at?: string;
  message?: string;
  owners?: { instance: string; status: string; message?: string }[];
};
export type GateStatus = {
  kid?: string;
  issued_24h: number;
  denied_24h: number;
  canary: CanarySummary;
  core_port?: string;
};

async function call<T>(method: "GET" | "POST" | "PUT" | "DELETE", path: string, body?: unknown): Promise<T> {
  const res = await fetch(path, {
    method,
    headers: body === undefined ? undefined : { "Content-Type": "application/json" },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (res.status === 204) return null as T;
  let data: unknown = null;
  try {
    data = await res.json();
  } catch {
    // ignore
  }
  if (!res.ok) {
    const msg =
      typeof data === "object" && data !== null && "message" in data && typeof data.message === "string"
        ? data.message
        : `Ошибка ${res.status}`;
    throw new Error(msg);
  }
  return data as T;
}

export const gateApi = {
  status: () => call<GateStatus>("GET", "./api/status"),
  spheres: () => call<{ spheres: Sphere[] }>("GET", "./api/spheres").then((r) => r.spheres),
  createSphere: (id: string, title: string) => call<Sphere>("POST", "./api/spheres", { id, title }),
  updateSphere: (id: string, title: string) => call<Sphere>("PUT", `./api/spheres/${encodeURIComponent(id)}`, { title }),
  deleteSphere: (id: string) => call<void>("DELETE", `./api/spheres/${encodeURIComponent(id)}`),

  members: () => call<{ members: Member[] }>("GET", "./api/members").then((r) => r.members),
  createMember: (m: Omit<Member, "is_owner" | "created_at">) => call<Member>("POST", "./api/members", m),
  updateMember: (m: Omit<Member, "is_owner" | "created_at">) =>
    call<Member>("PUT", `./api/members/${encodeURIComponent(m.id)}`, m),
  deleteMember: (id: string) => call<void>("DELETE", `./api/members/${encodeURIComponent(id)}`),

  places: () => call<{ places: Place[] }>("GET", "./api/places").then((r) => r.places),
  createPlace: (p: Omit<Place, "read" | "created_at">) => call<Place>("POST", "./api/places", p),
  updatePlace: (p: Omit<Place, "read" | "created_at">) =>
    call<Place>("PUT", `./api/places/${encodeURIComponent(p.id)}`, p),
  deletePlace: (id: string) => call<void>("DELETE", `./api/places/${encodeURIComponent(id)}`),

  acts: () => call<{ acts: string[] }>("GET", "./api/acts").then((r) => r.acts),
  instances: () => call<{ instances: GateInstance[] }>("GET", "./api/instances").then((r) => r.instances),
  keys: () => call<{ keys: KeyView[] }>("GET", "./api/keys").then((r) => r.keys),
  rotateKey: (urgent: boolean) => call<{ kid: string }>("POST", "./api/keys/rotate", { urgent }),

  log: (source: string, result: string, before?: number) => {
    const q = new URLSearchParams();
    if (source) q.set("source", source);
    if (result) q.set("result", result);
    if (before) q.set("before", String(before));
    const qs = q.toString();
    return call<{ entries: PassLogEntry[] }>("GET", "./api/log" + (qs ? "?" + qs : "")).then((r) => r.entries);
  },
  runCanary: () => call<CanarySummary>("POST", "./api/canary", {}),
};
