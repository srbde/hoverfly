package rpc

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/log"
	"github.com/srbde/hoverfly/crypto"
	"github.com/srbde/hoverfly/state"
)

func (h *RPCHandler) handleBroadcastTransaction(params json.RawMessage) (any, *rpcError) {
	var tx crypto.Transaction
	var parsed bool

	// 1. Try array format: [tx]
	var arrayParams []crypto.Transaction
	if err := json.Unmarshal(params, &arrayParams); err == nil && len(arrayParams) > 0 {
		tx = arrayParams[0]
		parsed = true
	}

	// 2. Try object format: {"trx": tx}
	if !parsed {
		var objectParams struct {
			Trx crypto.Transaction `json:"trx"`
		}
		if err := json.Unmarshal(params, &objectParams); err == nil && objectParams.Trx.RefBlockNum != 0 {
			tx = objectParams.Trx
			parsed = true
		}
	}

	if !parsed {
		return nil, &rpcError{Code: -32602, Message: "Invalid parameters"}
	}

	var recoveredKeys []string
	if len(tx.Signatures) > 0 {
		var err error
		recoveredKeys, err = crypto.VerifySignatures(&tx, crypto.HiveChainID)
		if err != nil {
			log.Warnf("Transaction signature verification FAILED: %v", err)
			return nil, &rpcError{Code: -32000, Message: fmt.Sprintf("signature verification failed: %v", err)}
		}
		log.Infof("Transaction verified successfully. Recovered signing key(s): %v", recoveredKeys)
		for _, rawOp := range tx.Operations {
			opName, opBody, err := crypto.ParseOperation(rawOp)
			if err != nil {
				return nil, &rpcError{Code: -32602, Message: fmt.Sprintf("invalid operation: %v", err)}
			}
			if err := h.verifyOperationAuths(opName, opBody, recoveredKeys); err != nil {
				log.Warnf("Transaction authority check FAILED for %s: %v", opName, err)
				return nil, &rpcError{Code: -32000, Message: fmt.Sprintf("missing required authority: %v", err)}
			}
		}
	} else {
		log.Warn("Transaction has no signatures; skipping verification in mock server (permissive mode)")
	}

	if h.strict {
		for _, rawOp := range tx.Operations {
			opName, opBody, err := crypto.ParseOperation(rawOp)
			if err == nil {
				switch opName {
				case "transfer":
					var op struct {
						From   string       `json:"from"`
						To     string       `json:"to"`
						Amount crypto.Asset `json:"amount"`
					}
					if err := json.Unmarshal(opBody, &op); err == nil {
						if err := h.validateTransfer(op.From, op.To, op.Amount.String()); err != nil {
							return nil, &rpcError{Code: -32000, Message: fmt.Sprintf("transaction validation failed: %v", err)}
						}
					}

				case "transfer_to_savings":
					var op struct {
						From   string       `json:"from"`
						To     string       `json:"to"`
						Amount crypto.Asset `json:"amount"`
					}
					if err := json.Unmarshal(opBody, &op); err == nil {
						if err := h.validateTransfer(op.From, op.To, op.Amount.String()); err != nil {
							return nil, &rpcError{Code: -32000, Message: fmt.Sprintf("transaction validation failed: %v", err)}
						}
					}

				case "account_create", "account_create_with_delegation":
					var op struct {
						Fee            crypto.Asset `json:"fee"`
						Creator        string       `json:"creator"`
						NewAccountName string       `json:"new_account_name"`
					}
					if err := json.Unmarshal(opBody, &op); err == nil {
						if err := h.validateAccountCreate(op.Creator, op.NewAccountName, op.Fee.String()); err != nil {
							return nil, &rpcError{Code: -32000, Message: fmt.Sprintf("transaction validation failed: %v", err)}
						}
					}
				}
			}
		}
	}

	for _, rawOp := range tx.Operations {
		opName, opBody, err := crypto.ParseOperation(rawOp)
		if err == nil {
			switch opName {
			case "transfer":
				var op struct {
					From   string       `json:"from"`
					To     string       `json:"to"`
					Amount crypto.Asset `json:"amount"`
					Memo   string       `json:"memo"`
				}
				if err := json.Unmarshal(opBody, &op); err == nil {
					h.mutateTransfer(op.From, op.To, op.Amount.String())
				}

			case "transfer_to_savings":
				var op struct {
					From   string       `json:"from"`
					To     string       `json:"to"`
					Amount crypto.Asset `json:"amount"`
					Memo   string       `json:"memo"`
				}
				if err := json.Unmarshal(opBody, &op); err == nil {
					h.mutateTransferToSavings(op.From, op.To, op.Amount.String())
				}

			case "transfer_to_vesting":
				var op struct {
					From   string       `json:"from"`
					To     string       `json:"to"`
					Amount crypto.Asset `json:"amount"`
				}
				if err := json.Unmarshal(opBody, &op); err == nil {
					h.mutateTransferToVesting(op.From, op.To, op.Amount.String())
				}

			case "withdraw_vesting":
				var op struct {
					Account       string       `json:"account"`
					VestingShares crypto.Asset `json:"vesting_shares"`
				}
				if err := json.Unmarshal(opBody, &op); err == nil {
					h.mutateWithdrawVesting(op.Account, op.VestingShares.String())
				}

			case "transfer_from_savings":
				var op struct {
					From      string       `json:"from"`
					RequestID uint32       `json:"request_id"`
					To        string       `json:"to"`
					Amount    crypto.Asset `json:"amount"`
					Memo      string       `json:"memo"`
				}
				if err := json.Unmarshal(opBody, &op); err == nil {
					h.mutateTransferFromSavings(op.From, op.RequestID, op.To, op.Amount.String(), op.Memo)
				}

			case "cancel_transfer_from_savings":
				var op struct {
					From      string `json:"from"`
					RequestID uint32 `json:"request_id"`
				}
				if err := json.Unmarshal(opBody, &op); err == nil {
					_ = h.state.DeleteSavingsWithdrawal(op.From, op.RequestID)
				}

			case "comment":
				var op struct {
					Author         string `json:"author"`
					Permlink       string `json:"permlink"`
					ParentAuthor   string `json:"parent_author"`
					ParentPermlink string `json:"parent_permlink"`
					Category       string `json:"category"`
					Title          string `json:"title"`
					Body           string `json:"body"`
					JSONMetadata   string `json:"json_metadata"`
				}
				if err := json.Unmarshal(opBody, &op); err == nil {
					h.mutateComment(op.Author, op.Permlink, op.ParentAuthor, op.ParentPermlink, op.Category, op.Title, op.Body, op.JSONMetadata)
				}

			case "account_create", "account_create_with_delegation":
				var op struct {
					Fee            crypto.Asset `json:"fee"`
					Creator        string       `json:"creator"`
					NewAccountName string       `json:"new_account_name"`
					Owner          Authority    `json:"owner"`
					Active         Authority    `json:"active"`
					Posting        Authority    `json:"posting"`
					MemoKey        string       `json:"memo_key"`
				}
				if err := json.Unmarshal(opBody, &op); err == nil {
					h.mutateAccountCreate(op.Creator, op.NewAccountName, op.Fee.String(), op.Owner, op.Active, op.Posting, op.MemoKey)
				}
			}
		}
	}

	txBytes, _ := tx.Serialize()
	hash := sha256.Sum256(txBytes)
	txID := hex.EncodeToString(hash[:20])

	props, _ := h.state.GetDynamicProperties()
	blockNum := uint32(100000001)
	if props != nil {
		blockNum = props.HeadBlockNumber + 1
	}

	// Save transaction to state for later polling (get_transaction)
	var ops []any
	for _, rawOp := range tx.Operations {
		var op any
		if err := json.Unmarshal(rawOp, &op); err == nil {
			ops = append(ops, op)
		}
	}

	if err := h.state.SaveTransaction(&state.TransactionData{
		TransactionID:  txID,
		BlockNum:       blockNum,
		TransactionNum: 1,
		RefBlockNum:    tx.RefBlockNum,
		RefBlockPrefix: tx.RefBlockPrefix,
		Expiration:     tx.Expiration,
		Operations:     ops,
		Extensions:     tx.Extensions,
		Signatures:     tx.Signatures,
	}); err != nil {
		return nil, &rpcError{Code: -32603, Message: fmt.Sprintf("failed to save transaction: %v", err)}
	}

	return map[string]any{
		"id":        txID,
		"block_num": blockNum,
		"trx_num":   1,
		"expired":   false,
	}, nil
}

