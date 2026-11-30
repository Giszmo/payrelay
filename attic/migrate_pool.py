#!/usr/bin/env python3
"""One-time ledger migration to sponsor pools. Run while the relay is stopped.

Before pools, a payment was all balance and what a payer's follows used was
debited from that balance. This applies the pool rule to what was already
paid: SHARE of the payments on record becomes the pool, and what follows
already drew counts as drawn from it. Accounts that have a pool are skipped,
so a second run changes nothing.

usage: migrate_pool.py ledger.json [--write]
"""
import json, sys

SHARE = 0.5
path = sys.argv[1]
write = "--write" in sys.argv
led = json.load(open(path))

payers = [k for k, a in led.items() if sum(a.get("payments", {}).values()) > 0 and not a.get("pool_in_msat")]
drawers = [k for k, a in led.items() if sum(a.get("drawn", {}).values()) > 0 and not a.get("drawn_from")]
if not payers:
    print("nothing to migrate"); sys.exit(0)
if len(payers) > 1 and drawers:
    sys.exit("several payers and past draws: who paid which draw is not on record, migrate by hand")

total_before = sum(a.get("balance_msat", 0) + a.get("pool_msat", 0) for a in led.values())
for k in payers:
    a = led[k]
    paid = sum(a["payments"].values())
    pool_in = int(SHARE * paid)
    drawn = sum(sum(led[d]["drawn"].values()) for d in drawers) if len(payers) == 1 else 0
    pool = pool_in - drawn                      # the follows' draws so far came out of the balance
    if pool < 0 or a["balance_msat"] - pool < 0:
        sys.exit(f"{k[:12]}: balance {a['balance_msat']} cannot fund a pool of {pool}")
    a["balance_msat"] -= pool
    a["pool_msat"] = pool
    a["pool_in_msat"] = pool_in
    for d in drawers:
        led[d]["drawn_from"] = {k: sum(led[d]["drawn"].values())}
    print(f"{k[:12]}: paid {paid}, balance {a['balance_msat']}, pool {pool} of {pool_in}, follows drew {drawn}")
total_after = sum(a.get("balance_msat", 0) + a.get("pool_msat", 0) for a in led.values())
assert total_before == total_after, (total_before, total_after)
print(f"money on record unchanged: {total_after} msat")
if write:
    json.dump(led, open(path + ".migrated", "w"), indent=1)
    print("wrote", path + ".migrated")
