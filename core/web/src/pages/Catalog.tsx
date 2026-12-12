import { useEffect, useState, type FormEvent } from "react";
import { Link, useNavigate, useParams } from "react-router";
import {
  ApiError,
  errorMessage,
  fetchCatalog,
  fetchCatalogVersion,
  installInstance,
  refreshCatalog,
  type CatalogModule,
  type CatalogSnapshot,
  type CatalogVersion,
  type FieldError,
} from "../api";
import { defaultConfigFromSchema } from "../schema";
import { Field } from "../ui/Field";
import { SchemaForm } from "../ui/SchemaForm";

const kindLabels: Record<string, string> = {
  collector: "сборщик",
  storage: "хранение",
  ai: "ИИ",
  processing: "обработка",
  scenario: "сценарий",
  delivery: "доставка",
  channel: "канал",
  assistant: "помощник",
  action: "действие",
  web: "веб",
  other: "другое",
};

function formatTime(iso: string): string {
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleString("ru-RU");
}

function ModuleCard({ m }: { m: CatalogModule }) {
  const [version, setVersion] = useState(m.versions[0] ?? "");
  return (
    <section className="card module-card">
      <div className="row-between">
        <h2>{m.name}</h2>
        <span className="tag">{kindLabels[m.kind] ?? m.kind}</span>
      </div>
      <p>{m.summary}</p>
      <div className="row-actions">
        {m.versions.length > 1 ? (
          <select aria-label="Версия" value={version} onChange={(e) => setVersion(e.target.value)}>
            {m.versions.map((v) => (
              <option key={v} value={v}>
                {v}
              </option>
            ))}
          </select>
        ) : (
          <span className="mute">
            <code>{version}</code>
          </span>
        )}
        <Link className="btn primary" to={`/catalog/${encodeURIComponent(m.id)}/${encodeURIComponent(version)}`}>
          Установить
        </Link>
      </div>
    </section>
  );
}

export function Catalog() {
  const [snap, setSnap] = useState<CatalogSnapshot | null>(null);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);

  useEffect(() => {
    const ctrl = new AbortController();
    fetchCatalog(ctrl.signal)
      .then((data) => {
        setSnap(data);
        setErr(null);
      })
      .catch((e: unknown) => {
        if (!ctrl.signal.aborted) setErr(errorMessage(e));
      })
      .finally(() => {
        if (!ctrl.signal.aborted) setLoading(false);
      });
    return () => ctrl.abort();
  }, []);

  async function onRefresh() {
    setBusy(true);
    setErr(null);
    try {
      const next = await refreshCatalog();
      setSnap(next);
    } catch (e: unknown) {
      setErr(errorMessage(e));
      // Reload cached snapshot so the preserved list and error stay visible.
      fetchCatalog()
        .then(setSnap)
        .catch(() => {});
    } finally {
      setBusy(false);
    }
  }

  return (
    <>
      <div className="page-head">
        <h1>Каталог</h1>
        <button type="button" disabled={busy} onClick={onRefresh}>
          {busy ? "Обновляю…" : "Обновить"}
        </button>
      </div>

      {snap && (
        <p className="note">
          Источник: <code>{snap.source || "не задан"}</code>
          {snap.fetchedAt && <> · обновлён {formatTime(snap.fetchedAt)}</>}
        </p>
      )}

      {err && (
        <p className="error" role="alert">
          {err}
        </p>
      )}
      {snap?.error && !err && (
        <p className="error" role="alert">
          Последнее обновление каталога не удалось: {snap.error}
        </p>
      )}

      {loading && !snap && <p className="mute">Загружаю каталог…</p>}

      {snap && snap.modules.length === 0 && (
        <section className="card">
          <p>В каталоге пока нет модулей.</p>
          <p className="mute">Когда в индексе каталога появятся модули, их можно будет установить здесь.</p>
        </section>
      )}

      {snap && snap.modules.length > 0 && (
        <div className="cards-grid">
          {snap.modules.map((m) => (
            <ModuleCard key={m.id} m={m} />
          ))}
        </div>
      )}
    </>
  );
}

