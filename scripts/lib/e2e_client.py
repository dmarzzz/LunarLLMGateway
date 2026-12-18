#!/usr/bin/env python3
"""e2e_client.py: the user side of scripts/e2e.sh (python3 standard library only).

Subcommands (each prints one JSON result line on stdout and exits 1 when its
assertion fails, with the reason on stderr):

  chat        a non-streamed chat through lunarproxy; asserts HTTP 200,
              non-empty content and the model.
  stream      a streamed chat; asserts >= 2 SSE data chunks, a content delta
              and a final [DONE].
  capprobe    a request whose worst case (max_tokens 1e8) exceeds every lease
              cap; asserts a clean 402 JSON error and no completion, and that
              keyd logged the refusal (402, spending limit) on a lease key.
  keyd-watch  runs in the background while the requests run: polls keyd
              (GET /v1/keys and /v1/keys/{hash}, management key) every 0.2 s
              for every lease in serverd's database and keeps each key's
              latest usage, since settlement deletes the key.
  keyd-usage  asserts keyd-watch saw every lease key through
              GET /v1/keys/{hash} and that their usage sums to > 0; writes
              {hash: usage} to --out.

The prompts of chat, stream and capprobe all carry the canary ($E2E_CANARY), so
the scan for prompt logging covers the success, streaming and refusal paths.
Request and response bodies are never written to disk; results carry only
status codes, counts, lengths and the model name.
"""

import argparse
import json
import os
import re
import sqlite3
import sys
import time
import urllib.error
import urllib.request

TIMEOUT = 300


def post(url, body):
    """POST JSON; returns (status, headers, response object or error body)."""
    req = urllib.request.Request(
        url,
        data=json.dumps(body).encode(),
        headers={"Content-Type": "application/json"},
        method="POST",
    )
    try:
        resp = urllib.request.urlopen(req, timeout=TIMEOUT)
    except urllib.error.HTTPError as err:
        return err.code, err.headers, err.read()
    return resp.status, resp.headers, resp


def done(result, ok, reason=""):
    result["ok"] = ok
    print(json.dumps(result, sort_keys=True))
    if not ok:
        print(f"e2e_client: {reason}", file=sys.stderr)
        sys.exit(1)


def error_code(resp):
    """": CODE" of a JSON error body, which says which leg failed; "" when
    there is none. Never the message, and nothing that is not a plain word."""
    body = resp if isinstance(resp, bytes) else resp.read()
    try:
        error = json.loads(body)["error"]
        code = error.get("code") or error.get("type") or ""
    except (ValueError, KeyError, TypeError, AttributeError):
        return ""
    if not isinstance(code, str) or not re.fullmatch(r"[a-z0-9_]{1,64}", code):
        return ""
    return f": {code}"


def canary():
    value = os.environ.get("E2E_CANARY", "")
    if not value.startswith("e2e-") or len(value) < 20:
        print("e2e_client: E2E_CANARY is not set", file=sys.stderr)
        sys.exit(2)
    return value


def messages(text):
    """A one-message conversation; every prompt carries the canary."""
    return [{"role": "user", "content": f"{text} Reference: CANARY={canary()}"}]


def cmd_chat(args):
    status, _, resp = post(
        args.url + "/v1/chat/completions",
        {"model": args.model, "messages": messages("Reply with the single word OK."), "max_tokens": 32},
    )
    result = {"check": "chat", "status": status}
    if status != 200:
        done(result, False, f"chat status {status}{error_code(resp)}")
    body = json.loads(resp.read())
    choices = body.get("choices") or []
    content = ((choices[0].get("message") or {}).get("content") or "") if choices else ""
    result.update(model=body.get("model", ""), content_chars=len(content.strip()),
                  usage=body.get("usage", {}))
    if not content.strip():
        done(result, False, "empty completion")
    if args.model_prefix not in result["model"]:
        done(result, False, f"reply model {result['model']!r} is not {args.model_prefix}")
    done(result, True)