func (h *RPCHandler) handleGetTransactionHex(method string, params json.RawMessage) (any, *rpcError) {
	var tx crypto.Transaction
	if method == "condenser_api.get_transaction_hex" {
		var args []crypto.Transaction
		if err := json.Unmarshal(params, &args); err != nil || len(args) == 0 {
			return nil, &rpcError{Code: -32602, Message: "Invalid parameters"}
		}
		tx = args[0]
	} else {
		var args struct {
			Trx crypto.Transaction `json:"trx"`
		}
		if err := json.Unmarshal(params, &args); err != nil {
			var wrapped []struct {
				Trx crypto.Transaction `json:"trx"`
			}
			if err := json.Unmarshal(params, &wrapped); err != nil || len(wrapped) == 0 {
				return nil, &rpcError{Code: -32602, Message: "Invalid parameters"}
			}
			args = wrapped[0]
		}
		tx = args.Trx
	}

	bytes, err := tx.Serialize()
	if err != nil {
		return nil, &rpcError{Code: -32602, Message: err.Error()}
	}

	hexValue := hex.EncodeToString(bytes)
	if method == "database_api.get_transaction_hex" {
		return map[string]any{"hex": hexValue}, nil
	}
	return hexValue, nil
}

func (h *RPCHandler) handlePotentialSignatures(method string, params json.RawMessage) (any, *rpcError) {
	keys := extractAvailableKeys(params)
	if method == "database_api.get_potential_signatures" {
		return map[string]any{"keys": keys}, nil
	}
	return keys, nil
}