export function CatalogInstall() {
  const { id = "", version = "" } = useParams();
  const navigate = useNavigate();

  const [data, setData] = useState<CatalogVersion | null>(null);
  const [loadErr, setLoadErr] = useState<string | null>(null);
  const [name, setName] = useState("");
  const [config, setConfig] = useState<Record<string, unknown>>({});
  const [jsonValid, setJsonValid] = useState(true);
  const [secrets, setSecrets] = useState<Record<string, string>>({});
  const [serviceSpheres, setServiceSpheres] = useState<string[]>([]);
  const [submitting, setSubmitting] = useState(false);
  const [submitErr, setSubmitErr] = useState<string | null>(null);
  const [fieldErrors, setFieldErrors] = useState<FieldError[] | undefined>();

  useEffect(() => {
    const ctrl = new AbortController();
    fetchCatalogVersion(id, version, ctrl.signal)
      .then((ver) => {
        setData(ver);
        setName(ver.defaultName);
        setConfig(id === "ai-router" ? { providers: [], routes: [] } : defaultConfigFromSchema(ver.configSchema));
        setSecrets({});
        setServiceSpheres([]);
        setLoadErr(null);
      })
      .catch((e: unknown) => {
        if (!ctrl.signal.aborted) setLoadErr(errorMessage(e));
      });
    return () => ctrl.abort();
  }, [id, version]);

  async function onSubmit(e: FormEvent) {
    e.preventDefault();
    if (!data || !jsonValid) return;
    setSubmitting(true);
    setSubmitErr(null);
    setFieldErrors(undefined);

    const trimmedSecrets: Record<string, string> = {};
    for (const [k, v] of Object.entries(secrets)) {
      if (v !== "") trimmedSecrets[k] = v;
    }

    try {
      const created = await installInstance({
        module: id,
        version,
        name: name.trim(),
        config,
        secrets: trimmedSecrets,
        rightsSha256: data.rightsSha256,
        serviceSpheres: data.spheres ? serviceSpheres : undefined,
      });
      navigate(`/modules/${encodeURIComponent(created.name)}`);
    } catch (err: unknown) {
      if (err instanceof ApiError && err.fields) {
        setFieldErrors(err.fields);
      }
      setSubmitErr(errorMessage(err));
      setSubmitting(false);
    }
  }

  if (loadErr) {
    return (
      <>
        <h1>Установка модуля</h1>
        <p className="error" role="alert">
          {loadErr}
        </p>
        <Link to="/catalog">Вернуться в каталог</Link>
      </>
    );
  }

  if (!data) {
    return (
      <>
        <h1>Установка модуля</h1>
        <p className="mute">Загружаю…</p>
      </>
    );
  }

  const title = typeof data.manifest.name === "string" ? data.manifest.name : id;
  const summary = typeof data.manifest.summary === "string" ? data.manifest.summary : "";

  return (
    <>
      <p className="note">
        <Link to="/catalog">Каталог</Link> / {title} <code>{version}</code>
      </p>
      <h1>{title}</h1>
      {summary && <p>{summary}</p>}

      <form onSubmit={onSubmit}>
        <section className="card">
          <h2>Что сможет делать этот экземпляр</h2>
          <ul className="rights-list">
            {data.rights.map((r, i) => (
              <li key={i}>{r.text}</li>
            ))}
          </ul>
        </section>

        <section className="card narrow">
          <h2>Экземпляр</h2>
          <Field label="Имя экземпляра" value={name} onChange={setName} required disabled={submitting} />
          <p className="note">Латиница в нижнем регистре, цифры и одиночные дефисы, до 24 знаков.</p>

          {id === "ai-router" ? (
            <p className="note">
              Передача данных изначально запрещена. После установки выберите провайдеров и разрешённые сферы
              в разделе «Маршруты ИИ» на странице экземпляра.
            </p>
          ) : (
            <SchemaForm
              schema={data.configSchema}
              value={config}
              onChange={setConfig}
              fieldErrors={fieldErrors}
              disabled={submitting}
              onJsonValidChange={setJsonValid}
            />
          )}

          {data.spheres && (
            <div className="field">
              <label>Доступные сферы (служебный пропуск)</label>
              {data.spheresError && <p className="error">Список сфер недоступен: {data.spheresError}</p>}
              {data.spheres.length === 0 && !data.spheresError && (
                <p className="note">Сферы не заданы в вахтёре.</p>
              )}
              {data.spheres.map((sp) => (
                <label className="check-row" key={sp.id}>
                  <input
                    type="checkbox"
                    disabled={submitting}
                    checked={serviceSpheres.includes(sp.id)}
                    onChange={() =>
                      setServiceSpheres((prev) =>
                        prev.includes(sp.id) ? prev.filter((x) => x !== sp.id) : [...prev, sp.id],
                      )
                    }
                  />
                  {sp.title} (<code>{sp.id}</code>)
                </label>
              ))}
              <p className="note">Можно изменить позже на странице экземпляра. Без выбора пропуск не выдаётся.</p>
            </div>
          )}

          {data.secrets.map((s) => (
            <div className="field" key={s.key}>
              <label>
                {s.title}
                {s.setup !== "login" && <span className="mute"> *</span>}
              </label>
              <input
                type="password"
                autoComplete="off"
                required={s.setup !== "login"}
                disabled={submitting}
                value={secrets[s.key] ?? ""}
                onChange={(e) => setSecrets((prev) => ({ ...prev, [s.key]: e.target.value }))}
              />
              {s.setup === "login" && <span className="note">Необязательно при установке — задаётся на странице модуля.</span>}
            </div>
          ))}

          {submitErr && (
            <p className="error" role="alert">
              {submitErr}
            </p>
          )}

          <div className="row-actions">
            <button type="submit" className="primary" disabled={submitting || !jsonValid}>
              {submitting ? "Устанавливаю…" : "Согласен, установить"}
            </button>
            <Link className="btn" to="/catalog">
              Отмена
            </Link>
          </div>
        </section>
      </form>
    </>
  );
}
