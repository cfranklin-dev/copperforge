package deploy

import (
	"errors"
	"strings"

	"copperforge/internal/nodeproto"
)

// Cloudflare tunnels (issue #142): cloudflared runs on a node as the
// systemd user service copperforge-cloudflared.service of coppersmith,
// installed and removed by the fixed scripts below through app execs (as
// coppersmith, never root). They interpolate nothing: the pinned version,
// its checksum, the architecture and the tunnel's connector token arrive
// as validated COPPERFORGE_* environment values. The token is written only
// to a 0600 file in coppersmith's home that cloudflared reads
// (--token-file), never to argv, the output or Copperforge's database.

// CloudflaredVersion is the cloudflared release Copperforge installs. A
// bump reinstalls it on every node with a tunnel when its agent connects.
const CloudflaredVersion = "2026.11.2"

// cloudflaredSHA256 are the release's binaries' checksums
// (github.com/cloudflare/cloudflared/releases, verified by download).
var cloudflaredSHA256 = map[string]string{
	"amd64": "56f13335143ec0e22772963290683a84a04114a35ec64cbc794a4d39ff9bb8cf",
	"arm64": "04a7b7f08bce85d56b26ffe1fdbfbb21a074495a363d16f0783c40e25b5c5281",
}

// TunnelService is the user service's unit name.
const TunnelService = "copperforge-cloudflared.service"

// tunnelInstallScript downloads the pinned cloudflared (unless it is
// already there), checks its SHA-256, writes the token file and the user
// unit, and (re)starts the service. The last line it prints is the
// installed version.
const tunnelInstallScript = `umask 077
if [ ! -S "$XDG_RUNTIME_DIR/bus" ]; then
  echo "coppersmith's systemd user session is not running (lingering is off): run the node's setup again (Settings tab)" >&2
  exit 1
fi
ver=$COPPERFORGE_CF_VERSION; arch=$COPPERFORGE_CF_ARCH; sum=$COPPERFORGE_CF_SUM
bin="$HOME/.local/bin/cloudflared"; conf="$HOME/.config/cloudflared"; units="$HOME/.config/systemd/user"
mkdir -p "$HOME/.local/bin" "$conf" "$units"
have=""
if [ -x "$bin" ]; then have=$("$bin" --version 2>/dev/null | awk '{print $3}'); fi
if [ "$have" != "$ver" ]; then
  echo "Downloading cloudflared $ver ($arch)"
  tmp="$bin.download"; rm -f "$tmp"
  url="https://github.com/cloudflare/cloudflared/releases/download/$ver/cloudflared-linux-$arch"
  if command -v curl >/dev/null 2>&1; then curl -fsSL --proto '=https' -o "$tmp" "$url"
  else wget -q -O "$tmp" "$url"; fi
  if ! echo "$sum  $tmp" | sha256sum -c - >/dev/null 2>&1; then rm -f "$tmp"; echo "the cloudflared download does not match its pinned SHA-256" >&2; exit 1; fi
  chmod 0755 "$tmp"; mv -f "$tmp" "$bin"
fi
tok=$COPPERFORGE_TUNNEL_TOKEN
while [ $(( ${#tok} % 4 )) -ne 0 ]; do tok="$tok="; done
rm -f "$conf/copperforge.token"
printf '%s\n' "$tok" > "$conf/copperforge.token"
cat > "$units/` + TunnelService + `" <<'UNIT'
[Unit]
Description=Cloudflare tunnel (managed by Copperforge)
After=network-online.target

[Service]
ExecStart=%h/.local/bin/cloudflared --no-autoupdate tunnel run --token-file %h/.config/cloudflared/copperforge.token
Restart=always
RestartSec=5

[Install]
WantedBy=default.target
UNIT
systemctl --user daemon-reload
systemctl --user enable ` + TunnelService + ` >/dev/null 2>&1
systemctl --user restart ` + TunnelService + `
echo "cloudflared $ver running as the user service ` + TunnelService + `"
echo "version=$ver"
`

// tunnelRemoveScript stops and removes the service, its token and the
// binary. Removing what is already gone is fine.
const tunnelRemoveScript = `if [ -S "$XDG_RUNTIME_DIR/bus" ]; then
  systemctl --user disable --now ` + TunnelService + ` >/dev/null 2>&1 || true
fi
rm -f "$HOME/.config/systemd/user/` + TunnelService + `" "$HOME/.config/cloudflared/copperforge.token" "$HOME/.local/bin/cloudflared"
if [ -S "$XDG_RUNTIME_DIR/bus" ]; then systemctl --user daemon-reload || true; fi
echo "cloudflared removed"
`

// TunnelInstallExec is the app exec that installs cloudflared for a
// tunnel on a node of the given architecture.
func TunnelInstallExec(id, arch, token string) (nodeproto.AppExec, error) {
	sum, ok := cloudflaredSHA256[arch]
	if !ok {
		return nodeproto.AppExec{}, errors.New("cloudflared is not available for the node's architecture " + arch)
	}
	// The connector token is standard base64; its padding is put back by
	// the script, since the exec environment allows no "=" in values.
	tok := strings.TrimRight(token, "=")
	req := nodeproto.AppExec{ID: id, Script: tunnelInstallScript, Timeout: 600, Capture: true, Env: []string{
		"COPPERFORGE_CF_VERSION=" + CloudflaredVersion, "COPPERFORGE_CF_ARCH=" + arch, "COPPERFORGE_CF_SUM=" + sum}}
	if err := req.Validate(); err != nil {
		return nodeproto.AppExec{}, err
	}
	req.Env = append(req.Env, "COPPERFORGE_TUNNEL_TOKEN="+tok)
	if err := req.Validate(); err != nil {
		// Never echo the entry: it holds the token.
		return nodeproto.AppExec{}, errors.New("the tunnel token from Cloudflare has an unexpected form")
	}
	return req, nil
}

// TunnelRemoveExec is the app exec that removes cloudflared from a node.
func TunnelRemoveExec(id string) nodeproto.AppExec {
	return nodeproto.AppExec{ID: id, Script: tunnelRemoveScript, Timeout: 120, Capture: true}
}

// InstalledVersion reads the version line the install script prints.
func InstalledVersion(output string) string {
	for _, l := range strings.Split(output, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), "version="); ok {
			return v
		}
	}
	return ""
}
