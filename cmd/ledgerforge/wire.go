//go:build integrated

package main

import (
	"crypto/ed25519"

	"github.com/devaccuracy/ledgerforge/v2/internal/audit"
	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/ledger"
	"github.com/devaccuracy/ledgerforge/v2/internal/policy"
	"github.com/devaccuracy/ledgerforge/v2/internal/proof"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
	"github.com/devaccuracy/ledgerforge/v2/internal/webhook"
)

// wire constructs the concrete services. It is the only place that knows them.
func wire(db *store.DB, c config) (services, error) {
	var signer *proof.Signer
	if c.signingKey != "" {
		var err error
		if signer, err = proof.ParseSigner(c.signingKey); err != nil {
			return services{}, err
		}
	}
	agents := policy.New(db)
	transfers := ledger.New(db, agents)
	agents.UseSettler(transfers)
	return services{
		ledger:   transfers,
		agents:   agents,
		audit:    audit.New(db, signer),
		webhooks: webhook.New(db, webhook.Options{AllowPrivate: c.webhookAllowPrivate}),
	}, nil
}

func checkReceipt(data []byte, keys []string) (domain.Receipt, error) {
	var trusted []ed25519.PublicKey
	for _, k := range keys {
		pub, err := proof.ParsePublicKey(k)
		if err != nil {
			return domain.Receipt{}, err
		}
		trusted = append(trusted, pub)
	}
	r, err := proof.ParseReceipt(data)
	if err != nil {
		return r, err
	}
	return r, proof.VerifyReceipt(r, trusted)
}
