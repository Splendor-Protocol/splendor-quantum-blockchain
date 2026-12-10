// Package rpc — state proof and history query routes.
//
// GET /state/root               — current state root + block height
// GET /state/account/{address}  — account state (balance, nonce, public key)
// GET /state/proof/{address}    — Merkle inclusion proof for an account
//
// Account, proof, root and height come from one committed StateDB view so a
// verifier never mixes pending overlay with a later head.
package rpc

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/gorilla/mux"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/block"
	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/state"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

// RegisterStateRoutes mounts the state proof endpoints on r.
//
// Proof generation shares the simulation request budget. Tests may omit the guard.
func RegisterStateRoutes(r *mux.Router, stateDB *state.StateDB, executor *block.Executor, guard *ExecGuard) {
	if executor != nil {
		r.Handle("/block/{height}/receipt-proof/{index}", guard.Wrap(receiptProofHandler(executor))).Methods(http.MethodGet)
	}
	r.HandleFunc("/state/root", stateRootHandler(stateDB, executor)).Methods(http.MethodGet)
	r.HandleFunc("/state/account/{address}", accountStateHandler(stateDB, executor)).Methods(http.MethodGet)
	r.Handle("/state/proof/{address}", guard.Wrap(merkleProofHandler(stateDB, executor))).Methods(http.MethodGet)
}

func receiptProofHandler(ex *block.Executor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		vars := mux.Vars(r)
		height, herr := strconv.ParseUint(vars["height"], 10, 64)
		idx, ierr := strconv.ParseUint(vars["index"], 10, 32)
		if herr != nil || ierr != nil {
			writeStateJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid height or receipt index"})
			return
		}
		proof, err := ex.ReceiptProof(height, uint32(idx))
		if err != nil {
			code := http.StatusInternalServerError
			if errors.Is(err, types.ErrBlockNotFound) || errors.Is(err, types.ErrNoReceiptCommitment) || errors.Is(err, types.ErrReceiptIndex) {
				code = http.StatusNotFound
			}
			writeStateJSON(w, code, map[string]string{"error": err.Error()})
			return
		}
		writeStateJSON(w, http.StatusOK, proof)
	}
}

func writeStateJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}

func committedHead(stateDB *state.StateDB, executor *block.Executor) (root [32]byte, height uint64, blockHash string) {
	view := stateDB.CommittedView()
	root, height = view.Root, view.Height
	if executor != nil && view.HeightKnown {
		if latest, latErr := executor.LatestBlock(); latErr == nil && latest != nil && latest.Header.Height == height && latest.Header.StateRoot == root {
			blockHash = hex.EncodeToString(latest.Hash[:])
		}
	}
	return root, height, blockHash
}

func decodeCommittedAccount(preimage []byte) (*types.Account, error) {
	var acc types.Account
	if err := json.Unmarshal(preimage, &acc); err != nil {
		return nil, err
	}
	if acc.Balance == nil {
		acc.Balance = types.NewAccount(acc.Address).Balance
	}
	return &acc, nil
}

// stateRootHandler returns the current committed state root and block context.
func stateRootHandler(stateDB *state.StateDB, executor *block.Executor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		root, height, blockHash := committedHead(stateDB, executor)
		resp := map[string]interface{}{
			"state_root":   hex.EncodeToString(root[:]),
			"block_height": height,
		}
		if blockHash != "" {
			resp["block_hash"] = blockHash
		}
		if executor != nil {
			if latest, latErr := executor.LatestBlock(); latErr == nil && latest != nil {
				resp["chain_id"] = latest.Header.ChainID
			}
		}
		writeStateJSON(w, http.StatusOK, resp)
	}
}

