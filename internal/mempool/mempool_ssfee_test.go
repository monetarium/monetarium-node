// Copyright (c) 2026 The Monetarium developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package mempool

import (
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/monetarium/monetarium-node/blockchain/stake"
	"github.com/monetarium/monetarium-node/chaincfg"
	"github.com/monetarium/monetarium-node/cointype"
	"github.com/monetarium/monetarium-node/dcrutil"
	"github.com/monetarium/monetarium-node/txscript"
	"github.com/monetarium/monetarium-node/wire"
)

// newTestSSFee returns an SSFee spending prev that pays one output of the
// given coin to pkScript, followed by the given marker.
func newTestSSFee(prev wire.OutPoint, in wire.TxIn, pkScript []byte,
	coin cointype.CoinType, value int64, marker []byte) *dcrutil.Tx {

	tx := wire.NewMsgTx()
	tx.Version = 3
	in.PreviousOutPoint = prev
	in.Sequence = wire.MaxTxInSequenceNum
	tx.AddTxIn(&in)
	out := &wire.TxOut{Value: value, PkScript: pkScript, CoinType: coin}
	markerOut := &wire.TxOut{PkScript: marker, CoinType: coin}
	if coin.IsSKA() {
		out.Value = 0
		out.SKAValue = big.NewInt(value)
		markerOut.SKAValue = new(big.Int)
	}
	tx.AddTxOut(out)
	tx.AddTxOut(markerOut)
	return dcrutil.NewTx(tx)
}

// TestRejectSSFee ensures the mempool rejects every SSFee transaction with
// ErrSSFee, whatever its input form, coin and marker and under either
// AcceptNonStd setting, and keeps it out of both the main and orphan pools.
// SSFee is built only by the block template.
func TestRejectSSFee(t *testing.T) {
	nullOutPoint := wire.OutPoint{Index: wire.MaxPrevOutIndex,
		Tree: wire.TxTreeRegular}
	nullIn := wire.TxIn{BlockHeight: wire.NullBlockHeight,
		BlockIndex: wire.NullBlockIndex}

	tests := []struct {
		name string
		make func(h *poolHarness) *dcrutil.Tx
	}{{
		name: "null input staker VAR",
		make: func(h *poolHarness) *dcrutil.Tx {
			marker := stake.CreateStakerSSFeeMarker(h.chain.BestHeight(), 0)
			return newTestSSFee(nullOutPoint, nullIn, h.payScript,
				cointype.CoinTypeVAR, 5e8, marker)
		},
	}, {
		name: "null input miner SKA",
		make: func(h *poolHarness) *dcrutil.Tx {
			marker := stake.CreateMinerSSFeeMarker(h.chain.BestHeight())
			return newTestSSFee(nullOutPoint, nullIn, h.payScript, 1, 5e8,
				marker)
		},
	}, {
		name: "augmented staker VAR",
		make: func(h *poolHarness) *dcrutil.Tx {
			// An SSFee output already in the chain.  It pays to a script that
			// needs no signature, and the augmenting transaction pays out
			// exactly its input, so with non-standard transactions accepted
			// only the SSFee rule refuses it.
			anyone := []byte{txscript.OP_TRUE}
			marker := stake.CreateStakerSSFeeMarker(h.chain.BestHeight(), 0)
			prev := newTestSSFee(nullOutPoint, nullIn, anyone,
				cointype.CoinTypeVAR, 1e8, marker)
			prev.SetTree(wire.TxTreeStake)
			prevHeight := h.chain.BestHeight() - 10
			h.AddFakeUTXO(prev, prevHeight, 0)

			op := wire.OutPoint{Hash: *prev.Hash(), Tree: wire.TxTreeStake}
			in := wire.TxIn{ValueIn: 1e8, BlockHeight: uint32(prevHeight)}
			return newTestSSFee(op, in, anyone, cointype.CoinTypeVAR, 1e8,
				marker)
		},
	}, {
		name: "augmented miner SKA",
		make: func(h *poolHarness) *dcrutil.Tx {
			marker := stake.CreateMinerSSFeeMarker(h.chain.BestHeight())
			prev := newTestSSFee(nullOutPoint, nullIn, h.payScript, 1, 1e8,
				marker)
			prev.SetTree(wire.TxTreeStake)
			prevHeight := h.chain.BestHeight() - 10
			h.AddFakeUTXO(prev, prevHeight, 0)

			op := wire.OutPoint{Hash: *prev.Hash(), Tree: wire.TxTreeStake}
			in := wire.TxIn{SKAValueIn: big.NewInt(1e8),
				BlockHeight: uint32(prevHeight)}
			return newTestSSFee(op, in, h.payScript, 1, 2e8, marker)
		},
	}}

	for _, test := range tests {
		for _, acceptNonStd := range []bool{false, true} {
			name := test.name + map[bool]string{false: " std", true: " nonstd"}[acceptNonStd]
			t.Run(name, func(t *testing.T) {
				h, _, err := newPoolHarness(chaincfg.MainNetParams())
				if err != nil {
					t.Fatalf("unable to create test pool: %v", err)
				}
				h.txPool.cfg.Policy.AcceptNonStd = acceptNonStd
				tc := &testContext{t, h}

				tx := test.make(h)
				if txType := stake.DetermineTxType(tx.MsgTx()); txType != stake.TxTypeSSFee {
					t.Fatalf("fixture classifies as %v, not SSFee", txType)
				}

				// Relayed from a peer or submitted over RPC, orphans allowed.
				_, err = h.txPool.ProcessTransaction(tx, true, true, 0)
				var rerr RuleError
				if !errors.Is(err, ErrSSFee) || !errors.As(err, &rerr) ||
					!strings.Contains(err.Error(), "is an individual SSFee") {
					t.Fatalf("got %v, want ErrSSFee rule error", err)
				}
				testPoolMembership(tc, tx, false, false)

				// Re-inserted from a disconnected block: dropped without an
				// error.
				err = h.txPool.MaybeAcceptTransactions([]*dcrutil.Tx{tx})
				if err != nil {
					t.Fatalf("reorg re-insertion returned %v", err)
				}
				testPoolMembership(tc, tx, false, false)
			})
		}
	}
}
