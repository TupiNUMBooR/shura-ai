#!/usr/bin/env bash
# server-deploy.sh
set -euo pipefail

# === functions ===
usage() {
  echo "Usage: $0"
  echo "Deploy and restart services on the remote server."
}

error() {
  echo "Error: $*" >&2
  usage >&2
  exit 2
}

log() {
  printf '\n=== %s ===\n' "$*"
}

cleanup() {
  ssh -o ControlPath="$ssh_socket" -O exit -- "$SSH_ADDRESS" \
    >/dev/null 2>&1 || true
  rm -rf -- "$ssh_dir"
}

# === help ===
if [[ "${1:-}" == --help || "${1:-}" == -h ]]; then
  usage
  exit 0
fi

# === variables ===
source ./.env

files=(deploy/compose.yml)
[[ ! -f deploy/.env ]] || files+=(deploy/.env)

# === checks ===
[[ $# -eq 0 ]] || error "Unexpected arguments"
: "${SSH_ADDRESS:?}"
: "${REMOTE_DIR:?}"
[[ "$REMOTE_DIR" == /* ]] || error "REMOTE_DIR must be an absolute path"
[[ -f deploy/compose.yml ]] || error "Missing deploy/compose.yml"

# === main ===
printf -v remote_dir "'%s'" "${REMOTE_DIR//\'/\'\\\'\'}"

ssh_dir=$(mktemp -d /tmp/server-deploy.XXXXXXXX)
ssh_socket="$ssh_dir/ssh"
trap cleanup EXIT

log "Connect to $SSH_ADDRESS"
ssh -M -N -f -o ControlPath="$ssh_socket" -- "$SSH_ADDRESS"

ssh_opts=(-o ControlMaster=no -o ControlPath="$ssh_socket" -o BatchMode=yes)
rsync_ssh="ssh -o ControlMaster=no -o ControlPath=$ssh_socket -o BatchMode=yes"

log "Create remote directory"
ssh "${ssh_opts[@]}" -- "$SSH_ADDRESS" "mkdir -p -- $remote_dir"

log "Upload deployment files"
rsync -av -s -e "$rsync_ssh" -- \
  "${files[@]}" \
  "$SSH_ADDRESS:${REMOTE_DIR%/}/"

log "Deploy services"
ssh -t "${ssh_opts[@]}" -- "$SSH_ADDRESS" "
  cd $remote_dir || exit

  printf '\n=== Pull images ===\n'
  docker compose pull || exit

  printf '\n=== Stop services ===\n'
  docker compose down --remove-orphans || exit

  printf '\n=== Start services ===\n'
  docker compose up -d || exit

  printf '\n=== Follow logs ===\n'
  docker compose logs -f --tail=200

  exec \"\${SHELL:-/bin/sh}\" -i
"
