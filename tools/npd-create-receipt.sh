#!/usr/bin/env bash
# tools/npd-create-receipt.sh
set +x
set -euo pipefail

usage() {
  printf 'Usage: %s AMOUNT_RUB CREDITS\n' "${0##*/}"
}

if [[ $# -eq 1 && ( $1 == --help || $1 == -h ) ]]; then
  usage
  exit 0
fi

if [[ $# -ne 2 ||
      ! ${1:-} =~ ^(0|[1-9][0-9]*)(\.[0-9]{1,2})?$ ||
      ! ${1:-} =~ [1-9] ||
      ! ${2:-} =~ ^[1-9][0-9]*$ ]]; then
  usage >&2
  exit 2
fi

amount=$1
credits=$2
payment_type=${NPD_PAYMENT_TYPE:-}
operation_time=${NPD_OPERATION_TIME:-}

source ./.env

: "${NPD_INN:?NPD_INN is required}"
: "${NPD_DEVICE_ID:?NPD_DEVICE_ID is required}"
: "${NPD_PASSWORD:?NPD_PASSWORD is required}"

payment_type=${payment_type:-${NPD_PAYMENT_TYPE:-WIRE}}
operation_time=${operation_time:-${NPD_OPERATION_TIME:-}}

case "$payment_type" in
  CASH|WIRE) ;;
  *)
    printf 'ERROR NPD_PAYMENT_TYPE must be CASH or WIRE\n' >&2
    exit 2
    ;;
esac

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
  --arg payment_type "$payment_type" \
  --arg name "Пакет кредитов для ИИ-помощницы «Шура» ($credits кредитов)" \
  --argjson amount "$amount" \
  --arg request_time "$now" \
  --arg operation_time "${operation_time:-$now}" '
    {
      paymentType: $payment_type,
      ignoreMaxTotalIncomeRestriction: false,
      client: {
        contactPhone: null,
        displayName: null,
        incomeType: "FROM_INDIVIDUAL",
        inn: null
      },
      requestTime: $request_time,
      operationTime: $operation_time,
      services: [{name: $name, quantity: 1, amount: $amount}],
      totalAmount: $amount
    }
  ')

if ! receipt=$(printf 'Authorization: Bearer %s\n' "$token" |
  request /income -H @- --json "$payload"); then
  printf 'Проверь список чеков в «Мой налог» перед повторным запуском.\n' >&2
  exit 1
fi

if ! jq -e 'select(.approvedReceiptUuid | strings | length > 0)' <<<"$receipt"; then
  printf 'ERROR POST /income — response has no receipt ID\n' >&2
  printf 'Проверь список чеков в «Мой налог» перед повторным запуском.\n' >&2
  exit 65
fi
