import { afterEach, describe, expect, it, vi } from "vitest";
import {
  ApiError,
  errorMessage,
  parseInstallation,
  fetchDeadLetters,
  fetchSession,
  parseCatalogSnapshot,
  parseCatalogVersion,
  parseComponentEvent,
  parseComponentStatus,
  parseCoreInfo,
  parseDeadLetterItem,
  parseInstanceBackup,
  parseInstanceDetail,
  parseSession,
  parseSnapshotsStatus,
  parseUpdateOption,
  request,
  setUnauthorizedHandler,
} from "./api";

function reply(status: number, body?: unknown): Response {
  return new Response(body === undefined ? null : JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

afterEach(() => {
  vi.unstubAllGlobals();
  setUnauthorizedHandler(null);
});

describe("parseSession", () => {
  it("accepts the three states", () => {
    expect(parseSession({ state: "setup" })).toEqual({ state: "setup" });
    expect(parseSession({ state: "login" })).toEqual({ state: "login" });
    expect(parseSession({ state: "ok", account: { login: "alice", role: "owner" } })).toEqual({
      state: "ok",
      account: { login: "alice", role: "owner" },
    });
  });

  it("rejects malformed bodies", () => {
    expect(parseSession(null)).toBeNull();
    expect(parseSession({ state: "ok" })).toBeNull();
    expect(parseSession({ state: "ok", account: { login: 1 } })).toBeNull();
    expect(parseSession({ state: "other" })).toBeNull();
  });
});

describe("parseCoreInfo", () => {
  it("maps started_at", () => {
    expect(parseCoreInfo({ version: "1.2.3", started_at: "2026-12-10T12:00:00Z" })).toEqual({
      version: "1.2.3",
      startedAt: "2026-12-10T12:00:00Z",
    });
    expect(parseCoreInfo({ version: "1.2.3" })).toBeNull();
  });
});

describe("request", () => {
  it("sends JSON and returns the body", async () => {
    const fetchMock = vi.fn().mockResolvedValue(reply(200, { state: "setup" }));
    vi.stubGlobal("fetch", fetchMock);
    await expect(fetchSession()).resolves.toEqual({ state: "setup" });

    fetchMock.mockResolvedValue(reply(204));
    await expect(request("POST", "/api/logout", { a: 1 })).resolves.toBeNull();
    const [, init] = fetchMock.mock.calls[1];
    expect(init.method).toBe("POST");
    expect(init.headers).toEqual({ "Content-Type": "application/json" });
    expect(init.body).toBe('{"a":1}');
  });

  it("turns errors into ApiError with the core's message", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(403, { error: "bad_code", message: "Код не подходит." })));
    const err = await request("POST", "/api/setup", {}).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect((err as ApiError).code).toBe("bad_code");
    expect(errorMessage(err)).toBe("Код не подходит.");
  });

  it("reports a lost session, but not a failed sign-in", async () => {
    const lost = vi.fn();
    setUnauthorizedHandler(lost);
    vi.stubGlobal("fetch", vi.fn().mockImplementation(() => Promise.resolve(reply(401, { error: "x", message: "y" }))));

    await request("POST", "/api/login", {}).catch(() => {});
    expect(lost).not.toHaveBeenCalled();
    await request("GET", "/api/core").catch(() => {});
    expect(lost).toHaveBeenCalledOnce();
  });

  it("explains a core that does not answer", async () => {
    vi.stubGlobal("fetch", vi.fn().mockRejectedValue(new TypeError("Failed to fetch")));
    const err = await request("GET", "/api/core").catch((e: unknown) => e);
    expect(errorMessage(err)).toMatch(/не отвечает/);
  });
});

describe("components", () => {
  it("parses a status and maps checked_at", () => {
    expect(
      parseComponentStatus({
        name: "nats",
        state: "running",
        health: "healthy",
        since: "2026-12-10T12:00:00Z",
        checked_at: "2026-12-10T12:01:00Z",
      }),
    ).toEqual({
      name: "nats",
      state: "running",
      health: "healthy",
      since: "2026-12-10T12:00:00Z",
      checkedAt: "2026-12-10T12:01:00Z",
    });
    expect(parseComponentStatus({ name: "nats", state: "running" })).toBeNull();
    expect(parseComponentStatus({ name: "nats", state: "running", health: "ok", since: 5 })).toBeNull();
  });

  it("parses an event with and without exit code", () => {
    const base = { id: 1, at: "2026-12-10T12:00:00Z", component: "nats", kind: "exited", message: "" };
    expect(parseComponentEvent({ ...base, exit_code: 137 })).toEqual({ ...base, exitCode: 137 });
    expect(parseComponentEvent(base)).toEqual(base);
    expect(parseComponentEvent({ ...base, id: "1" })).toBeNull();
  });
});

