export const minPasswordLength = 12;
export const maxPasswordLength = 256;

/** Length in characters, not UTF-16 units, as the core counts it. */
function length(s: string): number {
  return [...s].length;
}

function checkPassword(pw: string, what: string): string | null {
  if (length(pw) < minPasswordLength) return `${what} — не короче ${minPasswordLength} символов.`;
  if (length(pw) > maxPasswordLength) return `${what} — не длиннее ${maxPasswordLength} символов.`;
  return null;
}

export type SetupInput = {
  code: string;
  login: string;
  password: string;
  password2: string;
  snapshotPassword: string;
  snapshotPassword2: string;
};

const loginRe = /^[a-z0-9._-]{1,64}$/;

/** Checks the registration form; returns the first problem or null. */
export function validateSetup(f: SetupInput): string | null {
  if (f.code.replace(/[\s-]/g, "").length !== 16) return "Код — 16 знаков, как его напечатало ядро.";
  if (!loginRe.test(f.login.trim().toLowerCase()))
    return "Логин — от 1 до 64 знаков: латинские буквы, цифры, точка, дефис, подчёркивание.";
  const pw = checkPassword(f.password, "Пароль входа");
  if (pw) return pw;
  if (f.password !== f.password2) return "Пароли входа не совпадают.";
  const snap = checkPassword(f.snapshotPassword, "Пароль снимков");
  if (snap) return snap;
  if (f.snapshotPassword !== f.snapshotPassword2) return "Пароли снимков не совпадают.";
  if (f.snapshotPassword === f.password) return "Пароль снимков должен отличаться от пароля входа.";
  return null;
}

export type PasswordChangeInput = { current: string; next: string; next2: string };

/** Checks the password change form; returns the first problem or null. */
export function validatePasswordChange(f: PasswordChangeInput): string | null {
  if (f.current === "") return "Введите текущий пароль.";
  const pw = checkPassword(f.next, "Новый пароль");
  if (pw) return pw;
  if (f.next !== f.next2) return "Новые пароли не совпадают.";
  return null;
}

export type SnapshotPasswordChangeInput = {
  currentPassword: string;
  newPassword: string;
  newPassword2: string;
};

/** Checks the snapshot password change form; returns the first problem or null. */
export function validateSnapshotPasswordChange(f: SnapshotPasswordChangeInput): string | null {
  if (f.currentPassword === "") return "Введите пароль входа.";
  const pw = checkPassword(f.newPassword, "Новый пароль снимков");
  if (pw) return pw;
  if (f.newPassword !== f.newPassword2) return "Новые пароли снимков не совпадают.";
  if (f.newPassword === f.currentPassword) return "Пароль снимков должен отличаться от пароля входа.";
  return null;
}