func (h *RPCHandler) handleRequiredSignatures(method string, params json.RawMessage) (any, *rpcError) {
	keys := extractAvailableKeys(params)
	if method == "database_api.get_required_signatures" {
		return map[string]any{"keys": keys}, nil
	}
	return keys, nil
}

func extractAvailableKeys(params json.RawMessage) []string {
	var args struct {
		AvailableKeys []string `json:"available_keys"`
		Keys          []string `json:"keys"`
	}
	if err := json.Unmarshal(params, &args); err == nil {
		if len(args.AvailableKeys) > 0 {
			return args.AvailableKeys
		}
		return args.Keys
	}

	var arrArgs []any
	if err := json.Unmarshal(params, &arrArgs); err == nil {
		for _, arg := range arrArgs {
			if keyList, ok := arg.([]any); ok {
				keys := make([]string, 0, len(keyList))
				for _, rawKey := range keyList {
					if key, ok := rawKey.(string); ok {
						keys = append(keys, key)
					}
				}
				if len(keys) > 0 {
					return keys
				}
			}
		}
	}
	return []string{}
}

func (h *RPCHandler) handleVerifyAuthority(method string, params json.RawMessage) (any, *rpcError) {
	valid := true
	if method == "database_api.verify_account_authority" {
		var args struct {
			Account string   `json:"account"`
			Keys    []string `json:"keys"`
		}
		if err := json.Unmarshal(params, &args); err == nil && args.Account != "" {
			valid = len(args.Keys) > 0
		}
	}
	if strings.HasPrefix(method, "database_api.") {
		return map[string]any{"valid": valid}, nil
	}
	return valid, nil
}

