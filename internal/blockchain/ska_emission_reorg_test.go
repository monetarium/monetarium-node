// Copyright (c) 2026 The Monetarium developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/monetarium/monetarium-node/blockchain/chaingen"
	"github.com/monetarium/monetarium-node/chaincfg"
	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	"github.com/monetarium/monetarium-node/dcrutil"
	"github.com/monetarium/monetarium-node/wire"
)

// TestSKAEmissionSideChainReorg ensures a side chain that emits a coin type
// twice cannot become the best chain by a reorganization, while a side chain
// that emits it once still can.
func TestSKAEmissionSideChainReorg(t *testing.T) {
	g, emission := newSKAEmissionRuleHarness(t, 1, 100)
	fork := g.TipName()
	height := int64(g.Tip().Header.Height) + 1

	// Collect spendable outputs for three blocks while building the two
	// block main chain without an emission.
	//
	//   ... -> fork -> bmx1 -> bmx2
	outs1 := g.OldestCoinbaseOuts()
	g.NextBlock("bmx1", nil, outs1[1:])
	g.SaveTipCoinbaseOuts()
	g.AcceptTipBlock()
	outs2 := g.OldestCoinbaseOuts()
	g.NextBlock("bmx2", nil, outs2[1:])
	g.SaveTipCoinbaseOuts()
	g.AcceptTipBlock()
	outs3 := g.OldestCoinbaseOuts()

	// The second emission is signed separately for the next height with an
	// earlier expiry, so it is a distinct transaction with the same nonce.
	emit1 := emission(height, 1)
	emit2 := emission(height+1, 1,
		func(tx *wire.MsgTx, _ *chaincfg.SKAEmissionAuth) {
			tx.Expiry--
		})
	op1 := wire.OutPoint{Hash: emit1.TxHash(), Tree: wire.TxTreeRegular}
	op2 := wire.OutPoint{Hash: emit2.TxHash(), Tree: wire.TxTreeRegular}

	//   ... -> fork -> bmx1 -> bmx2
	//              \-> bs1 (emit1)
	g.SetTip(fork)
	g.NextBlock("bs1", nil, outs1[1:], func(b *wire.MsgBlock) {
		b.AddTransaction(emit1)
	})
	g.AcceptedToSideChainWithExpectedTip("bmx2")

	//   ... -> fork -> bmx1 -> bmx2
	//              \-> bs1 (emit1) -> bs2 (emit2) -> bs3
	g.NextBlock("bs2", nil, outs2[1:], func(b *wire.MsgBlock) {
		b.AddTransaction(emit2)
	})
	g.NextBlock("bs3", nil, outs3[1:])
	_, errBs2 := g.chain.ProcessBlock(dcrutil.NewBlock(g.BlockByName("bs2")))
	g.chain.ProcessBlock(dcrutil.NewBlock(g.BlockByName("bs3")))

	spendable := func(op wire.OutPoint) bool {
		entry, err := g.chain.utxoCache.FetchEntry(op)
		if err != nil {
			t.Fatalf("failed to fetch utxo %v: %v", op, err)
		}
		return entry != nil && !entry.IsSpent()
	}
	if spendable(op1) && spendable(op2) {
		t.Fatalf("SKA1 emitted twice: tip is bs3 %v, both emission outputs "+
			"are unspent", g.chain.BestSnapshot().Hash == g.BlockByName("bs3").BlockHash())
	}
	if !errors.Is(errBs2, ErrInvalidSKAEmission) ||
		!strings.Contains(errBs2.Error(), alreadyEmittedMsg) {
		t.Fatalf("bs2 not rejected as already emitted: %v", errBs2)
	}
	expectKnownInvalid(g, "bs2", true)
	g.ExpectTip("bmx2")

	// A side chain that emits SKA1 once still wins the reorganization.
	//
	//   ... -> fork -> bmx1 -> bmx2
	//              \-> bs1 (emit1) -> bs2b -> bs3b
	g.SetTip("bs1")
	g.NextBlock("bs2b", nil, outs2[1:])
	g.AcceptedToSideChainWithExpectedTip("bmx2")
	g.NextBlock("bs3b", nil, outs3[1:])
	g.AcceptTipBlock()
	g.ExpectTip("bs3b")
	g.ExpectUtxoSpendable(op1)
	if !g.chain.HasSKAEmissionOccurred(1) {
		t.Fatal("SKA1 not recorded as emitted after the reorganization")
	}
}

