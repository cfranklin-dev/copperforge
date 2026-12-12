#!/usr/bin/env python3
"""Copperforge host updater.

Copperforge runs from an image built out of this git checkout, so it cannot
update itself: this script does it on the host, on Copperforge's request.
It polls Copperforge over loopback with AGENTFLOW_UPDATER_TOKEN and

  * on a check: fetches the checkout's upstream branch and reports the new
    commits (and locally modified files),
  * on an update the administrator confirmed in Settings: fast-forwards the
    checkout to exactly the confirmed commit (never a reset, never a push;
    local changes are kept, and the update fails if a new commit touches
    them), runs `docker compose up -d --build` and reports the output until
    the rebuilt Copperforge is healthy again.

It runs only these fixed commands, with your own git credentials and
compose files. Usage:

  docker/updater.py             run in the foreground
  docker/updater.py --install   install and start a systemd user service
                                (copperforge-updater); run
                                `loginctl enable-linger $USER` once so it
                                keeps running when you are logged out

Settings come from docker/.env (or the environment): AGENTFLOW_UPDATER_TOKEN
(required), AGENTFLOW_UPDATER_URL (default http://127.0.0.1:<AGENTFLOW_PORT
or 8080>). Needs python3, git and docker compose; stdlib only.
"""

import json
import os
import pathlib
import re
import subprocess
import sys
import time
import urllib.error
import urllib.request

REPO = pathlib.Path(__file__).resolve().parent.parent
DOCKER_DIR = REPO / "docker"
COMPOSE = ["docker", "compose", "-f", str(DOCKER_DIR / "compose.yaml")]
SHA = re.compile(r"^[0-9a-f]{40}$")
POLL_SECONDS = 3
HEALTH_WAIT = 10 * 60  # seconds to wait for the rebuilt Copperforge
GIT_TIMEOUT = 120  # seconds for one git command
# git must never wait for a password or passphrase: the updater runs as a
# service without a terminal.
GIT_ENV = dict(os.environ, GIT_TERMINAL_PROMPT="0", GIT_SSH_COMMAND=os.environ.get("GIT_SSH_COMMAND", "ssh -oBatchMode=yes"))
UNIT = "copperforge-updater"


def read_env():
    """docker/.env as a dict (KEY=VALUE lines; compose's $$ becomes $)."""
    out = {}
    try:
        for line in (DOCKER_DIR / ".env").read_text().splitlines():
            line = line.strip()
            if not line or line.startswith("#") or "=" not in line:
                continue
            k, v = line.split("=", 1)
            v = v.strip()
            if len(v) >= 2 and v[0] == v[-1] and v[0] in "'\"":
                v = v[1:-1]
            out[k.strip()] = v.replace("$$", "$")
    except FileNotFoundError:
        pass
    return out


def setting(env, key, default=""):
    return os.environ.get(key) or env.get(key) or default


class Copperforge:
    def __init__(self, url, token):
        self.url = url.rstrip("/")
        self.token = token

    def call(self, method, path, body=None, timeout=15):
        data = json.dumps(body).encode() if body is not None else None
        req = urllib.request.Request(self.url + path, data=data, method=method)
        req.add_header("X-Updater-Token", self.token)
        if data is not None:
            req.add_header("Content-Type", "application/json")
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read()
            return json.loads(raw) if raw else None

    def report(self, body, retry_for=0):
        """Posts a report; while Copperforge restarts, retries up to
        retry_for seconds. Returns whether it arrived."""
        deadline = time.time() + retry_for
        while True:
            try:
                self.call("POST", "/updater/report", body)
                return True
            except urllib.error.HTTPError as e:
                log(f"report refused: {e.code} {e.read()[:200]!r}")
                return False
            except (urllib.error.URLError, OSError) as e:
                if time.time() >= deadline:
                    log(f"report failed: {e}")
                    return False
                time.sleep(3)

    def healthy(self):
        try:
            with urllib.request.urlopen(self.url + "/healthz", timeout=5) as resp:
                return resp.status == 200
        except (urllib.error.URLError, OSError):
            return False


def log(msg):
    print(time.strftime("%Y-%m-%d %H:%M:%S"), msg, flush=True)


def run_git(*args, check=True):
    return subprocess.run(["git", "-C", str(REPO), *args], check=check, capture_output=True, text=True,
                          env=GIT_ENV, timeout=GIT_TIMEOUT)


def git(*args):
    return run_git(*args).stdout.strip()


def fetch():
    upstream = git("rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}")
    remote = upstream.split("/", 1)[0]
    git("fetch", "--quiet", remote)
    return upstream


def check(cf):
    try:
        fetch()
        branch = git("rev-parse", "--abbrev-ref", "HEAD")
        head, remote = git("rev-parse", "HEAD"), git("rev-parse", "@{u}")
        commits = []
        out = git("log", "--format=%H%x1f%s", "-n", "100", "HEAD..@{u}")
        for line in out.splitlines():
            h, _, subject = line.partition("\x1f")
            commits.append({"hash": h, "subject": subject})
        status = run_git("status", "--porcelain", "--untracked-files=no").stdout
        dirty = [line[3:] for line in status.splitlines() if len(line) > 3]
        cf.report({"phase": "checked", "branch": branch, "head": head, "remote": remote, "commits": commits, "dirty": dirty})
        log(f"check: {len(commits)} new commit(s) on {branch}")
    except subprocess.CalledProcessError as e:
        cf.report({"phase": "failed", "error": "git: " + (e.stderr or str(e)).strip()[:400]})
        log(f"check failed: {e.stderr}")
    except subprocess.TimeoutExpired:
        cf.report({"phase": "failed", "error": f"git did not finish within {GIT_TIMEOUT} seconds (does fetching need a password or passphrase?)"})
        log("check failed: git timed out")