func (h *RPCHandler) mutateTransfer(from, to, amountStr string) {
	parts := strings.Fields(amountStr)
	if len(parts) != 2 {
		return
	}
	var val float64
	fmt.Sscanf(parts[0], "%f", &val)
	symbol := parts[1]

	updateBal := func(name string, add float64) {
		acc, err := h.state.GetAccount(name)
		if err != nil {
			acc = &state.AccountData{
				Name:        name,
				VotingPower: 10000,
				VotingManabar: state.Manabar{
					CurrentMana:    10000,
					LastUpdateTime: time.Now().Unix(),
				},
				LastVoteTime:  "1970-01-01T00:00:00",
				Balance:       "0.000 HIVE",
				HbdBalance:    "0.000 HBD",
				VestingShares: "0.000000 VESTS",
				Created:       time.Now().UTC().Format("2006-01-02T15:04:05"),
			}
		}

		if symbol == "HIVE" {
			var current float64
			fmt.Sscanf(acc.Balance, "%f", &current)
			acc.Balance = fmt.Sprintf("%.3f HIVE", current+add)
		} else if symbol == "HBD" {
			var current float64
			fmt.Sscanf(acc.HbdBalance, "%f", &current)
			acc.HbdBalance = fmt.Sprintf("%.3f HBD", current+add)
		}

		h.state.SaveAccount(acc)
	}

	updateBal(from, -val)
	updateBal(to, val)
	log.Infof("State Mutated (Transfer): %s -> %s (%s)", from, to, amountStr)
}

func (h *RPCHandler) mutateTransferToSavings(from, to, amountStr string) {
	parts := strings.Fields(amountStr)
	if len(parts) != 2 {
		return
	}
	var val float64
	fmt.Sscanf(parts[0], "%f", &val)
	symbol := parts[1]

	// Deduct from sender's liquid balance
	accFrom, err := h.state.GetAccount(from)
	if err == nil && accFrom != nil {
		if symbol == "HIVE" {
			var current float64
			fmt.Sscanf(accFrom.Balance, "%f", &current)
			accFrom.Balance = fmt.Sprintf("%.3f HIVE", current-val)
		} else if symbol == "HBD" {
			var current float64
			fmt.Sscanf(accFrom.HbdBalance, "%f", &current)
			accFrom.HbdBalance = fmt.Sprintf("%.3f HBD", current-val)
		}
		h.state.SaveAccount(accFrom)
	}

	// Add to receiver's savings balance
	accTo, err := h.state.GetAccount(to)
	if err != nil {
		accTo = &state.AccountData{
			Name:        to,
			VotingPower: 10000,
			VotingManabar: state.Manabar{
				CurrentMana:    10000,
				LastUpdateTime: time.Now().Unix(),
			},
			LastVoteTime:  "1970-01-01T00:00:00",
			Balance:       "0.000 HIVE",
			HbdBalance:    "0.000 HBD",
			VestingShares: "0.000000 VESTS",
			Created:       time.Now().UTC().Format("2006-01-02T15:04:05"),
		}
	}

	if accTo.SavingsBalance == "" {
		accTo.SavingsBalance = "0.000 HIVE"
	}
	if accTo.SavingsHbdBalance == "" {
		accTo.SavingsHbdBalance = "0.000 HBD"
	}

	if symbol == "HIVE" {
		var current float64
		fmt.Sscanf(accTo.SavingsBalance, "%f", &current)
		accTo.SavingsBalance = fmt.Sprintf("%.3f HIVE", current+val)
	} else if symbol == "HBD" {
		var current float64
		fmt.Sscanf(accTo.SavingsHbdBalance, "%f", &current)
		accTo.SavingsHbdBalance = fmt.Sprintf("%.3f HBD", current+val)
	}
	h.state.SaveAccount(accTo)

	log.Infof("State Mutated (Transfer to Savings): %s -> %s (%s)", from, to, amountStr)
}

