// Copyright (c) 2020-2023 The Decred developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package mining

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math/big"
	"reflect"
	"testing"

	"github.com/monetarium/monetarium-node/blockchain/stake"
	"github.com/monetarium/monetarium-node/chaincfg"
	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	"github.com/monetarium/monetarium-node/dcrec"
	"github.com/monetarium/monetarium-node/dcrec/secp256k1"
	"github.com/monetarium/monetarium-node/dcrutil"
	"github.com/monetarium/monetarium-node/internal/blockchain"
	"github.com/monetarium/monetarium-node/txscript"
	"github.com/monetarium/monetarium-node/txscript/sign"
	"github.com/monetarium/monetarium-node/txscript/stdaddr"
	"github.com/monetarium/monetarium-node/wire"
)

// TestNewBlockTemplateBasicErrorScenarios tests various basic error scenarios
// that can occur during new block template generation.
func TestNewBlockTemplateBasicErrorScenarios(t *testing.T) {
	t.Parallel()

	// Create a new mining harness instance.
	harness, _, err := newMiningHarness(chaincfg.MainNetParams())
	if err != nil {
		t.Fatalf("error creating mining harness: %v", err)
	}

	// Create a test address for use in template generation.
	address, err := stdaddr.DecodeAddress("Msepfi5oGbZFsiaHkLHRo8R23bqgmy84RUf",
		harness.chainParams)
	if err != nil {
		t.Fatalf("error decoding address: %v", err)
	}

	// Test error retrieving standard verify flags.
	standardVerifyFlags := harness.policy.StandardVerifyFlags
	var errFlags = errors.New("error retrieving standard verify flags")
	harness.policy.StandardVerifyFlags = func() (txscript.ScriptFlags, error) {
		return 0, errFlags
	}
	_, err = harness.generator.NewBlockTemplate(address)
	if !errors.Is(err, errFlags) {
		t.Fatalf("unexpected error retrieving standard verify flags -- got %v, "+
			"want %v", err, errFlags)
	}
	harness.policy.StandardVerifyFlags = standardVerifyFlags

	// Test error retrieving treasury agenda.
	var errTreasuryAgenda = errors.New("error retrieving treasury agenda")
	harness.chain.isTreasuryAgendaActiveErr = errTreasuryAgenda
	_, err = harness.generator.NewBlockTemplate(address)
	if !errors.Is(err, errTreasuryAgenda) {
		t.Fatalf("unexpected error retrieving treasury agenda -- got %v, want %v",
			err, errTreasuryAgenda)
	}
	harness.chain.isTreasuryAgendaActiveErr = nil
}

// TestNewBlockTemplate tests the generation of a new block template containing
// regular and vote transactions.
func TestNewBlockTemplate(t *testing.T) {
	t.Parallel()

	// Create a new mining harness instance.
	harness, spendableOuts, err := newMiningHarness(chaincfg.MainNetParams())
	if err != nil {
		t.Fatalf("error creating mining harness: %v", err)
	}

	// Create a test address for use in template generation.
	address, err := stdaddr.DecodeAddress("Msepfi5oGbZFsiaHkLHRo8R23bqgmy84RUf",
		harness.chainParams)
	if err != nil {
		t.Fatalf("error decoding address: %v", err)
	}

	// Define a munger to apply transaction fees.
	applyTxFee := func(fee int64) func(*wire.MsgTx) {
		return func(tx *wire.MsgTx) {
			tx.TxOut[0].Value -= fee
		}
	}

	// Create additional transactions from the first spendable output provided by
	// the harness.
	const numTxs = 6
	txs := make([]*dcrutil.Tx, numTxs)
	baseTx, err := harness.CreateSignedTx(spendableOuts, uint32(numTxs))
	if err != nil {
		t.Fatalf("unable to create transaction: %v", err)
	}
	harness.AddFakeUTXO(baseTx, harness.chain.bestState.Height, 1,
		harness.chain.isTreasuryAgendaActive)
	for i := 0; i < numTxs; i++ {
		tx, err := harness.CreateSignedTx([]spendableOutput{
			txOutToSpendableOut(baseTx, uint32(i), wire.TxTreeRegular)}, 1,
			applyTxFee(5000))
		if err != nil {
			t.Fatalf("unable to create transaction: %v", err)
		}
		txs[i] = tx
	}

	// Create ticket purchase transactions spending the outputs of the prior
	// regular transactions.
	const numVotes = 5
	tickets := make([]*dcrutil.Tx, numVotes)
	ticketHashes := make([]chainhash.Hash, numVotes)
	for i := 0; i < numVotes; i++ {
		ticket, err := harness.CreateTicketPurchase(txs[i], 40000)
		if err != nil {
			t.Fatalf("unable to create ticket purchase transaction: %v", err)
		}
		tickets[i] = ticket
		ticketHashes[i] = ticket.MsgTx().TxHash()
	}

	// Add the ticket outputs as utxos to fake their existence.  Use one after
	// the stake enabled height for the height of the fake utxos to ensure they
	// are mature for the votes cast at stake validation height below.
	harness.chain.bestState.Height = harness.chainParams.StakeEnabledHeight + 1
	for i, ticket := range tickets {
		harness.AddFakeUTXO(ticket, harness.chain.bestState.Height, uint32(i+1),
			harness.chain.isTreasuryAgendaActive)
	}

	// Create votes on a block at stake validation height using the previously
	// created tickets.
	harness.chain.bestState.Height = harness.chainParams.StakeValidationHeight
	harness.chain.bestState.NextWinningTickets = ticketHashes
	votes := make([]*dcrutil.Tx, numVotes)
	for i, ticket := range tickets {
		vote, err := harness.CreateVote(ticket)
		if err != nil {
			t.Fatalf("unable to create vote: %v", err)
		}
		votes[i] = vote
	}

	// Add vote transactions to the tx source.
	for _, vote := range votes {
		_, err = harness.AddTransactionToTxSource(vote)
		if err != nil {
			t.Fatalf("unable to add transaction to the tx source: %v", err)
		}
	}

	// Add remaining regular transactions to the tx source.
	for i := numVotes; i < numTxs; i++ {
		_, err = harness.AddTransactionToTxSource(txs[i])
		if err != nil {
			t.Fatalf("unable to add transaction to the tx source: %v", err)
		}
	}

	// Generate a new block template.
	blockTemplate, err := harness.generator.NewBlockTemplate(address)
	if err != nil {
		t.Fatalf("unexpected err generating block template: %v", err)
	}

	// Validate the number of transactions in the generated block template.
	gotTx := len(blockTemplate.Block.Transactions)
	wantTx := numTxs - numVotes + 1 // + 1 for coinbase.
	if gotTx != wantTx {
		t.Fatalf("unexpected number of transactions in template --  got %v, want %v",
			gotTx, wantTx)
	}

	// Validate the number of stake transactions in the generated block template.
	gotStx := len(blockTemplate.Block.STransactions)
	// Expected: votes + treasurybase + batched VAR SSFee (if there are fees and voters)
	// Note: With batched consolidation, all voters with same consolidation address
	// share ONE SSFee per coin type instead of one SSFee per voter.
	// Since all test votes use the same consolidation address (first commitment),
	// they get batched into a single VAR SSFee transaction.
	wantStx := numVotes + 1 // + 1 for treasurybase.
	// If there are regular transactions with fees and voters, expect ONE batched VAR SSFee
	if numTxs > numVotes && numVotes > 0 {
		wantStx++ // + 1 for batched VAR SSFee distributing to all voters
	}
	if gotStx != wantStx {
		t.Fatalf("unexpected number of stake transactions in template --  got %v, "+
			"want %v", gotStx, wantStx)
	}

	// Validate that the block is sane.  These checks are context free.
	block := dcrutil.NewBlock(blockTemplate.Block)
	err = blockchain.CheckBlockSanity(block, harness.generator.cfg.TimeSource,
		harness.chainParams)
	if err != nil {
		t.Fatalf("unexpected error when checking block sanity: %v", err)
	}
}

