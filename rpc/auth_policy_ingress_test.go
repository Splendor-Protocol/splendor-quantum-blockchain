package rpc

import (
	"bytes"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/authpolicy"
	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/forks"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/mempool"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
	"github.com/splendor-protocol/splendor-quantum-blockchain/network"
	"github.com/splendor-protocol/splendor-quantum-blockchain/vm"
)

func TestAdmissionPolicyOnHTTPAndSealedTxIngress(t *testing.T) {
	s, sdb := relayServer(t, nil)
	s.executor.WithForks(forks.Schedule{
		forks.ModuleRevertV1: 1, forks.ValidatorsV1: 1, forks.ValidatorsAdmissionV1: 1,
		forks.AuthPolicyEnrollV1: 1, forks.AuthPolicyAdmissionV1: 2,
	})
	s.pool.SetAuthPolicyChain(s.executor)
	genesis := [32]byte{7}
	if err := s.executor.WithGenesisHash(genesis); err != nil {
		t.Fatal(err)
	}
	public, private, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	caller := qcrypto.DeriveAddress(public)
	account := types.NewAccount(caller)
	account.AddBalance(new(big.Int).Add(vm.ValidatorBond(), big.NewInt(1_000_000)))
	account.PublicKey = public.Bytes()
	sdb.SetAccount(account)
	if err := vm.NewStakingContract(sdb, vm.ValidatorsModuleAddress()).Register(caller, public.Bytes(), 0); err != nil {
		t.Fatal(err)
	}
	secondary, secondaryPrivate, err := qcrypto.GenerateSLHKeypair()
	if err != nil {
		t.Fatal(err)
	}
	record := &types.AuthPolicyRecord{
		Version: 1, PolicyID: types.AuthPolicyID, Epoch: 1,
		MLDSAKey: public.Bytes(), SLHKey: secondary.Bytes(),
	}
	if err := authpolicy.Store(sdb.SetStorageValue, caller, record); err != nil {
		t.Fatal(err)
	}
	if _, err := sdb.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.executor.ProduceBlock(nil, caller, public.Bytes(), private, genesis, 1); err != nil {
		t.Fatal(err)
	}

	identity, err := network.NewNodeIdentity(public, private)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := identity.Document()
	if err != nil {
		t.Fatal(err)
	}
	outer := mux.NewRouter()
	RegisterP2PRoutes(outer, P2PConfig{
		Identity: identity,
		HandleTx: func(body []byte) error {
			var tx types.Transaction
			if err := json.Unmarshal(body, &tx); err != nil {
				return err
			}
			return s.pool.Add(&tx)
		},
	})
	RegisterCallRoutes(outer, sdb, s.executor, s.pool, nil)
	outer.PathPrefix("/").Handler(s)

	target := qcrypto.Address{2}
	digest, err := authpolicy.AdmissionDigest(types.ChainID, genesis, caller, 1, 0, "approve", target, 2)
	if err != nil {
		t.Fatal(err)
	}
	proof := types.AuthPolicyAdmissionProof{Epoch: 1, ExpiryHeight: 2}
	proof.SigMLDSA, err = qcrypto.Sign(private, digest[:], []byte(authpolicy.AdmissionContext))
	if err != nil {
		t.Fatal(err)
	}
	proof.SigSLH, err = qcrypto.SignSLH(secondaryPrivate, digest[:], []byte(authpolicy.AdmissionContext))
	if err != nil {
		t.Fatal(err)
	}
	post := func(path string, body []byte, want int) *httptest.ResponseRecorder {
		t.Helper()
		res := httptest.NewRecorder()
		outer.ServeHTTP(res, httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body)))
		if res.Code != want {
			t.Fatalf("POST %s returned %d, want %d: %s", path, res.Code, want, res.Body)
		}
		return res
	}
	legacy := moduleEnvelope(t, "validators", "approve", map[string]string{"address": target.String()})
	estimateBody, err := json.Marshal(map[string]string{"to": vm.ModuleRouterAddress.String(), "data": hexOf(legacy)})
	if err != nil {
		t.Fatal(err)
	}
	response := post("/estimate", estimateBody, http.StatusOK)
	var estimate estimateResponse
	if err := json.Unmarshal(response.Body.Bytes(), &estimate); err != nil {
		t.Fatal(err)
	}
	if !estimate.Reverted || !strings.Contains(estimate.RevertReason, "proof") {
		t.Fatalf("estimate should require proof at the next height: %s", response.Body)
	}

	for _, test := range []struct {
		target     qcrypto.Address
		httpStatus int
		peerStatus int
	}{
		{qcrypto.Address{3}, http.StatusBadRequest, http.StatusBadRequest},
		{target, http.StatusAccepted, http.StatusOK},
	} {
		data := moduleEnvelope(t, "validators", "approve", types.ValidatorAdmissionParams{
			Address: test.target.String(), Proof: proof,
		})
		tx := types.NewCall(caller, vm.ModuleRouterAddress, data, big.NewInt(0), big.NewInt(mempool.MinFee), 0, time.Now().Unix())
		if err := tx.Sign(private, false); err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(tx)
		if err != nil {
			t.Fatal(err)
		}
		hash, err := tx.FullHash()
		if err != nil {
			t.Fatal(err)
		}
		response := post("/tx/submit", body, test.httpStatus)
		if test.httpStatus == http.StatusBadRequest && !strings.Contains(response.Body.String(), "admission signature") {
			t.Fatalf("HTTP refusal did not reach the policy verifier: %s", response.Body)
		}
		s.pool.Remove(hash)

		plain, err := json.Marshal(network.SealedRequest{Kind: network.KindTx, Body: body})
		if err != nil {
			t.Fatal(err)
		}
		envelope, err := network.Seal(doc, plain)
		if err != nil {
			t.Fatal(err)
		}
		wire, err := network.MarshalEnvelope(envelope)
		if err != nil {
			t.Fatal(err)
		}
		response = post(network.PathSealed, wire, test.peerStatus)
		if test.peerStatus == http.StatusBadRequest && !strings.Contains(response.Body.String(), "admission signature") {
			t.Fatalf("sealed refusal did not reach the policy verifier: %s", response.Body)
		}
	}
}