describe("catalog and instances", () => {
  it("captures field errors from ApiError", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        reply(400, {
          error: "invalid_config",
          message: "bad cfg",
          fields: [{ path: "/port", message: "minimum 1" }],
        }),
      ),
    );
    const err = await request("POST", "/api/instances", {}).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect((err as ApiError).fields).toEqual([{ path: "/port", message: "minimum 1" }]);
  });

  it("parses catalog snapshot, version and instance detail", () => {
    expect(
      parseCatalogSnapshot({
        source: "file:///index.json",
        fetched_at: "2026-12-10T12:00:00Z",
        modules: [{ id: "demo", name: "Demo", summary: "Test", kind: "other", versions: ["1.0.0"] }],
      }),
    ).toEqual({
      source: "file:///index.json",
      fetchedAt: "2026-12-10T12:00:00Z",
      modules: [{ id: "demo", name: "Demo", summary: "Test", kind: "other", versions: ["1.0.0"] }],
    });

    expect(
      parseCatalogVersion({
        manifest: { id: "demo" },
        rights: [{ kind: "data", text: "none" }],
        rights_sha256: "abc",
        secrets: [{ key: "tok", title: "Токен" }],
        default_name: "demo",
      }),
    ).toEqual({
      manifest: { id: "demo" },
      rights: [{ kind: "data", text: "none" }],
      rightsSha256: "abc",
      configSchema: undefined,
      secrets: [{ key: "tok", title: "Токен" }],
      defaultName: "demo",
    });

    const detail = {
      name: "demo",
      module: "demo",
      version: "1.0.0",
      phase: "ready",
      desired: "running",
      state: "running",
      status: "ok",
      checks: [{ name: "db", status: "ok" }],
      config: { a: 1 },
      secrets: [{ key: "tok", title: "Токен", set: true }],
      rights: [{ kind: "data", text: "none" }],
    };
    expect(parseInstanceDetail(detail)).toMatchObject({ name: "demo", status: "ok", checks: [{ name: "db", status: "ok" }] });
    expect(parseInstanceDetail({ ...detail, pending_restored: true })?.pendingRestored).toBe(true);
    expect(parseInstanceDetail({ ...detail, pending_restored: false })?.pendingRestored).toBe(false);
    expect(parseInstanceDetail({ ...detail, pending_restored: 1 })).toBeNull();
    const ai_registry = {
      operations: { "assistant.chat": ["chat"] },
      providers: { "model-a": "llm-fake" },
      spheres_unavailable: true,
    };
    expect(parseInstanceDetail({ ...detail, ai_registry })?.aiRegistry).toEqual({
      operations: ai_registry.operations, providers: ai_registry.providers, spheres: [], spheresUnavailable: true,
    });
    expect(parseInstanceDetail({ ...detail, ai_registry: { ...ai_registry, providers: { x: 42 } } })).toBeNull();
    const pages = [{ path: "/ui/demo/", title: "Блокнот" }];
    expect(parseInstanceDetail({ ...detail, ui_pages: pages })?.uiPages).toEqual(pages);
    for (const path of ["/ui/other/", "/ui/demo/../gate/", "//example.com/", "/ui/demo/%2e%2e/gate/"]) {
      expect(parseInstanceDetail({ ...detail, ui_pages: [{ path, title: "Блокнот" }] })).toBeNull();
    }
  });
});