// TestNewBlockTemplateDisapprovedTipChain ensures that when the regular tree of
// the tip is known to be disapproved, a transaction from that tree that is back
// in the mempool and a mempool transaction spending it both go into the
// template, with the spender's fraud proof pointing into the new block rather
// than at the disapproved tip.
func TestNewBlockTemplateDisapprovedTipChain(t *testing.T) {
	t.Parallel()

	harness, spendableOuts, err := newMiningHarness(chaincfg.MainNetParams())
	if err != nil {
		t.Fatalf("error creating mining harness: %v", err)
	}
	address, err := stdaddr.DecodeAddress("Msepfi5oGbZFsiaHkLHRo8R23bqgmy84RUf",
		harness.chainParams)
	if err != nil {
		t.Fatalf("error decoding address: %v", err)
	}
	applyTxFee := func(fee int64) func(*wire.MsgTx) {
		return func(tx *wire.MsgTx) {
			tx.TxOut[0].Value -= fee
		}
	}

	// Confirmed outputs: one for each ticket and one for tx A.
	const numVotes = 5
	baseTx, err := harness.CreateSignedTx(spendableOuts, numVotes+1)
	if err != nil {
		t.Fatalf("unable to create transaction: %v", err)
	}
	harness.AddFakeUTXO(baseTx, harness.chain.bestState.Height, 1,
		harness.chain.isTreasuryAgendaActive)

	ticketHashes := make([]chainhash.Hash, numVotes)
	tickets := make([]*dcrutil.Tx, numVotes)
	for i := 0; i < numVotes; i++ {
		fundTx, err := harness.CreateSignedTx([]spendableOutput{
			txOutToSpendableOut(baseTx, uint32(i), wire.TxTreeRegular)}, 1,
			applyTxFee(5000))
		if err != nil {
			t.Fatalf("unable to create transaction: %v", err)
		}
		ticket, err := harness.CreateTicketPurchase(fundTx, 40000)
		if err != nil {
			t.Fatalf("unable to create ticket purchase: %v", err)
		}
		tickets[i] = ticket
		ticketHashes[i] = ticket.MsgTx().TxHash()
	}
	harness.chain.bestState.Height = harness.chainParams.StakeEnabledHeight + 1
	for i, ticket := range tickets {
		harness.AddFakeUTXO(ticket, harness.chain.bestState.Height, uint32(i+1),
			harness.chain.isTreasuryAgendaActive)
	}

	// The tip is at stake validation height and every vote on it disapproves
	// its regular tree.
	tipHeight := harness.chainParams.StakeValidationHeight
	harness.chain.bestState.Height = tipHeight
	harness.chain.bestState.NextWinningTickets = ticketHashes
	disapprove := func(tx *wire.MsgTx) {
		script, err := newVoteScript(stake.VoteBits{Bits: 0xfe})
		if err != nil {
			t.Fatalf("unable to create vote script: %v", err)
		}
		tx.TxOut[1].PkScript = script
	}
	for _, ticket := range tickets {
		vote, err := harness.CreateVote(ticket, disapprove)
		if err != nil {
			t.Fatalf("unable to create vote: %v", err)
		}
		if _, err := harness.AddTransactionToTxSource(vote); err != nil {
			t.Fatalf("unable to add vote to the tx source: %v", err)
		}
	}
	if !harness.txSource.IsRegTxTreeKnownDisapproved(&harness.chain.bestState.Hash) {
		t.Fatal("tip regular tree is not known disapproved")
	}

	// Tx A was confirmed in the regular tree of the disapproved tip.  With that
	// tree disconnected, the chain view still holds A's outputs, but as spent
	// entries carrying the tip height and A's index in the tip.
	txA, err := harness.CreateSignedTx([]spendableOutput{
		txOutToSpendableOut(baseTx, numVotes, wire.TxTreeRegular)}, 1,
		applyTxFee(5000))
	if err != nil {
		t.Fatalf("unable to create tx A: %v", err)
	}
	harness.AddFakeUTXO(txA, tipHeight, 7, harness.chain.isTreasuryAgendaActive)
	outA := wire.OutPoint{Hash: *txA.Hash(), Index: 0, Tree: wire.TxTreeRegular}
	harness.chain.utxos.LookupEntry(outA).Spend()

	// A is back in the mempool and B spends it.
	txB, err := harness.CreateSignedTx([]spendableOutput{
		txOutToSpendableOut(txA, 0, wire.TxTreeRegular)}, 1, applyTxFee(5000))
	if err != nil {
		t.Fatalf("unable to create tx B: %v", err)
	}
	for _, tx := range []*dcrutil.Tx{txA, txB} {
		if _, err := harness.AddTransactionToTxSource(tx); err != nil {
			t.Fatalf("unable to add tx to the tx source: %v", err)
		}
	}

	blockTemplate, err := harness.generator.NewBlockTemplate(address)
	if err != nil {
		t.Fatalf("unexpected err generating block template: %v", err)
	}
	block := blockTemplate.Block
	if block.Header.VoteBits&dcrutil.BlockValid != 0 {
		t.Fatal("template approves the disapproved tip")
	}
	idxA, idxB := -1, -1
	for i, tx := range block.Transactions {
		switch tx.TxHash() {
		case *txA.Hash():
			idxA = i
		case *txB.Hash():
			idxB = i
		}
	}
	if idxA == -1 || idxB == -1 {
		t.Fatalf("template is missing A or B (A at %d, B at %d)", idxA, idxB)
	}

	// B spends an output created earlier in the same block, so its fraud proof
	// must name the new block's height and A's index in it.
	txIn := block.Transactions[idxB].TxIn[0]
	if want := uint32(tipHeight + 1); txIn.BlockHeight != want ||
		txIn.BlockIndex != uint32(idxA) {
		t.Fatalf("B fraud proof: got height %d index %d, want height %d "+
			"index %d", txIn.BlockHeight, txIn.BlockIndex, want, idxA)
	}
}

