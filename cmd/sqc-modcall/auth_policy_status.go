package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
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

type authPolicyReport struct {
	authPolicyNodeStatus
	FromHeight uint64                  `json:"from_height"`
	Voters     []authPolicyVoterStatus `json:"voters"`
}

type authPolicyEndpointReport struct {
	Node string `json:"node"`
	authPolicyReport
}

// An observation must come from the named endpoint. Following a redirect
// could count the same RPC twice in a multi-node check.
var authPolicyStatusClient = &http.Client{
	Timeout: httpClient.Timeout,
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func readAuthPolicyJSON(endpoint string, out any) error {
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := authPolicyStatusClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", endpoint, resp.Status)
	}
	// Status and individual policy records are small. Refuse oversized or
	// truncated replies instead of interpreting them as observations.
	const maxBody = 256 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return err
	}
	if len(body) > maxBody {
		return fmt.Errorf("GET %s: response exceeds %d bytes", endpoint, maxBody)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode %s: %w", endpoint, err)
	}
	return nil
}

func cmdAuthPolicyStatus(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("auth-policy-status", flag.ContinueOnError)
	var nodes []string
	fs.Func("node", "RPC base URL to check (repeatable)", func(value string) error {
		base, err := url.Parse(value)
		if err != nil || base.Hostname() == "" || (base.Scheme != "https" && base.Scheme != "http") ||
			base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" {
			return errors.New("expected an HTTP or HTTPS base URL without credentials, a query or a fragment")
		}
		baseURL := strings.TrimRight(base.String(), "/")
		if slices.Contains(nodes, baseURL) {
			return errors.New("RPC base URL was specified more than once")
		}
		nodes = append(nodes, baseURL)
		return nil
	})
	chainID := fs.String("chain-id", "", "expected chain ID")
	genesis := fs.String("genesis-hash", "", "expected block-0 hash as 64 hex characters")
	requireQuorum := fs.Bool("require-quorum", false, "require a valid head certificate meeting quorum")
	var requiredOperators []string
	fs.Func("require-enrolled", "require enrollment for a current voter (repeatable SQ address)", func(value string) error {
		address, err := qcrypto.AddressFromString(value)
		if err != nil || address.IsZero() {
			return errors.New("expected a nonzero SQ address")
		}
		canonical := address.String()
		if !slices.Contains(requiredOperators, canonical) {
			requiredOperators = append(requiredOperators, canonical)
		}
		return nil
	})
	var expectedHeight uint64
	fs.Func("expect-admission-height", "require this scheduled two-key admission height", func(value string) error {
		height, err := strconv.ParseUint(value, 10, 64)
		if err != nil || height == 0 {
			return errors.New("expected a positive block height")
		}
		expectedHeight = height
		return nil
	})
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if len(nodes) == 0 {
		return errors.New("specify at least one --node URL")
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
	var failures []error
	reports := make([]authPolicyEndpointReport, 0, len(nodes))
	for _, node := range nodes {
		report, err := collectAuthPolicyReport(node, *chainID, *genesis)
		if err != nil {
			return fmt.Errorf("%s: %w", node, err)
		}
		reports = append(reports, authPolicyEndpointReport{Node: node, authPolicyReport: report})
		if err := report.check(requiredOperators, expectedHeight, *requireQuorum); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", node, err))
		}
	}

	reference := reports[0]
	for _, report := range reports[1:] {
		if err := report.compare(reference.authPolicyReport); err != nil {
			failures = append(failures, fmt.Errorf("%s compared with %s: %w", report.Node, reference.Node, err))
		}
	}

	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	if len(reports) == 1 {
		if err := enc.Encode(reference.authPolicyReport); err != nil {
			return err
		}
	} else if err := enc.Encode(struct {
		Nodes []authPolicyEndpointReport `json:"nodes"`
	}{reports}); err != nil {
		return err
	}
	return errors.Join(failures...)
}

