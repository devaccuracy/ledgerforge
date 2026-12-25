# LedgerForge for Python

No dependencies. Python 3.11 or later.

```python
import os
from ledgerforge import LedgerForge, LedgerForgeError, to_minor_units

lf = LedgerForge("http://localhost:8420", os.environ["LEDGERFORGE_KEY"])

try:
    transfer = lf.transfers.create({
        "reference": "invoice-4417",  # makes retries safe
        "source": "@cash", "destination": "@supplier", "asset": "USD",
        "amount": to_minor_units("12.50", 2),  # "1250"
        "intent": {"rationale": "Invoice 4417 is due"},
    })
    if transfer["status"] == "awaiting_approval":
        print("nothing has moved yet")
except LedgerForgeError as e:
    if not e.is_policy_refusal:
        raise
    print(e.code, e.details)

for held in lf.transfers.each(status="held"):
    print(held["id"])
```

Reads, previews, creating and reversing transfers, and captures with a reference are retried after
network errors, 429 and 5xx. Nothing else is.

`verify_webhook(raw_body, header, secret)` checks a delivery. `verify_receipt(receipt, [public_key])`
checks a receipt offline.

Tests: `PYTHONPATH=src python3 -m unittest discover tests`
