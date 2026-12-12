#!/usr/bin/env python3
"""Copperforge admin console: manage the Docker install of this checkout.

  scripts/manage.py                    full-screen console: live status and every action below
  scripts/manage.py status             print the status once
  scripts/manage.py start              enable: docker compose up -d, then wait until it answers
  scripts/manage.py stop               disable: docker compose stop (stays down across reboots)
  scripts/manage.py restart            restart Copperforge and wait until it answers
  scripts/manage.py rebuild            build the image from this checkout and start it (docker/up.sh)
  scripts/manage.py logs [SERVICE]     follow the logs (Ctrl-C stops following)
  scripts/manage.py check              fetch and list new commits on the upstream branch
  scripts/manage.py update             fast-forward to the upstream branch and rebuild
  scripts/manage.py export [PATH]      save an encrypted instance export (default ~/copperforge-backups/)
  scripts/manage.py import FILE        stage an export: replaces ALL data, then Copperforge restarts
  scripts/manage.py reset              delete the container and its data volume (docker/reset.sh)
  scripts/manage.py config             edit docker/.env in $VISUAL / $EDITOR
  scripts/manage.py updater on|off|install|logs   the host updater service (docker/updater.py)
  scripts/manage.py review [ARGS]      the design review, where the checkout has that development tool

Options (before the command): --dry-run prints the commands and requests
instead of running them; --yes answers yes to the y/N questions (typed
confirmations and passwords are still asked); --url sets Copperforge's
address (default: from the container, else http://127.0.0.1:8080);
--user names the administrator to sign in as for export and import
(default admin).

Export and import use the app's own instance export (Settings > Backup):
always encrypted with a passphrase, and an import is staged
and applied at the next start. Passwords and passphrases are only read
from the terminal, never from arguments, files or docker/.env. Updates
run the same fixed commands as docker/updater.py (fetch, merge --ff-only
to the commit shown, rebuild): never a reset or a push.

Needs python3 (stdlib only), git and docker compose.
"""

from __future__ import annotations

import argparse
import getpass
import http.client
import json
import os
import pathlib
import re
import secrets
import shlex
import shutil
import signal
import subprocess
import sys
import textwrap
import threading
import time
import urllib.parse
from dataclasses import dataclass, field
from datetime import datetime

try:
    import readline  # noqa: F401  line editing for input() (the import file path)
except ImportError:
    pass

REPO = pathlib.Path(__file__).resolve().parent.parent
DOCKER_DIR = REPO / "docker"
COMPOSE_FILE = DOCKER_DIR / "compose.yaml"
ENV_FILE = DOCKER_DIR / ".env"
ENV_EXAMPLE = DOCKER_DIR / ".env.example"
UP_SH = DOCKER_DIR / "up.sh"
RESET_SH = DOCKER_DIR / "reset.sh"
UPDATER = DOCKER_DIR / "updater.py"
REVIEW = REPO / "scripts" / "design_review" / "review.py"
UNIT = "copperforge-updater"
UNIT_FILE = pathlib.Path.home() / ".config" / "systemd" / "user" / f"{UNIT}.service"
SERVICE = "agentflow"  # the compose service name (legacy, kept on purpose)
IMAGE = "agentflow:latest"
EXPORT_DIR = pathlib.Path.home() / "copperforge-backups"
MIN_PASSPHRASE = 12  # backup.MinPassphrase
CHUNK = 1 << 20


class Failed(Exception):
    """An action stopped; the message says why and what is left as it was."""


class Canceled(Exception):
    """The administrator answered no."""


# Commands


def compose(*args: str) -> list[str]:
    return ["docker", "compose", "-f", str(COMPOSE_FILE), *args]


def capture(argv: list[str], timeout: float = 20) -> tuple[int, str, str]:
    """Runs a read-only command and returns (code, stdout, stderr)."""
    try:
        r = subprocess.run(argv, capture_output=True, text=True, timeout=timeout, cwd=str(REPO),
                           stdin=subprocess.DEVNULL)
        return r.returncode, r.stdout, r.stderr
    except FileNotFoundError:
        return 127, "", f"{argv[0]}: not found"
    except subprocess.TimeoutExpired:
        return 124, "", f"{argv[0]}: no answer within {timeout:.0f}s"


def git(*args: str) -> tuple[int, str]:
    # --no-optional-locks: the status poller must never hold index.lock
    # while an update merges.
    code, out, _ = capture(["git", "--no-optional-locks", "-C", str(REPO), *args])
    return code, out.rstrip()  # keep leading spaces: porcelain status starts with them


def shown(argv: list[str]) -> str:
    """A command as printed: paths inside the checkout relative to it."""
    root = str(REPO) + os.sep
    return shlex.join(a[len(root):] if a.startswith(root) else a for a in argv)


def env_value(key: str) -> str:
    """One setting from the environment or docker/.env. Only the named key
    is kept: the file holds secrets, which must never be printed."""
    if os.environ.get(key):
        return os.environ[key]
    try:
        lines = ENV_FILE.read_text().splitlines()
    except OSError:
        return ""
    for line in lines:
        k, sep, v = line.strip().partition("=")
        if sep and k.strip() == key:
            v = v.strip()
            if len(v) >= 2 and v[0] == v[-1] and v[0] in "'\"":
                v = v[1:-1]
            return v.replace("$$", "$")
    return ""


# Status


@dataclass
class Container:
    id: str = ""
    state: str = ""  # running, exited, restarting, ... ("" = not created)
    health: str = ""  # healthy, unhealthy, starting, "" (no health check)
    network_mode: str = ""
    image_id: str = ""
    started_at: str = ""


def container() -> Container:
    """The Copperforge container, read with fixed inspect templates (never
    its environment, which holds the secrets)."""
    code, out, _ = capture(compose("ps", "-aq", SERVICE))
    cid = out.strip().splitlines()[0] if code == 0 and out.strip() else ""
    if not cid:
        return Container()
    fmt = ("{{.State.Status}}|{{if .State.Health}}{{.State.Health.Status}}{{end}}|"
           "{{.HostConfig.NetworkMode}}|{{.Image}}|{{.State.StartedAt}}")
    code, out, _ = capture(["docker", "inspect", "-f", fmt, cid])
    if code != 0:
        return Container(id=cid)
    state, health, mode, image, started = (out.strip().split("|") + [""] * 5)[:5]
    return Container(cid, state, health, mode, image, started)


