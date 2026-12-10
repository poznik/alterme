import { useCallback, useEffect, useMemo, useState, type FormEvent } from "react";
import {
  gateApi,
  type GateInstance,
  type GateStatus,
  type KeyView,
  type Member,
  type MemberAccount,
  type PassLogEntry,
  type Place,
  type Sphere,
} from "./api";

type Tab = "spheres" | "members" | "places" | "keys" | "log";

function toggle(list: string[], item: string): string[] {
  return list.includes(item) ? list.filter((x) => x !== item) : [...list, item];
}

function fmtTime(iso: string): string {
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleString("ru-RU");
}

function canaryTag(status: string): { text: string; tone: string } {
  switch (status) {
    case "ok":
      return { text: "канарейка: чисто", tone: "ok" };
    case "leak":
      return { text: "канарейка: утечка", tone: "bad" };
    case "silent":
      return { text: "канарейка: молчит", tone: "warn" };
    default:
      return { text: "канарейка: нечего проверять", tone: "" };
  }
}

export function GateApp() {
  const [tab, setTab] = useState<Tab>("spheres");
  const [status, setStatus] = useState<GateStatus | null>(null);
  const [spheres, setSpheres] = useState<Sphere[]>([]);
  const [members, setMembers] = useState<Member[]>([]);
  const [places, setPlaces] = useState<Place[]>([]);
  const [acts, setActs] = useState<string[]>([]);
  const [instances, setInstances] = useState<GateInstance[]>([]);
  const [keys, setKeys] = useState<KeyView[]>([]);
  const [err, setErr] = useState<string | null>(null);
  const [canaryBusy, setCanaryBusy] = useState(false);

  const loadAll = useCallback(async () => {
    try {
      const [st, sp, mb, pl, ac, inst, ks] = await Promise.all([
        gateApi.status(),
        gateApi.spheres(),
        gateApi.members(),
        gateApi.places(),
        gateApi.acts(),
        gateApi.instances(),
        gateApi.keys(),
      ]);
      setStatus(st);
      setSpheres(sp);
      setMembers(mb);
      setPlaces(pl);
      setActs(ac);
      setInstances(inst);
      setKeys(ks);
      setErr(null);
    } catch (e) {
      setErr(e instanceof Error ? e.message : "Не удалось загрузить данные вахтёра.");
    }
  }, []);

  useEffect(() => {
    let active = true;
    Promise.all([
      gateApi.status(),
      gateApi.spheres(),
      gateApi.members(),
      gateApi.places(),
      gateApi.acts(),
      gateApi.instances(),
      gateApi.keys(),
    ])
      .then(([st, sp, mb, pl, ac, inst, ks]) => {
        if (!active) return;
        setStatus(st);
        setSpheres(sp);
        setMembers(mb);
        setPlaces(pl);
        setActs(ac);
        setInstances(inst);
        setKeys(ks);
        setErr(null);
      })
      .catch((e) => {
        if (active) setErr(e instanceof Error ? e.message : "Не удалось загрузить данные вахтёра.");
      });
    return () => {
      active = false;
    };
  }, []);

  async function onRunCanary() {
    setCanaryBusy(true);
    setErr(null);
    try {
      await gateApi.runCanary();
      await loadAll();
    } catch (e) {
      setErr(e instanceof Error ? e.message : "Ошибка канарейки.");
    } finally {
      setCanaryBusy(false);
    }
  }

  const corePort = status?.core_port || "8443";
  const backHref = `https://${window.location.hostname}:${corePort}/health`;
  const tag = status ? canaryTag(status.canary.status) : null;

  return (
    <div className="shell">
      <nav className="nav" aria-label="Доступ">
        <div className="brand">Вахтёр</div>
        <ul>
          {(
            [
              ["spheres", "Сферы"],
              ["members", "Участники"],
              ["places", "Места"],
              ["keys", "Ключ"],
              ["log", "Журнал"],
            ] as [Tab, string][]
          ).map(([id, label]) => (
            <li key={id}>
              <a
                href={`#${id}`}
                className={tab === id ? "active" : undefined}
                onClick={(e) => {
                  e.preventDefault();
                  setTab(id);
                }}
              >
                {label}
              </a>
            </li>
          ))}
        </ul>
        <div className="who">
          <a href={backHref}>← В AlterMe</a>
        </div>
      </nav>

      <main className="content">
        <div className="page-head">
          <div>
            <h1>Доступ и пропуска</h1>
            {status && (
              <p className="note">
                Ключ <code>{status.kid || "—"}</code> · за 24 ч выдано {status.issued_24h}, отказов{" "}
                {status.denied_24h} · {tag && <span className={"tag " + tag.tone}>{tag.text}</span>}
              </p>
            )}
          </div>
          <button type="button" disabled={canaryBusy} onClick={onRunCanary}>
            {canaryBusy ? "Проверяю…" : "Прогнать канарейку"}
          </button>
        </div>

        {err && (
          <p className="error" role="alert">
            {err}
          </p>
        )}

        {tab === "spheres" && <SpheresTab spheres={spheres} onChanged={loadAll} />}
        {tab === "members" && (
          <MembersTab members={members} spheres={spheres} acts={acts} instances={instances} onChanged={loadAll} />
        )}
        {tab === "places" && (
          <PlacesTab
            places={places}
            spheres={spheres}
            members={members}
            instances={instances}
            onChanged={loadAll}
          />
        )}
        {tab === "keys" && <KeysTab keys={keys} onChanged={loadAll} />}
        {tab === "log" && <LogTab />}
      </main>
    </div>
  );
}

