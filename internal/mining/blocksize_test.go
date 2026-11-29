// Copyright (c) 2026 The Monetarium developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package mining

import (
	"maps"
	"math/big"
	"slices"
	"testing"

	"github.com/monetarium/monetarium-node/blockchain/stake"
	"github.com/monetarium/monetarium-node/blockchain/standalone"
	"github.com/monetarium/monetarium-node/chaincfg"
	"github.com/monetarium/monetarium-node/cointype"
	"github.com/monetarium/monetarium-node/dcrec"
	"github.com/monetarium/monetarium-node/dcrutil"
	"github.com/monetarium/monetarium-node/internal/blockalloc"
	"github.com/monetarium/monetarium-node/txscript"
	"github.com/monetarium/monetarium-node/txscript/sign"
	"github.com/monetarium/monetarium-node/wire"
)

// validatorCoinType mirrors the coin type mapping of the consensus block space
// check (validateBlockSpaceAllocation in internal/blockchain).
func validatorCoinType(tx *wire.MsgTx) cointype.CoinType {
	switch {
	case standalone.IsCoinBaseTx(tx, true), stake.IsTreasuryBase(tx):
		return cointype.CoinTypeVAR
	case stake.DetermineTxType(tx) == stake.TxTypeSSFee:
		for _, out := range tx.TxOut {
			if len(out.PkScript) > 0 && out.PkScript[0] == txscript.OP_RETURN {
				continue
			}
			return out.CoinType
		}
		return cointype.CoinTypeVAR
	case len(tx.TxOut) > 0:
		return tx.TxOut[0].CoinType
	}
	return cointype.CoinTypeVAR
}

// assertValidatorAccepts applies the consensus size and per-coin allocation
// checks to a template: serialized size against the consensus maximum, and
// the bytes of every coin type in both trees against the allocation the
// validator computes from them.  It returns the bytes per coin type.
func assertValidatorAccepts(t *testing.T, params *chaincfg.Params, block *wire.MsgBlock) map[cointype.CoinType]uint32 {
	t.Helper()
	maxSize := uint32(params.MaximumBlockSizes[0])
	if size := uint32(block.SerializeSize()); size > maxSize {
		t.Errorf("block size %d exceeds the consensus maximum %d", size, maxSize)
	}
	used := make(map[cointype.CoinType]uint32)
	for _, tx := range block.Transactions {
		used[validatorCoinType(tx)] += uint32(tx.SerializeSize())
	}
	for _, tx := range block.STransactions {
		used[validatorCoinType(tx)] += uint32(tx.SerializeSize())
	}
	alloc := blockalloc.NewBlockSpaceAllocator(maxSize, params).AllocateBlockSpace(used)
	for _, ct := range slices.Sorted(maps.Keys(used)) {
		if a := alloc.GetAllocationForCoinType(ct); a != nil && used[ct] > a.FinalAllocation {
			t.Errorf("%v uses %d bytes, the validator allows %d (bytes by coin %v)",
				ct, used[ct], a.FinalAllocation, used)
		}
	}
	return used
}

// signAll signs every input of tx with the harness key.
func (m *miningHarness) signAll(t *testing.T, tx *wire.MsgTx) {
	t.Helper()
	for i := range tx.TxIn {
		ss, err := sign.SignatureScript(tx, i, m.payScript, txscript.SigHashAll,
			m.signKey, dcrec.STEcdsaSecp256k1, true)
		if err != nil {
			t.Fatal(err)
		}
		tx.TxIn[i].SignatureScript = ss
	}
}

