#!/usr/bin/env python3
"""Check both local test paths against the tier-1 Qwen fixture.
Compare reply tokens with metered USD, the issued key with the lease budget,
then each settled charge with the wallet events and balance change.
"""

import argparse
import json
import math
import sqlite3
import sys
import time
import urllib.request


def leases(path, after):
    db = sqlite3.connect(f"file:{path}?mode=ro", uri=True)
    db.row_factory = sqlite3.Row
    try:
        return [dict(r) for r in db.execute(
            "SELECT key_hash, status, usage_usd, spending_limit_usd, charge_applied, api_request_json "
            "FROM openrouter_leases WHERE rowid > ? ORDER BY rowid", (after,))]
    finally:
        db.close()


def wallet(url, token, path):
    req = urllib.request.Request(url + path, headers={"Authorization": "Bearer " + token})
    with urllib.request.urlopen(req, timeout=10) as resp:
        return json.loads(resp.read())


def expected_charge(usage_usd, quote):
    """serverd: usd_to_micro_usd, then NativeBillingQuote::charge_units."""
    if usage_usd is None or not math.isfinite(usage_usd) or usage_usd <= 0:
        return 0
    micro = max(math.ceil(usage_usd * 1_000_000.0), 1)
    numerator = micro * int(quote["units_per_eth"]) * 10 ** int(quote["decimals"])
    denominator = int(quote["answer"]) * 1_000_000
    return numerator // denominator + (1 if numerator % denominator else 0)


def fail(result, reason):
    result["ok"] = False
    result["reason"] = reason
    print(json.dumps(result, sort_keys=True))
    print(f"assert_settlement: {reason}", file=sys.stderr)
    sys.exit(1)


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--server-db", required=True)
    parser.add_argument("--profile", required=True, help="zkapi-clientd config dir (bridge token)")
    parser.add_argument("--wallet", required=True, help="wallet companion base URL")
    parser.add_argument("--after", type=int, required=True, help="last rowid before the run")
    parser.add_argument("--keyd-usage", required=True, help="keyd-watch output")
    parser.add_argument("--replies", nargs="+", required=True, help="successful chat and stream results")
    parser.add_argument("--b0", required=True, type=int, help="private balance before (gwei)")
    parser.add_argument("--charge-floor", required=True, type=int, help="minimum lease bound (gwei)")
    parser.add_argument("--timeout", type=int, default=480)
    args = parser.parse_args()

    with open(f"{args.profile}/config.json") as f:
        token = json.load(f)["zkapi"]["bridge_token"]
    with open(args.keyd_usage) as f:
        keyd_usage = json.load(f)

    result = {"b0_gwei": args.b0}
    # Qwen costs $0.05 / $0.10 per million tokens on the test stack.
    expected_nano = 0
    for path in args.replies:
        with open(path) as f:
            usage = json.load(f).get("usage") or {}
        counts = [usage.get(name) for name in ("prompt_tokens", "completion_tokens")]
        if any(type(n) is not int or n <= 0 for n in counts):
            fail(result, f"{path} has missing or invalid token counts")
        expected_nano += 50 * counts[0] + 100 * counts[1]
    metered_nano = sum(round(k["usage"] * 1e9) for k in keyd_usage.values())
    if metered_nano != expected_nano:
        fail(result, f"keyd charged {metered_nano} nano-USD for {expected_nano} nano-USD of reported tokens")
    result["usage_nano_usd"] = metered_nano
    deadline = time.monotonic() + args.timeout
    while True:
        rows = leases(args.server_db, args.after)
        final = bool(rows) and all(r["status"] == "finalized" and r["charge_applied"] is not None for r in rows)
        total = sum(r["charge_applied"] or 0 for r in rows)
        try:
            status = wallet(args.wallet, token, "/wallet/status")
            events = wallet(args.wallet, token, "/oa/v1/session-events")
        except OSError:
            status, events = {}, {"events": []}
        settled = [e for e in events.get("events", []) if e.get("kind") == "settled"]
        b1 = (status.get("note") or {}).get("current_balance")
        if final and status.get("pending_request") is False and isinstance(b1, int) \
                and len(settled) >= len(rows) and args.b0 - b1 == total:
            break
        if time.monotonic() >= deadline:
            result.update(leases=[(r["key_hash"] or "")[:12] + ":" + r["status"] for r in rows],
                          charge_total_gwei=total, b1_gwei=b1, settled_events=len(settled),
                          pending_request=status.get("pending_request"))
            fail(result, f"settlement incomplete after {args.timeout}s")
        time.sleep(3)

    result.update(lease_count=len(rows), charge_total_gwei=total, b1_gwei=b1,
                  balance_delta_gwei=args.b0 - b1, settled_events=len(settled))
    per_lease = []
    for r in rows:
        h = r["key_hash"]
        if h not in keyd_usage:
            fail(result, "missing keyd snapshot for a lease")
        request = json.loads(r["api_request_json"])
        quote = json.loads(request["payload"])["billing_quote"]
        # Tier 1 authorizes $1, rounded up to whole gwei and back down to micro-USD.
        bound = max(args.charge_floor, expected_charge(1, quote))
        scale = int(quote["units_per_eth"]) * 10 ** int(quote["decimals"])
        limit = (bound * int(quote["answer"]) * 1_000_000 // scale) / 1_000_000
        if request["public_inputs"]["solvency_bound"] != bound:
            fail(result, f"lease {h[:12]} should authorize {bound} gwei")
        if r["spending_limit_usd"] != limit or keyd_usage[h]["limit"] != limit:
            fail(result, f"lease {h[:12]}: both serverd and keyd must issue a limit of {limit} USD")
        if r["usage_usd"] is None or abs(r["usage_usd"] - keyd_usage[h]["usage"]) > 1e-12:
            fail(result, f"lease {h[:12]}: keyd and serverd disagree on usage")
        want = expected_charge(r["usage_usd"], quote)
        per_lease.append({"key": h[:12], "usage_usd": r["usage_usd"], "limit_usd": limit,
                          "bound_gwei": bound, "charge_gwei": r["charge_applied"], "expected_gwei": want})
        if r["charge_applied"] != want:
            fail(result, f"lease {h[:12]}: charge {r['charge_applied']} gwei != rounded usage {want} gwei")
        if not 0 <= r["charge_applied"] <= bound:
            fail(result, f"lease {h[:12]}: charge {r['charge_applied']} outside [0, {bound}]")
    result["leases"] = per_lease
    if total <= 0:
        fail(result, "no charge was settled")
    event_total = sum(int(e["charge_units"]) for e in settled)
    result["session_charge_gwei"] = event_total
    if event_total != total:
        fail(result, f"wallet session charges {event_total} gwei != serverd charges {total} gwei")
    if int(settled[-1]["balance_units"]) != b1:
        fail(result, f"last settled balance {settled[-1]['balance_units']} != wallet balance {b1}")
    if args.b0 - b1 != total:
        fail(result, f"balance delta {args.b0 - b1} gwei != charged {total} gwei")
    result["ok"] = True
    print(json.dumps(result, sort_keys=True))


if __name__ == "__main__":
    main()
