import { useEffect, useState } from "react";
import type { FieldError } from "../api";
import { parseConfigSchema, type SchemaField } from "../schema";

type Props = {
  schema?: Record<string, unknown>;
  value: Record<string, unknown>;
  onChange: (next: Record<string, unknown>) => void;
  fieldErrors?: FieldError[];
  disabled?: boolean;
  onJsonValidChange?: (valid: boolean) => void;
};

function fieldErrorMap(errors: FieldError[] | undefined): { root: string[]; byKey: Record<string, string[]> } {
  const root: string[] = [];
  const byKey: Record<string, string[]> = {};
  for (const e of errors ?? []) {
    if (e.path === "/" || e.path === "") {
      root.push(e.message);
      continue;
    }
    const seg = e.path.replace(/^\//, "").split("/")[0];
    if (seg) {
      byKey[seg] = [...(byKey[seg] ?? []), e.message];
    } else {
      root.push(e.message);
    }
  }
  return { root, byKey };
}

function renderControl(
  f: SchemaField,
  val: unknown,
  onFieldChange: (next: unknown) => void,
  disabled?: boolean,
) {
  if (f.enumValues) {
    const str = typeof val === "string" ? val : typeof f.defaultValue === "string" ? f.defaultValue : "";
    return (
      <select
        value={str}
        required={f.required}
        disabled={disabled}
        onChange={(e) => onFieldChange(e.target.value)}
      >
        {!f.required && str === "" && <option value="">—</option>}
        {f.enumValues.map((opt) => (
          <option key={opt} value={opt}>
            {opt}
          </option>
        ))}
      </select>
    );
  }
  switch (f.type) {
    case "boolean":
      return (
        <label className="check-row">
          <input
            type="checkbox"
            checked={Boolean(val)}
            disabled={disabled}
            onChange={(e) => onFieldChange(e.target.checked)}
          />
          <span>{f.title}</span>
        </label>
      );
    case "integer":
    case "number": {
      const str = typeof val === "number" ? String(val) : "";
      return (
        <input
          type="number"
          value={str}
          step={f.type === "integer" ? 1 : "any"}
          min={f.minimum}
          max={f.maximum}
          required={f.required}
          disabled={disabled}
          onChange={(e) => {
            const raw = e.target.value;
            if (raw === "") {
              onFieldChange(undefined);
              return;
            }
            const parsed = f.type === "integer" ? Number.parseInt(raw, 10) : Number.parseFloat(raw);
            if (!Number.isNaN(parsed)) onFieldChange(parsed);
          }}
        />
      );
    }
    case "string[]": {
      const lines = Array.isArray(val) ? val.filter((x) => typeof x === "string").join("\n") : "";
      return (
        <textarea
          rows={3}
          value={lines}
          disabled={disabled}
          placeholder="По одной строке на значение"
          onChange={(e) => {
            const raw = e.target.value;
            const list = raw === "" ? [] : raw.split("\n");
            onFieldChange(list);
          }}
        />
      );
    }
    default:
      return (
        <input
          type="text"
          value={typeof val === "string" ? val : ""}
          minLength={f.minLength}
          maxLength={f.maxLength}
          pattern={f.pattern}
          required={f.required}
          disabled={disabled}
          onChange={(e) => onFieldChange(e.target.value)}
        />
      );
  }
}

export function SchemaForm({ schema, value, onChange, fieldErrors, disabled, onJsonValidChange }: Props) {
  const parsed = parseConfigSchema(schema);
  const { root, byKey } = fieldErrorMap(fieldErrors);
  const [rawJson, setRawJson] = useState(() => JSON.stringify(value, null, 2));
  const [jsonErr, setJsonErr] = useState<string | null>(null);

  useEffect(() => {
    if (parsed.kind !== "json") {
      onJsonValidChange?.(true);
    }
  }, [parsed.kind, onJsonValidChange]);

  if (parsed.kind === "empty") {
    return null;
  }

  if (parsed.kind === "json") {
    return (
      <div className="schema-form">
        {root.map((msg, i) => (
          <p key={i} className="error" role="alert">
            {msg}
          </p>
        ))}
        <div className="field">
          <label>Настройки (JSON)</label>
          <textarea
            rows={8}
            className="mono"
            value={rawJson}
            disabled={disabled}
            onChange={(e) => {
              const text = e.target.value;
              setRawJson(text);
              try {
                const obj = JSON.parse(text);
                if (typeof obj !== "object" || obj === null || Array.isArray(obj)) {
                  setJsonErr("Нужен JSON-объект.");
                  onJsonValidChange?.(false);
                  return;
                }
                setJsonErr(null);
                onJsonValidChange?.(true);
                onChange(obj as Record<string, unknown>);
              } catch {
                setJsonErr("Некорректный JSON.");
                onJsonValidChange?.(false);
              }
            }}
          />
          {jsonErr && <span className="field-err">{jsonErr}</span>}
          {fieldErrors?.map((fe, i) => (
            <span key={i} className="field-err">
              {fe.path}: {fe.message}
            </span>
          ))}
        </div>
      </div>
    );
  }

  return (
    <div className="schema-form">
      {root.map((msg, i) => (
        <p key={i} className="error" role="alert">
          {msg}
        </p>
      ))}
      {parsed.fields.map((f) => {
        const errs = byKey[f.key];
        const setVal = (nextVal: unknown) => {
          const copy = { ...value };
          if (nextVal === undefined) {
            delete copy[f.key];
          } else {
            copy[f.key] = nextVal;
          }
          onChange(copy);
        };
        return (
          <div className="field" key={f.key}>
            {f.type !== "boolean" && (
              <label>
                {f.title}
                {f.required && <span className="mute"> *</span>}
              </label>
            )}
            {renderControl(f, value[f.key], setVal, disabled)}
            {f.description && <span className="note">{f.description}</span>}
            {errs?.map((msg, i) => (
              <span key={i} className="field-err" role="alert">
                {msg}
              </span>
            ))}
          </div>
        );
      })}
    </div>
  );
}