// addSKALoad adds n single-input SKA transactions of the given coin type to
// the tx source, each paying the coin's minimum relay fee for a whole kB.  A
// non-zero pad adds a null data output of that many bytes, so that block size
// rather than the sigop limit bounds a large block.  It returns their total
// size.
func (m *miningHarness) addSKALoad(t *testing.T, ct cointype.CoinType, n, pad int) uint32 {
	t.Helper()
	height := m.chain.bestState.Height
	// The fee grows by one atom per coin type, so coin types never tie in the
	// heap and the template is the same on every run.
	fee := new(big.Int).Add(m.chainParams.SKACoins[ct].MinRelayTxFee, big.NewInt(int64(ct)))
	value := new(big.Int).Mul(fee, big.NewInt(10))
	fund := wire.NewMsgTx()
	fund.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Index: uint32(ct)},
		Sequence: wire.MaxTxInSequenceNum})
	for i := 0; i < n; i++ {
		fund.AddTxOut(&wire.TxOut{CoinType: ct, SKAValue: value,
			Version: m.payScriptVer, PkScript: m.payScript})
	}
	m.AddFakeUTXO(dcrutil.NewTx(fund), height, uint32(ct), m.chain.isTreasuryAgendaActive)
	var size uint32
	for i := 0; i < n; i++ {
		tx := wire.NewMsgTx()
		tx.Expiry = wire.NoExpiryValue
		tx.AddTxIn(&wire.TxIn{
			PreviousOutPoint: wire.OutPoint{Hash: fund.TxHash(), Index: uint32(i)},
			Sequence:         wire.MaxTxInSequenceNum, SKAValueIn: value})
		tx.AddTxOut(&wire.TxOut{CoinType: ct, SKAValue: new(big.Int).Sub(value, fee),
			Version: m.payScriptVer, PkScript: m.payScript})
		if pad > 0 {
			script, err := txscript.NewScriptBuilder().AddOp(txscript.OP_RETURN).
				AddData(make([]byte, pad)).Script()
			if err != nil {
				t.Fatal(err)
			}
			tx.AddTxOut(&wire.TxOut{CoinType: ct, SKAValue: new(big.Int), PkScript: script})
		}
		m.signAll(t, tx)
		utx := dcrutil.NewTx(tx)
		utx.SetTree(wire.TxTreeRegular)
		m.txSource.addTransaction(utx, stake.TxTypeRegular, height, 0, 1)
		m.txSource.pool[*utx.Hash()].SKAFee = new(big.Int).Set(fee)
		size += uint32(tx.SerializeSize())
	}
	return size
}

// addVARLoad adds n VAR transactions paying fee each to the tx source, funded
// from out, and returns their total size.
func (m *miningHarness) addVARLoad(t *testing.T, out spendableOutput, n int, fee int64) uint32 {
	t.Helper()
	height := m.chain.bestState.Height
	base, err := m.CreateSignedTx([]spendableOutput{out}, uint32(n))
	if err != nil {
		t.Fatal(err)
	}
	m.AddFakeUTXO(base, height, 7, m.chain.isTreasuryAgendaActive)
	var size uint32
	for i := 0; i < n; i++ {
		tx, err := m.CreateSignedTx([]spendableOutput{txOutToSpendableOut(base,
			uint32(i), wire.TxTreeRegular)}, 1, func(tx *wire.MsgTx) { tx.TxOut[0].Value -= fee })
		if err != nil {
			t.Fatal(err)
		}
		tx.SetTree(wire.TxTreeRegular)
		m.txSource.addTransaction(tx, stake.TxTypeRegular, height, fee, 1)
		size += uint32(tx.MsgTx().SerializeSize())
	}
	return size
}

// addVotes moves the harness chain to stake validation height and adds a full
// set of votes to the tx source, so the template pays fees out through SSFee
// transactions.  It returns an output left over for further funding.
func (m *miningHarness) addVotes(t *testing.T, outs []spendableOutput) spendableOutput {
	t.Helper()
	return m.addVotesAt(t, outs, m.chainParams.StakeValidationHeight,
		int(m.chainParams.TicketsPerBlock))
}

// addVotesAt moves the harness chain tip to tipHeight and adds votes from the
// first voting of TicketsPerBlock winning tickets; the others are missed.  It
// returns an output left over for further funding.
func (m *miningHarness) addVotesAt(t *testing.T, outs []spendableOutput, tipHeight int64, voting int) spendableOutput {
	t.Helper()
	n := int(m.chainParams.TicketsPerBlock)
	base, err := m.CreateSignedTx(outs, uint32(n+1))
	if err != nil {
		t.Fatal(err)
	}
	m.AddFakeUTXO(base, m.chain.bestState.Height, 1, m.chain.isTreasuryAgendaActive)
	m.chain.bestState.Height = m.chainParams.StakeEnabledHeight + 1
	tickets := make([]*dcrutil.Tx, n)
	for i := range tickets {
		src, err := m.CreateSignedTx([]spendableOutput{txOutToSpendableOut(base,
			uint32(i), wire.TxTreeRegular)}, 1)
		if err != nil {
			t.Fatal(err)
		}
		if tickets[i], err = m.CreateTicketPurchase(src, 40000); err != nil {
			t.Fatal(err)
		}
		m.AddFakeUTXO(tickets[i], m.chain.bestState.Height, uint32(i+1),
			m.chain.isTreasuryAgendaActive)
	}
	m.chain.bestState.Height = tipHeight
	for i, ticket := range tickets {
		m.chain.bestState.NextWinningTickets = append(
			m.chain.bestState.NextWinningTickets, *ticket.Hash())
		if i >= voting {
			continue
		}
		vote, err := m.CreateVote(ticket)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.AddTransactionToTxSource(vote); err != nil {
			t.Fatal(err)
		}
	}
	return txOutToSpendableOut(base, uint32(n), wire.TxTreeRegular)
}

