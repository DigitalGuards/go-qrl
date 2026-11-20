package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"math/big"
	"testing"

	"github.com/theQRL/go-qrl/common"
	"github.com/theQRL/go-qrl/consensus"
	"github.com/theQRL/go-qrl/consensus/beacon"
	"github.com/theQRL/go-qrl/core/rawdb"
	"github.com/theQRL/go-qrl/core/stakingroots"
	"github.com/theQRL/go-qrl/core/state"
	"github.com/theQRL/go-qrl/core/types"
	"github.com/theQRL/go-qrl/core/vm"
	"github.com/theQRL/go-qrl/params"
	"github.com/theQRL/go-qrl/qrldb"
	"github.com/theQRL/go-qrl/trie"
)

type rootTestChain struct{ parent *types.Header }

func (c rootTestChain) Engine() consensus.Engine { return beacon.NewFaker() }
func (c rootTestChain) GetHeader(hash common.Hash, number uint64) *types.Header {
	if c.parent.Hash() == hash && c.parent.Number.Uint64() == number {
		return c.parent
	}
	return nil
}

func TestBeaconRootGenesisAllocation(t *testing.T) {
	zero := uint64(0)
	config := *params.TestChainConfig
	config.QRLBeaconRootsTime = &zero
	genesis := &Genesis{Config: &config, Timestamp: 7, Alloc: GenesisAlloc{}}
	db := rawdb.NewMemoryDatabase()
	block, err := genesis.Commit(db, trie.NewDatabase(db, nil))
	if err != nil {
		t.Fatal(err)
	}
	if block.BeaconRoot() == nil || *block.BeaconRoot() != (common.Hash{}) || len(genesis.Alloc) != 0 {
		t.Fatal("genesis root or allocation mutation")
	}
	statedb, err := state.New(block.Root(), state.NewDatabase(db), nil)
	if err != nil {
		t.Fatal(err)
	}
	address := stakingroots.ExperimentalAddress()
	code, _ := stakingroots.Runtime(stakingroots.ExperimentalSystemCaller(), stakingroots.ExperimentalHistoryLength)
	if !bytes.Equal(statedb.GetCode(address), code) || statedb.GetNonce(address) != 1 || statedb.GetState(address, common.BigToHash(big.NewInt(7))) != (common.StorageValue64{}) {
		t.Fatal("genesis runtime installation or absent history entry")
	}
	read, err := ReadGenesis(db)
	if err != nil || read.ToBlock().Hash() != block.Hash() {
		t.Fatalf("stored genesis round trip: %v", err)
	}
	genesis.Alloc[address] = GenesisAccount{Balance: big.NewInt(1)}
	allocation, err := genesis.beaconRootAlloc()
	if err != nil || allocation[address].Balance.Cmp(big.NewInt(1)) != 0 || !bytes.Equal(allocation[address].Code, code) {
		t.Fatalf("balance-only genesis allocation: %v", err)
	}
	genesis.Alloc[address] = GenesisAccount{Balance: big.NewInt(1), Nonce: 2}
	if _, err := genesis.Commit(rawdb.NewMemoryDatabase(), trie.NewDatabase(rawdb.NewMemoryDatabase(), nil)); err == nil {
		t.Fatal("accepted reserved genesis allocation collision")
	}
}