func (h *RPCHandler) mutateComment(author, permlink, parentAuthor, parentPermlink, category, title, body, jsonMeta string) {
	post := &state.PostData{
		Author:         author,
		Permlink:       permlink,
		ParentAuthor:   parentAuthor,
		ParentPermlink: parentPermlink,
		Category:       category,
		Title:          title,
		Body:           body,
		JSONMetadata:   jsonMeta,
		Created:        time.Now().UTC().Format("2006-01-02T15:04:05"),
		ActiveVotes:    []string{},
	}
	h.state.SaveContent(post)
	log.Infof("State Mutated (Comment): @%s/%s", author, permlink)
}

func (h *RPCHandler) validateTransfer(from, to, amountStr string) error {
	accFrom, err := h.state.GetAccount(from)
	if err != nil || accFrom == nil {
		return fmt.Errorf("sender account %s does not exist", from)
	}

	accTo, err := h.state.GetAccount(to)
	if err != nil || accTo == nil {
		return fmt.Errorf("recipient account %s does not exist", to)
	}

	parts := strings.Fields(amountStr)
	if len(parts) != 2 {
		return fmt.Errorf("invalid amount format: %s", amountStr)
	}
	var val float64
	if _, err := fmt.Sscanf(parts[0], "%f", &val); err != nil || val <= 0 {
		return fmt.Errorf("invalid amount value: %s", parts[0])
	}
	symbol := parts[1]

	if symbol == "HIVE" {
		var current float64
		fmt.Sscanf(accFrom.Balance, "%f", &current)
		if current < val {
			return fmt.Errorf("insufficient funds: active balance has %.3f HIVE, required %.3f HIVE", current, val)
		}
	} else if symbol == "HBD" {
		var current float64
		fmt.Sscanf(accFrom.HbdBalance, "%f", &current)
		if current < val {
			return fmt.Errorf("insufficient funds: active balance has %.3f HBD, required %.3f HBD", current, val)
		}
	} else {
		return fmt.Errorf("invalid asset symbol: %s", symbol)
	}

	return nil
}

func (h *RPCHandler) validateAccountCreate(creator, newAccountName, feeStr string) error {
	creatorAcc, err := h.state.GetAccount(creator)
	if err != nil || creatorAcc == nil {
		return fmt.Errorf("creator account %s does not exist", creator)
	}

	newAcc, err := h.state.GetAccount(newAccountName)
	if err == nil && newAcc != nil {
		return fmt.Errorf("account %s already exists", newAccountName)
	}

	parts := strings.Fields(feeStr)
	if len(parts) == 2 {
		var feeVal float64
		fmt.Sscanf(parts[0], "%f", &feeVal)
		symbol := parts[1]
		if symbol == "HIVE" && feeVal > 0 {
			var creatorBal float64
			fmt.Sscanf(creatorAcc.Balance, "%f", &creatorBal)
			if creatorBal < feeVal {
				return fmt.Errorf("insufficient funds for account creation fee: creator has %s, fee is %s", creatorAcc.Balance, feeStr)
			}
		}
	}
	return nil
}