// addVARBundles adds n pairs of VAR transactions to the tx source, funded
// from out: a large parent paying a low fee and a small child paying a high
// one, so each child is popped with its parent as a bundle.  It returns their
// total size.
func (m *miningHarness) addVARBundles(t *testing.T, out spendableOutput, n int) uint32 {
	t.Helper()
	height := m.chain.bestState.Height
	var size uint32
	for _, out := range m.splitOut(t, out, n) {
		for _, step := range []struct {
			outputs uint32
			fee     int64
		}{{40, 2e4}, {1, 1e5}} {
			tx, err := m.CreateSignedTx([]spendableOutput{out}, step.outputs,
				func(tx *wire.MsgTx) { tx.TxOut[0].Value -= step.fee })
			if err != nil {
				t.Fatal(err)
			}
			tx.SetTree(wire.TxTreeRegular)
			m.txSource.addTransaction(tx, stake.TxTypeRegular, height, step.fee, 1)
			size += uint32(tx.MsgTx().SerializeSize())
			out = txOutToSpendableOut(tx, 0, wire.TxTreeRegular)
		}
	}
	return size
}

// splitOut splits out into n confirmed outputs.
func (m *miningHarness) splitOut(t *testing.T, out spendableOutput, n int) []spendableOutput {
	t.Helper()
	tx, err := m.CreateSignedTx([]spendableOutput{out}, uint32(n))
	if err != nil {
		t.Fatal(err)
	}
	m.AddFakeUTXO(tx, m.chain.bestState.Height, 6, m.chain.isTreasuryAgendaActive)
	outs := make([]spendableOutput, n)
	for i := range outs {
		outs[i] = txOutToSpendableOut(tx, uint32(i), wire.TxTreeRegular)
	}
	return outs
}

// addExactVARTx adds one VAR transaction of exactly size bytes to the tx
// source, funded from out, padding it with payout outputs and a final
// OP_RETURN.
func (m *miningHarness) addExactVARTx(t *testing.T, out spendableOutput, size int) {
	t.Helper()
	const fee = 1e7
	outputs, pad := 1, 0
	for range 20 {
		tx, err := m.CreateSignedTx([]spendableOutput{out}, uint32(outputs),
			func(tx *wire.MsgTx) {
				tx.TxOut[0].Value -= fee
				tx.AddTxOut(&wire.TxOut{PkScript: append([]byte{txscript.OP_RETURN,
					byte(pad)}, make([]byte, pad)...)})
			})
		if err != nil {
			t.Fatal(err)
		}
		short := size - tx.MsgTx().SerializeSize()
		if short == 0 {
			tx.SetTree(wire.TxTreeRegular)
			m.txSource.addTransaction(tx, stake.TxTypeRegular, m.chain.bestState.Height, fee, 1)
			return
		}
		// A payout output takes 36 bytes; the pad, a single-byte push,
		// takes up to 75 and absorbs the rest (floor division keeps it in
		// [20, 56) when a pass overshoots).
		n := short + pad - 20
		d := n / 36
		if n%36 < 0 {
			d--
		}
		outputs += d
		pad = n - 36*d + 20
	}
	t.Fatalf("no VAR transaction of exactly %d bytes", size)
}

// addLargeVARTx adds one VAR transaction with the given number of outputs to
// the tx source, funded from out.
func (m *miningHarness) addLargeVARTx(t *testing.T, out spendableOutput, outputs int) {
	t.Helper()
	tx, err := m.CreateSignedTx([]spendableOutput{out}, uint32(outputs),
		func(tx *wire.MsgTx) { tx.TxOut[0].Value -= 1e7 })
	if err != nil {
		t.Fatal(err)
	}
	tx.SetTree(wire.TxTreeRegular)
	m.txSource.addTransaction(tx, stake.TxTypeRegular, m.chain.bestState.Height, 1e7, 1)
}

// addTickets adds n ticket purchases to the tx source, funded from out.
func (m *miningHarness) addTickets(t *testing.T, out spendableOutput, n int) {
	t.Helper()
	height := m.chain.bestState.Height
	base, err := m.CreateSignedTx([]spendableOutput{out}, uint32(n))
	if err != nil {
		t.Fatal(err)
	}
	m.AddFakeUTXO(base, height, 8, m.chain.isTreasuryAgendaActive)
	for i := 0; i < n; i++ {
		src, err := m.CreateSignedTx([]spendableOutput{txOutToSpendableOut(base,
			uint32(i), wire.TxTreeRegular)}, 1)
		if err != nil {
			t.Fatal(err)
		}
		m.AddFakeUTXO(src, height, uint32(9+i), m.chain.isTreasuryAgendaActive)
		ticket, err := m.CreateTicketPurchase(src, 40000)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.AddTransactionToTxSource(ticket); err != nil {
			t.Fatal(err)
		}
	}
}

