package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/authpolicy"
	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/forks"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

type authPolicyNodeStatus struct {
	ChainID          string         `json:"chain_id"`
	GenesisHash      string         `json:"genesis_hash"`
	Height           uint64         `json:"height"`
	Forks            forks.Schedule `json:"forks"`
	VotingSet        []string       `json:"voting_set"`
	ValidatorSetSize *int           `json:"validator_set_size"`
	HeadQCValid      bool           `json:"head_qc_valid"`
	HeadQCVotes      int            `json:"head_qc_votes"`
	HeadQuorum       int            `json:"head_quorum_required"`
}

type authPolicyVoterStatus struct {
	Address   string `json:"address"`
	Enrolled  bool   `json:"enrolled"`
	PolicyID  string `json:"policy_id,omitempty"`
	Epoch     uint64 `json:"epoch,omitempty"`
	SLHPubKey []byte `json:"slh_pubkey,omitempty"`
}

func cmdAuthPolicyStatus(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("auth-policy-status", flag.ContinueOnError)
	node := fs.String("node", "", "RPC base URL to check")
	chainID := fs.String("chain-id", "", "expected chain ID")
	genesis := fs.String("genesis-hash", "", "expected block-0 hash as 64 hex characters")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	base, err := url.Parse(*node)
	if err != nil || base.Hostname() == "" || (base.Scheme != "https" && base.Scheme != "http") ||
		base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" {
		return errors.New("--node must be an HTTP or HTTPS base URL without credentials, a query or a fragment")
	}
	if fs.NArg() != 0 {
		return errors.New("auth-policy-status takes flags only")
	}
	if err := types.ValidateChainID(*chainID); err != nil {
		return fmt.Errorf("--chain-id: %w", err)
	}
	expectedHash, err := hex.DecodeString(*genesis)
	if err != nil || len(expectedHash) != 32 || [32]byte(expectedHash) == ([32]byte{}) {
		return errors.New("--genesis-hash must be a nonzero 32-byte hash encoded as 64 hex characters")
	}
	baseURL := strings.TrimRight(base.String(), "/")
	readStatus := func() (authPolicyNodeStatus, error) {
		var status authPolicyNodeStatus
		if err := getJSON(baseURL+"/status", &status); err != nil {
			return status, err
		}
		if status.ChainID != *chainID || !strings.EqualFold(status.GenesisHash, *genesis) {
			return status, fmt.Errorf("RPC chain identity mismatch: got %q at genesis %q", status.ChainID, status.GenesisHash)
		}
		if len(status.VotingSet) == 0 || status.ValidatorSetSize == nil || *status.ValidatorSetSize != len(status.VotingSet) {
			return status, errors.New("RPC status does not report a complete voting set")
		}
		return status, nil
	}

	start, err := readStatus()
	if err != nil {
		return err
	}
	readStorage := func(contract qcrypto.Address, slot [32]byte) ([]byte, error) {
		var response struct {
			Value *string `json:"value"`
		}
		path := "/contract/" + contract.String() + "/storage/" + hex.EncodeToString(slot[:])
		if err := getJSON(baseURL+path, &response); err != nil {
			return nil, err
		}
		if response.Value == nil {
			return nil, errors.New("RPC storage response is missing its value")
		}
		if *response.Value == "" {
			return nil, nil
		}
		return hex.DecodeString(*response.Value)
	}
	voters := make([]authPolicyVoterStatus, 0, len(start.VotingSet))
	seen := make(map[qcrypto.Address]bool, len(start.VotingSet))
	for _, voter := range start.VotingSet {
		address, err := qcrypto.AddressFromString(voter)
		if err != nil || address.IsZero() || seen[address] {
			return fmt.Errorf("invalid or repeated address %q in RPC voting set", voter)
		}
		seen[address] = true
		record, err := authpolicy.Load(readStorage, address)
		if err != nil {
			return fmt.Errorf("read policy for %s: %w", address, err)
		}
		result := authPolicyVoterStatus{Address: address.String(), Enrolled: record != nil}
		if record != nil {
			result.PolicyID, result.Epoch, result.SLHPubKey = record.PolicyID, record.Epoch, record.SLHKey
		}
		voters = append(voters, result)
	}

	end, err := readStatus()
	if err != nil {
		return err
	}
	if end.Height < start.Height || !slices.Equal(start.VotingSet, end.VotingSet) || !maps.Equal(start.Forks, end.Forks) {
		return errors.New("RPC height, voting set or fork schedule changed during the check; run it again")
	}
	report := struct {
		authPolicyNodeStatus
		FromHeight uint64                  `json:"from_height"`
		Voters     []authPolicyVoterStatus `json:"voters"`
	}{end, start.Height, voters}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(report)
}
