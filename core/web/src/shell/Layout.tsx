import { useEffect, useState } from "react";
import { NavLink, Outlet } from "react-router";
import { errorMessage, fetchCoreInfo, logout, type Account } from "../api";

const sectionsBefore = [
  { to: "/health", title: "Здоровье" },
  { to: "/modules", title: "Модули" },
];

const sectionsAfter = [
  { to: "/catalog", title: "Каталог" },
  { to: "/dead-letters", title: "Мёртвые письма" },
  { to: "/settings", title: "Настройки" },
  { to: "/docs", title: "Документация" },
];

export function Layout({ account, onSignedOut }: { account: Account; onSignedOut: () => void }) {
  const [error, setError] = useState<string | null>(null);
  const [uiPort, setUiPort] = useState<number | undefined>();

  useEffect(() => {
    const ctrl = new AbortController();
    fetchCoreInfo(ctrl.signal)
      .then((info) => setUiPort(info.uiPort))
      .catch(() => {});
    return () => ctrl.abort();
  }, []);

  async function signOut() {
    try {
      await logout();
      onSignedOut();
    } catch (err) {
      setError(errorMessage(err));
    }
  }

  const gateHref = uiPort ? `https://${window.location.hostname}:${uiPort}/ui/gate/` : null;

  return (
    <div className="shell">
      <nav className="nav" aria-label="Разделы">
        <div className="brand">AlterMe</div>
        <ul>
          {sectionsBefore.map((s) => (
            <li key={s.to}>
              <NavLink to={s.to}>{s.title}</NavLink>
            </li>
          ))}
          {gateHref && (
            <li>
              <a href={gateHref}>Доступ</a>
            </li>
          )}
          {sectionsAfter.map((s) => (
            <li key={s.to}>
              <NavLink to={s.to}>{s.title}</NavLink>
            </li>
          ))}
        </ul>
        <div className="who">
          <span title="Вы вошли как">{account.login}</span>
          <button type="button" className="link" onClick={signOut}>
            Выйти
          </button>
        </div>
      </nav>
      <main className="content">
        {error && (
          <p className="error" role="alert">
            {error}
          </p>
        )}
        <Outlet context={{ uiPort }} />
      </main>
    </div>
  );
}
