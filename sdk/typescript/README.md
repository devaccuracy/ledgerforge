# LedgerForge for TypeScript

No runtime dependencies. Node 20 or later.

```ts
import { LedgerForge, LedgerForgeError, toMinorUnits } from "@ledgerforge/sdk";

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
  else throw e;
}

for await (const t of lf.transfers.each({ status: "held" })) console.log(t.id);
```

Reads, previews, creating and reversing transfers, and captures with a reference are retried after
network errors, 429 and 5xx. Nothing else is.

`verifyWebhook(rawBody, header, secret)` checks a delivery. `verifyReceipt(receipt, [publicKey])`
checks a receipt offline; it needs Ed25519 in Web Crypto, which current Node versions have.
