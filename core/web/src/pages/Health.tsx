import { useEffect, useState } from "react";
import {
  errorMessage,
  fetchComponentEvents,
  fetchComponents,
  fetchCoreInfo,
  type ComponentEvent,
  type ComponentStatus,
  type CoreInfo,
} from "../api";

const pollMs = 5000;

type Load<T> = { kind: "loading" } | { kind: "ok"; data: T } | { kind: "error"; message: string };

function formatTime(iso: string): string {
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleString("ru-RU");
}

const componentNames: Record<string, string> = {
  docker: "Docker",
  nats: "Шина NATS",
  postgres: "Postgres",
  gate: "Вахтёр",
};

const stateLabels: Record<string, { text: string; tone: string }> = {
  running: { text: "работает", tone: "ok" },
  starting: { text: "запускается", tone: "warn" },
  restarting: { text: "перезапускается", tone: "warn" },
  failing: { text: "сбоит", tone: "bad" },
  stopped: { text: "остановлен", tone: "bad" },
  unavailable: { text: "недоступен", tone: "bad" },
  unknown: { text: "неизвестно", tone: "" },
};

const kindLabels: Record<string, string> = {
  created: "создан",
  missing: "контейнер пропал",
  recreated: "создан заново",
  restarted: "запущен снова",
  started: "поднят Docker",
  exited: "остановился",
  oom: "не хватило памяти",
  failing: "сбоит",
  unhealthy: "проверка не проходит",
  healthy: "проверка снова проходит",
  reloaded: "настройки перечитаны",
  reload_failed: "настройки не перечитаны",
  unavailable: "нет связи",
  available: "связь восстановлена",
  installed: "установлен",
  install_failed: "установка не удалась",
  removed: "удалён",
  silent: "нет пульса",
  config_applied: "применены настройки",
  canary_ok: "канарейка: чисто",
  canary_leak: "канарейка: утечка данных",
  canary_silent: "канарейка: модуль молчит",
};

const badKinds = new Set([
  "missing",
  "exited",
  "oom",
  "failing",
  "unhealthy",
  "reload_failed",
  "unavailable",
  "install_failed",
  "silent",
  "canary_leak",
  "canary_silent",
]);

function componentName(name: string): string {
  if (name.startsWith("mod-")) return "модуль " + name.slice(4);
  return componentNames[name] ?? name;
}

/** Calls load now and every pollMs while the tab is visible. */
function usePoll<T>(load: (signal: AbortSignal) => Promise<T>): Load<T> {
  const [state, setState] = useState<Load<T>>({ kind: "loading" });

  useEffect(() => {
    let ctrl = new AbortController();
    let timer: number | undefined;
    const tick = () => {
      ctrl = new AbortController();
      const signal = ctrl.signal;
      load(signal)
        .then((data) => setState({ kind: "ok", data }))
        .catch((e: unknown) => {
          if (!signal.aborted) setState({ kind: "error", message: errorMessage(e) });
        })
        .finally(() => {
          if (!signal.aborted && !document.hidden) timer = window.setTimeout(tick, pollMs);
        });
    };
    const onVisibility = () => {
      window.clearTimeout(timer);
      if (!document.hidden) tick();
    };
    tick();
    document.addEventListener("visibilitychange", onVisibility);
    return () => {
      ctrl.abort();
      window.clearTimeout(timer);
      document.removeEventListener("visibilitychange", onVisibility);
    };
  }, [load]);

  return state;
}

const loadComponents = (signal: AbortSignal) => fetchComponents(signal);
const loadEvents = (signal: AbortSignal) => fetchComponentEvents(50, signal);

function StateTag({ state }: { state: string }) {
  const label = stateLabels[state] ?? { text: state, tone: "" };
  return <span className={"tag " + label.tone}>{label.text}</span>;
}

