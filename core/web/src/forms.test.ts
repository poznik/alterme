import { describe, expect, it } from "vitest";
import {
  validatePasswordChange,
  validateSetup,
  validateSnapshotPasswordChange,
  type SetupInput,
} from "./forms";

const good: SetupInput = {
  code: "abcd-efgh-jkmn-pqrs",
  login: "alice",
  password: "correct horse battery staple",
  password2: "correct horse battery staple",
  snapshotPassword: "another long passphrase here",
  snapshotPassword2: "another long passphrase here",
};

describe("validateSetup", () => {
  it("accepts a good form", () => {
    expect(validateSetup(good)).toBeNull();
    expect(validateSetup({ ...good, code: "ABCDEFGHJKMNPQRS", login: " Alice " })).toBeNull();
  });

  it("wants the whole code", () => {
    expect(validateSetup({ ...good, code: "" })).toMatch(/Код/);
    expect(validateSetup({ ...good, code: "abcd-efgh" })).toMatch(/Код/);
  });

  it("checks the login", () => {
    expect(validateSetup({ ...good, login: "" })).toMatch(/Логин/);
    expect(validateSetup({ ...good, login: "Алиса" })).toMatch(/Логин/);
  });

  it("checks password length in characters", () => {
    expect(validateSetup({ ...good, password: "short", password2: "short" })).toMatch(/Пароль входа/);
    // Twelve characters of two UTF-16 units each are still twelve characters.
    const emoji = "🔑".repeat(12);
    expect(validateSetup({ ...good, password: emoji, password2: emoji })).toBeNull();
    expect(validateSetup({ ...good, snapshotPassword: "short", snapshotPassword2: "short" })).toMatch(
      /Пароль снимков/,
    );
  });

  it("checks repeats", () => {
    expect(validateSetup({ ...good, password2: "something else entirely" })).toMatch(/не совпадают/);
    expect(validateSetup({ ...good, snapshotPassword2: "something else entirely" })).toMatch(/не совпадают/);
  });

  it("wants different passwords", () => {
    expect(
      validateSetup({ ...good, snapshotPassword: good.password, snapshotPassword2: good.password }),
    ).toMatch(/отличаться/);
  });
});

describe("validatePasswordChange", () => {
  it("checks the form", () => {
    const next = "a brand new passphrase";
    expect(validatePasswordChange({ current: "old one", next, next2: next })).toBeNull();
    expect(validatePasswordChange({ current: "", next, next2: next })).toMatch(/текущий/);
    expect(validatePasswordChange({ current: "x", next: "short", next2: "short" })).toMatch(/Новый пароль/);
    expect(validatePasswordChange({ current: "x", next, next2: next + "!" })).toMatch(/не совпадают/);
  });
});

describe("validateSnapshotPasswordChange", () => {
  it("checks current password, length, repeat and difference from login password", () => {
    const next = "a distinct snapshot passphrase";
    expect(validateSnapshotPasswordChange({ currentPassword: "login-pw", newPassword: next, newPassword2: next })).toBeNull();
    expect(validateSnapshotPasswordChange({ currentPassword: "", newPassword: next, newPassword2: next })).toMatch(/входа/);
    expect(
      validateSnapshotPasswordChange({ currentPassword: "login-pw", newPassword: "short", newPassword2: "short" }),
    ).toMatch(/снимков/);
    expect(
      validateSnapshotPasswordChange({ currentPassword: "login-pw", newPassword: next, newPassword2: next + "!" }),
    ).toMatch(/не совпадают/);
    expect(
      validateSnapshotPasswordChange({ currentPassword: next, newPassword: next, newPassword2: next }),
    ).toMatch(/отличаться/);
  });
});