// twoSKA returns mainnet parameters with a second SKA type active, so the
// allocator splits the SKA share between two types.
func twoSKA() *chaincfg.Params {
	p := chaincfg.MainNetParams()
	ska2 := *p.SKACoins[1]
	ska2.CoinType = 2
	p.SKACoins[2] = &ska2
	return p
}

// cheapSKA returns mainnet parameters with SKA1 relaying at the given fee per
// transaction, low enough for VAR transactions to outbid SKA ones.
func cheapSKA(fee int64) *chaincfg.Params {
	p := chaincfg.MainNetParams()
	ska1 := *p.SKACoins[1]
	ska1.MinRelayTxFee = big.NewInt(fee)
	p.SKACoins[1] = &ska1
	return p
}

// TestNewBlockTemplateFitsUnderSKALoad builds templates with SKA demand above
// the block size and checks that every one stays within the policy maximum,
// passes the validator's size and per-coin allocation checks, keeps VAR's
// share while VAR has demand, and lets SKA take the whole block without it.
func TestNewBlockTemplateFitsUnderSKALoad(t *testing.T) {
	tests := []struct {
		name      string
		params    *chaincfg.Params
		policyMax uint32 // 0 keeps the harness default
		ska       map[cointype.CoinType]int
		skaPad    int
		numVAR    int
		tickets   int // ticket purchases in the tx source
		largeVAR  int // outputs of one VAR tx larger than VAR's base share
		votes     bool
		varFirst  bool // VAR outbids SKA, so it can take more than its base share
		cheapVAR  int  // VAR transactions that SKA outbids, besides numVAR
		bundles   int  // VAR bundles of a large parent and a small child
		exactVAR  bool // one VAR transaction of exactly the base share
		overVAR   bool // one VAR transaction a byte over the base share
		allSKA    bool // SKA demand fits beside VAR's held-back share
	}{{
		name:   "mainnet one SKA type, VAR demand",
		params: chaincfg.MainNetParams(),
		ska:    map[cointype.CoinType]int{1: 2200},
		numVAR: 300,
	}, {
		name:   "mainnet one SKA type, VAR demand, votes",
		params: chaincfg.MainNetParams(),
		ska:    map[cointype.CoinType]int{1: 2200},
		numVAR: 300,
		votes:  true,
	}, {
		name:   "mainnet one SKA type, no VAR demand",
		params: chaincfg.MainNetParams(),
		ska:    map[cointype.CoinType]int{1: 2600},
	}, {
		// Tickets beyond MaxFreshStakePerBlock never fit, so they must not
		// hold space back from SKA.
		name:    "mainnet one SKA type, ticket backlog, no other VAR demand",
		params:  chaincfg.MainNetParams(),
		ska:     map[cointype.CoinType]int{1: 2600},
		tickets: 120,
		votes:   true,
	}, {
		// VAR demand below its base share; votes and tickets must not use
		// up the space held for it.
		name:    "mainnet one SKA type, small VAR demand, votes and tickets",
		params:  chaincfg.MainNetParams(),
		ska:     map[cointype.CoinType]int{1: 2600},
		numVAR:  40,
		tickets: 20,
		votes:   true,
	}, {
		// A VAR tx that can never fit in VAR's base share must not hold
		// space back from SKA.
		name:     "mainnet one SKA type, VAR tx over the base share",
		params:   chaincfg.MainNetParams(),
		ska:      map[cointype.CoinType]int{1: 2600},
		largeVAR: 1200,
	}, {
		// VAR takes its share first; SKA must then fill the rest.
		name:     "mainnet one SKA type relaying below VAR's fee rate, VAR demand",
		params:   cheapSKA(1000),
		ska:      map[cointype.CoinType]int{1: 2600},
		numVAR:   300,
		varFirst: true,
	}, {
		// Part of VAR's share is used before SKA pops; SKA must leave room
		// for the rest only.
		name:     "mainnet one SKA type, VAR fee rates on both sides of SKA's",
		params:   cheapSKA(1e4),
		ska:      map[cointype.CoinType]int{1: 2600},
		numVAR:   90,  // about half the base share, popped before SKA
		cheapVAR: 100, // more than the rest, popped after SKA
		varFirst: true,
	}, {
		name:     "mainnet one SKA type, VAR tx of exactly the base share",
		params:   chaincfg.MainNetParams(),
		ska:      map[cointype.CoinType]int{1: 2600},
		exactVAR: true,
	}, {
		// VAR's bundles are counted as used in full, parents included.
		name:     "mainnet one SKA type relaying below VAR's fee rate, VAR bundles",
		params:   cheapSKA(1000),
		ska:      map[cointype.CoinType]int{1: 2600},
		bundles:  60,
		varFirst: true,
	}, {
		// VAR's final allocation exceeds its base share here, but SKA holds
		// back the base share only.
		name:   "mainnet one SKA type under its share, VAR demand over its base",
		params: chaincfg.MainNetParams(),
		ska:    map[cointype.CoinType]int{1: 1300},
		numVAR: 450,
		allSKA: true,
	}, {
		// The VAR transaction fits VAR's final allocation but not its base
		// share, so it holds nothing back, and SKA, just under its share,
		// keeps all of it.  The VAR transaction then does not fit.
		name:    "mainnet one SKA type just under its share, VAR tx over the base share",
		params:  chaincfg.MainNetParams(),
		ska:     map[cointype.CoinType]int{1: 1470},
		overVAR: true,
		votes:   true,
		allSKA:  true,
	}, {
		name:   "mainnet VAR only, votes",
		params: chaincfg.MainNetParams(),
		numVAR: 1800,
		votes:  true,
	}, {
		name:      "mainnet two SKA types at the consensus maximum",
		params:    twoSKA(),
		policyMax: 393216,
		ska:       map[cointype.CoinType]int{1: 1300, 2: 1300},
		numVAR:    300,
		votes:     true,
	}, {
		name:      "testnet two SKA types at the consensus maximum",
		params:    chaincfg.TestNet3Params(),
		policyMax: 1310720,
		ska:       map[cointype.CoinType]int{1: 2000, 2: 2000},
		skaPad:    300,
		numVAR:    1000,
	}, {
		name:      "testnet two SKA types at the consensus maximum, no VAR demand",
		params:    chaincfg.TestNet3Params(),
		policyMax: 1310720,
		ska:       map[cointype.CoinType]int{1: 2000, 2: 2000},
		skaPad:    300,
	}}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			h, outs, err := newMiningHarness(test.params)
			if err != nil {
				t.Fatal(err)
			}
			if test.policyMax != 0 {
				h.policy.BlockMaxSize = test.policyMax
			}
			out := outs[0]
			if test.votes {
				out = h.addVotes(t, outs)
			}
			skaTypes := slices.Sorted(maps.Keys(test.ska))
			var skaDemand uint32
			for _, ct := range skaTypes {
				skaDemand += h.addSKALoad(t, ct, test.ska[ct], test.skaPad)
			}
			if test.largeVAR > 0 {
				h.addLargeVARTx(t, out, test.largeVAR)
			}
			if test.tickets > 0 {
				h.addTickets(t, out, test.tickets)
			}
			varOuts := h.splitOut(t, out, 4)
			var varDemand uint32
			if test.numVAR > 0 {
				varDemand = h.addVARLoad(t, varOuts[0], test.numVAR, 1e5)
			}
			if test.cheapVAR > 0 {
				varDemand += h.addVARLoad(t, varOuts[1], test.cheapVAR, 4000)
			}
			if test.bundles > 0 {
				varDemand += h.addVARBundles(t, varOuts[3], test.bundles)
			}
			if test.exactVAR {
				varDemand = h.policy.BlockMaxSize / 10
				h.addExactVARTx(t, varOuts[2], int(varDemand))
			}
			if test.overVAR {
				h.addExactVARTx(t, varOuts[2], int(h.policy.BlockMaxSize/10)+1)
			}

			bt, err := h.generator.NewBlockTemplate(h.payAddr)
			if err != nil {
				t.Fatalf("NewBlockTemplate: %v", err)
			}

			size := uint32(bt.Block.SerializeSize())
			policyMax := h.policy.BlockMaxSize
			if size > policyMax {
				t.Errorf("block size %d exceeds the policy maximum %d", size, policyMax)
			}
			used := assertValidatorAccepts(t, test.params, bt.Block)
			if t.Failed() {
				t.FailNow()
			}

			// VAR and SKA bytes of regular, non-coinbase transactions.
			var varRegular, skaRegular uint32
			for _, tx := range bt.Block.Transactions[1:] {
				if tx.TxOut[0].CoinType == cointype.CoinTypeVAR {
					varRegular += uint32(tx.SerializeSize())
				} else {
					skaRegular += uint32(tx.SerializeSize())
				}
			}
			if test.allSKA && skaRegular != skaDemand {
				t.Fatalf("SKA got %d of its %d bytes of demand (bytes by coin %v)",
					skaRegular, skaDemand, used)
			}
			// VAR's regular transactions keep their demand up to VAR's base
			// share, within one transaction of slack, and get no more while SKA
			// outbids them and has demand for the rest of the block.
			base := policyMax / 10
			if want := min(varDemand, base); varRegular+250 < want {
				t.Fatalf("VAR got %d bytes of regular transactions under SKA "+
					"load, want %d (bytes by coin %v)", varRegular, want, used)
			}
			if skaDemand+base >= policyMax && !test.varFirst && varRegular > base+250 {
				t.Fatalf("VAR got %d bytes of regular transactions under SKA "+
					"load, over its base share %d (bytes by coin %v)", varRegular,
					base, used)
			}
			// Demand exceeds the block in every other case, so the template
			// fills it.
			if !test.overVAR && size < policyMax*98/100 {
				t.Fatalf("template filled only %d of %d bytes (bytes by coin %v)",
					size, policyMax, used)
			}
			// SKA staker and miner SSFee transactions per coin type, told
			// apart by the marker in their first output.
			skaSSFee := make(map[cointype.CoinType]map[byte]bool)
			for _, tx := range bt.Block.STransactions {
				if stake.DetermineTxType(tx) != stake.TxTypeSSFee {
					continue
				}
				if size := tx.SerializeSize(); size > maxSSFeeTxSize {
					t.Errorf("SSFee tx of %d bytes exceeds maxSSFeeTxSize", size)
				}
				if ct := tx.TxOut[0].CoinType; ct.IsSKA() {
					if skaSSFee[ct] == nil {
						skaSSFee[ct] = make(map[byte]bool)
					}
					skaSSFee[ct][tx.TxOut[0].PkScript[2]] = true
				}
			}
			if test.votes {
				for _, ct := range skaTypes {
					if !skaSSFee[ct][standalone.SSFeeMarkerS] || !skaSSFee[ct][standalone.SSFeeMarkerM] {
						t.Fatalf("expected staker and miner SSFee txs for %v, got %v",
							ct, skaSSFee[ct])
					}
				}
			}
			t.Logf("size %d of %d, VAR regular %d, bytes by coin %v", size,
				policyMax, varRegular, used)
		})
	}
}

