package types

import (
	"math/big"
	"testing"
)

func TestNewReceiptRequiresMonetaryFields(t *testing.T) {
	for _, tx := range []*Transaction{nil, {Fee: big.NewInt(0)}, {Amount: big.NewInt(0)}} {
		if receipt, err := NewReceipt(tx, 0, 1, [32]byte{}); receipt != nil || err == nil {
			t.Fatal("expected an error for an incomplete receipt input")
		}
	}
}
