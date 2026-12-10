import { useState, type FormEvent } from "react";
import { errorMessage, setup } from "../api";
import { maxPasswordLength, minPasswordLength, validateSetup, type SetupInput } from "../forms";
import { Field } from "../ui/Field";

const empty: SetupInput = {
  code: "",
  login: "",
  password: "",
  password2: "",
  snapshotPassword: "",
  snapshotPassword2: "",
};

export function Setup({ onDone }: { onDone: () => void }) {
  const [form, setForm] = useState<SetupInput>(empty);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const set = (key: keyof SetupInput) => (value: string) => setForm((f) => ({ ...f, [key]: value }));

  async function submit(e: FormEvent) {
    e.preventDefault();
    const problem = validateSetup(form);
    if (problem) {
      setError(problem);
      return;
    }
    setBusy(true);
    setError(null);
    try {
      await setup(form);
      onDone();
    } catch (err) {
      setError(errorMessage(err));
      setBusy(false);
    }
  }

  const pw = { minLength: minPasswordLength, maxLength: maxPasswordLength };

  return (
    <main className="auth">
      <form className="card auth-card" onSubmit={submit} noValidate>
        <h1>Регистрация владельца</h1>
        <p className="mute">
          Владельцем станет тот, кто введёт одноразовый код. Ядро напечатало его в журнал при запуске; новый код
          выдаёт команда <code>alterme-core setup-code</code>.
        </p>

        <Field label="Одноразовый код" value={form.code} onChange={set("code")} autoComplete="one-time-code" spellCheck={false} placeholder="XXXX-XXXX-XXXX-XXXX" autoFocus />
        <Field label="Логин" value={form.login} onChange={set("login")} autoComplete="username" spellCheck={false} />

        <fieldset>
          <legend>Пароль входа</legend>
          <Field label="Пароль" type="password" value={form.password} onChange={set("password")} autoComplete="new-password" {...pw} />
          <Field label="Ещё раз" type="password" value={form.password2} onChange={set("password2")} autoComplete="new-password" {...pw} />
        </fieldset>

        <fieldset>
          <legend>Пароль снимков</legend>
          <p className="note">
            Им шифруются снимки установки. Ядро его не хранит и восстановить не сможет: без него снимок бесполезен.
            Запишите его в надёжное место. Он должен отличаться от пароля входа.
          </p>
          <Field label="Пароль снимков" type="password" value={form.snapshotPassword} onChange={set("snapshotPassword")} autoComplete="off" {...pw} />
          <Field label="Ещё раз" type="password" value={form.snapshotPassword2} onChange={set("snapshotPassword2")} autoComplete="off" {...pw} />
        </fieldset>

        {error && (
          <p className="error" role="alert">
            {error}
          </p>
        )}
        <button type="submit" className="primary" disabled={busy}>
          {busy ? "Регистрирую…" : "Зарегистрироваться"}
        </button>
      </form>
    </main>
  );
}
