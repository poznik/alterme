export type SchemaFieldType = "string" | "integer" | "number" | "boolean" | "string[]";

export type SchemaField = {
  key: string;
  type: SchemaFieldType;
  title: string;
  description?: string;
  defaultValue?: unknown;
  required: boolean;
  enumValues?: string[];
  minimum?: number;
  maximum?: number;
  minLength?: number;
  maxLength?: number;
  pattern?: string;
};

export type ParsedSchema =
  | { kind: "empty" }
  | { kind: "fields"; fields: SchemaField[] }
  | { kind: "json" };

function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

const complexKeys = ["oneOf", "anyOf", "allOf", "$ref", "not", "if", "then", "else", "patternProperties"];

function hasComplexKeywords(obj: Record<string, unknown>): boolean {
  return complexKeys.some((k) => k in obj);
}

/**
 * Inspects a JSON Schema for module settings. Returns "fields" for the flat
 * subset supported by the form builder, "json" for anything more complex, and
 * "empty" when there is no schema.
 */
export function parseConfigSchema(schema: Record<string, unknown> | undefined | null): ParsedSchema {
  if (!schema) return { kind: "empty" };
  if (schema.type !== "object" || hasComplexKeywords(schema)) return { kind: "json" };

  const props = schema.properties;
  if (props === undefined) return { kind: "empty" };
  if (!isRecord(props)) return { kind: "json" };

  const entries = Object.entries(props);
  if (entries.length === 0) return { kind: "empty" };

  const requiredSet = new Set(Array.isArray(schema.required) ? schema.required.filter((x) => typeof x === "string") : []);
  const fields: SchemaField[] = [];

  for (const [key, raw] of entries) {
    if (!isRecord(raw) || hasComplexKeywords(raw)) return { kind: "json" };

    let fieldType: SchemaFieldType;
    let enumValues: string[] | undefined;

    if (Array.isArray(raw.enum)) {
      if (raw.enum.length === 0 || !raw.enum.every((x) => typeof x === "string")) {
        return { kind: "json" };
      }
      if (raw.type !== undefined && raw.type !== "string") return { kind: "json" };
      fieldType = "string";
      enumValues = raw.enum as string[];
    } else if (raw.type === "string") {
      // Passwords live in manifest.secrets, never in settings.
      if (raw.format === "password") return { kind: "json" };
      fieldType = "string";
    } else if (raw.type === "integer" || raw.type === "number" || raw.type === "boolean") {
      fieldType = raw.type;
    } else if (raw.type === "array") {
      if (!isRecord(raw.items) || raw.items.type !== "string" || hasComplexKeywords(raw.items)) {
        return { kind: "json" };
      }
      fieldType = "string[]";
    } else {
      return { kind: "json" };
    }

    const field: SchemaField = {
      key,
      type: fieldType,
      title: typeof raw.title === "string" && raw.title !== "" ? raw.title : key,
      required: requiredSet.has(key),
    };
    if (typeof raw.description === "string" && raw.description !== "") field.description = raw.description;
    if ("default" in raw) field.defaultValue = raw.default;
    if (enumValues) field.enumValues = enumValues;
    if (typeof raw.minimum === "number") field.minimum = raw.minimum;
    if (typeof raw.maximum === "number") field.maximum = raw.maximum;
    if (typeof raw.minLength === "number") field.minLength = raw.minLength;
    if (typeof raw.maxLength === "number") field.maxLength = raw.maxLength;
    if (typeof raw.pattern === "string") field.pattern = raw.pattern;

    fields.push(field);
  }

  return { kind: "fields", fields };
}

/** Builds initial config values from defaults in the schema. */
export function defaultConfigFromSchema(schema: Record<string, unknown> | undefined | null): Record<string, unknown> {
  const parsed = parseConfigSchema(schema);
  const out: Record<string, unknown> = {};
  if (parsed.kind !== "fields") return out;
  for (const f of parsed.fields) {
    if (f.defaultValue !== undefined) {
      out[f.key] = f.defaultValue;
    }
  }
  return out;
}