func TestBeaconRootActivationAndFailure(t *testing.T) {
	activation := uint64(100)
	config := *params.TestChainConfig
	config.QRLBeaconRootsTime = &activation
	parent := &types.Header{Number: big.NewInt(0), Time: 99}
	header := &types.Header{ParentHash: parent.Hash(), Number: big.NewInt(1), Time: 100, ParentBeaconRoot: &common.Hash{1, 2, 3}}
	chain := rootTestChain{parent}
	newState := func() *state.StateDB {
		db, err := state.New(types.EmptyRootHash, state.NewDatabase(rawdb.NewMemoryDatabase()), nil)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := newState()
	if err := ProcessBeaconRoot(&config, chain, header, db); err != nil {
		t.Fatal(err)
	}
	address := stakingroots.ExperimentalAddress()
	value := db.GetState(address, common.BigToHash(new(big.Int).SetUint64(100+stakingroots.ExperimentalHistoryLength)))
	if !bytes.Equal(value[:32], header.ParentBeaconRoot[:]) {
		t.Fatal("activation did not record beacon root")
	}
	missing := types.CopyHeader(header)
	missing.ParentBeaconRoot = nil
	if err := ProcessBeaconRoot(&config, chain, missing, newState()); err == nil {
		t.Fatal("accepted active header without root")
	}
	early := types.CopyHeader(header)
	early.Time = 99
	if err := ProcessBeaconRoot(&config, chain, early, newState()); err == nil {
		t.Fatal("accepted root before activation")
	}
	collision := newState()
	collision.AddBalance(address, big.NewInt(1))
	if err := ProcessBeaconRoot(&config, chain, header, collision); err != nil || len(collision.GetCode(address)) == 0 || collision.GetBalance(address).Cmp(big.NewInt(1)) != 0 {
		t.Fatalf("pre-fork transfer prevented activation or lost balance: %v", err)
	}
	collision = newState()
	collision.AddBalance(address, big.NewInt(1))
	collision.SetNonce(address, 2)
	if err := ProcessBeaconRoot(&config, chain, header, collision); err == nil || len(collision.GetCode(address)) != 0 || collision.GetBalance(address).Cmp(big.NewInt(1)) != 0 {
		t.Fatal("activation collision changed existing account")
	}
	for _, mode := range []string{"code", "storage"} {
		collision = newState()
		if mode == "code" {
			collision.SetCode(address, []byte{0})
		} else {
			collision.SetState(address, common.Hash{1}, common.StorageValue64{1})
			collision.IntermediateRoot(false)
		}
		if err := ProcessBeaconRoot(&config, chain, header, collision); err == nil {
			t.Fatalf("accepted activation %s collision", mode)
		}
	}
	parent.Time = 100
	header.ParentHash = parent.Hash()
	header.Time = 101
	if err := ProcessBeaconRoot(&config, chain, header, newState()); err == nil {
		t.Fatal("accepted missing runtime after activation")
	}
	wrong := newState()
	wrong.SetCode(address, []byte{0})
	if err := ProcessBeaconRoot(&config, chain, header, wrong); err == nil {
		t.Fatal("accepted wrong runtime after activation")
	}
}

func TestBeaconRootGeneratedChainImportsAcrossActivation(t *testing.T) {
	// Generated blocks are ten seconds apart, so block 3 activates the fork.
	activation := uint64(30)
	config := *params.TestChainConfig
	config.QRLBeaconRootsTime = &activation
	genesis := &Genesis{Config: &config, Alloc: GenesisAlloc{}}
	_, blocks, _ := GenerateChainWithGenesis(genesis, beacon.NewFaker(), 5, nil)
	for i, block := range blocks {
		if active := block.Time() >= activation; active != (block.BeaconRoot() != nil) {
			t.Fatalf("block %d at time %d: beacon root presence %v", i+1, block.Time(), !active)
		}
	}
	chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), nil, genesis, beacon.NewFaker(), vm.Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chain.Stop()
	if n, err := chain.InsertChain(blocks); err != nil {
		t.Fatalf("generated block %d rejected on import: %v", n, err)
	}
	statedb, err := chain.State()
	if err != nil {
		t.Fatal(err)
	}
	address := stakingroots.ExperimentalAddress()
	if len(statedb.GetCode(address)) == 0 {
		t.Fatal("history runtime not installed at activation")
	}
	length := stakingroots.ExperimentalHistoryLength
	for _, block := range blocks {
		index := block.Time() % length
		stamp := statedb.GetState(address, common.BigToHash(new(big.Int).SetUint64(index)))
		root := statedb.GetState(address, common.BigToHash(new(big.Int).SetUint64(index+length)))
		recorded := new(big.Int).SetBytes(stamp[:]).Uint64() == block.Time()
		if recorded != (block.Time() >= activation) || !bytes.Equal(root[:32], make([]byte, 32)) {
			t.Fatalf("history entry for time %d: timestamp %x, root %x", block.Time(), stamp, root)
		}
	}
}

