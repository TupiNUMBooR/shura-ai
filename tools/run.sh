#!/usr/bin/env bash
# run.sh
set -euo pipefail

echo down
docker compose down --remove-orphans
echo up
docker compose up --build
echo down
docker compose down --remove-orphans