def find_url(override: str = "", c: Container | None = None) -> str:
    if override or os.environ.get("COPPERFORGE_URL"):
        return (override or os.environ["COPPERFORGE_URL"]).rstrip("/")
    c = c if c is not None else container()
    if c.network_mode == "host":
        return "http://127.0.0.1:8080"  # compose.yaml sets AGENTFLOW_ADDR=:8080
    if c.state == "running":
        code, out, _ = capture(compose("port", SERVICE, "8080"))
        if code == 0 and out.strip():
            host, _, port = out.strip().splitlines()[0].rpartition(":")
            if host in ("", "0.0.0.0", "::", "[::]"):
                host = "127.0.0.1"
            return f"http://{host}:{port}"
    return f"http://127.0.0.1:{env_value('AGENTFLOW_PORT') or '8080'}"


def probe(url: str, timeout: float = 3) -> str:
    """"ok" when /healthz answers 200, else what went wrong."""
    try:
        status, _, _ = AppClient(url, timeout=timeout).request("GET", "/healthz")
    except (OSError, http.client.HTTPException):
        return "unreachable"
    return "ok" if status == 200 else f"HTTP {status}"


def parse_time(value: str) -> datetime | None:
    # Docker writes nanoseconds; fromisoformat wants at most microseconds.
    value = re.sub(r"(\.\d{6})\d+", r"\1", value.strip()).replace("Z", "+00:00")
    try:
        return datetime.fromisoformat(value)
    except ValueError:
        return None


def ago(seconds: float) -> str:
    seconds = max(0, int(seconds))
    for unit, size in (("d", 86400), ("h", 3600), ("m", 60)):
        if seconds >= size:
            return f"{seconds // size}{unit} ago"
    return f"{seconds}s ago"


def size_text(n: float) -> str:
    for unit in ("B", "KiB", "MiB", "GiB"):
        if n < 1024 or unit == "GiB":
            return f"{n:.0f} {unit}" if unit == "B" else f"{n:.1f} {unit}"
        n /= 1024
    return f"{n:.1f} GiB"


@dataclass
class Status:
    services: list[dict] = field(default_factory=list)
    docker_error: str = ""
    env_missing: bool = False
    url: str = ""
    health: str = ""
    image_age: str = ""
    stale_image: bool = False
    branch: str = ""
    head: str = ""
    upstream: str = ""
    ahead: int = 0
    behind: int = 0
    dirty: int = 0
    fetched: str = ""
    git_error: str = ""
    updater: str = ""
    updater_on: bool = False
    taken: float = 0.0


def compose_services() -> tuple[list[dict], str]:
    code, out, err = capture(compose("ps", "-a", "--format", "json"))
    if code != 0:
        return [], (err.strip().splitlines() or [f"docker compose exited with {code}"])[-1]
    out = out.strip()
    try:
        rows = json.loads(out) if out.startswith("[") else [json.loads(x) for x in out.splitlines() if x.strip()]
    except ValueError:
        return [], "cannot read docker compose ps output"
    return [{"service": r.get("Service", ""), "state": r.get("State", ""), "health": r.get("Health", ""),
             "status": re.sub(r"\s*\((?:healthy|unhealthy|health: starting)\)", "", r.get("Status", ""))}
            for r in rows], ""


def collect(url_override: str = "") -> Status:
    s = Status(taken=time.time(), env_missing=not ENV_FILE.exists())
    s.services, s.docker_error = compose_services()
    c = container()
    s.url = find_url(url_override, c)
    s.health = probe(s.url)
    code, out, _ = capture(["docker", "image", "inspect", "-f", "{{.Id}}|{{.Created}}", IMAGE])
    if code == 0 and "|" in out:
        image_id, created = out.strip().split("|", 1)
        if t := parse_time(created):
            s.image_age = ago(time.time() - t.timestamp())
        s.stale_image = bool(c.image_id) and c.image_id != image_id

    code, s.branch = git("rev-parse", "--abbrev-ref", "HEAD")
    if code != 0:
        s.git_error = "not a git checkout"
    else:
        _, s.head = git("rev-parse", "--short", "HEAD")
        code, s.upstream = git("rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}")
        if code != 0:
            s.upstream = ""
        else:
            code, counts = git("rev-list", "--left-right", "--count", "HEAD...@{u}")
            if code == 0 and len(counts.split()) == 2:
                s.ahead, s.behind = (int(x) for x in counts.split())
        _, porcelain = git("status", "--porcelain", "--untracked-files=no")
        s.dirty = len([x for x in porcelain.splitlines() if x.strip()])
        code, fetch_head = git("rev-parse", "--git-path", "FETCH_HEAD")
        if code == 0:
            try:
                s.fetched = ago(time.time() - (REPO / fetch_head).stat().st_mtime)
            except OSError:
                s.fetched = "never"

    if not shutil.which("systemctl"):
        s.updater = "systemctl not found"
    else:
        _, active, _ = capture(["systemctl", "--user", "is-active", UNIT])
        _, enabled, _ = capture(["systemctl", "--user", "is-enabled", UNIT])
        active, enabled = active.strip() or "unknown", enabled.strip() or "unknown"
        s.updater_on = active == "active"
        s.updater = "not installed" if not UNIT_FILE.exists() and active != "active" else f"{active}, {enabled}"
    return s


SERVICE_NAMES = {"agentflow": "Copperforge", "runner": "Runner"}


def status_lines(s: Status) -> list[tuple[str, list[tuple[str, str]]]]:
    """The status as (label, [(text, tone)]) rows; tone is ok, warn, bad,
    dim or "" (plain), for the console's colours."""
    rows: list[tuple[str, list[tuple[str, str]]]] = []
    if s.docker_error:
        rows.append(("Docker", [(s.docker_error, "bad")]))
    if s.env_missing:
        rows.append(("Config", [("docker/.env is missing: Edit configuration creates it from the example", "bad")]))
    services = {r["service"]: r for r in s.services}
    for name in ["agentflow", *sorted(n for n in services if n != "agentflow")]:
        r = services.get(name)
        label = SERVICE_NAMES.get(name, name)
        if not r:
            if not s.docker_error:
                rows.append((label, [("○ not created", "dim"), ("  (Start builds and starts it)", "dim")]))
            continue
        state, health = r["state"], r["health"]
        tone = "ok" if state == "running" and health in ("", "healthy") else \
            "warn" if state in ("running", "restarting") and health in ("starting", "") else "bad"
        text = f"● {state}" + (f", {health}" if health else "")
        rows.append((label, [(text, tone), (f"  {r['status']}", "dim")]))
    rows.append(("Web", [(s.url + "  ", ""), ("/healthz ok", "ok") if s.health == "ok" else (f"/healthz {s.health}", "bad")]))
    if s.image_age:
        img = [(f"{IMAGE} built {s.image_age}", "")]
        if s.stale_image:
            img.append(("  · the container runs an older image: Start switches to it", "warn"))
        rows.append(("Image", img))
    if s.git_error:
        rows.append(("Checkout", [(s.git_error, "bad")]))
    else:
        co = [(f"{s.branch} @ {s.head}", "")]
        if not s.upstream:
            co.append(("  · no upstream branch", "warn"))
        else:
            if s.behind:
                co.append((f"  · {s.behind} new commit(s) on {s.upstream}", "warn"))
            else:
                co.append((f"  · up to date with {s.upstream}", "ok"))
            if s.ahead:
                co.append((f", {s.ahead} local commit(s) not on it", "warn"))
            co.append((f"  (fetched {s.fetched})", "dim"))
        if s.dirty:
            co.append((f"  · {s.dirty} modified file(s)", "dim"))
        rows.append(("Checkout", co))
    rows.append(("Updater", [(f"{UNIT}: {s.updater}", "ok" if s.updater_on else "dim")]))
    return rows


