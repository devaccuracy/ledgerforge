# LedgerForge for TypeScript

No runtime dependencies. Node 20 or later. The package is not on npm yet, so build it from the repository:

```sh
git clone --branch v2.0.0 https://github.com/devaccuracy/ledgerforge.git
npm --prefix ledgerforge/sdk/typescript ci
npm --prefix ledgerforge/sdk/typescript run build
npm install ./ledgerforge/sdk/typescript   # in your project
```

```ts
import { ConnectionError, LedgerForge, LedgerForgeError, toMinorUnits } from "@ledgerforge/sdk";

const lf = new LedgerForge({ baseUrl: "http://localhost:8420", apiKey: process.env.LEDGERFORGE_KEY! });

try {
  const transfer = await lf.transfers.create({
    reference: "invoice-4417", // makes retries safe
    source: "@cash", destination: "@supplier", asset: "USD",
    amount: toMinorUnits("12.50", 2), // "1250"
    intent: { rationale: "Invoice 4417 is due" },
  });
  if (transfer.status === "awaiting_approval") console.log("nothing has moved yet");
} catch (e) {
  if (e instanceof LedgerForgeError && e.isPolicyRefusal) console.log(e.code, e.details);
  else if ((e instanceof LedgerForgeError || e instanceof ConnectionError) && e.outcomeUnknown) console.log("repeat it with the same reference");
  else throw e;
}

for await (const t of lf.transfers.each({ status: "held" })) console.log(t.id);
```

Reads, previews, creating and reversing transfers, and captures with a reference are retried after
network errors, 429 and 5xx. Nothing else is.

**If an error says that the outcome is unknown** (`error.outcomeUnknown`), the payment may have been made, even if
the error's code is a refusal: an earlier attempt can have succeeded while its answer was lost.
Repeat the call with the same reference, which returns the original transfer if there is one, or
look the reference up. Never pay again under a new reference. A lookup that finds nothing proves
nothing while the first request may still be under way, so repeating is the safer choice. `isPolicyRefusal` is true only when nothing moved.
`ConnectionError` means that no usable answer arrived.

`timeoutMs` (30 seconds) limits an attempt and `deadlineMs` (2 minutes) a whole call. For one call, use
`lf.withOptions({ deadlineMs: 5000, signal })`. Plain http is refused for other hosts than this
machine, unless `allowInsecureHttp` is set.

`verifyWebhook(rawBody, header, secret)` checks a delivery. `verifyReceipt(receipt, [publicKey])`
checks a receipt offline; it needs Ed25519 in Web Crypto, which current Node versions have.
