package vm

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
)

func TestListActiveEmptyIndexIsNotAnError(t *testing.T) {
	sdb := newTestState(t)
	reg := NewStakingContract(sdb, DeployStaking(nil))
	active, err := reg.ListActive()
	if err != nil {
		t.Fatalf("empty index: %v", err)
	}
	if len(active) != 0 {
		t.Fatalf("empty index listed %d validators", len(active))
	}
}

func TestListActiveStorageErrorIsNotEmptySet(t *testing.T) {
	sdb := newTestState(t)
	reg := NewStakingContract(sdb, DeployStaking(nil))
	sdb.FailNextStorageRead(errors.New("injected registry read"))
	active, err := reg.ListActive()
	if err == nil || !strings.Contains(err.Error(), "injected registry read") {
		t.Fatalf("want a storage error, got active=%v err=%v", active, err)
	}
}

func TestGetValidatorStorageErrorIsNotAbsent(t *testing.T) {
	sdb := newTestState(t)
	reg := NewStakingContract(sdb, DeployStaking(nil))
	sdb.FailNextStorageRead(errors.New("injected record read"))
	rec, err := reg.GetValidator(qcrypto.Address{})
	if rec != nil || err == nil || !strings.Contains(err.Error(), "injected record read") {
		t.Fatalf("want a storage error, got rec=%v err=%v", rec, err)
	}
}

func TestListActiveCorruptIndexIsError(t *testing.T) {
	sdb := newTestState(t)
	reg := NewStakingContract(sdb, DeployStaking(nil))
	if err := sdb.SetStorageValue(DeployStaking(nil), slotStakingIndex, []byte("not-json")); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.ListActive(); err == nil {
		t.Fatal("corrupt index was treated as an empty set")
	}
}

func TestStakingIndexUpdatesRejectMalformedIndex(t *testing.T) {
	sdb := newTestState(t)
	contract := DeployStaking(nil)
	reg := NewStakingContract(sdb, contract)
	const malformed = "not-json"
	if err := sdb.SetStorageValue(contract, slotStakingIndex, []byte(malformed)); err != nil {
		t.Fatal(err)
	}
	account := qcrypto.Address{1}
	for _, update := range []func(qcrypto.Address) error{reg.addIndex, reg.removeIndex} {
		if err := update(account); err == nil || !strings.Contains(err.Error(), "decode index") {
			t.Fatalf("index update returned %v, want a decode error", err)
		}
	}
	index, err := sdb.GetStorageValue(contract, slotStakingIndex)
	if err != nil || string(index) != malformed {
		t.Fatalf("malformed index was overwritten: %q, %v", index, err)
	}
}

func TestStakingCountersReportStorageErrors(t *testing.T) {
	sdb := newTestState(t)
	reg := NewStakingContract(sdb, DeployStaking(nil))
	readErr := errors.New("injected counter read")
	sdb.FailNextStorageRead(readErr)
	if _, err := reg.TotalStaked(); !errors.Is(err, readErr) {
		t.Fatalf("TotalStaked returned %v, want storage error", err)
	}
	sdb.FailNextStorageRead(readErr)
	if _, err := reg.ValidatorCount(); !errors.Is(err, readErr) {
		t.Fatalf("ValidatorCount returned %v, want storage error", err)
	}
}

func TestListActiveMissingRecordIsError(t *testing.T) {
	sdb := newTestState(t)
	reg := NewStakingContract(sdb, DeployStaking(nil))
	var missing qcrypto.Address
	missing[0] = 0x11
	raw, err := json.Marshal([]qcrypto.Address{missing})
	if err != nil {
		t.Fatal(err)
	}
	if err := sdb.SetStorageValue(DeployStaking(nil), slotStakingIndex, raw); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.ListActive(); err == nil {
		t.Fatal("an index entry without a record was skipped instead of failing closed")
	}
}

func TestCommittedViewIgnoresPendingRegister(t *testing.T) {
	sdb := newTestState(t)
	v, pk := fundedValidator(t, sdb)
	if _, err := sdb.Commit(); err != nil {
		t.Fatal(err)
	}
	reg := NewStakingContract(sdb, DeployStaking(nil))
	if err := reg.Register(v, pk, 1); err != nil {
		t.Fatal(err)
	}
	pending, err := reg.ListActive()
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending ListActive = %d err=%v, want 1", len(pending), err)
	}
	committedView := reg.CommittedView()
	committed, err := committedView.ListActive()
	if err != nil {
		t.Fatal(err)
	}
	if len(committed) != 0 {
		t.Fatalf("committed view saw a pending registration: %+v", committed)
	}
	if count, err := committedView.ValidatorCount(); err != nil || count != 0 {
		t.Fatalf("committed validator count = %d, %v, want zero", count, err)
	}
	if total, err := committedView.TotalStaked(); err != nil || total.Sign() != 0 {
		t.Fatalf("committed amount staked = %v, %v, want zero", total, err)
	}
	if err := reg.Approve(v, qcrypto.Address{1}); err != nil {
		t.Fatal(err)
	}
	if approved, err := committedView.IsApproved(qcrypto.Address{1}); err != nil || approved {
		t.Fatalf("committed view saw a pending approval: %t, %v", approved, err)
	}
}

func TestCommittedStorageReadSkipsOverlay(t *testing.T) {
	sdb := newTestState(t)
	slot := slotStakingIndex
	addr := DeployStaking(nil)
	if err := sdb.SetStorageValue(addr, slot, []byte("pending")); err != nil {
		t.Fatal(err)
	}
	got, err := sdb.GetStorageValue(addr, slot)
	if err != nil || string(got) != "pending" {
		t.Fatalf("pending read = %q err=%v", got, err)
	}
	got, err = sdb.GetCommittedStorageValue(addr, slot)
	if err != nil || len(got) != 0 {
		t.Fatalf("committed read saw overlay: %q err=%v", got, err)
	}
}

func TestFailNextStorageReadIsConsumedOnce(t *testing.T) {
	sdb := newTestState(t)
	sdb.FailNextStorageRead(errors.New("once"))
	if _, err := sdb.GetCommittedStorageValue(DeployStaking(nil), slotStakingIndex); err == nil {
		t.Fatal("expected injected error")
	}
	if _, err := sdb.GetCommittedStorageValue(DeployStaking(nil), slotStakingIndex); err != nil {
		t.Fatalf("injection leaked to a second read: %v", err)
	}
}
