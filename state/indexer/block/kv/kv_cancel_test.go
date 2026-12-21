package kv_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	db "github.com/cometbft/cometbft-db"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/libs/pubsub/query"
	blockidxkv "github.com/cometbft/cometbft/state/indexer/block/kv"
	"github.com/cometbft/cometbft/types"
)

// cancelingDB wraps a DB, counts the iterator steps and Has lookups made
// through it, and cancels a context once one of the counters reaches a
// threshold. It lets a test cancel a search part-way through and then measure
// how much work the indexer still does.
type cancelingDB struct {
	db.DB

	cancel context.CancelFunc

	// A threshold of zero disables that trigger.
	cancelAtNext int
	cancelAtHas  int

	nexts int
	has   int
}

func (c *cancelingDB) Has(key []byte) (bool, error) {
	c.has++
	if c.cancelAtHas > 0 && c.has == c.cancelAtHas {
		c.cancel()
	}
	return c.DB.Has(key)
}

func (c *cancelingDB) Iterator(start, end []byte) (db.Iterator, error) {
	it, err := c.DB.Iterator(start, end)
	if err != nil {
		return nil, err
	}
	return &cancelingIterator{Iterator: it, parent: c}, nil
}

type cancelingIterator struct {
	db.Iterator

	parent *cancelingDB
}

func (it *cancelingIterator) Next() {
	it.parent.nexts++
	if it.parent.cancelAtNext > 0 && it.parent.nexts == it.parent.cancelAtNext {
		it.parent.cancel()
	}
	it.Iterator.Next()
}

// TestBlockIndexerSearchStopsOnCancel checks that Search stops scanning soon
// after its context is canceled, instead of walking the rest of the index.
//
// An RPC client that disconnects cancels the request context. If the scan does
// not stop, a single abandoned block_search request keeps iterating the whole
// index and holding every match in memory.
func TestBlockIndexerSearchStopsOnCancel(t *testing.T) {
	const (
		numBlocks = 500
		cancelAt  = 10
		// The check runs once per loop iteration, so allow the iteration in
		// flight when the context is canceled to finish.
		slack = 1
	)

	testCases := []struct {
		name  string
		query string
		// cancelOnHas cancels during the per-height existence lookups that
		// follow the scan, rather than during the scan itself.
		cancelOnHas bool
	}{
		{name: "height range scan", query: "block.height > 0"},
		{name: "lookup of matching heights", query: "block.height > 0", cancelOnHas: true},
		{name: "event range scan", query: "end_event.foo >= 0"},
		{name: "event equality scan", query: "begin_event.proposer = 'FCAA001'"},
		{name: "event exists scan", query: "begin_event.proposer EXISTS"},
		{name: "event contains scan", query: "begin_event.proposer CONTAINS 'FCAA'"},
		// Every indexed entry falls outside the height range, so each one is
		// skipped. Skipped entries must still observe cancellation.
		{name: "event range scan, all entries outside height range", query: "block.height > 100000 AND end_event.foo >= 0"},
		{name: "event equality scan, all entries outside height range", query: "block.height > 100000 AND begin_event.proposer = 'FCAA001'"},
		{name: "event exists scan, all entries outside height range", query: "block.height > 100000 AND begin_event.proposer EXISTS"},
		{name: "event contains scan, all entries outside height range", query: "block.height > 100000 AND begin_event.proposer CONTAINS 'FCAA'"},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			store := &cancelingDB{
				DB:     db.NewPrefixDB(db.NewMemDB(), []byte("block_events")),
				cancel: cancel,
			}
			indexer := blockidxkv.New(store)

			indexBlocks(t, indexer, numBlocks)

			// Arm the trigger only after indexing, so that only the search is
			// counted.
			store.nexts, store.has = 0, 0
			if tc.cancelOnHas {
				store.cancelAtHas = cancelAt
			} else {
				store.cancelAtNext = cancelAt
			}

			q, err := query.New(tc.query)
			require.NoError(t, err)

			_, err = indexer.Search(ctx, q)
			require.NoError(t, err)
			require.Error(t, ctx.Err(), "the search finished before the context was canceled")

			if tc.cancelOnHas {
				require.LessOrEqual(t, store.has, cancelAt+slack,
					"search kept looking up heights after the context was canceled")
				return
			}

			require.LessOrEqual(t, store.nexts, cancelAt+slack,
				"search kept scanning the index after the context was canceled")
			require.LessOrEqual(t, store.has, slack,
				"search kept looking up heights after the context was canceled")
		})
	}
}

// TestBlockIndexerSearchWithoutCancel guards the test above: with a context
// that is never canceled, the same queries must walk the whole index and
// return every match.
func TestBlockIndexerSearchWithoutCancel(t *testing.T) {
	const numBlocks = 50

	store := &cancelingDB{DB: db.NewPrefixDB(db.NewMemDB(), []byte("block_events"))}
	indexer := blockidxkv.New(store)

	indexBlocks(t, indexer, numBlocks)

	testCases := []struct {
		query string
		want  int
	}{
		{"block.height > 0", numBlocks},
		{"block.height > 10", numBlocks - 10},
		{"end_event.foo >= 0", numBlocks},
		{"begin_event.proposer = 'FCAA001'", numBlocks},
		{"begin_event.proposer EXISTS", numBlocks},
		{"begin_event.proposer CONTAINS 'FCAA'", numBlocks},
		{"block.height > 10 AND end_event.foo >= 0", numBlocks - 10},
		{"block.height > 10 AND begin_event.proposer = 'FCAA001'", numBlocks - 10},
		{"block.height > 10 AND begin_event.proposer EXISTS", numBlocks - 10},
		{"block.height > 10 AND begin_event.proposer CONTAINS 'FCAA'", numBlocks - 10},
		{"block.height > 100000 AND begin_event.proposer EXISTS", 0},
		// Conditions on two attributes only match within a single event.
		{"end_event.bar = 'BAZ' AND end_event.foo >= 25", numBlocks - 24},
		{"end_event.bar EXISTS AND end_event.foo >= 25", numBlocks - 24},
		{"end_event.bar CONTAINS 'BA' AND end_event.foo <= 25", 25},
		{"begin_event.proposer EXISTS AND end_event.foo >= 25", 0},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.query, func(t *testing.T) {
			results, err := indexer.Search(context.Background(), query.MustCompile(tc.query))
			require.NoError(t, err)
			require.Len(t, results, tc.want)
		})
	}
}

// indexBlocks indexes heights 1..n. Every block carries a begin_event with one
// attribute and an end_event with two.
func indexBlocks(t *testing.T, indexer *blockidxkv.BlockerIndexer, n int) {
	t.Helper()

	for i := 1; i <= n; i++ {
		require.NoError(t, indexer.Index(types.EventDataNewBlockEvents{
			Height: int64(i),
			Events: []abci.Event{
				{
					Type: "begin_event",
					Attributes: []abci.EventAttribute{
						{Key: "proposer", Value: "FCAA001", Index: true},
					},
				},
				{
					Type: "end_event",
					Attributes: []abci.EventAttribute{
						{Key: "foo", Value: fmt.Sprintf("%d", i), Index: true},
						{Key: "bar", Value: "BAZ", Index: true},
					},
				},
			},
		}))
	}
}
