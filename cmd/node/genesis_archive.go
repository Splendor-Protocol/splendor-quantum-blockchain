package main

import (
	"context"
	"errors"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/block"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
	"github.com/splendor-protocol/splendor-quantum-blockchain/network"
)

// Replay begins with the authenticated parent of block one. Retain block zero
// as well so this follower can bootstrap the next follower from the same pin.
func retainReplayGenesis(ctx context.Context, executor *block.Executor, syncer *network.Syncer) {
	for {
		_, err := executor.GetBlockByHeight(0)
		if err == nil {
			return
		}
		if !errors.Is(err, types.ErrBlockNotFound) {
			log.Warn().Err(err).Msg("reading local genesis block")
			return
		}
		delay := time.Second
		pin, known := executor.GenesisHash()
		height, err := executor.LatestHeight()
		if err == nil && height > 0 && known {
			query, cancel := context.WithTimeout(ctx, 10*time.Second)
			b, err := syncer.FetchBlockByHashContext(query, 0, pin)
			cancel()
			if err == nil {
				err = executor.RetainGenesis(b)
			}
			if err == nil {
				return
			}
			if ctx.Err() != nil {
				return
			}
			log.Debug().Err(err).Msg("archive peer has not supplied the authenticated genesis block")
			delay = time.Minute
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}