function SpheresTab({ spheres, onChanged }: { spheres: Sphere[]; onChanged: () => Promise<void> }) {
  const [id, setId] = useState("");
  const [title, setTitle] = useState("");
  const [editId, setEditId] = useState<string | null>(null);
  const [editTitle, setEditTitle] = useState("");
  const [msg, setMsg] = useState<string | null>(null);

  async function onCreate(e: FormEvent) {
    e.preventDefault();
    setMsg(null);
    try {
      await gateApi.createSphere(id.trim(), title.trim());
      setId("");
      setTitle("");
      await onChanged();
    } catch (err) {
      setMsg(err instanceof Error ? err.message : "Ошибка");
    }
  }

  async function onSave(spId: string) {
    setMsg(null);
    try {
      await gateApi.updateSphere(spId, editTitle.trim());
      setEditId(null);
      await onChanged();
    } catch (err) {
      setMsg(err instanceof Error ? err.message : "Ошибка");
    }
  }

  async function onDelete(spId: string) {
    setMsg(null);
    try {
      await gateApi.deleteSphere(spId);
      await onChanged();
    } catch (err) {
      setMsg(err instanceof Error ? err.message : "Ошибка");
    }
  }

  return (
    <>
      <section className="card">
        <h2>Сферы</h2>
        {msg && <p className="error">{msg}</p>}
        <table>
          <thead>
            <tr>
              <th>ID</th>
              <th>Название</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {spheres.map((sp) => (
              <tr key={sp.id}>
                <td>
                  <code>{sp.id}</code>
                </td>
                <td>
                  {editId === sp.id ? (
                    <input value={editTitle} onChange={(e) => setEditTitle(e.target.value)} />
                  ) : (
                    sp.title
                  )}
                </td>
                <td className="row-actions">
                  {editId === sp.id ? (
                    <>
                      <button type="button" className="primary" onClick={() => void onSave(sp.id)}>
                        Сохранить
                      </button>
                      <button type="button" onClick={() => setEditId(null)}>
                        Отмена
                      </button>
                    </>
                  ) : (
                    <>
                      <button
                        type="button"
                        onClick={() => {
                          setEditId(sp.id);
                          setEditTitle(sp.title);
                        }}
                      >
                        Изменить
                      </button>
                      <button type="button" className="danger" onClick={() => void onDelete(sp.id)}>
                        Удалить
                      </button>
                    </>
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </section>

      <section className="card narrow">
        <h2>Новая сфера</h2>
        <form onSubmit={onCreate}>
          <div className="field">
            <label>Идентификатор</label>
            <input value={id} onChange={(e) => setId(e.target.value)} placeholder="kids" required />
          </div>
          <div className="field">
            <label>Название</label>
            <input value={title} onChange={(e) => setTitle(e.target.value)} placeholder="Дети" required />
          </div>
          <button type="submit" className="primary">
            Добавить сферу
          </button>
        </form>
      </section>
    </>
  );
}

function MembersTab({
  members,
  spheres,
  acts,
  instances,
  onChanged,
}: {
  members: Member[];
  spheres: Sphere[];
  acts: string[];
  instances: GateInstance[];
  onChanged: () => Promise<void>;
}) {
  const [editing, setEditing] = useState<string | null>(null);
  const [id, setId] = useState("m_");
  const [name, setName] = useState("");
  const [read, setRead] = useState<string[]>([]);
  const [write, setWrite] = useState<string[]>([]);
  const [memberActs, setMemberActs] = useState<string[]>([]);
  const [accounts, setAccounts] = useState<MemberAccount[]>([]);
  const [msg, setMsg] = useState<string | null>(null);

  const channels = useMemo(() => instances.filter((i) => i.is_channel), [instances]);
  const allActs = useMemo(() => Array.from(new Set([...acts, ...memberActs])).sort(), [acts, memberActs]);

  function startEdit(m: Member) {
    setEditing(m.id);
    setId(m.id);
    setName(m.name);
    setRead(m.read);
    setWrite(m.write);
    setMemberActs(m.acts);
    setAccounts(m.accounts);
    setMsg(null);
  }

  function resetForm() {
    setEditing(null);
    setId("m_");
    setName("");
    setRead([]);
    setWrite([]);
    setMemberActs([]);
    setAccounts([]);
    setMsg(null);
  }

  async function onSubmit(e: FormEvent) {
    e.preventDefault();
    setMsg(null);
    const payload = { id: id.trim(), name: name.trim(), read, write, acts: memberActs, accounts };
    try {
      if (editing) {
        await gateApi.updateMember(payload);
      } else {
        await gateApi.createMember(payload);
      }
      resetForm();
      await onChanged();
    } catch (err) {
      setMsg(err instanceof Error ? err.message : "Ошибка");
    }
  }

  async function onDelete(mid: string) {
    setMsg(null);
    try {
      await gateApi.deleteMember(mid);
      if (editing === mid) resetForm();
      await onChanged();
    } catch (err) {
      setMsg(err instanceof Error ? err.message : "Ошибка");
    }
  }

  return (
    <>
      <section className="card">
        <h2>Участники</h2>
        {msg && <p className="error">{msg}</p>}
        <table>
          <thead>
            <tr>
              <th>ID</th>
              <th>Имя</th>
              <th>Чтение</th>
              <th>Запись</th>
              <th>Действия</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {members.map((m) => (
              <tr key={m.id}>
                <td>
                  <code>{m.id}</code> {m.is_owner && <span className="tag ok">владелец</span>}
                </td>
                <td>{m.name}</td>
                <td>{m.read.join(", ") || "—"}</td>
                <td>{m.write.join(", ") || "—"}</td>
                <td>{m.acts.join(", ") || "—"}</td>
                <td className="row-actions">
                  <button type="button" onClick={() => startEdit(m)}>
                    Изменить
                  </button>
                  {!m.is_owner && (
                    <button type="button" className="danger" onClick={() => void onDelete(m.id)}>
                      Удалить
                    </button>
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </section>

      <section className="card narrow">
        <h2>{editing ? `Участник ${editing}` : "Новый участник"}</h2>
        <form onSubmit={onSubmit}>
          {!editing && (
            <div className="field">
              <label>Идентификатор</label>
              <input value={id} onChange={(e) => setId(e.target.value)} placeholder="m_bob" required />
            </div>
          )}
          <div className="field">
            <label>Имя</label>
            <input value={name} onChange={(e) => setName(e.target.value)} required />
          </div>
          <div className="field">
            <label>Читает сферы</label>
            {spheres.map((sp) => (
              <label className="check-row" key={sp.id}>
                <input type="checkbox" checked={read.includes(sp.id)} onChange={() => setRead(toggle(read, sp.id))} />
                {sp.title} (<code>{sp.id}</code>)
              </label>
            ))}
          </div>
          <div className="field">
            <label>Пишет в сферы</label>
            {spheres.map((sp) => (
              <label className="check-row" key={sp.id}>
                <input
                  type="checkbox"
                  checked={write.includes(sp.id)}
                  onChange={() => setWrite(toggle(write, sp.id))}
                />
                {sp.title} (<code>{sp.id}</code>)
              </label>
            ))}
          </div>
          {allActs.length > 0 && (
            <div className="field">
              <label>Действия</label>
              {allActs.map((a) => (
                <label className="check-row" key={a}>
                  <input
                    type="checkbox"
                    checked={memberActs.includes(a)}
                    onChange={() => setMemberActs(toggle(memberActs, a))}
                  />
                  <code>{a}</code>
                </label>
              ))}
            </div>
          )}
          <div className="field">
            <label>Аккаунты в каналах</label>
            {accounts.map((acc, idx) => (
              <div className="row-actions" key={idx}>
                <select
                  value={acc.channel}
                  onChange={(e) =>
                    setAccounts((prev) => prev.map((x, i) => (i === idx ? { ...x, channel: e.target.value } : x)))
                  }
                >
                  <option value="">Канал…</option>
                  {channels.map((ch) => (
                    <option key={ch.name} value={ch.name}>
                      {ch.name}
                    </option>
                  ))}
                  {acc.channel && !channels.some((c) => c.name === acc.channel) && (
                    <option value={acc.channel}>{acc.channel}</option>
                  )}
                </select>
                <input
                  value={acc.account}
                  placeholder="id аккаунта"
                  onChange={(e) =>
                    setAccounts((prev) => prev.map((x, i) => (i === idx ? { ...x, account: e.target.value } : x)))
                  }
                />
                <button type="button" onClick={() => setAccounts((prev) => prev.filter((_, i) => i !== idx))}>
                  ×
                </button>
              </div>
            ))}
            <button
              type="button"
              onClick={() => setAccounts((prev) => [...prev, { channel: channels[0]?.name ?? "", account: "" }])}
            >
              Добавить аккаунт
            </button>
          </div>
          <div className="row-actions">
            <button type="submit" className="primary">
              {editing ? "Сохранить" : "Добавить"}
            </button>
            {editing && (
              <button type="button" onClick={resetForm}>
                Отмена
              </button>
            )}
          </div>
        </form>
      </section>
    </>
  );
}

function PlacesTab({
  places,
  spheres,
  members,
  instances,
  onChanged,
}: {
  places: Place[];
  spheres: Sphere[];
  members: Member[];
  instances: GateInstance[];
  onChanged: () => Promise<void>;
}) {
  const [editing, setEditing] = useState<string | null>(null);
  const [id, setId] = useState("pl_");
  const [title, setTitle] = useState("");
  const [channel, setChannel] = useState("");
  const [address, setAddress] = useState("");
  const [assistant, setAssistant] = useState("");
  const [write, setWrite] = useState<string[]>([]);
  const [placeMembers, setPlaceMembers] = useState<string[]>([]);
  const [msg, setMsg] = useState<string | null>(null);

  const channels = useMemo(() => instances.filter((i) => i.is_channel), [instances]);
  const assistants = useMemo(() => instances.filter((i) => i.data_access === "pass"), [instances]);

  const previewRead = useMemo(() => {
    if (placeMembers.length === 0) return [];
    const byId = new Map(members.map((m) => [m.id, m.read]));
    let inter: string[] | null = null;
    for (const mid of placeMembers) {
      const r = byId.get(mid) ?? [];
      inter = inter === null ? [...r] : inter.filter((sp) => r.includes(sp));
    }
    return (inter ?? []).sort();
  }, [placeMembers, members]);

  function startEdit(p: Place) {
    setEditing(p.id);
    setId(p.id);
    setTitle(p.title);
    setChannel(p.channel);
    setAddress(p.address);
    setAssistant(p.assistant ?? "");
    setWrite(p.write);
    setPlaceMembers(p.members);
    setMsg(null);
  }

  function resetForm() {
    setEditing(null);
    setId("pl_");
    setTitle("");
    setChannel(channels[0]?.name ?? "");
    setAddress("");
    setAssistant(assistants[0]?.name ?? "");
    setWrite([]);
    setPlaceMembers([]);
    setMsg(null);
  }

  async function onSubmit(e: FormEvent) {
    e.preventDefault();
    setMsg(null);
    const payload = {
      id: id.trim(),
      title: title.trim(),
      channel: channel.trim(),
      address: address.trim(),
      assistant: assistant.trim() || undefined,
      write,
      members: placeMembers,
    };
    try {
      if (editing) {
        await gateApi.updatePlace(payload);
      } else {
        await gateApi.createPlace(payload);
      }
      resetForm();
      await onChanged();
    } catch (err) {
      setMsg(err instanceof Error ? err.message : "Ошибка");
    }
  }

  async function onDelete(pid: string) {
    setMsg(null);
    try {
      await gateApi.deletePlace(pid);
      if (editing === pid) resetForm();
      await onChanged();
    } catch (err) {
      setMsg(err instanceof Error ? err.message : "Ошибка");
    }
  }

  return (
    <>
      <section className="card">
        <h2>Места</h2>
        {msg && <p className="error">{msg}</p>}
        <table>
          <thead>
            <tr>
              <th>ID</th>
              <th>Название</th>
              <th>Канал / адрес</th>
              <th>Помощник</th>
              <th>Чтение</th>
              <th>Запись</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {places.map((p) => (
              <tr key={p.id}>
                <td>
                  <code>{p.id}</code>
                </td>
                <td>{p.title}</td>
                <td>
                  {p.channel}: <code>{p.address}</code>
                </td>
                <td>{p.assistant || <span className="tag warn">не назначен</span>}</td>
                <td>{p.read.join(", ") || "—"}</td>
                <td>{p.write.join(", ") || "—"}</td>
                <td className="row-actions">
                  <button type="button" onClick={() => startEdit(p)}>
                    Изменить
                  </button>
                  <button type="button" className="danger" onClick={() => void onDelete(p.id)}>
                    Удалить
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </section>

      <section className="card narrow">
        <h2>{editing ? `Место ${editing}` : "Новое место"}</h2>
        <form onSubmit={onSubmit}>
          {!editing && (
            <div className="field">
              <label>Идентификатор</label>
              <input value={id} onChange={(e) => setId(e.target.value)} placeholder="pl_family" required />
            </div>
          )}
          <div className="field">
            <label>Название</label>
            <input value={title} onChange={(e) => setTitle(e.target.value)} required />
          </div>
          <div className="field">
            <label>Экземпляр канала</label>
            <select value={channel} onChange={(e) => setChannel(e.target.value)} required>
              <option value="">Выберите канал…</option>
              {channels.map((ch) => (
                <option key={ch.name} value={ch.name}>
                  {ch.name}
                </option>
              ))}
              {channel && !channels.some((c) => c.name === channel) && <option value={channel}>{channel}</option>}
            </select>
          </div>
          <div className="field">
            <label>Адрес в канале</label>
            <input value={address} onChange={(e) => setAddress(e.target.value)} placeholder="chat:123" required />
          </div>
          <div className="field">
            <label>Обслуживающий помощник</label>
            <select value={assistant} onChange={(e) => setAssistant(e.target.value)}>
              <option value="">Не назначен</option>
              {assistants.map((a) => (
                <option key={a.name} value={a.name}>
                  {a.name}
                </option>
              ))}
              {assistant && !assistants.some((a) => a.name === assistant) && (
                <option value={assistant}>{assistant}</option>
              )}
            </select>
          </div>
          <div className="field">
            <label>Участники места</label>
            {members.map((m) => (
              <label className="check-row" key={m.id}>
                <input
                  type="checkbox"
                  checked={placeMembers.includes(m.id)}
                  onChange={() => setPlaceMembers(toggle(placeMembers, m.id))}
                />
                {m.name} (<code>{m.id}</code>)
              </label>
            ))}
            <p className="note">Итоговое чтение места: {previewRead.join(", ") || "нет общих сфер"}</p>
          </div>
          <div className="field">
            <label>Сферы записи</label>
            {spheres.map((sp) => (
              <label className="check-row" key={sp.id}>
                <input
                  type="checkbox"
                  checked={write.includes(sp.id)}
                  onChange={() => setWrite(toggle(write, sp.id))}
                />
                {sp.title} (<code>{sp.id}</code>)
              </label>
            ))}
          </div>
          <div className="row-actions">
            <button type="submit" className="primary">
              {editing ? "Сохранить" : "Добавить"}
            </button>
            {editing && (
              <button type="button" onClick={resetForm}>
                Отмена
              </button>
            )}
          </div>
        </form>
      </section>
    </>
  );
}

function KeysTab({ keys, onChanged }: { keys: KeyView[]; onChanged: () => Promise<void> }) {
  const [busy, setBusy] = useState(false);
  const [msg, setMsg] = useState<string | null>(null);

  async function rotate(urgent: boolean) {
    setBusy(true);
    setMsg(null);
    try {
      await gateApi.rotateKey(urgent);
      await onChanged();
      setMsg(urgent ? "Ключ срочно заменён. Старые пропуска погашены." : "Ключ заменён. Прежний действует ещё 10 минут.");
    } catch (err) {
      setMsg(err instanceof Error ? err.message : "Ошибка");
    } finally {
      setBusy(false);
    }
  }

  return (
    <section className="card">
      <h2>Ключи подписи Ed25519</h2>
      {msg && <p className="ok">{msg}</p>}
      <table>
        <thead>
          <tr>
            <th>KID</th>
            <th>Состояние</th>
            <th>Создан</th>
            <th>Истекает</th>
          </tr>
        </thead>
        <tbody>
          {keys.map((k) => (
            <tr key={k.kid}>
              <td>
                <code>{k.kid}</code>
              </td>
              <td>
                <span className={"tag " + (k.active ? "ok" : "warn")}>
                  {k.active ? "подписывает" : "уходящий"}
                </span>
              </td>
              <td>{fmtTime(k.created_at)}</td>
              <td>{k.retire_at ? fmtTime(k.retire_at) : "—"}</td>
            </tr>
          ))}
        </tbody>
      </table>
      <div className="row-actions" style={{ marginTop: 14 }}>
        <button type="button" className="primary" disabled={busy} onClick={() => void rotate(false)}>
          Плановая смена (10 мин)
        </button>
        <button type="button" className="danger" disabled={busy} onClick={() => void rotate(true)}>
          Срочная смена
        </button>
      </div>
    </section>
  );
}

function LogTab() {
  const [entries, setEntries] = useState<PassLogEntry[]>([]);
  const [source, setSource] = useState("");
  const [result, setResult] = useState("");
  const [err, setErr] = useState<string | null>(null);

  const load = useCallback(
    async (before?: number) => {
      try {
        const rows = await gateApi.log(source.trim(), result, before);
        setEntries((prev) => (before ? [...prev, ...rows] : rows));
        setErr(null);
      } catch (e) {
        setErr(e instanceof Error ? e.message : "Ошибка загрузки журнала");
      }
    },
    [source, result],
  );

  useEffect(() => {
    let active = true;
    gateApi
      .log(source.trim(), result)
      .then((rows) => {
        if (!active) return;
        setEntries(rows);
        setErr(null);
      })
      .catch((e) => {
        if (active) setErr(e instanceof Error ? e.message : "Ошибка загрузки журнала");
      });
    return () => {
      active = false;
    };
  }, [source, result]);

  const lastId = entries.length > 0 ? entries[entries.length - 1].id : undefined;

  return (
    <section className="card">
      <div className="page-head">
        <h2>Журнал выдач и отказов</h2>
        <div className="row-actions">
          <input
            placeholder="источник (ce-source)"
            value={source}
            onChange={(e) => setSource(e.target.value)}
          />
          <select value={result} onChange={(e) => setResult(e.target.value)}>
            <option value="">Все результаты</option>
            <option value="issued">Выдан</option>
            <option value="denied">Отказ</option>
          </select>
        </div>
      </div>
      {err && <p className="error">{err}</p>}
      <table>
        <thead>
          <tr>
            <th>Время</th>
            <th>Вид</th>
            <th>Источник</th>
            <th>Участник / место</th>
            <th>Результат</th>
            <th>Права / причина</th>
          </tr>
        </thead>
        <tbody>
          {entries.map((e) => (
            <tr key={e.id}>
              <td>{fmtTime(e.at)}</td>
              <td>{e.kind}</td>
              <td>
                <code>{e.source}</code>
              </td>
              <td>
                {e.member || "—"} {e.place ? `/ ${e.place}` : ""}
              </td>
              <td>
                <span className={"tag " + (e.result === "issued" ? "ok" : "bad")}>
                  {e.result === "issued" ? "выдан" : "отказ"}
                </span>
              </td>
              <td>
                {e.result === "issued" ? (
                  <>
                    R:[{e.read.join(",")}] W:[{e.write.join(",")}] A:[{e.acts.join(",")}]
                  </>
                ) : (
                  e.reason
                )}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
      {entries.length >= 100 && lastId && (
        <div style={{ marginTop: 12 }}>
          <button type="button" onClick={() => void load(lastId)}>
            Загрузить раньше
          </button>
        </div>
      )}
    </section>
  );
}
