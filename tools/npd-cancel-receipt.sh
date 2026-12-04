#!/usr/bin/env bash
set +x
set -euo pipefail

usage() {
  printf 'Usage: %s RECEIPT_ID [mistake|refund]\n' "${0##*/}"
}

if [[ $# -eq 1 && ( $1 == --help || $1 == -h ) ]]; then
  usage
  exit 0
fi

if [[ $# -lt 1 || $# -gt 2 || ! ${1:-} =~ ^[a-zA-Z0-9-]+$ ]]; then
  usage >&2
  exit 2
fi

receipt_id=$1
case "${2-mistake}" in
  mistake) comment='Чек сформирован ошибочно' ;;
  refund) comment='Возврат средств' ;;
  *)
    usage >&2
    exit 2
    ;;
esac

source ./.env
: "${NPD_INN:?NPD_INN is required}"
: "${NPD_DEVICE_ID:?NPD_DEVICE_ID is required}"
: "${NPD_PASSWORD:?NPD_PASSWORD is required}"

api=https://lknpd.nalog.ru/api/v1

request() {
  local path=$1
  shift
  local response status

  if ! response=$(curl -q -sS --connect-timeout 10 --max-time 30 \
    --request POST --write-out $'\n%{http_code}' \
    "$@" "$api$path"); then
    printf 'ERROR POST %s — curl failed\n' "$path" >&2
    return 75
  fi

  status=${response##*$'\n'}
  response=${response%$'\n'*}

  if [[ "$status" != 2[0-9][0-9] ]]; then
    printf 'ERROR POST %s — HTTP %s\n%s\n' "$path" "$status" "$response" >&2
    return 22
  fi

  printf '%s\n' "$response"
}

auth_response=$(printf '%s' "$NPD_PASSWORD" |
  jq -Rs --arg inn "$NPD_INN" --arg device "$NPD_DEVICE_ID" '
    {
      username: $inn,
      password: .,
      deviceInfo: {
        sourceDeviceId: $device,
        sourceType: "WEB",
        appVersion: "1.0.0",
        metaDetails: {}
      }
    }
  ' |
  request /auth/lkfl --json @-)

if ! token=$(jq -er '.token | strings | select(length > 0)' <<<"$auth_response"); then
  printf 'ERROR POST /auth/lkfl — response has no token\n' >&2
  exit 65
fi

now=$(date -u +'%Y-%m-%dT%H:%M:%SZ')
payload=$(jq -n \
  --arg id "$receipt_id" \
  --arg comment "$comment" \
  --arg now "$now" '
    {
      receiptUuid: $id,
      comment: $comment,
      operationTime: $now,
      requestTime: $now,
      partnerCode: null
    }
  ')

if ! response=$(printf 'Authorization: Bearer %s\n' "$token" |
  request /cancel -H @- --json "$payload"); then
  printf 'Проверь статус чека %s перед повторным запуском.\n' "$receipt_id" >&2
  exit 1
fi

if [[ -n "$response" ]]; then
  printf '%s\n' "$response" | jq .
fi
