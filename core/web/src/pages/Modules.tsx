import { useCallback, useEffect, useState, type FormEvent } from "react";
import { Link, useNavigate, useOutletContext, useParams } from "react-router";
import {
  ApiError,
  errorMessage,
  fetchCatalogVersion,
  fetchInstance,
  fetchInstanceLogs,
  fetchInstances,
  removeInstance,
  startInstance,
  stopInstance,
  updateInstanceConfig,
  updateInstanceSecrets,
  updateServiceSpheres,
  type FieldError,
  type InstanceDetail,
  type InstanceSummary,
  type Sphere,
} from "../api";
import { SchemaForm } from "../ui/SchemaForm";

const pollMs = 5000;

const stateTags: Record<string, { text: string; tone: string }> = {
  running: { text: "контейнер работает", tone: "ok" },
  starting: { text: "запускается", tone: "warn" },
  restarting: { text: "перезапускается", tone: "warn" },
  failing: { text: "сбоит", tone: "bad" },
  stopped: { text: "остановлен", tone: "" },
  unknown: { text: "неизвестно", tone: "" },
  unavailable: { text: "Docker недоступен", tone: "bad" },
};

const statusTags: Record<string, { text: string; tone: string }> = {
  ok: { text: "пульс в норме", tone: "ok" },
  degraded: { text: "ограничен", tone: "warn" },
  failing: { text: "сбоит", tone: "bad" },
  silent: { text: "нет пульса", tone: "bad" },
  starting: { text: "ждём пульс", tone: "warn" },
  installing: { text: "устанавливается", tone: "warn" },
  removing: { text: "удаляется", tone: "warn" },
  stopped: { text: "остановлен", tone: "" },
};

function Tag({ value, labels }: { value: string; labels: Record<string, { text: string; tone: string }> }) {
  const info = labels[value] ?? { text: value, tone: "" };
  return <span className={"tag " + info.tone}>{info.text}</span>;
}

export function Modules() {
  const [list, setList] = useState<InstanceSummary[] | null>(null);
  const [err, setErr] = useState<string | null>(null);

  useEffect(() => {
    let ctrl = new AbortController();
    let timer: number | undefined;
    const tick = () => {
      ctrl = new AbortController();
      const signal = ctrl.signal;
      fetchInstances(signal)
        .then((items) => {
          setList(items);
          setErr(null);
        })
        .catch((e: unknown) => {
          if (!signal.aborted) setErr(errorMessage(e));
        })
        .finally(() => {
          if (!signal.aborted && !document.hidden) timer = window.setTimeout(tick, pollMs);
        });
    };
    const onVis = () => {
      window.clearTimeout(timer);
      if (!document.hidden) tick();
    };
    tick();
    document.addEventListener("visibilitychange", onVis);
    return () => {
      ctrl.abort();
      window.clearTimeout(timer);
      document.removeEventListener("visibilitychange", onVis);
    };
  }, []);

  return (
    <>
      <div className="page-head">
        <h1>Модули</h1>
        <Link className="btn primary" to="/catalog">
          Добавить из каталога
        </Link>
      </div>
      {err && (
        <p className="error" role="alert">
          {err}
        </p>
      )}
      {list === null && !err && <p className="mute">Загружаю…</p>}
      {list && list.length === 0 && (
        <section className="card">
          <p>Установленных модулей пока нет.</p>
          <p className="mute">Установите первый модуль в разделе «Каталог».</p>
        </section>
      )}
      {list && list.length > 0 && (
        <div className="cards-grid">
          {list.map((inst) => (
            <section className="card module-card" key={inst.name}>
              <div className="row-between">
                <h2>
                  <Link to={`/modules/${encodeURIComponent(inst.name)}`}>{inst.name}</Link>
                </h2>
                <Tag value={inst.status} labels={statusTags} />
              </div>
              <p className="mute">
                <code>
                  {inst.module} {inst.version}
                </code>{" "}
                · <Tag value={inst.state} labels={stateTags} />
              </p>
              {inst.message && <p className="note">{inst.message}</p>}
            </section>
          ))}
        </div>
      )}
    </>
  );
}

export function ModuleDetail() {
  const { name = "" } = useParams();
  return <ModuleDetailView key={name} name={name} />;
}