// TestMaybeInsertStakeTxSpentInput ensures a ticket whose input is an output
// of a known-disapproved tip's regular tree, which the view reports as a spent
// entry, is not inserted into the stake tree.
func TestMaybeInsertStakeTxSpentInput(t *testing.T) {
	t.Parallel()

	harness, spendableOuts, err := newMiningHarness(chaincfg.MainNetParams())
	if err != nil {
		t.Fatalf("error creating mining harness: %v", err)
	}
	fundTx, err := harness.CreateSignedTx(spendableOuts, 1)
	if err != nil {
		t.Fatalf("unable to create transaction: %v", err)
	}
	harness.AddFakeUTXO(fundTx, harness.chain.bestState.Height, 1,
		harness.chain.isTreasuryAgendaActive)
	ticket, err := harness.CreateTicketPurchase(fundTx, 40000)
	if err != nil {
		t.Fatalf("unable to create ticket purchase: %v", err)
	}

	gen := harness.generator
	if !gen.maybeInsertStakeTx(dcrutil.NewTxDeepTxIns(ticket), false, false) {
		t.Fatal("ticket with an unspent input was not inserted")
	}
	outpoint := ticket.MsgTx().TxIn[0].PreviousOutPoint
	harness.chain.utxos.LookupEntry(outpoint).Spend()
	if gen.maybeInsertStakeTx(dcrutil.NewTxDeepTxIns(ticket), false, false) {
		t.Fatal("ticket with a spent input was inserted")
	}
}

