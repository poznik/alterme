import { useCallback, useEffect, useState } from "react";
import { Navigate, Route, Routes } from "react-router";
import { errorMessage, fetchSession, setUnauthorizedHandler, type Session } from "./api";
import { Login } from "./auth/Login";
import { Setup } from "./auth/Setup";
import { Layout } from "./shell/Layout";
import { Catalog, CatalogInstall } from "./pages/Catalog";
import { DeadLetters } from "./pages/DeadLetters";
import { Docs } from "./pages/Docs";
import { Health } from "./pages/Health";
import { ModuleDetail, Modules } from "./pages/Modules";
import { NotFound } from "./pages/Placeholders";
import { Settings } from "./pages/Settings";

type State = { kind: "loading" } | { kind: "error"; message: string } | { kind: "ready"; session: Session };

export function App() {
  const [state, setState] = useState<State>({ kind: "loading" });

  const refresh = useCallback(() => {
    fetchSession()
      .then((session) => setState({ kind: "ready", session }))
      .catch((e: unknown) => setState({ kind: "error", message: errorMessage(e) }));
  }, []);

  useEffect(() => {
    refresh();
    setUnauthorizedHandler(refresh);
    return () => setUnauthorizedHandler(null);
  }, [refresh]);

  if (state.kind === "loading") return <p className="splash">Связываюсь с ядром…</p>;
  if (state.kind === "error")
    return (
      <div className="splash">
        <p>{state.message}</p>
        <button type="button" onClick={refresh}>
          Повторить
        </button>
      </div>
    );

  const { session } = state;
  if (session.state === "setup")
    return (
      <Routes>
        <Route path="/setup" element={<Setup onDone={refresh} />} />
        <Route path="*" element={<Navigate to="/setup" replace />} />
      </Routes>
    );
  if (session.state === "login")
    return (
      <Routes>
        <Route path="/login" element={<Login onDone={refresh} />} />
        <Route path="*" element={<Navigate to="/login" replace />} />
      </Routes>
    );

  return (
    <Routes>
      <Route element={<Layout account={session.account} onSignedOut={refresh} />}>
        <Route index element={<Navigate to="/health" replace />} />
        <Route path="/setup" element={<Navigate to="/health" replace />} />
        <Route path="/login" element={<Navigate to="/health" replace />} />
        <Route path="/health" element={<Health />} />
        <Route path="/modules" element={<Modules />} />
        <Route path="/modules/:name" element={<ModuleDetail />} />
        <Route path="/catalog" element={<Catalog />} />
        <Route path="/catalog/:id/:version" element={<CatalogInstall />} />
        <Route path="/dead-letters" element={<DeadLetters />} />
        <Route path="/settings" element={<Settings onSignedOut={refresh} />} />
        <Route path="/docs" element={<Docs />} />
        <Route path="*" element={<NotFound />} />
      </Route>
    </Routes>
  );
}