func TestBeaconRootGenesisCollisionReturnsError(t *testing.T) {
	zero := uint64(0)
	config := *params.TestChainConfig
	config.QRLBeaconRootsTime = &zero
	db := rawdb.NewMemoryDatabase()
	triedb := trie.NewDatabase(db, nil)
	if _, err := (&Genesis{Config: &config, Alloc: GenesisAlloc{}}).Commit(db, triedb); err != nil {
		t.Fatal(err)
	}
	collision := &Genesis{Config: &config, Alloc: GenesisAlloc{stakingroots.ExperimentalAddress(): {Balance: big.NewInt(1), Nonce: 2}}}
	// Both calls reach ToBlock once a genesis is stored; they must return the
	// collision instead of panicking.
	if _, _, err := SetupGenesisBlock(db, triedb, collision); err == nil {
		t.Fatal("setup accepted reserved genesis allocation collision")
	}
	// LoadChainConfig reaches ToBlock when a genesis hash is stored without
	// its chain config.
	headerOnly := rawdb.NewMemoryDatabase()
	rawdb.WriteCanonicalHash(headerOnly, common.Hash{1}, 0)
	if _, err := LoadChainConfig(headerOnly, collision); err == nil {
		t.Fatal("config load accepted reserved genesis allocation collision")
	}
}