def cmd_stream(args):
    status, _, resp = post(
        args.url + "/v1/chat/completions",
        {"model": args.model, "messages": messages("Count from one to five in words."),
         "max_tokens": 48, "stream": True},
    )
    result = {"check": "stream", "status": status}
    if status != 200:
        done(result, False, f"stream status {status}{error_code(resp)}")
    chunks = deltas = 0
    done_seen = False
    model = ""
    for raw in resp:
        line = raw.decode("utf-8", "replace").strip()
        if not line.startswith("data:"):
            continue
        data = line[len("data:"):].strip()
        if data == "[DONE]":
            done_seen = True
            break
        chunks += 1
        try:
            event = json.loads(data)
        except ValueError:
            continue
        model = event.get("model", model)
        for choice in event.get("choices") or []:
            if (choice.get("delta") or {}).get("content"):
                deltas += 1
    result.update(chunks=chunks, content_deltas=deltas, done=done_seen, model=model)
    if chunks < 2 or deltas < 1 or not done_seen:
        done(result, False, "stream lacks chunks, content or [DONE]")
    if args.model_prefix not in model:
        done(result, False, f"stream model {model!r} is not {args.model_prefix}")
    done(result, True)


def keyd_refusal(log_path, offset, server_db):
    """The lease key prefix of a spending-limit 402 that keyd logged after
    offset, or "" when none shows up within 5 s."""
    deadline = time.monotonic() + 5
    while True:
        with open(log_path, "rb") as log:
            log.seek(offset)
            lines = log.read().splitlines()
        prefixes = {h[:8] for h in lease_hashes(server_db)}
        for line in lines:
            try:
                event = json.loads(line)
            except ValueError:
                continue
            if isinstance(event, dict) and event.get("msg") == "rejected" and event.get("status") == 402 \
                    and event.get("reason", "").startswith("key spending limit would be exceeded") \
                    and event.get("key") in prefixes:
                return event["key"]
        if time.monotonic() >= deadline:
            return ""
        time.sleep(0.2)


def cmd_capprobe(args):
    log_offset = os.path.getsize(args.keyd_log)
    status, headers, resp = post(
        args.url + "/v1/chat/completions",
        {"model": args.model, "messages": messages("Write a very long story."),
         "max_tokens": 100_000_000},
    )
    result = {"check": "cap-refusal", "status": status}
    raw = resp if isinstance(resp, bytes) else resp.read()
    try:
        body = json.loads(raw)
    except ValueError:
        body = None
    message = ""
    if isinstance(body, dict):
        err = body.get("error")
        message = (err.get("message", "") if isinstance(err, dict) else str(err or ""))
    result.update(json=isinstance(body, dict), message=message[:160],
                  content_type=(headers.get("Content-Type", "") if headers else ""))
    # 402 exactly: another 4xx (bad request, auth, rate limit) is no cap refusal.
    if status != 402:
        done(result, False, f"cap probe status {status}, want 402")
    if not isinstance(body, dict) or "error" not in body:
        done(result, False, "cap probe answer is not a JSON error")
    if body.get("choices"):
        done(result, False, "cap probe returned a completion")
    # The client only sees a generic message; keyd's log names the reason.
    result["keyd_key"] = keyd_refusal(args.keyd_log, log_offset, args.server_db)
    if not result["keyd_key"]:
        done(result, False, "keyd logged no spending-limit refusal on a lease key")
    done(result, True)


def lease_hashes(server_db):
    db = sqlite3.connect(f"file:{server_db}?mode=ro", uri=True)
    try:
        return [row[0] for row in db.execute(
            "SELECT key_hash FROM openrouter_leases WHERE key_hash IS NOT NULL ORDER BY issued_at")]
    finally:
        db.close()


def keyd_token(path):
    with open(path) as env:
        for line in env:
            if line.startswith("KEYD_MANAGEMENT_KEY="):
                return line.strip().split("=", 1)[1]
    print("e2e_client: no KEYD_MANAGEMENT_KEY", file=sys.stderr)
    sys.exit(2)


