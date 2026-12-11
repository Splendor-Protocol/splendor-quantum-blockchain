// Package authority holds validator authority amendments: compiled-in,
// network-specific records that move a running chain from the key that sealed
// its block 0 to a replacement validator set at a pinned checkpoint height H.
//
// The genesis document, block 0 and every block up to and including H stay
// exactly as they are; nothing in the chain's history is rewritten. The
// amendment only changes who may seal, vote for and certify the blocks above H:
//
//   - heights 1..H follow the chain's historical rules, and the node must hold
//     exactly the pinned block hash and state root at H;
//   - from H+1 only the replacement set may propose, vote, certify or be
//     selected as producer, block H+1 must name the pinned block H as its
//     parent, and every block needs a quorum certificate even when the set
//     has a single member;
//   - the original genesis validator is excluded for good, whatever the
//     on-chain registry says.
//
// An amendment is selected by the chain's identity (its genesis hash, or the
// original genesis validator key while the genesis hash is not yet known).
// A matching record with a missing or inconsistent value is a reason to refuse
// to start, never a reason to fall back to the historical rules.
package authority

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
)

// MaxValidators bounds the replacement set a record may name.
const MaxValidators = 64

// Spec is the source form of an amendment, as it is written in the compiled
// registry and in lab profiles: hex strings and an SQ: address, so a reviewer
// can compare each value with the chain it was read from.
type Spec struct {
	// Network is a short name for logs and for the operator assertion flag.
	Network string `json:"network"`
	// ChainID is the chain id the network's genesis document names.
	ChainID string `json:"chain_id"`
	// GenesisHash is the hash of block 0, as /status reports genesis_hash.
	GenesisHash string `json:"genesis_hash"`
	// GenesisValidator is the SQ: address of the key that sealed block 0, the
	// key this amendment retires.
	GenesisValidator string `json:"genesis_validator"`
	// Height is H, the last block sealed under the historical rules.
	Height uint64 `json:"height"`
	// BlockHash and StateRoot are block H's hash and the state root it commits.
	BlockHash string `json:"block_hash"`
	StateRoot string `json:"state_root"`
	// VotesHash commits to block H's certificate (types.ComputeQCRoot of its
	// votes, the votes_hash export-checkpoint prints). The block hash does not
	// cover the certificate, so a snapshot head at H is checked against it.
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

	members []Member
	byAddr  map[qcrypto.Address][]byte
}

// ErrIncomplete marks a record with a missing or placeholder value.
var ErrIncomplete = errors.New("authority amendment is incomplete")

// Parse validates a Spec and returns the amendment it describes.
func Parse(s Spec) (*Amendment, error) {
	name := s.Network
	if strings.TrimSpace(name) == "" {
		name = "(unnamed)"
	}
	fail := func(format string, args ...any) error {
		return fmt.Errorf("authority amendment %s: %s", name, fmt.Sprintf(format, args...))
	}
	missing := func(field string) error {
		return fmt.Errorf("authority amendment %s: %w: no value for %s", name, ErrIncomplete, field)
	}
	if strings.TrimSpace(s.Network) == "" {
		return nil, missing("network")
	}
	if strings.TrimSpace(s.ChainID) == "" {
		return nil, missing("chain_id")
	}
	a := &Amendment{Network: s.Network, ChainID: s.ChainID, Height: s.Height}
	var err error
	if a.GenesisHash, err = parseHash32("genesis_hash", s.GenesisHash); err != nil {
		return nil, wrapField(name, err)
	}
	if a.GenesisValidator, err = parseAddress("genesis_validator", s.GenesisValidator); err != nil {
		return nil, wrapField(name, err)
	}
	if s.Height == 0 {
		return nil, missing("height")
	}
	if a.BlockHash, err = parseHash32("block_hash", s.BlockHash); err != nil {
		return nil, wrapField(name, err)
	}
	if a.StateRoot, err = parseHash32("state_root", s.StateRoot); err != nil {
		return nil, wrapField(name, err)
	}
	if a.VotesHash, err = parseHash32("votes_hash", s.VotesHash); err != nil {
		return nil, wrapField(name, err)
	}
	if a.BlockHash == a.GenesisHash {
		return nil, fail("block_hash at height %d equals the genesis hash", s.Height)
	}
	if len(s.Validators) == 0 {
		return nil, missing("validators")
	}
	if len(s.Validators) > MaxValidators {
		return nil, fail("names %d validators, at most %d are allowed", len(s.Validators), MaxValidators)
	}
	a.byAddr = make(map[qcrypto.Address][]byte, len(s.Validators))
	for i, v := range s.Validators {
		if isPlaceholder(v) {
			return nil, missing(fmt.Sprintf("validators[%d]", i))
		}
		raw, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(v), "0x"))
		if err != nil {
			return nil, fail("validators[%d] is not hex: %v", i, err)
		}
		pub, err := qcrypto.PublicKeyFromBytes(raw)
		if err != nil {
			return nil, fail("validators[%d] is not an ML-DSA-65 public key: %v", i, err)
		}
		addr := qcrypto.DeriveAddress(pub)
		if addr == a.GenesisValidator {
			return nil, fail("validators[%d] is the genesis validator %s it retires", i, addr)
		}
		if _, dup := a.byAddr[addr]; dup {
			return nil, fail("validators[%d] repeats %s", i, addr)
		}
		key := append([]byte(nil), raw...)
		a.byAddr[addr] = key
		a.members = append(a.members, Member{Address: addr, PublicKey: key})
	}
	return a, nil
}