func collectAuthPolicyReport(baseURL, chainID, genesis string) (authPolicyReport, error) {
	readStatus := func() (authPolicyNodeStatus, error) {
		var status authPolicyNodeStatus
		if err := readAuthPolicyJSON(baseURL+"/status", &status); err != nil {
			return status, err
		}
		if status.ChainID != chainID || !strings.EqualFold(status.GenesisHash, genesis) {
			return status, fmt.Errorf("RPC chain identity mismatch: got %q at genesis %q", status.ChainID, status.GenesisHash)
		}
		if len(status.VotingSet) == 0 || status.ValidatorSetSize == nil || *status.ValidatorSetSize != len(status.VotingSet) {
			return status, errors.New("RPC status does not report a complete voting set")
		}
		return status, nil
	}

	start, err := readStatus()
	if err != nil {
		return authPolicyReport{}, err
	}
	readStorage := func(contract qcrypto.Address, slot [32]byte) ([]byte, error) {
		var response struct {
			Value *string `json:"value"`
		}
		path := "/contract/" + contract.String() + "/storage/" + hex.EncodeToString(slot[:])
		if err := readAuthPolicyJSON(baseURL+path, &response); err != nil {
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
			return authPolicyReport{}, fmt.Errorf("invalid or repeated address %q in RPC voting set", voter)
		}
		seen[address] = true
		record, err := authpolicy.Load(readStorage, address)
		if err != nil {
			return authPolicyReport{}, fmt.Errorf("read policy for %s: %w", address, err)
		}
		result := authPolicyVoterStatus{Address: address.String(), Enrolled: record != nil}
		if record != nil {
			primary, err := qcrypto.PublicKeyFromBytes(record.MLDSAKey)
			if err != nil || qcrypto.DeriveAddress(primary) != address {
				return authPolicyReport{}, fmt.Errorf("enrollment primary key does not match voter %s", address)
			}
			result.PolicyID, result.Epoch, result.SLHPubKey = record.PolicyID, record.Epoch, record.SLHKey
		}
		voters = append(voters, result)
	}

	end, err := readStatus()
	if err != nil {
		return authPolicyReport{}, err
	}
	if end.Height < start.Height || !slices.Equal(start.VotingSet, end.VotingSet) || !maps.Equal(start.Forks, end.Forks) {
		return authPolicyReport{}, errors.New("RPC height, voting set or fork schedule changed during the check; run it again")
	}
	return authPolicyReport{authPolicyNodeStatus: end, FromHeight: start.Height, Voters: voters}, nil
}

func (report authPolicyReport) check(requiredOperators []string, expectedHeight uint64, requireQuorum bool) error {
	var failures []error
	for _, required := range requiredOperators {
		i := slices.IndexFunc(report.Voters, func(v authPolicyVoterStatus) bool { return v.Address == required })
		switch {
		case i < 0:
			failures = append(failures, fmt.Errorf("%s is outside the current voting set", required))
		case !report.Voters[i].Enrolled:
			failures = append(failures, fmt.Errorf("%s has no enrolled policy", required))
		}
	}
	if expectedHeight != 0 {
		switch actual := report.Forks[forks.AuthPolicyAdmissionV1]; {
		case actual == 0:
			failures = append(failures, fmt.Errorf("%s is unscheduled, expected height %d", forks.AuthPolicyAdmissionV1, expectedHeight))
		case actual != expectedHeight:
			failures = append(failures, fmt.Errorf("%s is scheduled at %d, expected %d", forks.AuthPolicyAdmissionV1, actual, expectedHeight))
		}
	}
	if requireQuorum && (!report.HeadQCValid || report.HeadQuorum < 1 || report.HeadQCVotes < report.HeadQuorum) {
		failures = append(failures, fmt.Errorf("head certificate at height %d does not establish quorum (valid=%t, votes=%d, required=%d)",
			report.Height, report.HeadQCValid, report.HeadQCVotes, report.HeadQuorum))
	}
	return errors.Join(failures...)
}

func (report authPolicyReport) compare(reference authPolicyReport) error {
	var differences []error
	if !maps.Equal(report.Forks, reference.Forks) {
		differences = append(differences, errors.New("fork schedules differ"))
	}
	if !slices.Equal(report.VotingSet, reference.VotingSet) {
		differences = append(differences, errors.New("voting sets differ"))
	} else {
		for i, voter := range report.Voters {
			other := reference.Voters[i]
			if voter.Enrolled != other.Enrolled || voter.PolicyID != other.PolicyID || voter.Epoch != other.Epoch ||
				!bytes.Equal(voter.SLHPubKey, other.SLHPubKey) {
				differences = append(differences, fmt.Errorf("enrollment records differ for %s", voter.Address))
			}
		}
	}
	return errors.Join(differences...)
}