// TestMaxSSFeeTxSize checks maxSSFeeTxSize against the largest SSFee shape the
// template creates: an augmented input and a payout output, both carrying a
// 32-byte SKA amount, the longer (staker) marker and a payout script longer
// than any standard one.
func TestMaxSSFeeTxSize(t *testing.T) {
	amount := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	tx := wire.NewMsgTx()
	tx.Version = wire.TxVersionTreasury
	tx.AddTxIn(&wire.TxIn{Sequence: wire.MaxTxInSequenceNum, SKAValueIn: amount})
	tx.AddTxOut(&wire.TxOut{CoinType: 1, SKAValue: new(big.Int),
		PkScript: stake.CreateStakerSSFeeMarker(1<<31-1, 0xffff)})
	tx.AddTxOut(&wire.TxOut{CoinType: 1, SKAValue: amount, PkScript: make([]byte, 40)})
	if size := tx.SerializeSize(); size > maxSSFeeTxSize {
		t.Fatalf("SSFee tx of %d bytes exceeds maxSSFeeTxSize %d", size, maxSSFeeTxSize)
	}
}

// addEmission adds an SKA emission transaction for ct with the given number of
// outputs to the tx source.  The template checks neither its inputs nor its
// scripts, so only its shape matters here.
func (m *miningHarness) addEmission(ct cointype.CoinType, outputs int) {
	tx := wire.NewMsgTx()
	tx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Index: wire.MaxPrevOutIndex},
		Sequence:         wire.MaxTxInSequenceNum,
		SignatureScript:  []byte{0x01, 'S', 'K', 'A'},
	})
	for range outputs {
		tx.AddTxOut(&wire.TxOut{CoinType: ct, SKAValue: big.NewInt(1e9),
			Version: m.payScriptVer, PkScript: m.payScript})
	}
	utx := dcrutil.NewTx(tx)
	utx.SetTree(wire.TxTreeRegular)
	m.txSource.addTransaction(utx, stake.TxTypeRegular, m.chain.bestState.Height, 0, 0)
	m.txSource.pool[*utx.Hash()].SKAFee = new(big.Int)
}

