package main

import (
	"strconv"
	"strings"
	"time"
)

// -----------------------------------------------------------------------------
// Bootstrap scripts
// -----------------------------------------------------------------------------
//
// These run on the far end, which is assumed to have NOTHING installed beyond
// what the OS ships: ssh, ssh-keygen, and curl (or PowerShell's iwr). No
// bastionhub, no autossh, no admin rights, no package manager. That constraint
// is what makes this usable at a customer site where site IT approves nothing.
//
// Persistence for a device therefore uses systemd's Restart=always (Linux) or
// launchd's KeepAlive (macOS) around plain `ssh -N -R`, with ServerAliveInterval
// doing the dead-peer detection autossh would otherwise provide.

// shellBootstrap returns the sh script served at /j/<code> for unix far ends.
//
// The tail is chosen by shape rather than branched at runtime: a session far
// end never receives the service-installation code, so "closing this window
// leaves nothing behind" is verifiable by reading the script you were asked
// to pipe into a shell.
func shellBootstrap(baseURL string, inv *Invite) string {
	tmpl := shellBootstrapCommon
	keydir, sshArgs := keydirBlockDevice, sshArgsBlock
	switch inv.Shape {
	case shapeSession:
		tmpl += shellBootstrapSessionTail
		keydir = keydirBlockSession
	case shapeAccess:
		tmpl += shellBootstrapAccessTail
		keydir, sshArgs = keydirBlockAccess, ""
	default:
		tmpl += shellBootstrapDeviceTail
	}
	r := strings.NewReplacer(
		"@@BASE@@", baseURL,
		"@@CODE@@", inv.Code,
		"@@NAME@@", shellQuote(inv.Name),
		"@@SHAPE@@", string(inv.Shape),
		"@@POLLS@@", strconv.Itoa(pollsUntil(inv)),
		"@@KEYDIR_BLOCK@@", keydir,
		"@@SSHARGS_BLOCK@@", sshArgs,
	)
	return r.Replace(tmpl)
}

// Where the keypair lives, per shape. A machine receives only its own block —
// shipping the other two would mean an access machine carrying tunnel code it
// will never run, which is exactly the kind of thing that reads as a promise.
const (
	keydirBlockDevice = `KEYDIR="$HOME/.bastionhub-tunnel"
mkdir -p "$KEYDIR"
chmod 700 "$KEYDIR"
KEY="$KEYDIR/id_ed25519"`

	// A session leaves nothing behind: the key dies with the shell.
	keydirBlockSession = `KEYDIR=$(mktemp -d "${TMPDIR:-/tmp}/bastionhub.XXXXXX")
trap 'rm -rf "$KEYDIR"' EXIT INT TERM
mkdir -p "$KEYDIR"
chmod 700 "$KEYDIR"
KEY="$KEYDIR/id_ed25519"`

	// The cert IS the access here, so it has to outlive this script.
	keydirBlockAccess = `KEYDIR="$HOME/.ssh"
mkdir -p "$KEYDIR"
KEY="$KEYDIR/bastionhub-user"`

	sshArgsBlock = `
SSH_ARGS="-N -T -o ExitOnForwardFailure=yes -o ServerAliveInterval=30 -o ServerAliveCountMax=3 -o StrictHostKeyChecking=accept-new -i $KEY -R $PORT:localhost:22 gw-tunnel@$BASTION"
`
)

// pollsUntil returns how many 2-second polls cover the invite's remaining life.
// Hardcoding this would mean a far end giving up while its invite is still
// valid — the failure looks like "timed out" on one end and "never claimed" on
// the other, with nothing actually wrong.
func pollsUntil(inv *Invite) int {
	remaining := time.Until(inv.ExpiresAt)
	if inv.ExpiresAt.IsZero() {
		remaining = defaultInviteTTL
	}
	n := int(remaining/pollInterval) + 15 // a little slack past expiry
	if n < 30 {
		n = 30
	}
	return n
}