// TestNewBlockTemplateAutoRevocations tests the generation of a new block with
// automatic ticket revocations enabled.
func TestNewBlockTemplateAutoRevocations(t *testing.T) {
	t.Parallel()

	// Create a new mining harness instance.
	harness, spendableOuts, err := newMiningHarness(chaincfg.MainNetParams())
	if err != nil {
		t.Fatalf("error creating mining harness: %v", err)
	}

	// Activate the automatic ticket revocations agenda.
	harness.chain.isAutoRevocationsAgendaActive = true

	// Create a test address for use in template generation.
	address, err := stdaddr.DecodeAddress("Msepfi5oGbZFsiaHkLHRo8R23bqgmy84RUf",
		harness.chainParams)
	if err != nil {
		t.Fatalf("error decoding address: %v", err)
	}

	// Define a munger to apply transaction fees.
	applyTxFee := func(fee int64) func(*wire.MsgTx) {
		return func(tx *wire.MsgTx) {
			tx.TxOut[0].Value -= fee
		}
	}

	// Create additional transactions from the first spendable output provided by
	// the harness.
	const numTxs = 11
	txs := make([]*dcrutil.Tx, numTxs)
	baseTx, err := harness.CreateSignedTx(spendableOuts, uint32(numTxs))
	if err != nil {
		t.Fatalf("unable to create transaction: %v", err)
	}
	harness.AddFakeUTXO(baseTx, harness.chain.bestState.Height, 1,
		harness.chain.isTreasuryAgendaActive)
	for i := 0; i < numTxs; i++ {
		tx, err := harness.CreateSignedTx([]spendableOutput{
			txOutToSpendableOut(baseTx, uint32(i), wire.TxTreeRegular)}, 1,
			applyTxFee(5000))
		if err != nil {
			t.Fatalf("unable to create transaction: %v", err)
		}
		txs[i] = tx
	}

	// Create ticket purchase transactions spending the outputs of the prior
	// regular transactions.
	const numTickets = 10
	tickets := make([]*dcrutil.Tx, numTickets)
	ticketHashes := make([]chainhash.Hash, numTickets)
	for i := 0; i < numTickets; i++ {
		ticket, err := harness.CreateTicketPurchase(txs[i], 40000)
		if err != nil {
			t.Fatalf("unable to create ticket purchase transaction: %v", err)
		}
		tickets[i] = ticket
		ticketHashes[i] = ticket.MsgTx().TxHash()
	}

	// Add the ticket outputs as utxos to fake their existence.  Use one after
	// the stake enabled height for the height of the fake utxos to ensure they
	// are mature for the votes cast at stake validation height below.
	harness.chain.bestState.Height = harness.chainParams.StakeEnabledHeight + 1
	for i, ticket := range tickets {
		harness.AddFakeUTXO(ticket, harness.chain.bestState.Height, uint32(i+1),
			harness.chain.isTreasuryAgendaActive)
	}

	// Create votes on a block at stake validation height using the previously
	// created tickets.
	//
	// Create votes for 3 out of 5 winning tickets.  The 2 remaining winning
	// tickets will be missed and will need to be revoked.
	winningTickets := ticketHashes[:5]
	voteTickets := winningTickets[:3]
	missedThisBlock := winningTickets[3:]
	harness.chain.bestState.Height = harness.chainParams.StakeValidationHeight
	harness.chain.bestState.NextWinningTickets = winningTickets
	numVotes := len(voteTickets)
	votes := make([]*dcrutil.Tx, numVotes)
	for i, ticket := range tickets[:numVotes] {
		vote, err := harness.CreateVote(ticket)
		if err != nil {
			t.Fatalf("unable to create vote: %v", err)
		}
		votes[i] = vote
	}

	// Add vote transactions to the tx source.
	for _, vote := range votes {
		_, err = harness.AddTransactionToTxSource(vote)
		if err != nil {
			t.Fatalf("unable to add transaction to the tx source: %v", err)
		}
	}

	// Add 2 of the remaining non-winning tickets to the list of tickets expiring
	// next block to simulate expiring tickets that will need to be revoked.
	expiredThisBlock := ticketHashes[5:7]
	harness.chain.bestState.NextExpiringTickets = expiredThisBlock

	// Add 2 of the remaining non-winning tickets to the list of tickets that were
	// already missed.
	missedPreviously := ticketHashes[7:9]
	harness.chain.bestState.MissedTickets = missedPreviously

	// Use 1 ticket as a ticket that is ineligible to vote or be revoked.
	ineligibleTicket := ticketHashes[9]

	// Add an additional vote transaction with a bad input.  This ensures that a
	// revocation is still created for a missed ticket due to a vote transaction
	// failing validation.
	vote, err := harness.CreateVote(tickets[numVotes])
	if err != nil {
		t.Fatalf("unable to create vote: %v", err)
	}
	_, err = harness.AddTransactionToTxSource(vote)
	if err != nil {
		t.Fatalf("unable to add transaction to the tx source: %v", err)
	}
	vote.MsgTx().TxIn[0].ValueIn = 0

	// Get the best header bytes.
	bestStateHash := harness.chain.bestState.Hash
	bestHeader, err := harness.chain.HeaderByHash(&bestStateHash)
	if err != nil {
		t.Fatalf("unable to get tip block header %v: %v", bestStateHash, err)
	}
	bestHeaderBytes, err := bestHeader.Bytes()
	if err != nil {
		t.Fatalf("failed to serialize header for block %v: %v", bestStateHash,
			err)
	}

	// Add revocations for tickets that were previously missed.
	for _, ticketHash := range harness.chain.bestState.MissedTickets {
		txDesc, err := harness.generator.createRevocationFromTicket(&ticketHash,
			harness.chain.utxos, bestHeaderBytes,
			harness.chain.isTreasuryAgendaActive)
		if err != nil {
			t.Fatalf("failed to create revocation for ticket %v: %v", ticketHash, err)
		}
		_, err = harness.AddTransactionToTxSource(txDesc.Tx)
		if err != nil {
			t.Fatalf("unable to add transaction to the tx source: %v", err)
		}
	}

	// Add a revocation that tries to spend an ineligible ticket.
	txDesc, err := harness.generator.createRevocationFromTicket(&ineligibleTicket,
		harness.chain.utxos, bestHeaderBytes, harness.chain.isTreasuryAgendaActive)
	if err != nil {
		t.Fatalf("failed to create revocation for ticket %v: %v", ineligibleTicket,
			err)
	}
	_, err = harness.AddTransactionToTxSource(txDesc.Tx)
	if err != nil {
		t.Fatalf("unable to add transaction to the tx source: %v", err)
	}

	// Add remaining regular transactions to the tx source.
	for i := numVotes; i < numTxs; i++ {
		_, err = harness.AddTransactionToTxSource(txs[i])
		if err != nil {
			t.Fatalf("unable to add transaction to the tx source: %v", err)
		}
	}

	// Generate a new block template.
	blockTemplate, err := harness.generator.NewBlockTemplate(address)
	if err != nil {
		t.Fatalf("unexpected err generating block template: %v", err)
	}

	// Validate the number of transactions in the generated block template.
	gotTx := len(blockTemplate.Block.Transactions)
	wantTx := numTxs - numVotes + 1 // + 1 for coinbase.
	if gotTx != wantTx {
		t.Fatalf("unexpected number of transactions in template --  got %v, want %v",
			gotTx, wantTx)
	}

	// Determine the expected number of revocation transactions.
	numAutoRevocations := len(missedThisBlock) + len(expiredThisBlock)
	numTxSourceRevocations := len(missedPreviously)
	numRevocations := numAutoRevocations + numTxSourceRevocations

	// Validate the number of stake transactions in the generated block template.
	gotStx := len(blockTemplate.Block.STransactions)
	// Expected: votes + revocations + treasurybase + batched VAR SSFee (if there are fees and voters)
	// Note: With batched consolidation, all voters with same consolidation address
	// share ONE SSFee per coin type instead of one SSFee per voter.
	// Since all test votes use the same consolidation address (first commitment),
	// they get batched into a single VAR SSFee transaction.
	wantStx := numVotes + numRevocations + 1 // + 1 for treasurybase.
	// If there are regular transactions with fees and voters, expect ONE batched VAR SSFee
	if numTxs > numVotes && numVotes > 0 {
		wantStx++ // + 1 for batched VAR SSFee distributing to all voters
	}
	if gotStx != wantStx {
		t.Fatalf("unexpected number of stake transactions in template --  got %v, "+
			"want %v", gotStx, wantStx)
	}

	// Validate that the block is sane.  These checks are context free.
	block := dcrutil.NewBlock(blockTemplate.Block)
	err = blockchain.CheckBlockSanity(block, harness.generator.cfg.TimeSource,
		harness.chainParams)
	if err != nil {
		t.Fatalf("unexpected error when checking block sanity: %v", err)
	}
}

