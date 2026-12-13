import { useCallback, useEffect, useState, type FormEvent } from "react";
import {
  changePassword,
  changeSnapshotPassword,
  deleteSnapshot,
  errorMessage,
  fetchInstallation,
  fetchSnapshots,
  logoutAll,
  snapshotDownloadUrl,
  startSnapshot,
  updateSnapshotSettings,
  updateTimezone,
  type InstallationSettings,
  type SnapshotsStatus,
} from "../api";
import {
  maxPasswordLength,
  minPasswordLength,
  validatePasswordChange,
  validateSnapshotPasswordChange,
  type PasswordChangeInput,
  type SnapshotPasswordChangeInput,
} from "../forms";
import { Field } from "../ui/Field";

const empty: PasswordChangeInput = { current: "", next: "", next2: "" };
const emptySnapPw: SnapshotPasswordChangeInput = { currentPassword: "", newPassword: "", newPassword2: "" };

function formatTime(iso: string): string {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleString("ru-RU", { dateStyle: "short", timeStyle: "medium" });
}

function formatBytes(n: number): string {
  if (n < 1024) return `${n} Б`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} КБ`;
  return `${(n / (1024 * 1024)).toFixed(1)} МБ`;
}

export function Settings({ onSignedOut }: { onSignedOut: () => void }) {
  const [snapReload, setSnapReload] = useState(0);
  return (
    <>
      <h1>Настройки</h1>
      <PasswordForm />
      <TimezoneForm />
      <SnapshotPasswordForm onChanged={() => setSnapReload((n) => n + 1)} />
      <SnapshotsSection reloadKey={snapReload} />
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
    </form>
  );
}

function TimezoneForm() {
  const [current, setCurrent] = useState<InstallationSettings | null>(null);
  const [value, setValue] = useState("");
  const [message, setMessage] = useState<{ kind: "ok" | "error"; text: string } | null>(null);
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    const ctrl = new AbortController();
    fetchInstallation(ctrl.signal)
      .then((s) => {
        setCurrent(s);
        setValue(s.timezone);
      })
      .catch((err) => {
        if (!ctrl.signal.aborted) setMessage({ kind: "error", text: errorMessage(err) });
      });
    return () => ctrl.abort();
  }, []);

  async function submit(e: FormEvent) {
    e.preventDefault();
    setBusy(true);
    setMessage(null);
    try {
      const s = await updateTimezone(value.trim());
      setCurrent(s);
      setValue(s.timezone);
      const restarted = s.restarted?.length ? ` Перезапущены: ${s.restarted.join(", ")}.` : "";
      const pending = s.pending?.length ? ` Применится при следующем запуске: ${s.pending.join(", ")}.` : "";
      setMessage({ kind: "ok", text: `Модули получили пояс ${s.effective}.${restarted}${pending}` });
    } catch (err) {
      setMessage({ kind: "error", text: errorMessage(err) });
    } finally {
      setBusy(false);
    }
  }

  return (
    <form className="card narrow" onSubmit={submit} noValidate>
      <h2>Часовой пояс</h2>
      <p className="note">
        По нему модули отправляют утреннюю сводку, соблюдают тихие часы и показывают время. Нужно имя IANA,
        например Europe/Berlin. Пустое поле — {current ? current.default : "пояс сервера"}.
      </p>
      <Field label="Пояс" value={value} onChange={setValue} autoComplete="off" maxLength={64} />
      {current && <p className="note">Сейчас действует: {current.effective}</p>}
      {message && (
        <p className={message.kind} role={message.kind === "error" ? "alert" : "status"}>
          {message.text}
        </p>
      )}
      <button type="submit" className="primary" disabled={busy || !current}>
        {busy ? "Сохраняю…" : "Сохранить пояс"}
      </button>
    </form>
  );
}

function SnapshotPasswordForm({ onChanged }: { onChanged: () => void }) {
  const [form, setForm] = useState<SnapshotPasswordChangeInput>(emptySnapPw);
  const [message, setMessage] = useState<{ kind: "ok" | "error"; text: string } | null>(null);
  const [busy, setBusy] = useState(false);
  const set = (key: keyof SnapshotPasswordChangeInput) => (value: string) =>
    setForm((f) => ({ ...f, [key]: value }));

  async function submit(e: FormEvent) {
    e.preventDefault();
    const problem = validateSnapshotPasswordChange(form);
    if (problem) {
      setMessage({ kind: "error", text: problem });
      return;
    }
    setBusy(true);
    setMessage(null);
    try {
      await changeSnapshotPassword(form.currentPassword, form.newPassword);
      setForm(emptySnapPw);
      setMessage({
        kind: "ok",
        text: "Пароль снимков сменён. Прежние снимки остались зашифрованы прежним паролем.",
      });
      onChanged();
    } catch (err) {
      setMessage({ kind: "error", text: errorMessage(err) });
    } finally {
      setBusy(false);
    }
  }

  const pw = { minLength: minPasswordLength, maxLength: maxPasswordLength };

  return (
    <form className="card narrow" onSubmit={submit} noValidate>
      <h2>Пароль снимков</h2>
      <p className="note">Нужен для расшифровки и восстановления всей установки из архива.</p>
      <Field
        label="Текущий пароль входа"
        type="password"
        value={form.currentPassword}
        onChange={set("currentPassword")}
        autoComplete="current-password"
      />
      <Field
        label="Новый пароль снимков"
        type="password"
        value={form.newPassword}
        onChange={set("newPassword")}
        autoComplete="new-password"
        {...pw}
      />
      <Field
        label="Ещё раз"
        type="password"
        value={form.newPassword2}
        onChange={set("newPassword2")}
        autoComplete="new-password"
        {...pw}
      />
      {message && (
        <p className={message.kind} role={message.kind === "error" ? "alert" : "status"}>
          {message.text}
        </p>
      )}
      <button type="submit" className="primary" disabled={busy}>
        {busy ? "Меняю…" : "Сменить пароль снимков"}
      </button>
    </form>
  );
}

function SnapshotsSection({ reloadKey }: { reloadKey: number }) {
  const [status, setStatus] = useState<SnapshotsStatus | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [msg, setMsg] = useState<{ kind: "ok" | "error"; text: string } | null>(null);
  const [nowBusy, setNowBusy] = useState(false);

  const [enabled, setEnabled] = useState(true);
  const [hourUtc, setHourUtc] = useState(3);
  const [keep, setKeep] = useState(7);
  const [schedLoaded, setSchedLoaded] = useState(false);
  const [schedBusy, setSchedBusy] = useState(false);
  const [delBusy, setDelBusy] = useState<string | null>(null);

  const applyStatus = useCallback(
    (st: SnapshotsStatus) => {
      setStatus(st);
      setErr(null);
      if (!schedLoaded) {
        setEnabled(st.settings.enabled);
        setHourUtc(st.settings.hourUtc);
        setKeep(st.settings.keep);
        setSchedLoaded(true);
      }
    },
    [schedLoaded],
  );

  const load = useCallback(async () => {
    try {
      applyStatus(await fetchSnapshots());
    } catch (e: unknown) {
      setErr(errorMessage(e));
    }
  }, [applyStatus]);

  useEffect(() => {
    const ctrl = new AbortController();
    fetchSnapshots(ctrl.signal)
      .then(applyStatus)
      .catch((e: unknown) => {
        if (!ctrl.signal.aborted) setErr(errorMessage(e));
      });
    return () => ctrl.abort();
  }, [applyStatus, reloadKey]);

  const running = status?.running ?? false;
  const pollMs = running ? 3000 : status?.nextRetryAt ? 30000 : 0;
  useEffect(() => {
    if (!pollMs) return;
    const timer = window.setInterval(() => {
      void load();
    }, pollMs);
    return () => window.clearInterval(timer);
  }, [pollMs, load]);

  async function onStartSnapshot() {
    setNowBusy(true);
    setMsg(null);
    try {
      await startSnapshot();
      setMsg({ kind: "ok", text: "Снятие снимка запущено." });
      await load();
    } catch (e: unknown) {
      setMsg({ kind: "error", text: errorMessage(e) });
    } finally {
      setNowBusy(false);
    }
  }

  async function onSaveSchedule(e: FormEvent) {
    e.preventDefault();
    setSchedBusy(true);
    setMsg(null);
    try {
      const st = await updateSnapshotSettings({ enabled, hourUtc, keep });
      setStatus(st);
      setEnabled(st.settings.enabled);
      setHourUtc(st.settings.hourUtc);
      setKeep(st.settings.keep);
      setMsg({ kind: "ok", text: "Расписание снимков сохранено." });
    } catch (e: unknown) {
      setMsg({ kind: "error", text: errorMessage(e) });
    } finally {
      setSchedBusy(false);
    }
  }

  async function onDeleteSnapshot(id: string) {
    setDelBusy(id);
    setMsg(null);
    try {
      await deleteSnapshot(id);
      setMsg({ kind: "ok", text: "Снимок удалён." });
      await load();
    } catch (e: unknown) {
      setMsg({ kind: "error", text: errorMessage(e) });
    } finally {
      setDelBusy(null);
    }
  }

  return (
    <section className="card">
      <div className="row-between" style={{ marginBottom: 10 }}>
        <h2 style={{ margin: 0 }}>Снимки установки</h2>
        <button type="button" className="primary" disabled={nowBusy || running} onClick={() => void onStartSnapshot()}>
          {running ? "Снимаю снимок…" : nowBusy ? "Запускаю…" : "Снять снимок сейчас"}
        </button>
      </div>
      <p className="note">Зашифрованный архив ядра, вахтёра, баз данных и томов экземпляров (без TLS-ключей).</p>

      {err && (
        <p className="error" role="alert">
          {err}
        </p>
      )}
      {status?.settings.lastAutoAt && (
        <p className="note">Последний успешный автоматический снимок: {formatTime(status.settings.lastAutoAt)}</p>
      )}
      {status?.lastError && (
        <p className="error" role="alert">
          Последняя ошибка: {status.lastError}
        </p>
      )}
      {status?.nextRetryAt && (
        <p className="note">Следующая попытка автоматического снимка: {formatTime(status.nextRetryAt)}</p>
      )}
      {msg && (
        <p className={msg.kind} role={msg.kind === "error" ? "alert" : "status"}>
          {msg.text}
        </p>
      )}

      <form className="filters" onSubmit={onSaveSchedule}>
        <label className="check-row" style={{ marginBottom: 8 }}>
          <input type="checkbox" checked={enabled} disabled={schedBusy} onChange={(e) => setEnabled(e.target.checked)} />
          Ежедневно (UTC)
        </label>
        <div className="field">
          <label htmlFor="snap-hour">Час (UTC)</label>
          <input
            id="snap-hour"
            type="number"
            min={0}
            max={23}
            style={{ width: 88 }}
            disabled={schedBusy || !enabled}
            value={hourUtc}
            onChange={(e) => setHourUtc(Number(e.target.value))}
          />
        </div>
        <div className="field">
          <label htmlFor="snap-keep">Хранить</label>
          <input
            id="snap-keep"
            type="number"
            min={1}
            max={365}
            style={{ width: 88 }}
            disabled={schedBusy}
            value={keep}
            onChange={(e) => setKeep(Number(e.target.value))}
          />
        </div>
        <button type="submit" disabled={schedBusy}>
          {schedBusy ? "Сохраняю…" : "Сохранить расписание"}
        </button>
      </form>

      {status === null ? (
        !err && <p className="mute">Загружаю…</p>
      ) : status.snapshots.length === 0 ? (
        <p className="mute">Снимков пока нет.</p>
      ) : (
        <div className="table-wrap">
          <table className="data">
            <thead>
              <tr>
                <th>Файл</th>
                <th>Создан</th>
                <th>Тип</th>
                <th>Размер</th>
                <th>Действия</th>
              </tr>
            </thead>
            <tbody>
              {status.snapshots.map((s) => {
                const oldKey =
                  Boolean(status.currentKeyFingerprint) &&
                  Boolean(s.keyFingerprint) &&
                  s.keyFingerprint !== status.currentKeyFingerprint;
                return (
                  <tr key={s.id}>
                    <td>
                      <code>{s.filename}</code>
                      {oldKey && (
                        <>
                          {" "}
                          <span className="tag warn">прежний ключ</span>
                        </>
                      )}
                    </td>
                    <td>{formatTime(s.createdAt)}</td>
                    <td>{s.kind === "auto" ? "авто" : "вручную"}</td>
                    <td>{formatBytes(s.sizeBytes)}</td>
                    <td>
                      <div className="row-actions">
                        <a className="btn btn-sm" href={snapshotDownloadUrl(s.id)} download={s.filename}>
                          Скачать
                        </a>
                        <button
                          type="button"
                          className="btn-sm danger"
                          disabled={delBusy !== null}
                          onClick={() => void onDeleteSnapshot(s.id)}
                        >
                          Удалить
                        </button>
                      </div>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
    </section>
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
