#!/usr/bin/env python3
"""assert_settlement.py: the settlement and balance checks of scripts/e2e.sh.

Polls serverd's database (read-only) until every lease is finalized with a
charge, and the e2e wallet until it has no pending request and its settled
session events account for every lease. Then asserts, in exact integer gwei:

  * each lease's charge_applied equals serverd's documented rounding of the
    usage keyd reported: micro = max(1, ceil(usage_usd * 1e6)) (0 for no
    usage), gwei = ceil(micro * units_per_eth * 10^decimals / (answer * 1e6))
    with the lease's own billing quote (pricing.rs usd_to_micro_usd,
    native_billing.rs charge_units);
  * usage_usd equals keyd's usage on the same key (snapshot taken before
    settlement deleted the key);
  * the total charge is > 0, each charge <= the vault's request charge cap;
  * the wallet's settled session events sum to the same total, and the
    private balance dropped by exactly that total (B0 - B1).

Prints one JSON line with the values; exit 1 on any failed assertion.
"""

import argparse
import json
import math
import sqlite3
import sys
import time
import urllib.request


def leases(path):
    db = sqlite3.connect(f"file:{path}?mode=ro", uri=True)
    db.row_factory = sqlite3.Row
    try:
        return [dict(r) for r in db.execute(
            "SELECT key_hash, status, usage_usd, charge_applied, api_request_json "
            "FROM openrouter_leases ORDER BY issued_at")]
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


def billing_quote(row):
    request = json.loads(row["api_request_json"])
    return json.loads(request["payload"])["billing_quote"]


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
    parser.add_argument("--keyd-usage", required=True, help="JSON {key_hash: usage_usd}")
    parser.add_argument("--b0", required=True, type=int, help="private balance before (gwei)")
    parser.add_argument("--charge-cap", required=True, type=int, help="request charge cap (gwei)")
    parser.add_argument("--timeout", type=int, default=480)
    args = parser.parse_args()

    with open(f"{args.profile}/config.json") as f:
        token = json.load(f)["zkapi"]["bridge_token"]
    with open(args.keyd_usage) as f:
        keyd_usage = json.load(f)

    result = {"b0_gwei": args.b0}
    deadline = time.monotonic() + args.timeout
    while True:
        rows = leases(args.server_db)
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
        quote = billing_quote(r)
        want = expected_charge(r["usage_usd"], quote)
        per_lease.append({"key": h[:12], "usage_usd": r["usage_usd"], "keyd_usage_usd": keyd_usage.get(h),
                          "charge_gwei": r["charge_applied"], "expected_gwei": want})
        if h not in keyd_usage:
            fail(result, f"lease {h[:12]} has no keyd usage snapshot")
        if r["usage_usd"] is None or abs(r["usage_usd"] - keyd_usage[h]) > 1e-12:
            fail(result, f"lease {h[:12]}: serverd usage {r['usage_usd']} != keyd usage {keyd_usage[h]}")
        if r["charge_applied"] != want:
            fail(result, f"lease {h[:12]}: charge {r['charge_applied']} gwei != rounded usage {want} gwei")
        if not 0 <= r["charge_applied"] <= args.charge_cap:
            fail(result, f"lease {h[:12]}: charge {r['charge_applied']} outside [0, {args.charge_cap}]")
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
