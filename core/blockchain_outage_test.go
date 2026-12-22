// Copyright 2026 The go-qrl Authors
// This file is part of the go-qrl library.
//
// The go-qrl library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-qrl library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-qrl library. If not, see <http://www.gnu.org/licenses/>.

package core

import (
	"math/big"
	"os"
	"path"
	"testing"

	"github.com/theQRL/go-qrl/common"
	"github.com/theQRL/go-qrl/consensus/beacon"
	"github.com/theQRL/go-qrl/core/rawdb"
	"github.com/theQRL/go-qrl/core/types"
	"github.com/theQRL/go-qrl/core/vm"
	"github.com/theQRL/go-qrl/params"
	"github.com/theQRL/go-qrl/qrldb"
	"github.com/theQRL/go-qrl/qrldb/pebble"
)

// TestRestartWithoutRecentState restarts a path scheme node that has lost the
// state it held in memory. It has to keep its blocks, frozen or not, as after an
// outage of the whole network no peer can serve them, and to execute them again.
func TestRestartWithoutRecentState(t *testing.T) {
	const length = 200

	crash := func(db qrldb.Database, chain *BlockChain) {
		chain.triedb.Close()
		chain.stopWithoutSaving()
	}
	loseJournal := func(db qrldb.Database, chain *BlockChain) {
		chain.Stop()
		rawdb.DeleteTrieJournal(db)
	}
	setCanonical := func(chain *BlockChain, blocks types.Blocks) error {
		_, err := chain.SetCanonical(chain.GetBlockByHash(blocks[len(blocks)-1].Hash()))
		return err
	}
	insert := func(chain *BlockChain, blocks types.Blocks) error {
		_, err := chain.InsertChain(blocks)
		return err
	}
	// The peer only sends the blocks which the node doesn't have.
	nothing := func(chain *BlockChain, blocks types.Blocks) error {
		return nil
	}
	for _, tt := range []struct {
		name    string
		final   int // number of the finalized block, frozen before the restart
		stop    func(qrldb.Database, *BlockChain)
		recover func(*BlockChain, types.Blocks) error
	}{
		{"crash, nothing frozen", 0, crash, setCanonical},
		{"crash", 136, crash, setCanonical},
		{"crash, blocks from a peer", 136, crash, insert},
		{"crash, new blocks from a peer", 136, crash, nothing},
		{"crash, nothing frozen, new blocks from a peer", 0, crash, nothing},
		{"crash, all blocks frozen", length, crash, setCanonical},
		{"journal lost", 136, loseJournal, setCanonical},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var (
				datadir = t.TempDir()
				engine  = beacon.NewFullFaker()
				config  = DefaultCacheConfigWithScheme(rawdb.PathScheme)
				gspec   = &Genesis{Config: params.TestChainConfig, BaseFee: big.NewInt(params.InitialBaseFee)}
			)
			open := func() (qrldb.Database, *BlockChain) {
				pdb, err := pebble.New(datadir, 0, 0, "", false)
				if err != nil {
					t.Fatalf("Failed to open the key-value database: %v", err)
				}
				db, err := rawdb.NewDatabaseWithFreezer(pdb, path.Join(datadir, "ancient"), "", false)
				if err != nil {
					t.Fatalf("Failed to open the freezer database: %v", err)
				}
				chain, err := NewBlockChain(db, config, gspec, engine, vm.Config{}, nil)
				if err != nil {
					t.Fatalf("Failed to create the chain: %v", err)
				}
				return db, chain
			}
			freeze := func(db qrldb.Database, chain *BlockChain, final int) {
				chain.SetFinalized(chain.GetHeaderByNumber(uint64(final)))
				if err := db.(interface{ Freeze() error }).Freeze(); err != nil {
					t.Fatalf("Failed to freeze the finalized blocks: %v", err)
				}
				if frozen, _ := db.Ancients(); frozen != uint64(final)+1 {
					t.Fatalf("Frozen block count mismatch: have %d, want %d", frozen, final+1)
				}
			}
			// There are no block rewards, the withdrawal changes the state in every block.
			_, blocks, _ := GenerateChainWithGenesis(gspec, engine, length+10, func(i int, b *BlockGen) {
				b.AddWithdrawal(&types.Withdrawal{Validator: uint64(i), Address: common.Address{0xee}, Amount: 1})
			})
			blocks, next := blocks[:length], blocks[length:]

			db, chain := open()
			if _, err := chain.InsertChain(blocks); err != nil {
				t.Fatalf("Failed to import the chain: %v", err)
			}
			if tt.final > 0 {
				freeze(db, chain, tt.final)
			}
			tt.stop(db, chain)
			db.Close()

			// Crash once more before the state is back.
			for range 2 {
				db, chain = open()
				if head := chain.CurrentBlock(); head.Number.Uint64() >= length || !chain.HasState(head.Root) {
					t.Fatalf("The head was not rewound to a block with state, number %d", head.Number)
				}
				checkBlocks(t, chain, blocks)
				crash(db, chain)
				db.Close()
			}
			db, chain = open()
			if err := tt.recover(chain, blocks); err != nil {
				t.Fatalf("Failed to execute the blocks again: %v", err)
			}
			if _, err := chain.InsertChain(next); err != nil {
				t.Fatalf("Failed to import new blocks: %v", err)
			}
			blocks = append(blocks, next...)
			freeze(db, chain, len(blocks)-1)
			chain.Stop()
			db.Close()

			db, chain = open()
			defer db.Close()
			defer chain.Stop()
			if have, want := chain.CurrentBlock().Hash(), blocks[len(blocks)-1].Hash(); have != want {
				t.Fatalf("Head mismatch: have %x, want %x", have, want)
			}
			if !chain.HasState(chain.CurrentBlock().Root) {
				t.Fatal("The head has no state")
			}
			checkBlocks(t, chain, blocks)
		})
	}
}

