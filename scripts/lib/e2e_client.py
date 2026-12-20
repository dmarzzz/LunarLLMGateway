#!/usr/bin/env python3
"""Local and Tor test requests. Report timings and token counts, never prompt
or completion text. keyd-watch saves usage and limits before settlement deletes
the keys. Every prompt carries the run's unique E2E_CANARY.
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
START = time.monotonic()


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
    result.update(ok=ok, elapsed_ms=round(1000 * (time.monotonic() - START)))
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
        {"model": args.model, "messages": messages("Reply with the single word OK."), "max_tokens": args.max_tokens},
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
         "max_tokens": 48, "stream": True, "stream_options": {"include_usage": True}},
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
        if event.get("usage"):
            result["usage"] = event["usage"]
        for choice in event.get("choices") or []:
            if (choice.get("delta") or {}).get("content"):
                if not deltas:
                    result["first_content_ms"] = round(1000 * (time.monotonic() - START))
                deltas += 1
    result.update(chunks=chunks, content_deltas=deltas, done=done_seen, model=model)
    if chunks < 2 or deltas < 1 or not done_seen:
        done(result, False, "stream lacks chunks, content or [DONE]")
    if not result.get("usage"):
        done(result, False, "stream lacks usage")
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
    status, _, resp = post(
        args.url + "/v1/chat/completions",
        {"model": args.model, "messages": messages("Write a very long story."),
         "max_tokens": 10_100_000},
    )
    result = {"check": "cap-refusal", "status": status}
    raw = resp if isinstance(resp, bytes) else resp.read()
    try:
        body = json.loads(raw)
    except ValueError:
        body = None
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


def lease_hashes(server_db, after=0):
    db = sqlite3.connect(f"file:{server_db}?mode=ro", uri=True)
    try:
        return [row[0] for row in db.execute(
            "SELECT key_hash FROM openrouter_leases WHERE rowid > ? AND key_hash IS NOT NULL", (after,))]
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
            for h in lease_hashes(args.server_db, args.after):
                try:
                    key = get("/v1/keys/" + h)["data"]
                    seen[h] = {"usage": key["usage"], "limit": key["limit"]}
                except urllib.error.HTTPError:
                    pass  # deleted keys keep the last sample
        except (OSError, sqlite3.Error, ValueError, KeyError):
            pass
        tmp = args.out + ".tmp"
        with open(tmp, "w") as out:
            json.dump(seen, out, indent=2, sort_keys=True)
        os.replace(tmp, args.out)
        if stopping:
            return
        time.sleep(0.2)


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = parser.add_subparsers(dest="cmd", required=True)
    for name in ("chat", "stream", "capprobe"):
        p = sub.add_parser(name)
        p.add_argument("--url", required=True, help="lunarproxy base URL (no /v1)")
        p.add_argument("--model", required=True)
        p.add_argument("--model-prefix", default="qwen2.5")
        if name == "chat":
            p.add_argument("--max-tokens", type=int, default=32)
        if name == "capprobe":
            p.add_argument("--keyd-log", required=True, help="run/logs/keyd.log")
            p.add_argument("--server-db", required=True)
    p = sub.add_parser("keyd-watch")
    p.add_argument("--keyd", required=True, help="keyd base URL")
    p.add_argument("--keyd-env", required=True, help="run/secrets/keyd.env")
    p.add_argument("--server-db", required=True)
    p.add_argument("--after", type=int, required=True, help="last rowid before the run")
    p.add_argument("--out", required=True, help="snapshot JSON, rewritten every poll")
    p.add_argument("--stop-file", required=True)
    p.add_argument("--timeout", type=int, default=900)
    args = parser.parse_args()
    {"chat": cmd_chat, "stream": cmd_stream, "capprobe": cmd_capprobe,
     "keyd-watch": cmd_keyd_watch}[args.cmd](args)


if __name__ == "__main__":
    main()
