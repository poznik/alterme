import { useEffect, useState } from "react";
import { errorMessage, fetchCoreInfo, type CoreInfo } from "../api";

type State = { kind: "loading" } | { kind: "ok"; info: CoreInfo } | { kind: "error"; message: string };

function formatTime(iso: string): string {
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleString("ru-RU");
}

export function Health() {
  const [state, setState] = useState<State>({ kind: "loading" });

  useEffect(() => {
    const ctrl = new AbortController();
    fetchCoreInfo(ctrl.signal)
      .then((info) => setState({ kind: "ok", info }))
      .catch((e: unknown) => {
        if (!ctrl.signal.aborted) setState({ kind: "error", message: errorMessage(e) });
      });
    return () => ctrl.abort();
  }, []);

  return (
    <>
      <h1>Здоровье</h1>
      <section className="card">
        <h2>Ядро</h2>
        {state.kind === "loading" && <p className="mute">Проверяю…</p>}
        {state.kind === "error" && <p className="error">{state.message}</p>}
        {state.kind === "ok" && (
          <dl className="facts">
            <dt>Состояние</dt>
            <dd>
              <span className="tag ok">работает</span>
            </dd>
            <dt>Версия</dt>
            <dd>
              <code>{state.info.version}</code>
            </dd>
            <dt>Запущено</dt>
            <dd>{formatTime(state.info.startedAt)}</dd>
          </dl>
        )}
      </section>
      <section className="card">
        <h2>Системные компоненты</h2>
        <p className="mute">Шина NATS и Postgres появятся здесь на следующем шаге.</p>
      </section>
    </>
  );
}