// The init command imports genesis through the streamed path, which must
// install the history contract exactly as the in-memory path does.
func TestBeaconRootStreamedGenesis(t *testing.T) {
	zero := uint64(0)
	config := *params.TestChainConfig
	config.QRLBeaconRootsTime = &zero
	address := stakingroots.ExperimentalAddress()
	code, err := stakingroots.Runtime(stakingroots.ExperimentalSystemCaller(), stakingroots.ExperimentalHistoryLength)
	if err != nil {
		t.Fatal(err)
	}
	funded := common.Address{9}
	accepted := map[string]GenesisAlloc{
		"absent":    {funded: {Balance: big.NewInt(5)}},
		"prefunded": {funded: {Balance: big.NewInt(5)}, address: {Balance: big.NewInt(3)}},
		"installed": {funded: {Balance: big.NewInt(5)}, address: {Balance: big.NewInt(3), Nonce: 1, Code: code}},
	}
	for name, alloc := range accepted {
		for _, scheme := range []string{rawdb.HashScheme, rawdb.PathScheme} {
			t.Run(name+"/"+scheme, func(t *testing.T) {
				genesis := &Genesis{Config: &config, Timestamp: 7, GasLimit: 30_000_000, Alloc: alloc}
				data, err := json.Marshal(genesis)
				if err != nil {
					t.Fatal(err)
				}
				want := genesis.ToBlock()
				db := rawdb.NewMemoryDatabase()
				defer db.Close()
				tdb := trie.NewDatabase(db, newDbConfig(scheme))
				defer tdb.Close()
				_, hash, err := SetupGenesisBlockFromJSON(db, tdb, bytes.NewReader(data), t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				if hash != want.Hash() {
					t.Fatalf("streamed genesis differs: have %s want %s", hash, want.Hash())
				}
				check := func(db qrldb.Database, tdb *trie.Database) {
					t.Helper()
					s, err := state.New(want.Root(), state.NewDatabaseWithNodeDB(db, tdb), nil)
					if err != nil {
						t.Fatal(err)
					}
					balance := new(big.Int)
					if account, exists := alloc[address]; exists {
						balance = account.Balance
					}
					if !bytes.Equal(s.GetCode(address), code) || s.GetNonce(address) != 1 || s.GetBalance(address).Cmp(balance) != 0 {
						t.Fatal("history contract not installed as specified")
					}
					if s.GetBalance(funded).Cmp(big.NewInt(5)) != 0 {
						t.Fatal("ordinary allocation changed")
					}
				}
				check(db, tdb)
				if read, err := ReadGenesis(db); err != nil || read.ToBlock().Hash() != hash {
					t.Fatalf("ReadGenesis disagrees: %v", err)
				}
				// A second init of the same document is accepted unchanged.
				if _, again, err := SetupGenesisBlockFromJSON(db, tdb, bytes.NewReader(data), t.TempDir()); err != nil || again != hash {
					t.Fatalf("reinitialization failed: %v", err)
				}
				// State recovery has only the archived input and derives the allocation again.
				recovery := rawdb.NewMemoryDatabase()
				defer recovery.Close()
				if err := rawdb.WriteGenesisJSON(recovery, hash, bytes.NewReader(data)); err != nil {
					t.Fatal(err)
				}
				recoveryTrie := trie.NewDatabase(recovery, newDbConfig(scheme))
				defer recoveryTrie.Close()
				if err := CommitGenesisState(recovery, recoveryTrie, hash); err != nil {
					t.Fatal(err)
				}
				check(recovery, recoveryTrie)
			})
		}
	}
	refused := map[string]GenesisAccount{
		"other code":   {Balance: new(big.Int), Code: []byte{0}},
		"used nonce":   {Balance: new(big.Int), Nonce: 2},
		"storage":      {Balance: new(big.Int), Storage: map[common.Hash]common.StorageValue64{{1}: {1}}},
		"zero storage": {Balance: new(big.Int), Storage: map[common.Hash]common.StorageValue64{{1}: {}}},
		"installed with storage": {Balance: new(big.Int), Nonce: 1, Code: code,
			Storage: map[common.Hash]common.StorageValue64{{1}: {1}}},
	}
	for name, account := range refused {
		t.Run("refused/"+name, func(t *testing.T) {
			genesis := &Genesis{Config: &config, Timestamp: 7, Alloc: GenesisAlloc{address: account}}
			if _, err := genesis.beaconRootAlloc(); !errors.Is(err, errBeaconRootAllocCollision) {
				t.Fatalf("in-memory path accepted the collision: %v", err)
			}
			data, err := json.Marshal(genesis)
			if err != nil {
				t.Fatal(err)
			}
			db := rawdb.NewMemoryDatabase()
			defer db.Close()
			tdb := trie.NewDatabase(db, nil)
			defer tdb.Close()
			if _, _, err := SetupGenesisBlockFromJSON(db, tdb, bytes.NewReader(data), t.TempDir()); !errors.Is(err, errBeaconRootAllocCollision) {
				t.Fatalf("streamed path accepted the collision: %v", err)
			}
			if rawdb.ReadCanonicalHash(db, 0) != (common.Hash{}) {
				t.Fatal("refused genesis was written")
			}
		})
	}
	// Without the fork the reserved address is an ordinary account.
	plain := &Genesis{Config: params.TestChainConfig, Timestamp: 7, Alloc: GenesisAlloc{address: {Balance: big.NewInt(1), Nonce: 2}}}
	data, err := json.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	db := rawdb.NewMemoryDatabase()
	defer db.Close()
	tdb := trie.NewDatabase(db, nil)
	defer tdb.Close()
	if _, hash, err := SetupGenesisBlockFromJSON(db, tdb, bytes.NewReader(data), t.TempDir()); err != nil || hash != plain.ToBlock().Hash() {
		t.Fatalf("inactive fork changed a streamed genesis: %v", err)
	}
}