// TestSKAEmissionCompetingSiblings ensures that when two sibling blocks hold
// the same SKA emission, the chain can reorganize to the branch of the sibling
// that was seen second.
func TestSKAEmissionCompetingSiblings(t *testing.T) {
	g, emission := newSKAEmissionRuleHarness(t, 1, 100)
	fork := g.TipName()
	height := int64(g.Tip().Header.Height) + 1
	emitTx := emission(height, 1)

	//   ... -> fork -> bA (emitTx)
	//              \-> bB (emitTx) -> bC
	outs1 := g.OldestCoinbaseOuts()
	g.NextBlock("bA", nil, outs1[1:], func(b *wire.MsgBlock) {
		b.AddTransaction(emitTx)
	})
	g.SaveTipCoinbaseOuts()
	g.AcceptTipBlock()
	outs2 := g.OldestCoinbaseOuts()

	g.SetTip(fork)
	g.NextBlock("bB", nil, outs1[1:], func(b *wire.MsgBlock) {
		b.AddTransaction(emitTx)
	})
	_, errB := g.chain.ProcessBlock(dcrutil.NewBlock(g.Tip()))
	g.NextBlock("bC", nil, outs2[1:])
	_, errC := g.chain.ProcessBlock(dcrutil.NewBlock(g.Tip()))
	if g.chain.BestSnapshot().Hash != g.BlockByName("bC").BlockHash() {
		t.Fatalf("no reorganization to bC: bB err %v, bC err %v", errB, errC)
	}
	g.ExpectUtxoSpendable(wire.OutPoint{Hash: emitTx.TxHash(),
		Tree: wire.TxTreeRegular})
}

// TestSKAEmissionSideChainAtOtherHeight ensures the chain can reorganize to a
// side chain that emits a coin type once at a different height than the best
// chain does, both below and above the height of the best chain's emission.
func TestSKAEmissionSideChainAtOtherHeight(t *testing.T) {
	for _, tc := range []struct {
		name               string
		mainEmit, sideEmit int // 1-based block index after the fork
	}{
		{"side lower", 2, 1},
		{"side higher", 1, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, emission := newSKAEmissionRuleHarness(t, 1, 100)
			fork := g.TipName()
			forkHeight := int64(g.Tip().Header.Height)

			// The side chain's emission is signed separately with an earlier
			// expiry, so it is a distinct transaction.
			mainTx := emission(forkHeight+int64(tc.mainEmit), 1)
			sideTx := emission(forkHeight+int64(tc.sideEmit), 1,
				func(tx *wire.MsgTx, _ *chaincfg.SKAEmissionAuth) {
					tx.Expiry--
				})

			//   ... -> fork -> bmain1 -> bmain2 -> bmain3 (mainTx in bmain<mainEmit>)
			//              \-> bside1 -> ... -> bside4    (sideTx in bside<sideEmit>)
			var outs [][]chaingen.SpendableOut
			for i := 1; i <= 3; i++ {
				o := g.OldestCoinbaseOuts()
				outs = append(outs, o)
				g.NextBlock(fmt.Sprintf("bmain%d", i), nil, o[1:],
					func(b *wire.MsgBlock) {
						if i == tc.mainEmit {
							b.AddTransaction(mainTx)
						}
					})
				g.SaveTipCoinbaseOuts()
				g.AcceptTipBlock()
			}
			outs = append(outs, g.OldestCoinbaseOuts())

			g.SetTip(fork)
			errs := make([]error, 4)
			for i := 1; i <= 4; i++ {
				g.NextBlock(fmt.Sprintf("bside%d", i), nil, outs[i-1][1:],
					func(b *wire.MsgBlock) {
						if i == tc.sideEmit {
							b.AddTransaction(sideTx)
						}
					})
				_, errs[i-1] = g.chain.ProcessBlock(dcrutil.NewBlock(g.Tip()))
			}
			if g.chain.BestSnapshot().Hash != g.BlockByName("bside4").BlockHash() {
				node := g.chain.index.LookupNode(
					&[]chainhash.Hash{g.BlockByName(fmt.Sprintf("bside%d", tc.sideEmit)).BlockHash()}[0])
				t.Fatalf("no reorganization to bside4: errs %v, bside%d status %v",
					errs, tc.sideEmit, g.chain.index.NodeStatus(node))
			}
			g.ExpectUtxoSpendable(wire.OutPoint{Hash: sideTx.TxHash(),
				Tree: wire.TxTreeRegular})
			g.ExpectUtxoUnspendable(wire.OutPoint{Hash: mainTx.TxHash(),
				Tree: wire.TxTreeRegular})
		})
	}
}