# Talking to Copperforge


def page_error(body: bytes | str) -> str:
    """The message of an error page or form, as plain text."""
    text = body.decode("utf-8", "replace") if isinstance(body, bytes) else body
    for pat in (r'class="[^"]*\b(?:error|errors|flash-error|flash-bad)\b[^"]*"[^>]*>(.*?)</(?:p|div|span|li)',
                r"<main[^>]*>(.*?)</main>"):
        if m := re.search(pat, text, re.S):
            text = m.group(1)
            break
    text = re.sub(r"<[^>]+>", " ", text)
    for a, b in (("&#39;", "'"), ("&#34;", '"'), ("&quot;", '"'), ("&lt;", "<"), ("&gt;", ">"), ("&amp;", "&")):
        text = text.replace(a, b)
    return re.sub(r"\s+", " ", text).strip()[:400]


class AppClient:
    """A session with Copperforge over HTTP: cookies, the CSRF token the app
    puts on <body hx-headers>, and streamed export and import."""

    def __init__(self, url: str, timeout: float = 30) -> None:
        u = urllib.parse.urlsplit(url)
        if u.scheme not in ("http", "https") or not u.hostname:
            raise Failed(f"not an http(s) URL: {url}")
        self.https = u.scheme == "https"
        self.host = u.hostname
        self.port = u.port or (443 if self.https else 80)
        self.timeout = timeout
        self.cookies: dict[str, str] = {}
        self.csrf = ""

    def _conn(self, timeout: float | None = None) -> http.client.HTTPConnection:
        cls = http.client.HTTPSConnection if self.https else http.client.HTTPConnection
        return cls(self.host, self.port, timeout=timeout or self.timeout)

    def _headers(self, extra: dict[str, str] | None = None) -> dict[str, str]:
        h = {}
        if self.cookies:
            h["Cookie"] = "; ".join(f"{k}={v}" for k, v in self.cookies.items())
        if self.csrf:
            h["X-CSRF-Token"] = self.csrf
        h.update(extra or {})
        return h

    def _keep(self, resp: http.client.HTTPResponse) -> None:
        for raw in resp.headers.get_all("Set-Cookie") or []:
            first, *attrs = raw.split(";")
            name, _, value = first.strip().partition("=")
            gone = value == "" or any(a.strip().lower().startswith(("max-age=0", "max-age=-")) for a in attrs)
            if gone:
                self.cookies.pop(name, None)
            else:
                self.cookies[name] = value

    def request(self, method: str, path: str, body: bytes | None = None,
                headers: dict[str, str] | None = None) -> tuple[int, http.client.HTTPMessage, bytes]:
        conn = self._conn()
        try:
            conn.request(method, path, body=body, headers=self._headers(headers))
            resp = conn.getresponse()
            data = resp.read()
            self._keep(resp)
            if m := re.search(rb'"X-CSRF-Token"\s*:\s*"([^"]+)"', data):
                self.csrf = m.group(1).decode()
            return resp.status, resp.headers, data
        finally:
            conn.close()

    def signed_in(self) -> bool:
        """Whether this session reaches Settings (also true when the
        instance runs with AGENTFLOW_AUTH_DISABLED)."""
        status, headers, _ = self.request("GET", "/settings")
        if status == 200:
            return True
        loc = headers.get("Location", "")
        if status in (302, 303) and loc.startswith("/login"):
            return False
        if status in (302, 303) and loc.startswith("/portal"):
            raise Failed("this account is not an administrator")
        raise Failed(f"GET /settings answered HTTP {status}")

    def login(self, user: str, password: str) -> None:
        body = urllib.parse.urlencode({"username": user, "password": password, "next": "/settings"}).encode()
        status, _, data = self.request("POST", "/login", body, {"Content-Type": "application/x-www-form-urlencoded"})
        if status != 303:
            raise Failed(page_error(data) or f"sign-in failed with HTTP {status}")
        if not self.signed_in():
            raise Failed("signed in, but the session does not reach Settings")

    def export(self, passphrase: str, dest: pathlib.Path, progress) -> tuple[pathlib.Path, int, str]:
        """Streams an export into dest (a directory: the server's file name).
        Returns the file, its size and the name Copperforge gave it."""
        conn = self._conn(timeout=600)  # the snapshot comes before the first byte
        try:
            body = urllib.parse.urlencode({"passphrase": passphrase, "passphrase2": passphrase}).encode()
            conn.request("POST", "/settings/backup/export", body=body,
                         headers=self._headers({"Content-Type": "application/x-www-form-urlencoded"}))
            resp = conn.getresponse()
            self._keep(resp)
            disposition = resp.getheader("Content-Disposition", "")
            if resp.status != 200 or "attachment" not in disposition:
                raise Failed("the export was refused: " + (page_error(resp.read()) or f"HTTP {resp.status}"))
            m = re.search(r'filename="([^"/\\]+)"', disposition)
            name = m.group(1) if m else "copperforge-export.tar.gz.enc"
            final = dest / name if dest.is_dir() else dest
            if final.exists():
                raise Failed(f"{final} already exists")
            part = final.with_name(final.name + ".part")
            fd = os.open(part, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
            n = 0
            try:
                with os.fdopen(fd, "wb") as f:
                    while chunk := resp.read(CHUNK):
                        f.write(chunk)
                        n += len(chunk)
                        progress(n, 0)
                    f.flush()
                    os.fsync(f.fileno())
            except BaseException:
                part.unlink(missing_ok=True)
                raise
            if n == 0:
                part.unlink(missing_ok=True)
                raise Failed("the export was empty")
            os.rename(part, final)
            return final, n, name
        finally:
            conn.close()

    def export_recorded(self, name: str, wait: float = 10) -> bool:
        """Whether Copperforge logged the export as complete. Once the
        download has started the server cannot report a failure any other
        way: a cut-off file looks like a whole one until it is imported."""
        needle = f"Exported the instance ({name})".encode()
        deadline = time.time() + wait
        while True:
            status, _, body = self.request("GET", "/activity")
            if status == 200 and needle in body:
                return True
            if time.time() >= deadline:
                return False
            time.sleep(0.5)

    def import_(self, path: pathlib.Path, passphrase: str, progress) -> str:
        """Uploads an export the way the Settings form does, streamed: the
        passphrase and confirm fields go before the file."""
        boundary = "----copperforge" + secrets.token_hex(12)
        name = re.sub(r'["\r\n\\]', "_", path.name)

        def part(field_name: str, value: str) -> bytes:
            return (f"--{boundary}\r\nContent-Disposition: form-data; name=\"{field_name}\"\r\n\r\n"
                    f"{value}\r\n").encode()

        head = part("passphrase", passphrase) + part("confirm", "yes") + (
            f"--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"{name}\"\r\n"
            "Content-Type: application/octet-stream\r\n\r\n").encode()
        tail = f"\r\n--{boundary}--\r\n".encode()
        size = path.stat().st_size
        conn = self._conn(timeout=600)
        try:
            conn.putrequest("POST", "/settings/backup/import")
            headers = self._headers({"Content-Type": f"multipart/form-data; boundary={boundary}",
                                     "Content-Length": str(len(head) + size + len(tail))})
            for k, v in headers.items():
                conn.putheader(k, v)
            conn.endheaders()
            sent = 0
            try:
                conn.send(head)
                with open(path, "rb") as f:
                    while chunk := f.read(CHUNK):
                        conn.send(chunk)
                        sent += len(chunk)
                        progress(sent, size)
                conn.send(tail)
            except OSError as e:
                # The server may have answered early (and closed); read it.
                try:
                    resp = conn.getresponse()
                    raise Failed(page_error(resp.read()) or f"HTTP {resp.status}") from e
                except (OSError, http.client.HTTPException):
                    raise Failed(f"the upload was cut off after {size_text(sent)}: {e}") from e
            resp = conn.getresponse()
            text = page_error(resp.read())
            if resp.status != 200:
                raise Failed(text or f"the import was refused with HTTP {resp.status}")
            return text
        finally:
            conn.close()


# Actions


class Console:
    """Questions and output of an action, on the plain terminal."""

    def __init__(self, dry_run: bool = False, yes: bool = False) -> None:
        self.dry_run, self.yes = dry_run, yes

    def say(self, msg: str = "") -> None:
        print(msg, flush=True)

    def step(self, msg: str) -> None:
        print(f"==> {msg}", flush=True)

    def wrap(self, msg: str) -> None:
        width = min(shutil.get_terminal_size((100, 20)).columns, 100) - 1
        print(textwrap.fill(msg, width), flush=True)

    def _tty(self) -> None:
        if not sys.stdin.isatty():
            raise Failed("this needs a terminal to answer questions")

    def confirm(self, question: str, default: bool = False) -> bool:
        if self.yes:
            print(f"{question} yes (--yes)")
            return True
        self._tty()
        answer = input(f"{question} [{'Y/n' if default else 'y/N'}] ").strip().lower()
        return default if not answer else answer in ("y", "yes")

    def typed(self, question: str, word: str) -> bool:
        """A confirmation --yes does not answer."""
        self._tty()
        return input(f'{question} Type "{word}" to continue: ').strip() == word

    def ask(self, question: str, default: str = "") -> str:
        self._tty()
        answer = input(f"{question}" + (f" [{default}]" if default else "") + ": ").strip()
        return answer or default

    def secret(self, prompt: str) -> str:
        self._tty()
        return getpass.getpass(prompt)

    def run(self, argv: list[str], cwd: pathlib.Path | None = None, env: dict | None = None) -> int:
        """Runs a command on the terminal. Ctrl-C reaches the command, not
        this script (a no-op handler, not SIG_IGN, which exec would keep)."""
        print(f"$ {shown(argv)}", flush=True)
        if self.dry_run:
            return 0
        previous = signal.signal(signal.SIGINT, lambda *_: None)
        try:
            return subprocess.run(argv, cwd=str(cwd or REPO), env=env).returncode
        except FileNotFoundError:
            raise Failed(f"{argv[0]} not found")
        finally:
            signal.signal(signal.SIGINT, previous)

    def must(self, argv: list[str], what: str, cwd: pathlib.Path | None = None) -> None:
        code = self.run(argv, cwd)
        if code != 0:
            raise Failed(f"{what} failed (exit status {code})")

    def progress(self, done: int, total: int) -> None:
        if sys.stdout.isatty():
            text = size_text(done) + (f" of {size_text(total)} ({done * 100 // total}%)" if total else "")
            print(f"\r    {text}   ", end="", flush=True)


class Admin:
    """Every action of the console; the command line and the full-screen
    console both call these."""

    def __init__(self, con: Console, url: str = "", user: str = "admin") -> None:
        self.con, self.url_override, self.user = con, url, user
        self.client: AppClient | None = None

    @property
    def url(self) -> str:
        return find_url(self.url_override)

    @property
    def local(self) -> bool:
        """Whether the address is this checkout's container (not --url)."""
        return not (self.url_override or os.environ.get("COPPERFORGE_URL"))

    # Service

    def need_env(self) -> None:
        if not ENV_FILE.exists():
            raise Failed("docker/.env is missing: create it with `config` (Edit configuration), then start again")

    def start(self) -> None:
        self.need_env()
        self.con.step("Starting Copperforge (builds the image only if there is none)")
        self.con.must(compose("up", "-d"), "docker compose up", DOCKER_DIR)
        self.wait_healthy()
        self.con.say("Enabled: the restart policy brings it back after reboots until it is stopped.")

    def stop(self) -> None:
        self.con.wrap("Stopping pauses runs in progress (they resume at the next start); a deployment "
                      "in progress fails. Copperforge then stays down, also across reboots, until it is started.")
        if not self.con.confirm("Stop Copperforge?"):
            raise Canceled
        self.con.must(compose("stop"), "docker compose stop", DOCKER_DIR)
        self.con.say("Stopped.")

    def restart(self) -> None:
        self.need_env()
        if not self.con.confirm("Restart Copperforge? Runs in progress resume after the restart."):
            raise Canceled
        self.con.must(compose("restart", SERVICE), "docker compose restart", DOCKER_DIR)
        self.wait_healthy()

    def rebuild(self) -> None:
        self.con.wrap("This builds the image from the checkout as it is now (the build runs the test suite), "
                      "then recreates the container: runs in progress resume after it.")
        if not self.con.confirm("Rebuild and restart Copperforge?"):
            raise Canceled
        self.con.must([str(UP_SH)], "docker/up.sh")

    def logs(self, service: str = SERVICE) -> None:
        self.con.say("Following the logs; Ctrl-C stops following (Copperforge keeps running).")
        self.con.run(compose("logs", "-f", "--tail", "200", service), DOCKER_DIR)

    def wait_healthy(self, timeout: float = 180) -> None:
        if self.con.dry_run:
            return
        url = self.url
        print(f"    waiting for {url}/healthz", end="", flush=True)
        deadline = time.time() + timeout
        while time.time() < deadline:
            c = container() if self.local else Container()
            if c.state in ("exited", "dead") or c.health == "unhealthy":
                print(flush=True)
                self.con.run(compose("logs", "--tail", "40", SERVICE), DOCKER_DIR)
                raise Failed(f"Copperforge is {c.health if c.health == 'unhealthy' else c.state}; "
                             "its last log lines are above")
            if probe(url) == "ok":
                print(" ok", flush=True)
                return
            print(".", end="", flush=True)
            time.sleep(2)
        print(flush=True)
        raise Failed(f"Copperforge did not answer within {timeout:.0f}s (check the logs)")

    def wait_restart(self, started_at: str, timeout: float = 180) -> None:
        """Waits for Copperforge to restart (it does after an import), then
        to answer: by the container's start time when it is this checkout's
        container, else by /healthz going away and coming back."""
        print("    waiting for the restart", end="", flush=True)
        deadline = time.time() + timeout
        while (container().started_at == started_at) if started_at else (probe(self.url) == "ok"):
            if time.time() > deadline:
                print(flush=True)
                raise Failed("Copperforge did not restart; restart it to apply the import")
            print(".", end="", flush=True)
            time.sleep(1)
        print(flush=True)
        try:
            self.wait_healthy(timeout)
        except Failed as e:
            if started_at:
                raise
            raise Failed(f"{e}. A native install does not come back by itself: start it again and it "
                         "applies the import") from e

    # Updates

    def fetch(self) -> dict:
        """Fetches the upstream branch and describes what an update would do."""
        code, upstream = git("rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}")
        if code != 0:
            raise Failed("the checked-out branch has no upstream branch")
        self.con.step(f"Fetching {upstream}")
        self.con.must(["git", "-C", str(REPO), "fetch", upstream.split("/", 1)[0]], "git fetch")
        _, target = git("rev-parse", "@{u}")
        _, behind = git("rev-list", "--count", "HEAD..@{u}")
        _, ahead = git("rev-list", "--count", "@{u}..HEAD")
        _, log = git("log", "--format=%h  %s", "-n", "30", "HEAD..@{u}")
        _, porcelain = git("status", "--porcelain", "--untracked-files=no")
        _, incoming = git("diff", "--name-only", "HEAD", "@{u}")
        dirty = [x[3:] for x in porcelain.splitlines() if len(x) > 3]
        return {"upstream": upstream, "target": target, "behind": int(behind or 0), "ahead": int(ahead or 0),
                "log": log.splitlines(), "dirty": dirty, "blocked": sorted(set(dirty) & set(incoming.splitlines()))}

    def check(self) -> dict:
        info = self.fetch()
        if not info["behind"]:
            self.con.say(f"Up to date with {info['upstream']}.")
        else:
            self.con.say(f"{info['behind']} new commit(s) on {info['upstream']}:")
            for line in info["log"]:
                self.con.say(f"  {line}")
            if info["behind"] > len(info["log"]):
                self.con.say(f"  … and {info['behind'] - len(info['log'])} more")
        if info["ahead"]:
            self.con.say(f"The checkout has {info['ahead']} commit(s) that are not on {info['upstream']}: "
                         "an update cannot fast-forward.")
        if info["dirty"]:
            self.con.say(f"Locally modified (kept by an update): {', '.join(info['dirty'])}")
        if info["blocked"]:
            self.con.say(f"These modified files are changed upstream, so an update would fail: {', '.join(info['blocked'])}")
        return info

    def update(self) -> None:
        info = self.check()
        if not info["behind"]:
            return
        if info["ahead"] or info["blocked"]:
            raise Failed("nothing was changed: the checkout cannot fast-forward (see above)")
        if collect_updater_on():
            self.con.say(f"Note: {UNIT} is running; do not start an update from Settings at the same time.")
        if not self.con.confirm(f"Fast-forward to {info['target'][:12]} and rebuild Copperforge?"):
            raise Canceled
        self.con.must(["git", "-C", str(REPO), "merge", "--ff-only", info["target"]],
                      "git merge --ff-only (nothing was changed)")
        try:
            self.con.must([str(UP_SH)], "the rebuild")
        except Failed as e:
            raise Failed(f"the checkout is now at {info['target'][:12]}, but {e}; fix it and Rebuild") from e

    # Data

    def session(self) -> AppClient:
        """A signed-in administrator session, asking for the password once."""
        if self.client is None:
            self.client = AppClient(self.url)
        try:
            if self.client.signed_in():
                return self.client
        except (OSError, http.client.HTTPException) as e:
            self.client = None
            raise Failed(f"cannot reach Copperforge at {self.url}: {e} (is it running? --url sets the address)")
        password = self.con.secret(f"Password of the Copperforge administrator {self.user!r}: ")
        if not password:
            raise Canceled
        self.client.login(self.user, password)
        return self.client

    def export(self, dest: str = "") -> pathlib.Path | None:
        target = pathlib.Path(dest).expanduser() if dest else EXPORT_DIR
        if not target.is_dir() and not target.parent.is_dir():
            raise Failed(f"{target.parent} is not a directory")
        if target.exists() and not target.is_dir():
            raise Failed(f"{target} already exists")
        if self.con.dry_run:
            self.con.say(f"Would sign in to {self.url} as {self.user} and save POST /settings/backup/export "
                         f"in {target}")
            return None
        client = self.session()
        if not dest:
            EXPORT_DIR.mkdir(mode=0o700, exist_ok=True)
        self.con.wrap("The export holds the whole instance, every secret included (API keys, tokens, deploy "
                      "keys), encrypted with a passphrase you choose now. Without the passphrase it cannot "
                      "be imported.")
        p1 = self.con.secret(f"Passphrase for the export (at least {MIN_PASSPHRASE} characters): ")
        if len(p1) < MIN_PASSPHRASE:
            raise Failed(f"the passphrase needs at least {MIN_PASSPHRASE} characters")
        if self.con.secret("The passphrase again: ") != p1:
            raise Failed("the passphrases do not match")
        self.con.step("Exporting (Copperforge snapshots its database first)")
        path, n, name = client.export(p1, target, self.con.progress)
        self.con.say("")
        if not client.export_recorded(name):
            raise Failed(f"Copperforge did not log the export as complete, so {path} may be cut off: "
                         "do not rely on it (see Activity and the logs)")
        self.con.say(f"Saved {path} ({size_text(n)}, readable only by you); Copperforge logged it as complete.")
        return path

    def import_(self, file: str) -> None:
        path = pathlib.Path(file).expanduser()
        if not path.is_file():
            raise Failed(f"{path} is not a file")
        self.con.wrap("Importing replaces ALL data on this instance (projects, runs, settings, users, "
                      "repositories) with the export's, then Copperforge restarts. Export the current "
                      "instance first if you may want it back.")
        if not self.con.typed(f"Replace all data with {path.name}?", "import"):
            raise Canceled
        if self.con.dry_run:
            self.con.say(f"Would sign in to {self.url} as {self.user} and upload {path} to "
                         "POST /settings/backup/import")
            return
        client = self.session()
        passphrase = self.con.secret("Passphrase the export was made with: ")
        if not passphrase:
            raise Canceled
        before = container().started_at if self.local else ""
        self.con.step(f"Uploading {path.name} ({size_text(path.stat().st_size)}); Copperforge checks it")
        msg = client.import_(path, passphrase, self.con.progress)
        self.client = None  # the restart ends the session
        self.con.say("")
        self.con.wrap(msg)
        self.wait_restart(before)
        self.con.say("Done: sign in again with the imported instance's credentials.")

    def reset(self) -> None:
        self.con.wrap("Reset deletes the Copperforge container and its data volume: the database, run "
                      "history, settings stored in the UI, users and every project repository. docker/.env "
                      "and the image stay; remotes that were pushed to are not touched.")
        if container().state == "running" and self.con.confirm(
                "Export the instance first (encrypted; asks for the admin password)?", default=True):
            self.export()
        start = self.con.confirm("Start a fresh instance afterwards?")
        # reset.sh asks for the typed confirmation itself.
        code = self.con.run([str(RESET_SH)] + (["--start"] if start else []))
        if code != 0:
            if container().id:
                raise Failed(f"docker/reset.sh stopped (exit status {code}); the container and its data are still there")
            raise Failed(f"docker/reset.sh failed (exit status {code})")

    # Configuration and the host updater

    def config(self) -> None:
        if not ENV_FILE.exists():
            if not self.con.confirm("docker/.env does not exist. Create it from docker/.env.example?", default=True):
                raise Canceled
            if not self.con.dry_run:
                shutil.copyfile(ENV_EXAMPLE, ENV_FILE)
                ENV_FILE.chmod(0o600)
            self.con.say("Created docker/.env: set AGENTFLOW_ADMIN_PASSWORD and ANTHROPIC_API_KEY.")
        editor = os.environ.get("VISUAL") or os.environ.get("EDITOR") or \
            next((e for e in ("nano", "vim", "vi") if shutil.which(e)), "")
        if not editor:
            raise Failed("set $EDITOR to edit docker/.env")
        self.con.run(shlex.split(editor) + [str(ENV_FILE)])
        self.con.say("Changes apply when the container is recreated: Start (docker compose up -d) does that.")

    def updater(self, what: str) -> None:
        if what == "logs":
            self.con.say("Following the updater's log; Ctrl-C stops following.")
            self.con.run(["journalctl", "--user", "-u", UNIT, "-f", "-n", "100"])
            return
        if what == "off":
            self.con.must(["systemctl", "--user", "disable", "--now", UNIT], "systemctl")
            self.con.say("The host updater is off: Settings can no longer check for or apply updates.")
            return
        if len(env_value("AGENTFLOW_UPDATER_TOKEN").strip()) < 32:
            raise Failed("set AGENTFLOW_UPDATER_TOKEN (at least 32 characters, e.g. `openssl rand -hex 32`) in "
                         "docker/.env first, then Start so Copperforge sees it too")
        if what == "install" or not UNIT_FILE.exists():
            self.con.must([sys.executable, str(UPDATER), "--install"], "docker/updater.py --install")
        else:
            self.con.must(["systemctl", "--user", "enable", "--now", UNIT], "systemctl")
        self.con.say("The host updater is on: Settings can check for and apply updates.")

    def review(self, args: list[str]) -> None:
        if not REVIEW.exists():
            raise Failed("the design review tool is not part of this checkout")
        if not args or "--check" not in args and "--check-routes" not in args:
            self.con.say("The review runs until Ctrl-C.")
        code = self.con.run([sys.executable, str(REVIEW), *args])
        if code not in (0, 130, -2):
            raise Failed(f"review.py exited with status {code}")


def collect_updater_on() -> bool:
    if not shutil.which("systemctl"):
        return False
    _, out, _ = capture(["systemctl", "--user", "is-active", UNIT])
    return out.strip() == "active"


# The full-screen console


@dataclass
class Item:
    key: str
    label: str
    run: object  # callable(Admin)
    about: str
    command: str = ""


def menu(status_getter) -> list[tuple[str, list[Item]]]:
    def updater_toggle(a: Admin) -> None:
        s = status_getter()
        a.updater("off" if s and s.updater_on else "on")

    def import_(a: Admin) -> None:
        newest = sorted(EXPORT_DIR.glob("*.enc"), key=lambda p: p.stat().st_mtime)[-1:] if EXPORT_DIR.is_dir() else []
        a.import_(a.con.ask("Export file to import", str(newest[0]) if newest else ""))

    sections = [
        ("Service", [
            Item("s", "Start / enable", Admin.start,
                 "Starts the stack and waits until Copperforge answers. The image is built only if there is none, "
                 "and a container on an older image is recreated. The restart policy (unless-stopped) brings it "
                 "back after reboots until it is stopped. Also applies changes to docker/.env.",
                 "docker compose up -d"),
            Item("x", "Stop / disable", Admin.stop,
                 "Stops every service of the stack. Runs in progress pause and resume at the next start; a "
                 "deployment in progress fails. It stays down, also across reboots, until started again.",
                 "docker compose stop"),
            Item("r", "Restart", Admin.restart,
                 "Restarts the Copperforge container (same image and configuration) and waits until it answers. "
                 "A staged instance import is applied by the restart.",
                 f"docker compose restart {SERVICE}"),
            Item("b", "Rebuild from checkout", Admin.rebuild,
                 "Builds the image from the checkout as it is now, local changes included (the build runs the "
                 "test suite), recreates the container and waits until it is healthy.",
                 "docker/up.sh"),
            Item("l", "Logs", Admin.logs,
                 "Follows Copperforge's log (the last 200 lines first). Ctrl-C returns here.",
                 f"docker compose logs -f --tail 200 {SERVICE}"),
            Item("n", "Edit configuration", Admin.config,
                 "Opens docker/.env (secrets: API key, admin password, tokens) in $VISUAL or $EDITOR, creating it "
                 "from the example first if needed. Start applies the changes.",
                 "$EDITOR docker/.env"),
        ]),
        ("Updates", [
            Item("c", "Check for updates", Admin.check,
                 "Fetches the upstream branch and lists the new commits and any local changes that would block "
                 "an update. Changes nothing else.",
                 "git fetch"),
            Item("u", "Update and rebuild", Admin.update,
                 "Fetches, shows the new commits, then (after you confirm) fast-forwards the checkout to exactly "
                 "that commit and rebuilds. Never resets or pushes; local changes are kept, and the update stops "
                 "if a new commit touches one.",
                 "git merge --ff-only <commit> && docker/up.sh"),
            Item("p", "Host updater on/off", updater_toggle,
                 f"Turns the {UNIT} user service on or off (installs it the first time). With it on, Settings "
                 "in Copperforge can check for and apply updates; it needs AGENTFLOW_UPDATER_TOKEN in docker/.env.",
                 f"systemctl --user enable|disable --now {UNIT}"),
            Item("o", "Host updater log", lambda a: a.updater("logs"),
                 "Follows the host updater's journal. Ctrl-C returns here.",
                 f"journalctl --user -u {UNIT} -f"),
        ]),
        ("Data", [
            Item("e", "Export instance", lambda a: a.export(),
                 f"Downloads the encrypted instance export (database and every project repository) into "
                 f"{EXPORT_DIR}. Asks for the administrator password and a passphrase; keep the passphrase.",
                 "POST /settings/backup/export"),
            Item("i", "Import instance", import_,
                 "Uploads an export to Copperforge, which checks it and replaces ALL data with it at the restart "
                 "that follows. Asks you to type \"import\", the administrator password and the export's "
                 "passphrase.",
                 "POST /settings/backup/import"),
            Item("z", "Reset (delete all data)", Admin.reset,
                 "Deletes the container and the data volume: database, run history, users and every project "
                 "repository. Offers an export first; docker/reset.sh asks you to type \"reset\".",
                 "docker/reset.sh"),
        ]),
        ("Design review", [
            Item("d", "Start a design review", lambda a: a.review([]),
                 "Builds Copperforge, runs a throwaway instance with demo data and opens every page as a slide "
                 "with a notes panel; Submit files the notes as issues. Ctrl-C ends it.",
                 "scripts/design_review/review.py"),
            Item("f", "Review, issues to files", lambda a: a.review(["--dry-run"]),
                 "The same review, but Submit writes the issues as Markdown files in .design-review/dry-run "
                 "instead of creating them.",
                 "scripts/design_review/review.py --dry-run"),
            Item("t", "Check the slides", lambda a: a.review(["--check"]),
                 "Loads every slide once without a browser and reports routes or templates the review does not "
                 "cover, seed warnings and slides that fail to load.",
                 "scripts/design_review/review.py --check"),
            Item("w", "Check routes only", lambda a: a.review(["--check-routes"]),
                 "The fast static part of the check: pages.py against the app's GET routes and page templates.",
                 "scripts/design_review/review.py --check-routes"),
        ]),
    ]
    return sections if REVIEW.exists() else sections[:-1]  # a development tool, not in public checkouts


def run_action(admin: Admin, label: str, fn) -> tuple[bool, str]:
    try:
        fn(admin)
        return True, "done"
    except Canceled:
        return False, "canceled"
    except KeyboardInterrupt:
        print()
        return False, "interrupted"
    except EOFError:
        print()
        return False, "canceled (end of input)"
    except Failed as e:
        print(f"\n{label} failed: {e}")
        return False, str(e)
    except (OSError, http.client.HTTPException) as e:
        print(f"\n{label} failed: {e}")
        return False, str(e) or type(e).__name__


class Screen:
    """The full-screen console: status on top, actions below. Actions run on
    the plain terminal (curses suspended) and return here."""

    REFRESH = 5  # seconds between status polls

    def __init__(self, admin: Admin) -> None:
        self.admin = admin
        self.status: Status | None = None
        self.lock = threading.Lock()
        self.wake = threading.Event()
        self.paused = threading.Event()
        self.groups = menu(lambda: self.status)
        self.items = [it for _, items in self.groups for it in items]
        self.sel = 0
        self.last = ""
        self.last_ok = True

    def poll(self) -> None:
        while True:
            if not self.paused.is_set():
                try:
                    s = collect(self.admin.url_override)
                except Exception as e:  # keep polling; show the problem
                    s = Status(taken=time.time(), docker_error=f"status: {e}")
                with self.lock:
                    self.status = s
            self.wake.wait(self.REFRESH)
            self.wake.clear()

    def main(self, stdscr) -> None:
        import curses
        self.curses, self.scr = curses, stdscr
        curses.curs_set(0)
        stdscr.keypad(True)
        stdscr.timeout(300)
        self.tones = {"": curses.A_NORMAL, "dim": curses.A_DIM, "ok": curses.A_BOLD, "warn": curses.A_BOLD,
                      "bad": curses.A_BOLD}
        if curses.has_colors():
            curses.start_color()
            try:
                curses.use_default_colors()
                bg = -1
            except curses.error:
                bg = curses.COLOR_BLACK
            for n, color in ((1, curses.COLOR_GREEN), (2, curses.COLOR_YELLOW), (3, curses.COLOR_RED),
                             (4, curses.COLOR_CYAN)):
                curses.init_pair(n, color, bg)
            self.tones.update(ok=curses.color_pair(1), warn=curses.color_pair(2), bad=curses.color_pair(3) | curses.A_BOLD,
                              accent=curses.color_pair(4) | curses.A_BOLD)
        self.tones.setdefault("accent", curses.A_BOLD)
        threading.Thread(target=self.poll, daemon=True).start()
        keys = {it.key: i for i, it in enumerate(self.items)}
        while True:
            self.draw()
            ch = stdscr.getch()
            if ch == -1 or ch == curses.KEY_RESIZE:
                continue
            if ch in (ord("q"), ord("Q"), 27):
                return
            if ch in (curses.KEY_UP, ord("k")):
                self.sel = (self.sel - 1) % len(self.items)
            elif ch in (curses.KEY_DOWN, ord("j")):
                self.sel = (self.sel + 1) % len(self.items)
            elif ch == curses.KEY_HOME:
                self.sel = 0
            elif ch == curses.KEY_END:
                self.sel = len(self.items) - 1
            elif ch in (ord("g"), curses.KEY_F5):
                self.wake.set()
            elif ch in (curses.KEY_ENTER, 10, 13):
                self.launch(self.items[self.sel])
            elif 0 < ch < 256 and chr(ch) in keys:
                self.sel = keys[chr(ch)]
                self.launch(self.items[self.sel])

    def put(self, y: int, x: int, text: str, attr: int = 0) -> int:
        """Writes text clipped to the screen; returns the column after it."""
        h, w = self.scr.getmaxyx()
        if y < 0 or y >= h or x >= w - 1:
            return x
        text = text[: max(0, w - 1 - x)]
        try:
            self.scr.addstr(y, x, text, attr)
        except self.curses.error:
            pass
        return x + len(text)

    def draw(self) -> None:
        c, scr = self.curses, self.scr
        scr.erase()
        h, w = scr.getmaxyx()
        if h < 20 or w < 64:
            self.put(0, 0, "Make the terminal at least 64x20 (q quits).")
            scr.refresh()
            return
        title = " Copperforge admin" + ("  [dry run: commands are only printed]" if self.admin.con.dry_run else "")
        self.put(0, 0, title.ljust(w - 1), c.A_REVERSE | c.A_BOLD)
        path = f" {REPO} "
        if len(title) + len(path) < w - 1:
            self.put(0, w - 1 - len(path), path, c.A_REVERSE)

        with self.lock:
            s = self.status
        y = 2
        if s is None:
            self.put(y, 2, "Reading the status…", c.A_DIM)
            y += 1
        else:
            for label, segs in status_lines(s):
                x = self.put(y, 2, f"{label:<13}", c.A_BOLD)
                for text, tone in segs:
                    x = self.put(y, x, text, self.tones.get(tone, 0))
                y += 1
        y += 1
        self.put(y, 0, "─" * (w - 1), c.A_DIM)
        y += 1

        left = 30
        top, bottom = y, h - 3
        rows: list[tuple[str, int | None]] = []
        for name, items in self.groups:
            if rows:
                rows.append(("", None))
            rows.append((name.upper(), None))
            for it in items:
                rows.append(("", self.items.index(it)))
        sel_row = next(i for i, (_, idx) in enumerate(rows) if idx == self.sel)
        space = bottom - top
        start = max(0, min(sel_row - space // 2, len(rows) - space))
        for i, (head, idx) in enumerate(rows[start:start + space]):
            ry = top + i
            if idx is None:
                self.put(ry, 2, head, self.tones["accent"])
                continue
            it = self.items[idx]
            attr = c.A_REVERSE if idx == self.sel else 0
            self.put(ry, 2, f" {it.key}  {it.label}".ljust(left - 3), attr)

        it = self.items[self.sel]
        x0, width = left + 2, max(20, w - left - 4)
        ry = top
        self.put(ry, x0, it.label, c.A_BOLD)
        ry += 2
        for line in textwrap.wrap(it.about, width):
            if ry >= bottom:
                break
            self.put(ry, x0, line)
            ry += 1
        if it.command and ry + 1 < bottom:
            self.put(ry + 1, x0, "$ " + it.command, c.A_DIM)

        self.put(h - 3, 0, "─" * (w - 1), c.A_DIM)
        if self.last:
            self.put(h - 2, 2, self.last, self.tones["ok" if self.last_ok else "bad"])
        hint = "↑↓ select · Enter or key: run · g refresh · q quit"
        self.put(h - 1, 2, hint, c.A_DIM)
        if s is not None:
            age = f"status {ago(time.time() - s.taken)}"
            self.put(h - 1, w - 2 - len(age), age, c.A_DIM)
        scr.refresh()

    def launch(self, it: Item) -> None:
        c = self.curses
        self.paused.set()
        c.def_prog_mode()
        c.endwin()
        print("\033[H\033[2J", end="")
        print(f"── {it.label} " + "─" * max(0, shutil.get_terminal_size().columns - len(it.label) - 5))
        ok, msg = run_action(self.admin, it.label, it.run)
        try:
            input(f"\n{it.label}: {msg}. Press Enter to return to the console… ")
        except (EOFError, KeyboardInterrupt):
            pass
        c.reset_prog_mode()
        self.scr.clear()
        self.last, self.last_ok = f"{it.label}: {msg}", ok
        self.paused.clear()
        self.wake.set()


# Command line


def print_status(url: str) -> None:
    for label, segs in status_lines(collect(url)):
        print(f"{label:<13}" + "".join(t for t, _ in segs))


def main(argv: list[str]) -> int:
    review_args: list[str] = []
    if "review" in argv:  # everything after it goes to review.py as is
        i = argv.index("review")
        argv, review_args = argv[: i + 1], argv[i + 1:]

    ap = argparse.ArgumentParser(prog="scripts/manage.py", description=__doc__.split("\n\n")[0],
                                 epilog=__doc__.split("\n\n", 1)[1], formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--dry-run", action="store_true", help="print commands and requests instead of running them")
    ap.add_argument("--yes", "-y", action="store_true", help="answer yes to y/N questions")
    ap.add_argument("--url", default="", help="Copperforge's address (default: from the container)")
    ap.add_argument("--user", default="admin", help="administrator to sign in as for export/import")
    sub = ap.add_subparsers(dest="command", metavar="COMMAND")
    for name in ("status", "start", "stop", "restart", "rebuild", "check", "update", "reset", "config"):
        sub.add_parser(name)
    sub.add_parser("logs").add_argument("service", nargs="?", default=SERVICE)
    sub.add_parser("export").add_argument("path", nargs="?", default="")
    sub.add_parser("import").add_argument("file")
    sub.add_parser("updater").add_argument("what", choices=["on", "off", "install", "logs"])
    sub.add_parser("review")
    args = ap.parse_args(argv)

    admin = Admin(Console(dry_run=args.dry_run, yes=args.yes), url=args.url, user=args.user)
    if args.command is None:
        if not (sys.stdin.isatty() and sys.stdout.isatty()):
            return main([*argv, "status"])
        import curses
        try:
            curses.wrapper(Screen(admin).main)
        except KeyboardInterrupt:
            return 130
        return 0
    if args.command == "status":
        try:
            print_status(args.url)
        except Failed as e:
            print(f"status failed: {e}", file=sys.stderr)
            return 1
        return 0
    actions = {
        "start": Admin.start, "stop": Admin.stop, "restart": Admin.restart, "rebuild": Admin.rebuild,
        "check": Admin.check, "update": Admin.update, "reset": Admin.reset, "config": Admin.config,
        "logs": lambda a: a.logs(args.service),
        "export": lambda a: a.export(args.path),
        "import": lambda a: a.import_(args.file),
        "updater": lambda a: a.updater(args.what),
        "review": lambda a: a.review(review_args),
    }
    ok, _ = run_action(admin, args.command, actions[args.command])
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
