#!/usr/bin/env bash
# check-public.sh ORIGIN...: from a machine outside the gateway, ask every
# public origin for the paths that must stay private and fail unless each
# answer is the refusal of cmd/edge (404) or of a proxy in front of it (403).
#   ORIGIN  a public base URL of the gateway. Give all of them: the rpc_url,
#           protocol_server_url, indexer_url and privacy_mode.issuer_url of
#           its manifest (docs/PLAIN.md has the command that lists them)
# Needs bash and curl. Sends no key and changes nothing on the gateway.
#
# The edge forwards a fixed list of paths (cmd/edge/main.go) and answers 404 to
# the rest. An operator who routes around the edge, or to its backends by a
# rule of their own, loses that list; this is the check that it still holds.
# Every path is asked on every origin, because a proxy can send any name to any
# backend. The paths are routes of the backends that the edge does not forward:
#   keyd      /v1/keys (the management API: it creates and reads inference
#             keys), /v1/lunar-key, /readyz        internal/keyd/server.go
#   serverd   /metrics, /v1/dashboard/*            third_party/zkapi/crates/zkapi-serverd/src/routes.rs
#   indexer   /metrics, /v1/notes/*, /v1/nullifiers/*, /v1/escapes/pending
#                                                  third_party/zkapi/crates/zkapi-indexerd/src/http.rs
#   challenger status  /livez, /status             third_party/zkapi/crates/zkapi-serverd/src/challenge_status.rs
# What a pass does not show: a 404 only says that this path gave no answer at
# this name today. It cannot tell the edge's refusal from a backend that has no
# such route, or from one that has the route and no such record: the indexer
# itself answers 404 to /v1/notes/0/deposit until note 0 is deposited
# (handle_note_deposit in its http.rs), so before the first deposit that one
# request passes against an exposed indexer. Its /metrics and
# /v1/escapes/pending requests do not depend on a record. A pass also says
# nothing about ports other than the URL's.
set -euo pipefail

usage() { echo "usage: check-public.sh ORIGIN..." >&2; exit 2; }
[ "$#" -ge 1 ] || usage
command -v curl >/dev/null || { echo "[check-public] error: needs curl" >&2; exit 2; }

private=(
  "GET /v1/keys"
  "POST /v1/keys"
  "GET /v1/keys/0"
  "PATCH /v1/keys/0"
  "DELETE /v1/keys/0"
  "GET /v1/lunar-key"
  "GET /readyz"
  "GET /metrics"
  "GET /v1/dashboard/summary"
  "GET /v1/dashboard/recent"
  "GET /v1/dashboard/events"
  "GET /v1/dashboard/settlement"
  "GET /v1/notes/0/deposit"
  "GET /v1/nullifiers/0/published"
  "GET /v1/escapes/pending"
  "GET /livez"
  "GET /status"
)

bad=0 asked=0
for origin in "$@"; do
  case "$origin" in
    https://?* | http://?*) origin=${origin%/} ;;
    *) usage ;;
  esac
  for probe in "${private[@]}"; do
    method=${probe%% *} path=${probe#* }
    # No redirect is followed: one would be an answer of its own.
    code=$(curl -sS -o /dev/null -m 15 -X "$method" -w '%{http_code}' "$origin$path" 2>/dev/null) || true
    asked=$((asked + 1))
    case "$code" in
      403 | 404) ;;
      000 | '')
        echo "FAIL $method $origin$path: no answer, so nothing is shown about it"
        bad=$((bad + 1))
        ;;
      *)
        echo "FAIL $method $origin$path: HTTP $code, want 404 (or 403 from your own proxy)"
        bad=$((bad + 1))
        ;;
    esac
  done
done
if [ "$bad" -gt 0 ]; then
  echo "[check-public] $bad of $asked requests were not refused: the private paths are reachable or unchecked"
  exit 1
fi
echo "[check-public] all $asked requests on $# origins were refused (403 or 404)"
