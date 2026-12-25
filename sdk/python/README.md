# LedgerForge for Python

No dependencies. Python 3.11 or later. The package is not on PyPI yet, so install it from the repository:

```sh
pip install "ledgerforge @ git+https://github.com/devaccuracy/ledgerforge.git@v2.0.0#subdirectory=sdk/python"
```

```python
import os
from ledgerforge import ConnectionFailed, LedgerForge, LedgerForgeError, to_minor_units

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
except (LedgerForgeError, ConnectionFailed) as e:
    if e.outcome_unknown:
        print("repeat it with the same reference")
    elif isinstance(e, LedgerForgeError) and e.is_policy_refusal:
        print(e.code, e.details)
    else:
        raise

for held in lf.transfers.each(status="held"):
    print(held["id"])
```

Reads, previews, creating and reversing transfers, and captures with a reference are retried after
network errors, 429 and 5xx. Nothing else is.

**If an error says that the outcome is unknown** (`error.outcome_unknown`), the payment may have been made, even if
the error's code is a refusal: an earlier attempt can have succeeded while its answer was lost.
Repeat the call with the same reference, which returns the original transfer if there is one, or
look the reference up. Never pay again under a new reference. A lookup that finds nothing proves
nothing while the first request may still be under way, so repeating is the safer choice. `is_policy_refusal` is true only when nothing moved.
`ConnectionFailed` means that no usable answer arrived.

`timeout` (30 seconds) limits an attempt and `deadline` (120 seconds) a whole call; only resolving the
host name is outside them. For one call, use `lf.with_options(deadline=5)`. Plain http is refused for
other hosts than this machine, unless `allow_insecure_http` is set.

`verify_webhook(raw_body, header, secret)` checks a delivery. `verify_receipt(receipt, [public_key])`
checks a receipt offline.

Tests: `PYTHONPATH=src python3 -m unittest discover tests`
