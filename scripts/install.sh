#!/usr/bin/env bash
# Copperforge installer: interactive first install of the Docker deployment
# from this checkout, on a Linux host.
#
#   1. asks for the basic settings (admin password, Anthropic API key, port,
#      public URL, workers) and saves the answers, so a failed run can resume
#   2. installs the prerequisites: Docker Engine with the Compose v2 plugin,
#      git, openssl, curl, iproute2 (apt, dnf, pacman or zypper)
#   3. writes docker/.env from docker/.env.example with those answers
#      (an existing docker/.env is kept, or backed up and replaced)
#   4. optionally opens the web interface to the LAN
#   5. builds and starts the stack (docker/up.sh) and writes a summary to
#      ~/copperforge-install.txt for the user who ran the script
#
# Usage: scripts/install.sh [--dry-run]
#   --dry-run   ask the questions, then print what would be installed and
#               written (secrets masked) without changing anything
#
# Run it as a normal user with sudo (or with sudo itself): the summary goes
# to the invoking user's home directory either way. Secrets are read from
# the terminal only and never passed on a command line.
set -euo pipefail
umask 077

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DOCKER_DIR="$REPO/docker"
COMPOSE_FILE="$DOCKER_DIR/compose.yaml"
ENV_EXAMPLE="$DOCKER_DIR/.env.example"
ENV_FILE="$DOCKER_DIR/.env"
MIN_COMPOSE="2.24.0" # env_file with "required:" in compose.yaml

DRY=false
for arg in "$@"; do
  case "$arg" in
    --dry-run) DRY=true ;;
    -h|--help) sed -n '2,22p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "unknown option: $arg (try --help)" >&2; exit 2 ;;
  esac
done

# --- Output helpers -------------------------------------------------------
if [[ -t 1 ]]; then B=$'\e[1m' D=$'\e[2m' Y=$'\e[33m' R=$'\e[31m' G=$'\e[32m' N=$'\e[0m'; else B= D= Y= R= G= N=; fi
say()  { printf '%s\n' "$*"; }
step() { printf '\n%s==> %s%s\n' "$B" "$*" "$N"; }
note() { printf '%s    %s%s\n' "$D" "$*" "$N"; }
warn() { printf '%s!!  %s%s\n' "$Y" "$*" "$N" >&2; }
die()  { printf '%sError: %s%s\n' "$R" "$*" "$N" >&2; exit 1; }

# ask PROMPT [DEFAULT] -> REPLY (the default when the answer is blank)
ask() {
  local prompt="$1" def="${2-}"
  if [[ -n "$def" ]]; then prompt="$prompt [$def]"; fi
  read -r -e -p "$prompt: " REPLY || die "input closed"
  REPLY="${REPLY:-$def}"
}
# confirm QUESTION y|n -> status 0 for yes
confirm() {
  local q="$1" def="$2" hint="[y/N]" a
  [[ "$def" == y ]] && hint="[Y/n]"
  while true; do
    read -r -p "$q $hint " a || die "input closed"
    a="${a:-$def}"
    case "${a,,}" in y|yes) return 0 ;; n|no) return 1 ;; esac
    say "Please answer y or n."
  done
}
# secret PROMPT -> REPLY, without echo
secret() {
  read -r -s -p "$1: " REPLY || die "input closed"
  printf '\n'
}

# --- Who runs this --------------------------------------------------------
[[ -t 0 ]] || die "run this from a terminal: it asks questions"
[[ "$(uname -s)" == Linux ]] || die "this installer supports Linux only (see docs/deployment.md for other systems)"
[[ -f "$COMPOSE_FILE" && -f "$ENV_EXAMPLE" ]] || die "run this from a Copperforge checkout (missing docker/compose.yaml or docker/.env.example)"

if [[ $EUID -eq 0 ]]; then
  SUDO=()
  TARGET_USER="${SUDO_USER:-root}"
else
  command -v sudo >/dev/null || die "sudo is needed to install packages; run this as root or install sudo"
  SUDO=(sudo)
  TARGET_USER="$(id -un)"
fi
TARGET_HOME="$(getent passwd "$TARGET_USER" | cut -d: -f6)"
[[ -d "$TARGET_HOME" ]] || die "cannot find the home directory of $TARGET_USER"
TARGET_GROUP="$(id -gn "$TARGET_USER")"
REPO_OWNER="$(stat -c %U "$REPO")"
REPO_GROUP="$(stat -c %G "$REPO")"

