# LedgerForge for Go

No dependencies. Go 1.24 or later.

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

`VerifyWebhook(body, header, secret)` checks a delivery. `VerifyReceipt(receipt, []string{publicKey})`
checks a receipt offline.
