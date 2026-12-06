#!/bin/sh
# Install or update OpenRDS. Run it from a checkout, or straight from the web:
#   curl -fsSL https://raw.githubusercontent.com/kerjakuyco/openrds/main/install.sh | sh
# Settings, all optional:
#   OPENRDS_YES=1        accept every question it asks
#   OPENRDS_DIR          where a downloaded copy goes (default ~/openrds)
#   OPENRDS_PUBLIC=1|0   open the console at https:// and the server's address,
#                        or keep it private, without asking; also on updates
#   OPENRDS_PUBLIC_IP    the server's public address, when it can't be found
#   OPENRDS_CHANNEL      stable, the default: the newest release; or main: every
#                        change on main. Updates keep following the one chosen.
set -eu

REPO="https://github.com/kerjakuyco/openrds"
say() { printf '%s\n' "$*"; }
step() { printf '\n==> %s\n' "$*"; }
die() { printf '\nOpenRDS was not installed: %s\n' "$*" >&2; exit 1; }

# Ask on the terminal, which works even when this script arrives through a pipe.
ask() {
  [ "${OPENRDS_YES:-}" = 1 ] && return 0
  ( : < /dev/tty ) 2>/dev/null || return 1 # no terminal, as in CI
  printf '%s [Y/n] ' "$1" > /dev/tty
  read -r answer < /dev/tty || return 1
  case "$answer" in "" | y | Y | yes | Yes | YES) return 0 ;; *) return 1 ;; esac
}

# A line typed on the terminal, in $reply.
prompt() {
  reply=""
  ( : < /dev/tty ) 2>/dev/null || return 1
  printf '%s ' "$1" > /dev/tty
  read -r reply < /dev/tty || return 1
}

os=$(uname -s)
# Run as a file, the script may sit in a checkout. Piped from curl ($0 is the
# shell), it always fetches, even when started inside ~/openrds.
case "$0" in
  *install.sh) here=$(cd "$(dirname "$0")" 2>/dev/null && pwd) || here=$(pwd) ;;
  *) here=/nonexistent ;;
esac

# 1. Fetch the source when this script was downloaded on its own. OpenRDS
#    updates itself with git, so the installer adds git when it's missing. It
#    installs the newest release, or the newest change on main for the main
#    channel. The channel goes into the checkout's git config, where the
#    console reads it, so updates from the console follow it too.
case "${OPENRDS_CHANNEL:-}" in
  "" | stable | main) ;;
  *) die "OPENRDS_CHANNEL is stable or main." ;;
esac

# Move a checkout to the version its channel offers. A new one ($2 = new) is
# set to it; one already installed only moves forward.
to_version() {
  [ -z "${OPENRDS_CHANNEL:-}" ] || git -C "$1" config openrds.channel "$OPENRDS_CHANNEL"
  # A checkout an older installer made with --depth 1 gets its history, without
  # the files of old commits, so git can tell which releases come before it.
  if [ "$(git -C "$1" rev-parse --is-shallow-repository)" = true ]; then
    git -C "$1" fetch --quiet --tags --force --unshallow --filter=blob:none
  else
    git -C "$1" fetch --quiet --tags --force
  fi
  target="@{upstream}"
  name="the newest change on main"
  if [ "$(git -C "$1" config openrds.channel || true)" != main ]; then
    tag=$(git -C "$1" tag --list 'v*' --merged "@{upstream}" --sort=-v:refname | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | head -n 1 || true)
    if [ -n "$tag" ]; then
      target=$tag name=$tag
    else
      say "No release of OpenRDS is out yet, so this is the newest change on main."
    fi
  fi
  if [ "${2:-}" = new ]; then
    git -C "$1" reset --quiet --hard "$target"
  elif git -C "$1" merge-base --is-ancestor HEAD "$target"; then
    git -C "$1" merge --quiet --ff-only "$target"
  else
    say "The copy in $1 is newer than $name, so it stays as it is."
  fi
}

