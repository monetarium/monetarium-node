// Copyright (c) 2026 The Monetarium developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/monetarium/monetarium-node/blockchain/chaingen"
	"github.com/monetarium/monetarium-node/chaincfg"
	"github.com/monetarium/monetarium-node/cointype"
	"github.com/monetarium/monetarium-node/dcrec/secp256k1"
	"github.com/monetarium/monetarium-node/dcrutil"
	"github.com/monetarium/monetarium-node/txscript"
	"github.com/monetarium/monetarium-node/txscript/stdaddr"
	"github.com/monetarium/monetarium-node/wire"
)

// newSKAEmissionRuleHarness returns a regnet harness advanced to stake
// validation height whose SKA1 emission window opens emitOffset blocks after
// stake validation height and stays open for window blocks, along with a
// function that returns an SKA1 emission transaction for a given block height
// signed with the given nonce after applying the given changes to the
// transaction and its authorization.  SKA2 shares the SKA1 configuration but
// has no activation vote.  Each option changes the parameters before the
// harness is created.
func newSKAEmissionRuleHarness(t *testing.T, emitOffset, window int64,
	opts ...func(*chaincfg.Params)) (*chaingenHarness,
	func(height int64, nonce uint64,
		mutate ...func(*wire.MsgTx, *chaincfg.SKAEmissionAuth)) *wire.MsgTx) {

	t.Helper()

	params := cloneParams(chaincfg.RegNetParams())

	// Force the header commitments agenda so the data commitment is proven
	// early and positional failures mark the block invalid, as on the networks
	// whose parameters force the agenda.
	forceDeploymentResult(t, params, chaincfg.VoteIDHeaderCommitments, "no")
	priv, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		t.Fatalf("failed to generate emission key: %v", err)
	}
	addr, err := stdaddr.NewAddressScriptHashV0([]byte{txscript.OP_TRUE},
		params)
	if err != nil {
		t.Fatalf("failed to create p2sh OP_TRUE address: %v", err)
	}
	amount := new(big.Int).Mul(big.NewInt(1000), big.NewInt(1e18))
	params.SKACoins = map[cointype.CoinType]*chaincfg.SKACoinConfig{
		1: {
			CoinType:          1,
			Name:              "Skarb-1",
			Symbol:            "SKA1",
			MaxSupply:         amount,
			AtomsPerCoin:      big.NewInt(1e18),
			EmissionHeight:    int32(params.StakeValidationHeight + emitOffset),
			EmissionWindow:    int32(window),
			Active:            true,
			EmissionAddresses: []string{addr.String()},
			EmissionAmounts:   []*big.Int{amount},
			EmissionKey:       priv.PubKey(),
		},
	}
	ska2 := *params.SKACoins[1]
	ska2.CoinType, ska2.Name, ska2.Symbol = 2, "Skarb-2", "SKA2"
	params.SKACoins[2] = &ska2
	params.InitialSKATypes = []cointype.CoinType{1}
	for _, opt := range opts {
		opt(params)
	}

	g := newChaingenHarness(t, params)
	g.AdvanceToStakeValidationHeight()

	emission := func(height int64, nonce uint64,
		mutate ...func(*wire.MsgTx, *chaincfg.SKAEmissionAuth)) *wire.MsgTx {

		tx := createTestEmissionTx(t, params.SKACoins[1].EmissionAddresses,
			params.SKACoins[1].EmissionAmounts, 1, params)
		auth := &chaincfg.SKAEmissionAuth{
			EmissionKey: priv.PubKey(),
			CoinType:    1,
			Nonce:       nonce,
			Amount:      amount,
			Height:      height,
		}
		for _, f := range mutate {
			f(tx, auth)
		}
		signEmissionTx(t, tx, auth, priv, params)
		tx.TxIn[0].BlockHeight = wire.NullBlockHeight
		tx.TxIn[0].BlockIndex = wire.NullBlockIndex
		return tx
	}
	return g, emission
}

// expectKnownInvalid ensures the named block is or is not marked invalid in the
// block index.
func expectKnownInvalid(g *chaingenHarness, blockName string, want bool) {
	g.t.Helper()

	hash := g.BlockByName(blockName).BlockHash()
	node := g.chain.index.LookupNode(&hash)
	if node == nil {
		g.t.Fatalf("block %q is not in the block index", blockName)
	}
	if got := g.chain.index.NodeStatus(node).KnownInvalid(); got != want {
		g.t.Fatalf("block %q known invalid: got %v, want %v", blockName, got,
			want)
	}
}

