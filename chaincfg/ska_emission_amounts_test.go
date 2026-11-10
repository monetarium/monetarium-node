// Copyright (c) 2026 The Monetarium developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package chaincfg

import (
	"math/big"
	"testing"
)

// TestSKAEmissionAmountsWithinMaxSupply ensures every configured SKA coin pays
// one amount per emission address and that those amounts sum to at most its
// MaxSupply.  Consensus checks MaxSupply per emission output and the emission
// total against the summed EmissionAmounts, so with several emission addresses
// only the config bounds the total.
func TestSKAEmissionAmountsWithinMaxSupply(t *testing.T) {
	networks := []struct {
		name   string
		params *Params
	}{
		{"mainnet", MainNetParams()},
		{"testnet", TestNet3Params()},
		{"simnet", SimNetParams()},
		{"regnet", RegNetParams()},
	}

	for _, n := range networks {
		for coinType, cfg := range n.params.SKACoins {
			if len(cfg.EmissionAddresses) != len(cfg.EmissionAmounts) {
				t.Errorf("%s coin type %d: %d emission addresses, %d amounts",
					n.name, coinType, len(cfg.EmissionAddresses),
					len(cfg.EmissionAmounts))
				continue
			}
			total := new(big.Int)
			for _, amount := range cfg.EmissionAmounts {
				total.Add(total, amount)
			}
			if cfg.MaxSupply == nil || total.Cmp(cfg.MaxSupply) > 0 {
				t.Errorf("%s coin type %d: emission amounts sum to %v, above "+
					"MaxSupply %v", n.name, coinType, total, cfg.MaxSupply)
			}
		}
	}
}
