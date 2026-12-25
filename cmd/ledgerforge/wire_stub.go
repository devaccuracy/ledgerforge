//go:build !integrated

package main

import (
	"errors"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

var errNotIntegrated = errors.New("this binary was built without the services; build with -tags integrated")

func wire(*store.DB, config) (services, error) { return services{}, errNotIntegrated }

func checkReceipt([]byte, []string) (domain.Receipt, error) {
	return domain.Receipt{}, errNotIntegrated
}
