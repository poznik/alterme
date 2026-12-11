import { useCallback, useEffect, useState, type FormEvent } from "react";
import {
  discardDeadLetter,
  errorMessage,
  fetchDeadLetters,
  retryDeadLetter,
  type DeadLetterItem,
} from "../api";

const reasonLabels: Record<string, string> = {
  max_deliveries: "Исчерпаны попытки",
  envelope: "Неверный конверт",
};

function formatTime(iso: string): string {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleString("ru-RU", { dateStyle: "short", timeStyle: "medium" });
}

export function DeadLetters() {
  const [instance, setInstance] = useState("");
  const [reason, setReason] = useState("");
  const [applied, setApplied] = useState<{ instance: string; reason: string }>({ instance: "", reason: "" });

  const [items, setItems] = useState<DeadLetterItem[] | null>(null);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [rowBusy, setRowBusy] = useState<number | null>(null);
  const [actionMsg, setActionMsg] = useState<{ kind: "ok" | "error"; text: string } | null>(null);

  const reload = useCallback(() => {
    setBusy(true);
    setErr(null);
    return fetchDeadLetters({
      instance: applied.instance.trim() || undefined,
      reason: applied.reason || undefined,
      limit: 100,
    })
      .then((list) => {
        setItems(list);
      })
      .catch((e: unknown) => {
        setErr(errorMessage(e));
      })
      .finally(() => {
        setBusy(false);
      });
  }, [applied]);

  useEffect(() => {
    const ctrl = new AbortController();
    fetchDeadLetters(
      {
        instance: applied.instance.trim() || undefined,
        reason: applied.reason || undefined,
        limit: 100,
      },
      ctrl.signal,
    )
      .then((list) => {
        setItems(list);
        setErr(null);
      })
      .catch((e: unknown) => {
        if (!ctrl.signal.aborted) setErr(errorMessage(e));
      });
    return () => ctrl.abort();
  }, [applied]);

  function onApply(e: FormEvent) {
    e.preventDefault();
    setApplied({ instance, reason });
  }

  async function onRetry(item: DeadLetterItem) {
    setRowBusy(item.seq);
    setActionMsg(null);
    try {
      await retryDeadLetter(item.seq);
      setActionMsg({ kind: "ok", text: `Письмо #${item.seq} (${item.type}) отправлено повторно.` });
      await reload();
    } catch (e: unknown) {
      setActionMsg({ kind: "error", text: errorMessage(e) });
    } finally {
      setRowBusy(null);
    }
  }

  async function onDiscard(item: DeadLetterItem) {
    setRowBusy(item.seq);
    setActionMsg(null);
    try {
      await discardDeadLetter(item.seq);
      setActionMsg({ kind: "ok", text: `Письмо #${item.seq} отброшено.` });
      await reload();
    } catch (e: unknown) {
      setActionMsg({ kind: "error", text: errorMessage(e) });
    } finally {
      setRowBusy(null);
    }
  }

  return (
    <>
      <div className="page-head">
        <h1>Мёртвые письма</h1>
        <button type="button" disabled={busy} onClick={() => void reload()}>
          {busy ? "Обновляю…" : "Обновить"}
        </button>
      </div>
      <p className="note">
        Сообщения шины, которые не удалось доставить. В интерфейсе показаны только метаданные — текст и вложения писем
        не раскрываются.
      </p>

      <section className="card">
        <form className="filters" onSubmit={onApply}>
          <div className="field">
            <label htmlFor="dlq-instance">Экземпляр</label>
            <input
              id="dlq-instance"
              type="text"
              placeholder="все"
              value={instance}
              onChange={(e) => setInstance(e.target.value)}
            />
          </div>
          <div className="field">
            <label htmlFor="dlq-reason">Причина</label>
            <select id="dlq-reason" value={reason} onChange={(e) => setReason(e.target.value)}>
              <option value="">Все причины</option>
              <option value="max_deliveries">Исчерпаны попытки</option>
              <option value="envelope">Неверный конверт</option>
            </select>
          </div>
          <button type="submit" disabled={busy}>
            Показать
          </button>
        </form>

        {actionMsg && (
          <p className={actionMsg.kind} role="alert">
            {actionMsg.text}
          </p>
        )}
        {err && (
          <p className="error" role="alert">
            {err}
          </p>
        )}

        {items === null ? (
          !err && <p className="mute">Загружаю…</p>
        ) : items.length === 0 ? (
          <p className="mute">Мёртвых писем нет.</p>
        ) : (
          <div className="table-wrap">
            <table className="data">
              <thead>
                <tr>
                  <th>Время</th>
                  <th>Экземпляр</th>
                  <th>Событие</th>
                  <th>Причина</th>
                  <th>Действия</th>
                </tr>
              </thead>
              <tbody>
                {items.map((item) => (
                  <tr key={item.seq}>
                    <td>
                      <div>{formatTime(item.storedAt)}</div>
                      <div className="note">#{item.seq}</div>
                    </td>
                    <td>
                      <div>{item.instance || "—"}</div>
                      {item.consumer && <div className="note">{item.consumer}</div>}
                    </td>
                    <td>
                      <code>{item.type || item.subject}</code>
                      {item.subject && item.type && <div className="note">{item.subject}</div>}
                      {item.spheres && item.spheres.length > 0 && (
                        <div className="note">Сферы: {item.spheres.join(", ")}</div>
                      )}
                    </td>
                    <td>
                      <div>
                        <span className="tag warn">{reasonLabels[item.reason] ?? item.reason}</span>
                        {item.deliveries > 0 && <span className="note"> · попыток: {item.deliveries}</span>}
                      </div>
                      {item.error && <div className="note">{item.error}</div>}
                    </td>
                    <td>
                      <div className="row-actions">
                        <button
                          type="button"
                          className="btn-sm primary"
                          disabled={rowBusy !== null}
                          onClick={() => void onRetry(item)}
                        >
                          Повторить
                        </button>
                        <button
                          type="button"
                          className="btn-sm danger"
                          disabled={rowBusy !== null}
                          onClick={() => void onDiscard(item)}
                        >
                          Отбросить
                        </button>
                      </div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>
    </>
  );
}
