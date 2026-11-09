// Copyright (c) 2026 The Monetarium developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/monetarium/monetarium-node/chaincfg"
	"github.com/monetarium/monetarium-node/dcrutil"
	"github.com/monetarium/monetarium-node/txscript"
	"github.com/monetarium/monetarium-node/txscript/stdaddr"
	"github.com/monetarium/monetarium-node/wire"
)

// TestSKAEmissionMultiAddress ensures the one-emission-per-coin rule counts
// emission transactions, not outputs: a coin configured with two emission
// addresses is emitted by one transaction with an output per address, and the
// block holding it is connected and can be reorganized out, while a block with
// two such transactions for the coin is still rejected.
func TestSKAEmissionMultiAddress(t *testing.T) {
	g, emission := newSKAEmissionRuleHarness(t, 1, 100)
	params := g.chain.chainParams

	// The harness config is the chain's own, and no emission block exists yet,
	// so this gives SKA1 a second emission address with half the supply, and
	// every emission the harness builds pays both addresses.
	addr2, err := stdaddr.NewAddressScriptHashV0([]byte{txscript.OP_2}, params)
	if err != nil {
		t.Fatalf("failed to create second emission address: %v", err)
	}
	cfg := params.SKACoins[1]
	total := cfg.EmissionAmounts[0]
	half := new(big.Int).Rsh(total, 1)
	cfg.EmissionAddresses = append(cfg.EmissionAddresses, addr2.String())
	cfg.EmissionAmounts = []*big.Int{half, new(big.Int).Sub(total, half)}

	parent := g.TipName()
	height := int64(g.Tip().Header.Height) + 1
	outs := g.OldestCoinbaseOuts()

	//   ... -> bsvh -> bmulti (two SKA1 emissions, each paying both addresses)
	//              \-> bemit  (one SKA1 emission paying both addresses)
	g.NextBlock("bmulti", nil, outs[1:], func(b *wire.MsgBlock) {
		b.AddTransaction(emission(height, 1))
		b.AddTransaction(emission(height, 1,
			func(tx *wire.MsgTx, _ *chaincfg.SKAEmissionAuth) {
				tx.Expiry--
			}))
	})
	_, err = g.chain.ProcessBlock(dcrutil.NewBlock(g.BlockByName("bmulti")))
	if !errors.Is(err, ErrInvalidSKAEmission) ||
		!strings.Contains(err.Error(), "multiple emission transactions") {
		t.Fatalf("bmulti: got %v, want ErrInvalidSKAEmission for multiple "+
			"emission transactions", err)
	}

	g.SetTip(parent)
	emitTx := emission(height, 1)
	g.NextBlock("bemit", nil, outs[1:], func(b *wire.MsgBlock) {
		b.AddTransaction(emitTx)
	})
	g.AcceptTipBlock()
	g.ExpectTip("bemit")

	for i, want := range cfg.EmissionAmounts {
		op := wire.OutPoint{Hash: emitTx.TxHash(), Index: uint32(i),
			Tree: wire.TxTreeRegular}
		entry, err := g.chain.FetchUtxoEntry(op)
		if err != nil || entry == nil || entry.IsSpent() {
			t.Fatalf("emission output %v: entry %v, err %v", op, entry, err)
		}
		if entry.CoinType() != 1 || entry.SKAAmount().Cmp(want) != 0 {
			t.Fatalf("emission output %v: coin type %d, amount %v, want "+
				"SKA1 %v", op, entry.CoinType(), entry.SKAAmount(), want)
		}
	}
	if !g.chain.HasSKAEmissionOccurred(1) {
		t.Fatal("SKA1 not recorded as emitted after bemit")
	}

	// Reorganizing bemit out removes both outputs and the emission record.
	//
	//   ... -> bsvh -> bemit
	//              \-> balt1 -> balt2
	g.SetTip(parent)
	g.NextBlock("balt1", nil, nil)
	g.AcceptedToSideChainWithExpectedTip("bemit")
	g.NextBlock("balt2", nil, nil)
	g.AcceptTipBlock()
	g.ExpectTip("balt2")

	for i := range cfg.EmissionAmounts {
		op := wire.OutPoint{Hash: emitTx.TxHash(), Index: uint32(i),
			Tree: wire.TxTreeRegular}
		entry, err := g.chain.FetchUtxoEntry(op)
		if err != nil || (entry != nil && !entry.IsSpent()) {
			t.Fatalf("emission output %v after reorg: entry %v, err %v", op,
				entry, err)
		}
	}
	if g.chain.HasSKAEmissionOccurred(1) {
		t.Fatal("SKA1 still recorded as emitted after bemit was reorganized out")
	}
}