// TestNewBlockTemplateAutoRevocationsVotesOnly tests that auto revocations are
// properly added to blocks that only contain vote transactions.
func TestNewBlockTemplateAutoRevocationsVotesOnly(t *testing.T) {
	t.Parallel()

	// Create a new mining harness instance.
	harness, spendableOuts, err := newMiningHarness(chaincfg.MainNetParams())
	if err != nil {
		t.Fatalf("error creating mining harness: %v", err)
	}

	// Activate the automatic ticket revocations agenda.
	harness.chain.isAutoRevocationsAgendaActive = true

	// Create a test address for use in template generation.
	address, err := stdaddr.DecodeAddress("Msepfi5oGbZFsiaHkLHRo8R23bqgmy84RUf",
		harness.chainParams)
	if err != nil {
		t.Fatalf("error decoding address: %v", err)
	}

	// Define a munger to apply transaction fees.
	applyTxFee := func(fee int64) func(*wire.MsgTx) {
		return func(tx *wire.MsgTx) {
			tx.TxOut[0].Value -= fee
		}
	}

	// Create additional transactions from the first spendable output provided by
	// the harness.
	const numTxs = 6
	txs := make([]*dcrutil.Tx, numTxs)
	baseTx, err := harness.CreateSignedTx(spendableOuts, uint32(numTxs))
	if err != nil {
		t.Fatalf("unable to create transaction: %v", err)
	}
	harness.AddFakeUTXO(baseTx, harness.chain.bestState.Height, 1,
		harness.chain.isTreasuryAgendaActive)
	for i := 0; i < numTxs; i++ {
		tx, err := harness.CreateSignedTx([]spendableOutput{
			txOutToSpendableOut(baseTx, uint32(i), wire.TxTreeRegular)}, 1,
			applyTxFee(5000))
		if err != nil {
			t.Fatalf("unable to create transaction: %v", err)
		}
		txs[i] = tx
	}

	// Create ticket purchase transactions spending the outputs of the prior
	// regular transactions.
	const numTickets = 5
	tickets := make([]*dcrutil.Tx, numTickets)
	ticketHashes := make([]chainhash.Hash, numTickets)
	for i := 0; i < numTickets; i++ {
		ticket, err := harness.CreateTicketPurchase(txs[i], 40000)
		if err != nil {
			t.Fatalf("unable to create ticket purchase transaction: %v", err)
		}
		tickets[i] = ticket
		ticketHashes[i] = ticket.MsgTx().TxHash()
	}

	// Add the ticket outputs as utxos to fake their existence.  Use one after
	// the stake enabled height for the height of the fake utxos to ensure they
	// are mature for the votes cast at stake validation height below.
	harness.chain.bestState.Height = harness.chainParams.StakeEnabledHeight + 1
	for i, ticket := range tickets {
		harness.AddFakeUTXO(ticket, harness.chain.bestState.Height, uint32(i+1),
			harness.chain.isTreasuryAgendaActive)
	}

	// Create votes on a block at stake validation height using the previously
	// created tickets.
	//
	// Create votes for 3 out of 5 winning tickets.  The 2 remaining winning
	// tickets will be missed and will need to be revoked.
	winningTickets := ticketHashes[:5]
	voteTickets := winningTickets[:3]
	missedThisBlock := winningTickets[3:]
	harness.chain.bestState.Height = harness.chainParams.StakeValidationHeight
	harness.chain.bestState.NextWinningTickets = winningTickets
	numVotes := len(voteTickets)
	votes := make([]*dcrutil.Tx, numVotes)
	for i, ticket := range tickets[:numVotes] {
		vote, err := harness.CreateVote(ticket)
		if err != nil {
			t.Fatalf("unable to create vote: %v", err)
		}
		votes[i] = vote
	}

	// Add vote transactions to the tx source.
	for _, vote := range votes {
		_, err = harness.AddTransactionToTxSource(vote)
		if err != nil {
			t.Fatalf("unable to add transaction to the tx source: %v", err)
		}
	}

	// Generate a new block template.
	blockTemplate, err := harness.generator.NewBlockTemplate(address)
	if err != nil {
		t.Fatalf("unexpected err generating block template: %v", err)
	}

	// Determine the expected number of revocation transactions.
	numAutoRevocations := len(missedThisBlock)

	// Validate the number of stake transactions in the generated block template.
	gotStx := len(blockTemplate.Block.STransactions)
	wantStx := numVotes + numAutoRevocations + 1 // + 1 for stakebase.
	if gotStx != wantStx {
		t.Fatalf("unexpected number of stake transactions in template --  got %v, "+
			"want %v", gotStx, wantStx)
	}

	// Validate that the block is sane.  These checks are context free.
	block := dcrutil.NewBlock(blockTemplate.Block)
	err = blockchain.CheckBlockSanity(block, harness.generator.cfg.TimeSource,
		harness.chainParams)
	if err != nil {
		t.Fatalf("unexpected error when checking block sanity: %v", err)
	}
}