func (h *RPCHandler) mutateAccountCreate(creator, newAccName, feeStr string, owner, active, posting Authority, memoKey string) {
	// Deduct fee from creator if they exist
	creatorAcc, err := h.state.GetAccount(creator)
	if err == nil && creatorAcc != nil {
		parts := strings.Fields(feeStr)
		if len(parts) == 2 {
			var feeVal float64
			fmt.Sscanf(parts[0], "%f", &feeVal)
			symbol := parts[1]
			if symbol == "HIVE" && feeVal > 0 {
				var creatorBal float64
				fmt.Sscanf(creatorAcc.Balance, "%f", &creatorBal)
				newBal := creatorBal - feeVal
				if newBal < 0 {
					newBal = 0
				}
				creatorAcc.Balance = fmt.Sprintf("%.3f HIVE", newBal)
				h.state.SaveAccount(creatorAcc)
			}
		}
	}

	// Extract public keys
	activePub := getFirstPubKey(active)
	postingPub := getFirstPubKey(posting)
	ownerPub := getFirstPubKey(owner)

	if activePub == "" {
		activePub = memoKey
	}
	if postingPub == "" {
		postingPub = memoKey
	}
	if ownerPub == "" {
		ownerPub = memoKey
	}

	newAcc := state.AccountData{
		Name:        newAccName,
		VotingPower: 10000,
		VotingManabar: state.Manabar{
			CurrentMana:    10000,
			LastUpdateTime: time.Now().Unix(),
		},
		LastVoteTime:  "1970-01-01T00:00:00",
		Balance:       "0.000 HIVE",
		HbdBalance:    "0.000 HBD",
		VestingShares: "0.000000 VESTS",
		Created:       time.Now().UTC().Format("2006-01-02T15:04:05"),
		ActiveKey:     activePub,
		PostingKey:    postingPub,
		OwnerKey:      ownerPub,
		MemoKey:       memoKey,
	}

	h.state.SaveAccount(&newAcc)

	// Register keys in state
	if activePub != "" {
		h.state.RegisterKey(activePub, newAccName)
	}
	if postingPub != "" {
		h.state.RegisterKey(postingPub, newAccName)
	}
	if ownerPub != "" && ownerPub != activePub && ownerPub != postingPub {
		h.state.RegisterKey(ownerPub, newAccName)
	}
	if memoKey != "" && memoKey != activePub && memoKey != postingPub && memoKey != ownerPub {
		h.state.RegisterKey(memoKey, newAccName)
	}

	log.Infof("State Mutated (Account Create): @%s created by @%s", newAccName, creator)
}

func getFirstPubKey(auth Authority) string {
	if len(auth.KeyAuths) > 0 && len(auth.KeyAuths[0]) > 0 {
		if k, ok := auth.KeyAuths[0][0].(string); ok {
			return k
		}
	}
	return ""
}

func (h *RPCHandler) verifyOperationAuths(opName string, opBody json.RawMessage, recoveredKeys []string) error {
	requireActive := func(account string) error {
		if account == "" {
			return fmt.Errorf("empty active authority account")
		}
		acc, err := h.state.GetAccount(account)
		if err != nil || acc == nil {
			return fmt.Errorf("unknown account %q for active authority", account)
		}
		if (acc.ActiveKey != "" && slices.Contains(recoveredKeys, acc.ActiveKey)) ||
			(acc.OwnerKey != "" && slices.Contains(recoveredKeys, acc.OwnerKey)) {
			return nil
		}
		return fmt.Errorf("missing active authority for %q", account)
	}

	requirePosting := func(account string) error {
		if account == "" {
			return fmt.Errorf("empty posting authority account")
		}
		acc, err := h.state.GetAccount(account)
		if err != nil || acc == nil {
			return fmt.Errorf("unknown account %q for posting authority", account)
		}
		if acc.PostingKey != "" && slices.Contains(recoveredKeys, acc.PostingKey) {
			return nil
		}
		return fmt.Errorf("missing posting authority for %q", account)
	}

	switch opName {
	case "custom_json":
		var op struct {
			RequiredAuths        []string `json:"required_auths"`
			RequiredPostingAuths []string `json:"required_posting_auths"`
		}
		if err := json.Unmarshal(opBody, &op); err != nil {
			return err
		}
		if len(op.RequiredAuths) == 0 && len(op.RequiredPostingAuths) == 0 {
			return fmt.Errorf("custom_json requires at least one active or posting authority")
		}
		for _, acct := range op.RequiredAuths {
			if err := requireActive(acct); err != nil {
				return err
			}
		}
		for _, acct := range op.RequiredPostingAuths {
			if err := requirePosting(acct); err != nil {
				return err
			}
		}
		return nil

	case "transfer", "transfer_to_savings", "transfer_from_savings", "cancel_transfer_from_savings", "transfer_to_vesting":
		var op struct {
			From string `json:"from"`
		}
		if err := json.Unmarshal(opBody, &op); err != nil {
			return err
		}
		return requireActive(op.From)

	case "withdraw_vesting":
		var op struct {
			Account string `json:"account"`
		}
		if err := json.Unmarshal(opBody, &op); err != nil {
			return err
		}
		return requireActive(op.Account)

	case "account_create", "account_create_with_delegation":
		var op struct {
			Creator string `json:"creator"`
		}
		if err := json.Unmarshal(opBody, &op); err != nil {
			return err
		}
		return requireActive(op.Creator)

	case "vote":
		var op struct {
			Voter string `json:"voter"`
		}
		if err := json.Unmarshal(opBody, &op); err != nil {
			return err
		}
		return requirePosting(op.Voter)

	case "comment":
		var op struct {
			Author string `json:"author"`
		}
		if err := json.Unmarshal(opBody, &op); err != nil {
			return err
		}
		return requirePosting(op.Author)

	default:
		return nil
	}
}

