# LedgerForge for Go

No dependencies. Go 1.24 or later.

```sh
go get github.com/devaccuracy/ledgerforge/sdk/go/v2
```

```go
lf, err := ledgerforge.New("http://localhost:8420", os.Getenv("LEDGERFORGE_KEY"))
if err != nil {
	return err
}
amount, err := ledgerforge.ToMinorUnits("12.50", 2) // "1250"
if err != nil {
	return err
}
transfer, err := lf.Transfers.Create(ctx, ledgerforge.CreateTransfer{
	Reference: "invoice-4417", // makes retries safe
	Source:    "@cash", Destination: "@supplier", Asset: "USD", Amount: amount,
	Intent: &ledgerforge.Intent{Rationale: "Invoice 4417 is due"},
})
var refused *ledgerforge.Error
switch {
case ledgerforge.OutcomeUnknown(err):
	log.Print("repeat it with the same reference")
case errors.As(err, &refused) && refused.PolicyRefusal():
	log.Print(refused.Code, refused.Details)
case err != nil:
	return err
case transfer.Status == ledgerforge.StatusAwaitingApproval:
	log.Print("nothing has moved yet")
}

for held, err := range lf.Transfers.All(ctx, ledgerforge.TransferFilter{Status: ledgerforge.StatusHeld}) {
	if err != nil {
		return err
	}
	log.Print(held.ID)
}
```

Reads, previews, creating and reversing transfers, and captures with a reference are retried after
network errors, 429 and 5xx. Nothing else is.

**If an error says that the outcome is unknown** (`ledgerforge.OutcomeUnknown(err)`), the payment may have been made, even if
the error's code is a refusal: an earlier attempt can have succeeded while its answer was lost.
Repeat the call with the same reference, which returns the original transfer if there is one, or
look the reference up. Never pay again under a new reference. A lookup that finds nothing proves
nothing while the first request may still be under way, so repeating is the safer choice. `PolicyRefusal` is true only when nothing moved.
`*ConnectionError` means that no usable answer arrived.

`WithTimeout` (30 seconds) limits an attempt; the context limits a whole call. Plain http is refused for
other hosts than this machine, unless `WithInsecureHTTP` is given.

`VerifyWebhook(body, header, secret)` checks a delivery. `VerifyReceipt(receipt, []string{publicKey})`
checks a receipt offline. Read receipts from files with `ParseReceipt`, which refuses ambiguous JSON.