func wrapField(network string, err error) error {
	return fmt.Errorf("authority amendment %s: %w", network, err)
}

func isPlaceholder(v string) bool {
	v = strings.TrimSpace(v)
	return v == "" || strings.Contains(strings.ToUpper(v), "REPLACE")
}

func parseHash32(field, v string) ([32]byte, error) {
	var out [32]byte
	if isPlaceholder(v) {
		return out, fmt.Errorf("%w: no value for %s", ErrIncomplete, field)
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
		return qcrypto.Address{}, fmt.Errorf("%w: no value for %s", ErrIncomplete, field)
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
	key, ok := a.byAddr[addr]
	if !ok {
		return nil
	}
	return append([]byte(nil), key...)
}

// Keys returns the replacement set as an address to key map (a fresh copy).
func (a *Amendment) Keys() map[qcrypto.Address][]byte {
	out := make(map[qcrypto.Address][]byte, len(a.byAddr))
	for addr, key := range a.byAddr {
		out[addr] = append([]byte(nil), key...)
	}
	return out
}

// Retired reports whether addr is the key the amendment retires.
func (a *Amendment) Retired(addr qcrypto.Address) bool {
	return a != nil && addr == a.GenesisValidator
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
}

// Resolve selects the amendment for id among specs.
//
// A record matches on the genesis hash when the node knows it, and otherwise
// on the genesis validator key. No match returns nil and no error: the chain
// keeps its historical rules. A match whose values are missing or
// inconsistent, a match on the genesis hash whose genesis validator differs
// from a configured trusted key, a chain id that differs from the node's, or
// more than one match all return an error, and the node must not start.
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
	keyIs := func(v qcrypto.Address) bool {
		for _, k := range keys {
			if k == v {
				return true
			}
		}
		return false
	}
	var match *Spec
	for i := range specs {
		s := &specs[i]
		g, gErr := parseHash32("genesis_hash", s.GenesisHash)
		v, vErr := parseAddress("genesis_validator", s.GenesisValidator)
		if gErr != nil || vErr != nil {
			// A record that cannot even say which chain it is for would
			// silently never match. Refuse instead.
			return nil, fmt.Errorf("authority amendment %q: unreadable chain identity: %v",
				s.Network, errors.Join(gErr, vErr))
		}
		var hit bool
		if id.GenesisHash != nil {
			hit = *id.GenesisHash == g
			if hit && explicit != nil && *explicit != v {
				return nil, fmt.Errorf("authority amendment %s: this chain's genesis validator is %s, "+
					"but the configured trusted key derives to %s", s.Network, v, *explicit)
			}
			// The key this record retires vouches for this node's chain, but
			// the database holds another genesis. Without a pin naming that
			// other chain on purpose, running it under the historical rules
			// would trust the retired key again.
			if !hit && !id.GenesisHashPinned && keyIs(v) {
				return nil, fmt.Errorf("authority amendment %s: this node's genesis %x is not the %s chain's %x, "+
					"yet its genesis validator is the key that amendment retires; pin --genesis-hash to run a separate chain",
					s.Network, id.GenesisHash[:8], s.Network, g[:8])
			}
		} else {
			hit = keyIs(v)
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

// Fingerprint commits to every value of the record. A durable note that
// blocks were verified under an amendment is bound to it, so a different
// record never inherits it.
func (a *Amendment) Fingerprint() [32]byte {
	var buf bytes.Buffer
	write := func(b []byte) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(b)))
		buf.Write(n[:])
		buf.Write(b)
	}
	write([]byte("SPLENDOR-AUTHORITY-AMENDMENT-v1"))
	write([]byte(a.Network))
	write([]byte(a.ChainID))
	write(a.GenesisHash[:])
	write(a.GenesisValidator[:])
	var h [8]byte
	binary.BigEndian.PutUint64(h[:], a.Height)
	write(h[:])
	write(a.BlockHash[:])
	write(a.StateRoot[:])
	write(a.VotesHash[:])
	for _, m := range a.members {
		write(m.PublicKey)
	}
	return qcrypto.Hash32(buf.Bytes())
}

// Equal reports whether two amendments carry the same values.
func (a *Amendment) Equal(b *Amendment) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Network != b.Network || a.ChainID != b.ChainID || a.GenesisHash != b.GenesisHash ||
		a.GenesisValidator != b.GenesisValidator || a.Height != b.Height || a.BlockHash != b.BlockHash ||
		a.StateRoot != b.StateRoot || a.VotesHash != b.VotesHash || len(a.members) != len(b.members) {
		return false
	}
	for i := range a.members {
		if a.members[i].Address != b.members[i].Address || !bytes.Equal(a.members[i].PublicKey, b.members[i].PublicKey) {
			return false
		}
	}
	return true
}

// String is a one-line summary for logs. It names no key material.
func (a *Amendment) String() string {
	if a == nil {
		return "none"
	}
	return fmt.Sprintf("%s chain=%s genesis=%x height=%d block=%x root=%x validators=%d",
		a.Network, a.ChainID, a.GenesisHash[:8], a.Height, a.BlockHash[:8], a.StateRoot[:8], len(a.members))
}