const shellBootstrapCommon = `#!/bin/sh
# bastionhub enrollment. Generates a keypair, sends the PUBLIC half for signing,
# and waits for the certificate to come back. The private key never leaves this
# machine.
set -eu

BASE="@@BASE@@"
CODE="@@CODE@@"
NAME=@@NAME@@
SHAPE="@@SHAPE@@"

command -v ssh-keygen >/dev/null 2>&1 || { echo "error: ssh-keygen not found" >&2; exit 1; }
command -v curl       >/dev/null 2>&1 || { echo "error: curl not found" >&2; exit 1; }

@@KEYDIR_BLOCK@@

if [ ! -f "$KEY" ]; then
    echo "Generating a keypair on this machine..."
    ssh-keygen -t ed25519 -N '' -C "bastionhub-$NAME" -f "$KEY" >/dev/null
fi
chmod 600 "$KEY"

echo "Key fingerprint (read this to the operator if they ask):"
ssh-keygen -lf "$KEY.pub" | sed 's/^/    /'
echo

echo "Sending the public key..."
if ! curl -fsSL -X POST --data-binary "@$KEY.pub" "$BASE/e/$CODE/pubkey" >/dev/null; then
    echo "error: could not submit the public key. The code may be expired or already used." >&2
    exit 1
fi

echo "Waiting for the operator to sign (Ctrl-C to give up)..."
i=0
while : ; do
    i=$((i+1))
    if [ "$i" -gt @@POLLS@@ ]; then echo "error: timed out waiting for a certificate" >&2; exit 1; fi
    RESP=$(curl -fsSL -w '\n%{http_code}' "$BASE/e/$CODE/cert" 2>/dev/null) || { sleep 2; continue; }
    STATUS=$(printf '%s' "$RESP" | tail -n1)
    BODY=$(printf '%s' "$RESP" | sed '$d')
    [ "$STATUS" = "200" ] && break
    sleep 2
done

# Pull fields out of the JSON without requiring jq — the shapes are known and
# fixed, and adding a dependency here would defeat the point of this script.
extract() { printf '%s' "$BODY" | tr ',' '\n' | grep "\"$1\"" | head -n1 | sed 's/.*: *"*//; s/"*[}]*$//'; }
CERT=$(printf '%s' "$BODY" | sed 's/.*"cert" *: *"//; s/".*//' | sed 's/\\n/\n/g')
PORT=$(extract port)
BASTION=$(extract bastion)

printf '%s\n' "$CERT" > "$KEY-cert.pub"
chmod 644 "$KEY-cert.pub"
echo "Certificate received:"
ssh-keygen -Lf "$KEY-cert.pub" | grep -E 'Valid|Principals' -A1 | sed 's/^/    /'
echo

@@SSHARGS_BLOCK@@`

// shellBootstrapSessionTail holds the tunnel in the foreground. Nothing is
// installed, and the key directory is removed by the EXIT trap above.
//
// Deliberately NOT `exec ssh`: exec replaces this shell, which discards the
// trap, and the private key would outlive the session it was minted for.
// Running ssh as a child costs one process and keeps the promise.
const shellBootstrapSessionTail = `
echo "Connecting. Close this window to disconnect; nothing is left on this machine."
ssh $SSH_ARGS || true
rm -rf "$KEYDIR"
echo "Disconnected. Key material removed."
`

// shellBootstrapAccessTail sets this machine up to REACH the fleet rather than
// be reached by it. No tunnel, no service, nothing running: just a gw-user cert
// and an ssh config block, so `ssh -J bastion <host>` works.
const shellBootstrapAccessTail = `
CONF="$HOME/.ssh/config"
mkdir -p "$HOME/.ssh"
chmod 700 "$HOME/.ssh" 2>/dev/null || true

# Replace any block we wrote before, so re-running is idempotent rather than
# appending a second, conflicting Host stanza.
if [ -f "$CONF" ] && grep -q "^Host bastionhub\$" "$CONF"; then
    awk -v h="Host bastionhub" '
        $0 == h {skip=1; next}
        skip && /^Host / {skip=0}
        !skip {print}
    ' "$CONF" > "$CONF.bastionhub.tmp" && mv "$CONF.bastionhub.tmp" "$CONF"
fi

cat >> "$CONF" <<CFG
Host bastionhub
    HostName $BASTION
    User gw-user
    IdentityFile $KEY
    IdentitiesOnly yes
    StrictHostKeyChecking accept-new
CFG
chmod 600 "$CONF"

echo
echo "Done. This machine can now reach the fleet through the bastion."
echo
echo "  Test it:        ssh bastionhub true && echo ok"
echo "  Reach a device: ssh -J bastionhub <user>@localhost -p <port>"
echo
echo "The operator can tell you the port for a given device."
echo
echo "This access expires with the certificate:"
ssh-keygen -Lf "$KEY-cert.pub" | grep -i valid | sed 's/^/    /'
`

