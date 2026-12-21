"""Generate one day of source data for S6 (RCN-NFR-01: 100,000 transfers in under 60 seconds).

    python gen_s6_data.py --day 2026-12-01 --transfers 100000

Writes data/transfers.jsonl (S3), data/entries.jsonl (S2), data/settlement.jsonl (S5) and
data/expected.json: exactly how many exceptions of each kind a correct run must find. The same
arguments always give the same files (fixed random seed), so the result after your improvement
must be the same as before it. Change the field names below if your contracts use other names.
"""
import argparse
import json
import os
import random
import uuid
from datetime import datetime, timedelta, timezone

p = argparse.ArgumentParser()
p.add_argument("--day", default="2026-12-01")
p.add_argument("--transfers", type=int, default=100000)
p.add_argument("--mismatches", type=int, default=50, help="planted exceptions of each kind")
p.add_argument("--out", default="data")
a = p.parse_args()

rnd = random.Random(11)
os.makedirs(a.out, exist_ok=True)
day = datetime.fromisoformat(a.day).replace(tzinfo=timezone.utc)
uid = lambda: str(uuid.UUID(int=rnd.getrandbits(128), version=4))
accounts = [uid() for _ in range(5000)]

n, k = a.transfers, a.mismatches
# Field names follow the S6 client contracts (s2client.go, s3client.go, s5client.go).
kinds = ["MISSING_IN_LEDGER", "AMOUNT_MISMATCH", "MISSING_IN_SETTLEMENT", "STATUS_CONFLICT"]
# one in five transfers goes to another bank and so has a settlement item from S5;
# the kinds are disjoint, so every planted transfer gives exactly one exception
external_ids = [i for i in range(n) if i % 5 == 0]
picked = rnd.sample(external_ids, 2 * k)
planted = {"MISSING_IN_SETTLEMENT": set(picked[:k]), "STATUS_CONFLICT": set(picked[k:])}
rest = rnd.sample([i for i in range(n) if i not in set(picked)], 2 * k)
planted["MISSING_IN_LEDGER"], planted["AMOUNT_MISMATCH"] = set(rest[:k]), set(rest[k:])

expected = {kind: 0 for kind in kinds}
with open(f"{a.out}/transfers.jsonl", "w") as ft, open(f"{a.out}/entries.jsonl", "w") as fe, \
        open(f"{a.out}/settlement.jsonl", "w") as fs:
    for i in range(n):
        tid = uid()
        ts = (day + timedelta(seconds=rnd.uniform(0, 86399))).isoformat(timespec="seconds").replace("+00:00", "Z")
        amount = rnd.randint(10, 50000) * 1000
        external = i % 5 == 0                                   # one in five goes to another bank
        status = "COMPLETED"
        source, dest = rnd.sample(accounts, 2)
        money = lambda v: {"amount": v, "currency": "IRR"}
        ft.write(json.dumps({"id": tid, "source_account_id": source, "destination_account_id": dest,
                             "amount": money(amount), "type": "EXTERNAL" if external else "INTERNAL",
                             "status": status, "created_at": ts}) + "\n")
        if i in planted["MISSING_IN_LEDGER"]:
            expected["MISSING_IN_LEDGER"] += 1
        else:
            booked = amount + 1000 if i in planted["AMOUNT_MISMATCH"] else amount
            expected["AMOUNT_MISMATCH"] += i in planted["AMOUNT_MISMATCH"]
            lines = [{"line_no": no, "account_id": acct, "direction": d, "amount": booked, "balance_after": 0}
                     for no, (acct, d) in enumerate(((source, "DEBIT"), (dest, "CREDIT")), 1)]
            fe.write(json.dumps({"id": uid(), "entry_number": i + 1, "reference_id": tid,
                                 "entry_type": "TRANSFER_EXTERNAL" if external else "TRANSFER_INTERNAL",
                                 "total_amount": booked, "posted_at": ts, "business_date": a.day,
                                 "lines": lines}) + "\n")
        if external:
            if i in planted["MISSING_IN_SETTLEMENT"]:
                expected["MISSING_IN_SETTLEMENT"] += 1
            else:
                st = "REJECTED" if i in planted["STATUS_CONFLICT"] else "SETTLED"
                expected["STATUS_CONFLICT"] += i in planted["STATUS_CONFLICT"]
                fs.write(json.dumps({"transaction_reference": uid(), "transfer_id": tid, "account_id": source,
                                     "date": a.day, "status": st, "settled_at": ts, "amount": money(amount)}) + "\n")

expected = {k: v for k, v in expected.items()}
expected["total"] = sum(expected.values())
json.dump({"day": a.day, "transfers": n, "exceptions": expected}, open(f"{a.out}/expected.json", "w"), indent=2)
print(json.dumps(expected))
