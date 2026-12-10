import { useState, type FormEvent } from "react";
import { errorMessage, login } from "../api";
import { Field } from "../ui/Field";

export function Login({ onDone }: { onDone: () => void }) {
  const [name, setName] = useState("");
  const [password, setPassword] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  async function submit(e: FormEvent) {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      await login(name, password);
      onDone();
    } catch (err) {
      setError(errorMessage(err));
      setBusy(false);
    }
  }

  return (
    <main className="auth">
      <form className="card auth-card" onSubmit={submit}>
        <h1>Вход в AlterMe</h1>
        <Field label="Логин" value={name} onChange={setName} autoComplete="username" spellCheck={false} autoFocus required />
        <Field label="Пароль" type="password" value={password} onChange={setPassword} autoComplete="current-password" required />
        {error && (
          <p className="error" role="alert">
            {error}
          </p>
        )}
        <button type="submit" className="primary" disabled={busy}>
          {busy ? "Вхожу…" : "Войти"}
        </button>
      </form>
    </main>
  );
}
