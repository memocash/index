package chain

import (
	"bytes"
	"context"
	"fmt"

	"github.com/memocash/index/db/client"
	"github.com/memocash/index/db/item/db"
)

// GetTxInputsByHashesUncapped returns every input of the given txs.
// GetTxInputsByHashes returns at most client.HugeLimit per tx; this reads
// on from there until each tx is exhausted.
func GetTxInputsByHashesUncapped(ctx context.Context, txHashes [][32]byte) ([]*TxInput, error) {
	messages, err := getUncappedByTxHashes(ctx, db.TopicChainTxInput, txHashes)
	if err != nil {
		return nil, fmt.Errorf("error getting uncapped chain tx inputs; %w", err)
	}
	var txInputs = make([]*TxInput, len(messages))
	for i := range messages {
		txInputs[i] = new(TxInput)
		db.Set(txInputs[i], messages[i])
	}
	return txInputs, nil
}

// GetTxOutputsByHashesUncapped returns every output of the given txs; see
// GetTxInputsByHashesUncapped.
func GetTxOutputsByHashesUncapped(ctx context.Context, txHashes [][32]byte) ([]*TxOutput, error) {
	messages, err := getUncappedByTxHashes(ctx, db.TopicChainTxOutput, txHashes)
	if err != nil {
		return nil, fmt.Errorf("error getting uncapped chain tx outputs; %w", err)
	}
	var txOutputs = make([]*TxOutput, len(messages))
	for i := range messages {
		txOutputs[i] = new(TxOutput)
		db.Set(txOutputs[i], messages[i])
	}
	return txOutputs, nil
}

// getUncappedByTxHashes reads a topic keyed by reversed tx hash then index.
// A tx whose read comes back full is read again from its last row, until a
// read comes back short.
func getUncappedByTxHashes(ctx context.Context, topic string, txHashes [][32]byte) ([]client.Message, error) {
	const prefixLength = 32
	shardPrefixes := db.ShardPrefixesTxHashes(txHashes)
	var all []client.Message
	for len(shardPrefixes) > 0 {
		messages, err := db.GetByPrefixes(ctx, topic, shardPrefixes)
		if err != nil {
			return nil, err
		}
		var starts = make(map[string][]byte)
		for _, prefixes := range shardPrefixes {
			for _, prefix := range prefixes {
				starts[string(prefix.Prefix)] = prefix.Start
			}
		}
		var counts = make(map[string]int)
		var last = make(map[string][]byte)
		for _, message := range messages {
			if len(message.Uid) < prefixLength {
				continue
			}
			key := string(message.Uid[:prefixLength])
			counts[key]++
			if bytes.Compare(message.Uid, last[key]) > 0 {
				last[key] = message.Uid
			}
			// A continued read may start on the row the last one ended on.
			if start := starts[key]; len(start) > 0 && bytes.Equal(message.Uid, start) {
				continue
			}
			all = append(all, message)
		}
		var next = make(map[uint32][]client.Prefix)
		for shard, prefixes := range shardPrefixes {
			for _, prefix := range prefixes {
				key := string(prefix.Prefix)
				if counts[key] < client.HugeLimit || bytes.Equal(last[key], prefix.Start) {
					continue
				}
				next[shard] = append(next[shard], client.Prefix{Prefix: prefix.Prefix, Start: last[key]})
			}
		}
		shardPrefixes = next
	}
	return all, nil
}
