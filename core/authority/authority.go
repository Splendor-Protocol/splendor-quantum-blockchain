// Package authority holds validator authority amendments: compiled-in records
// that move a running chain from the key that sealed its block 0 to a
// replacement set at a pinned checkpoint height H. Up to H the historical rules
// apply and block H must be the pinned block; above H only the replacement set
// seals and certifies. A matching record with a bad value stops the node.
package authority

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
)

// MaxValidators bounds the replacement set a record may name.
const MaxValidators = 64

// Spec is the source form of an amendment: hex strings and an SQ: address, so
// a reviewer can compare each value with the chain it was read from.
type Spec struct {
	// Network is a short name for logs and for --authority-network.
	Network string `json:"network"`
	// ChainID is the chain id the network's genesis document names.
	ChainID string `json:"chain_id"`
	// GenesisHash is the hash of block 0, as /status reports genesis_hash.
	GenesisHash string `json:"genesis_hash"`
	// GenesisValidator is the SQ: address of the key that sealed block 0, which
	// this amendment retires.
	GenesisValidator string `json:"genesis_validator"`
	// Height is H, the last block sealed under the historical rules.
	Height uint64 `json:"height"`
	// BlockHash and StateRoot are block H's hash and the state root it commits.
	BlockHash string `json:"block_hash"`
	StateRoot string `json:"state_root"`
	// VotesHash commits to block H's certificate, which the block hash does not
	// cover: types.ComputeQCRoot of its votes, as export-checkpoint prints it.
	VotesHash string `json:"votes_hash"`
	// Validators are the replacement ML-DSA-65 public keys, hex encoded.
	Validators []string `json:"validators"`
}

// Member is one validator of the replacement set.
type Member struct {
	Address   qcrypto.Address
	PublicKey []byte
}

// Amendment is a parsed and validated Spec. Its fields are never changed
// after Parse returns, so it may be shared between goroutines.
type Amendment struct {
	Network          string
	ChainID          string
	GenesisHash      [32]byte
	GenesisValidator qcrypto.Address
	Height           uint64
	BlockHash        [32]byte
	StateRoot        [32]byte
	VotesHash        [32]byte

	members     []Member
	byAddr      map[qcrypto.Address][]byte
	fingerprint [32]byte
}

// ErrIncomplete marks a record with a missing or placeholder value.
var ErrIncomplete = errors.New("authority amendment is incomplete")

func missing(field string) error { return fmt.Errorf("%w: no value for %s", ErrIncomplete, field) }

// Parse validates a Spec and returns the amendment it describes.
func Parse(s Spec) (*Amendment, error) {
	a, err := parse(s)
	if err != nil {
		return nil, fmt.Errorf("authority amendment %q: %w", s.Network, err)
	}
	return a, nil
}

func parse(s Spec) (*Amendment, error) {
	if strings.TrimSpace(s.Network) == "" {
		return nil, missing("network")
	}
	if strings.TrimSpace(s.ChainID) == "" {
		return nil, missing("chain_id")
	}
	if s.Height == 0 {
		return nil, missing("height")
	}
	a := &Amendment{Network: s.Network, ChainID: s.ChainID, Height: s.Height}
	var err error
	if a.GenesisValidator, err = parseAddress("genesis_validator", s.GenesisValidator); err != nil {
		return nil, err
	}
	for _, f := range []struct {
		name, value string
		out         *[32]byte
	}{
		{"genesis_hash", s.GenesisHash, &a.GenesisHash}, {"block_hash", s.BlockHash, &a.BlockHash},
		{"state_root", s.StateRoot, &a.StateRoot}, {"votes_hash", s.VotesHash, &a.VotesHash},
	} {
		if *f.out, err = parseHash32(f.name, f.value); err != nil {
			return nil, err
		}
	}
	if a.BlockHash == a.GenesisHash {
		return nil, fmt.Errorf("block_hash at height %d equals the genesis hash", s.Height)
	}
	if len(s.Validators) == 0 {
		return nil, missing("validators")
	}
	if len(s.Validators) > MaxValidators {
		return nil, fmt.Errorf("names %d validators, at most %d are allowed", len(s.Validators), MaxValidators)
	}
	a.byAddr = make(map[qcrypto.Address][]byte, len(s.Validators))
	for i, v := range s.Validators {
		if isPlaceholder(v) {
			return nil, missing(fmt.Sprintf("validators[%d]", i))
		}
		raw, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(v), "0x"))
		if err != nil {
			return nil, fmt.Errorf("validators[%d] is not hex: %w", i, err)
		}
		pub, err := qcrypto.PublicKeyFromBytes(raw)
		if err != nil {
			return nil, fmt.Errorf("validators[%d] is not an ML-DSA-65 public key: %w", i, err)
		}
		addr := qcrypto.DeriveAddress(pub)
		if addr == a.GenesisValidator {
			return nil, fmt.Errorf("validators[%d] is the genesis validator %s it retires", i, addr)
		}
		if _, dup := a.byAddr[addr]; dup {
			return nil, fmt.Errorf("validators[%d] repeats %s", i, addr)
		}
		a.byAddr[addr] = raw
		a.members = append(a.members, Member{Address: addr, PublicKey: raw})
	}
	record, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	a.fingerprint = qcrypto.Hash32(record)
	return a, nil
}

