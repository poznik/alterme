import { describe, expect, it } from "vitest";
import { defaultConfigFromSchema, parseConfigSchema } from "./schema";

describe("parseConfigSchema", () => {
  it("returns empty when no schema or no properties", () => {
    expect(parseConfigSchema(undefined)).toEqual({ kind: "empty" });
    expect(parseConfigSchema({ type: "object", properties: {} })).toEqual({ kind: "empty" });
  });

  it("parses supported flat fields", () => {
    const schema = {
      type: "object",
      required: ["mode"],
      properties: {
        mode: { type: "string", enum: ["fast", "full"], default: "fast", title: "Режим" },
        limit: { type: "integer", minimum: 1, maximum: 100, default: 10 },
        ratio: { type: "number" },
        enabled: { type: "boolean", default: true },
        tags: { type: "array", items: { type: "string" } },
      },
    };
    const parsed = parseConfigSchema(schema);
    expect(parsed.kind).toBe("fields");
    if (parsed.kind === "fields") {
      expect(parsed.fields).toHaveLength(5);
      expect(parsed.fields[0]).toMatchObject({ key: "mode", required: true, enumValues: ["fast", "full"], title: "Режим" });
      expect(parsed.fields[4]).toMatchObject({ key: "tags", type: "string[]" });
    }
    expect(defaultConfigFromSchema(schema)).toEqual({ mode: "fast", limit: 10, enabled: true });
  });

  it("falls back to raw JSON for unsupported constructs", () => {
    expect(parseConfigSchema({ type: "object", properties: { p: { type: "string", format: "password" } } })).toEqual({
      kind: "json",
    });
    expect(parseConfigSchema({ type: "object", properties: { sub: { type: "object" } } })).toEqual({ kind: "json" });
    expect(parseConfigSchema({ type: "object", oneOf: [{ required: ["a"] }] })).toEqual({ kind: "json" });
    expect(parseConfigSchema({ type: "object", properties: { x: { $ref: "#/$defs/x" } } })).toEqual({ kind: "json" });
  });
});
