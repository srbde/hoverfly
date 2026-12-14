package rpc

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/srbde/hoverfly/crypto"
	"github.com/srbde/hoverfly/state"
	"golang.org/x/crypto/ripemd160"
)

func genTestKeyPair(t *testing.T) (*secp256k1.PrivateKey, string) {
	t.Helper()
	priv, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		t.Fatalf("failed to generate key: %v", err)
	}
	pubBytes := priv.PubKey().SerializeCompressed()
	h := ripemd160.New()
	h.Write(pubBytes)
	checksum := h.Sum(nil)[:4]
	pubStr := "STM" + crypto.Base58Encode(append(pubBytes, checksum...))
	return priv, pubStr
}

func signTx(t *testing.T, tx *crypto.Transaction, priv *secp256k1.PrivateKey) {
	t.Helper()
	txBytes, err := tx.Serialize()
	if err != nil {
		t.Fatalf("failed to serialize tx: %v", err)
	}
	chainBytes, err := hex.DecodeString(crypto.HiveChainID)
	if err != nil {
		t.Fatalf("failed to decode chain id: %v", err)
	}
	h := sha256.New()
	h.Write(chainBytes)
	h.Write(txBytes)
	digest := h.Sum(nil)

	sig := ecdsa.SignCompact(priv, digest, true)
	tx.Signatures = []string{hex.EncodeToString(sig)}
}

func rawRPC(t *testing.T, handler *RPCHandler, method string, params any) jsonRPCResponse {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
		"id":      1,
	})
	if err != nil {
		t.Fatalf("failed to marshal rpc request: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(payload))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	var resp jsonRPCResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to decode rpc response: %v", err)
	}
	return resp
}

func TestGetConfigIncludesHiveChainID(t *testing.T) {
	s, err := state.NewState("", false)
	if err != nil {
		t.Fatalf("failed to create state: %v", err)
	}
	defer s.Close()

	h := NewRPCHandler(s, false, false)
	resp := rawRPC(t, h, "condenser_api.get_config", []any{})
	if resp.Error != nil {
		t.Fatalf("unexpected RPC error: %v", resp.Error)
	}
	cfg, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T", resp.Result)
	}
	if cfg["HIVE_CHAIN_ID"] != crypto.HiveChainID {
		t.Fatalf("expected HIVE_CHAIN_ID %s, got %v", crypto.HiveChainID, cfg["HIVE_CHAIN_ID"])
	}
}

func TestCustomJsonActiveVsPostingAuthAndPassthrough(t *testing.T) {
	s, err := state.NewState("", false)
	if err != nil {
		t.Fatalf("failed to create state: %v", err)
	}
	defer s.Close()

	activePriv, activePub := genTestKeyPair(t)
	postingPriv, postingPub := genTestKeyPair(t)

	acc, err := s.GetAccount("alice")
	if err != nil {
		t.Fatalf("failed to get alice: %v", err)
	}
	acc.ActiveKey = activePub
	acc.OwnerKey = activePub
	acc.PostingKey = postingPub
	if err := s.SaveAccount(acc); err != nil {
		t.Fatalf("failed to save alice: %v", err)
	}

	h := NewRPCHandler(s, false, false)

	makeCustomJsonTx := func(reqAuths, reqPostingAuths []string) crypto.Transaction {
		opBody, _ := json.Marshal(map[string]any{
			"required_auths":         reqAuths,
			"required_posting_auths": reqPostingAuths,
			"id":                     "cambium-v0.1.0",
			"json":                   `{"op":"register_node_id","node_id":"test"}`,
		})
		rawOp, _ := json.Marshal([]any{"custom_json", json.RawMessage(opBody)})
		return crypto.Transaction{
			RefBlockNum:    1,
			RefBlockPrefix: 2,
			Expiration:     "2026-12-31T23:59:59",
			Operations:     []json.RawMessage{rawOp},
			Extensions:     []any{},
		}
	}

	// 1. required_auths signed with Posting key -> must fail
	txActiveWithPosting := makeCustomJsonTx([]string{"alice"}, []string{})
	signTx(t, &txActiveWithPosting, postingPriv)
	if resp := rawRPC(t, h, "condenser_api.broadcast_transaction", []any{txActiveWithPosting}); resp.Error == nil {
		t.Fatalf("expected error when signing required_auths with posting key")
	}

	// 2. required_posting_auths signed with Active key -> must fail
	txPostingWithActive := makeCustomJsonTx([]string{}, []string{"alice"})
	signTx(t, &txPostingWithActive, activePriv)
	if resp := rawRPC(t, h, "condenser_api.broadcast_transaction", []any{txPostingWithActive}); resp.Error == nil {
		t.Fatalf("expected error when signing required_posting_auths with active key")
	}

	// 3. required_auths signed with Active key -> must succeed and pass through get_block & get_ops_in_block
	txActiveValid := makeCustomJsonTx([]string{"alice"}, []string{})
	signTx(t, &txActiveValid, activePriv)
	resp := rawRPC(t, h, "condenser_api.broadcast_transaction", []any{txActiveValid})
	if resp.Error != nil {
		t.Fatalf("unexpected error for valid active custom_json: %v", resp.Error)
	}
	resMap := resp.Result.(map[string]any)
	blockNum := uint32(resMap["block_num"].(float64))

	blockResp := rawRPC(t, h, "condenser_api.get_block", []any{blockNum})
	if blockResp.Error != nil {
		t.Fatalf("get_block failed: %v", blockResp.Error)
	}
	block := blockResp.Result.(map[string]any)
	txs := block["transactions"].([]any)
	if len(txs) != 1 {
		t.Fatalf("expected 1 tx in block %d, got %d", blockNum, len(txs))
	}

	opsResp := rawRPC(t, h, "condenser_api.get_ops_in_block", []any{blockNum, false})
	if opsResp.Error != nil {
		t.Fatalf("get_ops_in_block failed: %v", opsResp.Error)
	}
	ops := opsResp.Result.([]any)
	if len(ops) != 1 {
		t.Fatalf("expected 1 op in block %d, got %d", blockNum, len(ops))
	}
}