// shellBootstrapDeviceTail makes the tunnel survive reboots, using systemd or
// launchd around plain ssh — autossh would be another thing to install.
const shellBootstrapDeviceTail = `
OS=$(uname -s)
if [ "$OS" = "Linux" ] && command -v systemctl >/dev/null 2>&1 && [ "$(id -u)" = "0" ]; then
    cat > /etc/systemd/system/bastionhub-tunnel.service <<UNIT
[Unit]
Description=bastionhub reverse tunnel ($NAME)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=/usr/bin/ssh $SSH_ARGS
Restart=always
RestartSec=10

[Install]
WantedBy=multi-user.target
UNIT
    systemctl daemon-reload
    systemctl enable --now bastionhub-tunnel.service
    echo "Tunnel installed as a systemd service and started."
    echo "  status: systemctl status bastionhub-tunnel"
elif [ "$OS" = "Darwin" ]; then
    PLIST="$HOME/Library/LaunchAgents/com.roselabs.bastionhub-tunnel.plist"
    mkdir -p "$HOME/Library/LaunchAgents"
    cat > "$PLIST" <<PL
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>com.roselabs.bastionhub-tunnel</string>
  <key>ProgramArguments</key><array>
    <string>/usr/bin/ssh</string>$(for a in $SSH_ARGS; do printf '<string>%s</string>' "$a"; done)
  </array>
  <key>KeepAlive</key><true/>
  <key>RunAtLoad</key><true/>
</dict></plist>
PL
    launchctl unload "$PLIST" 2>/dev/null || true
    launchctl load "$PLIST"
    echo "Tunnel installed as a launch agent and started."
else
    echo "Could not install a service automatically (need root+systemd on Linux, or macOS)."
    echo "Run this to hold the tunnel in the foreground:"
    echo "    ssh $SSH_ARGS"
    exit 0
fi

echo
echo "Done. This machine is reachable by the operator as $NAME."
`

// powershellBootstrap returns the PowerShell equivalent for Windows far ends.
func powershellBootstrap(baseURL string, inv *Invite) string {
	r := strings.NewReplacer(
		"@@BASE@@", baseURL,
		"@@CODE@@", inv.Code,
		"@@NAME@@", inv.Name,
		"@@SHAPE@@", string(inv.Shape),
		"@@POLLS@@", strconv.Itoa(pollsUntil(inv)),
	)
	return r.Replace(powershellBootstrapTmpl)
}