func isPlaceholder(v string) bool {
	v = strings.TrimSpace(v)
	return v == "" || strings.Contains(strings.ToUpper(v), "REPLACE")
}

func parseHash32(field, v string) ([32]byte, error) {
	var out [32]byte
	if isPlaceholder(v) {
		return out, missing(field)
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(v), "0x"))
	if err != nil {
		return out, fmt.Errorf("%s is not hex: %w", field, err)
	}
	if len(raw) != len(out) {
		return out, fmt.Errorf("%s is %d bytes, want %d", field, len(raw), len(out))
	}
	copy(out[:], raw)
	if out == ([32]byte{}) {
		return out, fmt.Errorf("%w: %s is all zero", ErrIncomplete, field)
	}
	return out, nil
}

func parseAddress(field, v string) (qcrypto.Address, error) {
	if isPlaceholder(v) {
		return qcrypto.Address{}, missing(field)
	}
	addr, err := qcrypto.AddressFromString(strings.TrimSpace(v))
	if err != nil {
		return qcrypto.Address{}, fmt.Errorf("%s: %w", field, err)
	}
	if addr.IsZero() {
		return qcrypto.Address{}, fmt.Errorf("%w: %s is the zero address", ErrIncomplete, field)
	}
	return addr, nil
}

// Governs reports whether the amendment decides who may seal height: every
// height above H.
func (a *Amendment) Governs(height uint64) bool {
	return a != nil && height > a.Height
}

// Members returns a copy of the replacement set, in the order the record
// lists it. Leader rotation follows this order.
func (a *Amendment) Members() []Member {
	out := make([]Member, len(a.members))
	for i, m := range a.members {
		out[i] = Member{Address: m.Address, PublicKey: append([]byte(nil), m.PublicKey...)}
	}
	return out
}

// Size is the number of replacement validators.
func (a *Amendment) Size() int { return len(a.members) }

// Quorum is the certificate size the replacement set requires: floor(2n/3)+1.
func (a *Amendment) Quorum() int { return (len(a.members)*2)/3 + 1 }

// Key returns addr's public key when addr is in the replacement set.
func (a *Amendment) Key(addr qcrypto.Address) []byte {
	return append([]byte(nil), a.byAddr[addr]...)
}

// Keys returns the replacement set as an address to key map (a fresh copy).
func (a *Amendment) Keys() map[qcrypto.Address][]byte {
	out := make(map[qcrypto.Address][]byte, len(a.byAddr))
	for addr, key := range a.byAddr {
		out[addr] = append([]byte(nil), key...)
	}
	return out
}

