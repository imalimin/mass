#!/bin/sh
set -eu

SUBJECT=""
BODY=""
BODY_SET=0
FORMAT="text"
IDEMPOTENCY_KEY=""

usage() {
  cat >&2 <<'EOF'
Usage: notify.sh --subject <subject> [--body <body>] [--format text|markdown] [--idempotency-key <key>]
If --body is omitted, the message body is read from stdin.
EOF
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --subject)
      [ "$#" -ge 2 ] || { echo "error: --subject requires a value" >&2; exit 2; }
      SUBJECT="$2"
      shift 2
      ;;
    --body)
      [ "$#" -ge 2 ] || { echo "error: --body requires a value" >&2; exit 2; }
      BODY="$2"
      BODY_SET=1
      shift 2
      ;;
    --format)
      [ "$#" -ge 2 ] || { echo "error: --format requires a value" >&2; exit 2; }
      FORMAT="$2"
      shift 2
      ;;
    --idempotency-key)
      [ "$#" -ge 2 ] || { echo "error: --idempotency-key requires a value" >&2; exit 2; }
      IDEMPOTENCY_KEY="$2"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "error: unknown option: $1" >&2
      usage
      exit 2
      ;;
  esac
done

if [ -z "${MASS_API_URL:-}" ] || [ -z "${MASS_RUN_TOKEN:-}" ]; then
  echo "error: MASS_API_URL and MASS_RUN_TOKEN must be set by the MASS runtime" >&2
  exit 1
fi

if [ -z "$SUBJECT" ]; then
  echo "error: --subject is required" >&2
  exit 2
fi

if [ "$BODY_SET" -eq 0 ]; then
  if [ -t 0 ]; then
    echo "error: --body or stdin content is required" >&2
    exit 2
  fi
  BODY="$(cat)"
fi

if [ -z "$BODY" ]; then
  echo "error: body cannot be empty" >&2
  exit 2
fi

if [ "$FORMAT" != "text" ] && [ "$FORMAT" != "markdown" ]; then
  echo "error: --format must be 'text' or 'markdown'" >&2
  exit 2
fi

export MASS_NOTIFY_SUBJECT="$SUBJECT"
export MASS_NOTIFY_BODY="$BODY"
export MASS_NOTIFY_FORMAT="$FORMAT"
export MASS_NOTIFY_IDEM_KEY="$IDEMPOTENCY_KEY"

PAYLOAD=""
if command -v jq >/dev/null 2>&1; then
  PAYLOAD="$(jq -nc \
    --arg subject "$SUBJECT" \
    --arg body "$BODY" \
    --arg format "$FORMAT" \
    '{function: "notify.email", arguments: {subject: $subject, body: $body, format: $format}}')"
  if [ -z "$IDEMPOTENCY_KEY" ]; then
    if command -v sha256sum >/dev/null 2>&1; then
      IDEMPOTENCY_KEY="notify-$(printf '%s\0%s\0%s' "$SUBJECT" "$FORMAT" "$BODY" | sha256sum | awk '{print $1}')"
    elif command -v shasum >/dev/null 2>&1; then
      IDEMPOTENCY_KEY="notify-$(printf '%s\0%s\0%s' "$SUBJECT" "$FORMAT" "$BODY" | shasum -a 256 | awk '{print $1}')"
    fi
  fi
elif command -v python3 >/dev/null 2>&1; then
  PAYLOAD="$(python3 -c '
import json, os
print(json.dumps({
    "function": "notify.email",
    "arguments": {
        "subject": os.environ["MASS_NOTIFY_SUBJECT"],
        "body": os.environ["MASS_NOTIFY_BODY"],
        "format": os.environ["MASS_NOTIFY_FORMAT"],
    },
}, ensure_ascii=False))
')"
  if [ -z "$IDEMPOTENCY_KEY" ]; then
    IDEMPOTENCY_KEY="$(python3 -c '
import hashlib, os
h = hashlib.sha256()
h.update(os.environ["MASS_NOTIFY_SUBJECT"].encode("utf-8"))
h.update(b"\0")
h.update(os.environ["MASS_NOTIFY_FORMAT"].encode("utf-8"))
h.update(b"\0")
h.update(os.environ["MASS_NOTIFY_BODY"].encode("utf-8"))
print("notify-" + h.hexdigest())
')"
  fi
else
  echo "error: either jq or python3 is required to encode JSON safely" >&2
  exit 1
fi

ENDPOINT="${MASS_API_URL%/}/api/v1/functions/invoke"

if [ -n "$IDEMPOTENCY_KEY" ]; then
  RAW_RESP="$(curl -sS -w '\n%{http_code}' \
    -X POST "$ENDPOINT" \
    -H "Authorization: Bearer $MASS_RUN_TOKEN" \
    -H "Content-Type: application/json" \
    -H "Idempotency-Key: $IDEMPOTENCY_KEY" \
    --data-binary "$PAYLOAD")"
else
  RAW_RESP="$(curl -sS -w '\n%{http_code}' \
    -X POST "$ENDPOINT" \
    -H "Authorization: Bearer $MASS_RUN_TOKEN" \
    -H "Content-Type: application/json" \
    --data-binary "$PAYLOAD")"
fi

NL='
'
HTTP_CODE="${RAW_RESP##*"$NL"}"
RESP_BODY="${RAW_RESP%"$NL"*}"

if [ "$HTTP_CODE" -ge 200 ] && [ "$HTTP_CODE" -lt 300 ]; then
  printf '%s\n' "$RESP_BODY"
  exit 0
fi

if command -v jq >/dev/null 2>&1; then
  ERR_CODE="$(printf '%s' "$RESP_BODY" | jq -r '.error.code // .code // "unknown_error"' 2>/dev/null || echo "unknown_error")"
  ERR_MSG="$(printf '%s' "$RESP_BODY" | jq -r '.error.message // .message // "request failed"' 2>/dev/null || echo "request failed")"
  ERR_EFFECT="$(printf '%s' "$RESP_BODY" | jq -r '.error.effect // ""' 2>/dev/null || echo "")"
  if [ -n "$ERR_EFFECT" ]; then
    printf 'notify.email failed (http=%s code=%s effect=%s): %s\n' "$HTTP_CODE" "$ERR_CODE" "$ERR_EFFECT" "$ERR_MSG" >&2
  else
    printf 'notify.email failed (http=%s code=%s): %s\n' "$HTTP_CODE" "$ERR_CODE" "$ERR_MSG" >&2
  fi
elif command -v python3 >/dev/null 2>&1; then
  printf '%s' "$RESP_BODY" | python3 - "$HTTP_CODE" >&2 <<'PY'
import json, sys
code = sys.argv[1]
raw = sys.stdin.read()
try:
    data = json.loads(raw)
    err = data.get("error") if isinstance(data, dict) else None
    if isinstance(err, dict):
        ec = err.get("code", "unknown_error")
        em = err.get("message", "request failed")
        ef = err.get("effect", "")
        if ef:
            print(f"notify.email failed (http={code} code={ec} effect={ef}): {em}")
        else:
            print(f"notify.email failed (http={code} code={ec}): {em}")
    else:
        print(f"notify.email failed (http={code}): {json.dumps(data, ensure_ascii=False)}")
except Exception:
    print(f"notify.email failed (http={code}): {raw.strip()}")
PY
else
  printf 'notify.email failed (http=%s): %s\n' "$HTTP_CODE" "$RESP_BODY" >&2
fi
exit 1
