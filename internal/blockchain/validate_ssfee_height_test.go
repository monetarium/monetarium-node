// Copyright (c) 2026 The Monetarium developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/monetarium/monetarium-node/blockchain/chaingen"
	"github.com/monetarium/monetarium-node/blockchain/stake"
	"github.com/monetarium/monetarium-node/chaincfg"
	"github.com/monetarium/monetarium-node/dcrutil"
	"github.com/monetarium/monetarium-node/wire"
)

// ssFeeIndex returns the index in the stake tree of the only SSFee transaction
// of the block.
func ssFeeIndex(t *testing.T, b *wire.MsgBlock) int {
	t.Helper()

	idx := -1
	for i, stx := range b.STransactions {
		if stake.DetermineTxType(stx) == stake.TxTypeSSFee {
			if idx != -1 {
				t.Fatalf("block at height %d has more than one SSFee",
					b.Header.Height)
			}
			idx = i
		}
	}
	if idx == -1 {
		t.Fatalf("block at height %d has no SSFee", b.Header.Height)
	}
	return idx
}

// ssFeePayout returns the outpoint of the payout of the SSFee transaction.
func ssFeePayout(t *testing.T, tx *wire.MsgTx) wire.OutPoint {
	t.Helper()

	for i, out := range tx.TxOut {
		if !stake.IsSSFeeMarkerScript(out.PkScript) {
			return wire.OutPoint{Hash: tx.TxHash(), Index: uint32(i),
				Tree: wire.TxTreeStake}
		}
	}
	t.Fatalf("SSFee %v has no payout", tx.TxHash())
	return wire.OutPoint{}
}

// liveSSFeeOrder puts the marker of the SSFee transaction of the block before
// its payout, which is the order the template generators use, while the test
// chain generator puts the payout first.
func liveSSFeeOrder(t *testing.T) func(*wire.MsgBlock) {
	return func(b *wire.MsgBlock) {
		tx := b.STransactions[ssFeeIndex(t, b)]
		if !stake.IsSSFeeMarkerScript(tx.TxOut[0].PkScript) {
			tx.TxOut[0], tx.TxOut[1] = tx.TxOut[1], tx.TxOut[0]
		}
	}
}

// repeatSSFee returns a munger that replaces the SSFee transaction of the block
// with a copy of prev, which then has the same hash.
func repeatSSFee(t *testing.T, prev *wire.MsgTx) func(*wire.MsgBlock) {
	return func(b *wire.MsgBlock) {
		idx := ssFeeIndex(t, b)
		own := b.STransactions[idx]
		// The copy must distribute exactly the staker fees of this block, so
		// that only the marker height can reject it.
		if ssFeeTotal(own) != ssFeeTotal(prev) {
			t.Fatalf("test setup: staker fees differ between blocks: %d "+
				"and %d", ssFeeTotal(own), ssFeeTotal(prev))
		}
		b.STransactions[idx] = prev.Copy()
	}
}

// ssFeeTotal returns the VAR value of the outputs of the transaction.
func ssFeeTotal(tx *wire.MsgTx) int64 {
	var total int64
	for _, out := range tx.TxOut {
		total += out.Value
	}
	return total
}

// ssFeeRepeatSetup advances a regnet test chain to stake validation height and
// accepts block bfirst, which carries a null-input SSFee.  It returns the
// harness, that SSFee and the coinbase outputs to build the next block from.
func ssFeeRepeatSetup(t *testing.T, live bool) (*chaingenHarness,
	*wire.MsgTx, []chaingen.SpendableOut) {

	g := newChaingenHarness(t, chaincfg.RegNetParams())
	g.AdvanceToStakeValidationHeight()

	var mungers []func(*wire.MsgBlock)
	if live {
		mungers = append(mungers, liveSSFeeOrder(t))
	}
	outs := g.OldestCoinbaseOuts()
	g.NextBlock("bfirst", &outs[0], outs[1:], mungers...)
	g.AcceptTipBlock()
	first := g.Tip().STransactions[ssFeeIndex(t, g.Tip())]
	return g, first, g.OldestCoinbaseOuts()
}

// ssFeeOrders are the two output orders of an SSFee transaction: the payout
// first, as the test chain generator builds it, and the marker first, as the
// template generators build it.
var ssFeeOrders = []struct {
	name string
	live bool
}{
	{name: "payout first", live: false},
	{name: "marker first", live: true},
}