// addFeelessDiamond adds VAR transactions A, X, Y and C to the tx source: X
// and Y each spend an output of the large A and pay a fee, and C spends both
// and pays none.  C's bundle, sharing A, outbids X's and Y's, so C is popped
// first though it pays no fee itself.
func (m *miningHarness) addFeelessDiamond(t *testing.T, out spendableOutput) {
	t.Helper()
	height := m.chain.bestState.Height
	add := func(inputs []spendableOutput, outputs uint32, fee int64) *dcrutil.Tx {
		tx, err := m.CreateSignedTx(inputs, outputs,
			func(tx *wire.MsgTx) { tx.TxOut[0].Value -= fee })
		if err != nil {
			t.Fatal(err)
		}
		tx.SetTree(wire.TxTreeRegular)
		m.txSource.addTransaction(tx, stake.TxTypeRegular, height, fee, 1)
		return tx
	}
	a := add([]spendableOutput{out}, 40, 0)
	x := add([]spendableOutput{txOutToSpendableOut(a, 0, wire.TxTreeRegular)}, 1, 1e5)
	y := add([]spendableOutput{txOutToSpendableOut(a, 1, wire.TxTreeRegular)}, 1, 1e5)
	add([]spendableOutput{txOutToSpendableOut(x, 0, wire.TxTreeRegular),
		txOutToSpendableOut(y, 0, wire.TxTreeRegular)}, 1, 0)
}