func accountStateHandler(stateDB *state.StateDB, executor *block.Executor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		addrStr := mux.Vars(r)["address"]
		addr, err := qcrypto.AddressFromString(addrStr)
		if err != nil {
			writeStateJSON(w, http.StatusBadRequest, map[string]string{
				"error": "invalid address: " + err.Error(),
			})
			return
		}

		// A committed read in ONE coherent view: the account bytes and the
		// root/height they belong to are read under a single state read lock,
		// so a block committing between the reads cannot pair an old account
		// with a newer head. Building a proof here would walk and hash every
		// committed leaf under that lock for an unauthenticated, unguarded
		// route; proofs come from /state/proof, behind the simulation guard.
		view, err := stateDB.CommittedAccountView(addr)
		if err != nil {
			writeStateJSON(w, http.StatusNotFound, map[string]string{
				"error": fmt.Sprintf("account %s not found: %s", addrStr, err.Error()),
			})
			return
		}
		acc := view.Account

		root, height := view.Root, view.Height
		var blockHash string
		if executor != nil && view.HeightKnown {
			if latest, latErr := executor.LatestBlock(); latErr == nil && latest != nil &&
				latest.Header.Height == height && latest.Header.StateRoot == root {
				blockHash = hex.EncodeToString(latest.Hash[:])
			}
		}
		resp := map[string]interface{}{
			"address":        addrStr,
			"balance":        acc.Balance.String(),
			"nonce":          acc.Nonce,
			"has_public_key": acc.HasPublicKey(),
			"state_root":     hex.EncodeToString(root[:]),
			"block_height":   height,
		}
		if blockHash != "" {
			resp["block_hash"] = blockHash
		}
		if acc.HasPublicKey() {
			resp["public_key_hex"] = hex.EncodeToString(acc.PublicKey)
			if pk, kerr := qcrypto.PublicKeyFromBytes(acc.PublicKey); kerr == nil {
				resp["address_verified"] = qcrypto.DeriveAddress(pk) == addr
			}
		}
		writeStateJSON(w, http.StatusOK, resp)
	}
}

func merkleProofHandler(stateDB *state.StateDB, executor *block.Executor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		addrStr := mux.Vars(r)["address"]
		addr, err := qcrypto.AddressFromString(addrStr)
		if err != nil {
			writeStateJSON(w, http.StatusBadRequest, map[string]string{
				"error": "invalid address: " + err.Error(),
			})
			return
		}

		proof, err := stateDB.AccountProofContext(r.Context(), addr)
		if err != nil {
			if r.Context().Err() != nil {
				writeStateJSON(w, http.StatusRequestTimeout, map[string]string{
					"error": "proof generation cancelled",
				})
				return
			}
			writeStateJSON(w, http.StatusNotFound, map[string]string{
				"error": fmt.Sprintf("account %s not found", addrStr),
			})
			return
		}
		if vErr := state.VerifyAccountProof(proof); vErr != nil {
			writeStateJSON(w, http.StatusInternalServerError, map[string]string{
				"error": "proof failed local verify: " + vErr.Error(),
			})
			return
		}

		acc, err := decodeCommittedAccount(proof.LeafPreimage)
		if err != nil {
			writeStateJSON(w, http.StatusInternalServerError, map[string]string{
				"error": "committed account preimage: " + err.Error(),
			})
			return
		}
		// The block hash must identify the SAME block the proof commits to: resolve
		// it by the proof's exact height and require the header state root to match
		// the proof root. A concurrent commit cannot then associate a later head
		// with this earlier proof.
		var blockHash string
		if executor != nil && proof.HeightKnown {
			if b, berr := executor.GetBlockByHeight(proof.Height); berr == nil && b != nil &&
				b.Header.Height == proof.Height && b.Header.StateRoot == proof.Root {
				blockHash = hex.EncodeToString(b.Hash[:])
			}
		}

		steps := make([]map[string]interface{}, len(proof.Steps))
		for i, step := range proof.Steps {
			steps[i] = map[string]interface{}{
				"sibling": hex.EncodeToString(step.Sibling[:]),
				"left":    step.Left,
			}
		}

		resp := map[string]interface{}{
			"address":         addrStr,
			"state_root":      hex.EncodeToString(proof.Root[:]),
			"block_height":    proof.Height,
			"block_hash":      blockHash,
			"balance":         acc.Balance.String(),
			"nonce":           acc.Nonce,
			"proof_available": true,
			"leaf_key":        proof.LeafKey,
			"leaf_preimage":   hex.EncodeToString(proof.LeafPreimage),
			"account_hash":    hex.EncodeToString(proof.LeafHash[:]),
			"proof_steps":     steps,
			"proof_depth":     len(steps),
			"verify_instruction": "1. leafHash = leafDigest(leaf_key, SHA3-256(leaf_preimage)). " +
				"2. For each proof_steps[i]: if left then node=internalHash(sibling,node) else node=internalHash(node,sibling). " +
				"3. Final node must equal state_root. Odd carried-up nodes have no step.",
		}
		writeStateJSON(w, http.StatusOK, resp)
	}
}
