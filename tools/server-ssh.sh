#!/usr/bin/env bash
# server-ssh.sh
set -euo pipefail

# === functions ===
usage() {
  echo "Usage: $0"
  echo "Open a remote shell in the deployment directory."
}

# === help ===
if [[ "${1:-}" == --help || "${1:-}" == -h ]]; then
  usage
  exit 0
fi

# === variables ===
source ./.env

# === checks ===
: "${SSH_ADDRESS:?}"
: "${REMOTE_DIR:?}"

# === main ===
printf -v remote_dir "'%s'" "${REMOTE_DIR//\'/\'\\\'\'}"
exec ssh -t -- "$SSH_ADDRESS" "cd $remote_dir && exec \"\${SHELL:-/bin/sh}\" -i"
