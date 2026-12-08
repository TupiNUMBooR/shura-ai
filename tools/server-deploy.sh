#!/usr/bin/env bash
# server-deploy.sh
set -euo pipefail

SCRIPT_NAME="$(basename "$0")"

main() {
  if [[ "${1:-}" == "-h" || "${1:-}" == "--help" ]]; then
    printf 'Usage: %s\nRun from the project root with SSH_ADDRESS and REMOTE_DIR in .env.\nCopies deploy/.env, deploy/compose.yml and deploy/data/client.ovpn, then pulls and restarts Compose services over SSH.\n' "$SCRIPT_NAME"
    return 0
  fi
  [[ $# -eq 0 ]] || error 2 "Unexpected arguments"

  local required
  for required in .env deploy/.env deploy/compose.yml deploy/data/client.ovpn; do
    [[ -f "$required" ]] || error 66 "Missing file: $required"
  done
  source ./.env
  [[ -n "${SSH_ADDRESS:-}" ]] || error 66 "SSH_ADDRESS is required"
  [[ "${REMOTE_DIR:-}" == /* ]] || error 78 "REMOTE_DIR must be an absolute path"

  local remote_dir
  remote_dir=$(shell_quote "$REMOTE_DIR")

  ssh_dir=$(mktemp -d /tmp/shura-deploy.XXXXXXXX)
  ssh_socket="$ssh_dir/ssh"
  trap cleanup EXIT

  log "Connect to $SSH_ADDRESS"
  ssh -M -N -f -o ControlPath="$ssh_socket" -- "$SSH_ADDRESS"

  local -a ssh_opts=(-o ControlMaster=no -o ControlPath="$ssh_socket" -o BatchMode=yes)
  local rsync_ssh="ssh -o ControlMaster=no -o ControlPath=$ssh_socket -o BatchMode=yes"

  log "Create deployment directory"
  ssh "${ssh_opts[@]}" -- "$SSH_ADDRESS" "mkdir -p -- $remote_dir"

  log "Upload Compose, environment and VPN profile"
  rsync -a -s --relative --no-implied-dirs --checksum -e "$rsync_ssh" -- \
    deploy/./.env deploy/./compose.yml deploy/./data/client.ovpn "$SSH_ADDRESS:${REMOTE_DIR%/}/"

  log "Pull images, restart services and follow logs"
  ssh -t "${ssh_opts[@]}" -- "$SSH_ADDRESS" "
    cd $remote_dir || exit
    docker compose -f compose.yml pull || exit
    docker compose -f compose.yml down || exit
    docker compose -f compose.yml up -d || exit
    docker compose -f compose.yml logs -f --tail=200
    exec \"\${SHELL:-/bin/sh}\" -l
  "
}

# region functions

cleanup() {
  ssh -o ControlPath="$ssh_socket" -O exit -- "$SSH_ADDRESS" >/dev/null 2>&1 || true
  rm -f -- "$ssh_socket"
  rmdir -- "$ssh_dir"
}

shell_quote() { printf "'%s'" "${1//\'/\'\\\'\'}"; }
log() { printf '[%s] [%s] %s\n' "$(date -u +%FT%TZ)" "$SCRIPT_NAME" "$*" >&2; }
error() { local code="$1"; shift; log "[ERROR] $*"; exit "$code"; }

# endregion

main "$@"