function ModuleDetailView({ name }: { name: string }) {
  const navigate = useNavigate();
  const { uiPort } = useOutletContext<{ uiPort?: number }>();

  const [det, setDet] = useState<InstanceDetail | null>(null);
  const [loadErr, setLoadErr] = useState<string | null>(null);

  const [configDraft, setConfigDraft] = useState<Record<string, unknown> | null>(null);
  const [jsonValid, setJsonValid] = useState(true);
  const [cfgBusy, setCfgBusy] = useState(false);
  const [cfgMsg, setCfgMsg] = useState<{ kind: "ok" | "error"; text: string } | null>(null);
  const [cfgFieldErrs, setCfgFieldErrs] = useState<FieldError[] | undefined>();

  const [secDraft, setSecDraft] = useState<Record<string, string>>({});
  const [secBusy, setSecBusy] = useState(false);
  const [secMsg, setSecMsg] = useState<{ kind: "ok" | "error"; text: string } | null>(null);

  const [allSpheres, setAllSpheres] = useState<Sphere[] | null>(null);
  const [spheresDraft, setSpheresDraft] = useState<string[] | null>(null);
  const [spheresBusy, setSpheresBusy] = useState(false);
  const [spheresMsg, setSpheresMsg] = useState<{ kind: "ok" | "error"; text: string } | null>(null);

  const [powerBusy, setPowerBusy] = useState(false);
  const [powerErr, setPowerErr] = useState<string | null>(null);

  const [logs, setLogs] = useState<string | null>(null);
  const [logsBusy, setLogsBusy] = useState(false);
  const [logsErr, setLogsErr] = useState<string | null>(null);

  const [confirmName, setConfirmName] = useState("");
  const [rmBusy, setRmBusy] = useState(false);
  const [rmErr, setRmErr] = useState<string | null>(null);

  const loadOnce = useCallback(
    (signal?: AbortSignal) =>
      fetchInstance(name, signal).then((d) => {
        setDet(d);
        setLoadErr(null);
        setConfigDraft((prev) => (prev === null ? d.config : prev));
        setSpheresDraft((prev) => (prev === null ? (d.serviceSpheres ?? []) : prev));
      }),
    [name],
  );

  useEffect(() => {
    let ctrl = new AbortController();
    let timer: number | undefined;
    const tick = () => {
      ctrl = new AbortController();
      const signal = ctrl.signal;
      loadOnce(signal)
        .catch((e: unknown) => {
          if (!signal.aborted) setLoadErr(errorMessage(e));
        })
        .finally(() => {
          if (!signal.aborted && !document.hidden) timer = window.setTimeout(tick, pollMs);
        });
    };
    const onVis = () => {
      window.clearTimeout(timer);
      if (!document.hidden) tick();
    };
    tick();
    document.addEventListener("visibilitychange", onVis);
    return () => {
      ctrl.abort();
      window.clearTimeout(timer);
      document.removeEventListener("visibilitychange", onVis);
    };
  }, [loadOnce]);

  const loadLogs = useCallback(() => {
    setLogsBusy(true);
    setLogsErr(null);
    fetchInstanceLogs(name, 200)
      .then(setLogs)
      .catch((e: unknown) => setLogsErr(errorMessage(e)))
      .finally(() => setLogsBusy(false));
  }, [name]);

  useEffect(() => {
    const ctrl = new AbortController();
    fetchInstanceLogs(name, 200, ctrl.signal)
      .then((text) => {
        setLogs(text);
        setLogsErr(null);
      })
      .catch((e: unknown) => {
        if (!ctrl.signal.aborted) setLogsErr(errorMessage(e));
      });
    return () => ctrl.abort();
  }, [name]);

  const detModule = det?.module;
  const detVersion = det?.version;
  const detDataAccess = det?.dataAccess;

  useEffect(() => {
    if (!detModule || !detVersion || detDataAccess !== "service") return;
    const ctrl = new AbortController();
    fetchCatalogVersion(detModule, detVersion, ctrl.signal)
      .then((ver) => {
        if (ver.spheres) setAllSpheres(ver.spheres);
      })
      .catch(() => {});
    return () => ctrl.abort();
  }, [detModule, detVersion, detDataAccess]);

  async function onSaveSpheres(e: FormEvent) {
    e.preventDefault();
    if (!det || !spheresDraft) return;
    setSpheresBusy(true);
    setSpheresMsg(null);
    try {
      await updateServiceSpheres(det.name, spheresDraft);
      setSpheresMsg({ kind: "ok", text: "Служебные сферы обновлены (действуют в течение 5 минут)." });
      await loadOnce();
    } catch (err: unknown) {
      setSpheresMsg({ kind: "error", text: errorMessage(err) });
    } finally {
      setSpheresBusy(false);
    }
  }

  async function onTogglePower() {
    if (!det) return;
    setPowerBusy(true);
    setPowerErr(null);
    try {
      if (det.desired === "running") {
        await stopInstance(det.name);
      } else {
        await startInstance(det.name);
      }
      await loadOnce();
    } catch (e: unknown) {
      setPowerErr(errorMessage(e));
    } finally {
      setPowerBusy(false);
    }
  }

  async function onSaveConfig(e: FormEvent) {
    e.preventDefault();
    if (!det || !configDraft || !jsonValid) return;
    setCfgBusy(true);
    setCfgMsg(null);
    setCfgFieldErrs(undefined);
    try {
      const res = await updateInstanceConfig(det.name, configDraft);
      setCfgMsg({
        kind: "ok",
        text: res.restarted ? "Настройки сохранены, экземпляр перезапущен." : "Настройки применены без перезапуска.",
      });
      await loadOnce();
    } catch (err: unknown) {
      if (err instanceof ApiError && err.fields) setCfgFieldErrs(err.fields);
      setCfgMsg({ kind: "error", text: errorMessage(err) });
    } finally {
      setCfgBusy(false);
    }
  }

  async function onSaveSecrets(e: FormEvent) {
    e.preventDefault();
    if (!det) return;
    const updates: Record<string, string> = {};
    for (const [k, v] of Object.entries(secDraft)) {
      if (v !== "") updates[k] = v;
    }
    if (Object.keys(updates).length === 0) {
      setSecMsg({ kind: "error", text: "Введите хотя бы одно новое значение секрета." });
      return;
    }
    setSecBusy(true);
    setSecMsg(null);
    try {
      await updateInstanceSecrets(det.name, updates);
      setSecDraft({});
      setSecMsg({ kind: "ok", text: "Секреты обновлены." });
      await loadOnce();
    } catch (err: unknown) {
      setSecMsg({ kind: "error", text: errorMessage(err) });
    } finally {
      setSecBusy(false);
    }
  }

  async function onRemove(e: FormEvent) {
    e.preventDefault();
    if (!det) return;
    setRmBusy(true);
    setRmErr(null);
    try {
      await removeInstance(det.name, confirmName);
      navigate("/modules");
    } catch (err: unknown) {
      setRmErr(errorMessage(err));
      setRmBusy(false);
    }
  }

  if (loadErr && !det) {
    return (
      <>
        <h1>Экземпляр {name}</h1>
        <p className="error" role="alert">
          {loadErr}
        </p>
        <Link to="/modules">К списку модулей</Link>
      </>
    );
  }

  if (!det) {
    return (
      <>
        <h1>Экземпляр {name}</h1>
        <p className="mute">Загружаю…</p>
      </>
    );
  }

  return (
    <>
      <p className="note">
        <Link to="/modules">Модули</Link> / {det.name}
      </p>
      <div className="page-head">
        <h1>
          {det.name} <Tag value={det.status} labels={statusTags} />
        </h1>
        {det.phase === "ready" && (
          <button type="button" disabled={powerBusy} onClick={onTogglePower}>
            {powerBusy ? "Подождите…" : det.desired === "running" ? "Остановить" : "Запустить"}
          </button>
        )}
      </div>

      <p className="mute">
        <code>
          {det.module} {det.version}
        </code>{" "}
        · <Tag value={det.state} labels={stateTags} />
      </p>
      {det.message && <p className="note">{det.message}</p>}
      {powerErr && (
        <p className="error" role="alert">
          {powerErr}
        </p>
      )}

      {uiPort && det.uiPages && det.uiPages.length > 0 && (
        <section className="card">
          <h2>Страницы модуля</h2>
          <ul>
            {det.uiPages.map((page) => (
              <li key={page.path}>
                <a href={`https://${window.location.hostname}:${uiPort}${page.path}`} target="_blank" rel="noreferrer">
                  {page.title} ↗
                </a>
              </li>
            ))}
          </ul>
        </section>
      )}

      {det.checks.length > 0 && (
        <section className="card">
          <h2>Проверки</h2>
          <ul className="checks-list">
            {det.checks.map((c) => (
              <li key={c.name}>
                <b>{c.name}</b> <Tag value={c.status} labels={statusTags} />
                {c.message && <span className="mute"> · {c.message}</span>}
              </li>
            ))}
          </ul>
        </section>
      )}

      {det.configSchema && configDraft && (
        <section className="card narrow">
          <h2>Настройки</h2>
          <form onSubmit={onSaveConfig}>
            <SchemaForm
              schema={det.configSchema}
              value={configDraft}
              onChange={setConfigDraft}
              fieldErrors={cfgFieldErrs}
              disabled={cfgBusy || det.phase !== "ready"}
              onJsonValidChange={setJsonValid}
            />
            {cfgMsg && (
              <p className={cfgMsg.kind === "ok" ? "ok" : "error"} role="alert">
                {cfgMsg.text}
              </p>
            )}
            <button type="submit" className="primary" disabled={cfgBusy || !jsonValid || det.phase !== "ready"}>
              {cfgBusy ? "Сохраняю…" : "Сохранить настройки"}
            </button>
          </form>
        </section>
      )}

      {det.secrets.length > 0 && (
        <section className="card narrow">
          <h2>Секреты</h2>
          <form onSubmit={onSaveSecrets}>
            {det.secrets.map((s) => (
              <div className="field" key={s.key}>
                <label>
                  {s.title}{" "}
                  <span className={"tag " + (s.set ? "ok" : "warn")}>{s.set ? "задан" : "не задан"}</span>
                </label>
                <input
                  type="password"
                  autoComplete="off"
                  placeholder={s.set ? "Оставьте пустым, чтобы не менять" : "Введите значение"}
                  disabled={secBusy || det.phase !== "ready"}
                  value={secDraft[s.key] ?? ""}
                  onChange={(e) => setSecDraft((prev) => ({ ...prev, [s.key]: e.target.value }))}
                />
              </div>
            ))}
            {secMsg && (
              <p className={secMsg.kind === "ok" ? "ok" : "error"} role="alert">
                {secMsg.text}
              </p>
            )}
            <button type="submit" disabled={secBusy || det.phase !== "ready"}>
              {secBusy ? "Обновляю…" : "Обновить секреты"}
            </button>
          </form>
        </section>
      )}

      {det.dataAccess === "service" && spheresDraft && (
        <section className="card narrow">
          <h2>Служебные сферы</h2>
          <form onSubmit={onSaveSpheres}>
            {allSpheres && allSpheres.length > 0 ? (
              allSpheres.map((sp) => (
                <label className="check-row" key={sp.id}>
                  <input
                    type="checkbox"
                    disabled={spheresBusy || det.phase !== "ready"}
                    checked={spheresDraft.includes(sp.id)}
                    onChange={() =>
                      setSpheresDraft((prev) =>
                        prev ? (prev.includes(sp.id) ? prev.filter((x) => x !== sp.id) : [...prev, sp.id]) : [sp.id],
                      )
                    }
                  />
                  {sp.title} (<code>{sp.id}</code>)
                </label>
              ))
            ) : (
              <p className="note">
                Выбрано: {spheresDraft.length > 0 ? spheresDraft.join(", ") : "ни одной"} (список сфер не загружен).
              </p>
            )}
            {spheresMsg && (
              <p className={spheresMsg.kind === "ok" ? "ok" : "error"} role="alert">
                {spheresMsg.text}
              </p>
            )}
            <button type="submit" disabled={spheresBusy || det.phase !== "ready"} style={{ marginTop: 10 }}>
              {spheresBusy ? "Сохраняю…" : "Сохранить сферы"}
            </button>
          </form>
        </section>
      )}

      {det.places && det.places.length > 0 && (
        <section className="card">
          <h2>Места вахтёра</h2>
          <ul className="rights-list">
            {det.places.map((p) => (
              <li key={`${p.id}-${p.role}`}>
                <b>{p.title}</b> (<code>{p.id}</code>) — {p.role === "channel" ? "канал" : "обслуживающий"}
              </li>
            ))}
          </ul>
        </section>
      )}

      <section className="card">
        <h2>Права</h2>
        <ul className="rights-list">
          {det.rights.map((r, i) => (
            <li key={i}>{r.text}</li>
          ))}
        </ul>
      </section>

      <section className="card">
        <div className="row-between">
          <h2>Журнал контейнера</h2>
          <button type="button" disabled={logsBusy} onClick={loadLogs}>
            {logsBusy ? "Загружаю…" : "Обновить"}
          </button>
        </div>
        {logsErr && (
          <p className="error" role="alert">
            {logsErr}
          </p>
        )}
        <pre className="logs">{logs || "Журнал пуст."}</pre>
      </section>

      <section className="card narrow">
        <h2>Удаление</h2>
        <p className="note">Удалятся контейнер, файлы, том и база данных экземпляра. Отменить это нельзя.</p>
        {det.places && det.places.length > 0 && (
          <p className="note">
            В вахтёре связаны места ({det.places.length}): места канала удалятся, у мест помощника будет снята привязка.
          </p>
        )}
        <form onSubmit={onRemove}>
          <div className="field">
            <label>Введите имя «{det.name}» для подтверждения</label>
            <input
              type="text"
              value={confirmName}
              disabled={rmBusy}
              onChange={(e) => setConfirmName(e.target.value)}
            />
          </div>
          {rmErr && (
            <p className="error" role="alert">
              {rmErr}
            </p>
          )}
          <button type="submit" className="danger" disabled={rmBusy || confirmName !== det.name}>
            {rmBusy ? "Удаляю…" : "Удалить экземпляр"}
          </button>
        </form>
      </section>
    </>
  );
}