func (h *RPCHandler) mutateTransferToVesting(from, to, amountStr string) {
	val, symbol, err := state.ParseAssetAmount(amountStr)
	if err != nil || symbol != "HIVE" || val <= 0 {
		return
	}
	if to == "" {
		to = from
	}
	accFrom, err := h.state.GetAccount(from)
	if err != nil || accFrom == nil {
		return
	}
	curHive, _, _ := state.ParseAssetAmount(accFrom.Balance)
	if curHive < val {
		return
	}
	accFrom.Balance = fmt.Sprintf("%.3f HIVE", curHive-val)
	_ = h.state.SaveAccount(accFrom)

	accTo, err := h.state.GetAccount(to)
	if err != nil || accTo == nil {
		return
	}
	props, _ := h.state.GetDynamicProperties()
	totalFundHive, _, _ := state.ParseAssetAmount(props.TotalVestingFundHive)
	totalShares, _, _ := state.ParseAssetAmount(props.TotalVestingShares)
	vestsPerHive := 2000.0
	if totalFundHive > 0 && totalShares > 0 {
		vestsPerHive = totalShares / totalFundHive
	}
	curVests, _, _ := state.ParseAssetAmount(accTo.VestingShares)
	accTo.VestingShares = fmt.Sprintf("%.6f VESTS", curVests+(val*vestsPerHive))
	_ = h.state.SaveAccount(accTo)
	log.Infof("State Mutated (PowerUp): %s -> %s (%s)", from, to, amountStr)
}

func (h *RPCHandler) mutateWithdrawVesting(account, vestingSharesStr string) {
	val, symbol, err := state.ParseAssetAmount(vestingSharesStr)
	if err != nil || symbol != "VESTS" {
		return
	}
	acc, err := h.state.GetAccount(account)
	if err != nil || acc == nil {
		return
	}
	if val <= 0 {
		acc.VestingWithdrawRate = "0.000000 VESTS"
		acc.NextVestingWithdrawal = "1970-01-01T00:00:00"
		acc.ToWithdraw = 0
		acc.Withdrawn = 0
		_ = h.state.SaveAccount(acc)
		log.Infof("State Mutated (Cancel Powerdown): %s", account)
		return
	}
	curVests, _, _ := state.ParseAssetAmount(acc.VestingShares)
	if val > curVests {
		val = curVests
	}
	rate := val / 13.0
	interval := h.powerdownInterval
	if interval <= 0 {
		interval = 7 * 24 * time.Hour
	}
	acc.VestingWithdrawRate = fmt.Sprintf("%.6f VESTS", rate)
	acc.NextVestingWithdrawal = time.Now().UTC().Add(interval).Format("2006-01-02T15:04:05")
	acc.ToWithdraw = int64(val * 1e6)
	acc.Withdrawn = 0
	_ = h.state.SaveAccount(acc)
	log.Infof("State Mutated (Start Powerdown): %s (%.6f VESTS, interval=%s)", account, val, interval)
}

