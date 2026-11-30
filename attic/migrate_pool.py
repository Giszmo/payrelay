#!/usr/bin/env python3
"""One-time ledger migration to sponsor pools. Run while the relay is stopped.

Before pools, a payment was all balance and what a payer's follows used was
debited from that balance. This applies the pool rule to what one payer
already paid: SHARE of its payments on record becomes its pool, and what its
follows drew from its balance counts as drawn from that pool.

Each payer is named on the command line, because taking half of a balance
back is the operator's decision per account. A payer that is not named keeps
its whole balance and has no pool until its next top-up. Accounts that have a
pool are skipped, so a second run changes nothing.

usage: migrate_pool.py ledger.json <payer hex or prefix> [...] [--write]
"""
import json, sys

SHARE = 0.5
args = [a for a in sys.argv[1:] if a != "--write"]
write = "--write" in sys.argv
path, names = args[0], args[1:]
led = json.load(open(path))


def total(days):
    return sum((days or {}).values())


def money():
    return sum(a.get("balance_msat", 0) + a.get("pool_msat", 0) for a in led.values())


before = money()
done = 0
for name in names:
    keys = [k for k in led if k.startswith(name)]
    if len(keys) != 1:
        sys.exit(f"{name}: matches {len(keys)} accounts")
    k, a = keys[0], led[keys[0]]
    if a.get("pool_in_msat"):
        print(f"{k[:12]}: has a pool already, skipped")
        continue
    paid = total(a.get("payments"))
    if paid <= 0:
        sys.exit(f"{k[:12]}: no payments on record")
    # what its follows drew is what left the balance without being its own use
    drew = paid - a.get("spent_msat", 0) - a["balance_msat"]
    pool_in = int(SHARE * paid)
    pool = pool_in - drew
    if drew < 0 or pool < 0 or a["balance_msat"] - pool < 0:
        sys.exit(f"{k[:12]}: paid {paid}, balance {a['balance_msat']}, follows drew {drew}: cannot fund a pool of {pool_in}")
    a["balance_msat"] -= pool
    a["pool_msat"], a["pool_in_msat"] = pool, pool_in
    # Which follow drew how much from this payer is not on record, only each
    # follow's total over all payers. Hand this payer's part out along those
    # totals, largest first, so the per-follow caps start from what was used.
    left = drew
    for d, da in sorted(led.items(), key=lambda kv: -total(kv[1].get("drawn"))):
        took = min(left, total(da.get("drawn")) - sum(da.get("drawn_from", {}).values()))
        if took > 0:
            da.setdefault("drawn_from", {})[k] = took
            left -= took
    if left:
        sys.exit(f"{k[:12]}: {left} msat drawn by follows that no account shows")
    print(f"{k[:12]}: paid {paid}, balance {a['balance_msat']}, pool {pool} of {pool_in}, follows drew {drew}")
    done += 1
assert money() == before, (before, money())
for k, a in led.items():
    if total(a.get("payments")) > 0 and not a.get("pool_in_msat"):
        print(f"{k[:12]}: left as it is, balance {a['balance_msat']}, no pool until its next top-up")
print(f"money on record unchanged: {before} msat")
if write and done:
    json.dump(led, open(path + ".migrated", "w"), indent=1)
    print("wrote", path + ".migrated")