// Substrings of the rule error messages for an emission of a coin type its
// ancestry already emitted and for an emission signed with a nonce other than 1.
const (
	alreadyEmittedMsg = "has already been emitted"
	invalidNonceMsg   = "invalid nonce: expected 1, got "
)

// rejectTipSKAEmission ensures the tip block is rejected with an
// ErrInvalidSKAEmission rule error whose message contains want and is marked
// invalid.
func rejectTipSKAEmission(g *chaingenHarness, want string) {
	g.t.Helper()

	name := g.TipName()
	_, err := g.chain.ProcessBlock(dcrutil.NewBlock(g.Tip()))
	if !errors.Is(err, ErrInvalidSKAEmission) ||
		!strings.Contains(err.Error(), want) {
		g.t.Fatalf("block %q not rejected with ErrInvalidSKAEmission %q: %v",
			name, want, err)
	}
	expectKnownInvalid(g, name, true)
}

// TestSKAEmissionRuleErrors ensures a block that violates an SKA emission rule
// is marked invalid so a competing block at the same height becomes the tip.
func TestSKAEmissionRuleErrors(t *testing.T) {
	t.Run("OutsideWindow", func(t *testing.T) {
		g, emission := newSKAEmissionRuleHarness(t, 10, 100)
		parent := g.TipName()

		//   ... -> bsvh -> bbad (emission before the window opens)
		//              \-> bgood
		height := int64(g.Tip().Header.Height) + 1
		outs := g.OldestCoinbaseOuts()
		g.NextBlock("bbad", nil, outs[1:], func(b *wire.MsgBlock) {
			b.AddTransaction(emission(height, 1))
		})
		g.RejectTipBlock(ErrInvalidSKAEmission)
		expectKnownInvalid(g, "bbad", true)

		g.SetTip(parent)
		g.NextBlock("bgood", nil, outs[1:])
		g.AcceptTipBlock()
		g.ExpectTip("bgood")
	})

	t.Run("Forged", func(t *testing.T) {
		g, emission := newSKAEmissionRuleHarness(t, 1, 100)
		parent := g.TipName()

		//   ... -> bsvh -> bforged (emission whose output was changed after
		//                  \        signing)
		//                   \-> bgood
		height := int64(g.Tip().Header.Height) + 1
		forged := emission(height, 1)
		forged.TxOut[0].SKAValue = new(big.Int).Sub(forged.TxOut[0].SKAValue,
			big.NewInt(1))
		outs := g.OldestCoinbaseOuts()
		g.NextBlock("bforged", nil, outs[1:], func(b *wire.MsgBlock) {
			b.AddTransaction(forged)
		})
		rejectTipSKAEmission(g, "signature verification failed")

		g.SetTip(parent)
		g.NextBlock("bgood", nil, outs[1:])
		g.AcceptTipBlock()
		g.ExpectTip("bgood")
	})

	t.Run("AlreadyEmitted", func(t *testing.T) {
		g, emission := newSKAEmissionRuleHarness(t, 1, 100)

		//   ... -> bsvh -> bemit -> bagain (emits SKA1 a second time)
		//                       \-> bgood
		height := int64(g.Tip().Header.Height) + 1
		outs := g.OldestCoinbaseOuts()
		g.NextBlock("bemit", nil, outs[1:], func(b *wire.MsgBlock) {
			b.AddTransaction(emission(height, 1))
		})
		g.SaveTipCoinbaseOuts()
		g.AcceptTipBlock()

		outs = g.OldestCoinbaseOuts()
		g.NextBlock("bagain", nil, outs[1:], func(b *wire.MsgBlock) {
			b.AddTransaction(emission(height+1, 1))
		})
		rejectTipSKAEmission(g, alreadyEmittedMsg)

		g.SetTip("bemit")
		g.NextBlock("bgood", nil, outs[1:])
		g.AcceptTipBlock()
		g.ExpectTip("bgood")
	})

	t.Run("UnexpectedNonce", func(t *testing.T) {
		g, emission := newSKAEmissionRuleHarness(t, 1, 100)
		parent := g.TipName()

		//   ... -> bsvh -> bnonce  (first SKA1 emission signed with nonce 2)
		//              \-> bnonce0 (first SKA1 emission signed with nonce 0)
		//              \-> bgood
		height := int64(g.Tip().Header.Height) + 1
		outs := g.OldestCoinbaseOuts()
		g.NextBlock("bnonce", nil, outs[1:], func(b *wire.MsgBlock) {
			b.AddTransaction(emission(height, 2))
		})
		rejectTipSKAEmission(g, invalidNonceMsg+"2")

		g.SetTip(parent)
		g.NextBlock("bnonce0", nil, outs[1:], func(b *wire.MsgBlock) {
			b.AddTransaction(emission(height, 0))
		})
		rejectTipSKAEmission(g, invalidNonceMsg+"0")

		g.SetTip(parent)
		g.NextBlock("bgood", nil, outs[1:])
		g.AcceptTipBlock()
		g.ExpectTip("bgood")
	})

	t.Run("ReplayAfterWindow", func(t *testing.T) {
		const window = 2
		g, emission := newSKAEmissionRuleHarness(t, 1, window)

		//   ... -> bsvh -> bemit -> bw0 -> ... -> bw2 -> breplay
		//                                              \-> bnoexpiry
		//                                              \-> bgood
		//
		// breplay repeats the emission of bemit after the window has closed and
		// bnoexpiry repeats it without an expiry.
		height := int64(g.Tip().Header.Height) + 1
		emitTx := emission(height, 1)
		outs := g.OldestCoinbaseOuts()
		g.NextBlock("bemit", nil, outs[1:], func(b *wire.MsgBlock) {
			b.AddTransaction(emitTx)
		})
		g.SaveTipCoinbaseOuts()
		g.AcceptTipBlock()
		for i := 0; i <= window; i++ {
			outs := g.OldestCoinbaseOuts()
			g.NextBlock(fmt.Sprintf("bw%d", i), nil, outs[1:])
			g.SaveTipCoinbaseOuts()
			g.AcceptTipBlock()
		}
		parent := g.TipName()

		outs = g.OldestCoinbaseOuts()
		g.NextBlock("breplay", nil, outs[1:], func(b *wire.MsgBlock) {
			b.AddTransaction(emitTx)
		})
		g.RejectTipBlock(ErrExpiredTx)
		expectKnownInvalid(g, "breplay", true)

		g.SetTip(parent)
		noExpiryTx := emitTx.Copy()
		noExpiryTx.Expiry = wire.NoExpiryValue
		g.NextBlock("bnoexpiry", nil, outs[1:], func(b *wire.MsgBlock) {
			b.AddTransaction(noExpiryTx)
		})
		g.RejectTipBlock(ErrInvalidSKAEmission)
		expectKnownInvalid(g, "bnoexpiry", true)

		g.SetTip(parent)
		g.NextBlock("bgood", nil, outs[1:])
		g.AcceptTipBlock()
		g.ExpectTip("bgood")
	})

	t.Run("RuleViolations", func(t *testing.T) {
		g, emission := newSKAEmissionRuleHarness(t, 1, 100)
		parent := g.TipName()
		height := int64(g.Tip().Header.Height) + 1
		outs := g.OldestCoinbaseOuts()

		// bauthver through bmulti each hold the valid SKA1 emission at this
		// height with one change that breaks a single rule, signed after the
		// change.  bnoncesig and bnonceska break a rule next to an emission
		// with an unexpected nonce, which must not hide the violation.
		//
		//   ... -> bsvh -> bauthver  (authorization encoded as version 2)
		//              \-> blocklock (lock time set)
		//              \-> bexpiry   (expiry past the window end)
		//              \-> bwrongkey (signed with another key)
		//              \-> baddr     (output pays another script hash)
		//              \-> bamount   (output and authorized amount one atom short)
		//              \-> bauthamt  (authorized amount one atom short)
		//              \-> bcointype (SKA2 authorization on SKA1 outputs)
		//              \-> bnokey    (authorization for unconfigured SKA3)
		//              \-> bvote     (SKA2 emission without its activation vote)
		//              \-> bmulti    (two SKA1 emissions)
		//              \-> bnoncesig (nonce 2 emission and a forged signature)
		//              \-> bnonceska (nonce 2 emission and a payment in SKA3)
		//              \-> bgood -> bnonce (nonce 2 emission before any SKA1
		//                                   emission)
		rejectSibling := func(blockName string, txns ...*wire.MsgTx) {
			t.Helper()

			g.SetTip(parent)
			g.NextBlock(blockName, nil, outs[1:], func(b *wire.MsgBlock) {
				for _, tx := range txns {
					b.AddTransaction(tx)
				}
			})
			g.RejectTipBlock(ErrInvalidSKAEmission)
			expectKnownInvalid(g, blockName, true)
		}

		// Byte 4 is the authorization version, after the 4-byte SKA marker.
		authVer := emission(height, 1)
		authVer.TxIn[0].SignatureScript[4] = 0x02
		rejectSibling("bauthver", authVer)

		rejectSibling("blocklock", emission(height, 1,
			func(tx *wire.MsgTx, _ *chaincfg.SKAEmissionAuth) {
				tx.LockTime = 1
			}))

		rejectSibling("bexpiry", emission(height, 1,
			func(tx *wire.MsgTx, _ *chaincfg.SKAEmissionAuth) {
				tx.Expiry++
			}))

		otherKey, err := secp256k1.GeneratePrivateKey()
		if err != nil {
			t.Fatalf("failed to generate key: %v", err)
		}
		wrongKey := emission(height, 1)
		signEmissionTx(t, wrongKey, &chaincfg.SKAEmissionAuth{
			EmissionKey: otherKey.PubKey(),
			CoinType:    1,
			Nonce:       1,
			Amount:      wrongKey.TxOut[0].SKAValue,
			Height:      height,
		}, otherKey, g.chain.chainParams)
		rejectSibling("bwrongkey", wrongKey)

		rejectSibling("baddr", emission(height, 1,
			func(tx *wire.MsgTx, _ *chaincfg.SKAEmissionAuth) {
				tx.TxOut[0].PkScript[2] ^= 0xff
			}))

		rejectSibling("bamount", emission(height, 1,
			func(tx *wire.MsgTx, auth *chaincfg.SKAEmissionAuth) {
				auth.Amount = new(big.Int).Sub(auth.Amount, big.NewInt(1))
				tx.TxOut[0].SKAValue = auth.Amount
			}))

		rejectSibling("bauthamt", emission(height, 1,
			func(_ *wire.MsgTx, auth *chaincfg.SKAEmissionAuth) {
				auth.Amount = new(big.Int).Sub(auth.Amount, big.NewInt(1))
			}))

		rejectSibling("bcointype", emission(height, 1,
			func(_ *wire.MsgTx, auth *chaincfg.SKAEmissionAuth) {
				auth.CoinType = 2
			}))

		rejectSibling("bnokey", emission(height, 1,
			func(_ *wire.MsgTx, auth *chaincfg.SKAEmissionAuth) {
				auth.CoinType = 3
			}))

		rejectSibling("bvote", emission(height, 1,
			func(tx *wire.MsgTx, auth *chaincfg.SKAEmissionAuth) {
				tx.TxOut[0].CoinType = 2
				auth.CoinType = 2
			}))

		rejectSibling("bmulti", emission(height, 1), emission(height, 1,
			func(tx *wire.MsgTx, _ *chaincfg.SKAEmissionAuth) {
				tx.Expiry--
			}))

		badSigTx := emission(height, 1)
		badSigTx.Expiry--
		rejectSibling("bnoncesig", emission(height, 2), badSigTx)

		g.SetTip(parent)
		g.NextBlock("bnonceska", &outs[0], outs[1:], func(b *wire.MsgBlock) {
			out := b.Transactions[1].TxOut[0]
			out.CoinType, out.SKAValue, out.Value = 3, big.NewInt(out.Value), 0
			b.AddTransaction(emission(height, 2))
		})
		g.RejectTipBlock(ErrInvalidSKAEmission)
		expectKnownInvalid(g, "bnonceska", true)

		g.SetTip(parent)
		g.NextBlock("bgood", nil, outs[1:])
		g.SaveTipCoinbaseOuts()
		g.AcceptTipBlock()
		g.ExpectTip("bgood")

		outs = g.OldestCoinbaseOuts()
		g.NextBlock("bnonce", nil, outs[1:], func(b *wire.MsgBlock) {
			b.AddTransaction(emission(height+1, 2))
		})
		rejectTipSKAEmission(g, invalidNonceMsg+"2")
	})
}