// Identity is what a node knows about the chain it runs on when it selects an
// amendment.
type Identity struct {
	ChainID string
	// GenesisHash is nil while the node has neither block 0 nor a
	// --genesis-hash pin. GenesisHashPinned says it came from the operator
	// (--genesis-hash) rather than from the database.
	GenesisHash       *[32]byte
	GenesisHashPinned bool
	// GenesisValidatorKey is the trusted genesis validator key the operator
	// configured (--validator-pubkey-hex). A record it contradicts is refused.
	GenesisValidatorKey []byte
	// CandidateKeys are other keys this node treats as the genesis validator
	// (a validator's own wallet when no trusted key is configured, the key a
	// genesis document names). They select a record while the genesis hash is
	// unknown, and refuse a database whose genesis is not that record's.
	CandidateKeys [][]byte
	// StoredBlock returns the hash of the block this node stores at a height.
	// While the genesis hash is unknown (a node that joined from a snapshot
	// and restarted without pins), a stored block equal to a record's pinned
	// checkpoint selects that record: its hash commits to the whole history.
	StoredBlock func(height uint64) ([32]byte, bool)
}

// Resolve selects the amendment for id among specs. A record matches on the
// genesis hash when the node knows it, and otherwise on the genesis validator
// key or the stored checkpoint. No match returns nil and no error: the chain
// keeps its historical rules. An incomplete match, one that contradicts the
// trusted key or the chain id, or more than one match returns an error, and the
// node must not start.
func Resolve(id Identity, specs []Spec) (*Amendment, error) {
	var explicit *qcrypto.Address
	var keys []qcrypto.Address
	if len(id.GenesisValidatorKey) > 0 {
		addr, err := addressOfKey(id.GenesisValidatorKey)
		if err != nil {
			return nil, fmt.Errorf("authority: trusted genesis validator key: %w", err)
		}
		explicit = &addr
		keys = append(keys, addr)
	}
	for _, k := range id.CandidateKeys {
		if addr, err := addressOfKey(k); err == nil {
			keys = append(keys, addr)
		}
	}
	var match *Spec
	for i := range specs {
		s := &specs[i]
		g, gErr := parseHash32("genesis_hash", s.GenesisHash)
		v, vErr := parseAddress("genesis_validator", s.GenesisValidator)
		if gErr != nil || vErr != nil {
			// It would silently never match. Refuse instead.
			return nil, fmt.Errorf("authority amendment %q: unreadable chain identity: %v",
				s.Network, errors.Join(gErr, vErr))
		}
		var hit bool
		if id.GenesisHash != nil {
			hit = *id.GenesisHash == g
			// This node trusts the key the record retires, on another genesis.
			// Unless a pin names that other chain on purpose, the historical
			// rules would trust the retired key again.
			if !hit && !id.GenesisHashPinned && slices.Contains(keys, v) {
				return nil, fmt.Errorf("authority amendment %s: this node's genesis %x is not the %s chain's %x, "+
					"yet its genesis validator is the key that amendment retires; pin --genesis-hash to run a separate chain",
					s.Network, id.GenesisHash[:8], s.Network, g[:8])
			}
		} else {
			hit = slices.Contains(keys, v)
			if !hit && id.StoredBlock != nil {
				if pin, err := parseHash32("block_hash", s.BlockHash); err == nil && s.Height > 0 {
					stored, ok := id.StoredBlock(s.Height)
					hit = ok && stored == pin
				}
			}
		}
		if !hit {
			continue
		}
		if match != nil {
			return nil, fmt.Errorf("authority: amendments %q and %q both match this chain", match.Network, s.Network)
		}
		match = s
	}
	if match == nil {
		return nil, nil
	}
	a, err := Parse(*match)
	if err != nil {
		return nil, err
	}
	if explicit != nil && *explicit != a.GenesisValidator {
		return nil, fmt.Errorf("authority amendment %s: this chain's genesis validator is %s, "+
			"but the configured trusted key derives to %s", a.Network, a.GenesisValidator, *explicit)
	}
	if id.ChainID != "" && a.ChainID != id.ChainID {
		return nil, fmt.Errorf("authority amendment %s is for chain %q, this node is on %q",
			a.Network, a.ChainID, id.ChainID)
	}
	return a, nil
}

func addressOfKey(key []byte) (qcrypto.Address, error) {
	pub, err := qcrypto.PublicKeyFromBytes(key)
	if err != nil {
		return qcrypto.Address{}, err
	}
	return qcrypto.DeriveAddress(pub), nil
}

// Fingerprint commits to every value of the record. The durable note that
// blocks were verified under an amendment is bound to it, so a different
// record never inherits it.
func (a *Amendment) Fingerprint() [32]byte { return a.fingerprint }