function GateFacts({ details }: { details: Record<string, unknown> }) {
  const kid = typeof details.kid === "string" ? details.kid : "";
  const issued = typeof details.issued_24h === "number" ? details.issued_24h : 0;
  const denied = typeof details.denied_24h === "number" ? details.denied_24h : 0;
  const canary =
    typeof details.canary === "object" && details.canary !== null
      ? (details.canary as { status?: unknown; at?: unknown; message?: unknown })
      : null;
  const cStatus = typeof canary?.status === "string" ? canary.status : "idle";
  const cMsg = typeof canary?.message === "string" ? canary.message : "";
  const tone = cStatus === "ok" ? "ok" : cStatus === "leak" ? "bad" : cStatus === "silent" ? "warn" : "";
  const label =
    cStatus === "ok"
      ? "чисто"
      : cStatus === "leak"
        ? "утечка"
        : cStatus === "silent"
          ? "молчит"
          : "нечего проверять";

  return (
    <>
      {kid && (
        <>
          <dt>Ключ</dt>
          <dd>
            <code>{kid}</code>
          </dd>
        </>
      )}
      <dt>За сутки</dt>
      <dd>
        выдано {issued}, отказов {denied}
      </dd>
      <dt>Канарейка</dt>
      <dd>
        <span className={"tag " + tone}>{label}</span>
        {cMsg && cStatus !== "idle" && <span className="mute"> · {cMsg}</span>}
      </dd>
    </>
  );
}

function ComponentCard({ c }: { c: ComponentStatus }) {
  return (
    <section className="card component">
      <h2>
        {componentName(c.name)} <StateTag state={c.state} />
      </h2>
      <dl className="facts">
        {c.name !== "docker" && c.state !== "unknown" && (
          <>
            <dt>Проверка</dt>
            <dd>
              {c.health === "healthy" && "проходит"}
              {c.health === "unhealthy" && <span className="bad-text">не проходит</span>}
              {c.health === "unknown" && <span className="mute">ещё не было</span>}
            </dd>
          </>
        )}
        {c.since && (
          <>
            <dt>С</dt>
            <dd>{formatTime(c.since)}</dd>
          </>
        )}
        {c.image && (
          <>
            <dt>Образ</dt>
            <dd>
              <code title={c.image}>{c.image.split("@")[0]}</code>
            </dd>
          </>
        )}
        {c.name === "gate" && c.details && <GateFacts details={c.details} />}
      </dl>
      {c.message && <p className="note">{c.message}</p>}
    </section>
  );
}

function EventRow({ e }: { e: ComponentEvent }) {
  return (
    <li className={badKinds.has(e.kind) ? "bad" : ""}>
      <time dateTime={e.at}>{formatTime(e.at)}</time>
      <b>{componentName(e.component)}</b>
      <span>
        {kindLabels[e.kind] ?? e.kind}
        {e.exitCode !== undefined && <span className="mute"> · код {e.exitCode}</span>}
        {e.message && <span className="mute"> · {e.message}</span>}
      </span>
    </li>
  );
}

export function Health() {
  const [core, setCore] = useState<Load<CoreInfo>>({ kind: "loading" });
  const components = usePoll(loadComponents);
  const events = usePoll(loadEvents);

  useEffect(() => {
    const ctrl = new AbortController();
    fetchCoreInfo(ctrl.signal)
      .then((data) => setCore({ kind: "ok", data }))
      .catch((e: unknown) => {
        if (!ctrl.signal.aborted) setCore({ kind: "error", message: errorMessage(e) });
      });
    return () => ctrl.abort();
  }, []);

  return (
    <>
      <h1>Здоровье</h1>
      <div className="components">
        <section className="card component">
          <h2>
            Ядро {core.kind === "ok" && <span className="tag ok">работает</span>}
          </h2>
          {core.kind === "loading" && <p className="mute">Проверяю…</p>}
          {core.kind === "error" && <p className="error">{core.message}</p>}
          {core.kind === "ok" && (
            <dl className="facts">
              <dt>Версия</dt>
              <dd>
                <code>{core.data.version}</code>
              </dd>
              <dt>Запущено</dt>
              <dd>{formatTime(core.data.startedAt)}</dd>
            </dl>
          )}
        </section>
        {components.kind === "ok" && components.data.map((c) => <ComponentCard key={c.name} c={c} />)}
      </div>
      {components.kind === "error" && <p className="error">{components.message}</p>}
      {components.kind === "ok" && components.data.length === 0 && (
        <p className="mute">Ядро запущено без Docker: системные компоненты не отслеживаются.</p>
      )}

      <section className="card">
        <h2>Журнал</h2>
        {events.kind === "loading" && <p className="mute">Загружаю…</p>}
        {events.kind === "error" && <p className="error">{events.message}</p>}
        {events.kind === "ok" && events.data.length === 0 && <p className="mute">Событий пока нет.</p>}
        {events.kind === "ok" && events.data.length > 0 && (
          <ul className="journal">
            {events.data.map((e) => (
              <EventRow key={e.id} e={e} />
            ))}
          </ul>
        )}
      </section>
    </>
  );
}