func (h *RPCHandler) mutateTransferFromSavings(from string, requestID uint32, to, amountStr, memo string) {
	val, symbol, err := state.ParseAssetAmount(amountStr)
	if err != nil || val <= 0 {
		return
	}
	if to == "" {
		to = from
	}
	accFrom, err := h.state.GetAccount(from)
	if err != nil || accFrom == nil {
		return
	}
	switch symbol {
	case "HIVE":
		cur, _, _ := state.ParseAssetAmount(accFrom.SavingsBalance)
		if cur < val {
			return
		}
		accFrom.SavingsBalance = fmt.Sprintf("%.3f HIVE", cur-val)
	case "HBD":
		cur, _, _ := state.ParseAssetAmount(accFrom.SavingsHbdBalance)
		if cur < val {
			return
		}
		accFrom.SavingsHbdBalance = fmt.Sprintf("%.3f HBD", cur-val)
	default:
		return
	}
	_ = h.state.SaveAccount(accFrom)

	interval := h.savingsInterval
	if interval <= 0 {
		interval = 3 * 24 * time.Hour
	}
	sw := &state.SavingsWithdrawal{
		From:      from,
		To:        to,
		Memo:      memo,
		RequestID: requestID,
		Amount:    amountStr,
		Complete:  time.Now().UTC().Add(interval).Format("2006-01-02T15:04:05"),
	}
	_ = h.state.SaveSavingsWithdrawal(sw)
	log.Infof("State Mutated (Savings Withdraw): %s -> %s (%s, req=%d, interval=%s)", from, to, amountStr, requestID, interval)
}

func (h *RPCHandler) handleGetSavingsWithdrawFrom(params json.RawMessage) (any, *rpcError) {
	var args []string
	if err := json.Unmarshal(params, &args); err != nil || len(args) == 0 {
		return nil, &rpcError{Code: -32602, Message: "Invalid parameters"}
	}
	list, err := h.state.GetSavingsWithdrawalsFrom(args[0])
	if err != nil {
		return nil, &rpcError{Code: -32603, Message: err.Error()}
	}
	if list == nil {
		list = []state.SavingsWithdrawal{}
	}
	return list, nil
}

func (h *RPCHandler) handleGetSavingsWithdrawTo(params json.RawMessage) (any, *rpcError) {
	var args []string
	if err := json.Unmarshal(params, &args); err != nil || len(args) == 0 {
		return nil, &rpcError{Code: -32602, Message: "Invalid parameters"}
	}
	list, err := h.state.GetSavingsWithdrawalsTo(args[0])
	if err != nil {
		return nil, &rpcError{Code: -32603, Message: err.Error()}
	}
	if list == nil {
		list = []state.SavingsWithdrawal{}
	}
	return list, nil
}

func (h *RPCHandler) handleFindSavingsWithdrawals(params json.RawMessage) (any, *rpcError) {
	var args struct {
		Account string `json:"account"`
	}
	_ = json.Unmarshal(params, &args)
	var list []state.SavingsWithdrawal
	var err error
	if args.Account != "" {
		list, err = h.state.GetSavingsWithdrawalsFrom(args.Account)
	} else {
		list, err = h.state.ListSavingsWithdrawals()
	}
	if err != nil {
		return nil, &rpcError{Code: -32603, Message: err.Error()}
	}
	if list == nil {
		list = []state.SavingsWithdrawal{}
	}
	return map[string]any{"withdrawals": list}, nil
}

func (h *RPCHandler) handleListSavingsWithdrawals(_ json.RawMessage) (any, *rpcError) {
	list, err := h.state.ListSavingsWithdrawals()
	if err != nil {
		return nil, &rpcError{Code: -32603, Message: err.Error()}
	}
	if list == nil {
		list = []state.SavingsWithdrawal{}
	}
	return map[string]any{"withdrawals": list}, nil
}