// TestSortParentsByVotes ensures the function that sorts parent blocks based on
// the number of votes available for them and the current tip block works as
// intended, including reorg prevention for an equal number of votes.
func TestSortParentsByVotes(t *testing.T) {
	params := chaincfg.MainNetParams()

	tests := []struct {
		name      string  // test description
		numBlocks uint8   // number of sibling blocks to generate
		votes     []uint8 // mock votes to generate per block
		curTip    uint8   // index of the current tip block
		want      []uint8 // indexes of expected sorted blocks
	}{{
		name:      "0 blocks, 0 votes (sanity check for impossible condition)",
		numBlocks: 0,
		votes:     nil,
		curTip:    0,
		want:      nil,
	}, {
		name:      "1 block, 5 votes",
		numBlocks: 1,
		votes:     []uint8{5},
		curTip:    0,
		want:      []uint8{0},
	}, {
		name:      "1 block, 4 votes",
		numBlocks: 1,
		votes:     []uint8{4},
		curTip:    0,
		want:      []uint8{0},
	}, {
		name:      "1 block, 3 votes",
		numBlocks: 1,
		votes:     []uint8{3},
		curTip:    0,
		want:      []uint8{0},
	}, {
		name:      "1 block, 2 votes (no useful blocks)",
		numBlocks: 1,
		votes:     []uint8{2},
		curTip:    0,
		want:      nil,
	}, {
		name:      "2 blocks, votes{0:5, 1:5}, tip block 0 (no reorg)",
		numBlocks: 2,
		votes:     []uint8{5, 5},
		curTip:    0,
		want:      []uint8{0, 1},
	}, {
		name:      "2 blocks, votes{0:5, 1:5}, tip block 1 (no reorg)",
		numBlocks: 2,
		votes:     []uint8{5, 5},
		curTip:    1,
		want:      []uint8{1, 0},
	}, {
		name:      "2 blocks, votes{0:4, 1:5}, tip block 0",
		numBlocks: 2,
		votes:     []uint8{4, 5},
		curTip:    0,
		want:      []uint8{1, 0},
	}, {
		name:      "2 blocks, votes{0:4, 1:5}, tip block 1",
		numBlocks: 2,
		votes:     []uint8{4, 5},
		curTip:    1,
		want:      []uint8{1, 0},
	}, {
		name:      "3 blocks, votes{0:4, 1:5, 2:2}, tip block 0 (2 not useful)",
		numBlocks: 3,
		votes:     []uint8{4, 5, 2},
		curTip:    0,
		want:      []uint8{1, 0},
	}, {
		name:      "3 blocks, votes{0:3, 1:5, 2:4}, tip block 0",
		numBlocks: 3,
		votes:     []uint8{3, 5, 4},
		curTip:    0,
		want:      []uint8{1, 2, 0},
	}, {
		name:      "3 blocks, votes{0:3, 1:5, 2:4}, tip block 2",
		numBlocks: 3,
		votes:     []uint8{3, 5, 4},
		curTip:    2,
		want:      []uint8{1, 2, 0},
	}, {
		name:      "3 blocks, votes{0:3, 1:3, 2:4}, tip block 1",
		numBlocks: 3,
		votes:     []uint8{3, 3, 4},
		curTip:    1,
		want:      []uint8{2, 0, 1},
	}}

	// nextHash is a convenience function that generates a unique hash each time
	// it is called.
	var genHashIndex uint32
	nextHash := func() chainhash.Hash {
		var buf [4]byte
		binary.LittleEndian.PutUint32(buf[:], genHashIndex)
		genHashIndex++

		return chainhash.HashH(buf[:])
	}

	for _, test := range tests {
		// Generate mock blocks and votes based on test data.
		blockHashes := make([]chainhash.Hash, test.numBlocks)
		for i := uint8(0); i < test.numBlocks; i++ {
			blockHashes[i] = nextHash()
		}
		votes := make(map[chainhash.Hash][]VoteDesc, len(test.votes))
		for i, numVotes := range test.votes {
			blockVotedOn := blockHashes[i]
			voteDescs := make([]VoteDesc, 0, numVotes)
			for i := uint8(0); i < numVotes; i++ {
				voteDescs = append(voteDescs, VoteDesc{
					VoteHash:       nextHash(),
					TicketHash:     nextHash(),
					ApprovesParent: true,
				})
			}
			votes[blockVotedOn] = voteDescs
		}
		var curTip chainhash.Hash
		if len(blockHashes) == 0 {
			curTip = nextHash()
		} else {
			curTip = blockHashes[test.curTip]
		}
		var want []chainhash.Hash
		if len(test.want) > 0 {
			want = make([]chainhash.Hash, 0, len(test.want))
			for _, blockIndex := range test.want {
				want = append(want, blockHashes[blockIndex])
			}
		}

		// Create a fake transaction source instance populated with the votes.
		txSource := &fakeTxSource{
			votes: votes,
		}

		// Ensure the result matches the expected values.
		got := SortParentsByVotes(txSource, curTip, blockHashes, params)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%q: unexpected result -- got %v, want %v", test.name, got,
				want)
			continue
		}
	}
}