// TestNewBlockTemplateReserveThreshold pins the room each transaction kind
// leaves for what is added after selection.  For each mempool it computes the
// policy max T at which the transaction popped last stops fitting: the header
// overhead, the selected transactions, the coinbase and treasurybase unless
// the last one is a vote, and one SSFee slot of (TicketsPerBlock + 1) *
// maxSSFeeTxSize per coin type with fees in the block after it.  The
// transaction must be in the template at T + 1 and out of it at T.  With few
// votes, as at a small max, votes keep dcrd's guard alone.
func TestNewBlockTemplateReserveThreshold(t *testing.T) {
	params := chaincfg.MainNetParams()
	svh := params.StakeValidationHeight
	slot := (uint32(params.TicketsPerBlock) + 1) * maxSSFeeTxSize
	isSKA := func(tx *wire.MsgTx) bool {
		return tx.TxOut[0].CoinType.IsSKA() && !wire.IsSKAEmissionTransaction(tx)
	}
	votes := func(t *testing.T, h *miningHarness, outs []spendableOutput) spendableOutput {
		return h.addVotes(t, outs)
	}
	ska := func(t *testing.T, h *miningHarness) { h.addSKALoad(t, 1, 1, 0) }
	ticket := func(t *testing.T, h *miningHarness, out spendableOutput) { h.addTickets(t, out, 1) }

	tests := []struct {
		name   string
		params func() *chaincfg.Params // nil for mainnet
		setup  func(t *testing.T, h *miningHarness, outs []spendableOutput)
		last   func(tx *wire.MsgTx) bool // the kind of the transaction popped last
		post   bool                      // its reserve holds the coinbase and treasurybase
		slots  uint32                    // SSFee slots in its reserve
	}{{
		name:  "votes only",
		setup: func(t *testing.T, h *miningHarness, outs []spendableOutput) { votes(t, h, outs) },
		last:  stake.IsSSGen,
	}, {
		// Votes pay no fees, so they do not mark VAR as a coin with fees.
		name: "votes, SKA",
		setup: func(t *testing.T, h *miningHarness, outs []spendableOutput) {
			votes(t, h, outs)
			ska(t, h)
		},
		last: isSKA, post: true, slots: 1,
	}, {
		// The second SKA transaction finds SKA1 already marked.
		name: "votes, two SKA",
		setup: func(t *testing.T, h *miningHarness, outs []spendableOutput) {
			votes(t, h, outs)
			h.addSKALoad(t, 1, 2, 0)
		},
		last: isSKA, post: true, slots: 1,
	}, {
		// Each SKA type with fees gets its own slot.
		name:   "votes, SKA1, SKA2",
		params: twoSKA,
		setup: func(t *testing.T, h *miningHarness, outs []spendableOutput) {
			votes(t, h, outs)
			h.addSKALoad(t, 1, 1, 0)
			h.addSKALoad(t, 2, 1, 0)
		},
		last: isSKA, post: true, slots: 2,
	}, {
		// The fee-less child's bundle marks VAR through its parents, so the
		// SKA transaction popped after it reserves VAR's slot.
		name:   "votes, feeless child of transactions paying fees, SKA below VAR's fee rate",
		params: func() *chaincfg.Params { return cheapSKA(1000) },
		setup: func(t *testing.T, h *miningHarness, outs []spendableOutput) {
			h.addFeelessDiamond(t, votes(t, h, outs))
			ska(t, h)
		},
		last: isSKA, post: true, slots: 2,
	}, {
		// The SKA transaction holds back the queued VAR one, whose coin the
		// ticket has already marked.
		name: "votes, ticket, VAR, SKA",
		setup: func(t *testing.T, h *miningHarness, outs []spendableOutput) {
			split := h.splitOut(t, votes(t, h, outs), 2)
			ticket(t, h, split[0])
			h.addVARLoad(t, split[1], 1, 1e5)
			ska(t, h)
		},
		last: isSKA, post: true, slots: 2,
	}, {
		name: "votes, ticket, SKA",
		setup: func(t *testing.T, h *miningHarness, outs []spendableOutput) {
			ticket(t, h, votes(t, h, outs))
			ska(t, h)
		},
		last: isSKA, post: true, slots: 2,
	}, {
		name: "votes, ticket",
		setup: func(t *testing.T, h *miningHarness, outs []spendableOutput) {
			ticket(t, h, votes(t, h, outs))
		},
		last: stake.IsSStx, post: true, slots: 1,
	}, {
		// C pays no fee itself, but its bundle does.
		name: "votes, feeless child of transactions paying fees",
		setup: func(t *testing.T, h *miningHarness, outs []spendableOutput) {
			h.addFeelessDiamond(t, votes(t, h, outs))
		},
		last: func(tx *wire.MsgTx) bool {
			return len(tx.TxIn) == 2 && stake.DetermineTxType(tx) == stake.TxTypeRegular
		},
		post: true, slots: 1,
	}, {
		// Two missed tickets get feeless automatic revocations.
		name: "votes, automatic revocations",
		setup: func(t *testing.T, h *miningHarness, outs []spendableOutput) {
			h.chain.isAutoRevocationsAgendaActive = true
			h.addVotesAt(t, outs, svh, 3)
		},
		last: stake.IsSSRtx, post: true,
	}, {
		name:  "before stake validation height, SKA",
		setup: func(t *testing.T, h *miningHarness, outs []spendableOutput) { ska(t, h) },
		last:  isSKA, post: true,
	}, {
		name: "one block before stake validation height, SKA",
		setup: func(t *testing.T, h *miningHarness, outs []spendableOutput) {
			h.chain.bestState.Height = svh - 2
			ska(t, h)
		},
		last: isSKA, post: true,
	}, {
		name: "at stake validation height, votes, SKA",
		setup: func(t *testing.T, h *miningHarness, outs []spendableOutput) {
			h.addVotesAt(t, outs, svh-1, int(params.TicketsPerBlock))
			ska(t, h)
		},
		last: isSKA, post: true, slots: 1,
	}, {
		name:  "before stake validation height, SKA emission",
		setup: func(t *testing.T, h *miningHarness, outs []spendableOutput) { h.addEmission(1, 1) },
		last:  wire.IsSKAEmissionTransaction, post: true,
	}, {
		// The emission, an SKA transaction, holds back the queued VAR one.
		// Its outputs raise the max far enough for VAR's base share to hold
		// that transaction.
		name: "before stake validation height, SKA emission, VAR",
		setup: func(t *testing.T, h *miningHarness, outs []spendableOutput) {
			h.addEmission(1, 80)
			h.addVARLoad(t, outs[0], 1, 1e5)
		},
		last: wire.IsSKAEmissionTransaction, post: true,
	}, {
		// The emission pays no fee, so it does not mark SKA1.
		name: "votes, SKA emission, ticket",
		setup: func(t *testing.T, h *miningHarness, outs []spendableOutput) {
			out := votes(t, h, outs)
			h.addEmission(1, 1)
			ticket(t, h, out)
		},
		last: stake.IsSStx, post: true, slots: 1,
	}}

	// Mainnet and testnet run with the treasury agenda failed, so the coinbase
	// carries the treasury output and no treasurybase follows it.
	for _, treasury := range []bool{true, false} {
		for _, test := range tests {
			name := test.name
			if !treasury {
				name += ", treasury agenda inactive"
			}
			t.Run(name, func(t *testing.T) {
				build := func(maxSize uint32) *wire.MsgBlock {
					t.Helper()
					params := chaincfg.MainNetParams()
					if test.params != nil {
						params = test.params()
					}
					h, outs, err := newMiningHarness(params)
					if err != nil {
						t.Fatal(err)
					}
					h.policy.BlockMaxSize = maxSize
					h.chain.isTreasuryAgendaActive = treasury
					test.setup(t, h, outs)
					bt, err := h.generator.NewBlockTemplate(h.payAddr)
					if err != nil {
						t.Fatalf("max %d: NewBlockTemplate: %v", maxSize, err)
					}
					if bt == nil {
						t.Fatalf("max %d: no template", maxSize)
					}
					return bt.Block
				}
				count := func(block *wire.MsgBlock) int {
					var n int
					for _, tx := range append(block.Transactions[1:], block.STransactions...) {
						if test.last(tx) && !stake.IsSSFee(tx) {
							n++
						}
					}
					return n
				}

				full := build(300000)
				want := count(full)
				if want == 0 {
					t.Fatal("the transaction popped last is missing at max 300000")
				}
				threshold := uint32(blockHeaderOverhead) + test.slots*slot
				for i, tx := range full.Transactions {
					if i > 0 || test.post {
						threshold += uint32(tx.SerializeSize())
					}
				}
				for _, tx := range full.STransactions {
					switch stake.DetermineTxType(tx) {
					case stake.TxTypeSSFee:
					case stake.TxTypeTreasuryBase:
						if test.post {
							threshold += uint32(tx.SerializeSize())
						}
					default:
						threshold += uint32(tx.SerializeSize())
					}
				}

				if got := count(build(threshold + 1)); got != want {
					t.Errorf("max %d: %d of the last kind, want %d", threshold+1, got, want)
				}
				if got := count(build(threshold)); got != want-1 {
					t.Errorf("max %d: %d of the last kind, want %d", threshold, got, want-1)
				}
			})
		}
	}
}
