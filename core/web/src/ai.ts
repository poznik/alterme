type Provider = { instance: string; spheres: string[]; daily_requests: number; daily_jobs?: number };
type Step = { provider: string; model: string };
type Route = { op: string; timeout_ms: number; max_tokens: number; chain: Step[] };
export type Policy = { providers: Provider[]; routes: Route[] };

// Reject unknown shapes instead of silently losing settings on a full replacement.
export function readPolicy(config: Record<string, unknown>): Policy | null {
  const { providers = [], routes = [] } = config;
  if (Object.keys(config).some((key) => key !== "providers" && key !== "routes")) return null;
  if (!Array.isArray(providers) || !providers.every((p) => p &&
    Object.keys(p).every((key) => ["instance", "spheres", "daily_requests", "daily_jobs"].includes(key)) &&
    (p.daily_jobs === undefined || typeof p.daily_jobs === "number") &&
    typeof p.instance === "string" && typeof p.daily_requests === "number" &&
    Array.isArray(p.spheres) && p.spheres.every((s: unknown) => typeof s === "string"))) return null;
  if (!Array.isArray(routes) || !routes.every((r) => r && Object.keys(r).length === 4 &&
    typeof r.op === "string" && typeof r.timeout_ms === "number" && typeof r.max_tokens === "number" &&
    Array.isArray(r.chain) && r.chain.every((step: Step) => step && Object.keys(step).length === 2 &&
      typeof step.provider === "string" && typeof step.model === "string"))) return null;
  return { providers, routes };
}

function inRange(n: number, min: number, max: number) {
  return Number.isInteger(n) && n >= min && n <= max;
}

export function policyError({ providers, routes }: Policy): string | null {
  const names = new Set(providers.map((p) => p.instance));
  if (names.size !== providers.length || new Set(routes.map((r) => r.op)).size !== routes.length) {
    return "Провайдеры и операции не должны повторяться.";
  }
  for (const p of providers) {
    if (!inRange(p.daily_requests, 1, 1000000)) return "Укажите от 1 до 1 000 000 попыток в сутки.";
    if (!inRange(p.daily_jobs ?? 0, 0, 1000000)) return "Укажите от 0 до 1 000 000 фоновых попыток в сутки.";
  }
  for (const r of routes) {
    if (!inRange(r.timeout_ms, 100, 120000)) return "Укажите общее время от 100 до 120 000 мс.";
    if (!inRange(r.max_tokens, 1, 8192)) return "Укажите длину ответа от 1 до 8192 токенов.";
    if (!inRange(r.chain.length, 1, 8)) return "Укажите от 1 до 8 моделей в цепочке.";
    for (const step of r.chain) {
      if (!names.has(step.provider)) return "Настройте провайдера для каждой модели.";
      if (!/^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$/.test(step.model)) {
        return "Укажите идентификатор модели длиной до 128 знаков. Начните с латинской буквы или цифры. Допустимы также . _ : -";
      }
    }
  }
  return null;
}

export function setSphere(ids: string[], id: string, allowed: boolean) {
  return allowed ? [...ids, id] : ids.filter((s) => s !== id);
}

export function replaceAt<T>(items: T[], index: number, patch: Partial<T>) {
  return items.map((item, i) => (i === index ? { ...item, ...patch } : item));
}
