"""Sample the local Docker installation on Linux with cgroup v2."""

import csv
import http.client
import json
import os
import socket
import subprocess
import sys
import time
from pathlib import Path
from urllib.parse import urlencode

TARGET = 2_500_000_000
REQUIRED = {"idle", "import", "restore", "catchup", "restored"}
RESTORE = {"restore", "catchup", "restored"}
SOCKET = os.environ.get("DOCKER_SOCKET", "/var/run/docker.sock")


def docker(*args):
    return subprocess.check_output(
        ["docker", "-H", f"unix://{SOCKET}", *args], text=True, timeout=20
    ).strip()


def inspect(path, label=None):
    # Avoid spawning a Docker CLI for each PID and list on every tick.
    if label:
        path += "?" + urlencode({"filters": json.dumps({"label": [label]})})
    client = http.client.HTTPConnection("localhost")
    try:
        client.sock = socket.socket(socket.AF_UNIX)
        client.sock.settimeout(10)
        client.sock.connect(SOCKET)
        client.request("GET", path)
        response = client.getresponse()
        if response.status == 404 and path.startswith("/containers/"):
            return None
        if response.status != 200:
            raise OSError(f"Docker {path} — HTTP {response.status}")
        return json.load(response)
    finally:
        client.close()


def volume_bytes(label):
    volumes = inspect("/volumes", label)["Volumes"]
    if not volumes:
        raise ValueError("Нет томов установки")
    # Docker's data directory normally requires root on the host.
    mounts = []
    paths = []
    for n, volume in enumerate(volumes):
        paths.append(f"/v{n}")
        mounts.extend(["--mount", f"type=volume,src={volume['Name']},dst=/v{n},ro,volume-nocopy"])
    sizes = docker(
        "run",
        "--pull=never",
        "--rm",
        "--network=none",
        "--read-only",
        *mounts,
        "python:3.12-slim",
        "du",
        "-scB1",
        *paths,
    )
    return int(sizes.splitlines()[-1].split()[0])


def counters(path):
    return {key: int(value) for key, value in map(str.split, path.read_text().splitlines())}


def sample(label, previous):
    containers = inspect("/containers/json", label)
    if not containers:
        return None
    active = memory = cpu = oom = kills = 0
    initial = not previous
    for container in containers:
        cid = container["Id"]
        # A short-lived backup or manifest helper can exit between list and inspect.
        path = f"/containers/{cid}/json"
        info = inspect(path)
        if not info or not (pid := info["State"]["Pid"]):
            continue
        try:
            group = Path(f"/proc/{pid}/cgroup").read_text().strip().removeprefix("0::/")
            if cid not in group:
                raise ValueError(f"Недоступна локальная cgroup v2 для {cid[:12]}")
            root = Path("/sys/fs/cgroup") / group
            current = int((root / "memory.current").read_text())
            inactive = counters(root / "memory.stat")["inactive_file"]
            events = counters(root / "memory.events")
            usage = counters(root / "cpu.stat")["usage_usec"]
        except (FileNotFoundError, ProcessLookupError, ValueError):
            # Docker may still report the pid of a process that has just been killed.
            state = inspect(path)
            if (
                state
                and state["State"]["Pid"] == pid
                and state["State"].get("Running")
                and Path(f"/proc/{pid}").exists()
            ):
                raise
            continue
        active += 1
        memory += max(0, current - inactive)
        oom += events["oom"]
        kills += events["oom_kill"]
        last = previous.get((cid, pid), usage if initial else 0)
        cpu += usage - last
        previous[cid, pid] = usage
    return (active, memory, cpu / 1e6, oom, kills) if active else None


def measure(source, restored, out):
    errors = []
    phases = {}
    previous = {}
    report = dict(
        target_bytes=TARGET,
        peak_memory_bytes=0,
        peak_volume_bytes=0,
        cpu_seconds=0,
        oom=0,
        oom_kill=0,
        phases=phases,
        errors=errors,
    )
    report["restore_empty_ticks"] = 0
    start = time.time_ns()
    origin = deadline = time.monotonic()
    try:
        with (out / "samples.csv").open("w", newline="") as stream:
            writer = csv.writer(stream, lineterminator="\n")
            writer.writerow(
                [
                    "elapsed_s",
                    "phase",
                    "containers",
                    "memory_bytes",
                    "cpu_seconds",
                    "oom",
                    "oom_kill",
                    "volume_bytes",
                ]
            )
            while not (out / "stop").exists():
                phase = (out / "phase").read_text().strip()
                if phase not in REQUIRED | {"registration", "chat", "snapshot"}:
                    raise ValueError(f"Неизвестная фаза {phase!r}")
                install = restored if phase in RESTORE else source
                label = f"alterme.install={install}"
                now = time.monotonic()
                if now - deadline >= 1:
                    errors.append(f"{phase} — пропущен секундный замер")
                    deadline = now
                row = sample(label, previous)
                if row:
                    _, memory, cpu, oom, kills = row
                    disk = volume_bytes(label)
                    writer.writerow([round(now - origin, 3), phase, *row, disk])
                    stream.flush()
                    stats = phases.setdefault(
                        phase,
                        dict(
                            samples=0,
                            peak_memory_bytes=0,
                            peak_volume_bytes=0,
                            cpu_seconds=0,
                            oom=0,
                            oom_kill=0,
                        ),
                    )
                    stats["samples"] += 1
                    for target in (stats, report):
                        target["peak_memory_bytes"] = max(target["peak_memory_bytes"], memory)
                        target["peak_volume_bytes"] = max(target["peak_volume_bytes"], disk)
                        target["cpu_seconds"] += cpu
                        target["oom"] = max(target["oom"], oom)
                        target["oom_kill"] = max(target["oom_kill"], kills)
                elif phase == "restore":
                    # The target has no containers while the old installation is removed.
                    report["restore_empty_ticks"] += 1
                else:
                    errors.append(f"{phase} — нет работающих контейнеров")
                deadline += 1
                time.sleep(max(0, deadline - time.monotonic()))
        # Also catch OOM events from helpers that exited between samples.
        report["docker_oom_events"] = sum(
            len(
                docker(
                    "events",
                    "--since",
                    f"{start // 10**9}.{start % 10**9:09}",
                    "--until",
                    str(time.time()),
                    "--filter",
                    "event=oom",
                    "--filter",
                    f"label=alterme.install={name}",
                    "--format",
                    "{{json .}}",
                ).splitlines()
            )
            for name in (source, restored)
        )
    except (
        OSError,
        ValueError,
        KeyError,
        IndexError,
        subprocess.SubprocessError,
        http.client.HTTPException,
    ) as exc:
        errors.append(str(exc))
    for phase in sorted(REQUIRED - phases.keys()):
        errors.append(f"{phase} — нет замеров")
    if report["oom"] or report["oom_kill"] or report.get("docker_oom_events"):
        errors.append("Обнаружена нехватка памяти")
    report["valid"] = not errors
    report["within_target"] = report["peak_memory_bytes"] <= TARGET if not errors else None
    result = json.dumps(report, ensure_ascii=False, indent=2)
    (out / "summary.json").write_text(result + "\n")
    print(result)
    return int(bool(errors))


if __name__ == "__main__":
    sys.exit(measure(sys.argv[1], sys.argv[2], Path(sys.argv[3])))