def update(cf, target):
    def fail(msg, output=""):
        log("update failed: " + msg)
        cf.report({"phase": "failed", "error": msg, "log": output}, retry_for=HEALTH_WAIT)

    if not SHA.match(target or ""):
        return fail("invalid target commit")
    try:
        if target == git("rev-parse", "HEAD"):
            # A rebuild of the checkout as it is (a previous build failed).
            output = f"The checkout is already at {target[:12]}: rebuilding it.\n"
        else:
            try:
                fetch()
            except subprocess.CalledProcessError as e:
                return fail("git fetch failed: " + (e.stderr or "").strip()[:300])
            # Only a fast-forward to a commit of the upstream branch.
            if run_git("merge-base", "--is-ancestor", target, "@{u}", check=False).returncode != 0 or \
                    run_git("merge-base", "--is-ancestor", "HEAD", target, check=False).returncode != 0:
                return fail("the confirmed commit is not a fast-forward of the checkout on its upstream branch; check again")
            merged = run_git("merge", "--ff-only", target, check=False)
            output = f"$ git merge --ff-only {target[:12]}\n{merged.stdout}{merged.stderr}"
            if merged.returncode != 0:
                return fail("git could not fast-forward the checkout (local changes in the way?)", output)
    except subprocess.TimeoutExpired:
        return fail(f"git did not finish within {GIT_TIMEOUT} seconds (does fetching need a password or passphrase?)")
    cf.report({"phase": "progress", "log": output + "\n$ docker compose up -d --build\n"})
    log(f"checkout at {target[:12]}; rebuilding")

    proc = subprocess.Popen(COMPOSE + ["up", "-d", "--build"], cwd=str(DOCKER_DIR), stdout=subprocess.PIPE,
                            stderr=subprocess.STDOUT, text=True, bufsize=1)
    pending, last = [], time.time()
    for line in proc.stdout:
        pending.append(line)
        if time.time() - last > 5:
            # Kept when Copperforge cannot take them (it restarts); they go
            # with the next report that arrives.
            if cf.report({"phase": "progress", "log": "".join(pending)}, retry_for=0):
                pending = []
            last = time.time()
    code = proc.wait()
    tail = "".join(pending)
    if code != 0:
        return fail(f"docker compose exited with status {code}", tail)
    deadline = time.time() + HEALTH_WAIT
    while not cf.healthy():
        if time.time() > deadline:
            return fail("Copperforge did not become healthy after the rebuild", tail)
        time.sleep(3)
    cf.report({"phase": "done", "head": git("rev-parse", "HEAD"), "log": tail + "\nCopperforge is back.\n"}, retry_for=HEALTH_WAIT)
    log("update done")


def install():
    unit_dir = pathlib.Path.home() / ".config" / "systemd" / "user"
    unit_dir.mkdir(parents=True, exist_ok=True)
    unit = unit_dir / f"{UNIT}.service"
    unit.write_text(f"""[Unit]
Description=Copperforge host updater
After=network-online.target

[Service]
ExecStart={sys.executable} {pathlib.Path(__file__).resolve()}
Restart=always
RestartSec=10

[Install]
WantedBy=default.target
""")
    subprocess.run(["systemctl", "--user", "daemon-reload"], check=True)
    subprocess.run(["systemctl", "--user", "enable", "--now", UNIT], check=True)
    print(f"Installed {unit} and started it. Logs: journalctl --user -u {UNIT} -f")
    print("Run `loginctl enable-linger $USER` once so it keeps running when you are logged out.")


def main():
    if "--install" in sys.argv[1:]:
        return install()
    env = read_env()
    token = setting(env, "AGENTFLOW_UPDATER_TOKEN")
    if len(token) < 32:
        sys.exit("AGENTFLOW_UPDATER_TOKEN (at least 32 characters) must be set in docker/.env or the environment")
    url = setting(env, "AGENTFLOW_UPDATER_URL", f"http://127.0.0.1:{setting(env, 'AGENTFLOW_PORT', '8080')}")
    cf = Copperforge(url, token)
    log(f"Copperforge updater for {REPO}, polling {cf.url}")
    while True:
        try:
            job = cf.call("GET", "/updater/poll") or {}
        except urllib.error.HTTPError as e:
            log(f"poll refused: {e.code} (is AGENTFLOW_UPDATER_TOKEN the same in Copperforge?)")
            time.sleep(30)
            continue
        except (urllib.error.URLError, OSError, ValueError):
            time.sleep(POLL_SECONDS)
            continue
        action = job.get("action")
        if action == "check":
            check(cf)
        elif action == "update":
            update(cf, job.get("target", ""))
        time.sleep(POLL_SECONDS)


if __name__ == "__main__":
    main()