describe("updates, dead letters and snapshots", () => {
  it("parses update options and backups", () => {
    expect(
      parseUpdateOption({
        version: "2.0.0",
        summary: "Новые поля",
        rights: [{ kind: "bus", text: "Публикует demo.updated.v1" }],
        rights_sha256: "deadbeef",
        diff: {
          added: [{ kind: "bus", text: "Публикует demo.updated.v1" }],
          removed: [],
          expanded: true,
          major_bump: true,
          same_hash: false,
        },
        needs_consent: true,
        config_valid: true,
        missing_secrets: [],
      }),
    ).toMatchObject({
      version: "2.0.0",
      needsConsent: true,
      diff: { expanded: true, majorBump: true, sameHash: false },
    });

    expect(
      parseInstanceBackup({
        id: "01ABCDEF",
        version: "1.1.0",
        has_db: true,
        has_volume: true,
        size_bytes: 2048,
        created_at: "2026-12-11T10:00:00Z",
      }),
    ).toEqual({
      id: "01ABCDEF",
      version: "1.1.0",
      hasDb: true,
      hasVolume: true,
      sizeBytes: 2048,
      createdAt: "2026-12-11T10:00:00Z",
    });
  });

  it("parses dead letters and forwards filters", async () => {
    const raw = {
      seq: 7,
      id: "ev-1",
      type: "probe.pinged.v1",
      source: "alterme://probe-a",
      instance: "probe-a",
      time: "2026-12-11T10:00:00Z",
      stored_at: "2026-12-11T10:00:05Z",
      spheres: ["work"],
      subject: "evt.probe.pinged.v1.probe-a",
      stream: "EVT_probe",
      stream_seq: 12,
      consumer: "c-probe-b",
      deliveries: 5,
      reason: "max_deliveries",
      error: "handler failed",
    };
    expect(parseDeadLetterItem(raw)).toMatchObject({
      seq: 7,
      streamSeq: 12,
      storedAt: "2026-12-11T10:00:05Z",
      spheres: ["work"],
    });

    const fetchMock = vi.fn().mockResolvedValue(reply(200, { items: [raw] }));
    vi.stubGlobal("fetch", fetchMock);
    const items = await fetchDeadLetters({ instance: "probe-a", reason: "envelope", limit: 25 });
    expect(items).toHaveLength(1);
    expect(fetchMock.mock.calls[0][0]).toBe("/api/dead-letters?instance=probe-a&reason=envelope&limit=25");
  });

  it("parses snapshots status", () => {
    expect(
      parseSnapshotsStatus({
        snapshots: [
          {
            id: "snap-1",
            filename: "alterme-snapshot-1.tar",
            kind: "manual",
            size_bytes: 4096,
            key_fingerprint: "fp1",
            created_at: "2026-12-11T03:00:00Z",
          },
        ],
        settings: { enabled: true, hour_utc: 3, keep: 7, last_auto_at: "2026-12-11T03:00:00Z" },
        running: false,
        current_key_fingerprint: "fp2",
      }),
    ).toEqual({
      snapshots: [
        {
          id: "snap-1",
          filename: "alterme-snapshot-1.tar",
          kind: "manual",
          sizeBytes: 4096,
          keyFingerprint: "fp1",
          createdAt: "2026-12-11T03:00:00Z",
        },
      ],
      settings: { enabled: true, hourUtc: 3, keep: 7, lastAutoAt: "2026-12-11T03:00:00Z" },
      running: false,
      currentKeyFingerprint: "fp2",
    });
  });

  it("keeps the last successful snapshot, failure and retry time together", () => {
    const status = {
      settings: { enabled: true, hour_utc: 3, keep: 7, last_auto_at: "2026-12-11T03:00:00Z" },
      running: false,
      last_error: "busy",
      next_retry_at: "2026-12-12T03:05:00Z",
    };
    expect(parseSnapshotsStatus(status)).toMatchObject({
      settings: { lastAutoAt: status.settings.last_auto_at },
      lastError: "busy",
      nextRetryAt: status.next_retry_at,
    });
    expect(parseSnapshotsStatus({ ...status, next_retry_at: "later" })).toBeNull();
    expect(parseSnapshotsStatus({ ...status, next_retry_at: 1 })).toBeNull();
  });
});

describe("parseInstallation", () => {
  it("reads the installation timezone with the change result", () => {
    expect(
      parseInstallation({ timezone: "", effective: "UTC", default: "UTC", restarted: ["demo"], pending: [] }),
    ).toEqual({ timezone: "", effective: "UTC", default: "UTC", restarted: ["demo"], pending: [] });
    expect(parseInstallation({ timezone: "Europe/Berlin", effective: "Europe/Berlin", default: "UTC" })).toEqual({
      timezone: "Europe/Berlin",
      effective: "Europe/Berlin",
      default: "UTC",
    });
  });

  it("rejects malformed answers", () => {
    expect(parseInstallation({ timezone: 3, effective: "UTC", default: "UTC" })).toBeNull();
    expect(parseInstallation({ timezone: "", effective: "UTC" })).toBeNull();
    expect(parseInstallation({ timezone: "", effective: "UTC", default: "UTC", restarted: [1] })).toBeNull();
  });
});