// expectSKA1Emitted ensures the chain state reports SKA1 as emitted or not.
func expectSKA1Emitted(g *chaingenHarness, want bool) {
	g.t.Helper()
	if got := g.chain.HasSKAEmissionOccurred(1); got != want {
		g.t.Errorf("SKA1 emitted: got %v, want %v", got, want)
	}
}

// expectUnspent ensures the utxo set at the current tip holds output 0 of tx
// as unspent.
func expectUnspent(g *chaingenHarness, tx *wire.MsgTx) {
	g.t.Helper()
	op := wire.OutPoint{Hash: tx.TxHash(), Tree: wire.TxTreeRegular}
	entry, err := g.chain.FetchUtxoEntry(op)
	if err != nil {
		g.t.Fatalf("FetchUtxoEntry(%v): %v", op, err)
	}
	if entry == nil || entry.IsSpent() {
		g.t.Errorf("output %v is not unspent", op)
	}
}

// TestSKAEmissionAncestry ensures a block is checked for an earlier emission of
// the coin type it emits against its own ancestors, including on side chains
// and across blocks that disapprove the regular tree of their parent.
func TestSKAEmissionAncestry(t *testing.T) {
	t.Run("SideBranch", func(t *testing.T) {
		g, emission := newSKAEmissionRuleHarness(t, 1, 100)
		fork := g.TipName()
		height := int64(g.Tip().Header.Height) + 1

		//   ... -> bsvh -> bmain0 -> bmain1
		//              \-> bside0 -> bside1 -> bside2
		//                        \-> bside1good -> bside2good
		//
		// bside0 emits SKA1 and bside1 emits it again.
		g.NextBlock("bmain0", nil, nil)
		g.AcceptTipBlock()
		g.NextBlock("bmain1", nil, nil)
		g.AcceptTipBlock()

		g.SetTip(fork)
		emitTx := emission(height, 1)
		g.NextBlock("bside0", nil, nil, func(b *wire.MsgBlock) {
			b.AddTransaction(emitTx)
		})
		g.AcceptedToSideChainWithExpectedTip("bmain1")
		g.NextBlock("bside1", nil, nil, func(b *wire.MsgBlock) {
			b.AddTransaction(emission(height+1, 1))
		})
		rejectTipSKAEmission(g, alreadyEmittedMsg)
		g.NextBlock("bside2", nil, nil)
		g.RejectTipBlock(ErrInvalidAncestorBlock)
		g.ExpectTip("bmain1")

		g.SetTip("bside0")
		g.NextBlock("bside1good", nil, nil)
		g.AcceptedToSideChainWithExpectedTip("bmain1")
		g.NextBlock("bside2good", nil, nil)
		g.AcceptTipBlock()

		expectSKA1Emitted(g, true)
		expectUnspent(g, emitTx)
	})

	t.Run("ApprovedAncestor", func(t *testing.T) {
		g, emission := newSKAEmissionRuleHarness(t, 1, 100)
		height := int64(g.Tip().Header.Height) + 1

		//   ... -> bsvh -> bemit -> ba0 -> ba1 -> bdeep (emits again)
		//                                     \-> ba2 -> bdeep2 (emits again)
		g.NextBlock("bemit", nil, nil, func(b *wire.MsgBlock) {
			b.AddTransaction(emission(height, 1))
		})
		g.AcceptTipBlock()
		for i := 0; i < 2; i++ {
			g.NextBlock(fmt.Sprintf("ba%d", i), nil, nil)
			g.AcceptTipBlock()
		}
		g.NextBlock("bdeep", nil, nil, func(b *wire.MsgBlock) {
			b.AddTransaction(emission(height+3, 1))
		})
		rejectTipSKAEmission(g, alreadyEmittedMsg)

		g.SetTip("ba1")
		g.NextBlock("ba2", nil, nil)
		g.AcceptTipBlock()
		g.NextBlock("bdeep2", nil, nil, func(b *wire.MsgBlock) {
			b.AddTransaction(emission(height+4, 1))
		})
		rejectTipSKAEmission(g, alreadyEmittedMsg)
	})

	t.Run("Disapproval", func(t *testing.T) {
		g, emission := newSKAEmissionRuleHarness(t, 1, 100)
		height := int64(g.Tip().Header.Height) + 1
		disapprove := func(b *wire.MsgBlock) {
			b.Header.VoteBits &^= dcrutil.BlockValid
			g.ReplaceVoteBits(0)(b)
		}

		//   ... -> bsvh -> bemit -> bdis (disapproves bemit) -> breemit
		//                       \-> bdisagain (disapproves bemit, emits again)
		//                       \-> bother0 -> bother1 -> bother2
		emitTx := emission(height, 1)
		g.NextBlock("bemit", nil, nil, func(b *wire.MsgBlock) {
			b.AddTransaction(emitTx)
		})
		g.AcceptTipBlock()

		g.NextBlock("bdis", nil, nil, disapprove)
		g.AssertTipDisapprovesPrevious()
		g.AcceptTipBlock()
		expectSKA1Emitted(g, true)

		g.SetTip("bemit")
		g.NextBlock("bdisagain", nil, nil, disapprove, func(b *wire.MsgBlock) {
			b.AddTransaction(emission(height+1, 1))
		})
		rejectTipSKAEmission(g, alreadyEmittedMsg)

		// A disapproved emission still counts, so the coin type cannot be
		// emitted again after the disapproval.
		g.SetTip("bdis")
		g.NextBlock("breemit", nil, nil, func(b *wire.MsgBlock) {
			b.AddTransaction(emission(height+2, 1))
		})
		rejectTipSKAEmission(g, alreadyEmittedMsg)

		// Reorganizing away from bdis restores the emission of bemit.
		g.SetTip("bemit")
		for i := 0; i < 3; i++ {
			name := fmt.Sprintf("bother%d", i)
			g.NextBlock(name, nil, nil)
			g.AcceptBlockData(name)
		}
		g.ExpectTip("bother2")
		expectSKA1Emitted(g, true)
		expectUnspent(g, emitTx)
	})

	t.Run("MemoPerBlock", func(t *testing.T) {
		g, emission := newSKAEmissionRuleHarness(t, 1, 100)
		fork := g.TipName()
		start := int64(g.Tip().Header.Height) + 1
		addTx := func(tx *wire.MsgTx) func(*wire.MsgBlock) {
			return func(b *wire.MsgBlock) { b.AddTransaction(tx) }
		}

		//   ... -> bsvh -> ba0 (emits) -> ba1 -> ba2 -> ba3 (emits again)
		//              \-> bb0 -> bb1 -> bb2 -> bb3 (emits)
		//
		// Checking bb3 records for bb0 to bb2 that their ancestry does not
		// emit SKA1, which must not carry over to ba0 to ba2 at the same
		// heights.
		g.NextBlock("ba0", nil, nil, addTx(emission(start, 1)))
		g.AcceptTipBlock()
		for i := 1; i <= 2; i++ {
			g.NextBlock(fmt.Sprintf("ba%d", i), nil, nil)
			g.AcceptTipBlock()
		}
		g.SetTip(fork)
		for i := 0; i <= 2; i++ {
			g.NextBlock(fmt.Sprintf("bb%d", i), nil, nil)
			g.AcceptedToSideChainWithExpectedTip("ba2")
		}
		g.NextBlock("bb3", nil, nil, addTx(emission(start+3, 1,
			func(tx *wire.MsgTx, _ *chaincfg.SKAEmissionAuth) {
				tx.Expiry--
			})))
		g.AcceptTipBlock()

		g.SetTip("ba2")
		g.NextBlock("ba3", nil, nil, addTx(emission(start+3, 1)))
		rejectTipSKAEmission(g, alreadyEmittedMsg)
		g.ExpectTip("bb3")
	})

	t.Run("MemoWindowStart", func(t *testing.T) {
		g, emission := newSKAEmissionRuleHarness(t, 1, 100)
		start := int64(g.Tip().Header.Height) + 1

		//   ... -> bsvh -> bc0 -> bx1 -> bx2 (emits)
		//                     \-> by1 -> by2 (emits)
		//
		// bc0 is the first block of the window and emits nothing, so its
		// record from checking bx2 must not reject by2.
		g.NextBlock("bc0", nil, nil)
		g.AcceptTipBlock()
		g.NextBlock("bx1", nil, nil)
		g.AcceptTipBlock()
		g.NextBlock("bx2", nil, nil, func(b *wire.MsgBlock) {
			b.AddTransaction(emission(start+2, 1))
		})
		g.AcceptTipBlock()

		g.SetTip("bc0")
		g.NextBlock("by1", nil, nil)
		g.AcceptedToSideChainWithExpectedTip("bx2")
		g.NextBlock("by2", nil, nil, func(b *wire.MsgBlock) {
			b.AddTransaction(emission(start+2, 1))
		})
		g.AcceptedToSideChainWithExpectedTip("bx2")
	})

	t.Run("TemplateOnParent", func(t *testing.T) {
		g, emission := newSKAEmissionRuleHarness(t, 1, 100)
		parent := g.TipName()
		height := int64(g.Tip().Header.Height) + 1
		emitTx := emission(height, 1)

		//   ... -> bsvh -> bemit
		//              \-> btmpl (template with the same emission)
		//
		// A template built on the tip's parent, as when too few votes approve
		// the tip, may carry the tip's emission.
		g.NextBlock("bemit", nil, nil, func(b *wire.MsgBlock) {
			b.AddTransaction(emitTx)
		})
		g.AcceptTipBlock()

		g.SetTip(parent)
		g.NextBlock("btmpl", nil, nil, func(b *wire.MsgBlock) {
			b.AddTransaction(emitTx)
		})
		err := g.chain.CheckConnectBlockTemplate(dcrutil.NewBlock(g.Tip()))
		if err != nil {
			t.Fatalf("template on the tip's parent with the tip's emission "+
				"rejected: %v", err)
		}
	})
}