func TestConfigurablePowerdownAndSavingsIntervals(t *testing.T) {
	s, err := state.NewState("", false)
	if err != nil {
		t.Fatalf("failed to create state: %v", err)
	}
	defer s.Close()

	activePriv, activePub := genTestKeyPair(t)
	acc, err := s.GetAccount("alice")
	if err != nil {
		t.Fatalf("failed to get alice: %v", err)
	}
	acc.ActiveKey = activePub
	acc.OwnerKey = activePub
	if err := s.SaveAccount(acc); err != nil {
		t.Fatalf("failed to save alice: %v", err)
	}

	h := NewRPCHandler(s, false, false)
	h.SetIntervals(50*time.Millisecond, 50*time.Millisecond)

	// 1. Start powerdown of 1300.000000 VESTS (rate = 100.000000 VESTS per tranche)
	wdOp, _ := json.Marshal([]any{"withdraw_vesting", map[string]any{
		"account":        "alice",
		"vesting_shares": "1300.000000 VESTS",
	}})
	wdTx := crypto.Transaction{
		RefBlockNum:    1,
		RefBlockPrefix: 2,
		Expiration:     "2026-12-31T23:59:59",
		Operations:     []json.RawMessage{wdOp},
		Extensions:     []any{},
	}
	signTx(t, &wdTx, activePriv)
	if resp := rawRPC(t, h, "condenser_api.broadcast_transaction", []any{wdTx}); resp.Error != nil {
		t.Fatalf("withdraw_vesting failed: %v", resp.Error)
	}

	// 2. Transfer 10.000 HBD to savings, then withdraw 5.000 HBD from savings
	toSavOp, _ := json.Marshal([]any{"transfer_to_savings", map[string]any{
		"from":   "alice",
		"to":     "alice",
		"amount": "10.000 HBD",
		"memo":   "test",
	}})
	fromSavOp, _ := json.Marshal([]any{"transfer_from_savings", map[string]any{
		"from":       "alice",
		"request_id": 42,
		"to":         "alice",
		"amount":     "5.000 HBD",
		"memo":       "unstake",
	}})
	savTx := crypto.Transaction{
		RefBlockNum:    1,
		RefBlockPrefix: 2,
		Expiration:     "2026-12-31T23:59:59",
		Operations:     []json.RawMessage{toSavOp, fromSavOp},
		Extensions:     []any{},
	}
	signTx(t, &savTx, activePriv)
	if resp := rawRPC(t, h, "condenser_api.broadcast_transaction", []any{savTx}); resp.Error != nil {
		t.Fatalf("savings ops failed: %v", resp.Error)
	}

	// Verify pending savings withdrawal is visible via RPC
	swResp := rawRPC(t, h, "condenser_api.get_savings_withdraw_from", []any{"alice"})
	if swResp.Error != nil {
		t.Fatalf("get_savings_withdraw_from failed: %v", swResp.Error)
	}
	swList := swResp.Result.([]any)
	if len(swList) != 1 {
		t.Fatalf("expected 1 pending savings withdrawal, got %d", len(swList))
	}

	// Wait >50ms and process scheduled withdrawals
	time.Sleep(1100 * time.Millisecond)
	if err := s.ProcessScheduledWithdrawals(time.Now().UTC(), 50*time.Millisecond); err != nil {
		t.Fatalf("ProcessScheduledWithdrawals failed: %v", err)
	}

	updated, err := s.GetAccount("alice")
	if err != nil {
		t.Fatalf("failed to get updated alice: %v", err)
	}
	// Initial alice: 500.000 HIVE, 100.000 HBD; -10 HBD to savings, +5 HBD from savings = 95.000 HBD
	if updated.HbdBalance != "95.000 HBD" {
		t.Fatalf("expected alice HbdBalance 95.000 HBD after savings release, got %s", updated.HbdBalance)
	}
	// Powerdown tranche: 100 VESTS * 0.0005 HIVE/VEST = 0.050 HIVE -> 500.050 HIVE
	if updated.Balance != fmt.Sprintf("%.3f HIVE", 500.050) {
		t.Fatalf("expected alice Balance 500.050 HIVE after powerdown tranche, got %s", updated.Balance)
	}
	if updated.Withdrawn == 0 {
		t.Fatalf("expected non-zero withdrawn VESTS after powerdown tranche")
	}

	// Pending savings withdrawal should now be cleared
	swResp2 := rawRPC(t, h, "condenser_api.get_savings_withdraw_from", []any{"alice"})
	if len(swResp2.Result.([]any)) != 0 {
		t.Fatalf("expected 0 pending savings withdrawals after maturity")
	}
}