// TestSSFeeRepeatedTxid ensures a block whose null-input SSFee repeats the
// SSFee of an earlier block, and so has the same hash, is rejected.  Accepting
// it replaces the unspent payout of the earlier SSFee in the utxo set, so the
// recipient loses that payout, and a node that then reorganized away from it
// would remove that payout on disconnect while a node that synced the other
// chain directly holds it unspent.
func TestSSFeeRepeatedTxid(t *testing.T) {
	for _, order := range ssFeeOrders {
		t.Run(order.name, func(t *testing.T) {
			g, first, outs := ssFeeRepeatSetup(t, order.live)
			payout := ssFeePayout(t, first)
			firstHeight := g.Tip().Header.Height

			//   ... -> bfirst -> brepeat
			g.NextBlock("brepeat", &outs[0], outs[1:],
				repeatSSFee(t, first))
			_, err := g.chain.ProcessBlock(dcrutil.NewBlock(g.Tip()))
			if err == nil {
				entry, ferr := g.chain.utxoCache.FetchEntry(payout)
				if ferr != nil {
					t.Fatal(ferr)
				}
				if entry == nil {
					t.Fatalf("brepeat repeats SSFee %v of bfirst and was "+
						"accepted; the payout %v is missing", first.TxHash(),
						payout)
				}
				t.Fatalf("brepeat repeats SSFee %v of bfirst (height %d) "+
					"and was accepted; the payout %v left in the utxo set "+
					"was created at height %d: the payout of bfirst was "+
					"overwritten", first.TxHash(), firstHeight, payout,
					entry.BlockHeight())
			}
			wantMsg := fmt.Sprintf("has marker height %d, block height "+
				"is %d", firstHeight, firstHeight+1)
			if !errors.Is(err, ErrSSFeeMarkerHeight) ||
				!strings.Contains(err.Error(), wantMsg) {

				t.Fatalf("brepeat: got error %v, want %v containing %q",
					err, ErrSSFeeMarkerHeight, wantMsg)
			}
			g.ExpectTip("bfirst")
			g.ExpectUtxoSpendable(payout)
		})
	}
}

// TestSSFeeMarkerHeight ensures a block is rejected when any SSFee marker of
// any SSFee transaction in it, null-input or augmented, encodes a height other
// than the height of the block, and accepted when every marker encodes it.
func TestSSFeeMarkerHeight(t *testing.T) {
	g, first, outs := ssFeeRepeatSetup(t, true)
	payout := ssFeePayout(t, first)
	firstIdx := ssFeeIndex(t, g.Tip())
	firstHeight := g.Tip().Header.Height

	// setHeight returns a munger that sets the height of the marker of the
	// SSFee of the block to the block height plus delta and leaves the rest of
	// the marker as it is.
	setHeight := func(delta int64) func(*wire.MsgBlock) {
		return func(b *wire.MsgBlock) {
			tx := b.STransactions[ssFeeIndex(t, b)]
			marker := bytes.Clone(tx.TxOut[0].PkScript)
			binary.LittleEndian.PutUint32(marker[4:8],
				uint32(int64(b.Header.Height)+delta))
			tx.TxOut[0].PkScript = marker
		}
	}
	// augment makes the SSFee of the block add its payout to the payout of
	// bfirst.
	augment := func(b *wire.MsgBlock) {
		tx := b.STransactions[ssFeeIndex(t, b)]
		prev := first.TxOut[payout.Index]
		tx.TxIn[0] = augmentingSSFeeTxIn(first, int64(firstHeight),
			uint32(firstIdx))
		tx.TxOut[1].Value += prev.Value
		tx.TxOut[1].PkScript = prev.PkScript
	}
	// extraMarker adds a second staker marker with the block height plus
	// delta to the SSFee of the block.
	extraMarker := func(delta int64) func(*wire.MsgBlock) {
		return func(b *wire.MsgBlock) {
			tx := b.STransactions[ssFeeIndex(t, b)]
			tx.AddTxOut(wire.NewTxOut(0, stake.CreateStakerSSFeeMarker(
				int64(b.Header.Height)+delta, 1)))
		}
	}

	//   ... -> bfirst -> bstale
	//                \-> bfuture
	//                \-> bwrap
	//                \-> bextra
	//                \-> baugstale
	tests := []struct {
		name    string
		mungers []func(*wire.MsgBlock)
	}{
		{name: "bstale", mungers: []func(*wire.MsgBlock){setHeight(-1)}},
		{name: "bfuture", mungers: []func(*wire.MsgBlock){setHeight(1)}},
		// The low three bytes of the marker height equal the block height.
		{name: "bwrap", mungers: []func(*wire.MsgBlock){setHeight(1 << 24)}},
		{name: "bextra", mungers: []func(*wire.MsgBlock){extraMarker(-1)}},
		{name: "baugstale", mungers: []func(*wire.MsgBlock){augment,
			setHeight(-1)}},
	}
	for _, test := range tests {
		g.SetTip("bfirst")
		mungers := append([]func(*wire.MsgBlock){liveSSFeeOrder(t)},
			test.mungers...)
		g.NextBlock(test.name, &outs[0], outs[1:], mungers...)
		g.RejectTipBlock(ErrSSFeeMarkerHeight)
	}

	// The same augmented SSFee and a second marker are accepted with the
	// block height in every marker, so only the height rejected them above.
	//
	//   ... -> bfirst -> baugment
	g.SetTip("bfirst")
	g.NextBlock("baugment", &outs[0], outs[1:], liveSSFeeOrder(t),
		augment, extraMarker(0))
	g.AcceptTipBlock()
	g.ExpectUtxoUnspendable(payout)
}
