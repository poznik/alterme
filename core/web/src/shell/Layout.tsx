import { useState } from "react";
import { NavLink, Outlet } from "react-router";
import { errorMessage, logout, type Account } from "../api";

const sections = [
  { to: "/health", title: "Здоровье" },
  { to: "/modules", title: "Модули" },
  { to: "/catalog", title: "Каталог" },
  { to: "/settings", title: "Настройки" },
  { to: "/docs", title: "Документация" },
];

export function Layout({ account, onSignedOut }: { account: Account; onSignedOut: () => void }) {
  const [error, setError] = useState<string | null>(null);

  async function signOut() {
    try {
      await logout();
      onSignedOut();
    } catch (err) {
      setError(errorMessage(err));
    }
  }

  return (
    <div className="shell">
      <nav className="nav" aria-label="Разделы">
        <div className="brand">AlterMe</div>
        <ul>
          {sections.map((s) => (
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
        <Outlet />
      </main>
    </div>
  );
}