ANSWERS="$TARGET_HOME/.copperforge-install-answers"
RESULTS="$TARGET_HOME/copperforge-install.txt"

TMP_FILES=()
cleanup() { if ((${#TMP_FILES[@]})); then rm -f "${TMP_FILES[@]}"; fi; }
trap cleanup EXIT

# as_root CMD... : run as root, or only print it in a dry run.
as_root() {
  if $DRY; then printf '%s    [dry-run] %s%s\n' "$D" "$*" "$N"; return 0; fi
  "${SUDO[@]}" "$@"
}
# root_write FILE : write stdin to a root-owned file.
root_write() {
  if $DRY; then printf '%s    [dry-run] write %s:%s\n' "$D" "$1" "$N"; sed 's/^/        /'; return 0; fi
  "${SUDO[@]}" tee "$1" >/dev/null
}
# give_to USER GROUP FILE : chown when we run as root (files land in the
# user's home or checkout, which root would otherwise own).
give_to() { if [[ $EUID -eq 0 ]]; then chown "$1:$2" "$3"; fi; }

# set_env FILE KEY VALUE : set KEY=VALUE, replacing the first "KEY=" or
# "#KEY=" line, else appending. The value travels in the environment, not argv.
set_env() {
  local file="$1" tmp
  tmp="$(mktemp "$file.XXXXXX")"
  TMP_FILES+=("$tmp")
  K="$2" V="$3" awk '
    BEGIN { k = ENVIRON["K"]; v = ENVIRON["V"]; done = 0 }
    !done && index($0, k "=") == 1 || !done && index($0, "#" k "=") == 1 { print k "=" v; done = 1; next }
    { print }
    END { if (!done) print k "=" v }' "$file" >"$tmp"
  chmod 600 "$tmp"
  mv "$tmp" "$file"
}
# env_get FILE KEY : the value of one (non-secret) key, quotes stripped.
env_get() {
  sed -n "s/^$2=//p" "$1" | tail -n1 | sed -e "s/^'\(.*\)'\$/\1/" -e 's/^"\(.*\)"$/\1/'
}
# squote VALUE : single-quoted for docker/.env (literal in Compose: no
# interpolation, so "$" and "#" need no escaping). Callers reject "'".
squote() { printf "'%s'" "$1"; }

valid_port() { [[ "$1" =~ ^[0-9]+$ ]] && (( $1 >= 1 && $1 <= 65535 )); }

# LAN address of the default route: LAN_IF, LAN_IP, LAN_NET (CIDR).
LAN_IF="" LAN_IP="" LAN_NET=""
detect_lan() {
  command -v ip >/dev/null || return 0
  local route
  route="$(ip -4 route get 1.1.1.1 2>/dev/null | head -n1)" || return 0
  LAN_IF="$(sed -n 's/.* dev \([^ ]*\).*/\1/p' <<<"$route")"
  LAN_IP="$(sed -n 's/.* src \([^ ]*\).*/\1/p' <<<"$route")"
  if [[ -n "$LAN_IF" ]]; then
    LAN_NET="$(ip -4 route show dev "$LAN_IF" scope link 2>/dev/null | awk '$1 ~ /\// { print $1; exit }')"
  fi
}

$DRY && say "${Y}Dry run: nothing is installed or written.${N}"
say "${B}Copperforge installer${N}  (checkout: $REPO, summary for: $TARGET_USER)"

# =========================================================================
step "1/5  Basic settings"
# =========================================================================
KEEP_ENV=false
if [[ -f "$ENV_FILE" ]]; then
  say "docker/.env already exists."
  if confirm "Keep it as it is (No = back it up and walk through a new one)?" y; then
    KEEP_ENV=true
    note "Keeping docker/.env; step 3 will leave it alone."
  fi
fi

ADMIN_PASSWORD="" API_KEY="" PORT="" BASE_URL="" WORKERS="" PW_GENERATED=no

save_answers() {
  $DRY && return 0
  # base64 per value: the file is parsed back, never sourced.
  {
    printf '# Copperforge installer answers (%s). Deleted once docker/.env is written.\n' "$(date -Iseconds)"
    local k
    for k in ADMIN_PASSWORD API_KEY PORT BASE_URL WORKERS PW_GENERATED; do
      printf '%s=%s\n' "$k" "$(printf '%s' "${!k}" | base64 -w0)"
    done
  } >"$ANSWERS"
  chmod 600 "$ANSWERS"
  give_to "$TARGET_USER" "$TARGET_GROUP" "$ANSWERS"
  note "Answers saved to $ANSWERS (mode 600) in case a later step fails."
}
load_answers() {
  local k v
  while IFS='=' read -r k v; do
    case "$k" in
      ADMIN_PASSWORD|API_KEY|PORT|BASE_URL|WORKERS|PW_GENERATED)
        printf -v "$k" '%s' "$(printf '%s' "$v" | base64 -d)" ;;
    esac
  done <"$ANSWERS"
  [[ ${#ADMIN_PASSWORD} -ge 12 ]] && valid_port "$PORT" && [[ -n "$WORKERS" ]]
}

ask_settings() {
  say
  say "${B}Admin password${N} for the web interface (you sign in with a blank user name)."
  while true; do
    secret "Password, at least 12 characters (blank = generate one)"
    if [[ -z "$REPLY" ]]; then
      ADMIN_PASSWORD="$(LC_ALL=C tr -dc 'A-Za-z0-9' </dev/urandom | head -c 24 || true)"
      PW_GENERATED=yes
      note "Generated a 24-character password; it is shown at the end."
      break
    fi
    if (( ${#REPLY} < 12 )); then warn "Too short (${#REPLY} characters)."; continue; fi
    if [[ "$REPLY" == *"'"* ]]; then warn "Please avoid single quotes (')."; continue; fi
    local first="$REPLY"
    secret "Repeat the password"
    if [[ "$REPLY" != "$first" ]]; then warn "The passwords differ; try again."; continue; fi
    ADMIN_PASSWORD="$first" PW_GENERATED=no
    break
  done

  say
  say "${B}Anthropic API key${N}. Leave it blank to enter it later on the Settings page."
  while true; do
    secret "API key (input hidden)"
    API_KEY="$REPLY"
    [[ -z "$API_KEY" ]] && { note "No key: add one under Settings after signing in."; break; }
    if [[ "$API_KEY" == *"'"* || "$API_KEY" =~ [[:space:]] ]]; then warn "That does not look like an API key."; continue; fi
    if [[ "$API_KEY" != sk-ant-* ]]; then
      warn "Anthropic keys usually start with sk-ant-."
      confirm "Use it anyway?" n || continue
    fi
    break
  done

  say
  while true; do
    ask "Host port for the web interface" "${PORT:-8080}"
    valid_port "$REPLY" && { PORT="$REPLY"; break; }
    warn "Enter a port number between 1 and 65535."
  done
  if command -v ss >/dev/null && [[ -n "$(ss -ltnH "sport = :$PORT" 2>/dev/null)" ]]; then
    warn "Something already listens on port $PORT (an earlier Copperforge?). Compose fails to start if it is another program."
  fi

  say
  say "Public URL people reach Copperforge at, such as https://copperforge.example.com."
  say "It is used for webhook and run links; blank = taken from each request."
  while true; do
    ask "Public URL (optional)" "$BASE_URL"
    if [[ -z "$REPLY" ]]; then BASE_URL=""; break; fi
    if [[ "$REPLY" =~ ^https?://[^[:space:]\'\"#]+$ ]]; then BASE_URL="${REPLY%/}"; break; fi
    warn "Enter a URL starting with http:// or https://, or leave it blank."
  done

  say
  while true; do
    ask "Runs executed at the same time (1-32)" "${WORKERS:-2}"
    [[ "$REPLY" =~ ^[0-9]+$ ]] && (( REPLY >= 1 && REPLY <= 32 )) && { WORKERS="$REPLY"; break; }
    warn "Enter a number from 1 to 32."
  done
}

if ! $KEEP_ENV; then
  if [[ -f "$ANSWERS" ]] && confirm "Reuse the answers saved by an earlier run ($ANSWERS)?" y; then
    load_answers || { warn "The saved answers are incomplete; asking again."; ask_settings; }
  else
    ask_settings
  fi
  save_answers
  say
  say "Settings: port ${B}$PORT${N}, workers ${B}$WORKERS${N}, public URL ${B}${BASE_URL:-(derived)}${N},"
  say "          API key ${B}$([[ -n "$API_KEY" ]] && echo "set" || echo "not set")${N}, admin password ${B}$([[ $PW_GENERATED == yes ]] && echo generated || echo entered)${N}"
else
  PORT="$(env_get "$ENV_FILE" AGENTFLOW_PORT)"
  PORT="${PORT:-8080}"
  BASE_URL="$(env_get "$ENV_FILE" AGENTFLOW_BASE_URL)"
fi

# =========================================================================
step "2/5  Prerequisites"
# =========================================================================
# shellcheck disable=SC1091
. /etc/os-release
OS_ID="${ID:-}" OS_LIKE="${ID_LIKE:-}"
is_like() { [[ " $OS_ID $OS_LIKE " == *" $1 "* ]]; }

PM=""
if command -v apt-get >/dev/null && (is_like debian || is_like ubuntu); then PM=apt
elif command -v dnf >/dev/null; then PM=dnf
elif command -v pacman >/dev/null; then PM=pacman
elif command -v zypper >/dev/null; then PM=zypper
fi

compose_ok() {
  local v
  v="$(docker compose version --short 2>/dev/null)" || return 1
  v="${v#v}"
  [[ "$(printf '%s\n%s\n' "$MIN_COMPOSE" "$v" | sort -V | head -n1)" == "$MIN_COMPOSE" ]]
}
NEED_DOCKER=false NEED_COMPOSE=false
if ! command -v docker >/dev/null; then NEED_DOCKER=true NEED_COMPOSE=true
elif ! compose_ok; then NEED_COMPOSE=true
fi
MISSING_TOOLS=()
for t in git openssl curl ip; do command -v "$t" >/dev/null || MISSING_TOOLS+=("$t"); done

if ! $NEED_DOCKER && ! $NEED_COMPOSE && ((${#MISSING_TOOLS[@]} == 0)); then
  say "$(docker --version | sed 's/,.*//'), Compose $(docker compose version --short), git, openssl, curl and iproute2 are installed."
else
  want=()
  $NEED_DOCKER && want+=("Docker Engine")
  $NEED_COMPOSE && want+=("Docker Compose v2 (>= $MIN_COMPOSE)")
  ((${#MISSING_TOOLS[@]})) && want+=("${MISSING_TOOLS[@]}")
  say "Missing: ${want[*]}"
  [[ -n "$PM" ]] || die "no supported package manager (apt, dnf, pacman, zypper). Install Docker with the Compose plugin by hand (https://docs.docker.com/engine/install/), then run this again."
  confirm "Install them with $PM (as root)?" y || die "prerequisites are required; install them and run this again"

  case "$PM" in
    apt)
      as_root apt-get update
      as_root env DEBIAN_FRONTEND=noninteractive apt-get install -y ca-certificates curl git openssl iproute2
      if $NEED_DOCKER || $NEED_COMPOSE; then
        # Docker's own repository: distribution packages lag behind Compose.
        dist=debian codename="${VERSION_CODENAME:-}"
        if is_like ubuntu; then dist=ubuntu codename="${UBUNTU_CODENAME:-$codename}"; fi
        [[ -n "$codename" ]] || die "cannot tell the $dist release codename from /etc/os-release"
        as_root install -m 0755 -d /etc/apt/keyrings
        as_root curl -fsSL "https://download.docker.com/linux/$dist/gpg" -o /etc/apt/keyrings/docker.asc
        as_root chmod a+r /etc/apt/keyrings/docker.asc
        printf 'deb [arch=%s signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/%s %s stable\n' \
          "$(dpkg --print-architecture)" "$dist" "$codename" | root_write /etc/apt/sources.list.d/docker.list
        as_root apt-get update
        if $NEED_DOCKER; then
          as_root env DEBIAN_FRONTEND=noninteractive apt-get install -y docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
        else
          as_root env DEBIAN_FRONTEND=noninteractive apt-get install -y docker-buildx-plugin docker-compose-plugin
        fi
      fi
      ;;
    dnf)
      as_root dnf -y install dnf-plugins-core ca-certificates curl git openssl iproute
      if $NEED_DOCKER || $NEED_COMPOSE; then
        case "$OS_ID" in fedora) repo=fedora ;; rhel) repo=rhel ;; *) repo=centos ;; esac
        url="https://download.docker.com/linux/$repo/docker-ce.repo"
        # dnf5 (Fedora 41+) and dnf4 spell this differently.
        if $DRY; then as_root dnf config-manager addrepo --from-repofile="$url"
        elif ! "${SUDO[@]}" dnf config-manager addrepo --from-repofile="$url" 2>/dev/null; then
          "${SUDO[@]}" dnf config-manager --add-repo "$url"
        fi
        if $NEED_DOCKER; then
          as_root dnf -y install docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
        else
          as_root dnf -y install docker-buildx-plugin docker-compose-plugin
        fi
      fi
      ;;
    pacman)
      # If this fails on an out-of-date package database, run "pacman -Syu" first.
      as_root pacman -S --needed --noconfirm docker docker-compose docker-buildx git openssl curl iproute2
      ;;
    zypper)
      as_root zypper --non-interactive install docker docker-compose docker-buildx git openssl curl iproute2
      ;;
  esac
  if ! $DRY; then
    command -v docker >/dev/null || die "docker is still missing after the install"
    compose_ok || die "docker compose $MIN_COMPOSE or newer is still missing (found: $(docker compose version --short 2>/dev/null || echo none))"
    say "${G}Prerequisites installed.${N}"
  fi
fi

if command -v systemctl >/dev/null && [[ -d /run/systemd/system ]]; then
  if $DRY || ! systemctl is-active --quiet docker || ! systemctl is-enabled --quiet docker 2>/dev/null; then
    note "Starting the Docker service and enabling it at boot."
    as_root systemctl enable --now docker
  fi
fi

DOCKER_GROUP_ADDED=no
if [[ "$TARGET_USER" != root ]] && ! id -nG "$TARGET_USER" | tr ' ' '\n' | grep -qx docker; then
  say
  say "$TARGET_USER is not in the docker group, so docker commands need sudo."
  note "Membership is root-equivalent on this host. It takes effect at the next login."
  if confirm "Add $TARGET_USER to the docker group?" n; then
    getent group docker >/dev/null || as_root groupadd docker
    as_root usermod -aG docker "$TARGET_USER"
    DOCKER_GROUP_ADDED=yes
  fi
fi

# This shell does not get a new group until the next login: use sudo for
# Docker unless it already works without.
DOCKER_AS=()
if [[ $EUID -ne 0 ]] && ! $DRY && ! docker info >/dev/null 2>&1; then DOCKER_AS=(sudo); fi

# =========================================================================
step "3/5  Instance files (docker/.env)"
# =========================================================================
BACKUP=""
backup_env() {
  [[ -f "$ENV_FILE" && -z "$BACKUP" ]] || return 0
  BACKUP="$ENV_FILE.bak-$(date +%Y%m%d-%H%M%S)"
  if $DRY; then note "[dry-run] back up docker/.env to $BACKUP"; return 0; fi
  cp -p "$ENV_FILE" "$BACKUP"
  chmod 600 "$BACKUP"
  note "Backed up the previous docker/.env to $BACKUP"
}

# Edits go to WORK; outside a dry run that is docker/.env itself.
WORK="$ENV_FILE"
if $KEEP_ENV; then
  say "Keeping the existing docker/.env."
else
  backup_env
  # Built next to docker/.env and moved into place; a dry run uses a temp file.
  if $DRY; then WORK="$(mktemp)"; else WORK="$(mktemp "$DOCKER_DIR/.env.new.XXXXXX")"; fi
  TMP_FILES+=("$WORK")
  cp "$ENV_EXAMPLE" "$WORK"
  set_env "$WORK" AGENTFLOW_ADMIN_PASSWORD "$(squote "$ADMIN_PASSWORD")"
  if [[ -n "$API_KEY" ]]; then set_env "$WORK" ANTHROPIC_API_KEY "$(squote "$API_KEY")"; fi
  set_env "$WORK" AGENTFLOW_PORT "$PORT"
  if [[ -n "$BASE_URL" ]]; then set_env "$WORK" AGENTFLOW_BASE_URL "$(squote "$BASE_URL")"; fi
  set_env "$WORK" AGENTFLOW_WORKERS "$WORKERS"
  if ! $DRY; then
    mv "$WORK" "$ENV_FILE"
    chmod 600 "$ENV_FILE"
    give_to "$REPO_OWNER" "$REPO_GROUP" "$ENV_FILE"
    WORK="$ENV_FILE"
    rm -f "$ANSWERS"
    say "${G}Wrote docker/.env${N} (mode 600) from docker/.env.example; the saved answers were removed."
  else
    note "[dry-run] would write docker/.env from docker/.env.example (see step 4 for the preview)."
  fi
fi

# =========================================================================
step "4/5  LAN access (optional)"
# =========================================================================
detect_lan
LAN=no FIREWALL_NOTE="none"
HOST_NET=false
grep -Eq '^[[:space:]]*network_mode:[[:space:]]*"?host"?' "$COMPOSE_FILE" && HOST_NET=true

# set_bind ADDR : set AGENTFLOW_BIND_ADDR in the new or kept docker/.env.
set_bind() {
  if $DRY && $KEEP_ENV; then note "[dry-run] set AGENTFLOW_BIND_ADDR=$1 in docker/.env"; return 0; fi
  if $KEEP_ENV; then backup_env; fi
  set_env "$WORK" AGENTFLOW_BIND_ADDR "$1"
  if ! $DRY; then give_to "$REPO_OWNER" "$REPO_GROUP" "$WORK"; fi
}

open_firewall() { # $1 = port
  local p="$1" src="${LAN_NET:-}"
  if command -v ufw >/dev/null && "${SUDO[@]}" ufw status 2>/dev/null | grep -q '^Status: active'; then
    if [[ -n "$src" ]]; then as_root ufw allow from "$src" to any port "$p" proto tcp
    else as_root ufw allow "$p/tcp"; fi
    FIREWALL_NOTE="ufw: allowed tcp/$p from ${src:-anywhere}"
  elif command -v firewall-cmd >/dev/null && "${SUDO[@]}" firewall-cmd --state >/dev/null 2>&1; then
    if [[ -n "$src" ]]; then
      as_root firewall-cmd --permanent --add-rich-rule="rule family=ipv4 source address=$src port port=$p protocol=tcp accept"
    else
      as_root firewall-cmd --permanent --add-port="$p/tcp"
    fi
    as_root firewall-cmd --reload
    FIREWALL_NOTE="firewalld: allowed tcp/$p from ${src:-anywhere} (permanent)"
  else
    FIREWALL_NOTE="no active ufw or firewalld found; nothing changed"
  fi
  note "Firewall: $FIREWALL_NOTE"
}

if ! $HOST_NET; then
  say "By default the web interface is reachable from this machine only, for a"
  say "reverse proxy (HTTPS) on the same host."
fi
say "LAN access serves it over plain HTTP: passwords and sessions cross the"
say "network unencrypted."
[[ -n "$LAN_IP" ]] && note "This machine's LAN address: $LAN_IP${LAN_NET:+ (network $LAN_NET)} on $LAN_IF"

if $HOST_NET; then
  # Host networking: the app listens on :8080 on every interface and
  # AGENTFLOW_PORT has no effect; only a firewall limits who reaches it.
  PORT=8080
  warn "docker/compose.yaml uses network_mode: host, so Copperforge already listens on every interface (port 8080). Only a firewall limits access."
  LAN="no (but host networking listens on every interface; firewall unchanged)"
  if confirm "Allow the LAN through the firewall to port 8080?" n; then
    LAN=yes
    if $DRY; then as_root "(open tcp/8080 for ${LAN_NET:-the LAN} in ufw or firewalld, whichever is active)"; else open_firewall 8080; fi
  fi
elif grep -q 'AGENTFLOW_BIND_ADDR' "$COMPOSE_FILE"; then
  warn "Docker publishes ports past ufw and firewalld, so this opens port $PORT on every network this machine is on, not only the LAN."
  if confirm "Allow LAN access to the web interface?" n; then
    LAN=yes
    set_bind 0.0.0.0
    FIREWALL_NOTE="not changed (Docker-published ports bypass ufw and firewalld)"
  elif [[ "$(env_get "$WORK" AGENTFLOW_BIND_ADDR)" =~ ^(0\.0\.0\.0|::|\[::\])$ ]]; then
    set_bind 127.0.0.1
    note "docker/.env published the port on all interfaces; set back to 127.0.0.1."
  fi
else
  warn "docker/compose.yaml has no AGENTFLOW_BIND_ADDR in its port mapping (an older checkout?)."
  note "For LAN access, change \"127.0.0.1:\${AGENTFLOW_PORT:-8080}:8080\" there to \"\${AGENTFLOW_BIND_ADDR:-127.0.0.1}:\${AGENTFLOW_PORT:-8080}:8080\" and run this again."
fi

if $DRY && ! $KEEP_ENV; then
  say
  say "docker/.env that would be written (settings only, secrets masked):"
  grep -v '^[[:space:]]*#' "$WORK" | grep -v '^[[:space:]]*$' \
    | sed -E "s/^((AGENTFLOW_ADMIN_PASSWORD|ANTHROPIC_API_KEY)=).+/\1'********'/" | sed 's/^/        /'
fi

# =========================================================================
step "5/5  Start and summary"
# =========================================================================
STARTED="not started"
if confirm "Build and start Copperforge now? (builds the image and runs the test suite: several minutes)" y; then
  if $DRY; then
    printf '%s    [dry-run] %s%s\n' "$D" "${DOCKER_AS[*]:+${DOCKER_AS[*]} }$DOCKER_DIR/up.sh" "$N"
    STARTED="(dry run)"
  elif "${DOCKER_AS[@]}" "$DOCKER_DIR/up.sh"; then
    STARTED="running"
  else
    STARTED="FAILED (see the output above; fix it, then run docker/up.sh)"
    warn "Starting failed."
  fi
fi

local_url="http://127.0.0.1:$PORT"
lan_url=""
[[ $LAN == yes && -n "$LAN_IP" ]] && lan_url="http://$LAN_IP:$PORT"
# The summary's commands are for TARGET_USER: sudo unless they can use Docker.
docker_prefix="sudo "
if [[ "$TARGET_USER" == root || $DOCKER_GROUP_ADDED == yes ]] || id -nG "$TARGET_USER" | tr ' ' '\n' | grep -qx docker; then
  docker_prefix=""
fi

summary() {
  cat <<EOF
Copperforge install summary
===========================
Written by scripts/install.sh on $(date '+%Y-%m-%d %H:%M %Z') for $TARGET_USER.

Status:        $STARTED
Checkout:      $REPO
Configuration: $ENV_FILE (mode 600; holds the admin password and API key)${BACKUP:+
Previous .env: $BACKUP}

Web interface: $local_url  (on this machine)${lan_url:+
LAN:           $lan_url  (plain HTTP)}
Public URL:    ${BASE_URL:-not set (derived from each request)}
Sign in:       leave the user name blank; the password is AGENTFLOW_ADMIN_PASSWORD
               in docker/.env$([[ $PW_GENERATED == yes ]] && echo " (generated by the installer)")
API key:       $(if $KEEP_ENV; then echo "as in the existing docker/.env"; elif [[ -n "$API_KEY" ]]; then echo "set in docker/.env"; else echo "not set: add it under Settings after signing in"; fi)
LAN access:    $LAN$([[ $LAN == yes ]] && echo "; firewall: $FIREWALL_NOTE")
Docker group:  $([[ $DOCKER_GROUP_ADDED == yes ]] && echo "$TARGET_USER added; log out and back in to use docker without sudo" || echo "unchanged")

Everyday commands (from $REPO):
  ${docker_prefix}docker/up.sh                                  build and (re)start, wait until healthy
  ${docker_prefix}python3 scripts/manage.py                     admin console: status, logs, update, backup
  ${docker_prefix}docker compose -f docker/compose.yaml logs -f agentflow
  ${docker_prefix}docker compose -f docker/compose.yaml stop
  docker/reset.sh deletes ALL data (database, runs, project repositories).

Next steps (docs/deployment.md):
  - HTTPS: put a reverse proxy (Caddy, nginx, Traefik) in front of $local_url
    and set AGENTFLOW_BASE_URL to its public URL.
  - Nodes: enable the runner service (COMPOSE_PROFILES=sandbox, see "Runner service").
  - Updates from the web UI: docker/updater.py --install (see "Updating Copperforge").
EOF
}

if $DRY; then
  say "Summary that would be written to $RESULTS:"
  summary | sed 's/^/    /'
else
  summary >"$RESULTS"
  chmod 600 "$RESULTS"
  give_to "$TARGET_USER" "$TARGET_GROUP" "$RESULTS"
  say "${G}Summary written to $RESULTS${N}"
fi

say
[[ $STARTED == running ]] && say "${B}Copperforge:${N} $local_url${lan_url:+  and  $lan_url}"
if [[ $PW_GENERATED == yes ]] && ! $DRY; then
  say "${B}Generated admin password:${N} $ADMIN_PASSWORD"
  note "Shown once here; it is also AGENTFLOW_ADMIN_PASSWORD in docker/.env. Store it in a password manager."
fi
