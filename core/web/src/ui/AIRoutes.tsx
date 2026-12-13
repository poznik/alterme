import type { AIRegistry } from "../api";
import { replaceAt, setSphere, type Policy } from "../ai";
import { Field } from "./Field";

type Props = {
  policy: Policy;
  registry: AIRegistry;
  disabled: boolean;
  onChange: (policy: Policy) => void;
};

function Limit({ label, value, min = 1, max, change }: {
  label: string; value: number; min?: number; max: number; change: (n: number) => void;
}) {
  return (
    <Field type="number" label={label} min={min} max={max} required
      value={Number.isNaN(value) ? "" : String(value)} onChange={(v) => change(v ? Number(v) : NaN)} />
  );
}

export function AIRoutes({ policy, registry, disabled, onChange }: Props) {
  const { providers, routes } = policy;
  const names = new Set([...Object.keys(registry.providers), ...providers.map((p) => p.instance)]);
  const ops = new Set([...Object.keys(registry.operations), ...routes.map((r) => r.op)]);
  const spheres = new Map(registry.spheres.map((s) => [s.id, s.title]));
  const available = providers.filter((p) => registry.providers[p.instance]);
  const newStep = () => ({ provider: available[0]?.instance ?? "", model: "" });

  return (
    <div className="ai-routes">
      <h3>Провайдеры</h3>
      <p className="note">
        Без разрешённых сфер провайдер не получит данные. Лимит общий для всех операций,
        включает неудачные попытки и обнуляется в полночь по UTC.
      </p>
      {registry.spheresUnavailable ? (
        <p className="warn">Вахтёр недоступен. Можно снять ранее выданные разрешения.</p>
      ) : !spheres.size && <p className="note">Добавьте сферы в вахтёре, чтобы разрешить передачу данных.</p>}
      {!names.size && <p className="note">Установите коннектор с интерфейсом llm-provider.v1.</p>}
      {[...names].map((instance) => {
        const index = providers.findIndex((p) => p.instance === instance);
        const provider = providers[index];
        const update = (patch: Partial<typeof provider>) =>
          onChange({ ...policy, providers: replaceAt(providers, index, patch) });
        const used = routes.some((r) => r.chain.some((s) => s.provider === instance));
        return (
          <fieldset key={instance} disabled={disabled}>
            <legend>{instance} · {registry.providers[instance] ?? "нет среди установленных"}</legend>
            {provider ? (
              <>
                <div className="ai-fields">
                  <div className="field">
                    <b>Разрешённые сферы</b>
                    {[...new Set([...spheres.keys(), ...provider.spheres])].map((id) => (
                      <label key={id} className="check-row">
                        <input type="checkbox" checked={provider.spheres.includes(id)}
                          onChange={(e) => update({ spheres: setSphere(provider.spheres, id, e.target.checked) })} />
                        {spheres.get(id) ?? "Нет в списке"} ({id})
                      </label>
                    ))}
                    {!provider.spheres.length && <span className="note">Передача запрещена</span>}
                  </div>
                  <Limit label="Попыток в сутки" value={provider.daily_requests} max={1000000}
                    change={(daily_requests) => update({ daily_requests })} />
                  <Limit label="Фоновых попыток в сутки" value={provider.daily_jobs ?? 0} min={0} max={1000000}
                    change={(daily_jobs) => update({ daily_jobs })} />
                </div>
                {!used && (
                  <button type="button" onClick={() =>
                    onChange({ ...policy, providers: providers.filter((p) => p !== provider) })}>
                    Убрать из настроек
                  </button>
                )}
              </>
            ) : (
              <button type="button" onClick={() => onChange({
                ...policy, providers: [...providers, { instance, spheres: [], daily_requests: 100 }],
              })}>Настроить провайдера</button>
            )}
          </fieldset>
        );
      })}
      <h3>Операции</h3>
      <p className="note">Сначала используется первая модель. Если она недоступна, маршрутизатор пробует следующие по порядку.</p>
      {!ops.size && <p className="note">Установленные модули пока не объявили операций ИИ.</p>}
      {[...ops].map((op) => {
        const index = routes.findIndex((r) => r.op === op);
        const route = routes[index];
        const update = (patch: Partial<typeof route>) =>
          onChange({ ...policy, routes: replaceAt(routes, index, patch) });
        return (
          <fieldset key={op} disabled={disabled}>
            <legend>{op} · {registry.operations[op]?.join(", ") ?? "модуль не установлен"}</legend>
            {route ? (
              <>
                <div className="ai-fields">
                  <Limit label="Время на всю цепочку, мс" value={route.timeout_ms} min={100} max={120000}
                    change={(timeout_ms) => update({ timeout_ms })} />
                  <Limit label="Токенов в ответе, до" value={route.max_tokens} max={8192}
                    change={(max_tokens) => update({ max_tokens })} />
                </div>
                {route.chain.map((step, i) => (
                  <div className="ai-fields" key={i}>
                    <label className="field">
                      {i + 1}. Провайдер
                      <select value={step.provider} required onChange={(e) =>
                        update({ chain: replaceAt(route.chain, i, { provider: e.target.value, model: "" }) })}>
                        {!available.some((p) => p.instance === step.provider) &&
                          <option disabled value={step.provider}>{step.provider} (недоступен)</option>}
                        {available.map((p) => <option key={p.instance}>{p.instance}</option>)}
                      </select>
                    </label>
                    <Field label="Идентификатор модели" placeholder="Например, deepseek-flash" value={step.model} required maxLength={128}
                      onChange={(model) => update({ chain: replaceAt(route.chain, i, { model }) })} />
                    {route.chain.length > 1 && (
                      <button type="button" aria-label={`Убрать модель №${i + 1}`}
                        onClick={() => update({ chain: route.chain.filter((_, n) => n !== i) })}>Убрать</button>
                    )}
                  </div>
                ))}
                <div className="row-actions">
                  <button type="button" disabled={route.chain.length >= 8 || !available.length}
                    onClick={() => update({ chain: [...route.chain, newStep()] })}>Добавить резерв</button>
                  <button type="button" onClick={() =>
                    onChange({ ...policy, routes: routes.filter((r) => r !== route) })}>Удалить маршрут</button>
                </div>
              </>
            ) : available.length ? (
              <button type="button" onClick={() => onChange({
                ...policy, routes: [...routes, { op, timeout_ms: 30000, max_tokens: 1024, chain: [newStep()] }],
              })}>Добавить маршрут</button>
            ) : <p className="note">Сначала настройте провайдера.</p>}
          </fieldset>
        );
      })}
      <p className="warn">
        После сохранения основной и резервные провайдеры смогут получать переписку и результаты инструментов
        из разрешённых сфер. Проверьте разрешения каждого провайдера перед отправкой данных внешним сервисам.
      </p>
    </div>
  );
}