if [ ! -f "$here/compose.yaml" ]; then
  dir="${OPENRDS_DIR:-$HOME/openrds}"
  if ! command -v git >/dev/null 2>&1 && [ "$os" = Linux ] && command -v apt-get >/dev/null 2>&1 &&
    ask "Install git, which OpenRDS uses to update itself?"; then
    step "Installing git"
    if [ "$(id -u)" -eq 0 ]; then
      apt-get update -qq && apt-get install -y -qq git >/dev/null
    else
      sudo apt-get update -qq && sudo apt-get install -y -qq git >/dev/null
    fi
  fi
  if [ -d "$dir/.git" ] && command -v git >/dev/null 2>&1; then
    step "Updating OpenRDS in $dir"
    to_version "$dir"
  elif [ -f "$dir/compose.yaml" ] && command -v git >/dev/null 2>&1; then
    # A copy downloaded without git becomes a checkout, so it can update itself.
    # Files it doesn't have from git, such as compose.override.yaml, stay.
    step "Updating OpenRDS in $dir"
    rm -rf "$dir/.openrds-clone"
    git clone --quiet --filter=blob:none --no-checkout "$REPO.git" "$dir/.openrds-clone"
    mv "$dir/.openrds-clone/.git" "$dir/.git"
    rmdir "$dir/.openrds-clone"
    to_version "$dir" new
  elif command -v git >/dev/null 2>&1; then
    step "Downloading OpenRDS into $dir"
    # Every commit, without the files of old ones: small, and git can tell
    # which version comes after which.
    git clone --quiet --filter=blob:none --no-checkout "$REPO.git" "$dir"
    to_version "$dir" new
  else
    command -v curl >/dev/null 2>&1 || die "install git or curl first, then run this again."
    step "Downloading OpenRDS into $dir"
    ref=heads/main
    if [ "${OPENRDS_CHANNEL:-}" != main ]; then
      # GitHub sends /releases/latest on to the newest release's page.
      latest=$(curl -fsSLI -o /dev/null -w '%{url_effective}' "$REPO/releases/latest" 2>/dev/null || true)
      case "${latest##*/}" in v[0-9]*) ref="tags/${latest##*/}" ;; esac
    fi
    mkdir -p "$dir"
    curl -fsSL "$REPO/archive/refs/$ref.tar.gz" | tar -xz -C "$dir" --strip-components 1
    case "$ref" in tags/*) printf '%s\n' "${ref#tags/}" > "$dir/.version" ;; esac # for the build, without git
  fi
  exec sh "$dir/install.sh"
fi
cd "$here"

# 2. Docker, installed for you on Linux if it is missing.
if ! command -v docker >/dev/null 2>&1; then
  [ "$os" = Linux ] || die "install Docker Desktop first: https://www.docker.com/products/docker-desktop/"
  say "Docker is not installed on this server."
  ask "Install it now with Docker's official script (get.docker.com)?" ||
    die "install Docker Engine and the Compose plugin, then run this again: https://docs.docker.com/engine/install/"
  command -v curl >/dev/null 2>&1 || die "install curl first, then run this again."
  step "Installing Docker"
  if [ "$(id -u)" -eq 0 ]; then
    curl -fsSL https://get.docker.com | sh
  else
    curl -fsSL https://get.docker.com | sudo sh
  fi
fi

if ! version=$(docker info --format '{{.ServerVersion}}' 2>/dev/null); then
  if [ "$os" = Linux ] && [ "$(id -u)" -ne 0 ] && command -v sudo >/dev/null 2>&1; then
    say "Docker needs administrator rights for this user, so the installer continues with sudo."
    # sudo starts with a clean environment: hand on the settings that are set.
    set --
    for name in OPENRDS_YES OPENRDS_PUBLIC OPENRDS_PUBLIC_IP OPENRDS_PORT OPENRDS_METRICS_INTERVAL OPENRDS_UPDATE_CHECK_INTERVAL OPENRDS_PATCH_CHECK_INTERVAL; do
      eval "[ -n \"\${$name+set}\" ] && set -- \"\$@\" \"$name=\${$name}\"" || true
    done
    exec sudo env "$@" sh "$here/install.sh"
  fi
  die "Docker is not running. Start Docker (or Docker Desktop), then run this again."
fi
if [ "$os" = Linux ]; then
  major=${version%%.*}
  case "$major" in "" | *[!0-9]*) die "could not read the Docker Engine version ($version)." ;; esac
  [ "$major" -ge 28 ] || die "OpenRDS needs Docker Engine 28 or newer; this server has $version. Upgrade: https://docs.docker.com/engine/install/"
fi
docker compose version >/dev/null 2>&1 || die "install the Docker Compose plugin, then run this again: https://docs.docker.com/compose/install/linux/"

# 3. Where the console opens. On a new Linux server the installer offers to
#    open it at https:// and the server's address, so a browser reaches it
#    without an SSH tunnel. The console serves HTTPS itself with a built-in
#    certificate, and a domain with a Let's Encrypt certificate can follow
#    from its settings. The answer goes into compose.override.yaml, which
#    updates keep.
override="$here/compose.override.yaml"
mark="# Written by install.sh"
ours() { [ -f "$override" ] && head -n 1 "$override" | grep -q "^$mark"; }

# The address this server reaches the internet from.
own_address() {
  { ip -4 route get 1.1.1.1 || ip -6 route get 2606:4700:4700::1111; } 2>/dev/null |
    awk '{ for (i = 1; i < NF; i++) if ($i == "src") { print $(i + 1); exit } }'
}
private_address() {
  case "$1" in
    "" | 10.* | 127.* | 169.254.* | 192.168.* | 172.1[6-9].* | 172.2[0-9].* | 172.3[01].* | \
      100.6[4-9].* | 100.[7-9][0-9].* | 100.1[01][0-9].* | 100.12[0-7].* | f[cd]* | fe80:* | ::1) return 0 ;;
  esac
  return 1
}
ip_address() {
  case "$1" in
    *:*) case "$1" in *[!0-9A-Fa-f:.]*) return 1 ;; esac ;;
    *) case "$1" in "" | *[!0-9.]* | .* | *. | *..*) return 1 ;; esac ;;
  esac
}
port_busy() {
  command -v ss >/dev/null 2>&1 || return 1
  ss -ltn 2>/dev/null | awk 'NR > 1 { print $4 }' | grep -Eq "[:.]$1\$"
}

# Write the override for https://$1, on port 443 or else 8443, with port 80
# for Let's Encrypt and redirects when it is free. At an IPv4 address the
# ports take IPv4 only: Docker would pass IPv6 visitors on from its own
# address, which hides theirs from the allowlist, the sign-in limits and the
# audit log.
open_console() {
  host=$1
  bind="0.0.0.0:"
  case "$host" in *:*) host="[$host]"; bind="" ;; esac
  https=443
  if port_busy 443; then
    https=8443
    if port_busy 8443; then
      say "Ports 443 and 8443 are both in use on this server, so the console stays private."
      return 1
    fi
  fi
  url="https://$host"
  [ "$https" = 443 ] || url="$url:$https"
  http=80
  port_busy 80 && http=""
  {
    printf '%s: the console opens at %s.\n' "$mark" "$url"
    printf '# To keep it private again, run: OPENRDS_PUBLIC=0 sh install.sh\n'
    printf 'services:\n  openrds:\n    ports:\n      - "%s%s:8443"\n' "$bind" "$https"
    if [ -n "$http" ]; then printf '      - "%s80:8081"\n' "$bind"; fi
    printf '    environment:\n      OPENRDS_PUBLIC_URL: "%s"\n      OPENRDS_HTTPS_LISTEN: ":8443"\n' "$url"
    if [ -n "$http" ]; then printf '      OPENRDS_HTTP_LISTEN: ":8081"\n'; fi
  } > "$override.new"
  mv "$override.new" "$override"
  if [ -z "$http" ]; then
    say "Port 80 is in use on this server, so a domain can't get a Let's Encrypt certificate later."
  fi
}

if [ "$os" = Linux ]; then
  public=${OPENRDS_PUBLIC:-}
  address=${OPENRDS_PUBLIC_IP:-}
  if [ -z "$public" ] && [ -n "$address" ]; then public=1; fi
  if [ -f "$override" ] && ! ours; then
    if [ -n "$public" ]; then say "compose.override.yaml wasn't written by the installer, so it stays as it is."; fi
  elif [ "$public" = 0 ]; then
    if ours; then
      step "Keeping the console private"
      rm -f "$override"
    fi
  elif ours && [ -z "$address" ]; then
    : # updates keep the address chosen before
  elif [ "$public" != 1 ] && [ "${OPENRDS_YES:-}" != 1 ] && ! ( : < /dev/tty ) 2>/dev/null; then
    : # nobody to ask, as in CI: the console stays private
  elif [ "$public" = 1 ] || ! docker volume inspect openrds_control >/dev/null 2>&1; then
    [ -n "$address" ] || address=$(own_address)
    [ -n "$address" ] || address=$(hostname -I 2>/dev/null | awk '{print $1}')
    step "Console address"
    if [ -n "$address" ] && ! ip_address "$address"; then
      say "OPENRDS_PUBLIC_IP must be an IP address. A domain comes later, from the console's settings."
      address=""
    elif private_address "$address"; then
      say "This server's address, ${address:-unknown}, is private: the internet reaches it through another one."
      address=""
      if [ "$public" != 1 ] && prompt "To open the console from your browser, type the server's public IP address (or press Enter to keep it private):"; then
        if [ -n "$reply" ] && ip_address "$reply" && ! private_address "$reply"; then
          address=$reply
        elif [ -n "$reply" ]; then
          say "That isn't a public IP address, so the console stays private."
        fi
      elif [ "$public" = 1 ]; then
        say "Set OPENRDS_PUBLIC_IP to the server's public IP address; the console stays private for now."
      fi
      [ -n "$address" ] && public=1
    fi
    if [ -n "$address" ] && { [ "$public" = 1 ] || ask "Open the console from your browser at https://$address?"; }; then
      if ours; then docker compose stop openrds >/dev/null 2>&1 || true; fi # its ports aren't in the way
      open_console "$address" || true
    elif [ -n "$address" ]; then
      say "The console stays private. To open it later, run: OPENRDS_PUBLIC=1 sh install.sh"
    fi
  fi
fi

# 4. Build and start. Existing databases, backups and accounts are kept. The
#    commit and its version's name, such as v0.2.0, go into the build, so the
#    console knows which version it runs.
OPENRDS_REVISION=$(git -c safe.directory='*' -C "$here" rev-parse HEAD 2>/dev/null || true)
OPENRDS_VERSION=$(git -c safe.directory='*' -C "$here" describe --tags --match 'v[0-9]*' --exclude 'v*-*' HEAD 2>/dev/null ||
  cat "$here/.version" 2>/dev/null || true)
export OPENRDS_REVISION OPENRDS_VERSION
step "Building OpenRDS (the first time takes a few minutes)"
docker compose --profile helper build --quiet
step "Starting OpenRDS"
docker compose up --detach --wait --wait-timeout 300
local=$(docker compose port openrds 8080)
port=${local##*:}
status=$(docker compose exec -T openrds wget -qO- http://127.0.0.1:8080/api/status 2>/dev/null || true)
url=$(docker compose exec -T openrds printenv OPENRDS_PUBLIC_URL 2>/dev/null || true)
sudo=""
[ -n "${SUDO_USER:-}" ] && sudo="sudo "

printf '\nOpenRDS%s is running.\n\n' "${OPENRDS_VERSION:+ $OPENRDS_VERSION}"
case "$url" in
  https://*)
    say "  Open $url in your browser."
    say "  Your browser warns once about the certificate, because the console made"
    say "  its own. Choose Advanced, then continue to the site."
    say "  For a certificate browsers trust, add a domain under Settings → Domain and HTTPS."
    say "  Can't reach it? Allow TCP ports 443 and 80 in your provider's firewall."
    ;;
  *)
    if [ "$os" = Linux ]; then
      host=$(hostname -I 2>/dev/null | awk '{print $1}')
      user=${SUDO_USER:-$(id -un)}
      say "  From your computer, open a tunnel and keep it running:"
      say "      ssh -N -L $port:127.0.0.1:$port $user@${host:-your-server}"
      say "  Then open http://127.0.0.1:$port in your browser."
      say "  (On this server itself, the address is the same.)"
    else
      say "  Open http://127.0.0.1:$port in your browser."
    fi
    ;;
esac
case "$status" in
  *'"setupCode":true'*)
    code=$(docker compose exec -T openrds openrds setup-code 2>/dev/null || true)
    printf '\nOpen it now and create your administrator account with this setup code:\n\n  %s\n' "${code:-(run: cd $here && ${sudo}docker compose exec openrds openrds setup-code)}"
    ;;
  *'"setup":true'*) printf '\nOpen it now and create your administrator account.\n' ;;
esac
printf '\nNew versions: Settings → Updates in the console, or run this installer again.\n'
printf '\nForgot the administrator password later? From %s run:\n  %sdocker compose exec openrds openrds reset-password YOUR_USERNAME\n' "$here" "$sudo"
