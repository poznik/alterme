#!/usr/bin/env python3
"""Guard against publishing private data in this public repository.

Checks text against two rule sets:
  * built-in secret patterns (keys, tokens, private keys);
  * the owner's denylist (names, companies, domains). The denylist lives outside
    the repository because it contains the very words it protects.

Findings report file, line and rule number only, never the matched text: CI logs of
a public repository are public too.

Modes:
  --staged            files staged for commit, plus the commit identity (pre-commit hook)
  --message FILE      a commit message file (commit-msg hook)
  --all               every tracked file, every commit message and author (CI)
Denylist source, first found wins: $ALTERME_DENYLIST (content),
$ALTERME_DENYLIST_FILE (path), ~/.config/alterme/denylist.txt.

Commit identities must be GitHub noreply addresses, or addresses from the owner's
allow list: the GitHub merge button signs with the account's primary address. The
allow list, one address per line, also lives outside the repository, first found
wins: $ALTERME_ALLOWED_EMAILS (content), $ALTERME_ALLOWED_EMAILS_FILE (path),
~/.config/alterme/allowed-emails.txt.

A Co-authored-by trailer of a commit message counts as a commit identity: with a
noreply or allowed address, the denylist does not apply to that line. The GitHub
merge button writes the author's name there, the name the author field of every
commit carries anyway.
"""
import argparse
import os
import re
import subprocess
import sys
from pathlib import Path

SECRET_RULES = [
    ("private key", r"-----BEGIN [A-Z ]*PRIVATE KEY-----"),
    ("aws access key", r"\bAKIA[0-9A-Z]{16}\b"),
    ("github token", r"\bgh[pousr]_[A-Za-z0-9]{36,}\b"),
    ("openai/anthropic/deepseek key", r"\bsk-(?:ant-)?[A-Za-z0-9_-]{20,}"),
    ("slack token", r"\bxox[baprs]-[A-Za-z0-9-]{10,}"),
    ("telegram bot token", r"\b\d{8,10}:[A-Za-z0-9_-]{35}\b"),
    ("google api key", r"\bAIza[0-9A-Za-z_-]{35}\b"),
    ("password assignment", r"(?i)\b(?:password|passwd|pwd)\s*[:=]\s*['\"][^'\"\s]{6,}['\"]"),
]
TRAILER = re.compile(r"^\s*co-authored-by:[^<]*<([^<>\s]+)>\s*$", re.I)
NOREPLY = re.compile(r"(@users\.noreply\.github\.com|^noreply@github\.com)$", re.I)
SELF = "tools/check_private.py"  # contains secret patterns by design
EXCEPTIONS = Path(__file__).with_name("identity-exceptions.txt")


def git(*args: str) -> bytes:
    return subprocess.run(["git", *args], check=True, capture_output=True).stdout


def load_denylist() -> list[re.Pattern] | None:
    text = os.environ.get("ALTERME_DENYLIST")
    if not text:
        path = os.environ.get("ALTERME_DENYLIST_FILE") or Path.home() / ".config/alterme/denylist.txt"
        path = Path(path)
        if not path.is_file():
            return None
        text = path.read_text(encoding="utf-8")
    rules, broken = [], []
    for line in text.splitlines():
        line = line.strip()
        if line and not line.startswith("#"):
            try:
                rules.append(re.compile(line, re.I))
            except re.error:
                broken.append(len(rules) + len(broken) + 1)
    if broken:
        # Never print the rule itself: it is personal data.
        sys.exit(f"Стоп-список: правила {broken} не компилируются. Проверьте кодировку UTF-8.")
    if "�" in text or re.search(r"\?{2,}", text):
        sys.exit("Стоп-список похож на испорченный кодировкой: вместо букв знаки вопроса.")
    return rules


def load_allowed_emails() -> set[str]:
    text = os.environ.get("ALTERME_ALLOWED_EMAILS")
    if not text:
        path = os.environ.get("ALTERME_ALLOWED_EMAILS_FILE") or Path.home() / ".config/alterme/allowed-emails.txt"
        path = Path(path)
        if not path.is_file():
            return set()
        text = path.read_text(encoding="utf-8")
    lines = (line.split("#", 1)[0].strip().lower() for line in text.splitlines())
    return {line for line in lines if line}