// TestNewBlockTemplateVoteFee ensures the SSFee transactions of a template pay
// the shares of the fees validation distributes, which leave out the fees of a
// vote and a treasury spend, while the coinbase claims the miner share of every
// VAR fee.  VAR fees are scaled by the votes and SKA fees are not.
func TestNewBlockTemplateVoteFee(t *testing.T) {
	t.Parallel()

	// Pi key to sign treasury spends with, set as the network's only Pi key.
	piKey, err := hex.DecodeString("62deae1ab2b1ebd96a28c80e870aee325bed359e83d8db2464ef999e616a9eef")
	if err != nil {
		t.Fatal(err)
	}
	piPubKey := secp256k1.PrivKeyFromBytes(piKey).PubKey().SerializeCompressed()

	// One regular transaction pays txFee and the first vote pays voteFee,
	// which its ticket's vote fee limit allows.
	const numTickets, txFee, voteFee, ticketPrice = 5, 5000, 3000, 40000
	const skaFee = 2_000_000_000_000_000_000 // above the SKA1 relay minimum
	tests := []struct {
		name          string
		voters        int
		skaFee        int64 // fee of an SKA1 transaction, if any
		tspendFee     int64 // fee of a treasury spend at a TVI, if any
		wantStaker    int64
		wantMiner     int64
		wantSKAShares int64 // the SKA1 staker and miner SSFee each
	}{{
		name:       "five votes",
		voters:     5,
		wantStaker: txFee / 2,             // 2500
		wantMiner:  (txFee + voteFee) / 2, // 4000
	}, {
		name:       "three votes",
		voters:     3,
		wantStaker: txFee * 3 / 5 / 2,             // 1500
		wantMiner:  (txFee + voteFee) * 3 / 5 / 2, // 2400
	}, {
		name:          "three votes and an SKA1 fee",
		voters:        3,
		skaFee:        skaFee,
		wantStaker:    txFee * 3 / 5 / 2,
		wantMiner:     (txFee + voteFee) * 3 / 5 / 2,
		wantSKAShares: skaFee / 2,
	}, {
		name:       "five votes and a treasury spend",
		voters:     5,
		tspendFee:  1000,
		wantStaker: txFee / 2,                    // 2500
		wantMiner:  (txFee + voteFee + 1000) / 2, // 4500
	}}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			params := chaincfg.MainNetParams()
			params.PiKeys = [][]byte{piPubKey}
			harness, spendableOuts, err := newMiningHarness(params)
			if err != nil {
				t.Fatalf("error creating mining harness: %v", err)
			}
			address, err := stdaddr.DecodeAddress(
				"Msepfi5oGbZFsiaHkLHRo8R23bqgmy84RUf", harness.chainParams)
			if err != nil {
				t.Fatalf("error decoding address: %v", err)
			}

			baseTx, err := harness.CreateSignedTx(spendableOuts, numTickets+1)
			if err != nil {
				t.Fatalf("unable to create transaction: %v", err)
			}
			harness.AddFakeUTXO(baseTx, harness.chain.bestState.Height, 1,
				harness.chain.isTreasuryAgendaActive)
			txs := make([]*dcrutil.Tx, numTickets+1)
			for i := range txs {
				txs[i], err = harness.CreateSignedTx([]spendableOutput{
					txOutToSpendableOut(baseTx, uint32(i),
						wire.TxTreeRegular)}, 1,
					func(tx *wire.MsgTx) { tx.TxOut[0].Value -= txFee })
				if err != nil {
					t.Fatalf("unable to create transaction: %v", err)
				}
			}
			allowVoteFee := func(tx *wire.MsgTx) {
				ver, script := harness.payAddr.RewardCommitmentScript(
					ticketPrice+singleInputTicketSize, 1<<20, ticketPrice)
				tx.TxOut[1] = newTxOut(0, ver, script)
			}
			tickets := make([]*dcrutil.Tx, numTickets)
			ticketHashes := make([]chainhash.Hash, numTickets)
			for i := range tickets {
				tickets[i], err = harness.CreateTicketPurchase(txs[i],
					ticketPrice, allowVoteFee)
				if err != nil {
					t.Fatalf("unable to create ticket purchase "+
						"transaction: %v", err)
				}
				ticketHashes[i] = tickets[i].MsgTx().TxHash()
			}
			harness.chain.bestState.Height = params.StakeEnabledHeight + 1
			for i, ticket := range tickets {
				harness.AddFakeUTXO(ticket, harness.chain.bestState.Height,
					uint32(i+1), harness.chain.isTreasuryAgendaActive)
			}

			// A treasury spend is mined only in a block at a TVI.
			harness.chain.bestState.Height = params.StakeValidationHeight
			if test.tspendFee > 0 {
				tvi := int64(params.TreasuryVoteInterval)
				nextHeight := (params.StakeValidationHeight/tvi + 1) * tvi
				harness.chain.bestState.Height = nextHeight - 1
				harness.chain.maxTreasuryExpenditure = 1e8
				tspend := newVoteFeeTestTSpend(t, piKey,
					uint32(nextHeight+2), 1e6, test.tspendFee)
				_, err := harness.AddTransactionToTxSource(tspend)
				if err != nil {
					t.Fatalf("unable to add tspend to the tx source: %v", err)
				}
			}
			harness.chain.bestState.NextWinningTickets = ticketHashes
			for i, ticket := range tickets[:test.voters] {
				var mungers []func(*wire.MsgTx)
				if i == 0 {
					mungers = append(mungers, func(tx *wire.MsgTx) {
						tx.TxOut[2].Value -= voteFee
					})
				}
				vote, err := harness.CreateVote(ticket, mungers...)
				if err != nil {
					t.Fatalf("unable to create vote: %v", err)
				}
				_, err = harness.AddTransactionToTxSource(vote)
				if err != nil {
					t.Fatalf("unable to add vote to the tx source: %v", err)
				}
			}
			_, err = harness.AddTransactionToTxSource(txs[numTickets])
			if err != nil {
				t.Fatalf("unable to add transaction to the tx source: %v",
					err)
			}
			if test.skaFee > 0 {
				skaTx := newVoteFeeTestSKATx(t, harness, test.skaFee)
				_, err := harness.AddTransactionToTxSource(skaTx)
				if err != nil {
					t.Fatalf("unable to add SKA1 transaction to the tx "+
						"source: %v", err)
				}
			}

			blockTemplate, err := harness.generator.NewBlockTemplate(address)
			if err != nil {
				t.Fatalf("unexpected err generating block template: %v", err)
			}
			block := blockTemplate.Block
			if got := block.Header.Voters; got != uint16(test.voters) {
				t.Fatalf("template has %d votes, want %d", got, test.voters)
			}
			var numTSpends, numSKATxns int
			for _, tx := range block.Transactions {
				if tx.TxOut[0].CoinType.IsSKA() {
					numSKATxns++
				}
			}

			var gotStaker int64
			gotSKA := make(map[stake.SSFeeMarkerType]*big.Int)
			for _, stx := range block.STransactions {
				switch stake.DetermineTxType(stx) {
				case stake.TxTypeTSpend:
					numTSpends++
				case stake.TxTypeSSFee:
					if !stx.TxOut[0].CoinType.IsSKA() {
						gotStaker += stx.TxOut[1].Value
						continue
					}
					marker := stake.HasSSFeeMarker(stx.TxOut[0].PkScript)
					if gotSKA[marker] != nil {
						t.Fatalf("two SKA1 SSFee transactions of type %d",
							marker)
					}
					gotSKA[marker] = stx.TxOut[1].SKAValue
				}
			}
			if wantTSpends := min(test.tspendFee, 1); numTSpends != int(wantTSpends) {
				t.Fatalf("template has %d treasury spends, want %d",
					numTSpends, wantTSpends)
			}
			if wantSKATxns := min(test.skaFee, 1); numSKATxns != int(wantSKATxns) {
				t.Fatalf("template has %d SKA1 transactions, want %d",
					numSKATxns, wantSKATxns)
			}
			if gotStaker != test.wantStaker {
				t.Fatalf("staker SSFee pays %d, want %d", gotStaker,
					test.wantStaker)
			}
			if got := -blockTemplate.Fees[0].Int64(); got != test.wantMiner {
				t.Fatalf("coinbase claims %d in fees, want %d", got,
					test.wantMiner)
			}
			for _, marker := range []stake.SSFeeMarkerType{
				stake.SSFeeMarkerStaker, stake.SSFeeMarkerMiner} {

				got, want := gotSKA[marker], big.NewInt(test.wantSKAShares)
				if got == nil {
					got = new(big.Int)
				}
				if got.Cmp(want) != 0 {
					t.Fatalf("SKA1 SSFee of type %d pays %v, want %v",
						marker, got, want)
				}
			}
		})
	}
}