const powershellBootstrapTmpl = `# bastionhub enrollment (Windows). Generates a keypair, sends the PUBLIC half
# for signing, waits for the certificate. The private key never leaves this box.
$ErrorActionPreference = "Stop"

$Base  = "@@BASE@@"
$Code  = "@@CODE@@"
$Name  = "@@NAME@@"
$Shape = "@@SHAPE@@"

if (-not (Get-Command ssh-keygen -ErrorAction SilentlyContinue)) {
    Write-Error "ssh-keygen not found. Enable the OpenSSH Client optional feature."
    exit 1
}

if ($Shape -eq "device") { $KeyDir = "$env:USERPROFILE\.bastionhub-tunnel" }
else { $KeyDir = Join-Path $env:TEMP ("bastionhub-" + [guid]::NewGuid().ToString("N").Substring(0,8)) }
New-Item -ItemType Directory -Force -Path $KeyDir | Out-Null
$Key = Join-Path $KeyDir "id_ed25519"

if (-not (Test-Path $Key)) {
    Write-Host "Generating a keypair on this machine..."
    ssh-keygen -t ed25519 -N '""' -C "bastionhub-$Name" -f $Key | Out-Null
}

Write-Host "Key fingerprint (read this to the operator if they ask):"
ssh-keygen -lf "$Key.pub" | ForEach-Object { "    $_" }

Write-Host "Sending the public key..."
$pub = Get-Content "$Key.pub" -Raw
Invoke-RestMethod -Method Post -Uri "$Base/e/$Code/pubkey" -Body $pub | Out-Null

Write-Host "Waiting for the operator to sign (Ctrl-C to give up)..."
$resp = $null
for ($i = 0; $i -lt @@POLLS@@; $i++) {
    try {
        $r = Invoke-WebRequest -Uri "$Base/e/$Code/cert" -UseBasicParsing
        if ($r.StatusCode -eq 200) { $resp = $r.Content | ConvertFrom-Json; break }
    } catch { }
    Start-Sleep -Seconds 2
}
if ($null -eq $resp) { Write-Error "Timed out waiting for a certificate"; exit 1 }

Set-Content -Path "$Key-cert.pub" -Value $resp.cert -NoNewline
Write-Host "Certificate received."

$sshArgs = @("-N","-T","-o","ExitOnForwardFailure=yes","-o","ServerAliveInterval=30",
             "-o","ServerAliveCountMax=3","-o","StrictHostKeyChecking=accept-new",
             "-i",$Key,"-R","$($resp.port):localhost:22","gw-tunnel@$($resp.bastion)")

if ($Shape -ne "device") {
    Write-Host "Connecting. Close this window to disconnect."
    # finally{} is this script's equivalent of the sh EXIT trap: the key must not
    # outlive the session, including when the operator hits Ctrl-C.
    try { & ssh @sshArgs }
    finally {
        Remove-Item -Recurse -Force $KeyDir -ErrorAction SilentlyContinue
        Write-Host "Disconnected. Key material removed."
    }
    exit 0
}

if ($Shape -eq "access") {
    # Reach the fleet rather than be reached by it: no tunnel, just a cert and
    # an ssh config block.
    $conf = "$env:USERPROFILE\.ssh\config"
    New-Item -ItemType Directory -Force -Path "$env:USERPROFILE\.ssh" | Out-Null
    if (Test-Path $conf) {
        # Drop any block we wrote before so re-running stays idempotent.
        $lines = Get-Content $conf; $out = @(); $skip = $false
        foreach ($l in $lines) {
            if ($l -match '^Host bastionhub\s*$') { $skip = $true; continue }
            if ($skip -and $l -match '^Host ') { $skip = $false }
            if (-not $skip) { $out += $l }
        }
        Set-Content -Path $conf -Value $out
    }
    Add-Content -Path $conf -Value @"
Host bastionhub
    HostName $($resp.bastion)
    User gw-user
    IdentityFile $Key
    IdentitiesOnly yes
    StrictHostKeyChecking accept-new
"@
    Write-Host ""
    Write-Host "Done. This machine can now reach the fleet through the bastion."
    Write-Host "  Test it:        ssh bastionhub true"
    Write-Host "  Reach a device: ssh -J bastionhub <user>@localhost -p <port>"
    exit 0
}

# A device that stays: register a scheduled task that runs at startup.
$action  = New-ScheduledTaskAction -Execute "ssh.exe" -Argument ($sshArgs -join " ")
$trigger = New-ScheduledTaskTrigger -AtStartup
$set     = New-ScheduledTaskSettingsSet -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1)
Register-ScheduledTask -TaskName "bastionhub-tunnel" -Action $action -Trigger $trigger -Settings $set -Force | Out-Null
Start-ScheduledTask -TaskName "bastionhub-tunnel"
Write-Host "Tunnel installed as a scheduled task and started."
Write-Host "Done. This machine is reachable by the operator as $Name."
`

// shellQuote wraps s in single quotes for safe interpolation into /bin/sh.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
