package types

import (
	"encoding/binary"
	"errors"
	"fmt"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
)

var ErrNoReceiptCommitment = errors.New("block predates receipt commitments")
var ErrReceiptIndex = errors.New("receipt index is outside this block")

// ReceiptOutcome is the consensus projection. Amount and fee are already bound by
// TxHash. Error text and API display fields are deliberately outside the commitment.
type ReceiptOutcome struct {
	TxHash          [32]byte         `json:"tx_hash"`
	Index           uint32           `json:"tx_index"`
	Height          uint64           `json:"block_height"`
	Status          TxStatus         `json:"status"`
	GasUsed         uint64           `json:"gas_used"`
	ContractAddress *qcrypto.Address `json:"contract_address,omitempty"`
	Logs            []ReceiptEvent   `json:"logs"`
}

type ReceiptEvent struct {
	Address qcrypto.Address `json:"address"`
	Topics  [][32]byte      `json:"topics"`
	Data    []byte          `json:"data"`
}

func outcome(r *Receipt) (ReceiptOutcome, error) {
	if r == nil {
		return ReceiptOutcome{}, errors.New("missing receipt")
	}
	o := ReceiptOutcome{TxHash: r.TxHash, Index: r.TxIndex, Height: r.BlockHeight, Status: r.Status, GasUsed: r.GasUsed, ContractAddress: r.ContractAddress}
	for _, l := range r.Logs {
		if l == nil {
			return ReceiptOutcome{}, errors.New("missing receipt log")
		}
		o.Logs = append(o.Logs, ReceiptEvent{Address: l.Address, Topics: l.Topics, Data: l.Data})
	}
	return o, nil
}

func (o ReceiptOutcome) digest() [32]byte {
	b := append([]byte("SQC-RECEIPT-v1\x00"), o.TxHash[:]...)
	b = binary.BigEndian.AppendUint32(b, o.Index)
	b = binary.BigEndian.AppendUint64(b, o.Height)
	b = append(b, byte(o.Status))
	b = binary.BigEndian.AppendUint64(b, o.GasUsed)
	if o.ContractAddress == nil {
		b = append(b, 0)
	} else {
		b = append(b, 1)
		b = append(b, o.ContractAddress[:]...)
	}
	b = binary.BigEndian.AppendUint64(b, uint64(len(o.Logs)))
	for _, l := range o.Logs {
		b = append(b, l.Address[:]...)
		b = binary.BigEndian.AppendUint64(b, uint64(len(l.Topics)))
		for _, t := range l.Topics {
			b = append(b, t[:]...)
		}
		b = binary.BigEndian.AppendUint64(b, uint64(len(l.Data)))
		b = append(b, l.Data...)
	}
	return qcrypto.Hash32(b)
}

func receiptParent(left, right [32]byte) [32]byte {
	var pair [65]byte
	pair[0] = 1
	copy(pair[1:33], left[:])
	copy(pair[33:], right[:])
	return qcrypto.Hash32(pair[:])
}

type ReceiptProof struct {
	Outcome  ReceiptOutcome `json:"outcome"`
	Siblings [][32]byte     `json:"siblings"`
}

func receiptTree(receipts []*Receipt, index int) ([32]byte, *ReceiptProof, error) {
	if len(receipts) == 0 {
		return qcrypto.Hash32([]byte("SQC-RECEIPT-v1/empty")), nil, nil
	}
	level := make([][32]byte, len(receipts))
	var proof *ReceiptProof
	for i, r := range receipts {
		o, err := outcome(r)
		if err != nil {
			return [32]byte{}, nil, err
		}
		if uint64(o.Index) != uint64(i) {
			return [32]byte{}, nil, errors.New("receipts out of order")
		}
		level[i] = o.digest()
		if i == index {
			proof = &ReceiptProof{Outcome: o}
		}
	}
	for len(level) > 1 {
		if proof != nil && index^1 < len(level) {
			proof.Siblings = append(proof.Siblings, level[index^1])
		}
		for i := 0; i < len(level); i += 2 {
			if i+1 < len(level) {
				level[i/2] = receiptParent(level[i], level[i+1])
			} else {
				level[i/2] = level[i]
			}
		}
		level = level[:(len(level)+1)/2]
		index /= 2
	}
	return level[0], proof, nil
}

func ReceiptRoot(receipts []*Receipt) ([32]byte, error) {
	root, _, err := receiptTree(receipts, -1)
	return root, err
}

func NewReceiptProof(receipts []*Receipt, index uint32) (*ReceiptProof, error) {
	if uint64(index) >= uint64(len(receipts)) {
		return nil, ErrReceiptIndex
	}
	_, p, err := receiptTree(receipts, int(index))
	return p, err
}

// Verify binds the exact outcome, including every event, to a separately authenticated header.
func (p *ReceiptProof) Verify(header BlockHeader) error {
	if header.ReceiptRoot == ([32]byte{}) {
		return ErrNoReceiptCommitment
	}
	if p == nil || p.Outcome.Height != header.Height || p.Outcome.Index >= header.TxCount {
		return ErrReceiptIndex
	}
	hash := p.Outcome.digest()
	n, i := uint64(header.TxCount), uint64(p.Outcome.Index)
	steps := 0
	for n > 1 {
		if i^1 < n {
			if steps >= len(p.Siblings) {
				return errors.New("missing receipt sibling")
			}
			sibling := p.Siblings[steps]
			steps++
			if i%2 == 0 {
				hash = receiptParent(hash, sibling)
			} else {
				hash = receiptParent(sibling, hash)
			}
		}
		i /= 2
		n = (n + 1) / 2
	}
	if steps != len(p.Siblings) || hash != header.ReceiptRoot {
		return fmt.Errorf("receipt proof does not match header at %d", header.Height)
	}
	return nil
}
