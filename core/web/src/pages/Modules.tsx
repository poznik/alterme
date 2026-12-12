import { useCallback, useEffect, useState, type FormEvent } from "react";
import { Link, useNavigate, useOutletContext, useParams } from "react-router";
import {
  ApiError,
  errorMessage,
  fetchCatalogVersion,
  fetchInstance,
  fetchInstanceBackups,
  fetchInstanceLogs,
  fetchInstanceUpdates,
  fetchInstances,
  removeInstance,
  rollbackInstance,
  startInstance,
  stopInstance,
  updateInstance,
  updateInstanceConfig,
  updateInstanceSecrets,
  updateServiceSpheres,
  type FieldError,
  type InstanceBackup,
  type InstanceDetail,
  type InstanceSummary,
  type Sphere,
  type UpdateOption,
} from "../api";
import { SchemaForm } from "../ui/SchemaForm";
import { policyError, readPolicy } from "../ai";
import { AIRoutes } from "../ui/AIRoutes";

const pollMs = 5000;
const pendingRestoreText = "Ждём подтверждения восстановления от модуля.";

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
  updating: { text: "обновляется", tone: "warn" },
  rolling_back: { text: "откатывается", tone: "warn" },
  removing: { text: "удаляется", tone: "warn" },
  stopped: { text: "остановлен", tone: "" },
};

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
              {inst.pendingRestored && <p className="note">{pendingRestoreText}</p>}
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

  const [updates, setUpdates] = useState<UpdateOption[] | null>(null);
  const [selectedVer, setSelectedVer] = useState("");
  const [updConfigDraft, setUpdConfigDraft] = useState<Record<string, unknown> | null>(null);
  const [updJsonValid, setUpdJsonValid] = useState(true);
  const [updCfgFieldErrs, setUpdCfgFieldErrs] = useState<FieldError[] | undefined>(undefined);
  const [updSecDraft, setUpdSecDraft] = useState<Record<string, string>>({});
  const [updBusy, setUpdBusy] = useState(false);
  const [updMsg, setUpdMsg] = useState<{ kind: "ok" | "error"; text: string } | null>(null);

  const [backups, setBackups] = useState<InstanceBackup[] | null>(null);
  const [rbBusy, setRbBusy] = useState(false);
  const [rbMsg, setRbMsg] = useState<{ kind: "ok" | "error"; text: string } | null>(null);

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
  const detPhase = det?.phase;

  const loadUpdatesAndBackups = useCallback(
    (signal?: AbortSignal) => {
      fetchInstanceUpdates(name, signal)
        .then((list) => {
          setUpdates(list);
          setSelectedVer((prev) => (list.some((u) => u.version === prev) ? prev : (list[0]?.version ?? "")));
        })
        .catch(() => {});
      fetchInstanceBackups(name, signal)
        .then(setBackups)
        .catch(() => {});
    },
    [name],
  );

  useEffect(() => {
    if (!detVersion || detPhase !== "ready") return;
    const ctrl = new AbortController();
    loadUpdatesAndBackups(ctrl.signal);
    return () => ctrl.abort();
  }, [detVersion, detPhase, loadUpdatesAndBackups]);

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

  const isRouter = det?.module === "ai-router";
  const policy = isRouter && configDraft ? readPolicy(configDraft) : null;
  const policyIssue = policy ? policyError(policy) : null;
  const routerBlocked = isRouter && (!policy || !det.aiRegistry || !!policyIssue);

  async function onSaveConfig(e: FormEvent) {
    e.preventDefault();
    if (!det || !configDraft || !jsonValid || routerBlocked) return;
    setCfgBusy(true);
    setCfgMsg(null);
    setCfgFieldErrs(undefined);
    try {
      const res = await updateInstanceConfig(det.name, policy ?? configDraft);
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

  const chosenUpdate = updates?.find((u) => u.version === selectedVer) ?? updates?.[0] ?? null;

  function onSelectUpdateVersion(ver: string) {
    setSelectedVer(ver);
    setUpdConfigDraft(det ? det.config : null);
    setUpdCfgFieldErrs(undefined);
    setUpdSecDraft({});
    setUpdMsg(null);
  }

  async function onUpdate(e: FormEvent) {
    e.preventDefault();
    if (!det || !chosenUpdate) return;
    const secrets: Record<string, string> = {};
    for (const [k, v] of Object.entries(updSecDraft)) {
      if (v !== "") secrets[k] = v;
    }
    setUpdBusy(true);
    setUpdMsg(null);
    setUpdCfgFieldErrs(undefined);
    try {
      await updateInstance(det.name, {
        version: chosenUpdate.version,
        rightsSha256: chosenUpdate.rightsSha256,
        config: !chosenUpdate.configValid && chosenUpdate.configSchema ? (updConfigDraft ?? det.config) : undefined,
        secrets: Object.keys(secrets).length > 0 ? secrets : undefined,
      });
      setUpdMsg({ kind: "ok", text: `Запущено обновление до версии ${chosenUpdate.version}.` });
      await loadOnce();
    } catch (err: unknown) {
      if (err instanceof ApiError && err.fields) setUpdCfgFieldErrs(err.fields);
      setUpdMsg({ kind: "error", text: errorMessage(err) });
    } finally {
      setUpdBusy(false);
    }
  }

  async function onRollback(backupId: string, version: string) {
    if (!det) return;
    setRbBusy(true);
    setRbMsg(null);
    try {
      await rollbackInstance(det.name, backupId);
      setRbMsg({ kind: "ok", text: `Запущен откат к версии ${version}.` });
      await loadOnce();
    } catch (err: unknown) {
      setRbMsg({ kind: "error", text: errorMessage(err) });
    } finally {
      setRbBusy(false);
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
      {det.pendingRestored && <p className="note">{pendingRestoreText}</p>}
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
                <b>{c.name === "restore" ? "Сверка данных" : c.name}</b>{" "}
                <Tag value={c.status} labels={statusTags} />
                {c.message && <span className="mute"> · {c.message}</span>}
              </li>
            ))}
          </ul>
        </section>
      )}

      {det.configSchema && configDraft && (
        <section className={isRouter ? "card" : "card narrow"}>
          <h2>{isRouter ? "Маршруты ИИ" : "Настройки"}</h2>
          <form onSubmit={onSaveConfig}>
            {isRouter ? (
              policy && det.aiRegistry ? (
                <AIRoutes
                  policy={policy}
                  registry={det.aiRegistry}
                  disabled={cfgBusy || det.phase !== "ready"}
                  onChange={(next) => {
                    setConfigDraft(next);
                    setCfgMsg(null);
                  }}
                />
              ) : (
                <p className="error">Не удалось прочитать реестр или настройки маршрутов. Сохранение отключено.</p>
              )
            ) : (
              <SchemaForm
                schema={det.configSchema}
                value={configDraft}
                onChange={setConfigDraft}
                fieldErrors={cfgFieldErrs}
                disabled={cfgBusy || det.phase !== "ready"}
                onJsonValidChange={setJsonValid}
              />
            )}
            {policyIssue && <p className="error" role="alert">{policyIssue}</p>}
            {cfgMsg && (
              <p className={cfgMsg.kind === "ok" ? "ok" : "error"} role="alert">
                {cfgMsg.text}
              </p>
            )}
            <button type="submit" className="primary" disabled={cfgBusy || !jsonValid || routerBlocked || det.phase !== "ready"}>
              {cfgBusy ? "Сохраняю…" : isRouter ? "Сохранить маршруты и разрешения" : "Сохранить настройки"}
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

      {updates && updates.length > 0 && chosenUpdate && (
        <section className="card narrow">
          <h2>Обновление</h2>
          <form onSubmit={onUpdate}>
            <div className="field">
              <label htmlFor="update-version">Доступная версия</label>
              <select
                id="update-version"
                disabled={updBusy || det.phase !== "ready"}
                value={chosenUpdate.version}
                onChange={(e) => onSelectUpdateVersion(e.target.value)}
              >
                {updates.map((u) => (
                  <option key={u.version} value={u.version}>
                    {u.version} — {u.summary}
                  </option>
                ))}
              </select>
            </div>
            {(chosenUpdate.diff.added.length > 0 || chosenUpdate.diff.removed.length > 0) && (
              <div className="field">
                <label>Изменения прав</label>
                <ul className="rights-list">
                  {chosenUpdate.diff.added.map((r, i) => (
                    <li key={`add-${i}`} className="diff-add">
                      + {r.text}
                    </li>
                  ))}
                  {chosenUpdate.diff.removed.map((r, i) => (
                    <li key={`del-${i}`} className="diff-del">
                      − {r.text}
                    </li>
                  ))}
                </ul>
              </div>
            )}
            {chosenUpdate.needsConsent && (
              <>
                <p className="warn">
                  {chosenUpdate.diff.majorBump
                    ? "Мажорное обновление или расширение прав: подтвердите согласие перед установкой."
                    : "Права модуля расширяются: подтвердите согласие перед установкой."}
                </p>
                <ul className="rights-list" style={{ marginBottom: 12 }}>
                  {chosenUpdate.rights.map((r, i) => (
                    <li key={i}>{r.text}</li>
                  ))}
                </ul>
              </>
            )}
            {!chosenUpdate.configValid && chosenUpdate.configSchema && (
              <div className="field">
                <label>Настройки для новой версии</label>
                <SchemaForm
                  schema={chosenUpdate.configSchema}
                  value={updConfigDraft ?? det.config}
                  onChange={setUpdConfigDraft}
                  fieldErrors={updCfgFieldErrs}
                  disabled={updBusy || det.phase !== "ready"}
                  onJsonValidChange={setUpdJsonValid}
                />
              </div>
            )}
            {chosenUpdate.missingSecrets.map((s) => (
              <div className="field" key={s.key}>
                <label>{s.title}</label>
                {s.setup && <span className="note">{s.setup}</span>}
                <input
                  type="password"
                  autoComplete="off"
                  required
                  disabled={updBusy || det.phase !== "ready"}
                  value={updSecDraft[s.key] ?? ""}
                  onChange={(e) => setUpdSecDraft((prev) => ({ ...prev, [s.key]: e.target.value }))}
                />
              </div>
            ))}
            {updMsg && (
              <p className={updMsg.kind === "ok" ? "ok" : "error"} role="alert">
                {updMsg.text}
              </p>
            )}
            <button
              type="submit"
              className="primary"
              disabled={
                updBusy ||
                det.phase !== "ready" ||
                (!chosenUpdate.configValid && Boolean(chosenUpdate.configSchema) && !updJsonValid)
              }
            >
              {updBusy
                ? "Запускаю обновление…"
                : chosenUpdate.needsConsent
                  ? "Согласен с новыми правами, обновить"
                  : "Обновить"}
            </button>
          </form>
        </section>
      )}

      {backups && backups.length > 0 && (
        <section className="card">
          <h2>Точки отката</h2>
          <p className="note">Перед каждым обновлением сохраняется состояние конфигурации, базы и тома (до 3 точек).</p>
          {rbMsg && (
            <p className={rbMsg.kind === "ok" ? "ok" : "error"} role="alert">
              {rbMsg.text}
            </p>
          )}
          <div className="table-wrap">
            <table className="data">
              <thead>
                <tr>
                  <th>Версия</th>
                  <th>Создана</th>
                  <th>Состав</th>
                  <th>Размер</th>
                  <th />
                </tr>
              </thead>
              <tbody>
                {backups.map((b) => (
                  <tr key={b.id}>
                    <td>
                      <code>{b.version}</code>
                    </td>
                    <td>{formatTime(b.createdAt)}</td>
                    <td>{[b.hasDb && "БД", b.hasVolume && "том"].filter(Boolean).join(", ") || "конфиг"}</td>
                    <td>{formatBytes(b.sizeBytes)}</td>
                    <td>
                      <button
                        type="button"
                        className="btn-sm"
                        disabled={rbBusy || det.phase !== "ready"}
                        onClick={() => void onRollback(b.id, b.version)}
                      >
                        Откатить к {b.version}
                      </button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </section>
      )}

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