// newVoteFeeTestSKATx returns a signed SKA1 transaction paying fee that spends
// a fake SKA1 output of the harness's pay script.
func newVoteFeeTestSKATx(t *testing.T, harness *miningHarness, fee int64) *dcrutil.Tx {
	t.Helper()

	amount := new(big.Int).Mul(big.NewInt(fee), big.NewInt(10))
	fund := wire.NewMsgTx()
	fund.Version = wire.TxVersionTreasury
	fund.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Index: 1},
		Sequence:         wire.MaxTxInSequenceNum,
	})
	fund.AddTxOut(&wire.TxOut{CoinType: 1, SKAValue: amount,
		Version: harness.payScriptVer, PkScript: harness.payScript})
	fundTx := dcrutil.NewTx(fund)
	height := harness.chain.bestState.Height
	harness.AddFakeUTXO(fundTx, height, 0, harness.chain.isTreasuryAgendaActive)

	tx := wire.NewMsgTx()
	tx.Version = wire.TxVersionTreasury
	tx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Hash: *fundTx.Hash(),
			Tree: wire.TxTreeRegular},
		Sequence:    wire.MaxTxInSequenceNum,
		SKAValueIn:  amount,
		BlockHeight: uint32(height),
	})
	tx.AddTxOut(&wire.TxOut{CoinType: 1,
		SKAValue: new(big.Int).Sub(amount, big.NewInt(fee)),
		Version:  harness.payScriptVer, PkScript: harness.payScript})
	sigScript, err := sign.SignatureScript(tx, 0, harness.payScript,
		txscript.SigHashAll, harness.signKey, dcrec.STEcdsaSecp256k1, true)
	if err != nil {
		t.Fatal(err)
	}
	tx.TxIn[0].SignatureScript = sigScript
	return dcrutil.NewTx(tx)
}

// newVoteFeeTestTSpend returns a treasury spend signed with piKey that pays
// amount to an OP_TRUE P2SH script and fee.
func newVoteFeeTestTSpend(t *testing.T, piKey []byte, expiry uint32, amount,
	fee int64) *dcrutil.Tx {

	t.Helper()
	tx := wire.NewMsgTx()
	tx.Version = wire.TxVersionTreasury
	tx.Expiry = expiry
	var opRetScript [1 + 1 + 32]byte
	opRetScript[0] = txscript.OP_RETURN
	opRetScript[1] = txscript.OP_DATA_32
	binary.LittleEndian.PutUint64(opRetScript[2:], uint64(amount+fee))
	tx.AddTxOut(wire.NewTxOut(0, opRetScript[:]))
	p2shOpTrue, err := hex.DecodeString("a914f5a8302ee8695bf836258b8f2b57b38a0be14e4787")
	if err != nil {
		t.Fatal(err)
	}
	tx.AddTxOut(wire.NewTxOut(amount, append([]byte{txscript.OP_TGEN},
		p2shOpTrue...)))
	tx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: *wire.NewOutPoint(&chainhash.Hash{},
			wire.MaxPrevOutIndex, wire.TxTreeRegular),
		Sequence:    wire.MaxTxInSequenceNum,
		ValueIn:     amount + fee,
		BlockHeight: wire.NullBlockHeight,
		BlockIndex:  wire.NullBlockIndex,
	})
	sigScript, err := sign.TSpendSignatureScript(tx, piKey)
	if err != nil {
		t.Fatal(err)
	}
	tx.TxIn[0].SignatureScript = sigScript
	return dcrutil.NewTx(tx)
}
