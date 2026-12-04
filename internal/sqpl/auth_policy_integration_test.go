package sqpl

import (
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/authpolicy"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/block"
	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/forks"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/mempool"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/state"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
	"github.com/splendor-protocol/splendor-quantum-blockchain/rpc"
	"github.com/splendor-protocol/splendor-quantum-blockchain/vm"
)

func TestPrivateValidatorPolicySubmission(t *testing.T) {
	sdb, err := state.NewStateDB(t.TempDir())
	sdb = must(t, sdb, err)
	ex, err := block.NewExecutor(sdb, t.TempDir())
	ex = must(t, ex, err)
	index, err := state.NewTxIndexStore(t.TempDir())
	index = must(t, index, err)
	t.Cleanup(func() {
		if err := errors.Join(ex.Close(), index.Close(), sdb.Close()); err != nil {
			t.Errorf("close policy fixture: %v", err)
		}
	})
	ex.WithTxIndex(index)
	schedule := forks.Schedule{
		forks.ModuleRevertV1: 1, forks.ValidatorsV1: 1, forks.ValidatorsAdmissionV1: 1,
		forks.AuthPolicyEnrollV1: 2, forks.AuthPolicyAdmissionV1: 3,
	}
	if err := schedule.Validate(); err != nil {
		t.Fatal(err)
	}
	ex.WithForks(schedule)
	genesis := [32]byte{0x77}
	if err := ex.WithGenesisHash(genesis); err != nil {
		t.Fatal(err)
	}
	pub, key, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	caller := qcrypto.DeriveAddress(pub)
	account := types.NewAccount(caller)
	account.AddBalance(new(big.Int).Add(vm.ValidatorBond(), big.NewInt(1_000_000)))
	account.PublicKey = pub.Bytes()
	sdb.SetAccount(account)
	registry := vm.NewStakingContract(sdb, vm.ValidatorsModuleAddress())
	if err := registry.Register(caller, pub.Bytes(), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := sdb.Commit(); err != nil {
		t.Fatal(err)
	}
	pool := mempool.New(10, sdb)
	pool.SetAuthPolicyChain(ex)
	anchor, err := ex.ProduceBlock(nil, caller, pub.Bytes(), key, genesis, 1)
	anchor = must(t, anchor, err)
	coreRPC := rpc.New(rpc.Config{}, sdb, ex, pool, nil, nil)
	router := mux.NewRouter()
	rpc.RegisterExplorerRoutes(router, index, sdb, nil, nil, nil, nil, nil)
	router.PathPrefix("/").Handler(coreRPC)
	node := httptest.NewServer(router)
	t.Cleanup(node.Close)

	ohttpKey := testKey(t, 20, time.Now().Add(time.Hour))
	replay, err := OpenReplayStore(filepath.Join(t.TempDir(), "replay"), 8)
	replay = must(t, replay, err)
	t.Cleanup(func() { _ = replay.Close() })
	gateway, err := NewGateway(GatewayConfig{RPCOrigin: node.URL, TargetAuthority: testAuthority,
		RelayName: testRelayName, Keys: []GatewayKey{ohttpKey}, Replay: replay, Limits: DefaultLimits()})
	gateway = must(t, gateway, err)
	serverCert, gatewayCA := testCertificate(t, "gateway.devnet.example", x509.ExtKeyUsageServerAuth)
	clientCert, clientCA := testCertificate(t, testRelayName, x509.ExtKeyUsageClientAuth)
	gatewayServer := testTLSServer(t, gateway, serverCert, clientCA)
	relay, err := NewRelay(RelayConfig{GatewayURL: gatewayServer.URL + GatewayPath, GatewayRoots: gatewayCA,
		Certificate: clientCert, Limits: DefaultLimits(), MaxClientIPs: 4})
	relay = must(t, relay, err)
	relayServer := httptest.NewTLSServer(relay)
	t.Cleanup(relayServer.Close)
	request := func(method, path string, body []byte, want int) []byte {
		t.Helper()
		wire, sealer := sealRequest(t, ohttpKey, method, "https://"+testAuthority+path, body, nil)
		status, ciphertext, header := postEnvelope(t, relayServer.Client(), relayServer.URL+RelayPath, wire, nil)
		if status != http.StatusOK || header.Get("Content-Type") != ResponseContentType {
			t.Fatalf("outer status = %d", status)
		}
		status, inner, _ := privateResponse(t, sealer, ciphertext)
		if status != want {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, status, want, inner)
		}
		return inner
	}
	makeTx := func(module, action string, nonce uint64, params any) *types.Transaction {
		t.Helper()
		fields, err := json.Marshal(params)
		fields = must(t, fields, err)
		data, err := json.Marshal(vm.ModuleCall{Module: module, Action: action, Params: fields})
		data = must(t, data, err)
		tx := types.NewCall(caller, vm.ModuleRouterAddress, data, big.NewInt(0), big.NewInt(mempool.MinFee), nonce, time.Now().Unix())
		if err := tx.Sign(key, false); err != nil {
			t.Fatal(err)
		}
		return tx
	}
	submit := func(tx *types.Transaction, height uint64, prev [32]byte) *types.Block {
		t.Helper()
		body, err := json.Marshal(tx)
		result := request(http.MethodPost, "/tx/submit", must(t, body, err), http.StatusAccepted)
		var accepted struct{ Hash string }
		if err := json.Unmarshal(result, &accepted); err != nil {
			t.Fatal(err)
		}
		want, err := tx.FullHash()
		want = must(t, want, err)
		if accepted.Hash != hex.EncodeToString(want[:]) {
			t.Fatal("private RPC changed the signed transaction hash")
		}
		b, err := ex.ProduceBlock(pool.Pending(10), caller, pub.Bytes(), key, prev, height)
		b = must(t, b, err)
		if len(b.Transactions) != 1 {
			t.Fatalf("height %d applied %d transactions", height, len(b.Transactions))
		}
		pool.RemoveBlock(b)
		result = request(http.MethodGet, "/tx/"+accepted.Hash+"/receipt?amounts=string", nil, http.StatusOK)
		var receipt struct {
			Hash   string `json:"tx_hash"`
			Fee    string
			Status types.TxStatus
		}
		if err := json.Unmarshal(result, &receipt); err != nil || receipt.Hash != accepted.Hash || receipt.Fee != tx.Fee.String() || receipt.Status != types.TxStatusSuccess {
			t.Fatalf("private receipt = %s, error=%v", result, err)
		}
		return b
	}
	secondPub, secondKey, err := qcrypto.GenerateSLHKeypair()
	if err != nil {
		t.Fatal(err)
	}
	enrollDigest, err := authpolicy.EnrollmentDigest(types.ChainID, genesis, caller, 0, pub.Bytes(), secondPub.Bytes())
	enrollDigest = must(t, enrollDigest, err)
	pop, err := qcrypto.SignSLH(secondKey, enrollDigest[:], []byte(authpolicy.EnrollmentContext))
	enrollment := makeTx("auth_policy", "enroll", 0, types.AuthPolicyEnrollmentParams{SLHPubKey: secondPub.Bytes(), SLHPoP: must(t, pop, err)})
	committed := submit(enrollment, 2, anchor.Hash)
	target := qcrypto.Address{0x11}
	legacy := makeTx("validators", "approve", 1, map[string]string{"address": target.String()})
	body, err := json.Marshal(legacy)
	if response := request(http.MethodPost, "/tx/submit", must(t, body, err), http.StatusBadRequest); !strings.Contains(string(response), "proof") {
		t.Fatalf("unexpected private approval rejection: %s", response)
	}
	digest, err := authpolicy.AdmissionDigest(types.ChainID, genesis, caller, 1, 1, "approve", target, 3)
	digest = must(t, digest, err)
	sigM, err := qcrypto.Sign(key, digest[:], []byte(authpolicy.AdmissionContext))
	sigM = must(t, sigM, err)
	sigS, err := qcrypto.SignSLH(secondKey, digest[:], []byte(authpolicy.AdmissionContext))
	approval := makeTx("validators", "approve", 1, types.ValidatorAdmissionParams{Address: target.String(), Proof: types.AuthPolicyAdmissionProof{
		Epoch: 1, ExpiryHeight: 3, SigMLDSA: sigM, SigSLH: must(t, sigS, err),
	}})
	submit(approval, 3, committed.Hash)
	if approved, err := registry.CommittedView().IsApproved(target); err != nil || !approved {
		t.Fatalf("private dual approval = %v, %v", approved, err)
	}
}
