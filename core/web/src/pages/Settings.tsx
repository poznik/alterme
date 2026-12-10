import { useState, type FormEvent } from "react";
import { changePassword, errorMessage, logoutAll } from "../api";
import { maxPasswordLength, minPasswordLength, validatePasswordChange, type PasswordChangeInput } from "../forms";
import { Field } from "../ui/Field";

const empty: PasswordChangeInput = { current: "", next: "", next2: "" };

export function Settings({ onSignedOut }: { onSignedOut: () => void }) {
  return (
    <>
      <h1>Настройки</h1>
      <PasswordForm />
      <Sessions onSignedOut={onSignedOut} />
    </>
  );
}

function PasswordForm() {
  const [form, setForm] = useState<PasswordChangeInput>(empty);
  const [message, setMessage] = useState<{ kind: "ok" | "error"; text: string } | null>(null);
  const [busy, setBusy] = useState(false);
  const set = (key: keyof PasswordChangeInput) => (value: string) => setForm((f) => ({ ...f, [key]: value }));

  async function submit(e: FormEvent) {
    e.preventDefault();
    const problem = validatePasswordChange(form);
    if (problem) {
      setMessage({ kind: "error", text: problem });
      return;
    }
    setBusy(true);
    setMessage(null);
    try {
      await changePassword(form.current, form.next);
      setForm(empty);
      setMessage({ kind: "ok", text: "Пароль сменён. Другие устройства вышли." });
    } catch (err) {
      setMessage({ kind: "error", text: errorMessage(err) });
    } finally {
      setBusy(false);
    }
  }

  const pw = { minLength: minPasswordLength, maxLength: maxPasswordLength };

  return (
    <form className="card narrow" onSubmit={submit} noValidate>
      <h2>Пароль входа</h2>
      <Field label="Текущий пароль" type="password" value={form.current} onChange={set("current")} autoComplete="current-password" />
      <Field label="Новый пароль" type="password" value={form.next} onChange={set("next")} autoComplete="new-password" {...pw} />
      <Field label="Ещё раз" type="password" value={form.next2} onChange={set("next2")} autoComplete="new-password" {...pw} />
      {message && (
        <p className={message.kind} role={message.kind === "error" ? "alert" : "status"}>
          {message.text}
        </p>
      )}
      <button type="submit" className="primary" disabled={busy}>
        {busy ? "Меняю…" : "Сменить пароль"}
      </button>
      <p className="note">Пароль снимков меняется отдельно — вместе со снимками установки.</p>
    </form>
  );
}

function Sessions({ onSignedOut }: { onSignedOut: () => void }) {
  const [error, setError] = useState<string | null>(null);

  async function everywhere() {
    try {
      await logoutAll();
      onSignedOut();
    } catch (err) {
      setError(errorMessage(err));
    }
  }

  return (
    <section className="card narrow">
      <h2>Сеансы</h2>
      <p className="mute">Завершает вход на всех устройствах, включая это.</p>
      {error && (
        <p className="error" role="alert">
          {error}
        </p>
      )}
      <button type="button" onClick={everywhere}>
        Выйти на всех устройствах
      </button>
    </section>
  );
}