// TestSKAEmissionAncestryCoinTypes ensures the ancestry of a block is checked
// per coin type: a block whose ancestry emitted SKA1 can still emit SKA2 once
// its activation vote has passed.
func TestSKAEmissionAncestryCoinTypes(t *testing.T) {
	// The parameters vote quickly and carry the activation vote from
	// simnet, and the emission window opens right after it activates.
	const deployVer = 12
	g, emission := newSKAEmissionRuleHarness(t, 0, 100,
		func(params *chaincfg.Params) {
			quick := cloneParams(quickVoteActivationParams())
			quick.SKACoins = params.SKACoins
			quick.InitialSKATypes = params.InitialSKATypes
			quick.Deployments[deployVer] =
				chaincfg.SimNetParams().Deployments[deployVer]
			start := quick.StakeValidationHeight +
				3*int64(quick.RuleChangeActivationInterval)
			for _, config := range quick.SKACoins {
				config.EmissionHeight = int32(start)
			}
			*params = *quick
		})
	g.AdvanceFromSVHToActiveAgendas(chaincfg.VoteIDActivateSKA2)
	start := int64(g.Params().SKACoins[1].EmissionHeight)
	if tip := int64(g.Tip().Header.Height); tip != start-1 {
		t.Fatalf("tip at height %d, want %d before the emission window",
			tip, start-1)
	}

	// next builds the named block on the current tip with the transactions,
	// buying tickets with the given outputs so the small ticket pool stays
	// full.
	next := func(name string, outs []chaingen.SpendableOut,
		txns ...*wire.MsgTx) {

		t.Helper()
		g.NextBlock(name, nil, outs[1:], chaingen.ReplaceBlockVersion(deployVer),
			chaingen.ReplaceStakeVersion(deployVer),
			chaingen.ReplaceVoteVersions(deployVer), func(b *wire.MsgBlock) {
				for _, tx := range txns {
					b.AddTransaction(tx)
				}
			})
	}
	asSKA2 := func(tx *wire.MsgTx, auth *chaincfg.SKAEmissionAuth) {
		auth.CoinType = 2
		for _, out := range tx.TxOut {
			out.CoinType = 2
		}
	}

	//   ... -> bva# -> bemit1 (SKA1) -> bx -> bagain (SKA1 again)
	//                                     \-> bska2 (SKA2)
	//
	// Checking bagain records that the ancestry of bx emits SKA1, which must
	// not reject the SKA2 emission of bska2.
	next("bemit1", g.OldestCoinbaseOuts(), emission(start, 1))
	g.SaveTipCoinbaseOuts()
	g.AcceptTipBlock()
	next("bx", g.OldestCoinbaseOuts())
	g.SaveTipCoinbaseOuts()
	g.AcceptTipBlock()
	outs := g.OldestCoinbaseOuts()
	next("bagain", outs, emission(start+2, 1))
	rejectTipSKAEmission(g, alreadyEmittedMsg)

	g.SetTip("bx")
	next("bska2", outs, emission(start+2, 1, asSKA2))
	g.AcceptTipBlock()
	if !g.chain.HasSKAEmissionOccurred(2) {
		t.Fatal("SKA2 not recorded as emitted")
	}
}