def identity_ok(email: str, allowed: set[str]) -> bool:
    return bool(NOREPLY.search(email)) or email.strip().lower() in allowed


def identity_exceptions() -> set[str]:
    if not EXCEPTIONS.is_file():
        return set()
    lines = (line.split("#", 1)[0].strip() for line in EXCEPTIONS.read_text(encoding="utf-8").splitlines())
    return {line.lower() for line in lines if line}


def accepted_trailer(line: str, allowed: set[str]) -> bool:
    """A Co-authored-by line whose address passes as a commit identity."""
    m = TRAILER.match(line)
    return bool(m) and identity_ok(m.group(1), allowed)


def scan(name: str, data: bytes, deny: list[re.Pattern], trailers: set[str] | None = None) -> list[str]:
    """Findings in data. trailers, for commit messages: the allowed addresses
    whose Co-authored-by lines skip the denylist."""
    if b"\0" in data[:8192]:
        return []  # binary
    text = data.decode("utf-8", errors="replace")
    found = []
    for no, line in enumerate(text.splitlines(), 1):
        if name != SELF:
            for rule, pattern in SECRET_RULES:
                if re.search(pattern, line):
                    found.append(f"{name}:{no}: секрет ({rule})")
        if trailers is not None and accepted_trailer(line, trailers):
            continue
        for i, rx in enumerate(deny, 1):
            if rx.search(line):
                found.append(f"{name}:{no}: стоп-список, правило {i}")
    return found


def main() -> int:
    sys.stderr.reconfigure(encoding="utf-8", errors="replace")
    ap = argparse.ArgumentParser()
    mode = ap.add_mutually_exclusive_group(required=True)
    mode.add_argument("--staged", action="store_true")
    mode.add_argument("--message")
    mode.add_argument("--all", action="store_true")
    ap.add_argument("--require-denylist", action="store_true")
    a = ap.parse_args()

    deny = load_denylist()
    if deny is None:
        if a.require_denylist:
            print("Нет стоп-списка: задайте ALTERME_DENYLIST_FILE или создайте "
                  "~/.config/alterme/denylist.txt (см. AGENTS.md).", file=sys.stderr)
            return 1
        print("Предупреждение: стоп-список не задан, проверяются только секреты.", file=sys.stderr)
        deny = []

    allowed_emails = load_allowed_emails()
    found: list[str] = []
    if a.message:
        found += scan("сообщение коммита", Path(a.message).read_bytes(), deny, allowed_emails)
    elif a.staged:
        email = git("config", "user.email").decode().strip()
        if not identity_ok(email, allowed_emails):
            found.append("user.email: нужен адрес …@users.noreply.github.com или разрешённый (см. AGENTS.md)")
        names = git("diff", "--cached", "--name-only", "--diff-filter=ACMR", "-z").decode().split("\0")
        for name in filter(None, names):
            found += scan(name, name.encode(), deny)
            found += scan(name, git("show", f":{name}"), deny)
    else:
        for name in filter(None, git("ls-files", "-z").decode().split("\0")):
            found += scan(name, name.encode(), deny)
            found += scan(name, Path(name).read_bytes(), deny)
        allowed = identity_exceptions()
        log = git("log", "--format=%H%x00%ae%x00%ce%x00%B%x01").decode("utf-8", errors="replace")
        for entry in filter(None, (e.strip() for e in log.split("\x01"))):
            sha, author, committer, body = entry.split("\0", 3)
            for email in {author, committer}:
                if sha.lower() not in allowed and not identity_ok(email, allowed_emails):
                    found.append(f"коммит {sha[:10]}: адрес автора или коммитера не noreply и не разрешён")
            found += scan(f"коммит {sha[:10]}", body.encode(), deny, allowed_emails)

    for line in found:
        print(line, file=sys.stderr)
    if found:
        print(f"Найдено: {len(found)}. Публикация остановлена.", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