def cmd_keyd_watch(args):
    """Poll keyd until --stop-file exists, recording each lease key's latest
    usage (GET /v1/keys and /v1/keys/{hash}) before settlement deletes it."""
    token = keyd_token(args.keyd_env)

    def get(path):
        req = urllib.request.Request(args.keyd + path, headers={"Authorization": "Bearer " + token})
        with urllib.request.urlopen(req, timeout=5) as resp:
            return json.loads(resp.read())

    seen = {}
    deadline = time.monotonic() + args.timeout
    while True:
        stopping = os.path.exists(args.stop_file) or time.monotonic() >= deadline
        try:
            hashes = lease_hashes(args.server_db)
            listed = {k["hash"]: float(k["usage"]) for k in get("/v1/keys").get("data", [])}
            for h in hashes:
                entry = seen.setdefault(h, {})
                if h in listed:
                    entry["usage"], entry["listed"] = listed[h], True
                try:
                    entry["usage"] = float(get("/v1/keys/" + h)["data"]["usage"])
                    entry["got"] = True
                except urllib.error.HTTPError:
                    pass  # settled and deleted: keep the last value seen
        except (OSError, sqlite3.Error, ValueError, KeyError):
            pass
        tmp = args.out + ".tmp"
        with open(tmp, "w") as out:
            json.dump(seen, out, indent=2, sort_keys=True)
        os.replace(tmp, args.out)
        if stopping:
            return
        time.sleep(0.2)


def cmd_keyd_usage(args):
    hashes = lease_hashes(args.server_db)
    result = {"check": "keyd-usage", "leases": len(hashes), "hashes": [h[:12] for h in hashes]}
    if not hashes:
        done(result, False, "serverd recorded no lease")
    with open(args.snapshot) as f:
        seen = json.load(f)
    usage = {}
    for h in hashes:
        entry = seen.get(h) or {}
        if not entry.get("got") or "usage" not in entry:
            done(result, False, f"keyd's GET /v1/keys/{{hash}} never showed lease key {h[:12]}")
        usage[h] = entry["usage"]
    with open(args.out, "w") as out:
        json.dump(usage, out, indent=2, sort_keys=True)
    total = sum(usage.values())
    result.update(usage_usd=total, listed=sum(1 for h in hashes if seen[h].get("listed")))
    if total <= 0:
        done(result, False, "keyd recorded no usage on the lease keys")
    done(result, True)


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = parser.add_subparsers(dest="cmd", required=True)
    for name in ("chat", "stream", "capprobe"):
        p = sub.add_parser(name)
        p.add_argument("--url", required=True, help="lunarproxy base URL (no /v1)")
        p.add_argument("--model", required=True)
        p.add_argument("--model-prefix", default="qwen2.5")
        if name == "capprobe":
            p.add_argument("--keyd-log", required=True, help="run/logs/keyd.log")
            p.add_argument("--server-db", required=True)
    p = sub.add_parser("keyd-watch")
    p.add_argument("--keyd", required=True, help="keyd base URL")
    p.add_argument("--keyd-env", required=True, help="run/secrets/keyd.env")
    p.add_argument("--server-db", required=True)
    p.add_argument("--out", required=True, help="snapshot JSON, rewritten every poll")
    p.add_argument("--stop-file", required=True)
    p.add_argument("--timeout", type=int, default=900)
    p = sub.add_parser("keyd-usage")
    p.add_argument("--snapshot", required=True, help="keyd-watch output")
    p.add_argument("--server-db", required=True)
    p.add_argument("--out", required=True, help="{key_hash: usage_usd}")
    args = parser.parse_args()
    {"chat": cmd_chat, "stream": cmd_stream, "capprobe": cmd_capprobe,
     "keyd-watch": cmd_keyd_watch, "keyd-usage": cmd_keyd_usage}[args.cmd](args)


if __name__ == "__main__":
    main()
