import { describe, expect, it } from "vitest";
import { parseHealth } from "./health";

describe("parseHealth", () => {
  it("accepts a well-formed body", () => {
    expect(parseHealth({ status: "ok", version: "1.0.0" })).toEqual({
      status: "ok",
      version: "1.0.0",
    });
  });

  it("rejects malformed bodies", () => {
    expect(parseHealth(null)).toBeNull();
    expect(parseHealth("ok")).toBeNull();
    expect(parseHealth({ status: "ok" })).toBeNull();
    expect(parseHealth({ status: 1, version: "1.0.0" })).toBeNull();
  });
});
