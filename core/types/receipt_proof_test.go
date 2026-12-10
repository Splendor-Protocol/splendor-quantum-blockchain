package types

import "testing"

func TestReceiptProofsCoverOddTreesAndExactHeader(t *testing.T) {
	for _, count := range []int{1, 2, 3, 5, 8, 11} {
		var receipts []*Receipt
		for i := range count {
			receipts = append(receipts, &Receipt{TxHash: [32]byte{byte(i + 1)}, BlockHeight: 8, TxIndex: uint32(i), Status: TxStatusSuccess})
		}
		root, err := ReceiptRoot(receipts)
		if err != nil {
			t.Fatal(err)
		}
		header := BlockHeader{Height: 8, TxCount: uint32(count), ReceiptRoot: root}
		for i := range count {
			proof, err := NewReceiptProof(receipts, uint32(i))
			if err != nil || proof.Verify(header) != nil {
				t.Fatalf("count %d index %d: %v", count, i, err)
			}
			old := header
			old.ReceiptRoot = [32]byte{}
			if proof.Verify(old) != ErrNoReceiptCommitment {
				t.Fatal("accepted uncommitted outcome")
			}
			proof.Siblings = append(proof.Siblings, [32]byte{42})
			if proof.Verify(header) == nil {
				t.Fatal("accepted trailing sibling")
			}
			if len(proof.Siblings) > 1 {
				proof.Siblings = proof.Siblings[:len(proof.Siblings)-2]
				if proof.Verify(header) == nil {
					t.Fatal("accepted truncated proof")
				}
			}
		}
	}
}
