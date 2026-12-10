import { useEffect, useState } from "react";
import { fetchHealth, type Health } from "./health";

type State = { kind: "loading" } | { kind: "ok"; health: Health } | { kind: "error" };

export function App() {
  const [state, setState] = useState<State>({ kind: "loading" });

  useEffect(() => {
    const ctrl = new AbortController();
    fetchHealth(ctrl.signal)
      .then((health) => setState(health ? { kind: "ok", health } : { kind: "error" }))
      .catch(() => {
        if (!ctrl.signal.aborted) setState({ kind: "error" });
      });
    return () => ctrl.abort();
  }, []);

  return (
    <main>
      <h1>AlterMe</h1>
      {state.kind === "loading" && <p>Проверяю ядро…</p>}
      {state.kind === "ok" && (
        <p>
          Ядро работает, версия {state.health.version}.
        </p>
      )}
      {state.kind === "error" && <p>Ядро не отвечает.</p>}
    </main>
  );
}
