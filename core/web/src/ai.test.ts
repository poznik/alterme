import { describe, expect, it } from "vitest";
import { policyError, readPolicy, replaceAt, setSphere, type Policy } from "./ai";

const provider = { instance: "model-a", spheres: ["family"], daily_requests: 100 };
const step = { provider: provider.instance, model: "example-model" };
const route = { op: "assistant.chat", timeout_ms: 30000, max_tokens: 1024, chain: [step] };
const policy: Policy = { providers: [provider], routes: [route] };

describe("AI routing policy", () => {
  it("starts closed, loads the contract example and rejects unsupported formats", () => {
    expect(readPolicy({})).toEqual({ providers: [], routes: [] });
    expect(readPolicy(policy)).toEqual(policy);
    expect(readPolicy({ ...policy, unknown: true })).toBeNull();
    expect(readPolicy({ routes: [{ ...route, chain: [null] }] })).toBeNull();
    expect(readPolicy({ providers: [{ ...provider, spheres: "family" }] })).toBeNull();
    const jobs = { providers: [{ ...provider, daily_jobs: 10 }], routes: [] };
    expect(readPolicy(jobs)).toEqual(jobs);
    expect(readPolicy({ providers: [{ ...provider, daily_jobs: "10" }] })).toBeNull();
    expect(readPolicy({ providers: [{ ...provider, extra: 1 }] })).toBeNull();
    expect(readPolicy({ providers: [{ instance: "model-a", spheres: [] }] })).toBeNull();
  });

  it("preserves other provider settings, including missing spheres, and fallback order", () => {
    const backup = { ...provider, instance: "model-b", spheres: ["old"] };
    const chain = [step, { ...step, provider: backup.instance }];
    const providers = replaceAt([provider, backup], 0, { spheres: setSphere(provider.spheres, "family", false) });
    const routes = replaceAt([route], 0, { chain });
    expect(providers).toEqual([{ ...provider, spheres: [] }, backup]);
    expect(setSphere([], "family", true)).toEqual(["family"]);
    expect(routes).toEqual([{ ...route, chain }]);
    expect(policyError({ providers, routes })).toBeNull();
    expect(policyError({ providers: [provider], routes })).toBeTruthy();
  });

  it("checks limits, model, duplicate definitions and chain length", () => {
    for (const [daily_requests, timeout_ms, max_tokens, length, valid] of [
      [1, 100, 1, 1, true], [1000000, 120000, 8192, 8, true],
      [0, 100, 1, 1, false], [1000001, 100, 1, 1, false],
      [1, 99, 1, 1, false], [1, 120001, 1, 1, false],
      [1, 100, 0, 1, false], [1, 100, 8193, 1, false],
      [1, 100, 1, 0, false], [1, 100, 1, 9, false], [1.5, 100, 1, 1, false],
    ] as const) {
      const providers = [{ ...provider, daily_requests }];
      const routes = [{ ...route, timeout_ms, max_tokens, chain: Array(length).fill(step) }];
      expect(policyError({ providers, routes }) === null).toBe(valid);
    }
    for (const [daily_jobs, valid] of [[0, true], [1000000, true], [-1, false], [1000001, false], [0.5, false]] as const) {
      expect(policyError({ ...policy, providers: [{ ...provider, daily_jobs }] }) === null).toBe(valid);
    }
    expect(policyError({ ...policy, providers: [provider, provider] })).toBeTruthy();
    expect(policyError({ ...policy, routes: [route, route] })).toBeTruthy();
    expect(policyError({ ...policy, routes: [{ ...route, chain: [{ ...step, model: " " }] }] })).toBeTruthy();
  });
});