// TestInterruptedSetHead opens a chain whose rewind stopped after the markers
// were written, the frozen blocks above the head have to go.
func TestInterruptedSetHead(t *testing.T) {
	var (
		datadir = t.TempDir()
		engine  = beacon.NewFullFaker()
		config  = DefaultCacheConfigWithScheme(rawdb.PathScheme)
		gspec   = &Genesis{Config: params.TestChainConfig, BaseFee: big.NewInt(params.InitialBaseFee)}
	)
	open := func() (qrldb.Database, *BlockChain) {
		pdb, err := pebble.New(datadir, 0, 0, "", false)
		if err != nil {
			t.Fatalf("Failed to open the key-value database: %v", err)
		}
		db, err := rawdb.NewDatabaseWithFreezer(pdb, path.Join(datadir, "ancient"), "", false)
		if err != nil {
			t.Fatalf("Failed to open the freezer database: %v", err)
		}
		chain, err := NewBlockChain(db, config, gspec, engine, vm.Config{}, nil)
		if err != nil {
			t.Fatalf("Failed to create the chain: %v", err)
		}
		return db, chain
	}
	_, blocks, _ := GenerateChainWithGenesis(gspec, engine, 100, func(i int, b *BlockGen) {
		b.AddWithdrawal(&types.Withdrawal{Validator: uint64(i), Address: common.Address{0xee}, Amount: 1})
	})
	db, chain := open()
	if _, err := chain.InsertChain(blocks); err != nil {
		t.Fatalf("Failed to import the chain: %v", err)
	}
	chain.SetFinalized(blocks[79].Header())
	if err := db.(interface{ Freeze() error }).Freeze(); err != nil {
		t.Fatalf("Failed to freeze the finalized blocks: %v", err)
	}
	chain.Stop()
	target := blocks[49].Hash()
	rawdb.WriteHeadHeaderHash(db, target)
	rawdb.WriteHeadFastBlockHash(db, target)
	rawdb.WriteHeadBlockHash(db, target)
	db.Close()

	db, chain = open()
	defer db.Close()
	defer chain.Stop()
	if have := chain.CurrentBlock().Number.Uint64(); have != 50 {
		t.Fatalf("Head mismatch: have %d, want 50", have)
	}
	if frozen, _ := db.Ancients(); frozen != 51 {
		t.Fatalf("Frozen block count mismatch: have %d, want 51", frozen)
	}
}

// TestInsertedBlockOnDisk copies the database files of a running node, as a
// crash leaves them. A block has to be in there once its insertion returned: the
// consensus client takes it as valid then, and doesn't send it again.
func TestInsertedBlockOnDisk(t *testing.T) {
	var (
		datadir = t.TempDir()
		engine  = beacon.NewFullFaker()
		config  = DefaultCacheConfigWithScheme(rawdb.PathScheme)
		gspec   = &Genesis{Config: params.TestChainConfig, BaseFee: big.NewInt(params.InitialBaseFee)}
	)
	_, blocks, _ := GenerateChainWithGenesis(gspec, engine, 5, nil)

	pdb, err := pebble.New(datadir, 0, 0, "", false)
	if err != nil {
		t.Fatalf("Failed to open the database: %v", err)
	}
	db := rawdb.NewDatabase(pdb)
	defer db.Close()

	chain, err := NewBlockChain(db, config, gspec, engine, vm.Config{}, nil)
	if err != nil {
		t.Fatalf("Failed to create the chain: %v", err)
	}
	defer chain.Stop()

	for _, block := range blocks {
		if err := chain.InsertBlockWithoutSetHead(block); err != nil {
			t.Fatalf("Failed to insert block %d: %v", block.NumberU64(), err)
		}
		crashed := t.TempDir()
		if err := os.CopyFS(crashed, os.DirFS(datadir)); err != nil {
			t.Fatalf("Failed to copy the database: %v", err)
		}
		copied, err := pebble.New(crashed, 0, 0, "", false)
		if err != nil {
			t.Fatalf("Failed to open the copy: %v", err)
		}
		if rawdb.ReadBlock(rawdb.NewDatabase(copied), block.Hash(), block.NumberU64()) == nil {
			t.Errorf("Block %d is not on disk", block.NumberU64())
		}
		copied.Close()

		if _, err := chain.SetCanonical(block); err != nil {
			t.Fatalf("Failed to set the head to block %d: %v", block.NumberU64(), err)
		}
	}
}

// checkBlocks verifies that the given blocks are in the chain, with their receipts.
func checkBlocks(t *testing.T, chain *BlockChain, blocks types.Blocks) {
	t.Helper()
	missing := 0
	for _, block := range blocks {
		if chain.GetCanonicalHash(block.NumberU64()) != block.Hash() || chain.GetBlockByHash(block.Hash()) == nil || chain.GetReceiptsByHash(block.Hash()) == nil {
			missing++
		}
	}
	if missing > 0 {
		t.Fatalf("%d of %d blocks are missing", missing, len(blocks))
	}
}
